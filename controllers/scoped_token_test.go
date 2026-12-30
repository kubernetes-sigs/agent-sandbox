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

package controllers

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
	"sigs.k8s.io/agent-sandbox/sandbox-router/authz"
)

func newTestScopedTokenKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return pub, priv
}

func newTestSandboxForToken(name string, uid types.UID) *sandboxv1beta1.Sandbox {
	return &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "team-a",
			UID:       uid,
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "agent", Image: "busybox"}},
					},
				},
			},
		},
	}
}

func newTokenTestReconciler(c client.Client, issuer *ScopedTokenIssuer) *SandboxReconciler {
	return &SandboxReconciler{
		Client:            c,
		APIReader:         c,
		Scheme:            Scheme,
		Tracer:            asmetrics.NewNoOp(),
		ClusterDomain:     "cluster.local",
		ScopedTokenIssuer: issuer,
	}
}

func TestScopedTokenSecretName(t *testing.T) {
	tests := []struct {
		name        string
		sandboxName string
		wantExact   string
	}{
		{
			name:        "short name uses direct suffix",
			sandboxName: "box-a",
			wantExact:   "box-a-router-token",
		},
		{
			name:        "exact 240-char boundary uses direct suffix",
			sandboxName: strings.Repeat("a", 240),
			wantExact:   strings.Repeat("a", 240) + "-router-token",
		},
		{
			name:        "241-char name truncates with hash",
			sandboxName: strings.Repeat("a", 241),
		},
		{
			name:        "max 253-char subdomain with dots stays valid",
			sandboxName: strings.Repeat("a", 230) + "." + strings.Repeat("b", 22),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ScopedTokenSecretName(tt.sandboxName)
			assert.LessOrEqual(t, len(got), validation.DNS1123SubdomainMaxLength)
			assert.Empty(t, validation.IsDNS1123Subdomain(got), "generated name %q must be a valid DNS-1123 subdomain", got)
			if tt.wantExact != "" {
				assert.Equal(t, tt.wantExact, got)
			} else {
				assert.True(t, strings.HasSuffix(got, "-"+NameHash(tt.sandboxName)+"-router-token"))
			}
		})
	}
}

