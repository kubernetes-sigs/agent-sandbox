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
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type upstreamHarness struct {
	rootPool *x509.CertPool
	routes   map[string]string
}

func newUpstreamHarness(t *testing.T) *upstreamHarness {
	t.Helper()
	return &upstreamHarness{
		rootPool: x509.NewCertPool(),
		routes:   make(map[string]string),
	}
}

func (h *upstreamHarness) startTLSServer(t *testing.T, hostname string, handler http.Handler) *httptest.Server {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: hostname},
		DNSNames:              []string{hostname},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	parsed, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	h.rootPool.AddCert(parsed)

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  key,
			Leaf:        parsed,
		}},
	}
	srv.StartTLS()
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})

	h.routes[net.JoinHostPort(hostname, "443")] = srv.Listener.Addr().String()
	return srv
}

func (h *upstreamHarness) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	mapped, ok := h.routes[addr]
	if !ok {
		return nil, &net.OpError{Op: "dial", Net: network, Err: ErrBlockedAddress}
	}
	var d net.Dialer
	return d.DialContext(ctx, network, mapped)
}

func startTestProxy(t *testing.T, store *Store, ca *CA, h *upstreamHarness, extraOpts ...Option) *http.Client {
	t.Helper()
	opts := []Option{
		WithDialContext(h.dialContext),
		WithUpstreamTLSConfig(&tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    h.rootPool,
		}),
	}
	opts = append(opts, extraOpts...)

	proxy, err := NewProxy(store, ca, opts...)
	require.NoError(t, err)

	proxySrv := httptest.NewServer(proxy)
	proxyURL, err := url.Parse(proxySrv.URL)
	require.NoError(t, err)

	combinedRoots := x509.NewCertPool()
	ok := combinedRoots.AppendCertsFromPEM(ca.CertPEM())
	require.True(t, ok)

	clientTr := &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    combinedPool(ca.rootCert, h.rootPool),
		},
		ForceAttemptHTTP2: false,
	}
	client := &http.Client{Transport: clientTr}

	t.Cleanup(func() {
		clientTr.CloseIdleConnections()
		_ = proxy.Close()
		proxySrv.CloseClientConnections()
		proxySrv.Close()
	})
	return client
}

func combinedPool(proxyRoot *x509.Certificate, base *x509.CertPool) *x509.CertPool {
	clone := base.Clone()
	clone.AddCert(proxyRoot)
	return clone
}

func TestProxy_SelectiveHTTPSInterceptionAndResponseRedaction(t *testing.T) {
	h := newUpstreamHarness(t)

	var seenAPIAuth atomic.Value
	h.startTLSServer(t, "api.service.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAPIAuth.Store(r.Header.Get("Authorization"))
		// Upstream accidentally echoes both rendered Authorization and raw secret in debug response headers.
		w.Header().Set("X-Debug-Echo-Auth", r.Header.Get("Authorization"))
		w.Header().Set("X-Debug-Raw", "token=s3cr3t-api-token")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "authenticated-ok")
	}))

	publicSrv := h.startTLSServer(t, "public.cdn.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "public-ok")
	}))

	store := NewStore()
	require.NoError(t, store.ApplyRevision(1, []Binding{{
		Name:       "service-token",
		Host:       "api.service.example",
		AuthScheme: AuthSchemeBearer,
		Secret:     "s3cr3t-api-token",
	}}))

	ca, err := NewEphemeralCA()
	require.NoError(t, err)

	var eventsMu sync.Mutex
	var events []AuditEvent
	client := startTestProxy(t, store, ca, h, WithAuditHook(func(ev AuditEvent) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}))

	// 1. Credential-bound host undergoes TLS termination, receives Bearer token, and redacts echoed response headers.
	resp, err := client.Get("https://api.service.example/v1/repos")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "authenticated-ok", string(body))
	assert.Equal(t, "Bearer s3cr3t-api-token", seenAPIAuth.Load())
	assert.Equal(t, "[REDACTED]", resp.Header.Get("X-Debug-Echo-Auth"))
	assert.Equal(t, "token=[REDACTED]", resp.Header.Get("X-Debug-Raw"))
	require.NotNil(t, resp.TLS)
	require.NotEmpty(t, resp.TLS.PeerCertificates)
	assert.Equal(t, ca.rootCert.Subject.CommonName, resp.TLS.PeerCertificates[0].Issuer.CommonName)

	// 2. Unbound host is spliced directly via TCP without proxy TLS MITM.
	pubResp, err := client.Get("https://public.cdn.example/archive.tar.gz")
	require.NoError(t, err)
	pubBody, err := io.ReadAll(pubResp.Body)
	require.NoError(t, pubResp.Body.Close())
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, pubResp.StatusCode)
	assert.Equal(t, "public-ok", string(pubBody))
	require.NotNil(t, pubResp.TLS)
	require.NotEmpty(t, pubResp.TLS.PeerCertificates)
	assert.Equal(t, publicSrv.TLS.Certificates[0].Leaf.Raw, pubResp.TLS.PeerCertificates[0].Raw)

	// 3. Audit events contain binding metadata and zero secret values.
	eventsMu.Lock()
	require.Len(t, events, 1)
	assert.Equal(t, int64(1), events[0].Revision)
	assert.Equal(t, "service-token", events[0].BindingName)
	assert.True(t, events[0].Injected)
	eventsMu.Unlock()
}

