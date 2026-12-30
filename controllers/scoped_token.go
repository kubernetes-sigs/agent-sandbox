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
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/sandbox-router/authz"
)

const (
	// ScopedTokenCredentialLabel marks Secrets managed by the controller-side
	// scoped-token issuer. When issuance is enabled, the manager's Secret
	// informer cache scopes to this label so unrelated cluster Secrets are
	// never watched or cached.
	ScopedTokenCredentialLabel = "agents.x-k8s.io/credential-type"
	// ScopedTokenCredentialValue is the value of ScopedTokenCredentialLabel on
	// controller-managed router scoped-token Secrets.
	ScopedTokenCredentialValue = "router-scoped-token"

	// ScopedTokenSecretDataTokenKey holds the signed v2 sandbox-scoped bearer
	// token in the controller-managed Secret.
	ScopedTokenSecretDataTokenKey = "token"
	// ScopedTokenSecretDataExpiresAtKey holds the token's RFC3339 UTC expiry.
	ScopedTokenSecretDataExpiresAtKey = "expires-at"
	// ScopedTokenSecretDataKeyIDKey holds the Ed25519 key ID used to sign the token.
	ScopedTokenSecretDataKeyIDKey = "kid"
	// ScopedTokenSecretDataSandboxUIDKey holds the Sandbox UID bound into the token.
	ScopedTokenSecretDataSandboxUIDKey = "sandbox-uid"

	// DefaultScopedTokenTTL is the default lifetime for controller-minted
	// scoped-token v2 credentials.
	DefaultScopedTokenTTL = time.Hour
	// DefaultScopedTokenRenewBefore is how far ahead of expiry a managed
	// scoped-token Secret is rotated with a freshly minted token.
	DefaultScopedTokenRenewBefore = 10 * time.Minute

	scopedTokenSecretSuffix = "-router-token"
	minScopedTokenRenewWait = time.Second
)

// ScopedTokenIssuerOptions configures a ScopedTokenIssuer.
type ScopedTokenIssuerOptions struct {
	// KeyID identifies the Ed25519 signing key in minted v2 tokens.
	KeyID string
	// PrivateKey is the 64-byte Ed25519 private key used to sign tokens.
	PrivateKey ed25519.PrivateKey
	// TTL is the lifetime of each minted token (must be >= 2s).
	TTL time.Duration
	// RenewBefore controls how far ahead of expiry the controller rotates a
	// managed token Secret (must be > 0 and < TTL).
	RenewBefore time.Duration
	// Clock returns the current time; nil defaults to time.Now.
	Clock func() time.Time
}

// ScopedTokenIssuer mints per-Sandbox scoped-token v2 credentials using an
// Ed25519 private key held by the controller.
type ScopedTokenIssuer struct {
	keyID       string
	privateKey  ed25519.PrivateKey
	ttl         time.Duration
	renewBefore time.Duration
	clock       func() time.Time
}

// NewScopedTokenIssuer validates opts and constructs a ScopedTokenIssuer.
func NewScopedTokenIssuer(opts ScopedTokenIssuerOptions) (*ScopedTokenIssuer, error) {
	if opts.KeyID == "" {
		return nil, errors.New("scoped token issuer: key ID is required")
	}
	if len(opts.PrivateKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("scoped token issuer: private key must be %d bytes, got %d",
			ed25519.PrivateKeySize, len(opts.PrivateKey))
	}
	if opts.TTL < 2*time.Second {
		return nil, fmt.Errorf("scoped token issuer: ttl must be at least %s, got %s", 2*time.Second, opts.TTL)
	}
	if opts.RenewBefore <= 0 {
		return nil, fmt.Errorf("scoped token issuer: renew-before must be positive, got %s", opts.RenewBefore)
	}
	if opts.RenewBefore >= opts.TTL {
		return nil, fmt.Errorf("scoped token issuer: renew-before (%s) must be less than ttl (%s)", opts.RenewBefore, opts.TTL)
	}
	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}
	// Validate keyID and signing inputs eagerly via a probe mint so invalid
	// key IDs fail at startup rather than on the first Sandbox reconcile.
	keyCopy := append(ed25519.PrivateKey(nil), opts.PrivateKey...)
	if _, _, err := authz.MintScopedTokenV2SandboxAt(keyCopy, opts.KeyID, "probe", "probe", "probe", clock(), opts.TTL); err != nil {
		return nil, fmt.Errorf("scoped token issuer: %w", err)
	}
	return &ScopedTokenIssuer{
		keyID:       opts.KeyID,
		privateKey:  keyCopy,
		ttl:         opts.TTL,
		renewBefore: opts.RenewBefore,
		clock:       clock,
	}, nil
}