func TestNewScopedTokenIssuerValidation(t *testing.T) {
	_, priv := newTestScopedTokenKey(t)
	tests := []struct {
		name    string
		opts    ScopedTokenIssuerOptions
		wantErr string
	}{
		{
			name:    "missing key ID",
			opts:    ScopedTokenIssuerOptions{PrivateKey: priv, TTL: time.Hour, RenewBefore: 10 * time.Minute},
			wantErr: "key ID is required",
		},
		{
			name:    "invalid key ID characters",
			opts:    ScopedTokenIssuerOptions{KeyID: "2026.12", PrivateKey: priv, TTL: time.Hour, RenewBefore: 10 * time.Minute},
			wantErr: "invalid key ID",
		},
		{
			name:    "short private key",
			opts:    ScopedTokenIssuerOptions{KeyID: "k1", PrivateKey: priv[:16], TTL: time.Hour, RenewBefore: 10 * time.Minute},
			wantErr: "private key must be",
		},
		{
			name:    "ttl too short",
			opts:    ScopedTokenIssuerOptions{KeyID: "k1", PrivateKey: priv, TTL: time.Second, RenewBefore: 500 * time.Millisecond},
			wantErr: "ttl must be at least",
		},
		{
			name:    "non-positive renew-before",
			opts:    ScopedTokenIssuerOptions{KeyID: "k1", PrivateKey: priv, TTL: time.Hour, RenewBefore: 0},
			wantErr: "renew-before must be positive",
		},
		{
			name:    "renew-before >= ttl",
			opts:    ScopedTokenIssuerOptions{KeyID: "k1", PrivateKey: priv, TTL: time.Minute, RenewBefore: time.Minute},
			wantErr: "must be less than ttl",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewScopedTokenIssuer(tt.opts)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestLoadScopedTokenIssuerFromFile(t *testing.T) {
	_, priv := newTestScopedTokenKey(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "signing-key.json")
	content := `{"kid":"2026-12","privateKey":"` + base64.RawURLEncoding.EncodeToString(priv.Seed()) + `"}`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	issuer, err := LoadScopedTokenIssuerFromFile(path, time.Hour, 10*time.Minute)
	require.NoError(t, err)
	assert.Equal(t, "2026-12", issuer.KeyID())

	_, err = LoadScopedTokenIssuerFromFile(filepath.Join(dir, "missing.json"), time.Hour, 10*time.Minute)
	require.ErrorContains(t, err, "read scoped token signing key file")
}

func TestReconcileScopedToken_DisabledByDefault(t *testing.T) {
	sb := newTestSandboxForToken("box-a", "uid-a")
	secretGets := 0
	c := newFakeClientWithInterceptor(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				secretGets++
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}, sb)

	r := newTokenTestReconciler(c, nil)
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	assert.Equal(t, 0, secretGets, "disabled issuer must not touch Secrets")
}

func TestReconcileScopedToken_MintsVerifiableTokenAndReusesInSteadyState(t *testing.T) {
	pub, priv := newTestScopedTokenKey(t)
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	issuer, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "2026-12",
		PrivateKey:  priv,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
		Clock:       func() time.Time { return now },
	})
	require.NoError(t, err)

	sb := newTestSandboxForToken("box-a", "uid-a")
	secretWrites := 0
	c := newFakeClientWithInterceptor(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				secretWrites++
			}
			return cl.Create(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				secretWrites++
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	}, sb)

	r := newTokenTestReconciler(c, issuer)
	res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	assert.Equal(t, 50*time.Minute, res.RequeueAfter)
	assert.Equal(t, 1, secretWrites)

	secret := &corev1.Secret{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "box-a-router-token", Namespace: "team-a"}, secret))
	assert.Equal(t, corev1.SecretTypeOpaque, secret.Type)
	assert.Equal(t, NameHash("box-a"), secret.Labels[sandboxv1beta1.SandboxNameHashLabel])
	assert.Equal(t, "uid-a", secret.Labels[sandboxv1beta1.SandboxUIDLabel])
	assert.Equal(t, ScopedTokenCredentialValue, secret.Labels[ScopedTokenCredentialLabel])
	ownerRef := metav1.GetControllerOf(secret)
	require.NotNil(t, ownerRef)
	assert.Equal(t, types.UID("uid-a"), ownerRef.UID)
	assert.Equal(t, "2026-12", string(secret.Data[ScopedTokenSecretDataKeyIDKey]))
	assert.Equal(t, "uid-a", string(secret.Data[ScopedTokenSecretDataSandboxUIDKey]))
	assert.Equal(t, now.Add(time.Hour).Format(time.RFC3339), string(secret.Data[ScopedTokenSecretDataExpiresAtKey]))

	// Verify the minted token against sandbox-router's ScopedTokenAuthorizer.
	authorizer, err := authz.NewScopedTokenAuthorizer(authz.ScopedTokenOptions{
		VerificationKeys: map[string]ed25519.PublicKey{"2026-12": pub},
		Clock:            func() time.Time { return now },
	})
	require.NoError(t, err)

	token := string(secret.Data[ScopedTokenSecretDataTokenKey])
	req := httptest.NewRequest(http.MethodPost, "/process.v1.ProcessService/Execute", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	require.NoError(t, authorizer.Authorize(t.Context(), req, authz.AuthorizationTarget{
		Namespace:   "team-a",
		SandboxName: "box-a",
		SandboxUID:  "uid-a",
		Port:        9090,
		Method:      http.MethodPost,
		Path:        "/process.v1.ProcessService/Execute",
	}))

	// Token must be rejected for a replacement Sandbox with a new UID.
	err = authorizer.Authorize(t.Context(), req, authz.AuthorizationTarget{
		Namespace:   "team-a",
		SandboxName: "box-a",
		SandboxUID:  "uid-replacement",
		Port:        9090,
		Method:      http.MethodPost,
		Path:        "/process.v1.ProcessService/Execute",
	})
	require.ErrorIs(t, err, authz.ErrForbidden)

	// Steady-state reconcile before renewal window must not rewrite the Secret.
	now = now.Add(20 * time.Minute)
	res, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	assert.Equal(t, 30*time.Minute, res.RequeueAfter)
	assert.Equal(t, 1, secretWrites, "steady-state reconcile should not write Secret")

	// Reaching the renewal window rotates the token.
	now = now.Add(30 * time.Minute) // 10m left == RenewBefore
	res, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	assert.Equal(t, 50*time.Minute, res.RequeueAfter)
	assert.Equal(t, 2, secretWrites)

	rotated := &corev1.Secret{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "box-a-router-token", Namespace: "team-a"}, rotated))
	assert.NotEqual(t, token, string(rotated.Data[ScopedTokenSecretDataTokenKey]))
	assert.Equal(t, now.Add(time.Hour).Format(time.RFC3339), string(rotated.Data[ScopedTokenSecretDataExpiresAtKey]))
}

