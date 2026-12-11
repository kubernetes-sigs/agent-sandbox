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

package snapshots

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
	"sigs.k8s.io/agent-sandbox/internal/lifecycle"
)

// Sandbox adds GKE snapshot semantics to a core SDK sandbox handle. The
// embedded handle keeps Run/Files/Commands/IsSuspended/Disconnect; Suspend,
// Resume, Restore, and Close gain snapshot behavior.
type Sandbox struct {
	*sandbox.Sandbox
	log logr.Logger
	// onClosed evicts this wrapper from the owning client's cache after a
	// successful Close; nil for handles built outside a Client.
	onClosed func()
	// client/cacheKey track the owning client's cache entry so Open can
	// re-register after a new claim identity.
	client   *Client
	cacheKey wrapperKey

	mu     sync.Mutex // guards engine
	engine *Engine

	// claimUID/sandboxUID identify the Kubernetes objects this wrapper was
	// created for, so a same-name replacement never inherits cleanup state.
	claimUID   types.UID
	sandboxUID types.UID

	// lifecycleMu rejects concurrent Resume/Restore: their annotation steps
	// run outside the core SDK's lifecycle semaphore. Wrappers sharing an
	// engine share this lock.
	lifecycleMu *sync.Mutex
}

// core returns the embedded handle. The pointer is immutable per wrapper.
func (s *Sandbox) core() *sandbox.Sandbox { return s.Sandbox }

func newSandbox(sb *sandbox.Sandbox, k8s *sandbox.K8sHelper, namespace string, log logr.Logger) *Sandbox {
	return &Sandbox{
		Sandbox:     sb,
		engine:      newEngine(k8s, namespace, sb.SandboxName(), log),
		log:         log,
		lifecycleMu: &sync.Mutex{},
	}
}

// Snapshots returns the engine for manual snapshot operations.
func (s *Sandbox) Snapshots() *Engine {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.engine
}

// Open opens or reconnects the sandbox through the core SDK. It rebinds the
// engine when opening resolves a new sandbox identity, and keeps the engine
// and its recorded triggers when reconnecting the same sandbox.
func (s *Sandbox) Open(ctx context.Context) error {
	s.mu.Lock()
	beforeEngine := s.engine
	s.mu.Unlock()
	before := s.SandboxName()
	err := s.core().Open(ctx)
	if err != nil {
		return err
	}
	if name := s.SandboxName(); name != before {
		s.mu.Lock()
		// Publish only if no later lifecycle operation replaced the engine
		// while this Open ran; a stale Open must not clobber it.
		rebound := s.engine == beforeEngine
		if rebound {
			s.engine = newEngine(beforeEngine.k8s, beforeEngine.namespace, name, s.log)
		}
		s.mu.Unlock()
		if rebound && s.client != nil {
			s.client.reregister(ctx, s)
		}
	}
	return nil
}

// closeCleanupBudget bounds trigger cleanup during Close.
const closeCleanupBudget = 30 * time.Second

// Close deletes the manual triggers this handle created, then deletes the
// claim through the core SDK. It logs cleanup failures and still deletes
// the claim.
func (s *Sandbox) Close(ctx context.Context) error {
	e := s.Snapshots()
	// Cancel and drain in-flight Creates so every trigger they recorded is
	// in the list CleanupTriggers snapshots.
	e.beginClose()
	e.inflight.Wait()
	// Detach from the caller's cancellation: an expired caller context must
	// not skip trigger deletion, mirroring the core Close's detached cleanup.
	cleanupCtx, cancel := context.WithTimeout(context.Background(), closeCleanupBudget)
	defer cancel()
	if err := e.CleanupTriggers(cleanupCtx); err != nil {
		s.log.Error(err, "manual trigger cleanup failed before close")
	}
	err := s.core().Close(ctx)
	if err == nil && s.onClosed != nil {
		s.onClosed()
	}
	return err
}

type suspendOptions struct {
	withoutSnapshot bool
	timeout         time.Duration
}

// SuspendOption configures Suspend.
type SuspendOption func(*suspendOptions)

// WithoutSnapshot skips the snapshot taken before suspending (the default
// takes one, matching Python snapshot_before_suspend=True).
func WithoutSnapshot() SuspendOption {
	return func(o *suspendOptions) { o.withoutSnapshot = true }
}

// WithSuspendTimeout bounds the whole operation: snapshot plus suspension.
func WithSuspendTimeout(d time.Duration) SuspendOption {
	return func(o *suspendOptions) {
		if d > 0 {
			o.timeout = d
		}
	}
}