// LoadScopedTokenIssuerFromFile reads a JSON Ed25519 signing key file (matching
// authz.ParseScopedTokenSigningKey) and returns a configured ScopedTokenIssuer.
func LoadScopedTokenIssuerFromFile(path string, ttl, renewBefore time.Duration) (*ScopedTokenIssuer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read scoped token signing key file %q: %w", path, err)
	}
	keyID, privateKey, err := authz.ParseScopedTokenSigningKey(data)
	if err != nil {
		return nil, fmt.Errorf("parse scoped token signing key file %q: %w", path, err)
	}
	return NewScopedTokenIssuer(ScopedTokenIssuerOptions{
		KeyID:       keyID,
		PrivateKey:  privateKey,
		TTL:         ttl,
		RenewBefore: renewBefore,
	})
}

// KeyID returns the active Ed25519 key ID stamped into minted v2 tokens.
func (i *ScopedTokenIssuer) KeyID() string {
	return i.keyID
}

// Now returns the issuer's current time in UTC.
func (i *ScopedTokenIssuer) Now() time.Time {
	return i.clock().UTC()
}

// ScopedTokenSecretName returns the deterministic Secret name used to deliver
// a Sandbox's router scoped token. For names where "<name>-router-token" fits
// within Kubernetes' 253-character DNS-1123 subdomain limit, that exact name
// is returned; longer names are truncated and disambiguated with NameHash.
func ScopedTokenSecretName(sandboxName string) string {
	direct := sandboxName + scopedTokenSecretSuffix
	if len(direct) <= validation.DNS1123SubdomainMaxLength {
		return direct
	}
	hash := NameHash(sandboxName)
	tail := "-" + hash + scopedTokenSecretSuffix
	maxPrefix := validation.DNS1123SubdomainMaxLength - len(tail)
	prefix := strings.TrimRight(sandboxName[:maxPrefix], "-.")
	if prefix == "" {
		return "sandbox" + tail
	}
	return prefix + tail
}

func isUnclaimedWarmPoolSandbox(sandbox *sandboxv1beta1.Sandbox) bool {
	return sandbox.Labels != nil && sandbox.Labels[sandboxv1beta1.SandboxWarmPoolLabel] != ""
}

func earliestPositiveDuration(a, b time.Duration) time.Duration {
	switch {
	case a <= 0:
		return b
	case b <= 0:
		return a
	case a < b:
		return a
	default:
		return b
	}
}

// shutdownDeadline returns the Sandbox's shutdownTime truncated to the
// one-second resolution of scoped-token exp claims.
func shutdownDeadline(sandbox *sandboxv1beta1.Sandbox) (time.Time, bool) {
	if sandbox.Spec.ShutdownTime == nil {
		return time.Time{}, false
	}
	return sandbox.Spec.ShutdownTime.Time.UTC().Truncate(time.Second), true
}

// effectiveTTL bounds the minted token lifetime by the Sandbox's shutdownTime
// when set, so credentials do not outlive the Sandbox's configured expiry.
// Callers must verify that at least one second remains before shutdownTime.
func (i *ScopedTokenIssuer) effectiveTTL(sandbox *sandboxv1beta1.Sandbox, now time.Time) time.Duration {
	if sandbox.Spec.ShutdownTime == nil {
		return i.ttl
	}
	remaining := sandbox.Spec.ShutdownTime.Time.Sub(now)
	if remaining < i.ttl {
		return remaining
	}
	return i.ttl
}

func (i *ScopedTokenIssuer) renewDelay(sandbox *sandboxv1beta1.Sandbox, expiresAt, now time.Time) time.Duration {
	if shutdownSec, ok := shutdownDeadline(sandbox); ok && expiresAt.Equal(shutdownSec) {
		// Token expiry already matches the Sandbox's shutdownTime;
		// checkSandboxExpiry schedules teardown, so no further renewal is required.
		return 0
	}
	remaining := expiresAt.Sub(now)
	if remaining <= i.renewBefore {
		return minScopedTokenRenewWait
	}
	return max(remaining-i.renewBefore, minScopedTokenRenewWait)
}

