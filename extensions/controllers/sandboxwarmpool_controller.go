// Copyright 2025 The Kubernetes Authors.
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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxcontrollers "sigs.k8s.io/agent-sandbox/controllers"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

const (
	sandboxTemplateRefHash          = sandboxv1beta1.SandboxTemplateRefHashLabel
	warmPoolSandboxLabel            = sandboxv1beta1.SandboxWarmPoolLabel
	sandboxCreateDeleteMaxBatchSize = 300
	autoscalerSafeToEvictAnnotation = "cluster-autoscaler.kubernetes.io/safe-to-evict"
	// sandboxWarmPoolLabelIndex is the cache field index over the warmPoolSandboxLabel
	// value on warm sandboxes, so reconcilePool's member lookup is O(pool members) instead
	// of O(sandboxes-in-namespace).
	sandboxWarmPoolLabelIndex = ".metadata.labels[" + warmPoolSandboxLabel + "]"

	// DefaultWarmPoolReadinessGracePeriod is how long a pool sandbox may stay
	// non-Ready, counted from when its Pod is scheduled (or from creation if it
	// has not been), before the reconciler considers it stuck and replaces it,
	// unless overridden via SandboxWarmPoolReconciler.ReadinessGracePeriod.
	DefaultWarmPoolReadinessGracePeriod = 5 * time.Minute

	// expectationsPendingRequeueDelay is the fallback requeue used when create
	// or delete work is skipped because previously issued writes have not been
	// observed by the informer cache yet. Watch events normally retrigger the
	// pool much sooner; this only guards against lost events.
	expectationsPendingRequeueDelay = 30 * time.Second

	// DefaultUnschedulableRecheckInterval is the rate-limited retry interval
	// for a pool holding unschedulable or scheduling-gated sandboxes instead of
	// churning delete/create (#1215), unless overridden via
	// SandboxWarmPoolReconciler.UnschedulableRecheckInterval.
	DefaultUnschedulableRecheckInterval = time.Minute

	// missingTemplateRequeueDelay is the fallback requeue when the referenced
	// SandboxTemplate does not exist. The SandboxTemplate watch normally
	// retriggers the pool as soon as the template appears; this only guards
	// against lost events. Same duration as the claim controller's
	// missing-dependency fallback.
	missingTemplateRequeueDelay = time.Minute

	// graceRequeueSlack pads the self-scheduled post-grace requeue so the
	// re-evaluation lands strictly after the deadline despite clock jitter.
	graceRequeueSlack = 2 * time.Second
)

var (
	defaultRollingUpdateMaxSurge       = intstr.FromString("25%")
	defaultRollingUpdateMaxUnavailable = intstr.FromInt32(0)
)

// graceRequeueJitterFactor spreads the self-scheduled post-grace requeues of
// a fleet warmed together (whose grace deadlines therefore cluster) across a
// wait.Jitter window of up to +50% of the remaining grace, instead of letting
// every pool re-reconcile inside the same ~2s slack window (thundering herd
// of unschedulable-pod checks + status updates at 500-18K pools). No single
// pool's post-grace evaluation is delayed more than 1.5x its remaining grace.
// Package variable so deterministic fake-clock tests can zero it.
var graceRequeueJitterFactor = 0.5

const (

	// Event reasons surfaced on the SandboxWarmPool when the pool cannot make
	// progress toward spec.replicas (and when progress resumes).
	reasonSandboxTemplateError   = "SandboxTemplateError"
	reasonInvalidRollingUpdate   = "InvalidRollingUpdate"
	reasonWarmPoolNotProgressing = "WarmPoolNotProgressing"
	reasonWarmPoolProgressing    = "WarmPoolProgressing"
)

// SandboxWarmPoolReconciler reconciles a SandboxWarmPool object.
type SandboxWarmPoolReconciler struct {
	client.Client
	// APIReader reads directly from the API server, bypassing the informer
	// cache. Used only to confirm that a WarmPool still exists and is not
	// being deleted before it adopts or deletes an unowned Sandbox. When
	// unset, the in-memory WarmPool is used.
	APIReader              client.Reader
	Scheme                 *runtime.Scheme
	MaxBatchSize           int
	EnableWarmPoolEviction bool
	// ReadinessGracePeriod is how long a pool sandbox may stay non-Ready,
	// counted from when its Pod is scheduled (or from creation if it has not
	// been), before it is considered stuck (delete-and-replace, or held if its
	// pod is unschedulable or scheduling-gated). Zero means
	// DefaultWarmPoolReadinessGracePeriod.
	ReadinessGracePeriod time.Duration
	// UnschedulableRecheckInterval is the requeue interval while a pool holds
	// unschedulable or scheduling-gated sandboxes past the readiness grace
	// period. Zero means DefaultUnschedulableRecheckInterval.
	UnschedulableRecheckInterval time.Duration
	// Recorder emits pool-level Events (e.g. WarmPoolNotProgressing). May be
	// nil (tests); all uses are nil-guarded.
	Recorder events.EventRecorder

	// expectations tracks in-flight sandbox creations/deletions per pool so a
	// reconcile never re-creates toward the target off a cache that has not
	// observed its own previous writes (#1215). Access via exp().
	expectations *warmPoolExpectations
	expOnce      sync.Once

	// notProgressingMu guards notProgressing, the active not-progressing
	// reasons per pool, each with its current event action (used to emit each
	// transition event exactly once).
	notProgressingMu sync.Mutex
	notProgressing   map[types.NamespacedName]map[string]string

	// now is a test hook for the reconciler's clock; nil means time.Now.
	now func() time.Time

	// ReplenishDelay defers creation of replacement sandboxes after pool
	// members drop out of the pool (e.g. a burst of SandboxClaims adopting
	// warm sandboxes). Deferring lets the claim burst consume the API server
	// budget first instead of racing it with replacement creates. Zero (the
	// default) disables deferral and preserves the immediate-refill behavior.
	//
	// Caveat for SUSTAINED arrivals (measured in a 300-claim warm-adoption
	// benchmark): the hold re-arms on every observed member drop, so while
	// claims keep arriving the hold re-arms indefinitely, refill never
	// starts, and the pool drains to zero. For sustained load prefer
	// MaxRefillRate — a paced refill stream that coexists with adoption —
	// combined with a small or zero delay.
	ReplenishDelay time.Duration

	// MaxRefillRate, when > 0, caps the rate (sandbox creates per second,
	// PER POOL) at which replacement sandboxes are created, via a per-pool
	// token bucket. It turns deficit-burst refill (one reconcile firing the
	// whole deficit through slowStartBatch) into a smooth stream, so at
	// sustained claim rates refill does not periodically flood the write
	// path and compete with claim adoption. Zero (the default) leaves refill
	// unshaped — the full-deficit slowStartBatch behavior.
	//
	// Semantics vs ReplenishDelay: the delay defers the START of refill;
	// the rate shapes its FLOW once started. The bucket holds at most one
	// second of creates (capacity = max(1, rate)), so refill resumes from a
	// hold or an idle period with at most a 1×rate initial burst.
	//
	// Semantics vs the expectations gate: shaping decides how many creates
	// this pass may ISSUE; the gate then decides whether issuing anything is
	// safe against the cache. Tokens taken for a pass the gate refuses are
	// refunded (no write was issued, so no API budget was spent).
	//
	// Sizing guidance (measured in a 300-claim warm-adoption benchmark:
	// 300-deficit fill through a single reconcile's slowStartBatch):
	//   - sandbox CREATE stage: ~85/s with API Priority and Fairness
	//     queueing creates (~50ms mean queue wait), ~240/s burst without
	//     APF shaping;
	//   - pod scheduling: ~70/s (kube-scheduler default --kube-api-qps=50);
	//   - pod start (cached image): ~2.5-3.5s, fully pipelined;
	//   - net: a 300-member pool went 0 -> 300 Ready in ~6.4s.
	// One pool's deficit is processed serially under its single reconcile
	// key, so per-pool refill throughput tops out at
	//   min(create ~85/s, scheduler share, MaxRefillRate).
	// For a sustained claim arrival rate R/s aggregate refill must be >= R:
	//   pools needed  >= ceil(R / per_pool_rate)
	//   pool replicas >= R × (refill_p99 + replenish hold)   (shock absorber)
	// e.g. 500 claims/s at ~70/s per pool => >= 8 pools of ~1-2k replicas.
	// Run --sandbox-warm-pool-concurrent-workers >= pool count so distinct
	// pools refill in parallel (parallelism across pools is free; a per-pool
	// create-parallelism knob is NOT needed — slowStartBatch already reaches
	// 128+-way parallelism inside a batch and the measured limiter is write
	// RTT and the scheduler, not batch width).
	MaxRefillRate float64

	// replenishMu guards replenishState and refillState. Distinct pools may
	// reconcile concurrently when MaxConcurrentReconciles > 1.
	replenishMu sync.Mutex
	// replenishState tracks, per pool, the last observed member count and any
	// active replenish hold. Only used when ReplenishDelay > 0.
	replenishState map[types.NamespacedName]*replenishDeferState
	// refillState tracks, per pool, the token bucket that paces replacement
	// creates. Only used when MaxRefillRate > 0.
	refillState map[types.NamespacedName]*refillBucket
}

// refillBucket is the per-pool token bucket behind MaxRefillRate. Tokens
// accrue at MaxRefillRate per second up to a capacity of max(1, rate) — one
// second of creates — so a long-idle pool cannot bank a large burst.
type refillBucket struct {
	// tokens currently available; one token = one replacement create.
	tokens float64
	// last is when tokens were last accrued.
	last time.Time
}

// replenishDeferState is the per-pool bookkeeping behind ReplenishDelay.
type replenishDeferState struct {
	// lastMembers is the active member count at the previous observation,
	// plus any replacements created in that reconcile that may not be visible
	// in the informer cache yet. A subsequent observation below this value
	// means members were consumed (adopted/claimed/GC'd/deleted), not that
	// our own creates are still propagating.
	lastMembers int32
	// deferUntil suppresses replacement creation while in the future. It is
	// re-armed on every observed drop, so replenishment starts only after the
	// burst that is draining the pool has settled for a full ReplenishDelay.
	deferUntil time.Time
}

// observeMembersForReplenish records the pool's current active member count
// and returns how long replacement creation should be deferred (zero means
// create immediately). It must be called exactly once per reconcile so the
// baseline stays fresh.
func (r *SandboxWarmPoolReconciler) observeMembersForReplenish(key types.NamespacedName, currentReplicas, desiredReplicas int32, now time.Time) time.Duration {
	if r.ReplenishDelay <= 0 {
		return 0
	}

	r.replenishMu.Lock()
	defer r.replenishMu.Unlock()

	st, ok := r.replenishState[key]
	if !ok {
		// First observation of this pool (new pool or controller restart):
		// there is no baseline to detect a drop against, so replenish
		// immediately. Initial pool fill and scale-ups are never deferred.
		if r.replenishState == nil {
			r.replenishState = make(map[types.NamespacedName]*replenishDeferState)
		}
		r.replenishState[key] = &replenishDeferState{lastMembers: currentReplicas}
		return 0
	}

	dropped := currentReplicas < st.lastMembers
	st.lastMembers = currentReplicas

	if currentReplicas >= desiredReplicas {
		// Pool is full (or over-provisioned): nothing to defer.
		st.deferUntil = time.Time{}
		return 0
	}
	if dropped {
		// Re-arm on every drop: while an adoption burst is still draining the
		// pool, keep replacement creates out of its window.
		st.deferUntil = now.Add(r.ReplenishDelay)
	}
	if remaining := st.deferUntil.Sub(now); remaining > 0 {
		return remaining
	}
	return 0
}

