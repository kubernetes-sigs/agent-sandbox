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
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultDialTimeout           = 10 * time.Second
	defaultTLSHandshakeTimeout   = 10 * time.Second
	defaultResponseHeaderTimeout = 30 * time.Second
	defaultIdleConnTimeout       = 30 * time.Second
	readHeaderMaxTimeout         = 15 * time.Second
)

var (
	// ErrBlockedAddress indicates the resolved upstream IP falls in a non-public or metadata range.
	ErrBlockedAddress = errors.New("upstream address blocked by egress SSRF policy")
	// ErrHostMismatch indicates a TLS SNI or inner HTTP Host did not match the CONNECT authority.
	ErrHostMismatch = errors.New("request host does not match tunnel authority")
)

var cgnatPrefix = net.IPNet{
	IP:   net.IPv4(100, 64, 0, 0),
	Mask: net.CIDRMask(10, 32),
}

// Hop-by-hop headers defined by RFC 7230 Section 6.1 plus proxy-specific headers.
var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// DialFunc dials an upstream network address under ctx cancellation.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// AuditEvent records non-sensitive metadata for an evaluated outbound HTTP/HTTPS request.
// Secret values are never populated in AuditEvent.
type AuditEvent struct {
	Revision    int64
	BindingName string
	Scheme      string
	Host        string
	Port        int32
	Method      string
	Injected    bool
}

// Option configures a Proxy during construction.
type Option func(*Proxy) error

// WithDialContext overrides the upstream dialer (defaults to DialPublicContext).
func WithDialContext(dial DialFunc) Option {
	return func(p *Proxy) error {
		if dial == nil {
			return errors.New("dial function must not be nil")
		}
		p.dialContext = dial
		return nil
	}
}

// WithUpstreamTLSConfig sets a custom base tls.Config for upstream HTTPS connections.
func WithUpstreamTLSConfig(cfg *tls.Config) Option {
	return func(p *Proxy) error {
		if cfg == nil {
			return errors.New("upstream TLS config must not be nil")
		}
		p.upstreamTLS = cfg.Clone()
		return nil
	}
}

// WithAuditHook registers a callback invoked for each evaluated HTTP/HTTPS request.
func WithAuditHook(hook func(AuditEvent)) Option {
	return func(p *Proxy) error {
		p.auditHook = hook
		return nil
	}
}

// Proxy is an HTTP forward and HTTPS CONNECT egress proxy that selectively terminates TLS
// for credential-bound hosts, splices unbound HTTPS streams without MITM, and injects headers.
type Proxy struct {
	store       *Store
	ca          *CA
	dialContext DialFunc
	upstreamTLS *tls.Config
	transport   *http.Transport
	auditHook   func(AuditEvent)
}

var _ http.Handler = (*Proxy)(nil)

// NewProxy constructs a Proxy backed by store and ca.
func NewProxy(store *Store, ca *CA, opts ...Option) (*Proxy, error) {
	if store == nil {
		return nil, errors.New("store must not be nil")
	}
	if ca == nil {
		return nil, errors.New("CA must not be nil")
	}

	p := &Proxy{
		store:       store,
		ca:          ca,
		dialContext: DialPublicContext,
		upstreamTLS: &tls.Config{MinVersion: tls.VersionTLS12},
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(p); err != nil {
			return nil, err
		}
	}
	if p.upstreamTLS.MinVersion < tls.VersionTLS12 {
		p.upstreamTLS.MinVersion = tls.VersionTLS12
	}

	p.transport = &http.Transport{
		DialContext:           p.dialContext,
		TLSClientConfig:       p.upstreamTLS,
		TLSHandshakeTimeout:   defaultTLSHandshakeTimeout,
		ResponseHeaderTimeout: defaultResponseHeaderTimeout,
		IdleConnTimeout:       defaultIdleConnTimeout,
		ForceAttemptHTTP2:     false,
	}
	return p, nil
}

// Close releases idle upstream connections held by the proxy transport.
func (p *Proxy) Close() error {
	p.transport.CloseIdleConnections()
	return nil
}

// ServeHTTP dispatches HTTPS CONNECT tunnels and plain-HTTP forward proxy requests.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleForwardHTTP(w, r)
}

