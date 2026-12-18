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

package authz

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

// withReactor wires a custom TokenReview reactor onto a fake clientset
// and tracks how many calls have been made.
func withReactor(t *testing.T, react func(action clienttesting.Action) (handled bool, ret runtime.Object, err error)) (*fake.Clientset, *atomic.Int64) {
	t.Helper()
	cs := fake.NewClientset()
	var calls atomic.Int64
	cs.PrependReactor("create", "tokenreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
		calls.Add(1)
		return react(a)
	})
	return cs, &calls
}

func reqWithBearer(token string) *http.Request {
	r, _ := http.NewRequest("GET", "/", nil)
	if token != "" {
		r.Header.Set(AuthorizationHeader, "Bearer "+token)
	}
	return r
}

func TestTokenReview_AuthenticatedAllow(t *testing.T) {
	cs, calls := withReactor(t, func(a clienttesting.Action) (bool, runtime.Object, error) {
		tr := a.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		tr.Status.Authenticated = true
		tr.Status.User = authenticationv1.UserInfo{Username: "u@example.com", UID: "uid-1"}
		return true, tr, nil
	})
	auth, err := NewTokenReviewAuthorizer(TokenReviewOptions{Client: cs, Log: logr.Discard()})
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if err := auth.Authorize(context.Background(), reqWithBearer("t1"), testAuthorizationTarget("ns", "s")); err != nil {
		t.Fatalf("expected allow, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 API call, got %d", calls.Load())
	}
}

func TestTokenReview_UnauthenticatedRejected(t *testing.T) {
	cs, _ := withReactor(t, func(a clienttesting.Action) (bool, runtime.Object, error) {
		tr := a.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		tr.Status.Authenticated = false
		return true, tr, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{Client: cs, Log: logr.Discard()})
	err := auth.Authorize(context.Background(), reqWithBearer("bad-token"), testAuthorizationTarget("ns", "s"))
	if !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expected ErrUnauthenticated, got %v", err)
	}
}

func TestTokenReview_MissingTokenRespectsRequire(t *testing.T) {
	cs, calls := withReactor(t, func(clienttesting.Action) (bool, runtime.Object, error) {
		t.Fatal("API should not be called when no Bearer token present")
		return true, nil, nil
	})
	// require=false → allow when token missing
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{Client: cs, Log: logr.Discard(), RequireToken: false})
	if err := auth.Authorize(context.Background(), reqWithBearer(""), testAuthorizationTarget("ns", "s")); err != nil {
		t.Fatalf("require=false should allow missing token, got %v", err)
	}
	// require=true → ErrUnauthenticated
	auth, _ = NewTokenReviewAuthorizer(TokenReviewOptions{Client: cs, Log: logr.Discard(), RequireToken: true})
	err := auth.Authorize(context.Background(), reqWithBearer(""), testAuthorizationTarget("ns", "s"))
	if !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("require=true should reject missing token, got %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("missing-token paths must not hit the API; got %d calls", calls.Load())
	}
}