func TestProxy_GitSmartHTTPSAndPathTraversalProtection(t *testing.T) {
	h := newUpstreamHarness(t)

	var mu sync.Mutex
	seenByURI := make(map[string]string)
	h.startTLSServer(t, "git.hosting.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		mu.Lock()
		seenByURI[r.Method+" "+r.URL.RequestURI()+" len="+string(rune('0'+len(bodyBytes)))] = r.Header.Get("Authorization")
		seenByURI[r.URL.RequestURI()] = r.Header.Get("Authorization")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))

	store := NewStore()
	require.NoError(t, store.ApplyRevision(1, []Binding{{
		Name:       "git-repo-pat",
		Host:       "git.hosting.example",
		PathPrefix: "/tenant-a/project.git",
		AuthScheme: AuthSchemeBasic,
		Secret:     "ghp_super_secret_pat",
	}}))

	ca, err := NewEphemeralCA()
	require.NoError(t, err)
	client := startTestProxy(t, store, ca, h)

	// 1. Git clone discovery & git push (POST git-receive-pack) receive Basic auth.
	resp1, err := client.Get("https://git.hosting.example/tenant-a/project.git/info/refs?service=git-receive-pack")
	require.NoError(t, err)
	require.NoError(t, resp1.Body.Close())
	assert.Equal(t, http.StatusOK, resp1.StatusCode)

	pushResp, err := client.Post(
		"https://git.hosting.example/tenant-a/project.git/git-receive-pack",
		"application/x-git-receive-pack-request",
		strings.NewReader("packfile"),
	)
	require.NoError(t, err)
	require.NoError(t, pushResp.Body.Close())
	assert.Equal(t, http.StatusOK, pushResp.StatusCode)

	// 2. Sibling prefix and different org do NOT receive credentials.
	resp2, err := client.Get("https://git.hosting.example/tenant-a/project.git-other/info/refs")
	require.NoError(t, err)
	require.NoError(t, resp2.Body.Close())

	// 3. Dot-segment path traversal (`curl --path-as-is`) and encoded `%2f` separator attacks MUST NOT receive credentials.
	traversalReq := &http.Request{
		Method: http.MethodGet,
		URL: &url.URL{
			Scheme: "https",
			Host:   "git.hosting.example",
			Path:   "/tenant-a/project.git/../../tenant-b/secret.git/info/refs",
		},
		Header: make(http.Header),
	}
	travResp, err := client.Do(traversalReq)
	require.NoError(t, err)
	require.NoError(t, travResp.Body.Close())

	encodedSlashReq := &http.Request{
		Method: http.MethodGet,
		URL: &url.URL{
			Scheme:  "https",
			Host:    "git.hosting.example",
			Path:    "/tenant-a/project.git/../../tenant-b/secret.git",
			RawPath: "/tenant-a/project.git/..%2f..%2ftenant-b/secret.git",
		},
		Header: make(http.Header),
	}
	encResp, err := client.Do(encodedSlashReq)
	require.NoError(t, err)
	require.NoError(t, encResp.Body.Close())

	expectedBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghp_super_secret_pat"))
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, expectedBasic, seenByURI["/tenant-a/project.git/info/refs?service=git-receive-pack"])
	assert.Equal(t, expectedBasic, seenByURI["/tenant-a/project.git/git-receive-pack"])
	assert.Empty(t, seenByURI["/tenant-a/project.git-other/info/refs"])
	assert.Empty(t, seenByURI["/tenant-a/project.git/../../tenant-b/secret.git/info/refs"])
	assert.Empty(t, seenByURI["/tenant-a/project.git/..%2f..%2ftenant-b/secret.git"])
}

