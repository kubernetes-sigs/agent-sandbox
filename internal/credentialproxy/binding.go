// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package credentialproxy

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/textproto"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	defaultHTTPSPort       int32  = 443
	defaultHTTPPort        int32  = 80
	defaultGitUsername     string = "x-access-token"
	authorizationHeaderKey string = "Authorization"
	redactedPlaceholder    string = "[REDACTED]"
)

// AuthScheme defines how a secret value is formatted into an outbound HTTP request header.
// Zero is reserved as AuthSchemeUnspecified so uninitialized structs fail validation.
type AuthScheme uint8

const (
	// AuthSchemeUnspecified is the zero-value sentinel rejected during validation.
	AuthSchemeUnspecified AuthScheme = iota
	// AuthSchemeBearer injects "Authorization: Bearer <secret>".
	AuthSchemeBearer
	// AuthSchemeBasic injects "Authorization: Basic base64(<username>:<secret>)".
	AuthSchemeBasic
	// AuthSchemeHeader injects "<HeaderName>: <secret>".
	AuthSchemeHeader
)

var (
	// ErrInvalidBinding indicates a binding failed boundary validation.
	ErrInvalidBinding = errors.New("invalid credential binding")
	// ErrStaleRevision indicates a proposed revision is not strictly newer than the active revision.
	ErrStaleRevision = errors.New("stale credential binding revision")
	// ErrAmbiguousBinding indicates two or more bindings overlap on the same request scope.
	ErrAmbiguousBinding = errors.New("ambiguous credential bindings")
)

