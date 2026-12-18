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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-logr/logr"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/client-go/kubernetes"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

// Defaults for the TokenReview authorizer. Override via Options.
const (
	defaultTokenReviewTTL      = 30 * time.Second
	defaultTokenReviewCacheLen = 2048
	defaultTokenReviewTimeout  = 3 * time.Second
)

// TokenReviewOptions configures a TokenReviewAuthorizer.
type TokenReviewOptions struct {
	// Client is the Kubernetes client used to issue TokenReview API
	// calls. Required. The router's main.go reuses the client built for
	// the Pod informer cache so callers don't need a second kubeconfig
	// path.
	Client kubernetes.Interface
	// Log is used for debug-level cache hit/miss + denial messages.
	// A zero-value logr.Logger silently discards.
	Log logr.Logger
	// TTL is how long a positive or negative TokenReview result is
	// cached. Zero uses defaultTokenReviewTTL (30s). Shorter values
	// catch revocations sooner at the cost of more apiserver load;
	// longer values cut load but tolerate revoked tokens for longer.
	TTL time.Duration
	// CacheSize is the maximum number of cached token decisions. Once
	// exceeded, the least-recently-used entry is evicted. Zero uses
	// defaultTokenReviewCacheLen.
	CacheSize int
	// RequestTimeout bounds an individual TokenReview API call. Zero
	// uses defaultTokenReviewTimeout (3s). The proxy's per-request
	// deadline still applies on top of this.
	RequestTimeout time.Duration
	// RequireToken, when true, causes requests without a Bearer token
	// in the Authorization header to be rejected with
	// ErrUnauthenticated. When false, tokenless requests are allowed —
	// useful as a transitional mode while clients are being upgraded.
	RequireToken bool
	// Audiences, when non-empty, is sent in the TokenReview spec so the
	// API server verifies the token was minted for one of these
	// audiences (projected ServiceAccount tokens carry an aud claim).
	// Empty means "no audience check at the API server" — the default,
	// matching how K8s itself authenticates kubelet tokens.
	Audiences []string
	// AuthorizeTarget, when true, also checks that the authenticated
	// caller may get the Sandbox named by the request. The check is a
	// SubjectAccessReview for get on sandboxes.agents.x-k8s.io in the
	// target namespace, so the caller needs that permission and the
	// router's ServiceAccount needs create on subjectaccessreviews.
	// Target authorization also rejects X-Sandbox-Pod-IP, because a raw
	// address is outside the named Sandbox, and requires the router's
	// Pod-IP cache to have resolved the Sandbox UID: without it the
	// router would fall back to the DNS name <name>.<namespace>.svc,
	// which a caller who can write Services in that namespace could
	// point at an unrelated destination. When false, the authorizer only
	// authenticates, and any authenticated caller can reach any sandbox
	// they name.
	AuthorizeTarget bool
	// TokenLocations additionally lets Authorize find the token in a
	// URL query parameter or a cookie, beyond the Authorization header
	// it always checks first (see authz.TokenFromRequest). The zero
	// value keeps this authorizer's behavior exactly as it was before
	// this field existed: Authorization header only.
	TokenLocations TokenLocations
}

// TokenReviewAuthorizer authenticates requests by submitting their
// Bearer tokens to the cluster's TokenReview API. Decisions are cached
// (TTL + LRU) to keep the authn overhead off the hot path for
// short-burst traffic from a single principal.
//
// When AuthorizeTarget is set, the authorizer also checks that the
// authenticated caller may get the Sandbox named by the request. It
// issues a SubjectAccessReview for get on sandboxes.agents.x-k8s.io in
// the target namespace and name. The target decision is cached by token
// hash and target for the same TTL as the authentication decision.
// This is the tenancy boundary: a caller that cannot read the Sandbox
// cannot proxy to it. Target authorization also rejects
// X-Sandbox-Pod-IP and requires the target to carry the cache-selected
// Sandbox UID, so the router dials the authorized Sandbox Pod rather than
// a DNS name the caller could influence.
type TokenReviewAuthorizer struct {
	client          kubernetes.Interface
	log             logr.Logger
	cache           *cache.LRUExpireCache
	ttl             time.Duration
	timeout         time.Duration
	require         bool
	authorizeTarget bool
	audiences       []string
	locs            TokenLocations
}