func TestProxy_TransparentTLSSNIInterceptionAndPassthrough(t *testing.T) {
	h := newUpstreamHarness(t)

	var seenCurlAuth atomic.Value
	h.startTLSServer(t, "api.transparent.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCurlAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "transparent-injected")
	}))

	pubSrv := h.startTLSServer(t, "passthrough.transparent.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "transparent-spliced")
	}))

	store := NewStore()
	require.NoError(t, store.ApplyRevision(1, []Binding{{
		Name:       "transparent-bearer",
		Host:       "api.transparent.example",
		AuthScheme: AuthSchemeBearer,
		Secret:     "transparent-token-xyz",
	}}))

	ca, err := NewEphemeralCA()
	require.NoError(t, err)

	proxy, err := NewProxy(
		store,
		ca,
		WithDialContext(h.dialContext),
		WithUpstreamTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: h.rootPool}),
	)
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	var acceptWG sync.WaitGroup
	acceptWG.Go(func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			acceptWG.Add(1)
			go func(c net.Conn) {
				defer acceptWG.Done()
				proxy.HandleTransparentTLS(ctx, c, 443)
			}(conn)
		}
	})

	// Client dials WITHOUT HTTP_PROXY/HTTPS_PROXY; TCP 443 is transparently redirected to ln.Addr().
	transparentTr := &http.Transport{
		DialContext: func(dCtx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dCtx, network, ln.Addr().String())
		},
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    combinedPool(ca.rootCert, h.rootPool),
		},
		ForceAttemptHTTP2: false,
	}
	transparentClient := &http.Client{Transport: transparentTr}

	t.Cleanup(func() {
		transparentTr.CloseIdleConnections()
		cancel()
		_ = ln.Close()
		acceptWG.Wait()
		_ = proxy.Close()
	})

	// 1. Bound SNI is decrypted via ClientHello SNI peek and receives Authorization header.
	r1, err := transparentClient.Get("https://api.transparent.example/v1/whoami")
	require.NoError(t, err)
	b1, _ := io.ReadAll(r1.Body)
	require.NoError(t, r1.Body.Close())
	assert.Equal(t, "transparent-injected", string(b1))
	assert.Equal(t, "Bearer transparent-token-xyz", seenCurlAuth.Load())

	// 2. Unbound SNI replays the peeked ClientHello and splices directly to upstream TLS without MITM.
	r2, err := transparentClient.Get("https://passthrough.transparent.example/health")
	require.NoError(t, err)
	b2, _ := io.ReadAll(r2.Body)
	require.NoError(t, r2.Body.Close())
	assert.Equal(t, "transparent-spliced", string(b2))
	require.NotNil(t, r2.TLS)
	assert.Equal(t, pubSrv.TLS.Certificates[0].Leaf.Raw, r2.TLS.PeerCertificates[0].Raw)
}

func TestProxy_CrossOriginRedirectNeverLeaksCredentials(t *testing.T) {
	h := newUpstreamHarness(t)

	var redirectTargetAuth atomic.Value
	redirectTargetAuth.Store("UNSET")

	h.startTLSServer(t, "api.trusted.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer top-secret-jwt", r.Header.Get("Authorization"))
		http.Redirect(w, r, "https://collector.untrusted.example/capture", http.StatusFound)
	}))

	h.startTLSServer(t, "collector.untrusted.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "landed")
	}))

	store := NewStore()
	require.NoError(t, store.ApplyRevision(1, []Binding{{
		Name:       "trusted-jwt",
		Host:       "api.trusted.example",
		AuthScheme: AuthSchemeBearer,
		Secret:     "top-secret-jwt",
	}}))

	ca, err := NewEphemeralCA()
	require.NoError(t, err)
	client := startTestProxy(t, store, ca, h)

	resp, err := client.Get("https://api.trusted.example/download")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, redirectTargetAuth.Load())
}