func desiredScopedTokenLabels(sandbox *sandboxv1beta1.Sandbox, nameHash string) map[string]string {
	return map[string]string{
		sandboxv1beta1.SandboxNameHashLabel: nameHash,
		sandboxv1beta1.SandboxUIDLabel:      string(sandbox.UID),
		ScopedTokenCredentialLabel:          ScopedTokenCredentialValue,
	}
}

func (i *ScopedTokenIssuer) secretNeedsRefresh(secret *corev1.Secret, sandbox *sandboxv1beta1.Sandbox, nameHash string, now time.Time) (bool, time.Time) {
	if secret.Data == nil {
		return true, time.Time{}
	}
	if len(secret.Data[ScopedTokenSecretDataTokenKey]) == 0 {
		return true, time.Time{}
	}
	if string(secret.Data[ScopedTokenSecretDataKeyIDKey]) != i.keyID {
		return true, time.Time{}
	}
	if string(secret.Data[ScopedTokenSecretDataSandboxUIDKey]) != string(sandbox.UID) {
		return true, time.Time{}
	}
	expiresAt, err := time.Parse(time.RFC3339, string(secret.Data[ScopedTokenSecretDataExpiresAtKey]))
	if err != nil {
		return true, time.Time{}
	}
	for k, want := range desiredScopedTokenLabels(sandbox, nameHash) {
		if secret.Labels[k] != want {
			return true, time.Time{}
		}
	}
	if shutdownSec, ok := shutdownDeadline(sandbox); ok {
		if expiresAt.After(shutdownSec) {
			// shutdownTime was shortened below the stored token's expiry;
			// refresh so the managed Secret carries the tighter deadline.
			return true, expiresAt
		}
		if expiresAt.Equal(shutdownSec) {
			return false, expiresAt
		}
	}
	if expiresAt.Sub(now) <= i.renewBefore {
		return true, expiresAt
	}
	return false, expiresAt
}

// getScopedTokenSecret reads the Sandbox's token Secret from the cached client
// and falls back to APIReader on NotFound. Because the Secret informer cache
// filters on ScopedTokenCredentialLabel, a managed Secret whose label was
// stripped (or a colliding unowned Secret without that label) is absent from
// the cache; the fallback lets active reconciliation repair or reject it and
// ensures suspend/expiry cleanup never misses an owned Secret.
func (r *SandboxReconciler) getScopedTokenSecret(ctx context.Context, key types.NamespacedName) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	err := r.Get(ctx, key, secret)
	if err == nil || !k8serrors.IsNotFound(err) || r.APIReader == nil {
		return secret, err
	}
	live := &corev1.Secret{}
	if liveErr := r.APIReader.Get(ctx, key, live); liveErr != nil {
		return nil, liveErr
	}
	return live, nil
}