func TestTokenReview_PositiveResultCached(t *testing.T) {
	cs, calls := withReactor(t, func(a clienttesting.Action) (bool, runtime.Object, error) {
		tr := a.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		tr.Status.Authenticated = true
		tr.Status.User = authenticationv1.UserInfo{Username: "u"}
		return true, tr, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{Client: cs, Log: logr.Discard(), TTL: 30 * time.Second})

	for i := range 5 {
		if err := auth.Authorize(context.Background(), reqWithBearer("same-token"), testAuthorizationTarget("ns", "s")); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("expected one API call, got %d (cache miss?)", calls.Load())
	}

	// Different token should bypass cache.
	if err := auth.Authorize(context.Background(), reqWithBearer("other-token"), testAuthorizationTarget("ns", "s")); err != nil {
		t.Fatalf("%v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected two API calls after second token, got %d", calls.Load())
	}
}

func TestTokenReview_NegativeResultCached(t *testing.T) {
	cs, calls := withReactor(t, func(a clienttesting.Action) (bool, runtime.Object, error) {
		tr := a.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		tr.Status.Authenticated = false
		return true, tr, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{Client: cs, Log: logr.Discard(), TTL: 30 * time.Second})

	for i := range 3 {
		if err := auth.Authorize(context.Background(), reqWithBearer("bad"), testAuthorizationTarget("ns", "s")); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("call %d expected ErrUnauthenticated, got %v", i, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("expected one API call; negative results should also be cached. got %d", calls.Load())
	}
}

func TestTokenReview_APIFailureSurfaces(t *testing.T) {
	cs, calls := withReactor(t, func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unreachable")
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{Client: cs, Log: logr.Discard()})

	err := auth.Authorize(context.Background(), reqWithBearer("x"), testAuthorizationTarget("ns", "s"))
	if err == nil {
		t.Fatal("expected error on API failure")
	}
	// Not ErrUnauthenticated or ErrForbidden — the proxy should map to 500.
	if errors.Is(err, ErrUnauthenticated) || errors.Is(err, ErrForbidden) {
		t.Fatalf("API failure should not look like auth deny, got %v", err)
	}
	// Briefly cached: subsequent call within TTL should NOT re-hit the API.
	_ = auth.Authorize(context.Background(), reqWithBearer("x"), testAuthorizationTarget("ns", "s"))
	if calls.Load() != 1 {
		t.Fatalf("expected error cached; got %d API calls", calls.Load())
	}
}

// A caller that gives up must not cache its context error for every
// later request with the same token, but the authorizer's own
// RequestTimeout still means a slow apiserver and stays cached. The
// test talks HTTP to a real clientset so that both contexts actually
// end the call. fake.Clientset reactors never see the context.
func TestTokenReview_CallerContextErrorNotCached(t *testing.T) {
	cases := []struct {
		name           string
		cancelOnArrive bool
		callerTimeout  time.Duration
		requestTimeout time.Duration
		wantCached     bool
	}{
		{name: "caller canceled", cancelOnArrive: true},
		{name: "caller deadline", callerTimeout: 50 * time.Millisecond},
		{name: "request timeout", requestTimeout: 50 * time.Millisecond, wantCached: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			var released atomic.Bool
			arrived := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var tr authenticationv1.TokenReview
				if err := json.NewDecoder(r.Body).Decode(&tr); err != nil {
					t.Errorf("decode TokenReview: %v", err)
					return
				}
				if !released.Load() {
					arrived <- struct{}{}
					<-r.Context().Done()
					return
				}
				tr.Status.Authenticated = true
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(&tr)
			}))
			t.Cleanup(srv.Close)
			cs, err := kubernetes.NewForConfig(&rest.Config{
				Host:          srv.URL,
				ContentConfig: rest.ContentConfig{ContentType: "application/json"},
			})
			if err != nil {
				t.Fatalf("clientset: %v", err)
			}
			auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{Client: cs, Log: logr.Discard(), RequestTimeout: tc.requestTimeout})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.callerTimeout > 0 {
				ctx, cancel = context.WithTimeout(ctx, tc.callerTimeout)
				defer cancel()
			}
			if tc.cancelOnArrive {
				go func() { <-arrived; cancel() }()
			}
			err = auth.Authorize(ctx, reqWithBearer("t1"), testAuthorizationTarget("ns", "s"))
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected a context error, got %v", err)
			}

			released.Store(true)
			err = auth.Authorize(context.Background(), reqWithBearer("t1"), testAuthorizationTarget("ns", "s"))
			if tc.wantCached {
				if err == nil || calls.Load() != 1 {
					t.Fatalf("expected cached error and 1 API call, got err=%v calls=%d", err, calls.Load())
				}
			} else if err != nil {
				t.Fatalf("expected allow after caller gave up, got %v", err)
			}
		})
	}
}

func TestTokenReview_RequiresClient(t *testing.T) {
	_, err := NewTokenReviewAuthorizer(TokenReviewOptions{Client: nil})
	if err == nil {
		t.Fatal("expected error when Client is nil")
	}
}