// noteReplenishCreates raises the pool's member baseline by the number of
// replacements just created. Until the informer cache catches up, subsequent
// reconciles may not see these creates; counting them in the baseline keeps
// drop detection accurate — a stale low count registers as a drop (deferring
// briefly) instead of re-arming nothing. (Duplicate creates off the stale
// count are separately prevented by the expectations gate.)
func (r *SandboxWarmPoolReconciler) noteReplenishCreates(key types.NamespacedName, created int32) {
	if r.ReplenishDelay <= 0 || created <= 0 {
		return
	}
	r.replenishMu.Lock()
	defer r.replenishMu.Unlock()
	if st, ok := r.replenishState[key]; ok {
		st.lastMembers += created
	}
}

// noteReplenishDeletes lowers the pool's member baseline by the number of
// rollout-initiated stale deletions just issued. Without this adjustment,
// maxSurge: 0 waves would observe currentReplicas < lastMembers on the next
// reconcile and arm ReplenishDelay against their own rollout deletions, while
// concurrent Claim-adoption drops still trigger the hold as before.
func (r *SandboxWarmPoolReconciler) noteReplenishDeletes(key types.NamespacedName, deleted int32) {
	if r.ReplenishDelay <= 0 || deleted <= 0 {
		return
	}
	r.replenishMu.Lock()
	defer r.replenishMu.Unlock()
	if st, ok := r.replenishState[key]; ok {
		st.lastMembers = max(0, st.lastMembers-deleted)
	}
}

// forgetReplenishState drops the per-pool replenish and refill bookkeeping
// for a deleted pool.
func (r *SandboxWarmPoolReconciler) forgetReplenishState(key types.NamespacedName) {
	r.replenishMu.Lock()
	defer r.replenishMu.Unlock()
	delete(r.replenishState, key)
	delete(r.refillState, key)
}

// takeRefillTokens grants up to want replacement creates from the pool's
// token bucket and returns how many were granted plus, when the grant fell
// short, how long until the next whole token accrues (the requeue interval
// that keeps the paced stream flowing without relying on watch events).
//
// Tokens are consumed for every granted create up front; failed creates are
// deliberately NOT refunded — a failed POST spends the same API-server budget
// the rate exists to protect, and the controller's error backoff already
// paces retries. (Creates the expectations gate refuses to issue are the one
// exception: no POST happens, so the caller refunds via refundRefillTokens.)
// When MaxRefillRate is zero the bucket is bypassed entirely and behavior is
// byte-identical to the unshaped path.
func (r *SandboxWarmPoolReconciler) takeRefillTokens(key types.NamespacedName, want int32, now time.Time) (int32, time.Duration) {
	if r.MaxRefillRate <= 0 || want <= 0 {
		return want, 0
	}
	capacity := math.Max(1, r.MaxRefillRate)

	r.replenishMu.Lock()
	defer r.replenishMu.Unlock()

	b, ok := r.refillState[key]
	if !ok {
		if r.refillState == nil {
			r.refillState = make(map[types.NamespacedName]*refillBucket)
		}
		// First observation of this pool (new pool or controller restart):
		// start with a full bucket so small deficits are served immediately;
		// anything beyond one second's worth is paced from the start.
		b = &refillBucket{tokens: capacity, last: now}
		r.refillState[key] = b
	} else if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens = math.Min(capacity, b.tokens+r.MaxRefillRate*elapsed.Seconds())
		b.last = now
	}

	// Only narrow the float64 token count to int32 when the bucket holds
	// fewer tokens than the request: then 0 <= b.tokens < float64(want) <=
	// MaxInt32 and the conversion is exact. Converting unconditionally is
	// implementation-defined for capacities above MaxInt32 (a huge-but-finite
	// MaxRefillRate passes the flag validation, which only rejects
	// NaN/Inf/negative): amd64 wraps to MinInt32, turning the grant negative
	// — no creates issued AND no pacing requeue armed, wedging the pool
	// (arm64 happens to saturate to MaxInt32). Guarding here (rather than
	// clamping the flag) keeps the behavior defined on every platform and
	// also covers programmatically constructed reconcilers.
	granted := want
	if b.tokens < float64(want) {
		granted = int32(b.tokens)
	}
	b.tokens -= float64(granted)
	if granted >= want {
		return granted, 0
	}
	// Ceil so the requeue never lands a hair before the token exists.
	wait := time.Duration(math.Ceil((1 - b.tokens) / r.MaxRefillRate * float64(time.Second)))
	return granted, wait
}

// refundRefillTokens returns tokens that were taken for creates which were
// never issued (the expectations gate refused the pass). No POST happened, so
// none of the API-server budget the rate protects was spent — unlike failed
// creates, which are deliberately not refunded.
func (r *SandboxWarmPoolReconciler) refundRefillTokens(key types.NamespacedName, n int32) {
	if r.MaxRefillRate <= 0 || n <= 0 {
		return
	}
	r.replenishMu.Lock()
	defer r.replenishMu.Unlock()
	if b, ok := r.refillState[key]; ok {
		b.tokens = math.Min(math.Max(1, r.MaxRefillRate), b.tokens+float64(n))
	}
}

// clockNow returns the reconciler's current time (time.Now unless a test
// injected a fake clock).
func (r *SandboxWarmPoolReconciler) clockNow() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// readinessGracePeriod returns the readiness grace period for warmPool: its
// spec.readinessGracePeriodSeconds when set, otherwise the controller-level
// value (flag or ConfigMap, already merged into r.ReadinessGracePeriod),
// otherwise the default for zero-value construction (tests, bare literals).
// The CRD enforces a minimum on the field, so a set value is used as is.
func (r *SandboxWarmPoolReconciler) readinessGracePeriod(warmPool *extensionsv1beta1.SandboxWarmPool) time.Duration {
	if warmPool != nil && warmPool.Spec.ReadinessGracePeriodSeconds != nil {
		return time.Duration(*warmPool.Spec.ReadinessGracePeriodSeconds) * time.Second
	}
	if r.ReadinessGracePeriod > 0 {
		return r.ReadinessGracePeriod
	}
	return DefaultWarmPoolReadinessGracePeriod
}

// unschedulableRecheckInterval returns the configured unschedulable-hold
// requeue interval, falling back to the default for zero-value construction.
func (r *SandboxWarmPoolReconciler) unschedulableRecheckInterval() time.Duration {
	if r.UnschedulableRecheckInterval > 0 {
		return r.UnschedulableRecheckInterval
	}
	return DefaultUnschedulableRecheckInterval
}

// exp returns the reconciler's expectations tracker.
//
// In production the tracker is initialized before any reconcile runs:
// SetupWithManager calls exp() while building the sandbox watch handler, and
// the manager only starts workers after setup. The sync.Once exists for
// zero-value construction (tests build SandboxWarmPoolReconciler literals and
// some drive reconcilePool from multiple goroutines): a bare
// `if r.expectations == nil` lazy-init would be an unsynchronized read/write
// of the field — a data race with no happens-before edge publishing the
// tracker's contents — whereas Once gives mutual exclusion plus safe
// publication, at the cost of one atomic load per call after init.
func (r *SandboxWarmPoolReconciler) exp() *warmPoolExpectations {
	r.expOnce.Do(func() {
		if r.expectations == nil {
			r.expectations = newWarmPoolExpectations()
		}
	})
	return r.expectations
}

//+kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxwarmpools,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxwarmpools/finalizers,verbs=get;update;patch
//+kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxwarmpools/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=agents.x-k8s.io,resources=sandboxes,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;patch;update
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch;update