// Headers forbidden as credential injection targets to prevent HTTP framing or routing smuggling.
var forbiddenTargetHeaders = map[string]struct{}{
	"Host":                {},
	"Content-Length":      {},
	"Transfer-Encoding":   {},
	"Connection":          {},
	"Proxy-Connection":    {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Upgrade":             {},
}

// Binding maps an outbound HTTP/HTTPS destination scope to an injected credential header.
type Binding struct {
	Name       string     `json:"name"`
	Scheme     string     `json:"scheme,omitempty"`
	Host       string     `json:"host"`
	Port       int32      `json:"port,omitempty"`
	PathPrefix string     `json:"pathPrefix,omitempty"`
	Methods    []string   `json:"methods,omitempty"`
	AuthScheme AuthScheme `json:"authScheme"`
	HeaderName string     `json:"headerName,omitempty"`
	Username   string     `json:"username,omitempty"`
	Secret     string     `json:"secret"`
}

type compiledBinding struct {
	name          string
	scheme        string
	exactHost     string
	wildcardSuf   string
	port          int32
	pathPrefix    string
	methods       []string
	headerKey     string
	renderedValue string
	rawSecret     string
}

// MatchTarget carries the normalized attributes of an outbound HTTP request evaluated against bindings.
type MatchTarget struct {
	Scheme  string
	Host    string
	Port    int32
	Method  string
	Path    string
	RawPath string
}

// MatchResult contains the non-sensitive binding name and pre-rendered header to inject.
type MatchResult struct {
	BindingName string
	HeaderName  string
	HeaderValue string
}

// Snapshot holds an immutable, validated revision of credential bindings.
type Snapshot struct {
	revision   int64
	exactHosts map[string][]*compiledBinding
	wildcards  []*compiledBinding
	secrets    []string
}

// StoreOption configures validation policy on a Store.
type StoreOption func(*Store)

// WithAllowPlaintextHTTP permits bindings with scheme "http" (disallowed by default).
func WithAllowPlaintextHTTP() StoreOption {
	return func(s *Store) {
		s.allowPlaintextHTTP = true
	}
}

// Store manages atomic, fail-closed transitions between immutable binding snapshots.
type Store struct {
	allowPlaintextHTTP bool
	writeMu            sync.Mutex
	active             atomic.Pointer[Snapshot]
}

// NewStore creates a Store initialized at revision 0 with zero active bindings.
func NewStore(opts ...StoreOption) *Store {
	s := &Store{}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	s.active.Store(&Snapshot{
		revision:   0,
		exactHosts: make(map[string][]*compiledBinding),
	})
	return s
}

// ActiveRevision returns the revision number of the currently active snapshot.
func (s *Store) ActiveRevision() int64 {
	return s.active.Load().revision
}

// Load returns the currently active immutable Snapshot without locking.
func (s *Store) Load() *Snapshot {
	return s.active.Load()
}

// ApplyRevision validates bindings (including pairwise overlap checks) and atomically installs them
// if revision exceeds ActiveRevision. On any validation error, the existing snapshot stays active.
func (s *Store) ApplyRevision(revision int64, bindings []Binding) error {
	if revision <= 0 {
		return fmt.Errorf("%w: revision %d must be positive", ErrStaleRevision, revision)
	}
	snap, err := compileSnapshot(revision, bindings, s.allowPlaintextHTTP)
	if err != nil {
		return err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	current := s.active.Load().revision
	if revision <= current {
		return fmt.Errorf("%w: revision %d is not newer than active revision %d", ErrStaleRevision, revision, current)
	}
	s.active.Store(snap)
	return nil
}

// RevokeAll atomically clears all active credential bindings and resets the active revision to 0.
func (s *Store) RevokeAll() {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.active.Store(&Snapshot{
		revision:   0,
		exactHosts: make(map[string][]*compiledBinding),
	})
}

// HasHostBinding reports whether any active binding covers (scheme, host, port).
func (sn *Snapshot) HasHostBinding(scheme, host string, port int32) bool {
	normScheme := strings.ToLower(strings.TrimSpace(scheme))
	normHost := normalizeHost(host)
	if normHost == "" {
		return false
	}
	for _, b := range sn.exactHosts[normHost] {
		if b.scheme == normScheme && b.port == port {
			return true
		}
	}
	for _, b := range sn.wildcards {
		if b.scheme == normScheme && b.port == port && matchesWildcardSuffix(normHost, b.wildcardSuf) {
			return true
		}
	}
	return false
}

// RedactResponseHeaders scrubs any known raw or rendered credential values echoed in upstream response headers.
func (sn *Snapshot) RedactResponseHeaders(h http.Header) {
	if len(sn.secrets) == 0 || len(h) == 0 {
		return
	}
	for key, vals := range h {
		for i, v := range vals {
			redacted := v
			for _, secret := range sn.secrets {
				if strings.Contains(redacted, secret) {
					redacted = strings.ReplaceAll(redacted, secret, redactedPlaceholder)
				}
			}
			vals[i] = redacted
		}
		h[key] = vals
	}
}

// Match evaluates target against the snapshot and returns at most one matching binding.
// Requests carrying encoded path separators or dot-segment traversal escape attempts do not match.
func (sn *Snapshot) Match(target MatchTarget) (MatchResult, bool, error) {
	normScheme := strings.ToLower(strings.TrimSpace(target.Scheme))
	normHost := normalizeHost(target.Host)
	if normHost == "" {
		return MatchResult{}, false, nil
	}
	reqPath, ok := canonicalizeRequestPath(target.Path, target.RawPath)
	if !ok {
		return MatchResult{}, false, nil
	}
	method := strings.ToUpper(strings.TrimSpace(target.Method))

	var matched []*compiledBinding
	for _, b := range sn.exactHosts[normHost] {
		if b.matchesRequest(normScheme, target.Port, method, reqPath) {
			matched = append(matched, b)
		}
	}
	for _, b := range sn.wildcards {
		if matchesWildcardSuffix(normHost, b.wildcardSuf) && b.matchesRequest(normScheme, target.Port, method, reqPath) {
			matched = append(matched, b)
		}
	}

	switch len(matched) {
	case 0:
		return MatchResult{}, false, nil
	case 1:
		winner := matched[0]
		return MatchResult{
			BindingName: winner.name,
			HeaderName:  winner.headerKey,
			HeaderValue: winner.renderedValue,
		}, true, nil
	default:
		names := make([]string, 0, len(matched))
		for _, m := range matched {
			names = append(names, m.name)
		}
		return MatchResult{}, false, fmt.Errorf("%w: %s", ErrAmbiguousBinding, strings.Join(names, ", "))
	}
}

func (b *compiledBinding) matchesRequest(scheme string, port int32, method, reqPath string) bool {
	if b.scheme != scheme || b.port != port {
		return false
	}
	if len(b.methods) > 0 && !slices.Contains(b.methods, method) {
		return false
	}
	return hasPathBoundaryPrefix(reqPath, b.pathPrefix)
}

func canonicalizeRequestPath(decodedPath, rawPath string) (string, bool) {
	if hasAmbiguousEncodedSeparators(rawPath) || strings.Contains(decodedPath, "\\") {
		return "", false
	}
	if decodedPath == "" {
		return "/", true
	}
	if !strings.HasPrefix(decodedPath, "/") {
		return "", false
	}
	return path.Clean(decodedPath), true
}

func hasAmbiguousEncodedSeparators(rawPath string) bool {
	if rawPath == "" {
		return false
	}
	lower := strings.ToLower(rawPath)
	return strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%00")
}

func compileSnapshot(revision int64, bindings []Binding, allowHTTP bool) (*Snapshot, error) {
	snap := &Snapshot{
		revision:   revision,
		exactHosts: make(map[string][]*compiledBinding),
	}
	seenNames := make(map[string]struct{}, len(bindings))
	compiled := make([]*compiledBinding, 0, len(bindings))

	for i := range bindings {
		cb, err := compileBinding(bindings[i], allowHTTP)
		if err != nil {
			return nil, err
		}
		if _, dup := seenNames[cb.name]; dup {
			return nil, fmt.Errorf("%w: duplicate binding name %q", ErrInvalidBinding, cb.name)
		}
		seenNames[cb.name] = struct{}{}
		compiled = append(compiled, cb)
	}

	for i := range compiled {
		for j := i + 1; j < len(compiled); j++ {
			if bindingsOverlap(compiled[i], compiled[j]) {
				return nil, fmt.Errorf("%w: %q overlaps with %q", ErrAmbiguousBinding, compiled[i].name, compiled[j].name)
			}
		}
	}

	for _, cb := range compiled {
		if cb.exactHost != "" {
			snap.exactHosts[cb.exactHost] = append(snap.exactHosts[cb.exactHost], cb)
		} else {
			snap.wildcards = append(snap.wildcards, cb)
		}
		snap.secrets = appendUniqueSecret(snap.secrets, cb.renderedValue)
		snap.secrets = appendUniqueSecret(snap.secrets, cb.rawSecret)
	}
	return snap, nil
}

func appendUniqueSecret(list []string, val string) []string {
	if val == "" || slices.Contains(list, val) {
		return list
	}
	return append(list, val)
}

func bindingsOverlap(a, b *compiledBinding) bool {
	if a.scheme != b.scheme || a.port != b.port {
		return false
	}
	if !hostsOverlap(a, b) || !methodsOverlap(a.methods, b.methods) {
		return false
	}
	return hasPathBoundaryPrefix(a.pathPrefix, b.pathPrefix) || hasPathBoundaryPrefix(b.pathPrefix, a.pathPrefix)
}

func hostsOverlap(a, b *compiledBinding) bool {
	switch {
	case a.exactHost != "" && b.exactHost != "":
		return a.exactHost == b.exactHost
	case a.exactHost != "" && b.wildcardSuf != "":
		return matchesWildcardSuffix(a.exactHost, b.wildcardSuf)
	case a.wildcardSuf != "" && b.exactHost != "":
		return matchesWildcardSuffix(b.exactHost, a.wildcardSuf)
	default:
		return a.wildcardSuf == b.wildcardSuf
	}
}

func methodsOverlap(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	for _, m := range a {
		if slices.Contains(b, m) {
			return true
		}
	}
	return false
}

func compileBinding(in Binding, allowHTTP bool) (*compiledBinding, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 63 {
		return nil, fmt.Errorf("%w: binding name must be 1..63 characters", ErrInvalidBinding)
	}
	if in.Secret == "" || strings.ContainsAny(in.Secret, "\r\n") {
		return nil, fmt.Errorf("%w: binding %q secret must be non-empty without CR/LF", ErrInvalidBinding, name)
	}

	scheme := strings.ToLower(strings.TrimSpace(in.Scheme))
	if scheme == "" {
		scheme = "https"
	}
	if scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("%w: binding %q unsupported scheme %q", ErrInvalidBinding, name, in.Scheme)
	}
	if scheme == "http" && !allowHTTP {
		return nil, fmt.Errorf("%w: binding %q plaintext http injection is disabled by policy", ErrInvalidBinding, name)
	}

	port := in.Port
	if port == 0 {
		if scheme == "https" {
			port = defaultHTTPSPort
		} else {
			port = defaultHTTPPort
		}
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("%w: binding %q port %d out of range", ErrInvalidBinding, name, port)
	}

	exactHost, wildcardSuf, err := parseHostPattern(in.Host)
	if err != nil {
		return nil, fmt.Errorf("%w: binding %q: %w", ErrInvalidBinding, name, err)
	}

	pathPrefix := strings.TrimSpace(in.PathPrefix)
	if pathPrefix != "" {
		if !strings.HasPrefix(pathPrefix, "/") || strings.Contains(pathPrefix, "\\") {
			return nil, fmt.Errorf("%w: binding %q pathPrefix must start with '/'", ErrInvalidBinding, name)
		}
		cleaned := path.Clean(pathPrefix)
		if cleaned != strings.TrimSuffix(pathPrefix, "/") && pathPrefix != "/" {
			return nil, fmt.Errorf("%w: binding %q pathPrefix %q must be canonical without dot segments", ErrInvalidBinding, name, in.PathPrefix)
		}
		pathPrefix = cleaned
	}

	methods := make([]string, 0, len(in.Methods))
	for _, rawMethod := range in.Methods {
		m := strings.ToUpper(strings.TrimSpace(rawMethod))
		if m == "" {
			return nil, fmt.Errorf("%w: binding %q contains empty HTTP method", ErrInvalidBinding, name)
		}
		if !slices.Contains(methods, m) {
			methods = append(methods, m)
		}
	}

	headerKey, renderedValue, err := renderHeader(name, in)
	if err != nil {
		return nil, err
	}
	if isForbiddenTargetHeader(headerKey) {
		return nil, fmt.Errorf("%w: binding %q cannot target restricted protocol header %q", ErrInvalidBinding, name, headerKey)
	}

	return &compiledBinding{
		name:          name,
		scheme:        scheme,
		exactHost:     exactHost,
		wildcardSuf:   wildcardSuf,
		port:          port,
		pathPrefix:    pathPrefix,
		methods:       methods,
		headerKey:     headerKey,
		renderedValue: renderedValue,
		rawSecret:     in.Secret,
	}, nil
}

func isForbiddenTargetHeader(canonicalKey string) bool {
	if _, blocked := forbiddenTargetHeaders[canonicalKey]; blocked {
		return true
	}
	return strings.HasPrefix(canonicalKey, "Proxy-")
}

func renderHeader(name string, in Binding) (string, string, error) {
	switch in.AuthScheme {
	case AuthSchemeBearer:
		headerKey, err := validateOptionalHeaderName(name, in.HeaderName, authorizationHeaderKey)
		if err != nil {
			return "", "", err
		}
		return headerKey, "Bearer " + in.Secret, nil
	case AuthSchemeBasic:
		user := strings.TrimSpace(in.Username)
		if user == "" {
			user = defaultGitUsername
		}
		if strings.Contains(user, ":") || strings.ContainsAny(user, "\r\n") {
			return "", "", fmt.Errorf("%w: binding %q invalid basic-auth username", ErrInvalidBinding, name)
		}
		encoded := base64.StdEncoding.EncodeToString([]byte(user + ":" + in.Secret))
		headerKey, err := validateOptionalHeaderName(name, in.HeaderName, authorizationHeaderKey)
		if err != nil {
			return "", "", err
		}
		return headerKey, "Basic " + encoded, nil
	case AuthSchemeHeader:
		headerKey, err := validateRequiredHeaderName(name, in.HeaderName)
		if err != nil {
			return "", "", err
		}
		return headerKey, in.Secret, nil
	case AuthSchemeUnspecified:
		return "", "", fmt.Errorf("%w: binding %q authScheme must be specified", ErrInvalidBinding, name)
	default:
		return "", "", fmt.Errorf("%w: binding %q unknown authScheme %d", ErrInvalidBinding, name, in.AuthScheme)
	}
}

func validateOptionalHeaderName(bindingName, raw, fallback string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	return validateRequiredHeaderName(bindingName, raw)
}

func validateRequiredHeaderName(bindingName, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !isValidHTTPToken(trimmed) {
		return "", fmt.Errorf("%w: binding %q invalid HTTP header name %q", ErrInvalidBinding, bindingName, raw)
	}
	return textproto.CanonicalMIMEHeaderKey(trimmed), nil
}

func isValidHTTPToken(s string) bool {
	for i := range len(s) {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		isSymbol := strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c))
		if !isAlphaNum && !isSymbol {
			return false
		}
	}
	return len(s) > 0
}