// Suspend snapshots the sandbox (unless WithoutSnapshot), then suspends it
// through the core SDK, which waits for the controller to terminate the pod.
// A snapshot failure aborts before operatingMode changes. An already-suspended
// sandbox skips the snapshot and completes the suspension (retry-safe).
func (s *Sandbox) Suspend(ctx context.Context, opts ...SuspendOption) error {
	var o suspendOptions
	for _, opt := range opts {
		opt(&o)
	}
	if o.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.timeout)
		defer cancel()
	}
	var baseOpts []sandbox.CallOption
	if o.timeout > 0 {
		baseOpts = append(baseOpts, sandbox.WithTimeout(o.timeout))
	}

	// A retry after a timed-out Suspend must not snapshot a pod that is
	// already gone. The core Suspend completes an in-flight suspension.
	suspended, err := s.IsSuspended(ctx)
	if err != nil {
		return err
	}
	if suspended {
		return s.core().Suspend(ctx, baseOpts...)
	}

	e := s.Snapshots()
	if !o.withoutSnapshot {
		// Resolve the hash before the pod goes away: snapshot grouping needs
		// it. WithoutSnapshot skips the snapshot, so it skips the hash too.
		if _, err := e.nameHash(ctx); err != nil {
			return fmt.Errorf("snapshots: cannot suspend: %w", err)
		}
		var callOpts []CallOption
		if o.timeout > 0 {
			callOpts = append(callOpts, WithTimeout(o.timeout))
		}
		if _, err := e.Create(ctx, "suspend-"+s.SandboxName(), callOpts...); err != nil {
			return fmt.Errorf("snapshots: snapshot before suspend: %w", err)
		}
	}
	return s.core().Suspend(ctx, baseOpts...)
}