// Reconcile implements the reconciliation loop for SandboxWarmPool.
func (r *SandboxWarmPoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Fetch the SandboxWarmPool instance
	warmPool := &extensionsv1beta1.SandboxWarmPool{}
	if err := r.Get(ctx, req.NamespacedName, warmPool); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("SandboxWarmPool resource not found. Ignoring since object must be deleted")
			r.forgetPool(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		logger.Error(err, "Failed to get SandboxWarmPool")
		return ctrl.Result{}, err
	}

	// Handle deletion
	if !warmPool.DeletionTimestamp.IsZero() {
		logger.Info("SandboxWarmPool is being deleted")
		r.forgetPool(req.NamespacedName)
		return ctrl.Result{}, nil
	}

	// Save old status for comparison
	oldStatus := warmPool.Status.DeepCopy()

	// Reconcile the pool (create or delete Sandboxes as needed)
	requeueAfter, err := r.reconcilePool(ctx, warmPool)
	// Update status if it has changed, even when reconcilePool encountered
	// partial batch errors (e.g., APF throttling during slowStartBatch), so
	// status.replicas and status.readyReplicas reflect already-observed
	// sandboxes rather than freezing until all batches succeed (#1850).
	if statusErr := r.updateStatus(ctx, oldStatus, warmPool); statusErr != nil {
		logger.Error(statusErr, "Failed to update SandboxWarmPool status")
		err = errors.Join(err, statusErr)
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// forgetPool drops per-pool bookkeeping (expectations, not-progressing state,
// replenish/refill shaping state) once a pool is gone or terminating.
func (r *SandboxWarmPoolReconciler) forgetPool(key types.NamespacedName) {
	r.exp().Forget(key)
	r.notProgressingMu.Lock()
	delete(r.notProgressing, key)
	r.notProgressingMu.Unlock()
	r.forgetReplenishState(key)
}

// reconcilePool ensures the correct number of pre-allocated sandboxes exist in the pool.
// It returns an optional requeue delay (used when work was deliberately held
// back, e.g. unsatisfied expectations or unschedulable sandboxes) and any
// errors encountered.
func (r *SandboxWarmPoolReconciler) reconcilePool(ctx context.Context, warmPool *extensionsv1beta1.SandboxWarmPool) (time.Duration, error) {
	logger := log.FromContext(ctx)

	poolKey := types.NamespacedName{Namespace: warmPool.Namespace, Name: warmPool.Name}
	var requeueAfter time.Duration

	// Compute hash of the warm pool name for the pool label
	poolNameHash := sandboxcontrollers.NameHash(warmPool.Name)

	// Read the expectations before the List, as the ReplicaSet controller
	// does. An add or delete event that arrives after the List would otherwise
	// satisfy the gates below while the list still predates that write.
	expectationsSatisfiedBeforeList := r.exp().SatisfiedExpectations(poolKey)

	// List all Sandbox CRs with the warm pool label
	sandboxList := &sandboxv1beta1.SandboxList{}
	labelSelector := labels.SelectorFromSet(labels.Set{
		warmPoolSandboxLabel: poolNameHash,
	})

	// List without deep-copying because steady-state reconciles only inspect
	// pool members. Any write path in this pass must DeepCopy an item before
	// mutating it or passing it to Update or Patch.
	if err := r.List(ctx, sandboxList,
		client.InNamespace(warmPool.Namespace),
		client.MatchingFields{sandboxWarmPoolLabelIndex: poolNameHash},
		client.UnsafeDisableDeepCopy,
	); err != nil {
		logger.Error(err, "Failed to list sandboxes")
		warmPool.Status.UpdatedReplicas = nil
		warmPool.Status.UpdatedReadyReplicas = nil
		return 0, err
	}

	// Fetch template and compute hash once to avoid repeated expensive operations,
	// only currentSandboxBlueprintHash is used for staleness checks,
	// currentPodTemplateHash is kept as a value for DeprecatedSandboxPodTemplateHashLabel
	// for external consumer compatibility
	template, currentPodTemplateHash, currentSandboxBlueprintHash, tmplErr := r.fetchTemplateAndHash(ctx, warmPool)

	// Shared per-reconcile cache of blueprint hash staleness results so both
	// filterActiveSandboxes and status/rolling-update partitioning avoid
	// repeating expensive semantic DeepEqual comparisons.
	vettedHashes := make(map[string]bool)

	// Delete stale pods, filter pods by ownership and adopt orphans.
	// inactiveReplicas counts members that cannot enter active status or delete
	// paths but still occupy capacity: terminating members and unadopted
	// orphans.
	activeSandboxes, inactiveReplicas, allErrors := r.filterActiveSandboxes(ctx, poolKey, warmPool, sandboxList.Items, template, currentPodTemplateHash, currentSandboxBlueprintHash, tmplErr, vettedHashes)

	now := r.clockNow()
	var healthySandboxes []sandboxv1beta1.Sandbox
	unschedulableReplicas := int32(0)
	gatedReplicas := int32(0)
	// nextGraceDeadline is the time remaining until the earliest readiness
	// grace deadline among not-yet-Ready sandboxes (0 = none pending).
	var nextGraceDeadline time.Duration
	graceWindow := r.readinessGracePeriod(warmPool)
	for _, sb := range activeSandboxes {
		if !isSandboxReady(&sb) && !sb.CreationTimestamp.IsZero() {
			age := now.Sub(readinessGraceStart(&sb))
			if age <= graceWindow {
				// Not Ready but still within the grace period. In a quiet
				// cluster nothing else touches the Sandbox objects of a pool
				// that settles at Ready=False (pod FailedScheduling events do
				// not), so without a self-scheduled requeue the post-grace
				// evaluation would only ever run on ambient traffic or the
				// ~10h resync — leaving both the stuck-sandbox GC and the
				// unschedulable-hold/NotProgressing signal unreachable.
				// Requeue for the earliest grace deadline so the evaluation
				// is deterministic.
				if remaining := graceWindow - age + graceRequeueSlack; nextGraceDeadline == 0 || remaining < nextGraceDeadline {
					nextGraceDeadline = remaining
				}
				healthySandboxes = append(healthySandboxes, sb)
				continue
			}
			// Deleting an unschedulable sandbox only produces an equally
			// unschedulable replacement: under a capacity shortfall the old
			// delete-and-replace behavior becomes an unbounded delete->create
			// loop (#1215). Hold the sandbox and retry on a rate-limited
			// requeue instead; the scheduler will place it when capacity
			// frees up.
			if isSandboxPodUnschedulable(&sb) {
				unschedulableReplicas++
				healthySandboxes = append(healthySandboxes, sb)
				continue
			}
			// Likewise a gated Pod waits for the controller that owns its
			// scheduling gates (e.g. Kueue admission) to remove them; a
			// replacement would be gated again at the back of its queue.
			if isSandboxPodSchedulingGated(&sb) {
				gatedReplicas++
				healthySandboxes = append(healthySandboxes, sb)
				continue
			}
			logger.Info("Deleting stuck warm pool sandbox",
				"sandbox", sb.Name,
				"age", age.Round(time.Second))
			r.exp().ExpectDeletion(poolKey, sb.UID)
			if err := r.deletePoolSandbox(ctx, &sb); err != nil {
				r.exp().DeletionObserved(poolKey, sb.UID)
				if k8serrors.IsConflict(err) {
					logger.V(4).Info("Skipping delete of sandbox changed since it was listed", "sandbox", sb.Name)
					inactiveReplicas++
					continue
				}
				logger.Error(err, "Failed to delete stuck sandbox", "sandbox", sb.Name)
				allErrors = errors.Join(allErrors, err)
				// The sandbox still exists; keep counting it as active so the
				// create path cannot overshoot spec.replicas.
				healthySandboxes = append(healthySandboxes, sb)
				continue
			}
			// Successfully deleted: it now occupies capacity as terminating
			// until the deletion is observed; the replacement is created on a
			// later reconcile once it no longer counts against the target.
			inactiveReplicas++
			continue
		}
		healthySandboxes = append(healthySandboxes, sb)
	}
	activeSandboxes = healthySandboxes

	desiredReplicas := int32(1)
	if warmPool.Spec.Replicas != nil {
		desiredReplicas = *warmPool.Spec.Replicas
	}
	currentReplicas := int32(len(activeSandboxes))
	// totalReplicas is the pool's whole live population: active plus
	// capacity-only members. Creates are gated on this so the population can
	// never balloon past spec.replicas while deletes lag (#1215).
	totalReplicas := currentReplicas + inactiveReplicas

	logger.Info("Pool status",
		"desired", desiredReplicas,
		"current", currentReplicas,
		"inactive", inactiveReplicas,
		"unschedulable", unschedulableReplicas,
		"gated", gatedReplicas,
		"poolName", warmPool.Name,
		"poolNameHash", poolNameHash)

	warmPool.Status.Replicas = currentReplicas
	warmPool.Status.Selector = labelSelector.String()

	// Calculate ready replicas and, when the template is resolved, partition
	// active members into fresh (matching current effective blueprint) vs.
	// stale so status.updatedReplicas/updatedReadyReplicas and RollingUpdate
	// share a single consistent evaluation per reconcile.
	readyReplicas := int32(0)
	var freshActiveCount int32
	var freshAvailable int32
	var unknownAvailable int32
	var staleActive []sandboxv1beta1.Sandbox
	var staleAvailable []sandboxv1beta1.Sandbox
	var staleUnavailable []sandboxv1beta1.Sandbox
	var nextMinReadyDeadline time.Duration
	staleByUID := make(map[types.UID]bool)
	minReadyDuration := minReadyDurationForPool(warmPool)

	if tmplErr == nil {
		updatedReplicas := int32(0)
		updatedReadyReplicas := int32(0)
		for i := range activeSandboxes {
			sb := activeSandboxes[i]
			ready := isSandboxReady(&sb)
			if ready {
				readyReplicas++
			}
			if r.isSandboxStale(ctx, &sb, template, currentSandboxBlueprintHash, vettedHashes) {
				staleActive = append(staleActive, sb)
				staleByUID[sb.UID] = true
				// Any Ready stale sandbox is currently serving warm claims;
				// minReadySeconds only gates newly created fresh replacements
				// so recently-replenished Ready stale members are never
				// bulk-deleted as "unavailable" when a rollout starts.
				if ready {
					staleAvailable = append(staleAvailable, sb)
				} else {
					staleUnavailable = append(staleUnavailable, sb)
				}
			} else {
				freshActiveCount++
				updatedReplicas++
				if ready {
					updatedReadyReplicas++
					avail, rem := sandboxAvailability(&sb, minReadyDuration, now)
					if avail {
						freshAvailable++
					} else if rem > 0 {
						nextMinReadyDeadline = minNonZeroDuration(nextMinReadyDeadline, rem)
					}
				}
			}
		}
		warmPool.Status.UpdatedReplicas = &updatedReplicas
		warmPool.Status.UpdatedReadyReplicas = &updatedReadyReplicas
	} else {
		for i := range activeSandboxes {
			sb := activeSandboxes[i]
			if isSandboxReady(&sb) {
				readyReplicas++
				avail, rem := sandboxAvailability(&sb, minReadyDuration, now)
				if avail {
					unknownAvailable++
				} else if rem > 0 {
					nextMinReadyDeadline = minNonZeroDuration(nextMinReadyDeadline, rem)
				}
			}
		}
		warmPool.Status.UpdatedReplicas = nil
		warmPool.Status.UpdatedReadyReplicas = nil
	}
	warmPool.Status.ReadyReplicas = readyReplicas

	// Surface the pool's observed generation so clients can gate on
	// status.observedGeneration == metadata.generation before trusting the
	// replica counts (eliminates read-after-write races on scale/spec updates).
	warmPool.Status.ObservedGeneration = warmPool.Generation

	maxBatchSize := int32(r.MaxBatchSize)

	updateStrategy := resolveUpdateStrategy(warmPool)
	isRollingUpdate := updateStrategy == extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType &&
		desiredReplicas > 0
	isRollingOut := isRollingUpdate && tmplErr == nil && len(staleActive) > 0

	maxTotal := desiredReplicas
	minAvailable := desiredReplicas
	var boundsErr error
	if isRollingUpdate {
		var maxSurge, maxUnavailable int32
		maxSurge, maxUnavailable, boundsErr = resolveRollingUpdateBounds(warmPool, desiredReplicas)
		if boundsErr != nil {
			logger.Error(boundsErr, "Invalid rollingUpdate configuration; pausing rolling update")
			isRollingUpdate = false
			isRollingOut = false
			// Preserve existing members rather than substituting bounds or
			// deleting in-flight surge while rollingUpdate parameters are invalid.
			maxTotal = max(desiredReplicas, currentReplicas)
		} else {
			minAvailable = desiredReplicas - maxUnavailable
			// Retain maxTotal = desired + maxSurge while stale members remain or
			// during transient (non-NotFound) template resolution errors so
			// in-flight surge members are not deleted and recreated when a
			// template fetch blips mid-rollout. When the template is NotFound
			// (deleted), allow genuine scale-downs all the way to desiredReplicas
			// while still preserving minAvailable via the conservative fallback.
			if isRollingOut || (tmplErr != nil && !k8serrors.IsNotFound(tmplErr)) {
				maxTotal = desiredReplicas + maxSurge
			}
		}
	}

	// Record the observed member count and check whether replacement creation
	// should yield to a recent member drop (claim adoption burst). No-op when
	// ReplenishDelay is zero.
	replenishHold := r.observeMembersForReplenish(poolKey, currentReplicas, desiredReplicas, now)

	// Compute how many fresh sandboxes to create this pass.
	// - Steady state (!isRollingOut): never exceed desiredReplicas across
	//   active + inactive members (#1215).
	// - RollingUpdate active rollout: allow surging up to maxTotal
	//   (desiredReplicas + maxSurge), while never creating more fresh active
	//   members than desiredReplicas.
	var wantCreate int32
	if tmplErr == nil {
		if isRollingOut {
			neededFresh := max(0, desiredReplicas-freshActiveCount)
			headroom := max(0, maxTotal-totalReplicas)
			wantCreate = min(neededFresh, headroom)
		} else if totalReplicas < desiredReplicas {
			wantCreate = desiredReplicas - totalReplicas
		}
	}

	// Create new sandboxes if we need more.
	// The hold branch is keyed on the ACTIVE deficit (currentReplicas), not
	// the population deficit (totalReplicas): a drop that is still draining
	// as terminating members must keep the hold's wake-up armed, so that once
	// the deletions are observed the remaining hold window (not a watch-event
	// race) decides when refill starts. Pure surge creates (currentReplicas >=
	// desiredReplicas) are never deferred by ReplenishDelay.
	if replenishHold > 0 && currentReplicas < desiredReplicas && tmplErr == nil {
		// Members recently dropped out of the pool (e.g. adopted by a burst
		// of claims). Defer replacement creation so the burst gets the API
		// server budget first; status above still reflects actual counts.
		// The refill token bucket is untouched during the hold (its
		// capacity caps carryover at one second of creates), so when the
		// hold expires the paced stream starts fresh: delay defers the
		// START of refill, MaxRefillRate shapes its FLOW.
		// V(4): fires on every reconcile while the hold re-arms (one per
		// adoption during a claim burst) — routine pacing, not a
		// lifecycle event.
		logger.V(4).Info("Deferring pool replenishment after recent member drop",
			"deficit", desiredReplicas-currentReplicas,
			"requeueAfter", replenishHold)
		requeueAfter = minNonZeroDuration(requeueAfter, replenishHold)
	} else if wantCreate > 0 && tmplErr == nil {
		deficit := min(wantCreate, maxBatchSize)
		// Shape first, then gate: the token bucket decides how many creates
		// this pass may issue, and the expectations gate below decides
		// whether issuing them against the current cache is safe.
		sandboxesToCreate, tokenWait := r.takeRefillTokens(poolKey, deficit, now)
		if sandboxesToCreate < deficit {
			// V(4): fires on every paced pass (a 300-deficit refill is
			// ~rate*seconds of them) — routine pacing, not a lifecycle
			// event.
			logger.V(4).Info("Pacing pool replenishment",
				"deficit", deficit,
				"granted", sandboxesToCreate,
				"tokenWait", tokenWait)
			if sandboxesToCreate == 0 {
				// Token bucket empty: nothing will be created this pass,
				// so no Sandbox watch event will trigger the next
				// reconcile — requeue for when the next token accrues.
				requeueAfter = minNonZeroDuration(requeueAfter, tokenWait)
			}
			// When a partial batch IS granted, rely on the Owns(&Sandbox)
			// watch instead: each create's informer event first lowers the
			// creation expectation and then schedules a reconcile, so the
			// next pass runs against a cache that already contains the new
			// Sandbox. Requeueing on tokenWait as well would race that
			// delivery and burn the pass on an unsatisfied expectations
			// gate (a stale currentReplicas can no longer duplicate
			// creates — the gate blocks that — but the futile wakeup and
			// its 30s fallback would stall the paced stream).
		}
		if sandboxesToCreate > 0 {
			sandboxCR, err := r.buildSandboxCR(warmPool, poolNameHash, template, currentPodTemplateHash, currentSandboxBlueprintHash)
			switch {
			case err != nil:
				logger.Error(err, "Failed to build sandbox CR blueprint")
				allErrors = errors.Join(allErrors, err)
			// TryExpectCreations atomically checks that every create and delete
			// this controller previously issued for the pool has been observed by
			// the informer cache, and records the new in-flight creates. If prior
			// writes are still unobserved the cached list above is stale and
			// creating against it would overshoot the target (the #1215 runaway),
			// so we skip and let the watch (or a fallback requeue) retrigger us.
			// The granted tokens are refunded: no POST was issued for them.
			case !expectationsSatisfiedBeforeList || !r.exp().TryExpectCreations(poolKey, int(sandboxesToCreate)):
				logger.Info("Skipping sandbox creation: waiting for in-flight creates/deletes to be observed",
					"poolName", warmPool.Name)
				r.refundRefillTokens(poolKey, sandboxesToCreate)
				requeueAfter = minNonZeroDuration(requeueAfter, expectationsPendingRequeueDelay)
			default:
				logger.Info("Creating new pool sandboxes", "count", sandboxesToCreate)
				// Parallel sandbox creation with adaptive slow-start batching (starts with 1 and doubles on success)
				successes, createErr := slowStartBatch(ctx, int(sandboxesToCreate), 1, func(_ int) error {
					return r.createPoolSandbox(ctx, warmPool, sandboxCR)
				})
				// Creates that never happened will never produce a watch event;
				// lower their expectations immediately so the pool is not blocked
				// until the expectations timeout. lower cannot be negative
				// (slowStartBatch reports at most the requested count of
				// successes); the > 0 guard only skips a no-op tracker call on
				// the everything-succeeded path.
				if lower := int(sandboxesToCreate) - successes; lower > 0 {
					r.exp().LowerCreations(poolKey, lower)
				}
				r.noteReplenishCreates(poolKey, int32(successes))
				if createErr != nil {
					logger.Error(createErr, "Failed to create pool sandboxes")
					allErrors = errors.Join(allErrors, createErr)
				}
			}
		}
	}

	// RollingUpdate stale deletion: delete unavailable stale members first
	// (they do not reduce availableReplicas), then available stale members
	// only while keeping availableReplicas >= desiredReplicas - maxUnavailable.
	// Skipped when currentReplicas > maxTotal (excess deletion below trims
	// down to maxTotal prioritizing stale members first).
	if isRollingOut && currentReplicas <= maxTotal {
		availableReplicas := freshAvailable + int32(len(staleAvailable))
		deleteAvailableCount := min(int32(len(staleAvailable)), max(0, availableReplicas-minAvailable))
		deleteStaleCount := min(int32(len(staleUnavailable))+deleteAvailableCount, maxBatchSize)
		if deleteStaleCount > 0 {
			if !expectationsSatisfiedBeforeList || !r.exp().SatisfiedExpectations(poolKey) {
				logger.Info("Skipping rolling update stale deletion: waiting for in-flight creates/deletes to be observed",
					"poolName", warmPool.Name)
				requeueAfter = minNonZeroDuration(requeueAfter, expectationsPendingRequeueDelay)
			} else {
				// Delete unavailable stale sandboxes newest first, then
				// available stale sandboxes oldest first so the oldest
				// template revisions rotate out first.
				slices.SortFunc(staleUnavailable, func(a, b sandboxv1beta1.Sandbox) int {
					return b.CreationTimestamp.Compare(a.CreationTimestamp.Time)
				})
				slices.SortFunc(staleAvailable, func(a, b sandboxv1beta1.Sandbox) int {
					return a.CreationTimestamp.Compare(b.CreationTimestamp.Time)
				})
				staleToDelete := make([]sandboxv1beta1.Sandbox, 0, deleteStaleCount)
				staleToDelete = append(staleToDelete, staleUnavailable...)
				staleToDelete = append(staleToDelete, staleAvailable[:deleteAvailableCount]...)
				if int32(len(staleToDelete)) > deleteStaleCount {
					staleToDelete = staleToDelete[:deleteStaleCount]
				}
				logger.Info("Deleting stale sandboxes for rolling update", "count", len(staleToDelete))
				deleted, deleteErr := r.deletePoolSandboxesBatch(ctx, poolKey, staleToDelete)
				r.noteReplenishDeletes(poolKey, deleted)
				if deleteErr != nil {
					logger.Error(deleteErr, "Failed to delete stale sandboxes during rolling update")
					allErrors = errors.Join(allErrors, deleteErr)
				}
			}
		}
		if nextMinReadyDeadline > 0 {
			requeueAfter = minNonZeroDuration(requeueAfter, nextMinReadyDeadline)
		}
	}

	// Delete excess sandboxes if we have too many. While rolling out, the
	// excess threshold is maxTotal (desiredReplicas + maxSurge) so surge
	// sandboxes are preserved; otherwise it is desiredReplicas. Like creates,
	// excess deletes are computed from the cached list, so they are skipped
	// while expectations are unsatisfied: a stale list could otherwise show a
	// phantom surplus and delete healthy sandboxes.
	if currentReplicas > maxTotal {
		if !expectationsSatisfiedBeforeList || !r.exp().SatisfiedExpectations(poolKey) {
			logger.Info("Skipping excess sandbox deletion: waiting for in-flight creates/deletes to be observed",
				"poolName", warmPool.Name)
			requeueAfter = minNonZeroDuration(requeueAfter, expectationsPendingRequeueDelay)
		} else {
			sandboxesToDelete := min(currentReplicas-maxTotal, maxBatchSize)

			// Classify excess candidates. Under RollingUpdate (whenever
			// desiredReplicas > 0):
			// - When tmplErr == nil, prioritize unavailable and stabilizing
			//   (< minReadySeconds) fresh members ahead of available members,
			//   and stale ahead of fresh within each tier:
			//     0: unready stale
			//     1: unready fresh
			//     2: stabilizing fresh (Ready, < minReadySeconds)
			//     3: available stale
			//     4: available fresh
			// - When tmplErr != nil, staleness is unknown, so apply a
			//   conservative availability fallback: only stabilized Ready
			//   members count toward availableReplicas, while all Ready members
			//   (rank >= 3) are protected by availableBudget so a recently-Ready
			//   stale member is never deleted when stabilizedReady <= minAvailable:
			//     1: unready (unconstrained)
			//     3: recently-Ready (< minReadySeconds, protected by availableBudget)
			//     4: stabilized Ready (protected by availableBudget)
			// Outside RollingUpdate, preserve the existing unready -> ready order.
			excessRank := func(sb *sandboxv1beta1.Sandbox) int {
				ready := isSandboxReady(sb)
				if !isRollingUpdate {
					if ready {
						return 1
					}
					return 0
				}
				if tmplErr != nil {
					if !ready {
						return 1
					}
					if avail, _ := sandboxAvailability(sb, minReadyDuration, now); !avail {
						return 3
					}
					return 4
				}
				if staleByUID[sb.UID] {
					if ready {
						return 3
					}
					return 0
				}
				if !ready {
					return 1
				}
				if avail, _ := sandboxAvailability(sb, minReadyDuration, now); !avail {
					return 2
				}
				return 4
			}

			slices.SortFunc(activeSandboxes, func(a, b sandboxv1beta1.Sandbox) int {
				ra, rb := excessRank(&a), excessRank(&b)
				if ra != rb {
					if ra < rb {
						return -1
					}
					return 1
				}
				if isRollingUpdate && tmplErr == nil && ra == 3 {
					return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) // oldest available stale first
				}
				return b.CreationTimestamp.Compare(a.CreationTimestamp.Time) // newest first
			})

			toDelete := make([]sandboxv1beta1.Sandbox, 0, min(sandboxesToDelete, int32(len(activeSandboxes))))
			availableBudget := int32(0)
			if isRollingUpdate {
				availableReplicas := unknownAvailable
				if tmplErr == nil {
					availableReplicas = freshAvailable + int32(len(staleAvailable))
				}
				availableBudget = max(0, availableReplicas-minAvailable)
			}
			for i := range activeSandboxes {
				if int32(len(toDelete)) >= sandboxesToDelete {
					break
				}
				sb := activeSandboxes[i]
				if isRollingUpdate && excessRank(&sb) >= 3 {
					if availableBudget <= 0 {
						break
					}
					availableBudget--
				}
				toDelete = append(toDelete, sb)
			}

			if len(toDelete) > 0 {
				logger.Info("Deleting excess sandboxes", "count", len(toDelete))
				if _, deleteErr := r.deletePoolSandboxesBatch(ctx, poolKey, toDelete); deleteErr != nil {
					logger.Error(deleteErr, "Failed to delete pool sandboxes")
					allErrors = errors.Join(allErrors, deleteErr)
				}
			}
		}
		if isRollingUpdate && nextMinReadyDeadline > 0 {
			requeueAfter = minNonZeroDuration(requeueAfter, nextMinReadyDeadline)
		}
	}

	// Surface (and clear) independent not-progressing signals. A missing
	// template cannot create sandboxes (#1570); unschedulable or gated members
	// past grace cannot make progress toward spec.replicas (#1215). A template
	// is only needed when the pool has a create deficit, so a full pool does not
	// warn or self-requeue merely because its template was deleted.
	if totalReplicas < desiredReplicas && k8serrors.IsNotFound(tmplErr) {
		r.setNotProgressing(warmPool, poolKey, reasonSandboxTemplateError, "Reconciling", fmt.Sprintf(
			"SandboxTemplate %q not found", warmPool.Spec.TemplateRef.Name))
		requeueAfter = minNonZeroDuration(requeueAfter, missingTemplateRequeueDelay)
	} else {
		r.setNotProgressing(warmPool, poolKey, reasonSandboxTemplateError, "", "")
	}
	if boundsErr != nil {
		r.setNotProgressing(warmPool, poolKey, reasonInvalidRollingUpdate, "Reconciling", boundsErr.Error())
	} else {
		r.setNotProgressing(warmPool, poolKey, reasonInvalidRollingUpdate, "", "")
	}
	cause, message := notProgressingSignal(unschedulableReplicas, gatedReplicas, desiredReplicas, graceWindow)
	r.setNotProgressing(warmPool, poolKey, reasonWarmPoolNotProgressing, cause, message)
	if cause != "" {
		requeueAfter = minNonZeroDuration(requeueAfter, r.unschedulableRecheckInterval())
	}

	// Self-schedule the post-grace evaluation for not-yet-Ready sandboxes so
	// the stuck-GC and the unschedulable-hold run on time even in a cluster
	// with no ambient traffic. Jittered so a fleet warmed together does not
	// re-reconcile in one synchronized post-grace spike (wait.Jitter treats
	// factor <= 0 as a default, so guard the tests' zeroed factor).
	if nextGraceDeadline > 0 && graceRequeueJitterFactor > 0 {
		nextGraceDeadline = wait.Jitter(nextGraceDeadline, graceRequeueJitterFactor)
	}
	requeueAfter = minNonZeroDuration(requeueAfter, nextGraceDeadline)

	if tmplErr != nil && !k8serrors.IsNotFound(tmplErr) {
		allErrors = errors.Join(allErrors, tmplErr)
	}

	return requeueAfter, allErrors
}

// minNonZeroDuration returns the smaller of two requeue delays, treating zero
// as "no requeue requested".
func minNonZeroDuration(a, b time.Duration) time.Duration {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	return min(a, b)
}

// notProgressingSignal returns why a pool holding sandboxes past the readiness
// grace period is not progressing, and the message reporting it. The cause
// changes only with the kind of hold, not with the counts, and is the event
// action.
func notProgressingSignal(unschedulable, gated, desired int32, grace time.Duration) (cause, message string) {
	switch {
	case unschedulable > 0 && gated > 0:
		return "HoldingUnschedulableAndSchedulingGated", fmt.Sprintf(
			"%d/%d sandboxes are not scheduled past the %s readiness grace period (%d unschedulable, %d waiting on scheduling gates); holding them instead of replacing (replacements would be blocked the same way)",
			unschedulable+gated, desired, grace, unschedulable, gated)
	case gated > 0:
		return "HoldingSchedulingGated", fmt.Sprintf(
			"%d/%d sandboxes are waiting on scheduling gates (SchedulingGated) past the %s readiness grace period; holding them until the controller that owns the gates removes them (replacements would be gated again)",
			gated, desired, grace)
	case unschedulable > 0:
		return "HoldingUnschedulable", fmt.Sprintf(
			"%d/%d sandboxes are unschedulable past the %s readiness grace period; holding them instead of replacing (replacements would be equally unschedulable)",
			unschedulable, desired, grace)
	}
	return "", ""
}

// setNotProgressing tracks an individual reason that keeps a pool from
// progressing, and the action its Warning is reported under ("" once the
// reason clears). It emits a Warning when the reason becomes active or its
// action changes, and a Normal event only once all reasons have cleared.
func (r *SandboxWarmPoolReconciler) setNotProgressing(warmPool *extensionsv1beta1.SandboxWarmPool, poolKey types.NamespacedName, reason, action, message string) {
	r.notProgressingMu.Lock()
	reasons := r.notProgressing[poolKey]
	if reasons[reason] == action {
		r.notProgressingMu.Unlock()
		return
	}
	if action != "" {
		if reasons == nil {
			if r.notProgressing == nil {
				r.notProgressing = make(map[types.NamespacedName]map[string]string)
			}
			reasons = make(map[string]string)
			r.notProgressing[poolKey] = reasons
		}
		reasons[reason] = action
	} else {
		delete(reasons, reason)
		if len(reasons) == 0 {
			delete(r.notProgressing, poolKey)
		}
	}
	progressing := len(reasons) == 0
	r.notProgressingMu.Unlock()

	if r.Recorder == nil {
		return
	}
	if action != "" {
		// client-go folds repeats of an object's event with the same type,
		// reason and action into one series and drops their messages, so each
		// cause needs its own action.
		r.Recorder.Eventf(warmPool, nil, corev1.EventTypeWarning, reason, action, "%s", message)
	} else if progressing {
		r.Recorder.Eventf(warmPool, nil, corev1.EventTypeNormal, reasonWarmPoolProgressing, "Reconciling", "Warm pool is progressing again")
	}
}

// readinessGraceStart returns when a pool member's readiness grace period
// began: at creation or, if later, when its Pod was scheduled. A member held
// past the grace period while unschedulable or gated only starts pulling images
// and starting containers once it schedules; counting from creation would
// delete it as stuck before it can become Ready.
//
// The mirrored PodScheduled condition's LastTransitionTime approximates when
// the Pod was scheduled: meta.SetStatusCondition only advances it when Status
// changes. Unknown anchors the same way, so a transient Pod reconcile error
// restarts the grace period rather than falling back to creation and deleting
// a just-scheduled member; one that stays Unknown is still replaced.
func readinessGraceStart(sb *sandboxv1beta1.Sandbox) time.Time {
	start := sb.CreationTimestamp.Time
	cond := meta.FindStatusCondition(sb.Status.Conditions, string(sandboxv1beta1.SandboxConditionPodScheduled))
	if cond != nil && cond.Status != metav1.ConditionFalse && cond.LastTransitionTime.After(start) {
		start = cond.LastTransitionTime.Time
	}
	return start
}

// isSandboxPodUnschedulable reports whether a pool member past its readiness
// grace period is waiting on capacity rather than stuck, and so should be held
// instead of replaced (#1215).
//
// Reads the PodScheduled condition mirrored onto Sandbox.status instead of
// fetching the Pod. Anything but False/Unschedulable or False/SchedulingGated
// (see isSandboxPodSchedulingGated) takes the stuck-sandbox path.
//
// A sandbox controller predating the mirror writes no condition, making every
// member look stuck. Unreachable in-tree (both controllers ship in one binary),
// but possible if extensions ever runs as its own process.
func isSandboxPodUnschedulable(sb *sandboxv1beta1.Sandbox) bool {
	return podNotScheduledReason(sb) == corev1.PodReasonUnschedulable
}

// isSandboxPodSchedulingGated reports whether a pool member past its readiness
// grace period is waiting on scheduling gates rather than stuck, and so should
// be held instead of replaced.
func isSandboxPodSchedulingGated(sb *sandboxv1beta1.Sandbox) bool {
	return podNotScheduledReason(sb) == corev1.PodReasonSchedulingGated
}

// podNotScheduledReason returns the reason of a live pool member's mirrored
// PodScheduled=False condition, or "" otherwise.
func podNotScheduledReason(sb *sandboxv1beta1.Sandbox) string {
	// A terminating sandbox keeps its last mirrored condition until the sandbox
	// controller observes the Pod's absence. Free the slot rather than holding it
	// for an object already going away.
	if !sb.DeletionTimestamp.IsZero() {
		return ""
	}
	cond := meta.FindStatusCondition(sb.Status.Conditions, string(sandboxv1beta1.SandboxConditionPodScheduled))
	if cond == nil || cond.Status != metav1.ConditionFalse {
		return ""
	}
	return cond.Reason
}

// resolveUpdateStrategy returns the effective update strategy for the warm pool,
// defaulting to OnReplenish when unspecified or unknown.
func resolveUpdateStrategy(warmPool *extensionsv1beta1.SandboxWarmPool) extensionsv1beta1.SandboxWarmPoolUpdateStrategyType {
	if warmPool.Spec.UpdateStrategy == nil {
		return extensionsv1beta1.OnReplenishSandboxWarmPoolUpdateStrategyType
	}
	switch warmPool.Spec.UpdateStrategy.Type {
	case extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType:
		return extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType
	case extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType:
		return extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType
	default:
		return extensionsv1beta1.OnReplenishSandboxWarmPoolUpdateStrategyType
	}
}

// resolveRollingUpdateBounds computes the effective maxSurge and maxUnavailable
// counts for a RollingUpdate on a pool with desired > 0 replicas.
// Percentages follow Kubernetes Deployment rounding semantics (maxSurge rounds
// up; maxUnavailable rounds down). If both resolve to 0 for a positive desired
// replica count (for example, maxSurge: 0 with a small maxUnavailable percentage
// on a small pool), maxUnavailable is clamped to 1 to prevent rollout deadlock.
func resolveRollingUpdateBounds(warmPool *extensionsv1beta1.SandboxWarmPool, desired int32) (maxSurge, maxUnavailable int32, err error) {
	if desired <= 0 {
		return 0, 0, nil
	}
	surgeParam := &defaultRollingUpdateMaxSurge
	unavailParam := &defaultRollingUpdateMaxUnavailable
	if warmPool.Spec.UpdateStrategy != nil && warmPool.Spec.UpdateStrategy.RollingUpdate != nil {
		if warmPool.Spec.UpdateStrategy.RollingUpdate.MaxSurge != nil {
			surgeParam = warmPool.Spec.UpdateStrategy.RollingUpdate.MaxSurge
		}
		if warmPool.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable != nil {
			unavailParam = warmPool.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable
		}
	}

	surgeVal, err := intstr.GetScaledValueFromIntOrPercent(surgeParam, int(desired), true)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid rollingUpdate.maxSurge %q: %w", surgeParam.String(), err)
	}
	if surgeVal < 0 {
		return 0, 0, fmt.Errorf("invalid rollingUpdate.maxSurge %q: must be non-negative", surgeParam.String())
	}
	unavailVal, err := intstr.GetScaledValueFromIntOrPercent(unavailParam, int(desired), false)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid rollingUpdate.maxUnavailable %q: %w", unavailParam.String(), err)
	}
	if unavailVal < 0 {
		return 0, 0, fmt.Errorf("invalid rollingUpdate.maxUnavailable %q: must be non-negative", unavailParam.String())
	}

	maxSurge = int32(min(surgeVal, math.MaxInt32-int(desired)))
	maxUnavailable = int32(min(unavailVal, int(desired)))
	if maxSurge == 0 && maxUnavailable == 0 {
		maxUnavailable = 1
	}
	return maxSurge, maxUnavailable, nil
}