func parseHostPattern(raw string) (string, string, error) {
	trimmed := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	if trimmed == "" {
		return "", "", errors.New("host must not be empty")
	}
	if rest, ok := strings.CutPrefix(trimmed, "*."); ok {
		if rest == "" || strings.Contains(rest, "*") || !strings.Contains(rest, ".") || net.ParseIP(rest) != nil {
			return "", "", fmt.Errorf("invalid wildcard host %q", raw)
		}
		return "", "." + rest, nil
	}
	if strings.Contains(trimmed, "*") || strings.ContainsAny(trimmed, "/:@ \t") || net.ParseIP(trimmed) != nil {
		return "", "", fmt.Errorf("invalid FQDN host %q", raw)
	}
	return trimmed, "", nil
}

// matchesWildcardSuffix matches single-label subdomains under suffix (e.g. "a.example.com" for ".example.com").
func matchesWildcardSuffix(host, suffix string) bool {
	if !strings.HasSuffix(host, suffix) || len(host) <= len(suffix) {
		return false
	}
	prefix := host[:len(host)-len(suffix)]
	return !strings.Contains(prefix, ".")
}

// hasPathBoundaryPrefix enforces segment-aware prefix matching so "/org/repo.git"
// matches "/org/repo.git" and "/org/repo.git/info/refs", but not "/org/repo.git-evil".
func hasPathBoundaryPrefix(reqPath, prefix string) bool {
	if prefix == "" || prefix == "/" {
		return true
	}
	if !strings.HasPrefix(reqPath, prefix) {
		return false
	}
	if len(reqPath) == len(prefix) {
		return true
	}
	return reqPath[len(prefix)] == '/'
}