func (p *Proxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := extractHostAndPort(r, "https")
	if err != nil || host == "" {
		http.Error(w, "invalid CONNECT authority", http.StatusBadRequest)
		return
	}
	targetAddr := net.JoinHostPort(host, strconv.Itoa(int(port)))

	snap := p.store.Load()
	if !snap.HasHostBinding("https", host, port) {
		p.spliceTunnel(w, r, targetAddr)
		return
	}

	p.interceptTLS(w, r, host, port, targetAddr)
}

func (p *Proxy) spliceTunnel(w http.ResponseWriter, r *http.Request, targetAddr string) {
	upConn, err := p.dialContext(r.Context(), "tcp", targetAddr)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrBlockedAddress) {
			status = http.StatusForbidden
		}
		http.Error(w, "upstream dial failed", status)
		return
	}

	clientConn, err := hijackTunnel(w)
	if err != nil {
		_ = upConn.Close()
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upConn, clientConn)
		closeWriteOrConn(upConn)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, upConn)
		closeWriteOrConn(clientConn)
	}()
	wg.Wait()
	_ = clientConn.Close()
	_ = upConn.Close()
}

func (p *Proxy) interceptTLS(w http.ResponseWriter, r *http.Request, tunnelHost string, tunnelPort int32, tunnelAddr string) {
	leafCert, err := p.ca.CertificateForHost(tunnelHost)
	if err != nil {
		http.Error(w, "cannot issue tunnel certificate", http.StatusBadGateway)
		return
	}

	rawConn, err := hijackTunnel(w)
	if err != nil {
		return
	}
	defer func() { _ = rawConn.Close() }()

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if hello.ServerName != "" && normalizeHost(hello.ServerName) != tunnelHost {
				return nil, fmt.Errorf("%w: SNI %q != CONNECT host %q", ErrHostMismatch, hello.ServerName, tunnelHost)
			}
			return leafCert, nil
		},
	}

	tlsConn := tls.Server(rawConn, tlsCfg)
	defer func() { _ = tlsConn.Close() }()

	handshakeCtx, cancel := context.WithTimeout(r.Context(), defaultTLSHandshakeTimeout)
	err = tlsConn.HandshakeContext(handshakeCtx)
	cancel()
	if err != nil {
		return
	}

	br := bufio.NewReader(tlsConn)
	for {
		_ = tlsConn.SetReadDeadline(time.Now().Add(readHeaderMaxTimeout))
		innerReq, readErr := http.ReadRequest(br)
		if readErr != nil {
			return
		}
		_ = tlsConn.SetReadDeadline(time.Time{})

		shouldClose := p.serveInterceptedRequest(r.Context(), tlsConn, innerReq, tunnelHost, tunnelPort, tunnelAddr)
		_ = innerReq.Body.Close()
		if shouldClose {
			return
		}
	}
}

func (p *Proxy) serveInterceptedRequest(
	parentCtx context.Context,
	tlsConn net.Conn,
	innerReq *http.Request,
	tunnelHost string,
	tunnelPort int32,
	tunnelAddr string,
) bool {
	if innerReq.Host != "" {
		reqHost, reqPort, err := parseAuthorityHostAndPort(innerReq.Host, "https")
		if err != nil || reqHost != tunnelHost || (strings.Contains(innerReq.Host, ":") && reqPort != tunnelPort) {
			writeSimpleError(tlsConn, innerReq.ProtoMajor, innerReq.ProtoMinor, http.StatusMisdirectedRequest, "inner Host header does not match CONNECT tunnel")
			return true
		}
	}

	outReq := innerReq.Clone(parentCtx)
	outReq.RequestURI = ""
	outReq.URL.Scheme = "https"
	if tunnelPort == defaultHTTPSPort {
		outReq.URL.Host = tunnelHost
		outReq.Host = tunnelHost
	} else {
		outReq.URL.Host = tunnelAddr
		outReq.Host = tunnelAddr
	}
	stripHopByHopHeaders(outReq.Header)

	if status, msg := p.applyBindingToRequest(outReq, "https", tunnelHost, tunnelPort); status != 0 {
		writeSimpleError(tlsConn, innerReq.ProtoMajor, innerReq.ProtoMinor, status, msg)
		return true
	}

	resp, err := p.transport.RoundTrip(outReq)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrBlockedAddress) {
			status = http.StatusForbidden
		}
		writeSimpleError(tlsConn, innerReq.ProtoMajor, innerReq.ProtoMinor, status, "upstream request failed")
		return true
	}
	defer func() { _ = resp.Body.Close() }()

	if err := resp.Write(tlsConn); err != nil {
		return true
	}
	return innerReq.Close || resp.Close
}