// minReadyDurationForPool returns the configured spec.minReadySeconds as a
// time.Duration (0 when unset or non-positive).
func minReadyDurationForPool(warmPool *extensionsv1beta1.SandboxWarmPool) time.Duration {
	if warmPool == nil || warmPool.Spec.MinReadySeconds == nil || *warmPool.Spec.MinReadySeconds <= 0 {
		return 0
	}
	return time.Duration(*warmPool.Spec.MinReadySeconds) * time.Second
}

// sandboxAvailability reports whether sb is Ready and has remained Ready for at
// least minReadyDuration. When Ready but still within the stabilization window,
// it returns (false, remaining) so the reconciler can schedule a deterministic
// requeue.
func sandboxAvailability(sb *sandboxv1beta1.Sandbox, minReadyDuration time.Duration, now time.Time) (bool, time.Duration) {
	cond := meta.FindStatusCondition(sb.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return false, 0
	}
	if minReadyDuration <= 0 || cond.LastTransitionTime.IsZero() {
		return true, 0
	}
	elapsed := now.Sub(cond.LastTransitionTime.Time)
	if elapsed >= minReadyDuration {
		return true, 0
	}
	return false, minReadyDuration - elapsed
}

// deletePoolSandboxesBatch deletes the given pool-owned sandboxes in parallel
// via slowStartBatch with deletion expectations and optimistic concurrency
// preconditions (skipping NotFound and Conflict). It returns the number of
// sandboxes whose delete call succeeded (excluding NotFound, Conflict, and
// other errors).
func (r *SandboxWarmPoolReconciler) deletePoolSandboxesBatch(ctx context.Context, poolKey types.NamespacedName, sandboxes []sandboxv1beta1.Sandbox) (int32, error) {
	logger := log.FromContext(ctx)
	var deleted atomic.Int32
	_, deleteErr := slowStartBatch(ctx, len(sandboxes), 1, func(idx int) error {
		sb := &sandboxes[idx]
		r.exp().ExpectDeletion(poolKey, sb.UID)
		err := r.deletePoolSandbox(ctx, sb)
		if err == nil {
			deleted.Add(1)
			return nil
		}
		// No delete watch event will lower this expectation: on NotFound the
		// object is already gone (its delete event may have fired before the
		// expectation was raised), and on any other error nothing was deleted.
		// Observe synthetically so the pool is not blocked until the
		// expectations timeout.
		r.exp().DeletionObserved(poolKey, sb.UID)
		if k8serrors.IsNotFound(err) {
			return nil
		}
		if k8serrors.IsConflict(err) {
			logger.V(4).Info("Skipping delete of sandbox changed since it was listed", "sandbox", sb.Name)
			return nil
		}
		logger.Error(err, "Failed to delete sandbox", "sandbox", sb.Name, "namespace", sb.Namespace)
		return err
	})
	return deleted.Load(), deleteErr
}