func normalizeHost(hostPort string) string {
	trimmed := strings.TrimSpace(hostPort)
	if trimmed == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(trimmed); err == nil {
		trimmed = h
	}
	trimmed = strings.TrimPrefix(strings.TrimSuffix(trimmed, "]"), "[")
	return strings.ToLower(strings.TrimSuffix(trimmed, "."))
}

func extractHostAndPort(r *http.Request, defaultScheme string) (string, int32, error) {
	var rawHost string
	if r.URL != nil {
		rawHost = r.URL.Host
	}
	if rawHost == "" {
		rawHost = r.Host
	}
	return parseAuthorityHostAndPort(rawHost, defaultScheme)
}

func parseAuthorityHostAndPort(rawAuthority, defaultScheme string) (string, int32, error) {
	rawHost := strings.TrimSpace(rawAuthority)
	if rawHost == "" {
		return "", 0, errors.New("missing target host")
	}
	if h, pStr, err := net.SplitHostPort(rawHost); err == nil {
		p, parseErr := strconv.ParseInt(pStr, 10, 32)
		if parseErr != nil || p < 1 || p > 65535 {
			return "", 0, fmt.Errorf("invalid target port %q", pStr)
		}
		return normalizeHost(h), int32(p), nil
	}
	if strings.EqualFold(defaultScheme, "https") {
		return normalizeHost(rawHost), defaultHTTPSPort, nil
	}
	return normalizeHost(rawHost), defaultHTTPPort, nil
}