// tokenDecision is the cached result of a TokenReview call. Stored by
// SHA-256 hash of the token so raw tokens never sit in memory.
type tokenDecision struct {
	authenticated bool
	user          authenticationv1.UserInfo
	// err is set when the TokenReview API call itself failed (e.g.
	// apiserver down). Cached briefly so we don't hammer a broken
	// apiserver, but with a shorter effective TTL since the failure
	// might be transient.
	err error
}

// targetDecision is the cached result of a SubjectAccessReview for one
// (token, target) pair.
type targetDecision struct {
	allowed bool
	err     error
}

// NewTokenReviewAuthorizer builds an authorizer from o. Returns an
// error when required fields are missing.
func NewTokenReviewAuthorizer(o TokenReviewOptions) (*TokenReviewAuthorizer, error) {
	if o.Client == nil {
		return nil, errors.New("tokenreview: Client is required")
	}
	// Reject negative values for the three duration / size knobs.
	// config.Config.Validate() already enforces this for flag-driven
	// callers, but TokenReviewOptions is exported and library
	// consumers can construct it directly with arbitrary values —
	// negative inputs here cause silent runtime failures (negative
	// TTL expires cache entries immediately, negative CacheSize
	// panics inside LRU init, negative RequestTimeout produces an
	// already-canceled context and 5xx's every request).
	if o.TTL < 0 {
		return nil, fmt.Errorf("tokenreview: TTL must be non-negative, got %s", o.TTL)
	}
	if o.CacheSize < 0 {
		return nil, fmt.Errorf("tokenreview: CacheSize must be non-negative, got %d", o.CacheSize)
	}
	if o.RequestTimeout < 0 {
		return nil, fmt.Errorf("tokenreview: RequestTimeout must be non-negative, got %s", o.RequestTimeout)
	}
	if o.TTL == 0 {
		o.TTL = defaultTokenReviewTTL
	}
	if o.CacheSize == 0 {
		o.CacheSize = defaultTokenReviewCacheLen
	}
	if o.RequestTimeout == 0 {
		o.RequestTimeout = defaultTokenReviewTimeout
	}
	return &TokenReviewAuthorizer{
		client:          o.Client,
		log:             o.Log,
		cache:           cache.NewLRUExpireCache(o.CacheSize),
		ttl:             o.TTL,
		timeout:         o.RequestTimeout,
		require:         o.RequireToken,
		authorizeTarget: o.AuthorizeTarget,
		audiences:       append([]string(nil), o.Audiences...),
		locs:            o.TokenLocations,
	}, nil
}