// adoptSandbox sets this warmpool as the owner of an orphaned sandbox.
// Callers must pass an owned copy because this function mutates sb in place.
func (r *SandboxWarmPoolReconciler) adoptSandbox(ctx context.Context, warmPool *extensionsv1beta1.SandboxWarmPool, sb *sandboxv1beta1.Sandbox) error {
	if err := controllerutil.SetControllerReference(warmPool, sb, r.Scheme); err != nil {
		return fmt.Errorf("set controller reference for warm pool sandbox %s/%s: %w", sb.Namespace, sb.Name, err)
	}
	setWarmLaunchTypeLabelIfNeeded(sb)
	return r.Update(ctx, sb)
}

// poolCanAdopt reports whether the WarmPool may take ownership of an
// unowned Sandbox. It reads the WarmPool from the API server because the
// informer cache can show a Sandbox released by an orphan delete before it
// shows the WarmPool's deletionTimestamp. The garbage collector orphans
// dependents only after the deletion is recorded, so a read made after the
// child was seen unowned observes it.
func (r *SandboxWarmPoolReconciler) poolCanAdopt(ctx context.Context, warmPool *extensionsv1beta1.SandboxWarmPool) (bool, error) {
	if r.APIReader == nil {
		return warmPool.DeletionTimestamp.IsZero(), nil
	}
	live := &extensionsv1beta1.SandboxWarmPool{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(warmPool), live); err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to read WarmPool before adopting a Sandbox: %w", err)
	}
	return live.UID == warmPool.UID && live.DeletionTimestamp.IsZero(), nil
}