func (p *Proxy) handleForwardHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.URL.Scheme, "http") || r.URL.Host == "" {
		http.Error(w, "forward proxy requires an absolute http:// request URI", http.StatusBadRequest)
		return
	}
	host, port, err := extractHostAndPort(r, "http")
	if err != nil || host == "" {
		http.Error(w, "invalid target host", http.StatusBadRequest)
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	stripHopByHopHeaders(outReq.Header)

	if status, msg := p.applyBindingToRequest(outReq, "http", host, port); status != 0 {
		http.Error(w, msg, status)
		return
	}

	resp, err := p.transport.RoundTrip(outReq)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrBlockedAddress) {
			status = http.StatusForbidden
		}
		http.Error(w, "upstream request failed", status)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	stripHopByHopHeaders(resp.Header)
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (p *Proxy) applyBindingToRequest(outReq *http.Request, scheme, host string, port int32) (int, string) {
	snap := p.store.Load()
	res, matched, err := snap.Match(MatchTarget{
		Scheme: scheme,
		Host:   host,
		Port:   port,
		Method: outReq.Method,
		Path:   outReq.URL.Path,
	})
	if err != nil {
		return http.StatusBadGateway, "ambiguous credential binding configuration"
	}
	if matched {
		outReq.Header.Set(res.HeaderName, res.HeaderValue)
	}
	if p.auditHook != nil {
		p.auditHook(AuditEvent{
			Revision:    snap.revision,
			BindingName: res.BindingName,
			Scheme:      scheme,
			Host:        host,
			Port:        port,
			Method:      outReq.Method,
			Injected:    matched,
		})
	}
	return 0, ""
}

// DialPublicContext resolves addr once and connects directly to the first allowed global unicast IP,
// rejecting private, loopback, link-local, CGNAT, and cloud metadata addresses to prevent SSRF and DNS rebinding.
func DialPublicContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no IP addresses resolved for %q", host)
	}
	for _, candidate := range ips {
		if IsBlockedTargetIP(candidate.IP) {
			return nil, fmt.Errorf("%w: %s resolved to restricted address", ErrBlockedAddress, host)
		}
	}

	dialer := &net.Dialer{Timeout: defaultDialTimeout}
	var lastErr error
	for _, candidate := range ips {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(candidate.IP.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, fmt.Errorf("connect %q: %w", addr, lastErr)
}

// IsBlockedTargetIP reports whether ip falls outside global public unicast address space.
func IsBlockedTargetIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil && cgnatPrefix.Contains(ip4) {
		return true
	}
	return false
}

type prefixedConn struct {
	net.Conn
	reader io.Reader
}

func (c *prefixedConn) Read(b []byte) (int, error) {
	return c.reader.Read(b)
}

func hijackTunnel(w http.ResponseWriter) (net.Conn, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return nil, errors.New("response writer does not support hijacking")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	if _, writeErr := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); writeErr != nil {
		_ = conn.Close()
		return nil, writeErr
	}
	if rw != nil && rw.Reader.Buffered() > 0 {
		pref := io.LimitReader(rw.Reader, int64(rw.Reader.Buffered()))
		return &prefixedConn{
			Conn:   conn,
			reader: io.MultiReader(pref, conn),
		}, nil
	}
	return conn, nil
}

func closeWriteOrConn(conn net.Conn) {
	type closeWriter interface {
		CloseWrite() error
	}
	if cw, ok := conn.(closeWriter); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = conn.Close()
}

func stripHopByHopHeaders(h http.Header) {
	for _, connVal := range h.Values("Connection") {
		for token := range strings.SplitSeq(connVal, ",") {
			if trimmed := strings.TrimSpace(token); trimmed != "" {
				h.Del(textproto.CanonicalMIMEHeaderKey(trimmed))
			}
		}
	}
	for _, key := range hopByHopHeaders {
		h.Del(key)
	}
}

func copyHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func writeSimpleError(w io.Writer, major, minor, status int, body string) {
	if major == 0 {
		major = 1
		minor = 1
	}
	resp := &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		ProtoMajor:    major,
		ProtoMinor:    minor,
		Header:        http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
		Body:          io.NopCloser(strings.NewReader(body + "\n")),
		ContentLength: int64(len(body) + 1),
		Close:         true,
	}
	_ = resp.Write(w)
}