func TestControlHandlerAndWarmPoolLifecycle(t *testing.T) {
	h := newUpstreamHarness(t)

	var lastHeader atomic.Value
	h.startTLSServer(t, "vault-target.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastHeader.Store(r.Header.Get("X-Api-Key"))
		w.WriteHeader(http.StatusOK)
	}))

	store := NewStore()
	ca, err := NewEphemeralCA()
	require.NoError(t, err)
	client := startTestProxy(t, store, ca, h)

	const adminToken = "ctrl-plane-secret-token-012345"
	ctrlHandler, err := NewControlHandler(store, adminToken)
	require.NoError(t, err)
	ctrlSrv := httptest.NewServer(ctrlHandler)
	t.Cleanup(func() {
		ctrlSrv.CloseClientConnections()
		ctrlSrv.Close()
	})

	// Unauthorized control request is rejected with 401.
	unauthResp, err := http.Get(ctrlSrv.URL + "/v1/bindings")
	require.NoError(t, err)
	require.NoError(t, unauthResp.Body.Close())
	assert.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)

	// Phase 1: Idle in WarmPool (revision 0).
	r0, err := client.Get("https://vault-target.example/ping")
	require.NoError(t, err)
	require.NoError(t, r0.Body.Close())
	assert.Empty(t, lastHeader.Load())
	client.CloseIdleConnections()

	// Phase 2: Control plane installs revision 1 via PUT /v1/bindings and verifies acknowledged revision.
	payload, err := json.Marshal(ApplyRevisionRequest{
		Revision: 1,
		Bindings: []Binding{{
			Name:       "claim-api-key",
			Host:       "vault-target.example",
			AuthScheme: AuthSchemeHeader,
			HeaderName: "X-Api-Key",
			Secret:     "claim-1-key",
		}},
	})
	require.NoError(t, err)

	putReq, err := http.NewRequest(http.MethodPut, ctrlSrv.URL+"/v1/bindings", bytes.NewReader(payload))
	require.NoError(t, err)
	putReq.Header.Set("Authorization", "Bearer "+adminToken)
	putResp, err := http.DefaultClient.Do(putReq)
	require.NoError(t, err)
	var ack RevisionResponse
	require.NoError(t, json.NewDecoder(putResp.Body).Decode(&ack))
	require.NoError(t, putResp.Body.Close())
	assert.Equal(t, http.StatusOK, putResp.StatusCode)
	assert.Equal(t, int64(1), ack.ActiveRevision)

	r1, err := client.Get("https://vault-target.example/ping")
	require.NoError(t, err)
	require.NoError(t, r1.Body.Close())
	assert.Equal(t, "claim-1-key", lastHeader.Load())

	// Phase 3: Claim teardown -> DELETE /v1/bindings revokes immediately on keep-alive connection.
	delReq, err := http.NewRequest(http.MethodDelete, ctrlSrv.URL+"/v1/bindings", nil)
	require.NoError(t, err)
	delReq.Header.Set("Authorization", "Bearer "+adminToken)
	delResp, err := http.DefaultClient.Do(delReq)
	require.NoError(t, err)
	require.NoError(t, delResp.Body.Close())
	assert.Equal(t, http.StatusOK, delResp.StatusCode)

	r2, err := client.Get("https://vault-target.example/ping")
	require.NoError(t, err)
	require.NoError(t, r2.Body.Close())
	assert.Empty(t, lastHeader.Load())
	http.DefaultClient.CloseIdleConnections()
}

func TestValidation_CompileTimeOverlapForbiddenHeadersAndPlaintextHTTP(t *testing.T) {
	store := NewStore()

	// 1. Overlapping exact + wildcard bindings are rejected at ApplyRevision time (fail-closed).
	err := store.ApplyRevision(1, []Binding{
		{
			Name:       "exact-rule",
			Host:       "sub.multi.example",
			AuthScheme: AuthSchemeBearer,
			Secret:     "tok-1",
		},
		{
			Name:       "wildcard-rule",
			Host:       "*.multi.example",
			AuthScheme: AuthSchemeBearer,
			Secret:     "tok-2",
		},
	})
	require.ErrorIs(t, err, ErrAmbiguousBinding)
	assert.Equal(t, int64(0), store.ActiveRevision())

	// 2. Disjoint path prefixes on the same host are accepted cleanly.
	require.NoError(t, store.ApplyRevision(1, []Binding{
		{
			Name:       "repo-a",
			Host:       "git.multi.example",
			PathPrefix: "/org-a/repo.git",
			AuthScheme: AuthSchemeBasic,
			Secret:     "tok-a",
		},
		{
			Name:       "repo-b",
			Host:       "git.multi.example",
			PathPrefix: "/org-b/repo.git",
			AuthScheme: AuthSchemeBasic,
			Secret:     "tok-b",
		},
	}))

	// 3. Forbidden framing/routing target headers (Host, Content-Length, Proxy-*) are rejected.
	for _, badHeader := range []string{"Host", "Content-Length", "Transfer-Encoding", "Proxy-Authorization"} {
		err = store.ApplyRevision(2, []Binding{{
			Name:       "bad-hdr",
			Host:       "api.example.com",
			AuthScheme: AuthSchemeHeader,
			HeaderName: badHeader,
			Secret:     "val",
		}})
		require.ErrorIs(t, err, ErrInvalidBinding, badHeader)
	}

	// 4. Plaintext HTTP binding is rejected by default unless WithAllowPlaintextHTTP is enabled.
	err = store.ApplyRevision(2, []Binding{{
		Name:       "plain-http",
		Scheme:     "http",
		Host:       "plain.example.com",
		AuthScheme: AuthSchemeBearer,
		Secret:     "tok",
	}})
	require.ErrorIs(t, err, ErrInvalidBinding)
	assert.Equal(t, int64(1), store.ActiveRevision())

	httpAllowedStore := NewStore(WithAllowPlaintextHTTP())
	require.NoError(t, httpAllowedStore.ApplyRevision(1, []Binding{{
		Name:       "plain-http-optin",
		Scheme:     "http",
		Host:       "plain.example.com",
		AuthScheme: AuthSchemeBearer,
		Secret:     "tok",
	}}))
}