func needsWarmLaunchTypeLabel(sb *sandboxv1beta1.Sandbox) bool {
	return sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] != sandboxv1beta1.SandboxLaunchTypeWarm
}

// setWarmLaunchTypeLabelIfNeeded ensures sb carries the warm launch-type label.
// Callers must pass an owned copy because this function mutates sb.Labels in place.
func setWarmLaunchTypeLabelIfNeeded(sb *sandboxv1beta1.Sandbox) {
	if !needsWarmLaunchTypeLabel(sb) {
		return
	}
	if sb.Labels == nil {
		sb.Labels = make(map[string]string)
	}
	sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
}

// filterActiveSandboxes filters the list of sandboxes, deleting stale ones and adopting orphans.
// Under the Recreate strategy it also syncs the pod labels and annotations of the pool's
// sandboxes with the template.
// It returns the pool's active sandboxes plus a count of members that are not
// active but still occupy capacity: terminating sandboxes, ones this controller
// deleted but whose deletion the cache has not observed yet, stale members that
// could not be deleted, and orphans that could not be adopted. Non-active
// members are excluded from status and delete paths, but the create path must
// count them against spec.replicas (#1215).
func (r *SandboxWarmPoolReconciler) filterActiveSandboxes(ctx context.Context, poolKey types.NamespacedName, warmPool *extensionsv1beta1.SandboxWarmPool, sandboxes []sandboxv1beta1.Sandbox, template *extensionsv1beta1.SandboxTemplate, currentPodTemplateHash, currentSandboxBlueprintHash string, tmplErr error, vettedHashes map[string]bool) ([]sandboxv1beta1.Sandbox, int32, error) {
	logger := log.FromContext(ctx)
	var activeSandboxes []sandboxv1beta1.Sandbox
	inactiveReplicas := int32(0)
	var allErrors error

	if vettedHashes == nil {
		vettedHashes = make(map[string]bool)
	}

	var (
		adoptChecked bool
		canAdopt     bool
		adoptErr     error
	)

	// Determine the update strategy, defaulting to OnReplenish if not specified or unknown.
	updateStrategy := resolveUpdateStrategy(warmPool)
	if raw := warmPool.Spec.UpdateStrategy; raw != nil &&
		raw.Type != "" &&
		raw.Type != extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType &&
		raw.Type != extensionsv1beta1.OnReplenishSandboxWarmPoolUpdateStrategyType &&
		raw.Type != extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType {
		logger.Info("Unknown update strategy, defaulting to OnReplenish", "strategy", raw.Type)
	}

	var desiredPodMetadata *sandboxv1beta1.PodMetadata
	if tmplErr == nil && updateStrategy == extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType {
		desiredPodMetadata = template.Spec.PodTemplate.ObjectMeta.DeepCopy()
		r.applyPoolPodMetadata(desiredPodMetadata, warmPool, sandboxcontrollers.NameHash(warmPool.Name), currentPodTemplateHash, currentSandboxBlueprintHash)
	}

	for _, sb := range sandboxes {
		controllerRef := metav1.GetControllerOf(&sb)
		isOrphan := controllerRef == nil
		isControlledByPool := controllerRef != nil && controllerRef.UID == warmPool.UID

		if !sb.DeletionTimestamp.IsZero() {
			// Terminating pool members and orphans are no longer active, but
			// they still occupy capacity until fully gone: count them so
			// create gating cannot balloon the population while deletes lag
			// (#1215).
			if isControlledByPool || isOrphan {
				inactiveReplicas++
			}
			continue
		}

		// A sandbox this controller already deleted may still show up in the
		// (lagging) cache without a deletion timestamp; treat it as
		// terminating, not active.
		if isControlledByPool && r.exp().IsPendingDeletion(poolKey, sb.UID) {
			inactiveReplicas++
			continue
		}

		if !isOrphan && !isControlledByPool {
			logger.Info("Ignoring sandbox with different controller", "sandbox", sb.Name, "controller", controllerRef.Name)
			continue
		}

		if isOrphan {
			if !adoptChecked {
				canAdopt, adoptErr = r.poolCanAdopt(ctx, warmPool)
				adoptChecked = true
				if adoptErr != nil {
					allErrors = errors.Join(allErrors, adoptErr)
				}
			}
			if adoptErr != nil {
				inactiveReplicas++
				continue
			}
			if !canAdopt {
				logger.V(4).Info("Refusing to adopt unowned sandbox: WarmPool is gone or being deleted",
					"sandbox", sb.Name)
				inactiveReplicas++
				continue
			}
		}

		if tmplErr == nil && (updateStrategy == extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType || isOrphan) {
			if r.isSandboxStale(ctx, &sb, template, currentSandboxBlueprintHash, vettedHashes) {
				logger.Info("Deleting stale sandbox", "sandbox", sb.Name, "isOrphan", isOrphan)
				// Only pool-owned sandboxes get deletion expectations: the
				// watch handler can only map owned delete events back to the
				// pool, and only owned sandboxes count against the target.
				// Orphans use a plain delete, because a SandboxClaim only
				// adopts Sandboxes controlled by a SandboxWarmPool.
				var err error
				if isControlledByPool {
					r.exp().ExpectDeletion(poolKey, sb.UID)
					err = r.deletePoolSandbox(ctx, &sb)
				} else {
					err = r.Delete(ctx, &sb)
				}
				if err != nil {
					if isControlledByPool {
						r.exp().DeletionObserved(poolKey, sb.UID)
						if k8serrors.IsConflict(err) {
							logger.V(4).Info("Skipping delete of sandbox changed since it was listed", "sandbox", sb.Name)
							inactiveReplicas++
							continue
						}
					}
					logger.Error(err, "Failed to delete stale sandbox", "sandbox", sb.Name)
					allErrors = errors.Join(allErrors, err)
					if isControlledByPool {
						// The delete failed, so the owned Sandbox still uses
						// capacity. Keep it in active accounting so later
						// delete paths can consume their expectations.
						activeSandboxes = append(activeSandboxes, sb)
					} else {
						// Orphan deletes cannot be mapped back to the pool.
						// Count the failed orphan as capacity, but keep it out
						// of active paths that register deletion expectations.
						inactiveReplicas++
					}
				} else {
					inactiveReplicas++
				}
				continue
			}
		}

		if isControlledByPool && needsWarmLaunchTypeLabel(&sb) {
			updated := sb.DeepCopy()
			setWarmLaunchTypeLabelIfNeeded(updated)
			if err := r.Update(ctx, updated); err != nil {
				logger.Error(err, "Failed to update sandbox launch type label", "sandbox", sb.Name)
				allErrors = errors.Join(allErrors, err)
			} else {
				sb = *updated
			}
		}

		// Under Recreate, a sandbox that reaches this point is not stale, so its blueprint
		// differs from the template at most in labels and annotations.
		if desiredPodMetadata != nil && isControlledByPool &&
			sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel] != currentSandboxBlueprintHash {
			updated, err := r.syncPoolPodMetadata(ctx, &sb, desiredPodMetadata)
			if err != nil {
				logger.Error(err, "Failed to update pool sandbox pod metadata", "sandbox", sb.Name)
				allErrors = errors.Join(allErrors, err)
			} else {
				sb = *updated
			}
		}

		if isOrphan {
			logger.Info("Adopting orphaned sandbox", "sandbox", sb.Name)
			adopted := sb.DeepCopy()
			if err := r.adoptSandbox(ctx, warmPool, adopted); err != nil {
				logger.Error(err, "Failed to adopt sandbox", "sandbox", sb.Name)
				allErrors = errors.Join(allErrors, err)
				// The adoption failed, so the Sandbox is still unowned. Count
				// its capacity without exposing it to active delete paths.
				inactiveReplicas++
				continue
			}
			sb = *adopted
		}

		// A failed metadata update on a pool-owned Sandbox leaves it running
		// and consuming capacity. Include it in active accounting so the create
		// gate waits for the next reconcile to retry rather than replacing it
		// in this pass.
		activeSandboxes = append(activeSandboxes, sb)
	}
	return activeSandboxes, inactiveReplicas, allErrors
}

// applyPoolPodMetadata adds the labels and annotations the pool sets on every pool sandbox
// to podMeta.
func (r *SandboxWarmPoolReconciler) applyPoolPodMetadata(
	podMeta *sandboxv1beta1.PodMetadata,
	warmPool *extensionsv1beta1.SandboxWarmPool,
	poolNameHash string,
	currentPodTemplateHash string,
	currentSandboxBlueprintHash string,
) {
	// Propagate pool and template labels to pod template for consistency and targeting
	if podMeta.Labels == nil {
		podMeta.Labels = make(map[string]string)
	}
	podMeta.Labels[warmPoolSandboxLabel] = poolNameHash
	podMeta.Labels[sandboxTemplateRefHash] = SandboxTemplateRefHash(warmPool.Spec.TemplateRef.Name)
	podMeta.Labels[sandboxv1beta1.DeprecatedSandboxPodTemplateHashLabel] = currentPodTemplateHash
	podMeta.Labels[sandboxv1beta1.SandboxTemplateHashLabel] = currentSandboxBlueprintHash

	// Respect the template's custom eviction annotation if explicitly specified.
	// Only apply the default eviction behavior if the annotation is not defined.
	if _, exists := podMeta.Annotations[autoscalerSafeToEvictAnnotation]; !exists {
		if r.EnableWarmPoolEviction {
			if podMeta.Annotations == nil {
				podMeta.Annotations = make(map[string]string)
			}
			podMeta.Annotations[autoscalerSafeToEvictAnnotation] = "true"
		}
	}
}