func TestReconcileScopedToken_KeyIDRotationRemintsImmediately(t *testing.T) {
	pub1, priv1 := newTestScopedTokenKey(t)
	pub2, priv2 := newTestScopedTokenKey(t)
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	issuer1, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "k1",
		PrivateKey:  priv1,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
		Clock:       func() time.Time { return now },
	})
	require.NoError(t, err)

	sb := newTestSandboxForToken("box-a", "uid-a")
	c := newFakeClient(sb)
	r := newTokenTestReconciler(c, issuer1)
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)

	// Switch issuer to k2 while k1 token still has 55m remaining.
	now = now.Add(5 * time.Minute)
	issuer2, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "k2",
		PrivateKey:  priv2,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
		Clock:       func() time.Time { return now },
	})
	require.NoError(t, err)
	r.ScopedTokenIssuer = issuer2

	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)

	secret := &corev1.Secret{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "box-a-router-token", Namespace: "team-a"}, secret))
	assert.Equal(t, "k2", string(secret.Data[ScopedTokenSecretDataKeyIDKey]))
	assert.True(t, strings.HasPrefix(string(secret.Data[ScopedTokenSecretDataTokenKey]), "v2.k2."))

	// Router with overlapping {k1, k2} keys accepts the rotated token.
	authorizer, err := authz.NewScopedTokenAuthorizer(authz.ScopedTokenOptions{
		VerificationKeys: map[string]ed25519.PublicKey{"k1": pub1, "k2": pub2},
		Clock:            func() time.Time { return now },
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/v1/files/x", nil)
	req.Header.Set("Authorization", "Bearer "+string(secret.Data[ScopedTokenSecretDataTokenKey]))
	require.NoError(t, authorizer.Authorize(t.Context(), req, authz.AuthorizationTarget{
		Namespace:   "team-a",
		SandboxName: "box-a",
		SandboxUID:  "uid-a",
		Port:        8080,
		Method:      http.MethodGet,
		Path:        "/v1/files/x",
	}))
}

func TestReconcileScopedToken_WarmPoolSkipAndMintOnAdoption(t *testing.T) {
	_, priv := newTestScopedTokenKey(t)
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	issuer, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "k1",
		PrivateKey:  priv,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
		Clock:       func() time.Time { return now },
	})
	require.NoError(t, err)

	sb := newTestSandboxForToken("warm-1", "uid-warm-1")
	sb.Labels = map[string]string{sandboxv1beta1.SandboxWarmPoolLabel: "pool-a"}
	c := newFakeClient(sb)
	r := newTokenTestReconciler(c, issuer)

	// Unclaimed warm-pool Sandbox must not receive a token Secret.
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	secret := &corev1.Secret{}
	err = c.Get(t.Context(), types.NamespacedName{Name: "warm-1-router-token", Namespace: "team-a"}, secret)
	assert.True(t, k8serrors.IsNotFound(err), "unclaimed warm-pool Sandbox should not have a token Secret")

	// Simulate SandboxClaim adoption removing the warm-pool label.
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sb), sb))
	delete(sb.Labels, sandboxv1beta1.SandboxWarmPoolLabel)
	require.NoError(t, c.Update(t.Context(), sb))

	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "warm-1-router-token", Namespace: "team-a"}, secret))
	assert.NotEmpty(t, secret.Data[ScopedTokenSecretDataTokenKey])
}