// TestTokenReview_RejectsNegativeInputs guards the library-consumer
// path: config.Config.Validate() already enforces positive TTL and
// CacheSize for flag-driven setup, but TokenReviewOptions is exported
// and direct callers can pass negative values. Each of the three
// duration / size knobs would silently break the runtime if accepted
// (negative TTL → entries expire immediately, negative CacheSize →
// LRU panic, negative RequestTimeout → already-canceled context),
// so the constructor must fail fast.
func TestTokenReview_RejectsNegativeInputs(t *testing.T) {
	cs := fake.NewClientset()
	cases := []struct {
		name string
		opts TokenReviewOptions
	}{
		{"negative TTL", TokenReviewOptions{Client: cs, TTL: -1 * time.Second}},
		{"negative CacheSize", TokenReviewOptions{Client: cs, CacheSize: -1}},
		{"negative RequestTimeout", TokenReviewOptions{Client: cs, RequestTimeout: -1 * time.Second}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewTokenReviewAuthorizer(tc.opts)
			if err == nil {
				t.Fatalf("expected error for %s; got nil", tc.name)
			}
		})
	}
}

func TestTokenReview_PassesAudiences(t *testing.T) {
	var seenAudiences []string
	cs, _ := withReactor(t, func(a clienttesting.Action) (bool, runtime.Object, error) {
		tr := a.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		seenAudiences = append([]string(nil), tr.Spec.Audiences...)
		out := tr.DeepCopy()
		out.Status.Authenticated = true
		return true, out, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:    cs,
		Log:       logr.Discard(),
		Audiences: []string{"sandbox-router"},
	})
	if err := auth.Authorize(context.Background(), reqWithBearer("t"), testAuthorizationTarget("ns", "s")); err != nil {
		t.Fatalf("%v", err)
	}
	if len(seenAudiences) != 1 || seenAudiences[0] != "sandbox-router" {
		t.Fatalf("apiserver should see configured audiences; got %v", seenAudiences)
	}
}

// A TokenReview credential presented via a query parameter or cookie
// must authenticate exactly like one presented via the Authorization
// header, once TokenLocations opts into it — mirrors
// TestScopedToken_AuthorizesFromQueryAndCookie.
func TestTokenReview_AuthenticatesFromQueryAndCookie(t *testing.T) {
	cs, _ := withReactor(t, func(a clienttesting.Action) (bool, runtime.Object, error) {
		tr := a.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		tr.Status.Authenticated = true
		return true, tr, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:         cs,
		Log:            logr.Discard(),
		TokenLocations: TokenLocations{QueryParam: "token", CookieName: "sid"},
	})

	req, _ := http.NewRequest("GET", "/?token=q1", nil)
	if err := auth.Authorize(context.Background(), req, testAuthorizationTarget("ns", "s")); err != nil {
		t.Fatalf("query: expected allow, got %v", err)
	}

	req, _ = http.NewRequest("GET", "/", nil)
	req.AddCookie(&http.Cookie{Name: "sid", Value: "c1"})
	if err := auth.Authorize(context.Background(), req, testAuthorizationTarget("ns", "s")); err != nil {
		t.Fatalf("cookie: expected allow, got %v", err)
	}
}

func TestHashTokenStable(t *testing.T) {
	a := hashToken("abc")
	b := hashToken("abc")
	if a != b {
		t.Fatal("hash must be stable")
	}
	if hashToken("abc") == hashToken("abd") {
		t.Fatal("different tokens must hash differently")
	}
	if len(a) != 64 {
		t.Fatalf("sha256 hex should be 64 chars, got %d", len(a))
	}
}

// withSARReactor wires a SubjectAccessReview reactor onto a fake
// clientset and tracks how many SAR calls have been made.
func withSARReactor(cs *fake.Clientset, react func(action clienttesting.Action) (bool, runtime.Object, error)) *atomic.Int64 {
	var calls atomic.Int64
	cs.PrependReactor("create", "subjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
		calls.Add(1)
		return react(a)
	})
	return &calls
}

func authenticatedTokenReactor(a clienttesting.Action) (bool, runtime.Object, error) {
	tr := a.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
	tr.Status.Authenticated = true
	tr.Status.User = authenticationv1.UserInfo{Username: "u@example.com", UID: "uid-1"}
	return true, tr, nil
}