// syncPoolPodMetadata applies the pool's current pod template metadata to a
// copy of an existing pool sandbox and stamps the current blueprint hash on it.
// The Sandbox controller then updates the existing Pod's labels and annotations
// without restarting it. It returns the accepted copy when an update succeeds,
// or sb unchanged when no update is sent or the update does not succeed.
func (r *SandboxWarmPoolReconciler) syncPoolPodMetadata(ctx context.Context, sb *sandboxv1beta1.Sandbox, desired *sandboxv1beta1.PodMetadata) (*sandboxv1beta1.Sandbox, error) {
	// Ignore the hash labels so that a hash change alone, such as one caused by a
	// controller upgrade, does not rewrite every sandbox.
	if podMetadataEqualIgnoreHash(desired, &sb.Spec.PodTemplate.ObjectMeta) {
		return sb, nil
	}
	updated := sb.DeepCopy()
	desired.DeepCopyInto(&updated.Spec.PodTemplate.ObjectMeta)
	// Carry the warm launch-type label if the earlier backfill update failed transiently.
	setWarmLaunchTypeLabelIfNeeded(updated)
	updated.Labels[sandboxv1beta1.DeprecatedSandboxPodTemplateHashLabel] = desired.Labels[sandboxv1beta1.DeprecatedSandboxPodTemplateHashLabel]
	updated.Labels[sandboxv1beta1.SandboxTemplateHashLabel] = desired.Labels[sandboxv1beta1.SandboxTemplateHashLabel]
	if err := r.Update(ctx, updated); err != nil {
		// A conflict means a newer version of the sandbox exists, for example because a claim
		// adopted it. The watch event for that version requeues the pool.
		if k8serrors.IsConflict(err) {
			return sb, nil
		}
		return sb, err
	}
	log.FromContext(ctx).Info("Updated pool sandbox pod metadata from template", "sandbox", sb.Name)
	return updated, nil
}

func podMetadataEqualIgnoreHash(a, b *sandboxv1beta1.PodMetadata) bool {
	a, b = a.DeepCopy(), b.DeepCopy()
	for _, m := range []map[string]string{a.Labels, b.Labels} {
		delete(m, sandboxv1beta1.DeprecatedSandboxPodTemplateHashLabel)
		delete(m, sandboxv1beta1.SandboxTemplateHashLabel)
	}
	return equality.Semantic.DeepEqual(a, b)
}

// computePodTemplateHash computes a hash of the sandbox template's Spec.PodTemplate.
func computePodTemplateHash(template *extensionsv1beta1.SandboxTemplate) (string, error) {
	specJSON, err := json.Marshal(template.Spec.PodTemplate)
	if err != nil {
		return "", fmt.Errorf("failed to marshal pod template for hashing: %w", err)
	}
	return sandboxcontrollers.NameHash(string(specJSON)), nil
}

type semanticBlueprintForHash struct {
	PodSpec              corev1.PodSpec                       `json:"podSpec"`
	VolumeClaimTemplates []semanticVolumeClaimTemplateForHash `json:"volumeClaimTemplates,omitempty"`
	Service              *bool                                `json:"service,omitempty"`
	FailedPodPolicy      sandboxv1beta1.FailedPodPolicy       `json:"failedPodPolicy"`
}

type semanticVolumeClaimTemplateForHash struct {
	Name string                           `json:"name"`
	Spec corev1.PersistentVolumeClaimSpec `json:"spec"`
}

// computeSemanticBlueprintHash hashes the semantic fields compared by
// compareSandboxBlueprint (PodTemplate.Spec, VolumeClaimTemplates name+spec,
// Service, and normalized FailedPodPolicy), excluding PodTemplate and PVC
// ObjectMeta.
func computeSemanticBlueprintHash(blueprint *sandboxv1beta1.SandboxBlueprint) (string, error) {
	vcts := make([]semanticVolumeClaimTemplateForHash, 0, len(blueprint.VolumeClaimTemplates))
	for _, vct := range blueprint.VolumeClaimTemplates {
		vcts = append(vcts, semanticVolumeClaimTemplateForHash{
			Name: vct.Name,
			Spec: vct.Spec,
		})
	}
	payload := semanticBlueprintForHash{
		PodSpec:              blueprint.PodTemplate.Spec,
		VolumeClaimTemplates: vcts,
		Service:              blueprint.Service,
		FailedPodPolicy:      normalizeFailedPodPolicy(blueprint.FailedPodPolicy),
	}
	specJSON, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed to marshal semantic sandbox blueprint for hashing: %w", err)
	}
	return sandboxcontrollers.NameHash(string(specJSON)), nil
}

// computeTemplateSemanticBlueprintHash computes the semantic blueprint hash for
// template after applying ApplySandboxSecureDefaults to match pool-created Sandboxes.
func computeTemplateSemanticBlueprintHash(template *extensionsv1beta1.SandboxTemplate) (string, error) {
	bp := template.Spec.SandboxBlueprint.DeepCopy()
	ApplySandboxSecureDefaults(template, &bp.PodTemplate.Spec)
	return computeSemanticBlueprintHash(bp)
}

// computeSandboxBlueprintHash computes a hash of the sandbox template's Spec.SandboxBlueprint.
func computeSandboxBlueprintHash(template *extensionsv1beta1.SandboxTemplate) (string, error) {
	specJSON, err := json.Marshal(template.Spec.SandboxBlueprint)
	if err != nil {
		return "", fmt.Errorf("failed to marshal sandbox blueprint for hashing: %w", err)
	}
	return sandboxcontrollers.NameHash(string(specJSON)), nil
}

// fetchTemplateAndHash fetches the sandbox template and computes its hash.
func (r *SandboxWarmPoolReconciler) fetchTemplateAndHash(ctx context.Context, warmPool *extensionsv1beta1.SandboxWarmPool) (*extensionsv1beta1.SandboxTemplate, string, string, error) {
	logger := log.FromContext(ctx)
	template, tmplErr := r.getTemplate(ctx, warmPool)
	var currentPodTemplateHash, currentSandboxBlueprintHash string
	if tmplErr == nil {
		currentPodTemplateHash, tmplErr = computePodTemplateHash(template)
	}
	if tmplErr == nil {
		currentSandboxBlueprintHash, tmplErr = computeSandboxBlueprintHash(template)
	}

	if tmplErr != nil {
		if k8serrors.IsNotFound(tmplErr) {
			// Expected until the referenced template exists; V(4) so a
			// missing-template requeue does not Error-log every minute.
			logger.V(4).Info("SandboxTemplate not found", "templateRef", warmPool.Spec.TemplateRef.Name)
		} else {
			logger.Error(tmplErr, "Failed to get sandbox template and hash", "templateRef", warmPool.Spec.TemplateRef.Name)
		}
	}
	return template, currentPodTemplateHash, currentSandboxBlueprintHash, tmplErr
}

// buildSandboxCR constructs the base Sandbox CR (with pod template and volume claim templates) for the warm pool.
func (r *SandboxWarmPoolReconciler) buildSandboxCR(
	warmPool *extensionsv1beta1.SandboxWarmPool,
	poolNameHash string,
	template *extensionsv1beta1.SandboxTemplate,
	currentPodTemplateHash string,
	currentSandboxBlueprintHash string,
) (*sandboxv1beta1.Sandbox, error) {
	sandboxLabels := map[string]string{
		warmPoolSandboxLabel:                                 poolNameHash,
		sandboxTemplateRefHash:                               SandboxTemplateRefHash(warmPool.Spec.TemplateRef.Name),
		sandboxv1beta1.SandboxLaunchTypeLabel:                sandboxv1beta1.SandboxLaunchTypeWarm,
		sandboxv1beta1.DeprecatedSandboxPodTemplateHashLabel: currentPodTemplateHash,
		sandboxv1beta1.SandboxTemplateHashLabel:              currentSandboxBlueprintHash,
		sandboxv1beta1.CreatedByLabel:                        "controller",
	}

	// Build annotations for the Sandbox CR
	sandboxAnnotations := map[string]string{
		sandboxv1beta1.SandboxTemplateRefAnnotation: warmPool.Spec.TemplateRef.Name,
	}

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: fmt.Sprintf("%s-", warmPool.Name),
			Namespace:    warmPool.Namespace,
			Labels:       sandboxLabels,
			Annotations:  sandboxAnnotations,
		},
		// Deep-copy the entire shared blueprint
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: *template.Spec.SandboxBlueprint.DeepCopy(),
		},
	}

	// A pool member holds no user data until a SandboxClaim takes it, so it
	// keeps the default Delete policy and its PVCs go with it when the pool
	// removes it. The claim controller applies the template's policy at handover.
	sandbox.Spec.PersistentVolumeClaimRetentionPolicy = nil

	r.applyPoolPodMetadata(&sandbox.Spec.PodTemplate.ObjectMeta, warmPool, poolNameHash, currentPodTemplateHash, currentSandboxBlueprintHash)

	// Apply secure defaults to the sandbox pod spec
	ApplySandboxSecureDefaults(template, &sandbox.Spec.PodTemplate.Spec)

	// Set controller reference so the Sandbox is owned by the SandboxWarmPool
	if err := ctrl.SetControllerReference(warmPool, sandbox, r.Scheme); err != nil {
		return nil, fmt.Errorf("SetControllerReference for Sandbox failed: %w", err)
	}

	return sandbox, nil
}

// createPoolSandbox creates a full Sandbox CR for the warm pool using a pre-built sandboxCR.
func (r *SandboxWarmPoolReconciler) createPoolSandbox(ctx context.Context, warmPool *extensionsv1beta1.SandboxWarmPool, sandboxCR *sandboxv1beta1.Sandbox) error {
	logger := log.FromContext(ctx)
	sandbox := sandboxCR.DeepCopy()
	if err := r.Create(ctx, sandbox); err != nil {
		logger.Error(err, "Failed to create pool sandbox")
		return err
	}

	logger.Info("Created new pool sandbox", "sandbox", sandbox.Name, "poolName", warmPool.Name)
	return nil
}

// deletePoolSandbox deletes a pool-owned Sandbox only if the API server still
// holds the version this pass decided on. A SandboxClaim can adopt the Sandbox
// after that read, and the precondition then fails the DELETE with a Conflict
// instead of deleting the claim's workload. Callers skip a Conflict instead of
// returning it, because the watch event for the newer version requeues the pool.
func (r *SandboxWarmPoolReconciler) deletePoolSandbox(ctx context.Context, sb *sandboxv1beta1.Sandbox) error {
	return r.Delete(ctx, sb, client.Preconditions{UID: &sb.UID, ResourceVersion: &sb.ResourceVersion})
}

// updateStatus updates the status of the SandboxWarmPool if it has changed.
func (r *SandboxWarmPoolReconciler) updateStatus(ctx context.Context, oldStatus *extensionsv1beta1.SandboxWarmPoolStatus, warmPool *extensionsv1beta1.SandboxWarmPool) error {
	logger := log.FromContext(ctx)

	// Check if status has changed
	if equality.Semantic.DeepEqual(oldStatus, &warmPool.Status) {
		return nil
	}

	oldWarmPool := warmPool.DeepCopy()
	oldWarmPool.Status = *oldStatus
	patch := client.MergeFrom(oldWarmPool)

	if err := r.Status().Patch(ctx, warmPool, patch); err != nil {
		return fmt.Errorf("failed to update SandboxWarmPool status: %w", err)
	}

	logger.Info("Updated SandboxWarmPool status", "replicas", warmPool.Status.Replicas, "readyReplicas", warmPool.Status.ReadyReplicas)
	return nil
}

// getTemplate fetches the SandboxTemplate referenced by warmPool without
// deep-copying. Callers must copy nested fields before mutating them or passing
// the template to write operations.
func (r *SandboxWarmPoolReconciler) getTemplate(ctx context.Context, warmPool *extensionsv1beta1.SandboxWarmPool) (*extensionsv1beta1.SandboxTemplate, error) {
	template := &extensionsv1beta1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: warmPool.Namespace,
			Name:      warmPool.Spec.TemplateRef.Name,
		},
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(template), template, client.UnsafeDisableDeepCopy); err != nil {
		if !k8serrors.IsNotFound(err) {
			err = fmt.Errorf("failed to get sandbox template %q: %w", warmPool.Spec.TemplateRef.Name, err)
		}
		return nil, err
	}

	return template, nil
}