// Resume brings a suspended sandbox back from its latest snapshot, pinning
// the restore target so the controller cannot pick a newer one mid-resume.
// With no snapshots it clears the target and resumes fresh.
func (s *Sandbox) Resume(ctx context.Context, opts ...CallOption) (*RestoreResult, error) {
	// The annotation steps run outside the core lifecycle semaphore, so
	// reject a concurrent Resume/Restore instead of interleaving writes.
	if !s.lifecycleMu.TryLock() {
		return nil, fmt.Errorf("snapshots: another Resume or Restore is in progress")
	}
	defer s.lifecycleMu.Unlock()
	// One deadline covers listing, annotation propagation, the core resume,
	// and restore verification. The default matches Restore; a shorter
	// parent deadline still wins.
	budget := callTimeout(opts)
	if budget == 0 {
		budget = defaultSnapshotTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	suspended, err := s.IsSuspended(ctx)
	if err != nil {
		return nil, err
	}
	e := s.Snapshots()
	if !suspended {
		if err := s.core().Resume(ctx, baseCallOpts(opts)...); err != nil {
			return nil, err
		}
		pin := e.pendingRestore
		if pin.snapshotUID == "" || pin.claimName != s.ClaimName() {
			return &RestoreResult{}, nil
		}
		claim, err := e.k8s.ExtensionsClient.SandboxClaims(e.namespace).Get(ctx, pin.claimName, metav1.GetOptions{})
		if err != nil && !k8serrors.IsNotFound(err) {
			return nil, fmt.Errorf("snapshots: read claim %s to verify restore target: %w", pin.claimName, err)
		}
		e.pendingRestore = restorePin{}
		if k8serrors.IsNotFound(err) || claim.UID != pin.claimUID ||
			claim.Spec.AdditionalPodMetadata.Annotations[restoreAnnotation] != pin.snapshotUID {
			return &RestoreResult{}, nil
		}
		defer s.clearPin(e, pin)
		return e.verifyRestore(ctx, pin.snapshotUID)
	}

	// Pin the restore target to the captured latest snapshot: leaving the
	// choice to the controller lets a snapshot created mid-resume win, and
	// verification would then fail against a different snapshot.
	var latest string
	snaps, err := e.List(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("snapshots: list snapshots before resume: %w", err)
	}
	if len(snaps) > 0 {
		latest = snaps[0].UID
	}

	claimName := s.ClaimName()
	if claimName == "" {
		return nil, fmt.Errorf("snapshots: cannot resume: claim name is not set")
	}
	claimUID, err := patchRestoreAnnotation(ctx, e.k8s.ExtensionsClient, e.namespace, claimName, latest)
	if err != nil {
		return nil, err
	}
	return s.resumeWithTarget(ctx, e, restorePin{claimName: claimName, claimUID: claimUID, snapshotUID: latest}, opts)
}

// clearPin removes this request's restore target unless a newer request
// replaced it. The cleanup is best-effort: the operation's outcome stands.
func (s *Sandbox) clearPin(e *Engine, pin restorePin) {
	ctx, cancel := context.WithTimeout(context.Background(), closeCleanupBudget)
	defer cancel()
	if err := clearRestoreAnnotationIf(ctx, e.k8s.ExtensionsClient, e.namespace, pin); err != nil {
		s.log.Error(err, "restore annotation cleanup failed", "claim", pin.claimName)
	}
}

// Restore brings a suspended sandbox back from a specific snapshot. The
// snapshot must belong to this sandbox; a running sandbox must be suspended
// first (the controller only restores at pod creation).
func (s *Sandbox) Restore(ctx context.Context, snapshotUID string, opts ...CallOption) (*RestoreResult, error) {
	// The annotation steps run outside the core lifecycle semaphore, so
	// reject a concurrent Resume/Restore instead of interleaving writes.
	if !s.lifecycleMu.TryLock() {
		return nil, fmt.Errorf("snapshots: another Resume or Restore is in progress")
	}
	defer s.lifecycleMu.Unlock()
	// One deadline covers listing, readiness polling, propagation, resume,
	// and verification. The default keeps the readiness poll bounded; a
	// shorter parent deadline still wins.
	budget := callTimeout(opts)
	if budget == 0 {
		budget = defaultSnapshotTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	// List NotReady snapshots too so an unfinished one reports a readiness
	// timeout rather than "not found", then wait for it before pinning.
	e := s.Snapshots()
	snaps, err := e.List(ctx, &Filter{IncludeNotReady: true})
	if err != nil {
		return nil, fmt.Errorf("snapshots: list snapshots before restore: %w", err)
	}
	found := false
	for _, snap := range snaps {
		if snap.UID == snapshotUID {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("%w: %s does not belong to sandbox %s", ErrSnapshotNotFound, snapshotUID, s.SandboxName())
	}

	// Check the mode before polling readiness: a running sandbox fails fast.
	suspended, err := s.IsSuspended(ctx)
	if err != nil {
		return nil, err
	}
	if !suspended {
		return nil, fmt.Errorf("%w: suspend the sandbox before restoring", ErrNotSuspended)
	}
	if err := e.waitForSnapshotReady(ctx, snapshotUID); err != nil {
		return nil, err
	}

	claimName := s.ClaimName()
	if claimName == "" {
		return nil, fmt.Errorf("snapshots: cannot restore: claim name is not set")
	}
	claimUID, err := patchRestoreAnnotation(ctx, e.k8s.ExtensionsClient, e.namespace, claimName, snapshotUID)
	if err != nil {
		return nil, err
	}
	return s.resumeWithTarget(ctx, e, restorePin{claimName: claimName, claimUID: claimUID, snapshotUID: snapshotUID}, opts)
}

type restorePin struct {
	claimName   string
	claimUID    types.UID
	snapshotUID string
}

func (s *Sandbox) resumeWithTarget(ctx context.Context, e *Engine, pin restorePin, opts []CallOption) (_ *RestoreResult, err error) {
	e.pendingRestore = restorePin{}
	if pin.snapshotUID != "" {
		defer func() {
			if _, forbidden := errors.AsType[*lifecycle.SandboxWatchForbiddenError](err); forbidden {
				// The controller may still need the pin to create the pod.
				e.pendingRestore = pin
				return
			}
			s.clearPin(e, pin)
		}()
	}
	if err := waitForRestoreAnnotation(ctx, e.k8s.AgentsClient, e.namespace, e.sandboxName, pin.snapshotUID); err != nil {
		return nil, err
	}
	if err := s.core().Resume(ctx, baseCallOpts(opts)...); err != nil {
		return nil, err
	}
	return e.verifyRestore(ctx, pin.snapshotUID)
}

func (e *Engine) verifyRestore(ctx context.Context, targetUID string) (*RestoreResult, error) {
	if targetUID == "" {
		return &RestoreResult{}, nil
	}
	podName, err := e.podName(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkPodRestored(ctx, e.k8s.CoreClient, e.namespace, podName, targetUID); err != nil {
		return nil, fmt.Errorf("snapshots: sandbox is running but restore verification failed: %w", err)
	}
	return &RestoreResult{RestoredFromSnapshot: true, SnapshotUID: targetUID}, nil
}

// callTimeout extracts the WithTimeout budget, or 0 when unset.
func callTimeout(opts []CallOption) time.Duration {
	var o callOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o.timeout
}

// baseCallOpts converts the extension's timeout option for core SDK calls.
func baseCallOpts(opts []CallOption) []sandbox.CallOption {
	if t := callTimeout(opts); t > 0 {
		return []sandbox.CallOption{sandbox.WithTimeout(t)}
	}
	return nil
}
