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
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/cert"
	clocktesting "k8s.io/utils/clock/testing"

	"sigs.k8s.io/agent-sandbox/sandbox-router/authz"
	"sigs.k8s.io/agent-sandbox/sandbox-router/cache"
	"sigs.k8s.io/agent-sandbox/sandbox-router/config"
)

func TestPreviewUID(t *testing.T) {
	const domain = "preview.example.test"
	for _, tc := range []struct {
		host           string
		uid            types.UID
		matched, valid bool
	}{
		{"sandbox-a.preview.example.test:443", "sandbox-a", true, true},
		{"Sandbox-A.preview.example.test", "sandbox-a", true, true},
		{"preview.example.test", "", true, false},
		{"extra.sandbox-a.preview.example.test", "", true, false},
		{"sandbox-a.preview.example.test:abc", "", true, false},
		{"sandbox-a.preview.example.test.", "", true, false},
		{"irrelevant.example.test", "", false, false},
		{"sandbox-a.preview.example.test.evil.test", "", false, false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			uid, matched, valid := previewUID(tc.host, domain)
			require.Equal(t, tc.uid, uid)
			require.Equal(t, tc.matched, matched)
			require.Equal(t, tc.valid, valid)
		})
	}
}

func TestRefreshPreviewLease(t *testing.T) {
	entry := cache.Entry{SandboxUID: "sandbox", PodUID: "pod", PodIP: "10.0.0.1"}
	current := entry
	checks := 0
	leaseClock := clocktesting.NewFakeClock(time.Now())
	newExpiry := leaseClock.Now().Add(time.Minute)
	handler := &Handler{
		previewClock:  leaseClock,
		previewLookup: func(types.UID) (cache.Entry, bool) { return current, true },
		previewVerify: func(_ context.Context, checked cache.Entry) (time.Time, error) {
			require.Equal(t, entry, checked)
			checks++
			return newExpiry, nil
		},
	}

	expires, err := handler.refreshPreviewLease(t.Context(), entry, leaseClock.Now().Add(-time.Minute))
	require.NoError(t, err)
	require.Equal(t, newExpiry, expires)
	require.Equal(t, 1, checks)

	expires, err = handler.refreshPreviewLease(t.Context(), entry, expires)
	require.NoError(t, err)
	require.Equal(t, newExpiry, expires)
	require.Equal(t, 1, checks)

	current.PodUID = "replacement"
	_, err = handler.refreshPreviewLease(t.Context(), entry, expires)
	require.ErrorIs(t, err, errPreviewUnavailable)
	require.Equal(t, 1, checks)
}

func TestPreparePreviewResponseScopesBrowserHeaders(t *testing.T) {
	resp := &http.Response{Header: http.Header{
		"Clear-Site-Data": {`"cache"`},
		"Set-Cookie":      {"app=ok; Path=/"},
	}}
	require.NoError(t, preparePreviewResponse(resp))
	require.Empty(t, resp.Header.Get("Clear-Site-Data"))
	require.Equal(t, "app=ok; Path=/", resp.Header.Get("Set-Cookie"))
	require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
}