func TestReconcileScopedToken_DeletedOnSuspendAndRecreatedOnResume(t *testing.T) {
	_, priv := newTestScopedTokenKey(t)
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	issuer, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "k1",
		PrivateKey:  priv,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
		Clock:       func() time.Time { return now },
	})
	require.NoError(t, err)

	sb := newTestSandboxForToken("box-a", "uid-a")
	c := newFakeClient(sb)
	r := newTokenTestReconciler(c, issuer)

	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)

	secretKey := types.NamespacedName{Name: "box-a-router-token", Namespace: "team-a"}
	secret := &corev1.Secret{}
	require.NoError(t, c.Get(t.Context(), secretKey, secret))

	// Suspend deletes the controller-owned token Secret.
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sb), sb))
	sb.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	require.NoError(t, c.Update(t.Context(), sb))

	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	err = c.Get(t.Context(), secretKey, &corev1.Secret{})
	assert.True(t, k8serrors.IsNotFound(err), "suspended Sandbox must delete owned token Secret")

	// Resume mints a new token Secret.
	now = now.Add(5 * time.Minute)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sb), sb))
	sb.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeRunning
	require.NoError(t, c.Update(t.Context(), sb))

	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	resumed := &corev1.Secret{}
	require.NoError(t, c.Get(t.Context(), secretKey, resumed))
	assert.Equal(t, now.Add(time.Hour).Format(time.RFC3339), string(resumed.Data[ScopedTokenSecretDataExpiresAtKey]))
}

func TestReconcileScopedToken_DeletedOnExpiry(t *testing.T) {
	_, priv := newTestScopedTokenKey(t)
	now := time.Now().UTC().Truncate(time.Second)
	issuer, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "k1",
		PrivateKey:  priv,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
		Clock:       func() time.Time { return now },
	})
	require.NoError(t, err)

	sb := newTestSandboxForToken("box-exp", "uid-exp")
	c := newFakeClient(sb)
	r := newTokenTestReconciler(c, issuer)

	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)

	secretKey := types.NamespacedName{Name: "box-exp-router-token", Namespace: "team-a"}
	require.NoError(t, c.Get(t.Context(), secretKey, &corev1.Secret{}))

	// Expire the Sandbox (Retain policy) and run two reconciles (mark expired + teardown).
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sb), sb))
	past := metav1.NewTime(now.Add(-time.Minute))
	sb.Spec.ShutdownTime = &past
	sb.Spec.ShutdownPolicy = new(sandboxv1beta1.ShutdownPolicyRetain)
	require.NoError(t, c.Update(t.Context(), sb))

	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)

	err = c.Get(t.Context(), secretKey, &corev1.Secret{})
	assert.True(t, k8serrors.IsNotFound(err), "expired Sandbox must delete owned token Secret")
}

func TestReconcileScopedToken_CapsLifetimeToShutdownTimeWithoutHotLoop(t *testing.T) {
	_, priv := newTestScopedTokenKey(t)
	now := time.Now().UTC().Truncate(time.Second)
	issuer, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "k1",
		PrivateKey:  priv,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
		Clock:       func() time.Time { return now },
	})
	require.NoError(t, err)

	sb := newTestSandboxForToken("box-short", "uid-short")
	shutdownAt := metav1.NewTime(now.Add(5 * time.Minute))
	sb.Spec.ShutdownTime = &shutdownAt

	secretWrites := 0
	c := newFakeClientWithInterceptor(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				secretWrites++
			}
			return cl.Create(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				secretWrites++
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	}, sb)

	r := newTokenTestReconciler(c, issuer)
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	assert.Equal(t, 1, secretWrites)

	secret := &corev1.Secret{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "box-short-router-token", Namespace: "team-a"}, secret))
	assert.Equal(t, shutdownAt.Time.Format(time.RFC3339), string(secret.Data[ScopedTokenSecretDataExpiresAtKey]))

	// Reconciling again must NOT re-mint even though remaining < RenewBefore.
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	assert.Equal(t, 1, secretWrites, "token capped at shutdownTime must not hot-loop")
}