// Authorize implements the Authorizer interface.
func (a *TokenReviewAuthorizer) Authorize(ctx context.Context, r *http.Request, target AuthorizationTarget) error {
	if a.authorizeTarget && r != nil && r.Header.Get(SandboxPodIPHeader) != "" {
		// Target authorization binds the request to the Sandbox named in
		// the routing headers. A Pod-IP override would dial an address
		// that is not that Sandbox, so it cannot be part of an authorized
		// target. scoped-token mode rejects the same header for the same
		// reason.
		a.log.V(1).Info("authz deny: X-Sandbox-Pod-IP is not allowed with target authorization",
			"sandbox", target.SandboxName, "namespace", target.Namespace)
		return ErrForbidden
	}

	token, _, ok := TokenFromRequest(r, a.locs)
	if !ok {
		// Target authorization has no identity to authorize without a
		// token, so it implies RequireToken even when the transitional
		// flag is off.
		if a.require || a.authorizeTarget {
			a.log.V(1).Info("authz deny: missing Bearer token",
				"sandbox", target.SandboxName, "namespace", target.Namespace)
			return ErrUnauthenticated
		}
		// Token not required and not provided → allow. This matches the
		// "transitional" mode where the router is wired in but clients
		// haven't all been upgraded to send tokens yet.
		return nil
	}

	key := hashToken(token)
	if v, hit := a.cache.Get(key); hit {
		d := v.(*tokenDecision)
		if err := a.decideAuthentication(d, target.SandboxName, target.Namespace, true); err != nil {
			return err
		}
		return a.decideTargetAccess(ctx, token, d, target)
	}

	// Bound the TokenReview RPC; the proxy's per-request deadline still
	// applies on top.
	reqCtx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	tr := &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{
			Token:     token,
			Audiences: a.audiences,
		},
	}
	out, err := a.client.AuthenticationV1().TokenReviews().Create(reqCtx, tr, metav1.CreateOptions{})
	d := &tokenDecision{}
	if err != nil {
		// API failure. Cache briefly (1/3 of TTL, min 1s) so a flapping
		// apiserver does not get pummeled — but expire much sooner
		// than a positive decision so a transient error self-heals.
		// A caller that canceled or hit its own deadline says nothing
		// about the apiserver, so don't cache its error. When a.timeout
		// fires first, it ends only reqCtx, so a slow apiserver is still
		// cached.
		if ctx.Err() == nil {
			d.err = err
			ttl := max(a.ttl/3, time.Second)
			a.cache.Add(key, d, ttl)
		}
		a.log.Error(err, "tokenreview API call failed",
			"sandbox", target.SandboxName, "namespace", target.Namespace)
		return fmt.Errorf("tokenreview: %w", err)
	}
	d.authenticated = out.Status.Authenticated
	d.user = out.Status.User
	a.cache.Add(key, d, a.ttl)
	if d.authenticated {
		// Identity is logged ONCE here, at the moment we insert the
		// fresh TokenReview result into the cache — not on every
		// subsequent allow. Per-request decideTargetAccess() then logs
		// only the non-identifying fields (sandbox, namespace,
		// from_cache), so V(1) doesn't repeat Username / UID / Groups on
		// every cache hit. Operators who need the request-level mapping
		// can correlate via the K8s apiserver's TokenReview audit log.
		a.log.V(1).Info("authz: token authenticated",
			"user", d.user.Username,
			"uid", d.user.UID,
			"groups", d.user.Groups,
			"ttl", a.ttl,
		)
	}
	if err := a.decideAuthentication(d, target.SandboxName, target.Namespace, false); err != nil {
		return err
	}
	return a.decideTargetAccess(ctx, token, d, target)
}

// decideAuthentication converts a tokenDecision into an authentication
// error or nil. Authorize calls decideTargetAccess next for the
// allow/deny decision.
func (a *TokenReviewAuthorizer) decideAuthentication(d *tokenDecision, sandbox, namespace string, fromCache bool) error {
	if d.err != nil {
		return fmt.Errorf("tokenreview (cached): %w", d.err)
	}
	if !d.authenticated {
		a.log.V(1).Info("authz deny: token not authenticated",
			"sandbox", sandbox, "namespace", namespace, "from_cache", fromCache)
		return ErrUnauthenticated
	}
	return nil
}

