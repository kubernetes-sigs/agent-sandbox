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

package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"sigs.k8s.io/agent-sandbox/sandbox-router/authz"
	"sigs.k8s.io/agent-sandbox/sandbox-router/cache"
)

const (
	previewCookieName = "__Host-sandbox-preview"
	previewTokenParam = "sandbox_preview_token"
)

// PreviewLookup is an in-memory lookup used before authorization.
type PreviewLookup func(types.UID) (cache.Entry, bool)

// PreviewVerify confirms a binding after authorization and returns its expiry.
type PreviewVerify func(context.Context, cache.Entry) (time.Time, error)

type previewEndpointKey struct{}

type previewEndpoint struct {
	entry   cache.Entry
	request context.Context
	expires time.Time
}

var (
	errPreviewUnavailable  = errors.New("preview Sandbox is unavailable")
	errPreviewVerification = errors.New("preview Pod TLS identity could not be verified")
)

// PreviewTokenLocations are used by the preview-only v2 authorizer and router.
func PreviewTokenLocations() authz.TokenLocations {
	return authz.TokenLocations{QueryParam: previewTokenParam, CookieName: previewCookieName}
}

// PreviewHost reports whether this request belongs to the preview hostname
// space. The server reserves all its hosts, including malformed ones, so
// those requests cannot fall through to its ordinary path mux.
func (h *Handler) PreviewHost(authority string) bool {
	_, matched, _ := previewUID(authority, h.cfg.PreviewDomain)
	return matched
}

func previewUID(authority, domain string) (uid types.UID, matched, valid bool) {
	host, port, hasPort := strings.Cut(authority, ":")
	normalized := strings.ToLower(strings.TrimSuffix(host, "."))
	if domain == "" || normalized != domain && !strings.HasSuffix(normalized, "."+domain) {
		return "", false, false
	}
	if hasPort {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", true, false
		}
	}
	label, ok := strings.CutSuffix(normalized, "."+domain)
	if !ok || strings.HasSuffix(host, ".") || len(validation.IsDNS1123Label(label)) != 0 {
		return "", true, false
	}
	return types.UID(label), true, true
}

func (h *Handler) validatePreviewRequest(r *http.Request, kind protocolKind, validHost, upgrade bool, origin string) *Error {
	if !validHost {
		return &Error{Status: http.StatusBadRequest, Detail: "invalid Sandbox preview hostname"}
	}
	if origin != "https://"+r.Host {
		return &Error{Status: http.StatusForbidden, Detail: "Sandbox previews require HTTPS"}
	}
	if kind != protoHTTP || r.Method == http.MethodConnect || upgrade && !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return &Error{Status: http.StatusBadRequest, Detail: "Sandbox previews support HTTP and WebSocket only"}
	}
	if h.previewLookup == nil || h.previewVerify == nil || h.previewAuthz == nil || h.previewTransport == nil {
		return &Error{Status: http.StatusServiceUnavailable, Detail: "Sandbox preview routing is unavailable"}
	}
	return nil
}

func (h *Handler) resolvePreview(uid types.UID, path, rawQuery string) (Target, *url.URL, cache.Entry, *Error) {
	entry, found := h.previewLookup(uid)
	if !found || entry.SandboxUID != uid || entry.Namespace == "" || entry.SandboxName == "" || len(validation.IsDNS1123Label(string(entry.PodUID))) != 0 || net.ParseIP(entry.PodIP) == nil {
		return Target{}, nil, cache.Entry{}, &Error{Status: http.StatusNotFound, Detail: "preview Sandbox is unavailable"}
	}
	target := Target{Namespace: entry.Namespace, ID: entry.SandboxName, UID: string(uid), Port: h.cfg.PreviewPort}
	upstream := &url.URL{
		Scheme:   "https",
		Host:     net.JoinHostPort(entry.PodIP, strconv.Itoa(target.Port)),
		Path:     path,
		RawQuery: rawQuery,
	}
	return target, upstream, entry, nil
}

func (h *Handler) previewStillCurrent(entry cache.Entry, expires time.Time) bool {
	current, ok := h.previewLookup(entry.SandboxUID)
	return ok && current == entry && h.previewClock.Now().Before(expires)
}

// refreshPreviewLease rechecks the same binding when a request outlives its lease.
func (h *Handler) refreshPreviewLease(ctx context.Context, entry cache.Entry, expires time.Time) (time.Time, error) {
	current, ok := h.previewLookup(entry.SandboxUID)
	if !ok || current != entry {
		return time.Time{}, errPreviewUnavailable
	}
	if h.previewClock.Now().Before(expires) {
		return expires, nil
	}
	expires, err := h.previewVerify(ctx, entry)
	if errors.Is(err, cache.ErrPreviewBindingChanged) {
		return time.Time{}, errPreviewUnavailable
	}
	if err != nil {
		return time.Time{}, err
	}
	if !h.previewStillCurrent(entry, expires) {
		return time.Time{}, errPreviewUnavailable
	}
	return expires, nil
}