func TestReconcileScopedToken_RefusesUnownedAndForeignSecrets(t *testing.T) {
	_, priv := newTestScopedTokenKey(t)
	issuer, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "k1",
		PrivateKey:  priv,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
	})
	require.NoError(t, err)

	tests := []struct {
		name           string
		ownerRefs      []metav1.OwnerReference
		wantErrContain string
	}{
		{
			name:           "unowned secret",
			wantErrContain: "without a controller owner reference",
		},
		{
			name: "secret owned by another controller",
			ownerRefs: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "ConfigMap",
				Name:       "other",
				UID:        "other-uid",
				Controller: new(true),
			}},
			wantErrContain: "owned by ConfigMap/other",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sb := newTestSandboxForToken("box-a", "uid-a")
			existing := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "box-a-router-token",
					Namespace:       "team-a",
					OwnerReferences: tt.ownerRefs,
				},
				Data: map[string][]byte{"user-key": []byte("keep-me")},
			}
			c := newFakeClient(sb, existing)
			r := newTokenTestReconciler(c, issuer)

			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
			require.ErrorContains(t, err, tt.wantErrContain)

			// Original Secret content must remain untouched.
			got := &corev1.Secret{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(existing), got))
			assert.Equal(t, []byte("keep-me"), got.Data["user-key"])
			assert.NotContains(t, got.Data, ScopedTokenSecretDataTokenKey)

			// Suspending the Sandbox must also refuse to delete the unowned/foreign Secret.
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sb), sb))
			sb.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
			require.NoError(t, c.Update(t.Context(), sb))
			_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(existing), got))
			assert.Equal(t, []byte("keep-me"), got.Data["user-key"])
		})
	}
}

func TestReconcileScopedToken_RefreshesWhenShutdownTimeShortened(t *testing.T) {
	_, priv := newTestScopedTokenKey(t)
	now := time.Now().UTC().Truncate(time.Second)
	issuer, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "k1",
		PrivateKey:  priv,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
		Clock:       func() time.Time { return now },
	})
	require.NoError(t, err)

	sb := newTestSandboxForToken("box-shorten", "uid-shorten")
	secretWrites := 0
	c := newFakeClientWithInterceptor(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				secretWrites++
			}
			return cl.Create(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				secretWrites++
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	}, sb)

	r := newTokenTestReconciler(c, issuer)
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	assert.Equal(t, 1, secretWrites)

	secretKey := types.NamespacedName{Name: "box-shorten-router-token", Namespace: "team-a"}
	secret := &corev1.Secret{}
	require.NoError(t, c.Get(t.Context(), secretKey, secret))
	assert.Equal(t, now.Add(time.Hour).Format(time.RFC3339), string(secret.Data[ScopedTokenSecretDataExpiresAtKey]))

	// Shorten shutdownTime to 5m from now: controller must refresh the Secret to the tighter cap.
	shortened := metav1.NewTime(now.Add(5 * time.Minute))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sb), sb))
	sb.Spec.ShutdownTime = &shortened
	require.NoError(t, c.Update(t.Context(), sb))

	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.NoError(t, err)
	assert.Equal(t, 2, secretWrites, "shortening shutdownTime must refresh the managed Secret")

	require.NoError(t, c.Get(t.Context(), secretKey, secret))
	assert.Equal(t, shortened.Time.Format(time.RFC3339), string(secret.Data[ScopedTokenSecretDataExpiresAtKey]))

	// Next reconcile at the same shortened shutdownTime must not hot-loop.
	requeue, err := r.reconcileScopedToken(t.Context(), sb, NameHash(sb.Name))
	require.NoError(t, err)
	assert.Zero(t, requeue)
	assert.Equal(t, 2, secretWrites)
}