func TestTokenReview_AuthorizeTargetAllowed(t *testing.T) {
	cs, tokenCalls := withReactor(t, func(a clienttesting.Action) (bool, runtime.Object, error) {
		tr := a.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		tr.Status.Authenticated = true
		tr.Status.User = authenticationv1.UserInfo{
			Username: "alice@example.com",
			UID:      "uid-1",
			Groups:   []string{"team-a", "system:authenticated"},
			Extra:    map[string]authenticationv1.ExtraValue{"scopes": {"view"}},
		}
		return true, tr, nil
	})
	var seen *authorizationv1.SubjectAccessReview
	sarCalls := withSARReactor(cs, func(a clienttesting.Action) (bool, runtime.Object, error) {
		sar := a.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		seen = sar
		sar.Status.Allowed = true
		return true, sar, nil
	})
	auth, err := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:          cs,
		Log:             logr.Discard(),
		AuthorizeTarget: true,
	})
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	target := testAuthorizationTarget("team-a", "box")
	target.SandboxUID = "uid-box"
	if err := auth.Authorize(context.Background(), reqWithBearer("t1"), target); err != nil {
		t.Fatalf("expected allow, got %v", err)
	}
	if tokenCalls.Load() != 1 || sarCalls.Load() != 1 {
		t.Fatalf("expected 1 TokenReview and 1 SubjectAccessReview, got %d and %d", tokenCalls.Load(), sarCalls.Load())
	}
	if seen == nil {
		t.Fatal("SubjectAccessReview was not issued")
	}
	if seen.Spec.User != "alice@example.com" {
		t.Fatalf("SAR user = %q", seen.Spec.User)
	}
	if seen.Spec.UID != "uid-1" {
		t.Fatalf("SAR UID = %q", seen.Spec.UID)
	}
	if len(seen.Spec.Groups) != 2 || seen.Spec.Groups[0] != "team-a" {
		t.Fatalf("SAR groups = %v", seen.Spec.Groups)
	}
	if got := seen.Spec.Extra["scopes"]; len(got) != 1 || got[0] != "view" {
		t.Fatalf("SAR extra = %v", seen.Spec.Extra)
	}
	ra := seen.Spec.ResourceAttributes
	if ra == nil {
		t.Fatal("SAR has no ResourceAttributes")
	}
	if ra.Namespace != "team-a" || ra.Verb != "get" ||
		ra.Group != "agents.x-k8s.io" || ra.Resource != "sandboxes" || ra.Name != "box" {
		t.Fatalf("SAR attributes = %+v", ra)
	}
}

func TestTokenReview_AuthorizeTargetForbidden(t *testing.T) {
	cs, _ := withReactor(t, authenticatedTokenReactor)
	withSARReactor(cs, func(a clienttesting.Action) (bool, runtime.Object, error) {
		sar := a.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		sar.Status.Allowed = false
		return true, sar, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:          cs,
		Log:             logr.Discard(),
		AuthorizeTarget: true,
	})
	err := auth.Authorize(context.Background(), reqWithBearer("t1"), testAuthorizationTarget("ns", "s"))
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", err)
	}
}

func TestTokenReview_AuthorizeTargetCached(t *testing.T) {
	cs, _ := withReactor(t, authenticatedTokenReactor)
	sarCalls := withSARReactor(cs, func(a clienttesting.Action) (bool, runtime.Object, error) {
		sar := a.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		sar.Status.Allowed = true
		return true, sar, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:          cs,
		Log:             logr.Discard(),
		AuthorizeTarget: true,
	})
	boxA := testAuthorizationTarget("ns", "box-a")
	boxA.SandboxUID = "uid-a"
	boxB := testAuthorizationTarget("ns", "box-b")
	boxB.SandboxUID = "uid-b"

	for range 3 {
		if err := auth.Authorize(context.Background(), reqWithBearer("t1"), boxA); err != nil {
			t.Fatalf("box-a: %v", err)
		}
	}
	if sarCalls.Load() != 1 {
		t.Fatalf("expected one SAR for the repeated token/target, got %d", sarCalls.Load())
	}
	if err := auth.Authorize(context.Background(), reqWithBearer("t1"), boxB); err != nil {
		t.Fatalf("box-b: %v", err)
	}
	if sarCalls.Load() != 2 {
		t.Fatalf("expected a second SAR for the second target, got %d", sarCalls.Load())
	}
}