// decideTargetAccess authorizes the authenticated caller against the
// target Sandbox. It is a no-op when AuthorizeTarget is off, preserving
// the authenticate-only behavior for deployments that opt out.
func (a *TokenReviewAuthorizer) decideTargetAccess(ctx context.Context, token string, d *tokenDecision, target AuthorizationTarget) error {
	if !a.authorizeTarget {
		a.log.V(1).Info("authz allow",
			"sandbox", target.SandboxName,
			"namespace", target.Namespace,
			"target_authz", false,
		)
		return nil
	}

	key := targetCacheKey(hashToken(token), target)
	if v, hit := a.cache.Get(key); hit {
		td := v.(*targetDecision)
		if td.err != nil {
			return fmt.Errorf("tokenreview target authorization (cached): %w", td.err)
		}
		if !td.allowed {
			a.log.V(1).Info("authz deny: caller not authorized for sandbox",
				"sandbox", target.SandboxName, "namespace", target.Namespace, "from_cache", true)
			return ErrForbidden
		}
		if err := a.requireResolvedTarget(target); err != nil {
			return err
		}
		a.log.V(1).Info("authz allow",
			"sandbox", target.SandboxName,
			"namespace", target.Namespace,
			"target_authz", true,
			"from_cache", true,
		)
		return nil
	}

	// Bound the SubjectAccessReview RPC the same way as TokenReview.
	reqCtx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	sar := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   d.user.Username,
			UID:    d.user.UID,
			Groups: d.user.Groups,
			Extra:  subjectAccessReviewExtra(d.user.Extra),
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: target.Namespace,
				Verb:      "get",
				Group:     sandboxv1beta1.GroupVersion.Group,
				Resource:  "sandboxes",
				Name:      target.SandboxName,
			},
		},
	}
	out, err := a.client.AuthorizationV1().SubjectAccessReviews().Create(reqCtx, sar, metav1.CreateOptions{})
	td := &targetDecision{}
	if err != nil {
		// Fail closed. Cache the error briefly, like TokenReview, so a
		// flapping apiserver is not hammered; don't cache an error
		// caused by the caller's own cancellation.
		if ctx.Err() == nil {
			td.err = err
			a.cache.Add(key, td, max(a.ttl/3, time.Second))
		}
		a.log.Error(err, "tokenreview target authorization API call failed",
			"sandbox", target.SandboxName, "namespace", target.Namespace)
		return fmt.Errorf("tokenreview target authorization: %w", err)
	}
	td.allowed = out.Status.Allowed
	a.cache.Add(key, td, a.ttl)
	if !td.allowed {
		a.log.V(1).Info("authz deny: caller not authorized for sandbox",
			"sandbox", target.SandboxName, "namespace", target.Namespace, "from_cache", false)
		return ErrForbidden
	}
	if err := a.requireResolvedTarget(target); err != nil {
		return err
	}
	a.log.V(1).Info("authz allow",
		"sandbox", target.SandboxName,
		"namespace", target.Namespace,
		"target_authz", true,
		"from_cache", false,
	)
	return nil
}

// requireResolvedTarget fails closed when the proxy could not resolve the
// authorized Sandbox to a live Pod. Without a UID the proxy would fall back to
// the DNS name <name>.<namespace>.svc, and a caller who can write Services in
// that namespace could point that name at an unrelated destination. The
// SubjectAccessReview authorized the Sandbox, not that destination.
//
// Call this only after the SubjectAccessReview allows the caller. Returning
// the error first would tell a caller without access whether a Sandbox exists.
func (a *TokenReviewAuthorizer) requireResolvedTarget(target AuthorizationTarget) error {
	if target.SandboxUID != "" {
		return nil
	}
	a.log.V(1).Info("authz error: target Sandbox did not resolve to a live Pod",
		"sandbox", target.SandboxName, "namespace", target.Namespace)
	return fmt.Errorf("tokenreview target authorization: sandbox %s/%s did not resolve to a live Pod", target.Namespace, target.SandboxName)
}

// targetCacheKey scopes a SubjectAccessReview decision to the token and
// the exact Sandbox incarnation. The UID separates a deleted and
// recreated Sandbox that happens to reuse the name.
func targetCacheKey(tokenHash string, target AuthorizationTarget) string {
	return "sar\x00" + tokenHash + "\x00" + target.Namespace + "\x00" + target.SandboxName + "\x00" + target.SandboxUID
}

// subjectAccessReviewExtra converts the TokenReview UserInfo.Extra map
// to the type SubjectAccessReview expects.
func subjectAccessReviewExtra(in map[string]authenticationv1.ExtraValue) map[string]authorizationv1.ExtraValue {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]authorizationv1.ExtraValue, len(in))
	for k, v := range in {
		out[k] = authorizationv1.ExtraValue(v)
	}
	return out
}

// hashToken returns a hex-encoded SHA-256 digest of the token. The
// cache stores hashes — not raw tokens — so a leak of the in-memory
// cache (e.g. via core dump or memory scrape) does not surrender every
// authenticated session.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