// isSandboxStale checks if the sandbox version matches the current template.
// It uses a cache (vettedHashes) to avoid repeated expensive DeepEqual calls
// for sandboxes with the same hash.
func (r *SandboxWarmPoolReconciler) isSandboxStale(
	ctx context.Context,
	sandbox *sandboxv1beta1.Sandbox,
	template *extensionsv1beta1.SandboxTemplate,
	currentSandboxBlueprintHash string,
	vettedHashes map[string]bool,
) bool {
	// If the templateRefHash doesn't match, it's stale.
	if sandbox.Labels[sandboxTemplateRefHash] != SandboxTemplateRefHash(template.Name) {
		return true
	}

	// Check if the sandbox is unowned (orphaned).
	controllerRef := metav1.GetControllerOf(sandbox)
	isOrphan := controllerRef == nil
	if isOrphan {
		// Always perform full semantic comparison for orphans.
		return !compareSandboxBlueprint(template, &sandbox.Spec.SandboxBlueprint)
	}

	// If currentSandboxBlueprintHash is empty, it means we failed to compute it.
	// In this case, we should log an error and treat it as NOT stale to avoid
	// mass-deleting existing sandboxes due to a marshal failure.
	if currentSandboxBlueprintHash == "" {
		log.FromContext(ctx).Error(nil, "currentSandboxBlueprintHash is empty, skipping staleness check", "sandbox", sandbox.Name)
		return false
	}

	// Evaluate staleness against the sandbox's live effective semantic blueprint
	// (which reflects post-ApplySandboxSecureDefaults fields such as DNS
	// settings, even when the raw SandboxTemplateHashLabel did not change — e.g.,
	// toggling spec.networkPolicy between nil and {}). Keying vettedHashes on the
	// semantic blueprint hash keeps compareSandboxBlueprint O(unique blueprints)
	// and guarantees order-independent verdicts across all members.
	semanticHash, semanticHashErr := computeSemanticBlueprintHash(&sandbox.Spec.SandboxBlueprint)
	if semanticHashErr == nil && semanticHash != "" {
		if isStale, found := vettedHashes[semanticHash]; found {
			return isStale
		}
	}

	// Perform a semantic comparison of the sandbox blueprint.
	// We normalize the pod spec by applying the same secure defaults
	// used during creation to avoid false positives from controller-injected fields.
	isStale := !compareSandboxBlueprint(template, &sandbox.Spec.SandboxBlueprint)

	// Save the result for the next sandbox with this same semantic blueprint.
	if semanticHashErr == nil && semanticHash != "" {
		vettedHashes[semanticHash] = isStale
	}

	return isStale
}

// comparePodSpecs checks if the pod spec in the sandbox is semantically equal to the template,
// normalizing for fields that the controller populates by default.
func comparePodSpecs(template *extensionsv1beta1.SandboxTemplate, actualSandboxSpec *corev1.PodSpec) bool {
	// Create what the sandbox SHOULD look like if it were created from the current template.
	expectedSpec := template.Spec.PodTemplate.Spec.DeepCopy()
	ApplySandboxSecureDefaults(template, expectedSpec)

	// Compare the actual sandbox spec to the expected "perfect" spec.
	// Since both have now undergone the exact same defaulting logic,
	// any remaining difference is a TRUE template drift.
	return equality.Semantic.DeepEqual(expectedSpec, actualSandboxSpec)
}

// compareVolumeClaimTemplates checks if the volume claim templates in the sandbox are equal to the template.
// Only each entry's name and spec are compared, as changes in metadata (like labels, annotations) are not tracked for staleness.
// Note: Comparison is index-based (order-sensitive) to stay consistent with computeSandboxBlueprintHash (+listType=atomic).
// Making this comparison order-independent without also sorting the templates in computeSandboxBlueprintHash
// would cause reordered warm sandboxes to fail the hash label check on every reconcile.
func compareVolumeClaimTemplates(template *extensionsv1beta1.SandboxTemplate, actualVCTs []sandboxv1beta1.PersistentVolumeClaimTemplate) bool {
	if len(template.Spec.SandboxBlueprint.VolumeClaimTemplates) != len(actualVCTs) {
		return false
	}

	for i, tmplVCT := range template.Spec.SandboxBlueprint.VolumeClaimTemplates {
		actualVCT := actualVCTs[i]
		if tmplVCT.Name != actualVCT.Name || !equality.Semantic.DeepEqual(tmplVCT.Spec, actualVCT.Spec) {
			return false
		}
	}

	return true
}

// compareSandboxBlueprint checks if the sandbox blueprint in the sandbox is semantically equal to the template,
// ignoring metadata differences and only comparing the fields that are relevant for staleness detection.
// It skips persistentVolumeClaimRetentionPolicy: a pool member doesn't carry the template's
// policy, and the claim controller applies it at handover.
func compareSandboxBlueprint(template *extensionsv1beta1.SandboxTemplate, actualSandboxSpec *sandboxv1beta1.SandboxBlueprint) bool {
	return comparePodSpecs(template, &actualSandboxSpec.PodTemplate.Spec) &&
		compareVolumeClaimTemplates(template, actualSandboxSpec.VolumeClaimTemplates) &&
		equality.Semantic.DeepEqual(template.Spec.Service, actualSandboxSpec.Service) &&
		normalizeFailedPodPolicy(template.Spec.FailedPodPolicy) ==
			normalizeFailedPodPolicy(actualSandboxSpec.FailedPodPolicy)
}

func normalizeFailedPodPolicy(policy sandboxv1beta1.FailedPodPolicy) sandboxv1beta1.FailedPodPolicy {
	if policy == "" {
		return sandboxv1beta1.FailedPodPolicyRetain
	}
	return policy
}

// sandboxWarmPoolLabelIndexer extracts the warmPoolSandboxLabel value for the
// sandboxWarmPoolLabelIndex cache field index. Shared with tests so fake clients
// register the same index the manager does.
func sandboxWarmPoolLabelIndexer(obj client.Object) []string {
	if v, ok := obj.GetLabels()[warmPoolSandboxLabel]; ok {
		return []string{v}
	}
	return nil
}

// sandboxTemplateRefNameIndexer extracts the template reference name for the
// TemplateRefField cache field index. Shared with tests so fake clients
// register the same index the manager does.
func sandboxTemplateRefNameIndexer(obj client.Object) []string {
	wp := obj.(*extensionsv1beta1.SandboxWarmPool)
	if wp.Spec.TemplateRef.Name == "" {
		return nil
	}
	return []string{wp.Spec.TemplateRef.Name}
}

// warmPoolControllerKey resolves the SandboxWarmPool that controls obj, if any.
func warmPoolControllerKey(obj client.Object) (types.NamespacedName, bool) {
	controllerRef := metav1.GetControllerOf(obj)
	if controllerRef == nil {
		return types.NamespacedName{}, false
	}
	gv, err := schema.ParseGroupVersion(controllerRef.APIVersion)
	if err != nil || gv.Group != extensionsv1beta1.GroupVersion.Group || controllerRef.Kind != "SandboxWarmPool" {
		return types.NamespacedName{}, false
	}
	return types.NamespacedName{Namespace: obj.GetNamespace(), Name: controllerRef.Name}, true
}

// warmPoolSandboxEventHandler wraps the standard enqueue-for-owner handler so
// the expectations tracker observes owned sandbox add/delete events before the
// owning pool is enqueued. This ordering guarantees that by the time a
// reconcile triggered by one of our own writes runs, the corresponding
// expectation has already been lowered.
type warmPoolSandboxEventHandler struct {
	handler.EventHandler
	expectations *warmPoolExpectations
}

func (h *warmPoolSandboxEventHandler) Create(ctx context.Context, evt event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if key, ok := warmPoolControllerKey(evt.Object); ok {
		h.expectations.CreationObserved(key)
	}
	h.EventHandler.Create(ctx, evt, q)
}

func (h *warmPoolSandboxEventHandler) Delete(ctx context.Context, evt event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if key, ok := warmPoolControllerKey(evt.Object); ok {
		h.expectations.DeletionObserved(key, evt.Object.GetUID())
	}
	h.EventHandler.Delete(ctx, evt, q)
}

// SetupWithManager sets up the controller with the Manager.
func (r *SandboxWarmPoolReconciler) SetupWithManager(mgr ctrl.Manager, concurrentWorkers int) error {
	if r.MaxBatchSize <= 0 {
		r.MaxBatchSize = sandboxCreateDeleteMaxBatchSize
	}

	// Index sandboxes by the warm pool label value
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &sandboxv1beta1.Sandbox{},
		sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer); err != nil {
		return fmt.Errorf("failed to index sandboxes by warm pool label: %w", err)
	}

	// Index warm pools by the template reference name
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &extensionsv1beta1.SandboxWarmPool{},
		extensionsv1beta1.TemplateRefField, sandboxTemplateRefNameIndexer); err != nil {
		return fmt.Errorf("failed to index warm pools by template reference name: %w", err)
	}

	// Equivalent to Owns(&Sandbox{}), plus expectation observation on
	// add/delete events (see warmPoolSandboxEventHandler).
	sandboxHandler := &warmPoolSandboxEventHandler{
		EventHandler: handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(),
			&extensionsv1beta1.SandboxWarmPool{}, handler.OnlyControllerOwner()),
		expectations: r.exp(),
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&extensionsv1beta1.SandboxWarmPool{}).
		Watches(&sandboxv1beta1.Sandbox{}, sandboxHandler).
		WithOptions(controller.Options{MaxConcurrentReconciles: concurrentWorkers}).
		Watches(
			&extensionsv1beta1.SandboxTemplate{},
			handler.EnqueueRequestsFromMapFunc(r.findWarmPoolsForTemplate),
		).
		Complete(r)
}

// findWarmPoolsForTemplate returns a list of reconcile.Requests for all SandboxWarmPools that reference the template.
func (r *SandboxWarmPoolReconciler) findWarmPoolsForTemplate(ctx context.Context, obj client.Object) []reconcile.Request {
	logger := log.FromContext(ctx)
	template, ok := obj.(*extensionsv1beta1.SandboxTemplate)
	if !ok {
		return nil
	}

	warmPools := &extensionsv1beta1.SandboxWarmPoolList{}
	if err := r.List(ctx, warmPools, client.InNamespace(template.Namespace), client.MatchingFields{extensionsv1beta1.TemplateRefField: template.Name}, client.UnsafeDisableDeepCopy); err != nil {
		logger.Error(err, "Failed to list warm pools for template", "template", template.Name)
		return nil
	}

	requests := make([]reconcile.Request, 0, len(warmPools.Items))
	for _, wp := range warmPools.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      wp.Name,
				Namespace: wp.Namespace,
			},
		})
	}
	return requests
}

// slowStartBatch is a helper that runs a given function fn multiple times in parallel batches.
// It starts with initialBatchSize, and doubles the batch size for each successful batch.
// If any execution of fn returns an error, it stops and returns the first encountered error.
func slowStartBatch(ctx context.Context, count int, initialBatchSize int, fn func(int) error) (int, error) {
	remaining := count
	successes := 0

	for batchSize := min(remaining, initialBatchSize); batchSize > 0; batchSize = min(2*batchSize, remaining) {
		if ctx.Err() != nil {
			return successes, ctx.Err()
		}

		eg, _ := errgroup.WithContext(ctx)
		var batchSuccesses atomic.Int64

		for i := range batchSize {
			index := successes + i
			eg.Go(func() error {
				if err := fn(index); err != nil {
					return err
				}
				batchSuccesses.Add(1)
				return nil
			})
		}

		if err := eg.Wait(); err != nil {
			successes += int(batchSuccesses.Load())
			return successes, err
		}

		successes += int(batchSuccesses.Load())
		remaining -= batchSize
	}

	return successes, nil
}