func TestPreviewCookieRequestPolicy(t *testing.T) {
	const origin = "https://a.preview.test"
	const sibling = "https://b.preview.test"
	tests := []struct {
		name, method, site, mode, dest, origin string
		upgrade, allowed                       bool
	}{
		{name: "local resource", method: http.MethodGet, site: "same-origin", mode: "no-cors", dest: "script", allowed: true},
		{name: "address bar", method: http.MethodGet, site: "none", mode: "navigate", dest: "document", allowed: true},
		{name: "link from another preview", method: http.MethodGet, site: "same-site", mode: "navigate", dest: "document", allowed: true},
		{name: "link from another site", method: http.MethodGet, site: "cross-site", mode: "navigate", dest: "document", allowed: true},
		{name: "non-document request from another preview", method: http.MethodGet, site: "same-site", dest: "image"},
		{name: "embedded navigation", method: http.MethodGet, site: "same-site", mode: "navigate", dest: "iframe"},
		{name: "non-navigation HEAD", method: http.MethodHead, site: "same-site"},
		{name: "origin fallback", method: http.MethodGet, origin: sibling},
		{name: "client without metadata", method: http.MethodGet, allowed: true},
		{name: "cross-origin state change", method: http.MethodPost, site: "same-site", origin: sibling},
		{name: "same-origin WebSocket", method: http.MethodGet, origin: origin, upgrade: true, allowed: true},
		{name: "cross-origin WebSocket", method: http.MethodGet, origin: sibling, upgrade: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(test.method, origin, nil)
			for key, value := range map[string]string{
				"Sec-Fetch-Site": test.site,
				"Sec-Fetch-Mode": test.mode,
				"Sec-Fetch-Dest": test.dest,
				"Origin":         test.origin,
			} {
				if value != "" {
					req.Header.Set(key, value)
				}
			}
			require.Equal(t, test.allowed, previewOriginAllowed(req, test.upgrade, origin))
		})
	}
}