func TestReconcileScopedToken_SkipsWhenShutdownPassesMidReconcile(t *testing.T) {
	_, priv := newTestScopedTokenKey(t)
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	issuer, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "k1",
		PrivateKey:  priv,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
		Clock:       func() time.Time { return now },
	})
	require.NoError(t, err)

	t.Run("shutdown already passed deletes owned secret and does not mint", func(t *testing.T) {
		sb := newTestSandboxForToken("box-past", "uid-past")
		past := metav1.NewTime(now)
		sb.Spec.ShutdownTime = &past
		ownedSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "box-past-router-token",
				Namespace: "team-a",
				UID:       "sec-uid-1",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: sandboxv1beta1.GroupVersion.String(),
					Kind:       "Sandbox",
					Name:       sb.Name,
					UID:        sb.UID,
					Controller: new(true),
				}},
			},
		}
		c := newFakeClient(sb, ownedSecret)
		r := newTokenTestReconciler(c, issuer)

		requeue, err := r.reconcileScopedToken(t.Context(), sb, NameHash(sb.Name))
		require.NoError(t, err)
		assert.Zero(t, requeue)
		err = c.Get(t.Context(), client.ObjectKeyFromObject(ownedSecret), &corev1.Secret{})
		assert.True(t, k8serrors.IsNotFound(err))
	})

	t.Run("less than 1s remaining deletes owned secret and skips minting", func(t *testing.T) {
		sb := newTestSandboxForToken("box-subsec", "uid-subsec")
		almost := metav1.NewTime(now.Add(500 * time.Millisecond))
		sb.Spec.ShutdownTime = &almost
		ownedSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "box-subsec-router-token",
				Namespace: "team-a",
				UID:       "sec-uid-subsec",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: sandboxv1beta1.GroupVersion.String(),
					Kind:       "Sandbox",
					Name:       sb.Name,
					UID:        sb.UID,
					Controller: new(true),
				}},
			},
		}
		c := newFakeClient(sb, ownedSecret)
		r := newTokenTestReconciler(c, issuer)

		requeue, err := r.reconcileScopedToken(t.Context(), sb, NameHash(sb.Name))
		require.NoError(t, err)
		assert.Zero(t, requeue)
		err = c.Get(t.Context(), client.ObjectKeyFromObject(ownedSecret), &corev1.Secret{})
		assert.True(t, k8serrors.IsNotFound(err))
	})

	t.Run("less than 1s remaining leaves unowned and foreign secrets untouched", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			ownerRefs []metav1.OwnerReference
		}{
			{name: "unowned"},
			{
				name: "foreign",
				ownerRefs: []metav1.OwnerReference{{
					APIVersion: "v1",
					Kind:       "ConfigMap",
					Name:       "other",
					UID:        "other-uid",
					Controller: new(true),
				}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sb := newTestSandboxForToken("box-subsec-"+tc.name, types.UID("uid-subsec-"+tc.name))
				almost := metav1.NewTime(now.Add(500 * time.Millisecond))
				sb.Spec.ShutdownTime = &almost
				existing := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:            ScopedTokenSecretName(sb.Name),
						Namespace:       "team-a",
						OwnerReferences: tc.ownerRefs,
					},
					Data: map[string][]byte{"keep": []byte("yes")},
				}
				c := newFakeClient(sb, existing)
				r := newTokenTestReconciler(c, issuer)

				requeue, err := r.reconcileScopedToken(t.Context(), sb, NameHash(sb.Name))
				require.NoError(t, err)
				assert.Zero(t, requeue)

				got := &corev1.Secret{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(existing), got))
				assert.Equal(t, []byte("yes"), got.Data["keep"])
			})
		}
	})
}