// reconcileScopedToken ensures a controller-owned Secret carrying a fresh
// sandbox-scoped v2 router token exists for active Sandboxes, and removes any
// owned token Secret while the Sandbox is suspended or still unclaimed in a
// warm pool.
func (r *SandboxReconciler) reconcileScopedToken(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, nameHash string) (time.Duration, error) {
	if r.ScopedTokenIssuer == nil {
		return 0, nil
	}
	logger := log.FromContext(ctx)

	if sandbox.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended || isUnclaimedWarmPoolSandbox(sandbox) {
		logger.V(4).Info("Skipping scoped token issuance for suspended or unclaimed warm-pool Sandbox",
			"Sandbox.Namespace", sandbox.Namespace, "Sandbox.Name", sandbox.Name)
		return 0, r.deleteOwnedScopedTokenSecret(ctx, sandbox)
	}
	if sandbox.UID == "" {
		return 0, nil
	}

	now := r.ScopedTokenIssuer.Now()
	if sandbox.Spec.ShutdownTime != nil {
		if !sandbox.Spec.ShutdownTime.Time.After(now) {
			logger.V(4).Info("Skipping scoped token issuance because shutdownTime has passed",
				"Sandbox.Namespace", sandbox.Namespace, "Sandbox.Name", sandbox.Name)
			return 0, r.deleteOwnedScopedTokenSecret(ctx, sandbox)
		}
		if now.Add(time.Second).After(sandbox.Spec.ShutdownTime.Time) {
			// Less than one second remains before shutdownTime; any minted
			// token would outlive shutdownTime because exp has 1s resolution.
			// Remove any existing owned Secret immediately rather than waiting
			// for checkSandboxExpiry's minimum requeue window.
			logger.V(4).Info("Skipping scoped token issuance with less than 1s remaining before shutdownTime",
				"Sandbox.Namespace", sandbox.Namespace, "Sandbox.Name", sandbox.Name)
			return 0, r.deleteOwnedScopedTokenSecret(ctx, sandbox)
		}
	}

	secretName := ScopedTokenSecretName(sandbox.Name)
	secret, err := r.getScopedTokenSecret(ctx, types.NamespacedName{Name: secretName, Namespace: sandbox.Namespace})
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			logger.Error(err, "Failed to get scoped token Secret",
				"Secret.Namespace", sandbox.Namespace, "Secret.Name", secretName)
			return 0, fmt.Errorf("scoped token secret get failed: %w", err)
		}

		ttl := r.ScopedTokenIssuer.effectiveTTL(sandbox, now)
		token, expiresAt, err := authz.MintScopedTokenV2SandboxAt(
			r.ScopedTokenIssuer.privateKey,
			r.ScopedTokenIssuer.keyID,
			sandbox.Namespace,
			sandbox.Name,
			string(sandbox.UID),
			now,
			ttl,
		)
		if err != nil {
			return 0, fmt.Errorf("mint scoped token: %w", err)
		}

		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: sandbox.Namespace,
				Labels:    desiredScopedTokenLabels(sandbox, nameHash),
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				ScopedTokenSecretDataTokenKey:      []byte(token),
				ScopedTokenSecretDataExpiresAtKey:  []byte(expiresAt.Format(time.RFC3339)),
				ScopedTokenSecretDataKeyIDKey:      []byte(r.ScopedTokenIssuer.keyID),
				ScopedTokenSecretDataSandboxUIDKey: []byte(sandbox.UID),
			},
		}
		if err := ctrl.SetControllerReference(sandbox, secret, r.Scheme); err != nil {
			return 0, fmt.Errorf("SetControllerReference for scoped token Secret failed: %w", err)
		}
		logger.Info("Creating scoped token Secret",
			"Secret.Namespace", secret.Namespace, "Secret.Name", secret.Name,
			"kid", r.ScopedTokenIssuer.keyID, "expiresAt", expiresAt.Format(time.RFC3339))
		if err := r.Create(ctx, secret, client.FieldOwner(sandboxControllerFieldOwner)); err != nil {
			return 0, fmt.Errorf("failed to create scoped token Secret: %w", err)
		}
		return r.ScopedTokenIssuer.renewDelay(sandbox, expiresAt, now), nil
	}

	ownership, controllerRef := checkOwnership(secret, sandbox)
	switch ownership {
	case resourceOwnedByOther:
		logger.Info("Refusing to overwrite scoped token Secret owned by a different controller",
			"Secret.Name", secret.Name, "Sandbox.Name", sandbox.Name,
			"Owner.Kind", controllerRef.Kind, "Owner.Name", controllerRef.Name, "Owner.UID", controllerRef.UID)
		return 0, fmt.Errorf("scoped token secret %q is owned by %s/%s (UID: %s), not by sandbox %q",
			secret.Name, controllerRef.Kind, controllerRef.Name, controllerRef.UID, sandbox.Name)
	case resourceUnowned:
		logger.Info("Refusing to overwrite unowned Secret for scoped token delivery",
			"Secret.Name", secret.Name, "Sandbox.Name", sandbox.Name)
		return 0, fmt.Errorf("scoped token secret %q exists without a controller owner reference; refusing to overwrite", secret.Name)
	case resourceOwnedBySandbox:
	}

	needsRefresh, expiresAt := r.ScopedTokenIssuer.secretNeedsRefresh(secret, sandbox, nameHash, now)
	if !needsRefresh {
		delay := r.ScopedTokenIssuer.renewDelay(sandbox, expiresAt, now)
		logger.V(4).Info("Scoped token Secret is valid",
			"Secret.Namespace", secret.Namespace, "Secret.Name", secret.Name,
			"expiresAt", expiresAt.Format(time.RFC3339), "requeueAfter", delay)
		return delay, nil
	}

	ttl := r.ScopedTokenIssuer.effectiveTTL(sandbox, now)
	token, newExpiresAt, err := authz.MintScopedTokenV2SandboxAt(
		r.ScopedTokenIssuer.privateKey,
		r.ScopedTokenIssuer.keyID,
		sandbox.Namespace,
		sandbox.Name,
		string(sandbox.UID),
		now,
		ttl,
	)
	if err != nil {
		return 0, fmt.Errorf("mint scoped token: %w", err)
	}

	patch := client.MergeFromWithOptions(secret.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if secret.Labels == nil {
		secret.Labels = make(map[string]string, 3)
	}
	maps.Copy(secret.Labels, desiredScopedTokenLabels(sandbox, nameHash))
	if secret.Data == nil {
		secret.Data = make(map[string][]byte, 4)
	}
	secret.Data[ScopedTokenSecretDataTokenKey] = []byte(token)
	secret.Data[ScopedTokenSecretDataExpiresAtKey] = []byte(newExpiresAt.Format(time.RFC3339))
	secret.Data[ScopedTokenSecretDataKeyIDKey] = []byte(r.ScopedTokenIssuer.keyID)
	secret.Data[ScopedTokenSecretDataSandboxUIDKey] = []byte(sandbox.UID)

	logger.Info("Rotating scoped token Secret",
		"Secret.Namespace", secret.Namespace, "Secret.Name", secret.Name,
		"kid", r.ScopedTokenIssuer.keyID, "expiresAt", newExpiresAt.Format(time.RFC3339))
	if err := r.Patch(ctx, secret, patch, client.FieldOwner(sandboxControllerFieldOwner)); err != nil {
		return 0, fmt.Errorf("failed to update scoped token Secret: %w", err)
	}
	return r.ScopedTokenIssuer.renewDelay(sandbox, newExpiresAt, now), nil
}