func TestPreviewHTTPAndWebSocketRouting(t *testing.T) {
	const (
		domain          = "preview.example.test"
		hostA           = "sandbox-a." + domain
		hostB           = "sandbox-b." + domain
		replacementHost = "replacement-a." + domain
	)
	var backendRequests atomic.Int32
	var expireLeaseDuringHandshake atomic.Bool
	leaseClock := clocktesting.NewFakeClock(time.Now())
	const leaseDuration = time.Minute
	roots := x509.NewCertPool()
	backend := func(label, identity string) *httptest.Server {
		certPEM, keyPEM, err := cert.GenerateSelfSignedCertKey(identity, nil, nil)
		require.NoError(t, err)
		certificate, err := tls.X509KeyPair(certPEM, keyPEM)
		require.NoError(t, err)
		ca, err := x509.ParseCertificate(certificate.Certificate[1])
		require.NoError(t, err)
		roots.AddCert(ca)
		upgrader := websocket.Upgrader{}
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backendRequests.Add(1)
			if r.URL.Path == "/ws" {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.WriteMessage(websocket.TextMessage, []byte(label))
				return
			}
			w.Header().Add("Set-Cookie", previewCookieName+"=upstream; Path=/; Secure")
			w.Header().Add("Set-Cookie", "app=ok; Path=/")
			w.Header().Add("Set-Cookie", "shared=upstream; Domain=preview.example.test; Path=/")
			w.Header().Set("Access-Control-Allow-Origin", "https://"+hostB)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			fmt.Fprintf(w, "%s %s %s cookie=%s auth=%s", label, r.URL.RequestURI(), r.Header.Get("X-Forwarded-Proto"), r.Header.Get("Cookie"), r.Header.Get("Authorization"))
		}))
		server.TLS = &tls.Config{
			Certificates: []tls.Certificate{certificate},
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				if expireLeaseDuringHandshake.Swap(false) {
					leaseClock.Step(leaseDuration)
				}
				return &certificate, nil
			},
		}
		server.StartTLS()
		t.Cleanup(server.Close)
		return server
	}
	first := backend("first", "pod-a.sandbox-preview.internal")
	second := backend("second", "pod-b.sandbox-preview.internal")
	next := backend("replacement", "new-pod-a.sandbox-preview.internal")
	wildcard := backend("wildcard", "*.sandbox-preview.internal")
	targetPort := 8080
	sandboxA := cache.Entry{Namespace: "team", SandboxName: "one", SandboxUID: "sandbox-a", PodUID: "pod-a", PodIP: "10.9.0.1"}
	sandboxB := cache.Entry{Namespace: "team", SandboxName: "two", SandboxUID: "sandbox-b", PodUID: "pod-b", PodIP: "10.9.0.2"}
	var routesMu sync.RWMutex
	routes := map[types.UID]cache.Entry{sandboxA.SandboxUID: sandboxA, sandboxB.SandboxUID: sandboxB}
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	previewAuth, err := authz.NewScopedTokenAuthorizer(authz.ScopedTokenOptions{
		VerificationKeys: map[string]ed25519.PublicKey{"preview": publicKey},
		TokenLocations:   PreviewTokenLocations(),
		PreviewOnly:      true,
	})
	require.NoError(t, err)
	cfg := config.Defaults()
	cfg.PreviewDomain = domain
	cfg.PreviewPort = targetPort
	cfg.UpstreamMaxRetries = 0
	// A configured legacy path and CORS policy do not take over a preview host.
	cfg.PathRoutingPrefix = "/router"
	cfg.GRPCWebAllowedOrigins = []string{"https://" + hostB}
	var dialCalls atomic.Int32
	var dialFailure atomic.Bool
	var swappedPeer atomic.Int32
	var stallHandshake atomic.Bool
	stalledConn := make(chan net.Conn, 1)
	var replaceDuringDial atomic.Bool
	var invalidations atomic.Int32
	var checks atomic.Int32
	handler := NewHandler(Options{
		Config: &cfg, PreviewAuthorizer: previewAuth, PreviewRoots: roots, Cache: previewTestCache{invalidations: &invalidations},
		PreviewVerify: func(context.Context, cache.Entry) (time.Time, error) {
			checks.Add(1)
			return leaseClock.Now().Add(leaseDuration), nil
		},
		PreviewLookup: func(uid types.UID) (cache.Entry, bool) {
			routesMu.RLock()
			defer routesMu.RUnlock()
			entry, ok := routes[uid]
			return entry, ok
		},
	})
	handler.previewClock = leaseClock
	t.Cleanup(handler.Close)
	dialer := &net.Dialer{}
	handler.previewHTTPTransport.DialTLSContext = handler.verifiedPreviewDial(roots, func(ctx context.Context, network, address string) (net.Conn, error) {
		dialCalls.Add(1)
		if stallHandshake.Swap(false) {
			local, remote := net.Pipe()
			stalledConn <- remote
			return local, nil
		}
		if dialFailure.Load() {
			return nil, &net.OpError{Op: "dial", Err: syscall.ETIMEDOUT}
		}
		if replaceDuringDial.Swap(false) {
			routesMu.Lock()
			routes[sandboxA.SandboxUID] = cache.Entry{SandboxUID: sandboxA.SandboxUID}
			routesMu.Unlock()
		}
		switch address {
		case "10.9.0.1:8080":
			upstream := first
			switch swappedPeer.Load() {
			case 1:
				upstream = second
			case 2:
				upstream = wildcard
			}
			return dialer.DialContext(ctx, network, upstream.Listener.Addr().String())
		case "10.9.0.2:8080":
			return dialer.DialContext(ctx, network, second.Listener.Addr().String())
		case "10.9.0.3:8080":
			return dialer.DialContext(ctx, network, next.Listener.Addr().String())
		default:
			return nil, fmt.Errorf("unexpected preview backend %s", address)
		}
	})
	router := httptest.NewTLSServer(handler)
	t.Cleanup(router.Close)
	client := router.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	tokenFor := func(entry cache.Entry) string {
		t.Helper()
		token, err := authz.MintScopedTokenV2Preview(privateKey, "preview", entry.Namespace, entry.SandboxName, string(entry.SandboxUID), targetPort, time.Minute)
		require.NoError(t, err)
		return token
	}
	tokenA, tokenB := tokenFor(sandboxA), tokenFor(sandboxB)
	do := func(method, host, path, token, origin string, cookie *http.Cookie) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, router.URL+path, nil)
		require.NoError(t, err)
		req.Host = host
		req.Header.Set(HeaderSandboxPort, "12345")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if cookie != nil {
			req.AddCookie(cookie)
			req.AddCookie(&http.Cookie{Name: "app", Value: "ok"})
		}
		response, err := client.Do(req)
		require.NoError(t, err)
		bytes, err := io.ReadAll(response.Body)
		response.Body.Close()
		require.NoError(t, err)
		return response, string(bytes)
	}

	response, _ := do(http.MethodGet, hostA, "/?"+previewTokenParam+"="+url.QueryEscape(tokenA)+"&theme=dark", "", "", nil)
	require.Equal(t, http.StatusFound, response.StatusCode)
	require.Equal(t, "https://"+hostA+"/?theme=dark", response.Header.Get("Location"))
	require.Equal(t, "no-referrer", response.Header.Get("Referrer-Policy"))
	require.Len(t, response.Cookies(), 1)
	cookie := response.Cookies()[0]
	require.Equal(t, previewCookieName, cookie.Name)
	require.Empty(t, cookie.Domain)
	require.Equal(t, "/", cookie.Path)
	require.True(t, cookie.Secure && cookie.HttpOnly)

	response, body := do(http.MethodGet, hostA, "/assets/main%2Fpart.js?color=blue", "", "https://"+hostA, cookie)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "first /assets/main%2Fpart.js?color=blue https cookie=app=ok auth=", body)
	require.Empty(t, response.Header.Get("Access-Control-Allow-Origin"))
	require.Empty(t, response.Header.Get("Access-Control-Allow-Credentials"))
	require.Equal(t, []string{"app=ok; Path=/"}, response.Header.Values("Set-Cookie"))
	response, body = do(http.MethodGet, hostB, "/router/keep-this-path", tokenB, "", nil)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "second /router/keep-this-path https cookie= auth=", body)

	checksBeforeHandshake := checks.Load()
	expireLeaseDuringHandshake.Store(true)
	response, body = do(http.MethodGet, hostA, "/after-handshake", tokenA, "", nil)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "first /after-handshake https cookie= auth=", body)
	require.False(t, expireLeaseDuringHandshake.Load(), "the lease must expire during the handshake")
	require.Equal(t, checksBeforeHandshake+2, checks.Load(), "the same binding must be rechecked after the handshake")

	response, _ = do(http.MethodGet, hostB, "/", tokenA, "", nil)
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	wrongPort, err := authz.MintScopedTokenV2Preview(privateKey, "preview", sandboxA.Namespace, sandboxA.SandboxName, string(sandboxA.SandboxUID), 12345, time.Minute)
	require.NoError(t, err)
	response, _ = do(http.MethodGet, hostA, "/", wrongPort, "", nil)
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	beforeBadToken := dialCalls.Load()
	beforeBadTokenChecks := checks.Load()
	response, _ = do(http.MethodGet, hostA, "/", "invalid", "", nil)
	require.Equal(t, http.StatusUnauthorized, response.StatusCode)
	require.Equal(t, beforeBadToken, dialCalls.Load(), "an invalid signature cannot trigger a dial")
	require.Equal(t, beforeBadTokenChecks, checks.Load(), "an invalid signature cannot trigger API validation")

	for _, peer := range []int32{1, 2} {
		beforeSwap := backendRequests.Load()
		swappedPeer.Store(peer)
		response, _ = do(http.MethodGet, hostA, "/", tokenA, "", nil)
		require.Equal(t, http.StatusBadGateway, response.StatusCode)
		require.Equal(t, beforeSwap, backendRequests.Load(), "the wrong certificate cannot receive HTTP bytes")
	}
	swappedPeer.Store(0)

	stallHandshake.Store(true)
	cancelCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelRequest := httptest.NewRequestWithContext(cancelCtx, http.MethodGet, "https://"+hostA+"/", nil)
	cancelRequest.Header.Set("Authorization", "Bearer "+tokenA)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		handler.ServeHTTP(httptest.NewRecorder(), cancelRequest)
	}()
	var stalled net.Conn
	select {
	case stalled = <-stalledConn:
	case <-time.After(time.Second):
		t.Fatal("preview handshake did not start")
	}
	defer stalled.Close()
	require.NoError(t, stalled.SetReadDeadline(time.Now().Add(time.Second)))
	var hello [1]byte
	_, err = io.ReadFull(stalled, hello[:])
	require.NoError(t, err, "the router must start the upstream TLS handshake")
	cancel()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("canceled preview request did not finish")
	}
	_, err = io.Copy(io.Discard, stalled)
	require.NoError(t, err, "the abandoned handshake must close its upstream connection")

	dialFailure.Store(true)
	response, _ = do(http.MethodGet, hostA, "/", tokenA, "", nil)
	require.Equal(t, http.StatusBadGateway, response.StatusCode)
	require.Zero(t, invalidations.Load(), "preview dial failure cannot evict a healthy identity")
	dialFailure.Store(false)
	response, _ = do(http.MethodGet, hostA, "/", tokenA, "", nil)
	require.Equal(t, http.StatusOK, response.StatusCode)

	beforeReplacement := backendRequests.Load()
	replaceDuringDial.Store(true)
	response, _ = do(http.MethodGet, hostA, "/", tokenA, "", nil)
	require.Equal(t, http.StatusNotFound, response.StatusCode)
	require.Equal(t, beforeReplacement, backendRequests.Load(), "a changed Pod cannot receive the authorized request")
	routesMu.Lock()
	routes[sandboxA.SandboxUID] = sandboxA
	routesMu.Unlock()

	response, _ = do(http.MethodPost, hostA, "/save", "", "", cookie)
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	response, _ = do(http.MethodPost, hostA, "/save", "", "https://"+hostA, cookie)
	require.Equal(t, http.StatusOK, response.StatusCode)

	ws := websocket.Dialer{TLSClientConfig: client.Transport.(*http.Transport).TLSClientConfig}
	wsHeaders := http.Header{"Host": {hostA}, "Origin": {"https://" + hostB}, "Cookie": {cookie.Name + "=" + cookie.Value}}
	wsURL := "wss" + strings.TrimPrefix(router.URL, "https") + "/ws"
	conn, response, err := ws.DialContext(t.Context(), wsURL, wsHeaders)
	require.Error(t, err)
	require.Nil(t, conn)
	require.NotNil(t, response)
	response.Body.Close()
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	wsHeaders.Set("Origin", "https://"+hostA)
	conn, _, err = ws.DialContext(t.Context(), wsURL, wsHeaders)
	require.NoError(t, err)
	defer conn.Close()
	_, message, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "first", string(message))
	require.NoError(t, conn.Close())

	routesMu.Lock()
	sandboxA.PodIP, sandboxA.PodUID = "10.9.0.3", "new-pod-a"
	routes[sandboxA.SandboxUID] = sandboxA
	routesMu.Unlock()
	response, body = do(http.MethodGet, hostA, "/healthz", "", "", cookie)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "replacement /healthz https cookie=app=ok auth=", body)

	replacement := sandboxA
	replacement.SandboxUID = "replacement-a"
	routesMu.Lock()
	delete(routes, sandboxA.SandboxUID)
	routes[replacement.SandboxUID] = replacement
	routesMu.Unlock()
	response, _ = do(http.MethodGet, hostA, "/", "", "", cookie)
	require.Equal(t, http.StatusNotFound, response.StatusCode)
	response, _ = do(http.MethodGet, replacementHost, "/", tokenA, "", nil)
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	response, _ = do(http.MethodGet, replacementHost, "/", tokenFor(replacement), "", nil)
	require.Equal(t, http.StatusOK, response.StatusCode)

	plain := httptest.NewRequest(http.MethodGet, "http://"+hostA+"/", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, plain)
	require.Equal(t, http.StatusForbidden, recorder.Code)
}

type previewTestCache struct {
	invalidations *atomic.Int32
}

func (previewTestCache) Resolve(string, string, types.UID) (cache.Entry, cache.ResolutionSource, bool) {
	return cache.Entry{}, 0, false
}

func (c previewTestCache) Invalidate(cache.Entry) bool {
	c.invalidations.Add(1)
	return true
}