func TestTokenReview_AuthorizeTargetDisabled(t *testing.T) {
	cs, _ := withReactor(t, authenticatedTokenReactor)
	sarCalls := withSARReactor(cs, func(clienttesting.Action) (bool, runtime.Object, error) {
		t.Fatal("SubjectAccessReview must not be called when AuthorizeTarget is false")
		return true, nil, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{Client: cs, Log: logr.Discard()})
	if err := auth.Authorize(context.Background(), reqWithBearer("t1"), testAuthorizationTarget("ns", "s")); err != nil {
		t.Fatalf("expected allow, got %v", err)
	}
	if sarCalls.Load() != 0 {
		t.Fatalf("expected no SAR calls, got %d", sarCalls.Load())
	}
}

func TestTokenReview_AuthorizeTargetRequiresToken(t *testing.T) {
	cs := fake.NewClientset()
	cs.PrependReactor("create", "tokenreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
		t.Fatal("TokenReview must not be called without a token")
		return true, nil, nil
	})
	sarCalls := withSARReactor(cs, func(clienttesting.Action) (bool, runtime.Object, error) {
		t.Fatal("SubjectAccessReview must not be called without a token")
		return true, nil, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:          cs,
		Log:             logr.Discard(),
		AuthorizeTarget: true,
		// AuthorizeTarget implies RequireToken; this is the
		// transitional-mode footgun being closed.
		RequireToken: false,
	})
	err := auth.Authorize(context.Background(), reqWithBearer(""), testAuthorizationTarget("ns", "s"))
	if !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expected ErrUnauthenticated, got %v", err)
	}
	if sarCalls.Load() != 0 {
		t.Fatalf("expected no SAR calls, got %d", sarCalls.Load())
	}
}

func TestTokenReview_AuthorizeTargetAPIFailure(t *testing.T) {
	cs, _ := withReactor(t, authenticatedTokenReactor)
	sarCalls := withSARReactor(cs, func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("subjectaccessreviews unavailable")
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:          cs,
		Log:             logr.Discard(),
		AuthorizeTarget: true,
	})
	err := auth.Authorize(context.Background(), reqWithBearer("t1"), testAuthorizationTarget("ns", "s"))
	if err == nil {
		t.Fatal("expected an error when the SAR API fails")
	}
	// Fail closed: not an authn/authz sentinel, so the proxy returns 500.
	if errors.Is(err, ErrUnauthenticated) || errors.Is(err, ErrForbidden) {
		t.Fatalf("SAR API failure must not look like a deny, got %v", err)
	}
	_ = auth.Authorize(context.Background(), reqWithBearer("t1"), testAuthorizationTarget("ns", "s"))
	if sarCalls.Load() != 1 {
		t.Fatalf("expected the SAR error to be cached, got %d calls", sarCalls.Load())
	}
}

func TestTokenReview_AuthorizeTargetRejectsPodIPOverride(t *testing.T) {
	cs, tokenCalls := withReactor(t, func(clienttesting.Action) (bool, runtime.Object, error) {
		t.Fatal("TokenReview must not be called for a Pod-IP override")
		return true, nil, nil
	})
	sarCalls := withSARReactor(cs, func(clienttesting.Action) (bool, runtime.Object, error) {
		t.Fatal("SubjectAccessReview must not be called for a Pod-IP override")
		return true, nil, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:          cs,
		Log:             logr.Discard(),
		AuthorizeTarget: true,
	})
	req := reqWithBearer("t1")
	req.Header.Set(SandboxPodIPHeader, "127.0.0.1")

	err := auth.Authorize(context.Background(), req, testAuthorizationTarget("ns", "s"))
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", err)
	}
	if tokenCalls.Load() != 0 || sarCalls.Load() != 0 {
		t.Fatalf("expected no API calls, got %d TokenReview and %d SubjectAccessReview",
			tokenCalls.Load(), sarCalls.Load())
	}
}