func TestReconcileScopedToken_RecoversOwnedSecretMissingFromFilteredCache(t *testing.T) {
	_, priv := newTestScopedTokenKey(t)
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	issuer, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "k1",
		PrivateKey:  priv,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
		Clock:       func() time.Time { return now },
	})
	require.NoError(t, err)

	sb := newTestSandboxForToken("box-unlabeled", "uid-unlabeled")
	unlabeledOwned := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "box-unlabeled-router-token",
			Namespace: "team-a",
			UID:       "sec-uid-unlabeled",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: sandboxv1beta1.GroupVersion.String(),
				Kind:       "Sandbox",
				Name:       sb.Name,
				UID:        sb.UID,
				Controller: new(true),
			}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{ScopedTokenSecretDataTokenKey: []byte("stale")},
	}

	// Simulate a label-filtered Secret cache backed by an unfiltered APIReader.
	liveClient := newFakeClient(sb, unlabeledOwned)
	filteredClient := newFakeClientWithInterceptor(interceptor.Funcs{
		Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := liveClient.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if sec, ok := obj.(*corev1.Secret); ok && sec.Labels[ScopedTokenCredentialLabel] != ScopedTokenCredentialValue {
				return k8serrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, key.Name)
			}
			return nil
		},
		Patch: func(ctx context.Context, _ client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			return liveClient.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			return liveClient.Delete(ctx, obj, opts...)
		},
	})

	r := &SandboxReconciler{
		Client:            filteredClient,
		APIReader:         liveClient,
		Scheme:            Scheme,
		Tracer:            asmetrics.NewNoOp(),
		ClusterDomain:     "cluster.local",
		ScopedTokenIssuer: issuer,
	}

	// Active reconcile must recover via APIReader and restore the credential label + fresh token.
	_, err = r.reconcileScopedToken(t.Context(), sb, NameHash(sb.Name))
	require.NoError(t, err)
	repaired := &corev1.Secret{}
	require.NoError(t, liveClient.Get(t.Context(), client.ObjectKeyFromObject(unlabeledOwned), repaired))
	assert.Equal(t, ScopedTokenCredentialValue, repaired.Labels[ScopedTokenCredentialLabel])
	assert.NotEqual(t, "stale", string(repaired.Data[ScopedTokenSecretDataTokenKey]))

	// Strip the label again and verify suspend cleanup still deletes the owned Secret via APIReader.
	delete(repaired.Labels, ScopedTokenCredentialLabel)
	require.NoError(t, liveClient.Update(t.Context(), repaired))

	sb.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	_, err = r.reconcileScopedToken(t.Context(), sb, NameHash(sb.Name))
	require.NoError(t, err)
	err = liveClient.Get(t.Context(), client.ObjectKeyFromObject(unlabeledOwned), &corev1.Secret{})
	assert.True(t, k8serrors.IsNotFound(err))
}

func TestDeleteOwnedScopedTokenSecret_UsesUIDAndResourceVersionPreconditions(t *testing.T) {
	_, priv := newTestScopedTokenKey(t)
	issuer, err := NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       "k1",
		PrivateKey:  priv,
		TTL:         time.Hour,
		RenewBefore: 10 * time.Minute,
	})
	require.NoError(t, err)

	sb := newTestSandboxForToken("box-precond", "uid-precond")
	ownedSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "box-precond-router-token",
			Namespace:       "team-a",
			UID:             "sec-uid-precond",
			ResourceVersion: "42",
			Labels: map[string]string{
				ScopedTokenCredentialLabel: ScopedTokenCredentialValue,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: sandboxv1beta1.GroupVersion.String(),
				Kind:       "Sandbox",
				Name:       sb.Name,
				UID:        sb.UID,
				Controller: new(true),
			}},
		},
	}

	var capturedPrecond *metav1.Preconditions
	c := newFakeClientWithInterceptor(interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				delOpts := &client.DeleteOptions{}
				for _, opt := range opts {
					opt.ApplyToDelete(delOpts)
				}
				capturedPrecond = delOpts.Preconditions
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}, sb, ownedSecret)

	r := newTokenTestReconciler(c, issuer)
	require.NoError(t, r.deleteOwnedScopedTokenSecret(t.Context(), sb))
	require.NotNil(t, capturedPrecond, "Secret delete must pass preconditions")
	require.NotNil(t, capturedPrecond.UID)
	require.NotNil(t, capturedPrecond.ResourceVersion)
	assert.Equal(t, types.UID("sec-uid-precond"), *capturedPrecond.UID)
	assert.Equal(t, "42", *capturedPrecond.ResourceVersion)
}
