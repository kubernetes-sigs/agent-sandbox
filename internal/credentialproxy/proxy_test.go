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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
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

func TestProxy_SelectiveHTTPSInterceptionAndPassthrough(t *testing.T) {
	h := newUpstreamHarness(t)

	var seenAPIAuth atomic.Value
	h.startTLSServer(t, "api.service.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAPIAuth.Store(r.Header.Get("Authorization"))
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

	// 1. Credential-bound host undergoes TLS termination and receives Bearer token.
	resp, err := client.Get("https://api.service.example/v1/repos")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "authenticated-ok", string(body))
	assert.Equal(t, "Bearer s3cr3t-api-token", seenAPIAuth.Load())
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

func TestProxy_GitSmartHTTPSPathScopedInjection(t *testing.T) {
	h := newUpstreamHarness(t)

	var mu sync.Mutex
	seenByPath := make(map[string]string)
	h.startTLSServer(t, "git.hosting.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenByPath[r.URL.Path] = r.Header.Get("Authorization")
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

	// Matching repository smart-HTTP endpoint receives Basic x-access-token:<pat>.
	resp1, err := client.Get("https://git.hosting.example/tenant-a/project.git/info/refs?service=git-upload-pack")
	require.NoError(t, err)
	require.NoError(t, resp1.Body.Close())
	assert.Equal(t, http.StatusOK, resp1.StatusCode)

	// Sibling prefix "/tenant-a/project.git-other" and different org must NOT receive credentials.
	resp2, err := client.Get("https://git.hosting.example/tenant-a/project.git-other/info/refs")
	require.NoError(t, err)
	require.NoError(t, resp2.Body.Close())

	resp3, err := client.Get("https://git.hosting.example/tenant-b/other.git/info/refs")
	require.NoError(t, err)
	require.NoError(t, resp3.Body.Close())

	expectedBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghp_super_secret_pat"))
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, expectedBasic, seenByPath["/tenant-a/project.git/info/refs"])
	assert.Empty(t, seenByPath["/tenant-a/project.git-other/info/refs"])
	assert.Empty(t, seenByPath["/tenant-b/other.git/info/refs"])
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

func TestProxy_WarmPoolLifecycleAndFailClosedRevisions(t *testing.T) {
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

	// Phase 1: Idle in WarmPool (revision 0) — request passes without secret.
	assert.Equal(t, int64(0), store.ActiveRevision())
	r0, err := client.Get("https://vault-target.example/ping")
	require.NoError(t, err)
	require.NoError(t, r0.Body.Close())
	assert.Empty(t, lastHeader.Load())
	client.CloseIdleConnections()

	// Phase 2: SandboxClaim binds revision 1 — credential injection becomes active.
	require.NoError(t, store.ApplyRevision(1, []Binding{{
		Name:       "claim-api-key",
		Host:       "vault-target.example",
		AuthScheme: AuthSchemeHeader,
		HeaderName: "X-Api-Key",
		Secret:     "claim-1-key",
	}}))
	assert.Equal(t, int64(1), store.ActiveRevision())

	r1, err := client.Get("https://vault-target.example/ping")
	require.NoError(t, err)
	require.NoError(t, r1.Body.Close())
	assert.Equal(t, "claim-1-key", lastHeader.Load())

	// Phase 3: Invalid revision 2 fails closed; revision 1 remains intact.
	err = store.ApplyRevision(2, []Binding{{
		Name:       "broken",
		Host:       "vault-target.example",
		AuthScheme: AuthSchemeUnspecified,
		Secret:     "bad",
	}})
	require.ErrorIs(t, err, ErrInvalidBinding)
	assert.Equal(t, int64(1), store.ActiveRevision())

	// Stale revision is also rejected.
	err = store.ApplyRevision(1, nil)
	require.ErrorIs(t, err, ErrStaleRevision)

	// Phase 4: Claim expires -> RevokeAll immediately stops injecting even on an existing keep-alive connection.
	store.RevokeAll()
	assert.Equal(t, int64(0), store.ActiveRevision())

	r2, err := client.Get("https://vault-target.example/ping")
	require.NoError(t, err)
	require.NoError(t, r2.Body.Close())
	assert.Empty(t, lastHeader.Load())
}

func TestIsBlockedTargetIP_BlocksPrivateAndMetadataRanges(t *testing.T) {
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
	store := NewStore()
	ca, err := NewEphemeralCA()
	require.NoError(t, err)
	proxy, err := NewProxy(store, ca)
	require.NoError(t, err)
	defer func() { _ = proxy.Close() }()

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/latest/meta-data", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestProxy_AmbiguousBindingsFailClosedAndHostMismatchRejected(t *testing.T) {
	h := newUpstreamHarness(t)
	var upstreamHit atomic.Bool
	h.startTLSServer(t, "sub.multi.example", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))

	store := NewStore()
	// Exact host and wildcard host both matching the same request must fail closed with 502.
	require.NoError(t, store.ApplyRevision(1, []Binding{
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
	}))

	ca, err := NewEphemeralCA()
	require.NoError(t, err)
	client := startTestProxy(t, store, ca, h)

	resp, err := client.Get("https://sub.multi.example/v1/check")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.False(t, upstreamHit.Load())
	assert.NotContains(t, string(body), "tok-1")
	assert.NotContains(t, string(body), "tok-2")

	// Inner Host header smuggling inside an established TLS tunnel is rejected with 421.
	require.NoError(t, store.ApplyRevision(2, []Binding{{
		Name:       "exact-only",
		Host:       "sub.multi.example",
		AuthScheme: AuthSchemeBearer,
		Secret:     "tok-clean",
	}}))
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
