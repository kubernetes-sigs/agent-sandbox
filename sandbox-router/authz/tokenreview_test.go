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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	authenticationv1 "k8s.io/api/authentication/v1"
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
			var errorLogs int
			logger := funcr.New(func(_, args string) {
				if strings.Contains(args, `"error"=`) {
					errorLogs++
				}
			}, funcr.Options{})
			auth, _ := NewTokenReviewAuthorizer(TokenReviewOptions{Client: cs, Log: logger, RequestTimeout: tc.requestTimeout})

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
			if (errorLogs > 0) != tc.wantCached {
				t.Errorf("error-level logs = %d, want them only for an apiserver timeout", errorLogs)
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
