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
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultDialTimeout           = 10 * time.Second
	defaultTLSHandshakeTimeout   = 10 * time.Second
	defaultResponseHeaderTimeout = 30 * time.Second
	defaultIdleConnTimeout       = 30 * time.Second
	readHeaderMaxTimeout         = 15 * time.Second
	maxTLSClientHelloRecordBytes = 16384
)

var (
	// ErrBlockedAddress indicates the resolved upstream IP falls in a non-public or metadata range.
	ErrBlockedAddress = errors.New("upstream address blocked by egress SSRF policy")
	// ErrHostMismatch indicates a TLS SNI or inner HTTP Host did not match the tunnel authority.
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

// Proxy is an HTTP forward, HTTPS CONNECT, and transparent TLS SNI egress proxy that selectively
// terminates TLS for credential-bound hosts, splices unbound HTTPS streams without MITM,
// injects scoped credential headers, and redacts echoed credentials from upstream response headers.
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

// HandleTransparentTLS inspects the initial TLS ClientHello SNI on an intercepted TCP connection
// (e.g. redirected via iptables/netns on port 443 without HTTPS_PROXY configuration).
// Bound hosts undergo TLS termination and header injection; unbound hosts are spliced directly via TCP.
func (p *Proxy) HandleTransparentTLS(ctx context.Context, clientConn net.Conn, targetPort int32) {
	defer func() { _ = clientConn.Close() }()
	if targetPort <= 0 || targetPort > 65535 {
		targetPort = defaultHTTPSPort
	}

	_ = clientConn.SetReadDeadline(time.Now().Add(defaultTLSHandshakeTimeout))
	sni, replayedConn, err := peekTLSClientHelloSNI(clientConn)
	_ = clientConn.SetReadDeadline(time.Time{})
	if err != nil || sni == "" {
		return
	}

	host := normalizeHost(sni)
	if host == "" {
		return
	}
	targetAddr := net.JoinHostPort(host, strconv.Itoa(int(targetPort)))

	if !p.store.Load().HasHostBinding("https", host, targetPort) {
		upConn, dialErr := p.dialContext(ctx, "tcp", targetAddr)
		if dialErr != nil {
			return
		}
		spliceConns(replayedConn, upConn)
		return
	}

	p.serveTLSStream(ctx, replayedConn, host, targetPort, targetAddr)
}

func (p *Proxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := extractHostAndPort(r, "https")
	if err != nil || host == "" {
		http.Error(w, "invalid CONNECT authority", http.StatusBadRequest)
		return
	}
	targetAddr := net.JoinHostPort(host, strconv.Itoa(int(port)))

	if !p.store.Load().HasHostBinding("https", host, port) {
		p.spliceConnectTunnel(w, r, targetAddr)
		return
	}

	rawConn, err := hijackTunnel(w)
	if err != nil {
		return
	}
	defer func() { _ = rawConn.Close() }()

	p.serveTLSStream(r.Context(), rawConn, host, port, targetAddr)
}

func (p *Proxy) spliceConnectTunnel(w http.ResponseWriter, r *http.Request, targetAddr string) {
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
	spliceConns(clientConn, upConn)
}

func spliceConns(clientConn, upConn net.Conn) {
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

func (p *Proxy) serveTLSStream(ctx context.Context, rawConn net.Conn, tunnelHost string, tunnelPort int32, tunnelAddr string) {
	leafCert, err := p.ca.CertificateForHost(tunnelHost)
	if err != nil {
		return
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if hello.ServerName != "" && normalizeHost(hello.ServerName) != tunnelHost {
				return nil, fmt.Errorf("%w: SNI %q != tunnel host %q", ErrHostMismatch, hello.ServerName, tunnelHost)
			}
			return leafCert, nil
		},
	}

	tlsConn := tls.Server(rawConn, tlsCfg)
	defer func() { _ = tlsConn.Close() }()

	handshakeCtx, cancel := context.WithTimeout(ctx, defaultTLSHandshakeTimeout)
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

		// If the host lost all active bindings while this decrypted connection was open,
		// close the connection when idle or ensure no retired credentials can be injected.
		shouldClose := p.serveInterceptedRequest(ctx, tlsConn, innerReq, tunnelHost, tunnelPort, tunnelAddr)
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
	if strings.TrimSpace(innerReq.Host) == "" && innerReq.ProtoAtLeast(1, 1) {
		writeSimpleError(tlsConn, innerReq.ProtoMajor, innerReq.ProtoMinor, http.StatusBadRequest, "missing Host header")
		return true
	}
	if innerReq.Host != "" {
		reqHost, reqPort, err := parseAuthorityHostAndPort(innerReq.Host, "https")
		if err != nil || reqHost != tunnelHost || reqPort != tunnelPort {
			writeSimpleError(tlsConn, innerReq.ProtoMajor, innerReq.ProtoMinor, http.StatusMisdirectedRequest, "inner Host header does not match tunnel authority")
			return true
		}
	}

	bodyTracker := trackBodyEOF(innerReq.Body)
	outReq := innerReq.Clone(parentCtx)
	outReq.Body = bodyTracker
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

	snap := p.store.Load()
	if status, msg := p.applyBindingToRequest(snap, outReq, "https", tunnelHost, tunnelPort); status != 0 {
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

	snap.RedactResponseHeaders(resp.Header)

	// Close the tunnel if the request body was not fully drained (e.g. early upstream 302/401)
	// to prevent remaining body bytes from desynchronizing the next keep-alive request.
	unconsumedBody := innerReq.ContentLength != 0 && !bodyTracker.sawEOF.Load()
	if unconsumedBody {
		resp.Close = true
	}
	if err := resp.Write(tlsConn); err != nil {
		return true
	}
	return innerReq.Close || resp.Close || unconsumedBody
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

	snap := p.store.Load()
	if status, msg := p.applyBindingToRequest(snap, outReq, "http", host, port); status != 0 {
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
	snap.RedactResponseHeaders(resp.Header)
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (p *Proxy) applyBindingToRequest(snap *Snapshot, outReq *http.Request, scheme, host string, port int32) (int, string) {
	res, matched, err := snap.Match(MatchTarget{
		Scheme:  scheme,
		Host:    host,
		Port:    port,
		Method:  outReq.Method,
		Path:    outReq.URL.Path,
		RawPath: outReq.URL.RawPath,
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

// peekTLSClientHelloSNI reads the initial TLS handshake record without consuming it from the returned net.Conn,
// extracting the server_name extension (RFC 6066) if present.
func peekTLSClientHelloSNI(conn net.Conn) (string, net.Conn, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return "", nil, err
	}
	// TLS record type 0x16 == Handshake.
	if hdr[0] != 0x16 {
		return "", nil, errors.New("not a TLS handshake record")
	}
	recLen := int(binary.BigEndian.Uint16(hdr[3:5]))
	if recLen <= 0 || recLen > maxTLSClientHelloRecordBytes {
		return "", nil, errors.New("invalid TLS ClientHello record length")
	}
	payload := make([]byte, recLen)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return "", nil, err
	}

	raw := make([]byte, 5+recLen)
	copy(raw[:5], hdr[:])
	copy(raw[5:], payload)
	replayed := &prefixedConn{
		Conn:   conn,
		reader: io.MultiReader(bytes.NewReader(raw), conn),
	}

	sni := parseClientHelloSNI(payload)
	return sni, replayed, nil
}

func parseClientHelloSNI(b []byte) string {
	// Handshake message: type (1, ClientHello == 0x01) + uint24 length + version (2) + random (32).
	if len(b) < 4+2+32 || b[0] != 0x01 {
		return ""
	}
	msgLen := int(b[1])<<16 | int(b[2])<<8 | int(b[3])
	if msgLen+4 > len(b) {
		return ""
	}
	b = b[4 : 4+msgLen]
	pos := 2 + 32

	// Session ID (1-byte length).
	if pos+1 > len(b) {
		return ""
	}
	sidLen := int(b[pos])
	pos += 1 + sidLen

	// Cipher Suites (2-byte length).
	if pos+2 > len(b) {
		return ""
	}
	csLen := int(binary.BigEndian.Uint16(b[pos : pos+2]))
	pos += 2 + csLen

	// Compression Methods (1-byte length).
	if pos+1 > len(b) {
		return ""
	}
	compLen := int(b[pos])
	pos += 1 + compLen

	// Extensions (2-byte total length).
	if pos+2 > len(b) {
		return ""
	}
	extTotal := int(binary.BigEndian.Uint16(b[pos : pos+2]))
	pos += 2
	if pos+extTotal > len(b) {
		return ""
	}
	exts := b[pos : pos+extTotal]

	for len(exts) >= 4 {
		extType := binary.BigEndian.Uint16(exts[0:2])
		extLen := int(binary.BigEndian.Uint16(exts[2:4]))
		exts = exts[4:]
		if extLen > len(exts) {
			return ""
		}
		extData := exts[:extLen]
		exts = exts[extLen:]

		// Extension 0x0000 == server_name.
		if extType != 0x0000 || len(extData) < 2 {
			continue
		}
		listLen := int(binary.BigEndian.Uint16(extData[0:2]))
		extData = extData[2:]
		if listLen > len(extData) {
			return ""
		}
		names := extData[:listLen]
		for len(names) >= 3 {
			nameType := names[0]
			nameLen := int(binary.BigEndian.Uint16(names[1:3]))
			names = names[3:]
			if nameLen > len(names) {
				return ""
			}
			if nameType == 0x00 {
				return string(names[:nameLen])
			}
			names = names[nameLen:]
		}
	}
	return ""
}

type eofTrackingReadCloser struct {
	io.ReadCloser
	sawEOF atomic.Bool
}

func trackBodyEOF(rc io.ReadCloser) *eofTrackingReadCloser {
	if rc == nil || rc == http.NoBody {
		t := &eofTrackingReadCloser{ReadCloser: http.NoBody}
		t.sawEOF.Store(true)
		return t
	}
	return &eofTrackingReadCloser{ReadCloser: rc}
}

func (t *eofTrackingReadCloser) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		t.sawEOF.Store(true)
	}
	return n, err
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