func (h *Handler) verifiedPreviewDial(roots *x509.CertPool, dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(transportCtx context.Context, network, addr string) (net.Conn, error) {
		endpoint, ok := transportCtx.Value(previewEndpointKey{}).(previewEndpoint)
		if !ok || addr != net.JoinHostPort(endpoint.entry.PodIP, strconv.Itoa(h.cfg.PreviewPort)) {
			return nil, errPreviewUnavailable
		}
		// Transport detaches its dial context from request cancellation.
		// Preview connections belong to one request and cannot be reused.
		ctx, cancel := context.WithTimeout(endpoint.request, h.cfg.ProxyTimeout)
		defer cancel()
		stop := context.AfterFunc(transportCtx, cancel)
		defer stop()

		expires, err := h.refreshPreviewLease(ctx, endpoint.entry, endpoint.expires)
		if err != nil {
			return nil, err
		}
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		identity := string(endpoint.entry.PodUID) + ".sandbox-preview.internal"
		tlsConn := tls.Client(conn, &tls.Config{
			RootCAs: roots, ServerName: identity, MinVersion: tls.VersionTLS12,
			NextProtos: []string{"http/1.1"},
			VerifyConnection: func(state tls.ConnectionState) error {
				// Standard verification checks the chain and name. Require
				// an exact SAN as well so a wildcard cert cannot act as
				// another preview Pod.
				if len(state.PeerCertificates) == 0 || !slices.Contains(state.PeerCertificates[0].DNSNames, identity) {
					return errPreviewVerification
				}
				return nil
			},
		})
		handshakeCtx, finishHandshake := context.WithTimeout(ctx, h.previewHTTPTransport.TLSHandshakeTimeout)
		defer finishHandshake()
		if err := tlsConn.HandshakeContext(handshakeCtx); err != nil {
			conn.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: %w", errPreviewVerification, err)
		}
		if _, err := h.refreshPreviewLease(ctx, endpoint.entry, expires); err != nil {
			conn.Close()
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			conn.Close()
			return nil, err
		}
		return tlsConn, nil
	}
}

func previewVerificationError(err error) *Error {
	switch {
	case errors.Is(err, errPreviewUnavailable):
		return &Error{Status: http.StatusNotFound, Detail: errPreviewUnavailable.Error()}
	case errors.Is(err, errPreviewVerification):
		return &Error{Status: http.StatusBadGateway, Detail: errPreviewVerification.Error()}
	case errors.Is(err, cache.ErrPreviewCheckFailed):
		return &Error{Status: http.StatusServiceUnavailable, Detail: cache.ErrPreviewCheckFailed.Error()}
	default:
		return nil
	}
}

func previewBootstrapRequest(r *http.Request, upgrade bool) bool {
	return !upgrade && (r.Method == http.MethodGet || r.Method == http.MethodHead)
}

func previewOriginAllowed(r *http.Request, upgrade bool, origin string) bool {
	values := r.Header.Values("Origin")
	sameOrigin := len(values) == 1 && isAllowedOrigin(values[0], origin, nil)
	safeRequest := !upgrade && (r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions)
	if !safeRequest {
		return sameOrigin
	}
	// Sibling preview hosts are cross-origin even when the browser treats
	// them as same-site and attaches a SameSite=Lax cookie.
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(sites) == 1 && (sites[0] == "same-site" || sites[0] == "cross-site") {
		return r.Method != http.MethodOptions &&
			slices.Equal(r.Header.Values("Sec-Fetch-Mode"), []string{"navigate"}) &&
			slices.Equal(r.Header.Values("Sec-Fetch-Dest"), []string{"document"})
	}
	if len(sites) > 0 && (len(sites) != 1 || (sites[0] != "same-origin" && sites[0] != "none")) {
		return false
	}
	// Some HTTP clients omit Fetch Metadata and Origin for safe requests.
	return len(values) == 0 || sameOrigin
}

func bootstrapPreview(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     previewCookieName,
		Value:    token,
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	redirect := url.URL{
		Scheme:   "https",
		Host:     r.Host,
		Path:     r.URL.Path,
		RawPath:  r.URL.RawPath,
		RawQuery: stripQueryParam(r.URL.RawQuery, previewTokenParam),
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

func preparePreviewResponse(resp *http.Response) error {
	// Keep application cookies host-only and reserve the router's session
	// cookie. Do not cache or advertise authenticated cross-origin responses.
	cookies := resp.Header.Values("Set-Cookie")
	resp.Header.Del("Set-Cookie")
	for _, line := range cookies {
		cookie, err := http.ParseSetCookie(line)
		if err != nil || strings.EqualFold(cookie.Name, previewCookieName) ||
			cookie.Domain != "" || hasCookieDomain(line) {
			continue
		}
		resp.Header.Add("Set-Cookie", line)
	}
	resp.Header.Set("Cache-Control", "no-store")
	resp.Header.Del("Access-Control-Allow-Origin")
	resp.Header.Del("Access-Control-Allow-Credentials")
	resp.Header.Del("Clear-Site-Data")
	return nil
}

func hasCookieDomain(line string) bool {
	_, attrs, _ := strings.Cut(line, ";")
	for part := range strings.SplitSeq(attrs, ";") {
		name, _, _ := strings.Cut(part, "=")
		if strings.EqualFold(strings.TrimSpace(name), "Domain") {
			return true
		}
	}
	return false
}