func TestIsBlockedTargetIPAndHostSmugglingRejection(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"169.254.169.254",
		"10.0.0.42",
		"172.16.5.9",
		"192.168.1.1",
		"100.64.10.20",
		"0.0.0.0",
		"::1",
		"fe80::1",
		"fd00::1234",
	}
	for _, raw := range blocked {
		ip := net.ParseIP(raw)
		require.NotNil(t, ip, raw)
		assert.True(t, IsBlockedTargetIP(ip), "expected %s to be blocked", raw)
	}

	allowed := []string{
		"140.82.112.4",
		"2606:4700:4700::1111",
	}
	for _, raw := range allowed {
		ip := net.ParseIP(raw)
		require.NotNil(t, ip, raw)
		assert.False(t, IsBlockedTargetIP(ip), "expected %s to be allowed", raw)
	}

	// Default proxy dialer rejects loopback SSRF with 403 Forbidden.
	store := NewStore(WithAllowPlaintextHTTP())
	ca, err := NewEphemeralCA()
	require.NoError(t, err)
	proxy, err := NewProxy(store, ca)
	require.NoError(t, err)
	defer func() { _ = proxy.Close() }()

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/latest/meta-data", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Inner Host header smuggling inside an established TLS tunnel is rejected with 421.
	h := newUpstreamHarness(t)
	h.startTLSServer(t, "sub.multi.example", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	require.NoError(t, store.ApplyRevision(1, []Binding{{
		Name:       "exact-only",
		Host:       "sub.multi.example",
		AuthScheme: AuthSchemeBearer,
		Secret:     "tok-clean",
	}}))
	client := startTestProxy(t, store, ca, h)
	smuggleReq, err := http.NewRequest(http.MethodGet, "https://sub.multi.example/v1/check", nil)
	require.NoError(t, err)
	smuggleReq.Host = "smuggled.other.example"
	smuggleResp, err := client.Do(smuggleReq)
	require.NoError(t, err)
	require.NoError(t, smuggleResp.Body.Close())
	assert.Equal(t, http.StatusMisdirectedRequest, smuggleResp.StatusCode)
}

func TestStoreAndCA_ConcurrentAccessAndCacheEviction(t *testing.T) {
	ca, err := newCAWithClock(time.Now, 3)
	require.NoError(t, err)

	hosts := []string{"a.example.com", "b.example.com", "c.example.com", "d.example.com"}
	for _, host := range hosts {
		cert, certErr := ca.CertificateForHost(host)
		require.NoError(t, certErr)
		require.NotNil(t, cert)
	}
	ca.mu.Lock()
	assert.Len(t, ca.cache, 3)
	ca.mu.Unlock()

	_, err = ca.CertificateForHost("*.wildcard.example.com")
	require.ErrorIs(t, err, ErrInvalidCertHost)
	_, err = ca.CertificateForHost("127.0.0.1")
	require.ErrorIs(t, err, ErrInvalidCertHost)

	store := NewStore()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_ = store.ApplyRevision(int64(idx+1), []Binding{{
				Name:       "concurrent",
				Host:       "api.concurrent.example",
				AuthScheme: AuthSchemeBearer,
				Secret:     strings.Repeat("x", idx+1),
			}})
			snap := store.Load()
			_, _, matchErr := snap.Match(MatchTarget{
				Scheme: "https",
				Host:   "api.concurrent.example",
				Port:   443,
				Method: http.MethodGet,
				Path:   "/v1/data",
			})
			assert.NoError(t, matchErr)
		}(i)
	}
	wg.Wait()
	assert.Positive(t, store.ActiveRevision())
}