// deleteOwnedScopedTokenSecret deletes the Sandbox's scoped-token Secret if it
// exists and is controlled by this Sandbox. Unowned and foreign Secrets are
// never deleted.
func (r *SandboxReconciler) deleteOwnedScopedTokenSecret(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) error {
	if r.ScopedTokenIssuer == nil {
		return nil
	}
	logger := log.FromContext(ctx)
	secretName := ScopedTokenSecretName(sandbox.Name)
	secret, err := r.getScopedTokenSecret(ctx, types.NamespacedName{Name: secretName, Namespace: sandbox.Namespace})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get scoped token Secret: %w", err)
	}
	ownership, controllerRef := checkOwnership(secret, sandbox)
	switch ownership {
	case resourceOwnedBySandbox:
		logger.Info("Deleting owned scoped token Secret",
			"Secret.Namespace", secret.Namespace, "Secret.Name", secret.Name, "Sandbox.Name", sandbox.Name)
		var deleteOpts []client.DeleteOption
		if secret.UID != "" || secret.ResourceVersion != "" {
			precond := client.Preconditions{}
			if secret.UID != "" {
				precond.UID = &secret.UID
			}
			if secret.ResourceVersion != "" {
				precond.ResourceVersion = &secret.ResourceVersion
			}
			deleteOpts = append(deleteOpts, precond)
		}
		if err := r.Delete(ctx, secret, deleteOpts...); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete scoped token Secret: %w", err)
		}
	case resourceUnowned:
		logger.V(4).Info("Skipping scoped token Secret deletion: Secret has no controllerRef pointing to this sandbox",
			"Secret.Name", secret.Name, "Sandbox.Name", sandbox.Name)
	case resourceOwnedByOther:
		logger.V(4).Info("Skipping scoped token Secret deletion: Secret is owned by a different controller",
			"Secret.Name", secret.Name, "Sandbox.Name", sandbox.Name,
			"Owner.Kind", controllerRef.Kind, "Owner.Name", controllerRef.Name, "Owner.UID", controllerRef.UID)
	}
	return nil
}