func TestTokenReview_AuthenticateOnlyAllowsPodIPOverride(t *testing.T) {
	// Without target authorization the router preserves its
	// authenticate-only behavior, including the sidecar Pod-IP path.
	cs, _ := withReactor(t, authenticatedTokenReactor)
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:       cs,
		Log:          logr.Discard(),
		RequireToken: true,
	})
	req := reqWithBearer("t1")
	req.Header.Set(SandboxPodIPHeader, "127.0.0.1")
	if err := auth.Authorize(context.Background(), req, testAuthorizationTarget("ns", "s")); err != nil {
		t.Fatalf("authenticate-only mode should allow the Pod-IP path, got %v", err)
	}
}

func TestTokenReview_AuthorizeTargetCacheSeparatesNamespaces(t *testing.T) {
	cs, _ := withReactor(t, authenticatedTokenReactor)
	sarCalls := withSARReactor(cs, func(a clienttesting.Action) (bool, runtime.Object, error) {
		sar := a.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		// Allow only the Sandbox in "team-a".
		sar.Status.Allowed = sar.Spec.ResourceAttributes.Namespace == "team-a"
		return true, sar, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:          cs,
		Log:             logr.Discard(),
		AuthorizeTarget: true,
	})
	sameName := testAuthorizationTarget("team-a", "box")
	if err := auth.Authorize(context.Background(), reqWithBearer("t1"), sameName); err != nil {
		t.Fatalf("team-a: %v", err)
	}
	other := testAuthorizationTarget("team-b", "box")
	if err := auth.Authorize(context.Background(), reqWithBearer("t1"), other); !errors.Is(err, ErrForbidden) {
		t.Fatalf("team-b: expected ErrForbidden, got %v", err)
	}
	if sarCalls.Load() != 2 {
		t.Fatalf("expected one SAR per namespace, got %d", sarCalls.Load())
	}
}

func TestTokenReview_AuthorizeTargetRequiresResolvedSandbox(t *testing.T) {
	// Without a cache-resolved UID the proxy would fall back to DNS, and a
	// caller who can write Services in the target namespace could point
	// that name at an unrelated destination. An authorized caller gets a
	// server-side failure instead.
	cs, _ := withReactor(t, authenticatedTokenReactor)
	sarCalls := withSARReactor(cs, func(a clienttesting.Action) (bool, runtime.Object, error) {
		sar := a.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		sar.Status.Allowed = true
		return true, sar, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:          cs,
		Log:             logr.Discard(),
		AuthorizeTarget: true,
	})
	target := testAuthorizationTarget("ns", "s")
	target.SandboxUID = ""

	err := auth.Authorize(context.Background(), reqWithBearer("t1"), target)
	if err == nil {
		t.Fatal("expected an error for an unresolved target")
	}
	if errors.Is(err, ErrUnauthenticated) || errors.Is(err, ErrForbidden) {
		t.Fatalf("an unresolved target is a server-side failure, not a 401/403, got %v", err)
	}
	if sarCalls.Load() != 1 {
		t.Fatalf("the SubjectAccessReview must run before the resolution check, got %d calls", sarCalls.Load())
	}
}

func TestTokenReview_UnauthorizedCallerUnresolvedTargetGetsForbidden(t *testing.T) {
	// The resolution check runs after authorization, so a caller without
	// access learns nothing about whether the Sandbox exists.
	cs, _ := withReactor(t, authenticatedTokenReactor)
	withSARReactor(cs, func(a clienttesting.Action) (bool, runtime.Object, error) {
		sar := a.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		sar.Status.Allowed = false
		return true, sar, nil
	})
	auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{
		Client:          cs,
		Log:             logr.Discard(),
		AuthorizeTarget: true,
	})
	target := testAuthorizationTarget("ns", "s")
	target.SandboxUID = ""

	err := auth.Authorize(context.Background(), reqWithBearer("t1"), target)
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden rather than a resolution error, got %v", err)
	}
}
