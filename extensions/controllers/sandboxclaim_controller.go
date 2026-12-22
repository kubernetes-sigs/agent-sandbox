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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8errors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/extensions/controllers/queue"
	"sigs.k8s.io/agent-sandbox/internal/lifecycle"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
	"sigs.k8s.io/agent-sandbox/internal/rawpatch"
	"sigs.k8s.io/agent-sandbox/internal/utils"
)

const (
	immediateRequeueDelay = time.Millisecond
	// DefaultWarmCandidateGracePeriod gives a newly created claim two seconds for a
	// warm candidate to receive a Pod IP, unless overridden via
	// SandboxClaimReconciler.WarmCandidateGracePeriod. This covers short IPAM delays
	// without allowing an unavailable warm pool to postpone cold creation indefinitely.
	DefaultWarmCandidateGracePeriod = 2 * time.Second
	warmCandidateRetryInterval      = 100 * time.Millisecond
)

// ErrTemplateNotFound is a sentinel error indicating a SandboxTemplate was not found.
var ErrTemplateNotFound = errors.New("SandboxTemplate not found")

// ErrInvalidMetadata is a sentinel error indicating additionalPodMetadata was invalid.
var ErrInvalidMetadata = errors.New("invalid additionalPodMetadata")

// ErrSandboxNotOwned indicates the Sandbox exists but is not controlled by this claim.
var ErrSandboxNotOwned = errors.New("sandbox not owned by this claim")

// ErrWarmPoolNotFound is a sentinel error indicating a SandboxWarmPool was not found.
var ErrWarmPoolNotFound = errors.New("SandboxWarmPool not found")

// errAdoptionConflict classifies expected contention on the optimistically
// locked adoption writes; the Ready condition surfaces it as the benign
// AdoptionConflict reason instead of ReconcilerError.
var errAdoptionConflict = errors.New("adoption write conflict")

type warmCandidatesPendingError struct {
	pendingCandidates int
	retryAfter        time.Duration
}

func (e *warmCandidatesPendingError) Error() string {
	return fmt.Sprintf("%d warm pool candidate(s) are awaiting observed Pod IPs", e.pendingCandidates)
}

// errSandboxAlreadyExists signals a cold-start Create that returned AlreadyExists
// because the informer cache had not yet indexed a sandbox from an earlier pass.
var errSandboxAlreadyExists = errors.New("sandbox already exists (cache lag)")

// cacheLagRequeueDelay bounds the wait before re-checking that a just-created
// sandbox is visible in the informer cache (a fallback for the window before
// the Owns(&Sandbox{}) watch, the primary trigger, delivers it). Kept as the
// delay for the first cache-lag attempt so the common single-pass race sees
// no change; see cacheLagRequeueDelayFor for repeated attempts.
const cacheLagRequeueDelay = 200 * time.Millisecond

// maxCacheLagRequeueDelay caps the geometric backoff in cacheLagRequeueDelayFor,
// so a persistently lagging informer settles at a bounded flat rate instead of
// growing the requeue delay without limit (#1313).
const maxCacheLagRequeueDelay = 5 * time.Second

// cacheLagRequeueDelayFor grows the requeue delay geometrically with the
// number of consecutive errSandboxAlreadyExists attempts seen for one claim,
// capped at maxCacheLagRequeueDelay. The first attempt returns
// cacheLagRequeueDelay unchanged, so the common single-pass cache lag is not
// slowed down. Values below 1 are treated as the first attempt, since a
// negative shift count would panic.
func cacheLagRequeueDelayFor(attempts int) time.Duration {
	if attempts <= 1 {
		return cacheLagRequeueDelay
	}
	delay := cacheLagRequeueDelay << (attempts - 1)
	if delay <= 0 || delay > maxCacheLagRequeueDelay {
		return maxCacheLagRequeueDelay
	}
	return delay
}

// cacheLagAttemptEntry pairs the consecutive cache-lag attempt count with the
// UID of the SandboxClaim it was observed for. We store the UID to protect
// against stale data when a claim is deleted and a new one is created with
// the same name, mirroring observedTimeEntry above.
type cacheLagAttemptEntry struct {
	attempts int
	uid      types.UID
}

// cacheLagAttemptMap is a type-safe wrapper around sync.Map that tracks the
// number of consecutive errSandboxAlreadyExists requeues seen for a claim.
// Read by cacheLagRequeueDelayFor to grow the requeue delay on a persistently
// lagging informer (#1313), instead of resetting to the flat
// cacheLagRequeueDelay on every pass.
type cacheLagAttemptMap struct {
	inner sync.Map
}

// Increment records another consecutive cache-lag attempt for the claim
// identified by key and uid, and returns the new attempt count. A uid that
// differs from the stored entry (a same-named replacement claim) starts the
// count fresh at 1 instead of inheriting the earlier claim's backoff.
func (m *cacheLagAttemptMap) Increment(key types.NamespacedName, uid types.UID) int {
	entry := cacheLagAttemptEntry{uid: uid}
	if val, ok := m.inner.Load(key); ok {
		if existing := val.(cacheLagAttemptEntry); existing.uid == uid {
			entry = existing
		}
	}
	entry.attempts++
	m.inner.Store(key, entry)
	return entry.attempts
}

// Delete clears key, so a later cache-lag streak starts fresh at the flat
// cacheLagRequeueDelay.
func (m *cacheLagAttemptMap) Delete(key types.NamespacedName) {
	m.inner.Delete(key)
}

// Load returns the current consecutive cache-lag attempt count for key,
// without incrementing it.
func (m *cacheLagAttemptMap) Load(key types.NamespacedName) (int, bool) {
	val, ok := m.inner.Load(key)
	if !ok {
		return 0, false
	}
	return val.(cacheLagAttemptEntry).attempts, true
}

var restrictedDomains = []string{"kubernetes.io", "k8s.io", "agents.x-k8s.io"}
var exemptedMetadataKeys = []string{autoscalerSafeToEvictAnnotation}

var ErrCrossNamespaceAdoption = errors.New("cross-namespace adoption forbidden")

// ErrEnvVarsInjectionRejected is a sentinel error indicating environment variable injection was rejected.
var ErrEnvVarsInjectionRejected = errors.New("environment variable injection rejected")

// ErrVolumeClaimTemplatesDisallowed is a sentinel error indicating that volumeClaimTemplates are disallowed by the template.
var ErrVolumeClaimTemplatesDisallowed = errors.New("volume claim templates are disallowed by the template")

// ErrVolumeClaimTemplatesOverrideForbidden is a sentinel error indicating that overriding volume claim templates by name is forbidden.
var ErrVolumeClaimTemplatesOverrideForbidden = errors.New("overriding volume claim templates is forbidden by the template")

// ErrVolumeClaimTemplatesInvalid is a sentinel error indicating that the volumeClaimTemplates configuration is invalid.
var ErrVolumeClaimTemplatesInvalid = errors.New("invalid volume claim templates")

var suppressErrors = []error{
	ErrInvalidMetadata,
	ErrSandboxNotOwned,
	ErrEnvVarsInjectionRejected,
	ErrVolumeClaimTemplatesDisallowed,
	ErrVolumeClaimTemplatesOverrideForbidden,
	ErrVolumeClaimTemplatesInvalid,
}

// observedTimeEntry stores the first observed timestamp and the UID of the SandboxClaim.
// We store the UID to protect against stale data when a claim is deleted and a new one
// is created with the same name.
type observedTimeEntry struct {
	timestamp time.Time
	uid       types.UID
}

// observedTimeMap is a type-safe wrapper around sync.Map that only stores observedTimeEntry values.
type observedTimeMap struct {
	inner sync.Map
}

func (m *observedTimeMap) Load(key types.NamespacedName) (observedTimeEntry, bool) {
	val, ok := m.inner.Load(key)
	if !ok {
		return observedTimeEntry{}, false
	}
	return val.(observedTimeEntry), true
}

func (m *observedTimeMap) Store(key types.NamespacedName, entry observedTimeEntry) {
	m.inner.Store(key, entry)
}

func (m *observedTimeMap) Delete(key types.NamespacedName) {
	m.inner.Delete(key)
}

func (m *observedTimeMap) CompareAndDelete(key types.NamespacedName, old observedTimeEntry) bool {
	return m.inner.CompareAndDelete(key, old)
}

func (m *observedTimeMap) LoadOrStore(key types.NamespacedName, entry observedTimeEntry) (observedTimeEntry, bool) {
	actual, loaded := m.inner.LoadOrStore(key, entry)
	return actual.(observedTimeEntry), loaded
}

const maxFreshnessVerdictsPerTemplate = 64

type templateFreshnessEntry struct {
	uid             types.UID
	resourceVersion string
	results         map[string]bool
}

// templateFreshnessCache caches semantic blueprint freshness results
// (compareSandboxBlueprint) in one revision bucket per SandboxTemplate
// ({UID, ResourceVersion, results}), invalidated on template UID/ResourceVersion
// change and bounded to maxFreshnessVerdictsPerTemplate hash verdicts per revision.
type templateFreshnessCache struct {
	mu      sync.RWMutex
	entries map[types.NamespacedName]*templateFreshnessEntry
}

func (c *templateFreshnessCache) lookup(tmpl *extensionsv1beta1.SandboxTemplate, hash string) (bool, bool) {
	if tmpl == nil || hash == "" {
		return false, false
	}
	key := types.NamespacedName{Namespace: tmpl.Namespace, Name: tmpl.Name}
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry := c.entries[key]
	if entry == nil || entry.uid != tmpl.UID || entry.resourceVersion != tmpl.ResourceVersion {
		return false, false
	}
	fresh, ok := entry.results[hash]
	return fresh, ok
}

func (c *templateFreshnessCache) store(tmpl *extensionsv1beta1.SandboxTemplate, hash string, fresh bool) {
	if tmpl == nil || hash == "" {
		return
	}
	key := types.NamespacedName{Namespace: tmpl.Namespace, Name: tmpl.Name}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[types.NamespacedName]*templateFreshnessEntry)
	}
	entry := c.entries[key]
	if entry == nil || entry.uid != tmpl.UID || entry.resourceVersion != tmpl.ResourceVersion {
		entry = &templateFreshnessEntry{
			uid:             tmpl.UID,
			resourceVersion: tmpl.ResourceVersion,
			results:         make(map[string]bool),
		}
		c.entries[key] = entry
	}
	if _, exists := entry.results[hash]; !exists && len(entry.results) >= maxFreshnessVerdictsPerTemplate {
		return
	}
	entry.results[hash] = fresh
}

// SandboxClaimReconciler reconciles a SandboxClaim object.
type SandboxClaimReconciler struct {
	client.Client
	// APIReader reads directly from the API server, bypassing the informer
	// cache. Used only to re-read a claim, or its assigned sandbox, after an
	// optimistic-lock conflict or a suspect 404, where the cache is stale by
	// definition. Falls back to Client when unset (e.g. in unit tests with a
	// fake client).
	APIReader               client.Reader
	Scheme                  *runtime.Scheme
	WarmSandboxQueue        queue.SandboxQueue
	Recorder                events.EventRecorder
	Tracer                  asmetrics.Instrumenter
	MaxConcurrentReconciles int
	observedTimes           observedTimeMap
	// cacheLagAttempts counts consecutive errSandboxAlreadyExists requeues per
	// claim, so a persistently lagging informer backs off instead of
	// re-issuing Create at a flat rate forever (#1313).
	cacheLagAttempts    cacheLagAttemptMap
	templateFreshness   templateFreshnessCache
	AllowedLabelDomains []string
	// DisableObservabilityAnnotations skips persisting the observability
	// annotations (first-observed timestamp, trace context) onto the claim,
	// removing one API write per claim. The values are still stamped on the
	// in-memory object, so same-process consumers (startup-latency metrics,
	// trace propagation to the Sandbox) keep working. Costs the on-object
	// debugging breadcrumbs and, after a controller restart, the
	// startup-latency metric for claims first observed by the previous
	// process. Wired to --disable-claim-observability-annotations.
	DisableObservabilityAnnotations bool
	// WarmCandidateGracePeriod is how long a newly created claim waits for a
	// warm pool candidate without an observed Pod IP before falling back to
	// cold creation. Zero-value construction falls back to DefaultWarmCandidateGracePeriod.
	// The CLI flag requires a positive duration and rejects <= 0 at startup.
	WarmCandidateGracePeriod time.Duration
}

//+kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxclaims,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxclaims/finalizers,verbs=get;update;patch
//+kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxclaims/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=agents.x-k8s.io,resources=sandboxes,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxtemplates,verbs=get;list;watch
//+kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;patch;update
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch;update
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;delete
//+kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *SandboxClaimReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Start of Reconcile loop for SandboxClaim", "request", req.NamespacedName)
	claim := &extensionsv1beta1.SandboxClaim{}
	if err := r.Get(ctx, req.NamespacedName, claim); err != nil {
		if k8errors.IsNotFound(err) {
			// Fallback cleanup to prevent memory leaks if the delete predicate was missed or a stale request is processed.
			r.observedTimes.Delete(req.NamespacedName)
			r.cacheLagAttempts.Delete(req.NamespacedName)
			logger.V(1).Info("SandboxClaim not found, ignoring", "request", req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get sandbox claim %q: %w", req.NamespacedName, err)
	}

	// Clear the cache-lag attempt counter as soon as a pass reconciles to
	// anything other than errSandboxAlreadyExists, so a later race starts a
	// fresh backoff instead of picking up where an unrelated earlier streak
	// left off. The one branch below that hits the sentinel flips this back
	// on before returning.
	hitCacheLag := false
	defer func() {
		if !hitCacheLag {
			r.cacheLagAttempts.Delete(req.NamespacedName)
		}
	}()

	// Unconditionally clean up legacy per-claim NetworkPolicies.
	// We log the error but do not block the main reconcile flow so
	// transient API issues don't prevent Sandbox adoption/creation.
	if err := r.cleanupLegacyNetworkPolicy(ctx, claim); err != nil {
		logger.Error(err, "Non-fatal error cleaning up legacy per-claim NetworkPolicy")
	}

	// Start Tracing Span
	var initialAttrs map[string]string
	if claim.Labels != nil {
		if val, ok := claim.Labels[v1beta1.CreatedByLabel]; ok && val != "" {
			initialAttrs = map[string]string{
				v1beta1.CreatedByLabel: asmetrics.NormalizeCreatedBy(val),
			}
		}
	}
	ctx, end := r.Tracer.StartSpan(ctx, claim, "ReconcileSandboxClaim", initialAttrs)
	defer end()

	if !claim.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// Initialize trace ID and observation time for active resources missing them.
	if err := r.initializeAnnotations(ctx, claim); err != nil {
		return ctrl.Result{}, err
	}

	originalClaimStatus := claim.Status.DeepCopy()

	// Check Expiration
	// We calculate this upfront to decide the flow.
	claimExpired, timeLeft := r.checkExpiration(claim)
	if claimExpired && !hasClaimExpiredCondition(claim.Status.Conditions) {
		meta.SetStatusCondition(&claim.Status.Conditions, r.computeReadyCondition(claim, nil, nil, true))
		if _, updateErr := r.updateStatus(ctx, originalClaimStatus, claim); updateErr != nil {
			logger.V(1).Info("Sandboxclaim UpdateStatus error encountered", "errors", updateErr, "request", req.NamespacedName)
			return ctrl.Result{}, updateErr
		}
		if r.Recorder != nil {
			r.Recorder.Eventf(claim, nil, corev1.EventTypeNormal, extensionsv1beta1.ClaimExpiredReason, "Claim Expired", "Claim expired")
		}
		return ctrl.Result{RequeueAfter: immediateRequeueDelay}, nil
	}
	logger.V(4).Info("Expiration check", "isExpired", claimExpired, "timeLeft", timeLeft, "request", req.NamespacedName)

	// Handle "Delete" and "DeleteForeground" policies immediately.
	// If we delete the claim, we return immediately.
	// Continuing would try to update the status of a deleted object, causing a crash/error.
	if claimExpired && claim.Spec.Lifecycle != nil &&
		(claim.Spec.Lifecycle.ShutdownPolicy == extensionsv1beta1.ShutdownPolicyDelete ||
			claim.Spec.Lifecycle.ShutdownPolicy == extensionsv1beta1.ShutdownPolicyDeleteForeground) {

		policy := claim.Spec.Lifecycle.ShutdownPolicy
		logger.Info("Deleting Claim because time has expired", "shutdownPolicy", policy, "claim", claim.Name)
		if r.Recorder != nil {
			r.Recorder.Eventf(claim, nil, corev1.EventTypeNormal, extensionsv1beta1.ClaimExpiredReason, "Deleting", fmt.Sprintf("Deleting Claim (ShutdownPolicy=%s)", policy))
		}

		deleteOpts := []client.DeleteOption{}
		if policy == extensionsv1beta1.ShutdownPolicyDeleteForeground {
			deleteOpts = append(deleteOpts, client.PropagationPolicy(metav1.DeletePropagationForeground))
		}

		if err := r.Delete(ctx, claim, deleteOpts...); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		return ctrl.Result{}, nil
	}

	// Manage Resources based on State
	var sandbox *v1beta1.Sandbox
	var reconcileErr error

	if claimExpired {
		// Policy=Retain (since Delete handled above)
		// Ensure Sandbox is deleted, but keep the Claim.
		sandbox, reconcileErr = r.reconcileExpired(ctx, claim)
	} else {
		// Ensure Sandbox exists and is configured.
		sandbox, reconcileErr = r.reconcileActive(ctx, claim)
	}

	// Pending warm candidates are expected transient state, not a claim failure.
	// Return before status calculation so the grace period does not publish a
	// misleading SandboxMissing or ReconcilerError condition.
	if pendingWarmCandidates, ok := errors.AsType[*warmCandidatesPendingError](reconcileErr); ok {
		logger.V(4).Info("Waiting for warm pool candidates to report Pod IPs",
			"claim", claim.Name,
			"warmPool", claim.Spec.WarmPoolRef.Name,
			"pendingCandidates", pendingWarmCandidates.pendingCandidates,
			"retryAfter", pendingWarmCandidates.retryAfter,
		)
		return ctrl.Result{RequeueAfter: pendingWarmCandidates.retryAfter}, nil
	}

	// Update Status & Events
	// If this pass cleared the in-memory binding and then hit
	// errSandboxAlreadyExists (Create race or fresh-claim already assigned),
	// restore the pass-start binding so the status write does not drop a name
	// that may still be live on the API.
	if sandbox == nil && errors.Is(reconcileErr, errSandboxAlreadyExists) &&
		claim.Status.SandboxStatus.Name == "" && originalClaimStatus.SandboxStatus.Name != "" {
		claim.Status.SandboxStatus = originalClaimStatus.SandboxStatus
	}
	r.computeAndSetStatus(claim, sandbox, reconcileErr, claimExpired)
	postExpiration, postTimeLeft := r.checkExpiration(claim)
	if postExpiration && !hasClaimExpiredCondition(claim.Status.Conditions) {
		meta.SetStatusCondition(&claim.Status.Conditions, r.computeReadyCondition(claim, sandbox, nil, true))
		if _, updateErr := r.updateStatus(ctx, originalClaimStatus, claim); updateErr != nil {
			errs := errors.Join(reconcileErr, updateErr)
			logger.V(1).Info("Sandboxclaim UpdateStatus error encountered", "errors", errs, "request", req.NamespacedName)
			return ctrl.Result{}, errs
		}
		if r.Recorder != nil {
			r.Recorder.Eventf(claim, nil, corev1.EventTypeNormal, extensionsv1beta1.ClaimExpiredReason, "Claim Expired", "Claim expired")
		}
		return ctrl.Result{RequeueAfter: immediateRequeueDelay}, nil
	}

	statusAuthoritative, updateErr := r.updateStatus(ctx, originalClaimStatus, claim)
	if updateErr != nil {
		errs := errors.Join(reconcileErr, updateErr)
		logger.V(1).Info("Sandboxclaim UpdateStatus error encountered", "errors", errs, "request", req.NamespacedName)
		return ctrl.Result{}, errs
	}

	// Record metrics after status is persisted. Do not short-circuit on metricsErr
	// before the sentinel handling below: a wasReady claim whose first-ready
	// annotation backfill fails can co-occur with ErrWarmPoolNotFound, and
	// returning metricsErr alone would drop the bounded requeue and ride the
	// exponential failure limiter. The bounded-requeue path relies on the
	// follow-up pass to retry the annotation patch; non-sentinel returns Join
	// both errors (mirroring updateStatus).
	//
	// The recording is additionally gated on this pass's status view being
	// authoritative. A dropped optimistic-lock conflict means the pass read a
	// stale cache view of a transition an earlier pass already committed and
	// recorded — observing it again would double-count the startup-latency
	// histograms (#940). The persistent first-ready annotation still guards
	// re-records across readiness flaps and resume/restart; this gate closes
	// the stale-view window before that annotation is visible in the cache
	// (a view stale enough to predate the committed status also predates the
	// annotation stamp from the same pass). Skipping the whole call on a
	// stale pass is safe for the backfill path too: it is idempotent and
	// re-runs on the next converged pass.
	var metricsErr error
	if statusAuthoritative {
		metricsErr = r.recordCreationLatencyMetric(ctx, claim, originalClaimStatus, sandbox)
	}

	// Determine Result
	var result ctrl.Result
	if !claimExpired {
		if postExpiration {
			result = ctrl.Result{RequeueAfter: immediateRequeueDelay}
		} else if postTimeLeft > 0 {
			result = ctrl.Result{RequeueAfter: postTimeLeft}
		}
	}

	// Requeue if dependency is missing, but don't return error to avoid log spam
	if errors.Is(reconcileErr, ErrWarmPoolNotFound) || errors.Is(reconcileErr, ErrTemplateNotFound) {
		if errors.Is(reconcileErr, ErrWarmPoolNotFound) {
			logger.V(1).Info("SandboxWarmPool not found yet, will retry", "warmPool", claim.Spec.WarmPoolRef.Name, "error", reconcileErr)
		} else {
			logger.V(1).Info("SandboxTemplate of the warmpool not found yet, will retry", "warmPool", claim.Spec.WarmPoolRef.Name, "error", reconcileErr)
		}

		// The dependency watches normally trigger an immediate retry. Keep this
		// delayed requeue as a fallback for missed watch events or cache lag.
		requeueDelay := 1 * time.Minute
		if result.RequeueAfter > 0 && result.RequeueAfter < requeueDelay {
			requeueDelay = result.RequeueAfter
		}
		if metricsErr != nil {
			logger.V(1).Info("Sandboxclaim first-ready annotation patch failed; will retry on requeue", "error", metricsErr, "request", req.NamespacedName)
		}
		return ctrl.Result{RequeueAfter: requeueDelay}, nil
	}

	// Cache-lag AlreadyExists: bounded requeue with nil error to reset the
	// failure counter instead of engaging the exponential backoff (#1042).
	// The requeue delay itself grows with consecutive attempts for this claim
	// so a persistently lagging informer settles at a bounded flat rate
	// instead of re-issuing Create at cacheLagRequeueDelay forever (#1313).
	if errors.Is(reconcileErr, errSandboxAlreadyExists) {
		hitCacheLag = true
		attempts := r.cacheLagAttempts.Increment(req.NamespacedName, claim.UID)
		requeueDelay := cacheLagRequeueDelayFor(attempts)
		logger.V(4).Info("Sandbox already exists; requeueing to let cache converge", "claim", claim.Name, "error", reconcileErr, "attempt", attempts, "requeueAfter", requeueDelay)
		if result.RequeueAfter > 0 && result.RequeueAfter < requeueDelay {
			requeueDelay = result.RequeueAfter
		}
		return ctrl.Result{RequeueAfter: requeueDelay}, nil
	}

	// Suppress user configuration and validation errors to avoid crash loops
	if shouldSuppressError(reconcileErr) {
		logger.V(1).Info("Sandboxclaim suppressed error(s) encountered", "error", reconcileErr, "request", req.NamespacedName)
		// Still surface metricsErr so the annotation guard is retried; the
		// suppressed reconcileErr must not mask a failed first-ready stamp.
		if metricsErr != nil {
			return result, metricsErr
		}
		return result, nil
	}

	errs := errors.Join(reconcileErr, metricsErr)
	logger.V(4).Info("End of Reconcile loop SandboxClaim", "result", result, "error", errs, "request", req.NamespacedName)
	return result, errs
}

// initializeAnnotations initializes trace ID and observation time for active resources missing them.
//
// The persisted patch is built directly with rawpatch instead of the
// historical DeepCopy+client.MergeFrom pattern: MergeFrom serialized the
// entire claim twice and diffed the two documents just to emit this exact
// {"metadata":{"annotations":{...}}} body (building that full-object patch
// was measured at 15.8% of controller CPU in a 300-claim warm-adoption
// benchmark). rawpatch's tests pin byte-equivalence with MergeFrom for
// metadata-only set mutations, so nothing changes on the wire.
//
// When DisableObservabilityAnnotations is set the API write is skipped
// entirely, but the annotations are still stamped on the in-memory object so
// same-process consumers (startup-latency metrics, trace propagation to the
// Sandbox) keep working.
func (r *SandboxClaimReconciler) initializeAnnotations(ctx context.Context, claim *extensionsv1beta1.SandboxClaim) error {
	traceContext := r.Tracer.GetTraceContext(ctx)

	stamped := make(map[string]string, 2)
	if claim.Annotations[asmetrics.ObservabilityAnnotation] == "" {
		stamped[asmetrics.ObservabilityAnnotation] = r.getOrRecordObservedTime(claim).Format(time.RFC3339Nano)
	}
	if traceContext != "" && claim.Annotations[asmetrics.TraceContextAnnotation] == "" {
		stamped[asmetrics.TraceContextAnnotation] = traceContext
	}
	if len(stamped) == 0 {
		return nil
	}

	if claim.Annotations == nil {
		claim.Annotations = make(map[string]string, len(stamped))
	}
	maps.Copy(claim.Annotations, stamped)

	if r.DisableObservabilityAnnotations {
		return nil
	}

	patch, err := rawpatch.Annotations(stamped)
	if err != nil {
		return err
	}
	return r.Patch(ctx, claim, patch)
}

// checkExpiration calculates if the claim is expired and how much time is left.
func (r *SandboxClaimReconciler) checkExpiration(claim *extensionsv1beta1.SandboxClaim) (bool, time.Duration) {
	if claim.Spec.Lifecycle == nil {
		return false, 0
	}

	finishedCondition := lifecycle.FinishedCondition(claim.Status.Conditions, string(v1beta1.SandboxConditionFinished))
	return lifecycle.TimeLeft(time.Now(), claim.Spec.Lifecycle.ShutdownTime, claim.Spec.Lifecycle.TTLSecondsAfterFinished, finishedCondition)
}

// reconcileActive handles the creation and updates of running sandboxes.
func (r *SandboxClaimReconciler) reconcileActive(ctx context.Context, claim *extensionsv1beta1.SandboxClaim) (*v1beta1.Sandbox, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Reconciling active claim", "claim", claim.Name)

	// Upfront validation of additional metadata to skip unnecessary processing
	if err := r.validateAdditionalPodMetadata(&claim.Spec.AdditionalPodMetadata); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidMetadata, err)
	}

	// Fast path: try to find existing or adopt from warm pool before template lookup.
	sandbox, err := r.getOrCreateSandbox(ctx, claim, nil)
	logger.V(4).Info("getOrCreateSandbox result", "sandboxFound", sandbox != nil, "err", err, "claim", claim.Name)
	if err != nil {
		return nil, err
	}
	if sandbox != nil {
		logger.V(4).Info("Fast path: sandbox found or adopted, propagating metadata", "claim", claim.Name)
		template, templateErr := r.getTemplate(ctx, claim)
		if templateErr != nil {
			// Without the template, the controller can't tell template keys from claim keys,
			// so it can't check the No-Overrides rule or remove a key the claim dropped.
			if !podMetadataApplied(&claim.Spec.AdditionalPodMetadata, &sandbox.Spec.PodTemplate.ObjectMeta) {
				return sandbox, fmt.Errorf("failed to get template for metadata propagation: %w", templateErr)
			}
			logger.V(4).Info("Template lookup failed, but the Sandbox already carries the claim's pod metadata", "claim", claim.Name, "warmPool", claim.Spec.WarmPoolRef.Name, "error", templateErr)
		}

		if template != nil {
			patch := client.MergeFrom(sandbox.DeepCopy())
			// Check if metadata needs update
			var mergedMeta v1beta1.PodMetadata
			template.Spec.PodTemplate.ObjectMeta.DeepCopyInto(&mergedMeta)

			// Preserve system-injected labels
			if mergedMeta.Labels == nil {
				mergedMeta.Labels = make(map[string]string)
			}
			templateHash := SandboxTemplateRefHash(template.Name)
			mergedMeta.Labels[extensionsv1beta1.SandboxIDLabel] = string(claim.UID)
			mergedMeta.Labels[sandboxTemplateRefHash] = templateHash
			// Sync the created-by label to the Pod template. If the claim does not have it,
			// we remove it to ensure consistency with cold starts and prevent stale label values.
			if val, ok := claim.Labels[v1beta1.CreatedByLabel]; ok && val != "" {
				mergedMeta.Labels[v1beta1.CreatedByLabel] = val
			} else {
				delete(mergedMeta.Labels, v1beta1.CreatedByLabel)
			}

			if err := r.mergePodMetadata(&mergedMeta, &claim.Spec.AdditionalPodMetadata); err != nil {
				return sandbox, err
			}

			needsUpdate := !equality.Semantic.DeepEqual(&mergedMeta, &sandbox.Spec.PodTemplate.ObjectMeta)
			if sandbox.Labels[sandboxTemplateRefHash] != templateHash {
				if sandbox.Labels == nil {
					sandbox.Labels = make(map[string]string)
				}
				sandbox.Labels[sandboxTemplateRefHash] = templateHash
				needsUpdate = true
			}
			if val, ok := claim.Labels[v1beta1.CreatedByLabel]; ok && val != "" {
				if sandbox.Labels[v1beta1.CreatedByLabel] != val {
					if sandbox.Labels == nil {
						sandbox.Labels = make(map[string]string)
					}
					sandbox.Labels[v1beta1.CreatedByLabel] = val
					needsUpdate = true
				}
			} else {
				if _, exists := sandbox.Labels[v1beta1.CreatedByLabel]; exists {
					delete(sandbox.Labels, v1beta1.CreatedByLabel)
					needsUpdate = true
				}
			}

			if needsUpdate {
				logger.V(1).Info("Updating sandbox metadata to match claim", "claim", claim.Name, "sandbox", sandbox.Name)
				sandbox.Spec.PodTemplate.ObjectMeta = mergedMeta
				if updateErr := r.Patch(ctx, sandbox, patch); updateErr != nil {
					return sandbox, fmt.Errorf("failed to patch sandbox metadata for claim %q: %w", claim.Name, updateErr)
				}
			}
		}
		return sandbox, nil
	}

	// Cold path: no existing sandbox or warm pool candidate.
	// Need template to create from scratch.
	logger.V(1).Info("Cold path: no sandbox found, creating from template", "claim", claim.Name)

	// The cached claim can predate an adoption an earlier pass committed, and no
	// later pass removes a Sandbox created here. Confirm on a fresh read first.
	// A claim that forces a cold start never adopts, so it skips the read: its
	// only Sandbox is named after it and AlreadyExists catches a second create.
	// A failed read doesn't block the create and falls back to that same guard.
	if !claimForcesColdStart(claim) {
		fresh := &extensionsv1beta1.SandboxClaim{}
		err := r.authoritativeReader().Get(ctx, client.ObjectKeyFromObject(claim), fresh)
		switch {
		case k8errors.IsNotFound(err):
			logger.V(1).Info("Claim deleted before cold create; skipping", "claim", claim.Name)
			return nil, nil
		case err != nil:
			logger.V(1).Info("Fresh claim read before cold create failed; creating anyway", "claim", claim.Name, "error", err)
		case fresh.UID != claim.UID ||
			fresh.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation] != "":
			logger.V(1).Info("Cached claim is behind the API server; skipping cold create", "claim", claim.Name)
			return nil, fmt.Errorf("%w: claim %s is already assigned", errSandboxAlreadyExists, claim.Name)
		case fresh.Status.SandboxStatus.Name != "":
			// API claim still names a Sandbox. Confirm on the API server so a
			// cached 404 cannot orphan a live Sandbox under a different name.
			named := &v1beta1.Sandbox{}
			getErr := r.authoritativeReader().Get(ctx, client.ObjectKey{Namespace: fresh.Namespace, Name: fresh.Status.SandboxStatus.Name}, named)
			switch {
			case getErr == nil:
				if !metav1.IsControlledBy(named, claim) {
					return nil, fmt.Errorf("sandbox %q is not controlled by claim %q. Please use a different claim name or delete the sandbox manually", named.Name, claim.Name)
				}
				logger.V(1).Info("Fresh claim already bound, skipping cold create", "claim", claim.Name, "sandbox", named.Name)
				launchType := v1beta1.SandboxLaunchTypeCold
				if claim.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation] == named.Name ||
					claim.Labels[extensionsv1beta1.DeprecatedAssignedSandboxNameLabel] == named.Name ||
					named.Name != claim.Name {
					launchType = v1beta1.SandboxLaunchTypeWarm
				}
				if err := r.initializeSandboxLaunchTypeLabel(ctx, named, launchType); err != nil {
					return nil, fmt.Errorf("failed to initialize launch type label on sandbox %q: %w", named.Name, err)
				}
				return named, nil
			case k8errors.IsNotFound(getErr):
				logger.V(1).Info("Sandbox named by claim status is gone, proceeding with replacement create", "claim", claim.Name, "sandbox", fresh.Status.SandboxStatus.Name)
			default:
				// Existence unknown. Do not create. Restore the binding if this
				// pass already cleared it in memory.
				claim.Status.SandboxStatus = fresh.Status.SandboxStatus
				return nil, fmt.Errorf("failed to get sandbox %q named by claim status: %w", fresh.Status.SandboxStatus.Name, getErr)
			}
		}
	}

	template, templateErr := r.getTemplate(ctx, claim)
	if templateErr != nil {
		return nil, templateErr
	}

	return r.createSandbox(ctx, claim, template)
}

// reconcileExpired ensures the Sandbox is deleted for Retained claims.
func (r *SandboxClaimReconciler) reconcileExpired(ctx context.Context, claim *extensionsv1beta1.SandboxClaim) (*v1beta1.Sandbox, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Reconciling Expired claim", "claim", claim.Name)

	// Adoption persists the assignment before writing claim status.
	sandboxName := claim.Status.SandboxStatus.Name
	if sandboxName == "" {
		sandboxName = claim.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation]
	}
	if sandboxName == "" {
		sandboxName = claim.Labels[extensionsv1beta1.DeprecatedAssignedSandboxNameLabel]
	}
	if sandboxName == "" {
		sandboxName = claim.Name
	}

	sandbox := &v1beta1.Sandbox{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: sandboxName}, sandbox); err != nil {
		if k8errors.IsNotFound(err) {
			return nil, nil // Sandbox is gone, life is good.
		}
		return nil, err
	}

	// Verify ownership before delete action
	if !metav1.IsControlledBy(sandbox, claim) {
		logger.Info("Skipping deletion: Sandbox is not controlled by this claim", "sandbox", sandbox.Name, "claim", claim.Name)
		return nil, fmt.Errorf("%w: sandbox %q is not owned by claim %q", ErrSandboxNotOwned, sandbox.Name, claim.Name)
	}
	// Sandbox exists, delete it.
	if sandbox.DeletionTimestamp.IsZero() {
		logger.Info("Deleting Sandbox because Claim expired (Policy=Retain)", "sandbox", sandbox.Name, "claim", claim.Name)
		if err := r.Delete(ctx, sandbox); err != nil {
			return sandbox, fmt.Errorf("failed to delete expired sandbox: %w", err)
		}
	}
	return sandbox, nil
}

// updateStatus persists the computed claim status with an optimistically
// locked merge patch. The lock is on the object-wide resourceVersion, so a
// 409 here means the pass computed its status from a cache view that is
// stale relative to some committed write on the claim — most often an
// earlier write by this controller (the claim status has a single writer,
// serialized per key by the workqueue), but equally any concurrent writer
// touching the object (a user label edit, TTL tooling, a webhook-driven
// update). Either way the stale patch must not commit — it could transiently
// regress the persisted status (and re-record the Ready-latency histograms,
// #940) — so the conflict is dropped as benign: whichever write bumped the
// resourceVersion emitted its own claim watch event that re-enqueues the
// claim, and the next pass recomputes from the converged view.
//
// The first return value reports whether the pass's view of the status is
// authoritative (the patch was persisted, or no write was needed); it is
// false only on the dropped optimistic-lock conflict, in which case callers
// must not treat the computed status as having been observed (e.g. must not
// record Ready-transition metrics).
func (r *SandboxClaimReconciler) updateStatus(ctx context.Context, oldStatus *extensionsv1beta1.SandboxClaimStatus, claim *extensionsv1beta1.SandboxClaim) (bool, error) {
	logger := log.FromContext(ctx)

	slices.SortFunc(oldStatus.Conditions, func(a, b metav1.Condition) int {
		if a.Type < b.Type {
			return -1
		}
		return 1
	})
	slices.SortFunc(claim.Status.Conditions, func(a, b metav1.Condition) int {
		if a.Type < b.Type {
			return -1
		}
		return 1
	})

	if equality.Semantic.DeepEqual(oldStatus, &claim.Status) {
		return true, nil
	}

	oldClaim := claim.DeepCopy()
	oldClaim.Status = *oldStatus

	patch := client.MergeFromWithOptions(oldClaim, client.MergeFromWithOptimisticLock{})

	if err := r.Status().Patch(ctx, claim, patch); err != nil {
		if k8errors.IsNotFound(err) {
			// Claim was deleted mid-reconcile. Nothing to persist and no
			// later pass exists for this object, so treat the computed view
			// as authoritative (preserves the pre-existing behavior where
			// the pass continues without error).
			return true, nil
		}
		if k8errors.IsConflict(err) {
			// A 409 means the patch was computed from an informer cache view
			// that is stale relative to etcd (often behind our own earlier
			// metadata or status writes). Attempt an in-pass authoritative
			// retry on a fresh base to resolve the conflict immediately.
			authoritative, retryErr := r.retryStatusPatchOnFreshBase(ctx, oldStatus, claim, oldClaim.ResourceVersion)
			if k8errors.IsNotFound(retryErr) {
				return true, nil
			}
			if retryErr != nil {
				logger.Error(retryErr, "Failed to retry sandboxclaim status patch on fresh base")
				return false, retryErr
			}
			if authoritative {
				return true, nil
			}
			// Dropping the conflict with a nil error and no requeue relies
			// entirely on the conflicting write emitting a claim watch event
			// that re-enqueues this key. That holds because getTimingPredicate
			// returns true for every update; if the claim watch ever gains an
			// event-filtering predicate, this path must requeue explicitly.
			logger.V(4).Info("Dropping claim status patch computed from a stale cache view (optimistic-lock conflict); awaiting converged watch event",
				"name", claim.Name,
				"namespace", claim.Namespace,
				"staleResourceVersion", oldClaim.ResourceVersion)
			return false, nil
		}
		logger.Error(err, "Failed to patch sandboxclaim status")
		return false, err
	}

	logger.V(4).Info("Successfully patched sandboxclaim status",
		"name", claim.Name,
		"namespace", claim.Namespace,
		"observedGeneration", claim.Generation)
	return true, nil
}

// conditionsEqualIgnoringTransitionTime reports whether two sorted condition
// slices have identical elements except for LastTransitionTime.
func conditionsEqualIgnoringTransitionTime(a, b []metav1.Condition) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ca, cb := a[i], b[i]
		cb.LastTransitionTime = ca.LastTransitionTime
		if !equality.Semantic.DeepEqual(ca, cb) {
			return false
		}
	}
	return true
}

// isClaimStatusSatisfied reports whether current server status already satisfies
// desired status (or is ahead of a stale pre-Ready desired status).
// It avoids overwriting a committed status (e.g. Ready=True) with a stale pre-Ready view,
// while still permitting legitimate Ready=True -> Ready=False transitions (e.g. expiry).
func isClaimStatusSatisfied(oldStatus, current, desired *extensionsv1beta1.SandboxClaimStatus) bool {
	if desired.SandboxStatus.Name != "" && current.SandboxStatus.Name != "" && current.SandboxStatus.Name != desired.SandboxStatus.Name {
		return false
	}
	oldReady := meta.FindStatusCondition(oldStatus.Conditions, string(v1beta1.SandboxConditionReady))
	currentReady := meta.FindStatusCondition(current.Conditions, string(v1beta1.SandboxConditionReady))
	desiredReady := meta.FindStatusCondition(desired.Conditions, string(v1beta1.SandboxConditionReady))

	wasReady := oldReady != nil && oldReady.Status == metav1.ConditionTrue

	// If the server already reached Ready=True, do not regress it with a stale
	// pre-Ready view (where oldStatus had not yet observed Ready=True).
	// Legitimate Ready=True -> Ready=False transitions (e.g. expiry) have wasReady=true.
	if !wasReady && currentReady != nil && currentReady.Status == metav1.ConditionTrue {
		if desiredReady == nil || desiredReady.Status != metav1.ConditionTrue {
			return true
		}
	}

	return equality.Semantic.DeepEqual(current.SandboxStatus, desired.SandboxStatus) &&
		conditionsEqualIgnoringTransitionTime(current.Conditions, desired.Conditions)
}

// retryStatusPatchOnFreshBase retries an optimistically locked status patch
// on a fresh base fetched from the authoritative reader (APIReader).
func (r *SandboxClaimReconciler) retryStatusPatchOnFreshBase(
	ctx context.Context,
	oldStatus *extensionsv1beta1.SandboxClaimStatus,
	claim *extensionsv1beta1.SandboxClaim,
	staleResourceVersion string,
) (bool, error) {
	reader := r.authoritativeReader()
	key := client.ObjectKeyFromObject(claim)
	desiredStatus := claim.Status.DeepCopy()

	fresh := &extensionsv1beta1.SandboxClaim{}
	if err := reader.Get(ctx, key, fresh); err != nil {
		return false, err
	}
	if fresh.UID != claim.UID || fresh.Generation != claim.Generation {
		return false, nil
	}

	slices.SortFunc(fresh.Status.Conditions, func(a, b metav1.Condition) int {
		if a.Type < b.Type {
			return -1
		}
		return 1
	})

	// If the server already has a status that satisfies the desired status (e.g.
	// already Ready=True committed by an earlier pass), adopt the fresh object
	// and return false so callers do not re-record transition metrics.
	if isClaimStatusSatisfied(oldStatus, &fresh.Status, desiredStatus) {
		fresh.DeepCopyInto(claim)
		return false, nil
	}

	// If the authoritative reader does not have a newer ResourceVersion than
	// the one that just conflicted, attempting another patch is doomed to conflict.
	if fresh.ResourceVersion == staleResourceVersion {
		return false, nil
	}

	oldFresh := fresh.DeepCopy()
	fresh.Status.SandboxStatus = desiredStatus.SandboxStatus
	fresh.Status.Conditions = slices.DeleteFunc(fresh.Status.Conditions, func(c metav1.Condition) bool {
		return meta.FindStatusCondition(desiredStatus.Conditions, c.Type) == nil
	})
	for _, cond := range desiredStatus.Conditions {
		meta.SetStatusCondition(&fresh.Status.Conditions, cond)
	}
	slices.SortFunc(fresh.Status.Conditions, func(a, b metav1.Condition) int {
		if a.Type < b.Type {
			return -1
		}
		return 1
	})
	patch := client.MergeFromWithOptions(oldFresh, client.MergeFromWithOptimisticLock{})
	if err := r.Status().Patch(ctx, fresh, patch); err != nil {
		if k8errors.IsConflict(err) {
			return false, nil
		}
		return false, err
	}
	oldFresh.Status.DeepCopyInto(oldStatus)
	fresh.DeepCopyInto(claim)
	return true, nil
}

func (r *SandboxClaimReconciler) computeReadyCondition(claim *extensionsv1beta1.SandboxClaim, sandbox *v1beta1.Sandbox, err error, isClaimExpired bool) metav1.Condition {
	if err != nil {
		reason := v1beta1.SandboxReasonReconcilerError
		if errors.Is(err, ErrTemplateNotFound) {
			reason = "TemplateNotFound"
			msg := strings.TrimSuffix(err.Error(), ": "+ErrTemplateNotFound.Error())
			return metav1.Condition{
				Type:               string(v1beta1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				Reason:             reason,
				Message:            msg,
				ObservedGeneration: claim.Generation,
			}
		}
		if errors.Is(err, ErrWarmPoolNotFound) {
			reason = "WarmPoolNotFound"
			return metav1.Condition{
				Type:               string(v1beta1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				Reason:             reason,
				Message:            fmt.Sprintf("SandboxWarmPool %q not found", claim.Spec.WarmPoolRef.Name),
				ObservedGeneration: claim.Generation,
			}
		}
		if errors.Is(err, errAdoptionConflict) {
			// Expected contention, not a claim failure. Surface the per-case
			// detail, but trim any raw apiserver conflict tail — that belongs
			// in logs, not in kubectl describe output.
			msg := err.Error()
			var apiErr *k8errors.StatusError
			if errors.As(err, &apiErr) && strings.HasSuffix(msg, apiErr.Error()) {
				msg = strings.TrimSuffix(strings.TrimSuffix(msg, apiErr.Error()), ": ") + " (conflicting concurrent write)"
			}
			return metav1.Condition{
				Type:               string(v1beta1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				Reason:             "AdoptionConflict",
				Message:            fmt.Sprintf("%s; the next pass retries from a converged view", msg),
				ObservedGeneration: claim.Generation,
			}
		}
		if errors.Is(err, errSandboxAlreadyExists) {
			return metav1.Condition{
				Type:               string(v1beta1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				Reason:             "SandboxCreatePending",
				Message:            "Sandbox already created; waiting for cache to converge",
				ObservedGeneration: claim.Generation,
			}
		}
		if errors.Is(err, ErrInvalidMetadata) {
			reason = "InvalidMetadata"
			return metav1.Condition{
				Type:               string(v1beta1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				Reason:             reason,
				Message:            err.Error(),
				ObservedGeneration: claim.Generation,
			}
		}
		if errors.Is(err, ErrEnvVarsInjectionRejected) {
			reason = "EnvVarsInjectionRejected"
			return metav1.Condition{
				Type:               string(v1beta1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				Reason:             reason,
				Message:            err.Error(),
				ObservedGeneration: claim.Generation,
			}
		}
		if errors.Is(err, ErrSandboxNotOwned) {
			return metav1.Condition{
				Type:               string(v1beta1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				Reason:             extensionsv1beta1.ClaimExpiredReason,
				Message:            fmt.Sprintf("Claim expired. %v; deletion skipped.", err),
				ObservedGeneration: claim.Generation,
			}
		}
		if errors.Is(err, ErrVolumeClaimTemplatesDisallowed) ||
			errors.Is(err, ErrVolumeClaimTemplatesOverrideForbidden) ||
			errors.Is(err, ErrVolumeClaimTemplatesInvalid) {
			return metav1.Condition{
				Type:               string(v1beta1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				Reason:             "VolumeClaimTemplatesError",
				Message:            err.Error(),
				ObservedGeneration: claim.Generation,
			}
		}
		if isClaimExpired {
			// Fixed text: the error text can change per attempt, and each status write wakes the claim.
			return metav1.Condition{
				Type:               string(v1beta1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				Reason:             extensionsv1beta1.ClaimExpiredReason,
				Message:            "Claim expired. Sandbox cleanup failed; retrying.",
				ObservedGeneration: claim.Generation,
			}
		}
		return metav1.Condition{
			Type:               string(v1beta1.SandboxConditionReady),
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            "Error seen: " + err.Error(),
			ObservedGeneration: claim.Generation,
		}
	}

	if isClaimExpired {
		return metav1.Condition{
			Type:               string(v1beta1.SandboxConditionReady),
			Status:             metav1.ConditionFalse,
			Reason:             extensionsv1beta1.ClaimExpiredReason,
			Message:            "Claim expired. Sandbox cleanup initiated.",
			ObservedGeneration: claim.Generation,
		}
	}

	if sandbox == nil {
		// Only handle genuine missing sandbox here (expired case is handled above)
		return metav1.Condition{
			Type:               string(v1beta1.SandboxConditionReady),
			Status:             metav1.ConditionFalse,
			Reason:             "SandboxMissing",
			Message:            "Sandbox does not exist",
			ObservedGeneration: claim.Generation,
		}
	}

	// Check if Core Controller marked it as Expired
	if hasSandboxExpiredCondition(sandbox.Status.Conditions) {
		return metav1.Condition{
			Type:               string(v1beta1.SandboxConditionReady),
			Status:             metav1.ConditionFalse,
			Reason:             v1beta1.SandboxReasonExpired,
			Message:            "Underlying Sandbox resource has expired independently of the Claim.",
			ObservedGeneration: claim.Generation,
		}
	}

	// Forward the condition from Sandbox Status
	for _, condition := range sandbox.Status.Conditions {
		if condition.Type == string(v1beta1.SandboxConditionReady) {
			condition.ObservedGeneration = claim.Generation
			return condition
		}
	}

	return metav1.Condition{
		Type:               string(v1beta1.SandboxConditionReady),
		Status:             metav1.ConditionFalse,
		Reason:             "SandboxNotReady",
		Message:            "Sandbox is not ready",
		ObservedGeneration: claim.Generation,
	}
}

func (r *SandboxClaimReconciler) computeAndSetStatus(claim *extensionsv1beta1.SandboxClaim, sandbox *v1beta1.Sandbox, err error, isClaimExpired bool) {
	// Cache-lag retry is a benign look-again: if status already records a
	// sandbox Name, leave it and the conditions untouched instead of wiping them.
	if sandbox == nil && errors.Is(err, errSandboxAlreadyExists) && claim.Status.SandboxStatus.Name != "" {
		return
	}
	readyCondition := r.computeReadyCondition(claim, sandbox, err, isClaimExpired)
	meta.SetStatusCondition(&claim.Status.Conditions, readyCondition)
	r.syncFinishedCondition(claim, sandbox)

	if sandbox != nil {
		claim.Status.SandboxStatus.Name = sandbox.Name
		claim.Status.SandboxStatus.PodIPs = sandbox.Status.PodIPs
		claim.Status.SandboxStatus.ServiceFQDN = sandbox.Status.ServiceFQDN
	} else if err == nil || errors.Is(err, ErrSandboxNotOwned) {
		// Only clear bound sandbox identity when there is no error (sandbox legitimately deleted or unbound)
		// or when ownership verification fails. Never clear on transient lookup or patch errors, as wiping
		// status.sandbox.name forces a fallback to cold-start on the next reconcile retry.
		claim.Status.SandboxStatus.Name = ""
		claim.Status.SandboxStatus.PodIPs = nil
		claim.Status.SandboxStatus.ServiceFQDN = ""
	}
}

// syncFinishedCondition mirrors the Sandbox's Finished condition onto the claim,
// where Finished=True starts ttlSecondsAfterFinished.
func (r *SandboxClaimReconciler) syncFinishedCondition(claim *extensionsv1beta1.SandboxClaim, sandbox *v1beta1.Sandbox) {
	recorded := meta.FindStatusCondition(claim.Status.Conditions, string(v1beta1.SandboxConditionFinished))
	if sandbox != nil {
		if finishedCondition := meta.FindStatusCondition(sandbox.Status.Conditions, string(v1beta1.SandboxConditionFinished)); finishedCondition != nil {
			// Mirror a copy that reports the claim's own generation; the Sandbox's
			// generation would make the condition look stale after a claim-only spec change.
			condition := *finishedCondition
			condition.ObservedGeneration = claim.Generation
			meta.SetStatusCondition(&claim.Status.Conditions, condition)
			return
		}
		// A replacement Sandbox that hasn't finished resets a Finished mirrored
		// from the Sandbox before it.
		if recorded != nil {
			meta.SetStatusCondition(&claim.Status.Conditions, metav1.Condition{
				Type:               string(v1beta1.SandboxConditionFinished),
				Status:             metav1.ConditionFalse,
				ObservedGeneration: claim.Generation,
				Reason:             v1beta1.SandboxReasonNotFinished,
				Message:            "Sandbox has not finished",
			})
		}
		return
	}

	// Without a Sandbox value to copy, as on a reconcile error or after expiry,
	// keep the recorded Finished. Neither changes whether the workload finished,
	// so ttlSecondsAfterFinished keeps running.
	if recorded != nil {
		recorded.ObservedGeneration = claim.Generation
	}
}

// ensureClaimIdentityLabels sets SandboxIDLabel (= claim.UID) on the given label map,
// initializing it if nil. Used on both Sandbox.metadata.labels and
// Sandbox.spec.podTemplate.ObjectMeta.Labels so the platform informer can resolve
// sandbox→claim identity from top-level Sandbox events (KEP-0174 only propagates to
// pod template labels, not top-level Sandbox labels).
func ensureClaimIdentityLabels(labels map[string]string, claim *extensionsv1beta1.SandboxClaim) map[string]string {
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[extensionsv1beta1.SandboxIDLabel] = string(claim.UID)
	// Propagate created-by label from the claim if present. If absent, explicitly
	// delete it to synchronize removal or prevent stale propagation from warm sandboxes.
	if val, ok := claim.Labels[v1beta1.CreatedByLabel]; ok && val != "" {
		labels[v1beta1.CreatedByLabel] = val
	} else {
		delete(labels, v1beta1.CreatedByLabel)
	}
	return labels
}

func (r *SandboxClaimReconciler) getCandidate(ctx context.Context, claim *extensionsv1beta1.SandboxClaim) (*v1beta1.Sandbox, queue.SandboxKey, int, error) {
	logger := log.FromContext(ctx)

	namespacedWarmPoolName := queue.GetNamespacedWarmPoolName(claim.Namespace, claim.Spec.WarmPoolRef.Name)

	var skipped []queue.SandboxKey
	var fallbackSandbox *v1beta1.Sandbox
	var fallbackKey queue.SandboxKey
	var adoptingFallback bool
	var pendingNetworkCandidates int

	// Lazily resolve, at most once, the warm pool's update strategy and, when
	// needed (Recreate or RollingUpdate), the blueprint hash a current sandbox
	// carries.
	// - Under Recreate, the pool must only serve sandboxes reflecting the
	//   current template; stale candidates are rejected and lookup errors block
	//   adoption to avoid handing out a stale version (issue #764).
	// - Under RollingUpdate, claims still adopt Ready stale candidates rather
	//   than cold-starting, but prefer available fresh candidates (Ready and
	//   elapsed spec.minReadySeconds) ahead of Ready stale stock using
	//   queue.SandboxKey metadata in pickSmart. If template resolution fails
	//   transiently, RollingUpdate falls back to adopting any Ready candidate
	//   so warm availability is preserved.
	// - Under OnReplenish, stale sandboxes are adopted as-is and we never pay
	//   the SandboxTemplate lookup.
	var expectedRefHash string
	var expectedBlueprintHash string
	var expectedTemplate *extensionsv1beta1.SandboxTemplate
	var poolStrategy extensionsv1beta1.SandboxWarmPoolUpdateStrategyType
	var poolMinReadyDuration time.Duration
	var strategyResolveErr error
	var strategyResolved bool
	resolveStrategy := func() (extensionsv1beta1.SandboxWarmPoolUpdateStrategyType, string, string, *extensionsv1beta1.SandboxTemplate, time.Duration, error) {
		if !strategyResolved {
			strategyResolved = true
			warmPool, err := r.getWarmPool(ctx, claim)
			if err != nil {
				strategyResolveErr = err
			} else {
				poolStrategy = resolveUpdateStrategy(warmPool)
				poolMinReadyDuration = minReadyDurationForPool(warmPool)
				expectedRefHash = SandboxTemplateRefHash(warmPool.Spec.TemplateRef.Name)
				if poolStrategy == extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType ||
					poolStrategy == extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType {
					template, err := r.getTemplateForWarmPool(ctx, claim.Namespace, warmPool)
					if err != nil {
						if poolStrategy == extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType {
							strategyResolveErr = err
						} else {
							logger.V(1).Info("Unable to resolve template for RollingUpdate fresh preference; falling back to any ready member",
								"warmPool", claim.Spec.WarmPoolRef.Name, "error", err.Error())
						}
					} else {
						expectedTemplate = template
						var hash string
						var hashErr error
						if poolStrategy == extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType {
							hash, hashErr = computeTemplateSemanticBlueprintHash(template)
						} else {
							hash, hashErr = computeSandboxBlueprintHash(template)
						}
						if hashErr != nil {
							if poolStrategy == extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType {
								strategyResolveErr = hashErr
							} else {
								logger.V(1).Info("Unable to hash template for RollingUpdate fresh preference; falling back to any ready member",
									"warmPool", claim.Spec.WarmPoolRef.Name, "error", hashErr.Error())
							}
						} else {
							expectedBlueprintHash = hash
						}
					}
				}
			}
		}
		return poolStrategy, expectedRefHash, expectedBlueprintHash, expectedTemplate, poolMinReadyDuration, strategyResolveErr
	}

	// Instantly returns unused keys the moment we find a valid/ready candidate!
	defer func() {
		for _, key := range skipped {
			r.WarmSandboxQueue.Add(namespacedWarmPoolName, key)
		}
		// If we parked a fallback sandbox but never ended up adopting it (due to error or adopting a ready one), requeue it.
		if fallbackSandbox != nil && !adoptingFallback {
			r.WarmSandboxQueue.Add(namespacedWarmPoolName, fallbackKey)
		}
	}()

	// pickByNodeSpread selects a candidate from keys using NodeSpread (preferring
	// scheduled nodes with the most remaining warm sandboxes) and FIFO tie-breaking.
	pickByNodeSpread := func(keys []queue.SandboxKey) (queue.SandboxKey, bool) {
		if len(keys) == 0 {
			return queue.SandboxKey{}, false
		}
		if len(keys) == 1 {
			return keys[0], true
		}

		var scheduledKeys []queue.SandboxKey
		var unscheduledKeys []queue.SandboxKey
		for _, key := range keys {
			if key.NodeName != "" {
				scheduledKeys = append(scheduledKeys, key)
			} else {
				unscheduledKeys = append(unscheduledKeys, key)
			}
		}

		if len(scheduledKeys) > 0 {
			nodeCounts := make(map[string]int)
			for _, key := range scheduledKeys {
				nodeCounts[key.NodeName]++
			}

			maxCount := 0
			for _, count := range nodeCounts {
				if count > maxCount {
					maxCount = count
				}
			}

			var bestCandidates []queue.SandboxKey
			for _, key := range scheduledKeys {
				if nodeCounts[key.NodeName] == maxCount {
					bestCandidates = append(bestCandidates, key)
				}
			}

			// Ties (equal counts) are resolved using oldest first (first in the slice)
			return bestCandidates[0], true
		}

		// Fall back to oldest first (FIFO) for unscheduled keys
		return unscheduledKeys[0], true
	}

	// uncachedSamples collects at most one representative SandboxKey per
	// uncached non-current TemplateHash so we evaluate compareSandboxBlueprint
	// outside the queue lock at most once per unique blueprint hash.
	// localVerdicts also holds verdicts evaluated in this call so termination
	// never depends on the cache cap.
	var uncachedSamples map[string]queue.SandboxKey
	localVerdicts := make(map[string]bool)

	// Strategy helper to pick candidate using fresh-first tiering (for RollingUpdate),
	// in-memory NodeSpread, and FIFO tie-breaking.
	pickSmart := func(keys []queue.SandboxKey) (queue.SandboxKey, bool) {
		if len(keys) == 0 {
			return queue.SandboxKey{}, false
		}
		if len(keys) == 1 {
			return keys[0], true
		}

		strategy, refHash, hash, tmpl, minReadyDuration, _ := resolveStrategy()
		if strategy == extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType && hash != "" {
			now := time.Now()
			var availableFresh, availableStale, stabilizingFresh, unreadyFresh, unreadyStale []queue.SandboxKey
			var pendingSamples map[string]queue.SandboxKey
			for _, key := range keys {
				isFresh := false
				if key.TemplateRefHash == refHash {
					if key.TemplateHash == hash {
						isFresh = true
					} else if key.TemplateHash != "" && tmpl != nil {
						if localFresh, seenLocal := localVerdicts[key.TemplateHash]; seenLocal {
							isFresh = localFresh
						} else if cachedFresh, cached := r.templateFreshness.lookup(tmpl, key.TemplateHash); cached {
							isFresh = cachedFresh
						} else {
							if pendingSamples == nil {
								pendingSamples = make(map[string]queue.SandboxKey)
							}
							if _, seen := pendingSamples[key.TemplateHash]; !seen {
								pendingSamples[key.TemplateHash] = key
							}
						}
					}
				}
				switch {
				case key.Ready && isFresh:
					if minReadyDuration <= 0 || key.ReadySince.IsZero() || now.Sub(key.ReadySince) >= minReadyDuration {
						availableFresh = append(availableFresh, key)
					} else {
						stabilizingFresh = append(stabilizingFresh, key)
					}
				case key.Ready:
					availableStale = append(availableStale, key)
				case isFresh:
					unreadyFresh = append(unreadyFresh, key)
				default:
					unreadyStale = append(unreadyStale, key)
				}
			}
			// If no already-known Available+Fresh member exists and we saw
			// non-current hashes under the matching templateRef not yet
			// semantically vetted for this template revision, pause popping so
			// we can evaluate them outside the queue lock once.
			if len(availableFresh) == 0 && len(pendingSamples) > 0 {
				uncachedSamples = pendingSamples
				return queue.SandboxKey{}, false
			}
			for _, tier := range [][]queue.SandboxKey{availableFresh, availableStale, stabilizingFresh, unreadyFresh, unreadyStale} {
				if len(tier) > 0 {
					return pickByNodeSpread(tier)
				}
			}
		}

		return pickByNodeSpread(keys)
	}

	retriedSamples := make(map[string]bool)
	for {
		uncachedSamples = nil
		adoptedKey, ok := r.WarmSandboxQueue.GetWithStrategy(namespacedWarmPoolName, pickSmart)
		if !ok {
			if len(uncachedSamples) > 0 {
				_, _, _, tmpl, _, _ := resolveStrategy()
				for sampleHash, sampleKey := range uncachedSamples {
					sample := &v1beta1.Sandbox{}
					if err := r.Get(ctx, client.ObjectKey{Namespace: sampleKey.Namespace, Name: sampleKey.Name}, sample); err != nil {
						if k8errors.IsNotFound(err) {
							r.WarmSandboxQueue.RemoveItem(namespacedWarmPoolName, sampleKey)
						} else {
							localVerdicts[sampleHash] = false
						}
						continue
					}
					if isAdoptable(sample) != nil || getWarmPoolName(sample) != claim.Spec.WarmPoolRef.Name {
						r.WarmSandboxQueue.RemoveItem(namespacedWarmPoolName, sampleKey)
						continue
					}
					fetchedHash := sandboxQueueTemplateHash(sample)
					if fetchedHash != sampleHash {
						// Representative's blueprint changed between queue enqueue
						// and Get; never cache its verdict under the old sampleHash.
						refreshed := sandboxKeyFromSandbox(sample)
						if refreshed.NodeName == "" && sampleKey.NodeName != "" {
							refreshed.NodeName = sampleKey.NodeName
						}
						// Guard against stale-cache Get (older RV than queue entry)
						// or repeated mismatch on the same sample causing a loop.
						if fetchedHash == "" || refreshed.ResourceVersion < sampleKey.ResourceVersion || retriedSamples[sampleKey.Name] {
							localVerdicts[sampleHash] = false
							continue
						}
						retriedSamples[sampleKey.Name] = true
						r.WarmSandboxQueue.Add(namespacedWarmPoolName, refreshed)
						continue
					}
					fresh := compareSandboxBlueprint(tmpl, &sample.Spec.SandboxBlueprint)
					localVerdicts[fetchedHash] = fresh
					r.templateFreshness.store(tmpl, fetchedHash, fresh)
				}
				continue
			}
			// No more candidates in our namespace. If we found an unready fallback sandbox, return it.
			if fallbackSandbox != nil {
				adoptingFallback = true
				return fallbackSandbox, fallbackKey, pendingNetworkCandidates, nil
			}
			return nil, queue.SandboxKey{}, pendingNetworkCandidates, nil
		}

		adopted := &v1beta1.Sandbox{}
		err := r.Get(ctx, client.ObjectKey{Namespace: adoptedKey.Namespace, Name: adoptedKey.Name}, adopted)
		if err != nil {
			if k8errors.IsNotFound(err) {
				// Ghost Pod detected: It was deleted from the cluster but was still in our queue.
				// Ignore it and instantly pop the next one.
				continue
			}
			// For real errors, put the key back in line and error out
			r.WarmSandboxQueue.Add(namespacedWarmPoolName, adoptedKey)
			return nil, queue.SandboxKey{}, pendingNetworkCandidates, err
		}

		if err := verifySandboxCandidate(adopted, claim); err != nil {
			logger.V(1).Info("sandbox candidate can't be adopted", "sandbox", adopted.Name, "warmPool", claim.Spec.WarmPoolRef.Name, "reason", err.Error())
			// If it is a good sandbox in the wrong namespace, put it back.
			// (Though pickSmart makes this impossible, we keep it for safety).
			if errors.Is(err, ErrCrossNamespaceAdoption) {
				skipped = append(skipped, adoptedKey)
			}
			continue
		}

		// Enforce blueprint version consistency only under the Recreate strategy (issue #764).
		strategy, _, expectedHash, expectedTemplate, _, err := resolveStrategy()
		if err != nil {
			// We cannot determine the pool's strategy or compute the expected hash. This is likely
			// a transient lookup error and the candidate may well be fresh, so requeue it rather
			// than draining it from the pool; but do not adopt it here, since under a possibly
			// Recreate pool adopting an unverified pod risks handing out a stale version. The claim
			// retries or cold starts instead. A candidate whose backing Pod has not been observed
			// yet (no cached PodIPs) is also a pending-network candidate, so count it the same way
			// the observation check below does to keep the caller's retry accounting consistent.
			logger.V(1).Info("Requeuing candidate: unable to resolve warm pool update strategy", "sandbox", adopted.Name, "warmPool", claim.Spec.WarmPoolRef.Name, "error", err.Error())
			if len(adopted.Status.PodIPs) == 0 {
				pendingNetworkCandidates++
			}
			skipped = append(skipped, adoptedKey)
			continue
		}
		if strategy == extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType {
			refreshed := sandboxKeyFromSandbox(adopted)
			if refreshed.NodeName == "" {
				refreshed.NodeName = adoptedKey.NodeName
			}
			adoptedKey = refreshed
		}

		// Under Recreate, mirror the pool controller's isSandboxStale semantics: a hash-label match
		// means fresh, but a missing/mismatched hash label falls back to the same semantic blueprint
		// comparison rather than being treated as stale outright. Only drop the candidate when the
		// blueprint also differs semantically. Dropping without requeue is safe there because such a
		// candidate is genuinely stale, so the pool controller is deleting it and will enqueue a
		// fresh replacement via the Sandbox watch. Conversely, a semantically-identical candidate is
		// kept by the pool, so we must adopt it here instead of cold-starting against a "full" pool.
		if strategy == extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType &&
			adopted.Labels[v1beta1.SandboxTemplateHashLabel] != expectedHash &&
			!compareSandboxBlueprint(expectedTemplate, &adopted.Spec.SandboxBlueprint) {
			logger.V(1).Info("Skipping stale candidate under Recreate strategy", "sandbox", adopted.Name, "warmPool", claim.Spec.WarmPoolRef.Name)
			continue
		}

		// Missing cached PodIPs means the controller has not observed a networked
		// backing Pod for this candidate. Non-empty cached PodIPs narrow but cannot
		// eliminate every concurrent Pod-deletion race. Keep pending candidates in
		// the queue for a bounded claim-side retry. Normalize NodeName from the
		// latest Sandbox status so a stale key does not erase placement information.
		if len(adopted.Status.PodIPs) == 0 {
			if adopted.Status.NodeName != "" {
				adoptedKey.NodeName = adopted.Status.NodeName
			}
			pendingNetworkCandidates++
			skipped = append(skipped, adoptedKey)
			continue
		}

		// Candidate is valid! Now check if it is Ready
		if isSandboxReady(adopted) {
			// Found a Ready sandbox! Adopt it immediately.
			return adopted, adoptedKey, pendingNetworkCandidates, nil
		}

		// Sandbox is valid but NOT Ready.
		// Keep the first unready sandbox we found as fallback.
		if fallbackSandbox == nil {
			fallbackSandbox = adopted
			fallbackKey = adoptedKey
		} else {
			// Push subsequent unready sandboxes to skipped so they go back to the queue
			skipped = append(skipped, adoptedKey)
		}
	}
}

func (r *SandboxClaimReconciler) adoptSandboxFromCandidates(ctx context.Context, claim *extensionsv1beta1.SandboxClaim) (*v1beta1.Sandbox, int, error) {
	logger := log.FromContext(ctx)
	namespacedWarmPoolNameForQueue := queue.GetNamespacedWarmPoolName(claim.Namespace, claim.Spec.WarmPoolRef.Name)

	// Keep trying until we successfully adopt a sandbox, or run out of candidates
	for range 3 {
		adopted, adoptedKey, pendingNetworkCandidates, err := r.getCandidate(ctx, claim)
		if err != nil {
			return nil, 0, err
		}
		if adopted == nil {
			if pendingNetworkCandidates > 0 {
				logger.V(4).Info("No network-ready warm sandbox after checking candidates", "claim", claim.Name, "pendingCandidates", pendingNetworkCandidates)
				return nil, pendingNetworkCandidates, nil
			}
			logger.V(4).Info("No warm sandbox candidates available", "claim", claim.Name)
			return nil, 0, nil // Warm pool is truly empty, fall completely to cold start
		}

		// Wrap the API logic in a closure
		success, err := func() (bool, error) {
			poolName := getWarmPoolName(adopted)

			logger.V(4).Info("Attempting sandbox adoption", "sandbox candidate", adopted.Name, "warm pool", poolName, "claim", claim.Name)

			if err := r.validateAdoptionMetadata(ctx, claim, adopted); err != nil {
				r.WarmSandboxQueue.Add(namespacedWarmPoolNameForQueue, adoptedKey)
				return false, err
			}

			// Update claim to record adoption (optimistic lock)
			if claim.Annotations == nil {
				claim.Annotations = make(map[string]string)
			}
			claim.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation] = adopted.Name
			if err := r.Update(ctx, claim); err != nil {
				if !k8errors.IsConflict(err) {
					r.WarmSandboxQueue.Add(namespacedWarmPoolNameForQueue, adoptedKey)
					logger.Error(err, "Failed to update claim for adoption", "claim", claim.Name, "sandbox", adopted.Name)
					return false, err
				}
				// 409: the cached base was stale (typically behind a write this
				// controller committed itself, e.g. the observability annotation
				// patch). Retry in-pass against a fresh read instead of failing
				// the pass — this resolves in single-digit milliseconds and
				// keeps the popped candidate from being burned on a doomed pass.
				if retryErr := r.retryAdoptionAnnotation(ctx, claim, adopted); retryErr != nil {
					r.WarmSandboxQueue.Add(namespacedWarmPoolNameForQueue, adoptedKey)
					if k8errors.IsConflict(retryErr) {
						// Retries exhausted on persistent contention: surface it
						// with the benign AdoptionConflict condition reason and
						// let the per-item failure backoff pace further retries.
						return false, fmt.Errorf("%w: claim %s: %w", errAdoptionConflict, claim.Name, retryErr)
					}
					return false, retryErr
				}
			}

			// Call helper to complete adoption (patch sandbox)
			if err := r.completeAdoption(ctx, claim, adopted); err != nil {
				if !k8errors.IsNotFound(err) && !k8errors.IsConflict(err) {
					r.WarmSandboxQueue.Add(namespacedWarmPoolNameForQueue, adoptedKey)
					logger.Error(err, "Failed to complete adoption for candidate sandbox", "sandbox candidate", adopted.Name, "claim", claim.Name)
					return false, err
				}
				// A 404/409 only proves the cached candidate view is stale.
				// The annotation is already committed: never move on to
				// another candidate; resolve THIS assignment authoritatively.
				resolved, resolveErr := r.resolveAdoptionCompletion(ctx, claim, adopted.Name)
				if resolveErr != nil {
					// Terminal for this pass; the workqueue rate limiter paces
					// the retry. The candidate key is deliberately not re-queued.
					return false, resolveErr
				}
				resolved.DeepCopyInto(adopted)
			}

			logger.Info("Successfully adopted sandbox from warm pool", "sandbox", adopted.Name, "claim", claim.Name)

			if r.Recorder != nil {
				r.Recorder.Eventf(claim, nil, corev1.EventTypeNormal, "SandboxAdopted", "Adoption", "Adopted warm pool Sandbox %q", adopted.Name)
			}

			podCondition := "not_ready"
			if isSandboxReady(adopted) {
				podCondition = "ready"
			}
			templateName := r.resolveTemplateName(adopted)
			asmetrics.RecordSandboxClaimCreation(claim.Namespace, templateName, asmetrics.LaunchTypeWarm, poolName, podCondition, claim.Labels[v1beta1.CreatedByLabel])

			return true, nil
		}()

		if err != nil {
			return nil, 0, err
		}

		if success {
			return adopted, 0, nil
		}
	}

	logger.Info("Failed to adopt sandbox after max retries", "claim", claim.Name)
	return nil, 0, nil
}

// validateAdoptionMetadata checks the merge before recording an assignment.
// Use the current template, since a warm candidate may predate a template edit.
func (r *SandboxClaimReconciler) validateAdoptionMetadata(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, candidate *v1beta1.Sandbox) error {
	additional := &claim.Spec.AdditionalPodMetadata
	if len(additional.Labels) == 0 && len(additional.Annotations) == 0 {
		return nil
	}

	template, err := r.getTemplate(ctx, claim)
	if err != nil {
		// completeAdoption handles the fallback when the template is unavailable.
		return nil
	}

	meta := &template.Spec.PodTemplate.ObjectMeta
	meta.Labels = ensureClaimIdentityLabels(meta.Labels, claim)
	hash := candidate.Labels[sandboxTemplateRefHash]
	if hash == "" {
		hash = SandboxTemplateRefHash(template.Name)
	}
	meta.Labels[sandboxTemplateRefHash] = hash
	if err := r.mergePodMetadata(meta, additional); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidMetadata, err)
	}
	return nil
}

func (r *SandboxClaimReconciler) completeAdoption(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, adopted *v1beta1.Sandbox) error {
	// Take a snapshot of the sandbox BEFORE we mutate it to generate a clean JSON Patch.
	originalAdopted := adopted.DeepCopy()

	templateHash := adopted.Labels[sandboxTemplateRefHash]
	retainedWithoutTemplate := false

	// Remove warm pool labels so the sandbox no longer appears in warm pool queries
	delete(adopted.Labels, warmPoolSandboxLabel)
	delete(adopted.Labels, v1beta1.DeprecatedSandboxPodTemplateHashLabel)
	delete(adopted.Labels, v1beta1.SandboxTemplateHashLabel)
	if adopted.Labels == nil {
		adopted.Labels = make(map[string]string)
	}
	adopted.Labels[v1beta1.SandboxLaunchTypeLabel] = v1beta1.SandboxLaunchTypeWarm
	// Remove the warm pool's default eviction annotation so the adopted sandbox
	// is protected from autoscaler scale-downs now that it hosts active state.
	// Custom template-specified overrides (e.g. "false") are explicitly kept.
	if adopted.Spec.PodTemplate.ObjectMeta.Annotations != nil && adopted.Spec.PodTemplate.ObjectMeta.Annotations[autoscalerSafeToEvictAnnotation] == "true" {
		delete(adopted.Spec.PodTemplate.ObjectMeta.Annotations, autoscalerSafeToEvictAnnotation)
	}

	// Transfer ownership from SandboxWarmPool to SandboxClaim
	adopted.OwnerReferences = nil
	if err := controllerutil.SetControllerReference(claim, adopted, r.Scheme); err != nil {
		return fmt.Errorf("failed to set controller reference on adopted sandbox: %w", err)
	}

	// Propagate trace context from claim
	if adopted.Annotations == nil {
		adopted.Annotations = make(map[string]string)
	}
	if traceContext, ok := r.claimTraceContext(ctx, claim); ok {
		adopted.Annotations[asmetrics.TraceContextAnnotation] = traceContext
	}

	// Propagate claim identity labels for discovery and NetworkPolicy targeting.
	adopted.Labels = ensureClaimIdentityLabels(adopted.Labels, claim)
	adopted.Spec.PodTemplate.ObjectMeta.Labels = ensureClaimIdentityLabels(adopted.Spec.PodTemplate.ObjectMeta.Labels, claim)

	// Resolve the template hash and metadata used by reconcileActive.
	template, templateErr := r.getTemplate(ctx, claim)
	if templateHash == "" && template != nil {
		templateHash = SandboxTemplateRefHash(template.Name)
	} else if templateHash == "" && templateErr != nil {
		log.FromContext(ctx).V(1).Info("Unable to set template ref hash label during adoption because template lookup failed", "sandbox", adopted.Name, "claim", claim.Name, "error", templateErr.Error())
	}

	// Keep the template ref hash on the adopted sandbox's top-level labels so
	// discovery by template hash keeps working after adoption.
	if templateHash != "" {
		adopted.Labels[sandboxTemplateRefHash] = templateHash
	}

	if templateErr == nil && template != nil {
		var mergedMeta v1beta1.PodMetadata
		template.Spec.PodTemplate.ObjectMeta.DeepCopyInto(&mergedMeta)

		if mergedMeta.Labels == nil {
			mergedMeta.Labels = make(map[string]string)
		}
		mergedMeta.Labels[extensionsv1beta1.SandboxIDLabel] = string(claim.UID)
		if templateHash != "" {
			mergedMeta.Labels[sandboxTemplateRefHash] = templateHash
		}
		// Propagate created-by label to the Pod template during adoption. If absent,
		// explicitly delete it to ensure it is not kept from the pre-warmed sandbox.
		if val, ok := claim.Labels[v1beta1.CreatedByLabel]; ok && val != "" {
			mergedMeta.Labels[v1beta1.CreatedByLabel] = val
		} else {
			delete(mergedMeta.Labels, v1beta1.CreatedByLabel)
		}

		if err := r.mergePodMetadata(&mergedMeta, &claim.Spec.AdditionalPodMetadata); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidMetadata, err)
		}

		// Force an exact match
		adopted.Spec.PodTemplate.ObjectMeta = mergedMeta

		// A pool member carries no PVC retention policy. Apply the template's
		// at handover, before the Sandbox holds a user's data.
		adopted.Spec.PersistentVolumeClaimRetentionPolicy = template.Spec.PersistentVolumeClaimRetentionPolicy.DeepCopy()
	} else {
		// Fallback (just in case template is somehow missing)
		if templateHash != "" {
			adopted.Spec.PodTemplate.ObjectMeta.Labels[sandboxTemplateRefHash] = templateHash
		}

		if err := r.mergePodMetadata(&adopted.Spec.PodTemplate.ObjectMeta, &claim.Spec.AdditionalPodMetadata); err != nil {
			// Retry the lookup before declaring the claim's metadata invalid.
			return templateErr
		}

		// Without the template, the policy it would apply is unknown, so
		// fall back to Retain, which never loses data.
		retainedWithoutTemplate = adopted.Spec.PersistentVolumeClaimRetentionPolicy.EffectiveWhenDeleted() != v1beta1.PersistentVolumeClaimRetentionPolicyRetain
		adopted.Spec.PersistentVolumeClaimRetentionPolicy = &v1beta1.PersistentVolumeClaimRetentionPolicy{
			WhenDeleted: v1beta1.PersistentVolumeClaimRetentionPolicyRetain,
		}
	}

	// Optimistic lock: a transfer computed from a stale base is rejected
	// instead of silently re-transferring an already-adopted sandbox; 409s
	// are resolved authoritatively by resolveAdoptionCompletion.
	if err := r.Patch(ctx, adopted, client.MergeFromWithOptions(originalAdopted, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	if retainedWithoutTemplate {
		const note = "SandboxTemplate could not be read at handover; the Sandbox's PVCs are retained when it is deleted and must be cleaned up"
		log.FromContext(ctx).Info(note, "claim", claim.Name, "sandbox", adopted.Name, "error", templateErr)
		if r.Recorder != nil {
			r.Recorder.Eventf(claim, adopted, corev1.EventTypeWarning, "PVCsRetainedWithoutTemplate", "Adoption", note)
		}
	}

	return nil
}

// authoritativeReader returns the reader used to resolve write conflicts
// against the API server directly (APIReader), falling back to the
// cache-backed client when none is configured (tests).
func (r *SandboxClaimReconciler) authoritativeReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// updateClaimOnFreshBase applies a guarded mutation to the claim in the
// shared fetch-fresh/guard/mutate/copy-back shape: inside a
// retry.RetryOnConflict loop, re-read the claim from the authoritative reader
// (the informer cache is stale by definition when the caller conflicted), let
// mutate inspect and modify the fresh object, persist it when mutate asks for
// a write, and copy the server-accepted object back into claim so the rest of
// the pass operates on the accepted base.
//
// mutate returns (false, nil) to skip the write; the fresh base is still
// copied back. Any error from the fresh read or from mutate aborts the
// attempt with claim left untouched (RetryOnConflict re-runs the closure on
// conflict errors only).
func (r *SandboxClaimReconciler) updateClaimOnFreshBase(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, mutate func(fresh *extensionsv1beta1.SandboxClaim) (bool, error)) error {
	reader := r.authoritativeReader()
	key := client.ObjectKeyFromObject(claim)
	attempt := func() error {
		fresh := &extensionsv1beta1.SandboxClaim{}
		if err := reader.Get(ctx, key, fresh); err != nil {
			return err
		}
		write, err := mutate(fresh)
		if err != nil {
			return err
		}
		if write {
			if err := r.Update(ctx, fresh); err != nil {
				return err
			}
		}
		fresh.DeepCopyInto(claim)
		return nil
	}
	return retryOnConflictKeepingAttemptErr(attempt)
}

// retryOnConflictKeepingAttemptErr runs fn under RetryOnConflict but keeps the
// last attempt's own error authoritative: client-go maps an interrupted
// attempt (an error wrapping context.Canceled/DeadlineExceeded) to the last
// conflict — nil when the first attempt is interrupted — which would report a
// canceled write as success, or mask a cancellation that followed an earlier
// conflict as contention.
func retryOnConflictKeepingAttemptErr(fn func() error) error {
	var attemptErr error
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		attemptErr = fn()
		return attemptErr
	})
	if errors.Is(attemptErr, context.Canceled) || errors.Is(attemptErr, context.DeadlineExceeded) || (err == nil && attemptErr != nil) {
		return attemptErr
	}
	return err
}

// retryAdoptionAnnotation retries the optimistically locked claim update that
// records an adoption after a 409: verify on a fresh base that no other
// sandbox has been assigned in the meantime, then re-apply the assignment. On
// success the fresh, annotated object is copied back into claim so the rest
// of the adoption pass (sandbox patch, status finalization) operates on the
// object the server accepted.
func (r *SandboxClaimReconciler) retryAdoptionAnnotation(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, candidate *v1beta1.Sandbox) error {
	sandboxName := candidate.Name
	return r.updateClaimOnFreshBase(ctx, claim, func(fresh *extensionsv1beta1.SandboxClaim) (bool, error) {
		if fresh.UID != claim.UID {
			return false, fmt.Errorf("%w: claim %s was deleted and recreated during adoption", errAdoptionConflict, claim.Name)
		}
		if assigned := fresh.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation]; assigned != "" && assigned != sandboxName {
			// A different sandbox is already recorded on the authoritative
			// object; do not overwrite it. The annotation-recovery path of the
			// next pass completes that adoption instead.
			return false, fmt.Errorf("%w: claim %s already assigned sandbox %s", errAdoptionConflict, claim.Name, assigned)
		}
		if err := r.validateAdoptionMetadata(ctx, fresh, candidate); err != nil {
			return false, err
		}
		if fresh.Annotations == nil {
			fresh.Annotations = make(map[string]string)
		}
		fresh.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation] = sandboxName
		return true, nil
	})
}

// resolveAdoptionCompletion resolves a completeAdoption 404/409 against
// authoritative reads, upholding one invariant: a committed assignment is
// never abandoned for another candidate inside the same pass. Outcomes:
// no-op when the adoption already completed; one fresh-base re-patch when
// the sandbox is still pool-owned and adoptable; otherwise terminal cleanup
// of the dead reference plus a benign errAdoptionConflict.
func (r *SandboxClaimReconciler) resolveAdoptionCompletion(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, sandboxName string) (*v1beta1.Sandbox, error) {
	logger := log.FromContext(ctx)
	reader := r.authoritativeReader()
	key := client.ObjectKey{Namespace: claim.Namespace, Name: sandboxName}
	var resolved *v1beta1.Sandbox
	attempt := func() error {
		fresh := &v1beta1.Sandbox{}
		if err := reader.Get(ctx, key, fresh); err != nil {
			return err
		}
		if metav1.IsControlledBy(fresh, claim) {
			// Already complete on the server; nothing left to write.
			resolved = fresh
			return nil
		}
		if !utils.MatchesGroupKind(metav1.GetControllerOf(fresh), extensionsv1beta1.GroupVersion.Group, extensionsv1beta1.SandboxWarmPoolKind) {
			return fmt.Errorf("%w: sandbox %s is no longer pool-owned and not controlled by claim %s", errAdoptionConflict, sandboxName, claim.Name)
		}
		if err := verifySandboxCandidate(fresh, claim); err != nil {
			return fmt.Errorf("%w: sandbox %s is no longer adoptable by claim %s: %s", errAdoptionConflict, sandboxName, claim.Name, err.Error())
		}
		// Still pool-owned and adoptable: re-patch on the fresh base; a
		// further 409 re-runs this closure with another fresh read.
		if err := r.completeAdoption(ctx, claim, fresh); err != nil {
			return err
		}
		resolved = fresh
		return nil
	}
	// Without the attempt-error guard a canceled attempt reports success
	// with resolved == nil, and callers would dereference nil.
	err := retryOnConflictKeepingAttemptErr(attempt)
	if err == nil {
		return resolved, nil
	}
	if k8errors.IsNotFound(err) || errors.Is(err, errAdoptionConflict) {
		// Deleted or lost for good: clear the committed reference so the next
		// pass re-enters adoption cleanly.
		logger.V(4).Info("Assigned sandbox unrecoverable; clearing reference", "sandbox", sandboxName, "claim", claim.Name, "reason", err.Error())
		if cleanupErr := r.removeAssignedSandboxReference(ctx, claim, sandboxName); cleanupErr != nil {
			// Cancellation/timeout is shutdown, not contention: propagate it
			// instead of classifying it as a benign adoption conflict.
			if errors.Is(cleanupErr, context.Canceled) || errors.Is(cleanupErr, context.DeadlineExceeded) {
				return nil, fmt.Errorf("cleaning up unrecoverable sandbox reference %s: %w", sandboxName, cleanupErr)
			}
			// Full chain to logs only; the returned (and surfaced) message
			// stays stable and terse, keeping the deleted-vs-won distinction.
			logger.Error(errors.Join(err, cleanupErr), "Assigned sandbox unrecoverable and reference cleanup failed; retrying next pass", "sandbox", sandboxName, "claim", claim.Name)
			reason := "lost to another owner"
			if k8errors.IsNotFound(err) {
				reason = "deleted"
			}
			return nil, fmt.Errorf("%w: sandbox %s %s and reference cleanup failed", errAdoptionConflict, sandboxName, reason)
		}
		if errors.Is(err, errAdoptionConflict) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: sandbox %s deleted before adoption completed", errAdoptionConflict, sandboxName)
	}
	if k8errors.IsConflict(err) {
		// Retries exhausted: keep the committed reference (still ours to
		// finish); the next event-driven or rate-limited pass completes it.
		return nil, fmt.Errorf("%w: completing adoption of %s for claim %s: %w", errAdoptionConflict, sandboxName, claim.Name, err)
	}
	return nil, err
}

// removeAssignedSandboxReference clears the assigned-sandbox annotation and,
// for legacy claims, the deprecated label (getOrCreateSandbox still accepts
// the label as the assigned reference) on a fresh claim base, guarded to the
// exact reference being cleaned.
func (r *SandboxClaimReconciler) removeAssignedSandboxReference(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, sandboxName string) error {
	// A deleted or recreated claim leaves nothing to clean and must not be
	// copied back over this pass's object.
	errClaimGone := errors.New("claim gone")
	err := r.updateClaimOnFreshBase(ctx, claim, func(fresh *extensionsv1beta1.SandboxClaim) (bool, error) {
		if fresh.UID != claim.UID {
			return false, errClaimGone
		}
		annotationMatches := fresh.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation] == sandboxName
		labelMatches := fresh.Labels[extensionsv1beta1.DeprecatedAssignedSandboxNameLabel] == sandboxName
		if !annotationMatches && !labelMatches {
			return false, nil
		}
		if annotationMatches {
			delete(fresh.Annotations, extensionsv1beta1.AssignedSandboxNameAnnotation)
		}
		if labelMatches {
			delete(fresh.Labels, extensionsv1beta1.DeprecatedAssignedSandboxNameLabel)
		}
		return true, nil
	})
	if k8errors.IsNotFound(err) || errors.Is(err, errClaimGone) {
		return nil
	}
	return err
}

// isSandboxReady checks if a sandbox has Ready=True condition.
func isSandboxReady(sb *v1beta1.Sandbox) bool {
	for _, cond := range sb.Status.Conditions {
		if cond.Type == string(v1beta1.SandboxConditionReady) && cond.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}

func isRestrictedDomain(domain string) bool {
	for _, d := range restrictedDomains {
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return true
		}
	}
	return false
}

// validateAdditionalPodMetadata checks claimMeta for invalid domain or label values upfront.
func (r *SandboxClaimReconciler) validateAdditionalPodMetadata(claimMeta *v1beta1.PodMetadata) error {
	if claimMeta == nil {
		return nil
	}

	allowedDomains := r.AllowedLabelDomains
	if len(allowedDomains) == 0 {
		allowedDomains = []string{"sandbox.users.io"} // Secure default fallback
	}

	validate := func(key, value string, isLabel bool) error {
		if errs := validation.IsQualifiedName(key); len(errs) > 0 {
			kind := "annotation"
			if isLabel {
				kind = "label"
			}
			return fmt.Errorf("invalid %s key: %q: %s", kind, key, strings.Join(errs, "; "))
		}

		// Block spoofing of system components
		if isLabel && strings.EqualFold(key, "app") && strings.EqualFold(value, "sandbox-router") {
			return fmt.Errorf("restricted system label value: %q=%q is not allowed in AdditionalPodMetadata", key, value)
		}

		parts := strings.SplitN(key, "/", 2)
		domain := ""
		if len(parts) > 1 {
			domain = strings.ToLower(parts[0])
		} else if isLabel {
			return fmt.Errorf("label %q must have a domain prefix (e.g. 'sandbox.users.io/my-label') to prevent opting into unintended policy domains", key)
		}

		if isLabel {
			// Strict Allowlist for labels
			allowed := false
			for _, d := range allowedDomains {
				if domain == d || strings.HasSuffix(domain, "."+d) {
					allowed = true
					break
				}
			}
			if !allowed {
				return fmt.Errorf("label domain %q is not in the allowlist (configure the allowed-label-domains key of the agent-sandbox-config ConfigMap in the controller namespace; default: sandbox.users.io)", domain)
			}
		} else {
			// For annotations, we use the blocklist
			if isRestrictedDomain(domain) {
				if !slices.Contains(exemptedMetadataKeys, key) {
					return fmt.Errorf("restricted system domain: %q is not allowed in AdditionalPodMetadata", key)
				}
			}
		}

		// Validate label values (annotations have less restrictions)
		if isLabel {
			if errs := validation.IsValidLabelValue(value); len(errs) > 0 {
				return fmt.Errorf("invalid label value: %q does not match allowed pattern: %s", value, strings.Join(errs, "; "))
			}
		}
		return nil
	}

	for k, v := range claimMeta.Labels {
		if err := validate(k, v, true); err != nil {
			return fmt.Errorf("failed to validate label %q: %w", k, err)
		}
	}

	for k, v := range claimMeta.Annotations {
		if err := validate(k, v, false); err != nil {
			return fmt.Errorf("failed to validate annotation %q: %w", k, err)
		}
	}

	return nil
}

// mergePodMetadata merges labels and annotations from claimMeta into templateMeta,
// rejecting overrides with different values.
func (r *SandboxClaimReconciler) mergePodMetadata(templateMeta *v1beta1.PodMetadata, claimMeta *v1beta1.PodMetadata) error {
	if err := r.validateAdditionalPodMetadata(claimMeta); err != nil {
		return err
	}

	// Check for overrides in labels
	for k, v := range claimMeta.Labels {
		if tv, ok := templateMeta.Labels[k]; ok && tv != v {
			return fmt.Errorf("metadata override conflict: label %q is defined in template with value %q, but claim requests %q", k, tv, v)
		}
	}

	// Check for overrides in annotations
	for k, v := range claimMeta.Annotations {
		if tv, ok := templateMeta.Annotations[k]; ok && tv != v {
			return fmt.Errorf("metadata override conflict: annotation %q is defined in template with value %q, but claim requests %q", k, tv, v)
		}
	}

	// Merge labels
	if len(claimMeta.Labels) > 0 {
		if templateMeta.Labels == nil {
			templateMeta.Labels = make(map[string]string)
		}
		maps.Copy(templateMeta.Labels, claimMeta.Labels)
	}

	// Merge annotations
	if len(claimMeta.Annotations) > 0 {
		if templateMeta.Annotations == nil {
			templateMeta.Annotations = make(map[string]string)
		}
		maps.Copy(templateMeta.Annotations, claimMeta.Annotations)
	}

	return nil
}

// podMetadataApplied reports whether have carries every label and annotation in want
// with the same value.
func podMetadataApplied(want, have *v1beta1.PodMetadata) bool {
	for k, v := range want.Labels {
		if hv, ok := have.Labels[k]; !ok || hv != v {
			return false
		}
	}
	for k, v := range want.Annotations {
		if hv, ok := have.Annotations[k]; !ok || hv != v {
			return false
		}
	}
	return true
}

func (r *SandboxClaimReconciler) injectEnvs(logger logr.Logger, container *corev1.Container, envsToInject []extensionsv1beta1.EnvVar, policy extensionsv1beta1.EnvVarsInjectionPolicy, claimName string) error {
	if policy == extensionsv1beta1.EnvVarsInjectionPolicyAllowed && len(container.EnvFrom) > 0 {
		return fmt.Errorf("%w: container %q uses EnvFrom sources; Allowed policy cannot safely prevent overriding EnvFrom-provided variables", ErrEnvVarsInjectionRejected, container.Name)
	}

	for _, claimEnv := range envsToInject {
		existingIdx := -1
		for j, env := range container.Env {
			if env.Name == claimEnv.Name {
				existingIdx = j
				break
			}
		}

		if existingIdx >= 0 {
			if policy != extensionsv1beta1.EnvVarsInjectionPolicyOverrides {
				err := fmt.Errorf("%w: environment variable override is not allowed by the template policy for variable %q", ErrEnvVarsInjectionRejected, claimEnv.Name)
				logger.Error(err, "Environment variable override rejected", "claimName", claimName, "envName", claimEnv.Name)
				return err
			}
			logger.Info("Overriding existing environment variable", "envName", claimEnv.Name, "container", container.Name)
			container.Env[existingIdx] = corev1.EnvVar{Name: claimEnv.Name, Value: claimEnv.Value}
		} else {
			logger.Info("Appending new environment variable", "envName", claimEnv.Name, "container", container.Name)
			container.Env = append(container.Env, corev1.EnvVar{Name: claimEnv.Name, Value: claimEnv.Value})
		}
	}
	return nil
}

func (r *SandboxClaimReconciler) createSandbox(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, template *extensionsv1beta1.SandboxTemplate) (*v1beta1.Sandbox, error) {
	logger := log.FromContext(ctx)

	if template == nil {
		logger.Error(ErrTemplateNotFound, "cannot create sandbox: template of the warmpool not found", "warmPool", claim.Spec.WarmPoolRef.Name)
		return nil, ErrTemplateNotFound
	}

	logger.Info("creating sandbox from template", "template", template.Name)
	sandbox := &v1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: claim.Namespace,
			Name:      claim.Name,
		},
	}

	// Propagate the trace context annotation to the Sandbox resource
	if sandbox.Annotations == nil {
		sandbox.Annotations = make(map[string]string)
	}
	if traceContext, ok := r.claimTraceContext(ctx, claim); ok {
		sandbox.Annotations[asmetrics.TraceContextAnnotation] = traceContext
	}

	// Track the sandbox template ref to be used by metrics collector
	sandbox.Annotations[v1beta1.SandboxTemplateRefAnnotation] = template.Name

	sandbox.Spec.SandboxBlueprint = *template.Spec.SandboxBlueprint.DeepCopy()
	// Merge volumeClaimTemplates from template and claim according to the template policy
	if len(claim.Spec.VolumeClaimTemplates) > 0 {
		resolvedVCTs, err := mergeVolumeClaimTemplates(
			template.Spec.VolumeClaimTemplates,
			claim.Spec.VolumeClaimTemplates,
			template.Spec.VolumeClaimTemplatesPolicy,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to merge volume claim templates: %w", err)
		}
		if len(resolvedVCTs) > 0 {
			sandbox.Spec.VolumeClaimTemplates = make([]v1beta1.PersistentVolumeClaimTemplate, len(resolvedVCTs))
			for i, vct := range resolvedVCTs {
				vct.DeepCopyInto(&sandbox.Spec.VolumeClaimTemplates[i])
			}
		}
	} else {
		// Validate the VolumeClaimTemplates from the SandboxTemplate.
		if err := validateVolumeClaimTemplates(template.Spec.VolumeClaimTemplates); err != nil {
			return nil, fmt.Errorf("invalid volume claim templates in template: %w", err)
		}
	}

	// Propagate claim identity labels for discovery and NetworkPolicy targeting.
	// Fork extension: also write SandboxIDLabel onto the top-level Sandbox metadata
	// (KEP-0174 only propagates to pod template labels; platform's informer reads
	// Sandbox.metadata.labels).
	templateHash := SandboxTemplateRefHash(template.Name)
	sandbox.Labels = ensureClaimIdentityLabels(sandbox.Labels, claim)
	sandbox.Labels[v1beta1.SandboxLaunchTypeLabel] = v1beta1.SandboxLaunchTypeCold
	sandbox.Labels[sandboxTemplateRefHash] = templateHash
	sandbox.Spec.PodTemplate.ObjectMeta.Labels = ensureClaimIdentityLabels(sandbox.Spec.PodTemplate.ObjectMeta.Labels, claim)
	sandbox.Spec.PodTemplate.ObjectMeta.Labels[sandboxTemplateRefHash] = templateHash

	if err := r.mergePodMetadata(&sandbox.Spec.PodTemplate.ObjectMeta, &claim.Spec.AdditionalPodMetadata); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidMetadata, err)
	}

	// Inject environment variables from the SandboxClaim
	if len(claim.Spec.Env) > 0 {
		if template.Spec.EnvVarsInjectionPolicy != extensionsv1beta1.EnvVarsInjectionPolicyAllowed && template.Spec.EnvVarsInjectionPolicy != extensionsv1beta1.EnvVarsInjectionPolicyOverrides {
			err := fmt.Errorf("%w: environment variable injection is not allowed by the template policy", ErrEnvVarsInjectionRejected)
			logger.Error(err, "Environment variable injection rejected", "claimName", claim.Name)
			return nil, err
		}

		// Group envs by container name for efficient lookup.
		envsByContainer := make(map[string][]extensionsv1beta1.EnvVar)
		defaultEnvs := []extensionsv1beta1.EnvVar{}
		for _, env := range claim.Spec.Env {
			if env.ContainerName == "" {
				defaultEnvs = append(defaultEnvs, env)
			} else {
				envsByContainer[env.ContainerName] = append(envsByContainer[env.ContainerName], env)
			}
		}

		// Validate that all targeted containers exist.
		allContainerNames := make(map[string]struct{})
		for _, c := range sandbox.Spec.PodTemplate.Spec.InitContainers {
			allContainerNames[c.Name] = struct{}{}
		}
		for _, c := range sandbox.Spec.PodTemplate.Spec.Containers {
			allContainerNames[c.Name] = struct{}{}
		}
		for containerName := range envsByContainer {
			if _, ok := allContainerNames[containerName]; !ok {
				err := fmt.Errorf("%w: target container %q not found in template", ErrEnvVarsInjectionRejected, containerName)
				// To provide a more helpful error, we find which env var caused it.
				for _, e := range envsByContainer[containerName] {
					err = fmt.Errorf("%w: target container %q not found in template for environment variable %q", ErrEnvVarsInjectionRejected, containerName, e.Name)
					break
				}
				logger.Error(err, "Environment variable injection rejected: container not found", "claimName", claim.Name)
				return nil, err
			}
		}

		// Inject into init containers
		for i := range sandbox.Spec.PodTemplate.Spec.InitContainers {
			container := &sandbox.Spec.PodTemplate.Spec.InitContainers[i]
			if envs, ok := envsByContainer[container.Name]; ok {
				if err := r.injectEnvs(logger, container, envs, template.Spec.EnvVarsInjectionPolicy, claim.Name); err != nil {
					return nil, err
				}
			}
		}

		// Inject into regular containers
		for i := range sandbox.Spec.PodTemplate.Spec.Containers {
			container := &sandbox.Spec.PodTemplate.Spec.Containers[i]
			var envsToInject []extensionsv1beta1.EnvVar
			if envs, ok := envsByContainer[container.Name]; ok {
				envsToInject = append(envsToInject, envs...)
			}
			if i == 0 { // Default envs go to the first main container
				envsToInject = append(envsToInject, defaultEnvs...)
			}
			if len(envsToInject) > 0 {
				if err := r.injectEnvs(logger, container, envsToInject, template.Spec.EnvVarsInjectionPolicy, claim.Name); err != nil {
					return nil, err
				}
			}
		}
	}

	// Apply secure defaults to the sandbox pod spec
	ApplySandboxSecureDefaults(template, &sandbox.Spec.PodTemplate.Spec)

	if err := controllerutil.SetControllerReference(claim, sandbox, r.Scheme); err != nil {
		err = fmt.Errorf("failed to set controller reference for sandbox: %w", err)
		logger.Error(err, "Error creating sandbox for claim", "claimName", claim.Name)
		return nil, err
	}

	if err := r.Create(ctx, sandbox); err != nil {
		if k8errors.IsAlreadyExists(err) {
			liveSandbox := &v1beta1.Sandbox{}
			if readErr := r.authoritativeReader().Get(ctx, client.ObjectKeyFromObject(sandbox), liveSandbox); readErr != nil {
				logger.V(1).Info("Authoritative read after AlreadyExists failed; falling back to bounded requeue", "claim", claim.Name, "sandbox", sandbox.Name, "error", readErr)
				return nil, fmt.Errorf("%w: %w (authoritative read failed: %w)", errSandboxAlreadyExists, err, readErr)
			}
			if !metav1.IsControlledBy(liveSandbox, claim) {
				collisionErr := fmt.Errorf("sandbox %q is not controlled by claim %q. Please use a different claim name or delete the sandbox manually", liveSandbox.Name, claim.Name)
				logger.Error(collisionErr, "Sandbox controller mismatch", "claim", claim.Name, "sandbox", liveSandbox.Name)
				return nil, collisionErr
			}
			logger.V(4).Info("Recovered just-created sandbox via authoritative read after AlreadyExists", "claim", claim.Name, "sandbox", liveSandbox.Name)
			return liveSandbox, nil
		}
		err = fmt.Errorf("sandbox create error: %w", err)
		logger.Error(err, "Error creating sandbox for claim", "claimName", claim.Name)
		return nil, err
	}

	logger.Info("Created sandbox for claim", "claim", claim.Name, "sandbox", sandbox.Name, "isReady", false, "duration", time.Since(claim.CreationTimestamp.Time))

	if r.Recorder != nil {
		r.Recorder.Eventf(claim, nil, corev1.EventTypeNormal, "SandboxProvisioned", "Provisioning", "Created Sandbox %q", sandbox.Name)
	}

	asmetrics.RecordSandboxClaimCreation(claim.Namespace, template.Name, asmetrics.LaunchTypeCold, claim.Spec.WarmPoolRef.Name, "not_ready", claim.Labels[v1beta1.CreatedByLabel])

	return sandbox, nil
}

func mergeVolumeClaimTemplates(
	templateVCTs []v1beta1.PersistentVolumeClaimTemplate,
	claimVCTs []v1beta1.PersistentVolumeClaimTemplate,
	policy extensionsv1beta1.VolumeClaimTemplatesPolicy,
) ([]v1beta1.PersistentVolumeClaimTemplate, error) {
	if err := validateVolumeClaimTemplates(templateVCTs); err != nil {
		return nil, fmt.Errorf("template: %w", err)
	}

	if len(claimVCTs) == 0 {
		return templateVCTs, nil
	}

	if err := validateVolumeClaimTemplates(claimVCTs); err != nil {
		return nil, fmt.Errorf("claim: %w", err)
	}

	switch policy {
	case extensionsv1beta1.VolumeClaimTemplatesPolicyDisallowed, "":
		return nil, ErrVolumeClaimTemplatesDisallowed

	case extensionsv1beta1.VolumeClaimTemplatesPolicyAllowed:
		// Check for any overrides (name match)
		templateMap := make(map[string]struct{}, len(templateVCTs))
		for _, vct := range templateVCTs {
			templateMap[vct.Name] = struct{}{}
		}
		for _, vct := range claimVCTs {
			if _, exists := templateMap[vct.Name]; exists {
				return nil, fmt.Errorf("%w: cannot override template volume %q", ErrVolumeClaimTemplatesOverrideForbidden, vct.Name)
			}
		}
		// Simply append claim VCTs to template VCTs
		merged := make([]v1beta1.PersistentVolumeClaimTemplate, 0, len(templateVCTs)+len(claimVCTs))
		merged = append(merged, templateVCTs...)
		merged = append(merged, claimVCTs...)
		return merged, nil

	case extensionsv1beta1.VolumeClaimTemplatesPolicyOverrides:
		// Merge by Name: claim VCT replaces template VCT by name if they match, and new ones are appended.
		merged := make([]v1beta1.PersistentVolumeClaimTemplate, 0, len(templateVCTs)+len(claimVCTs))
		claimMap := make(map[string]v1beta1.PersistentVolumeClaimTemplate, len(claimVCTs))
		for _, vct := range claimVCTs {
			claimMap[vct.Name] = vct
		}

		// Keep template VCTs unless overridden by name
		for _, vct := range templateVCTs {
			if override, ok := claimMap[vct.Name]; ok {
				merged = append(merged, override)
				delete(claimMap, vct.Name)
			} else {
				merged = append(merged, vct)
			}
		}

		// Append any new volume templates introduced by the claim
		for _, vct := range claimVCTs {
			if _, exists := claimMap[vct.Name]; exists {
				merged = append(merged, vct)
			}
		}
		return merged, nil

	default:
		return nil, fmt.Errorf("unknown volume claim templates policy %q", policy)
	}
}

func validateVolumeClaimTemplates(vcts []v1beta1.PersistentVolumeClaimTemplate) error {
	names := make(map[string]struct{}, len(vcts))
	for i, vct := range vcts {
		if vct.Name == "" {
			return fmt.Errorf("%w: name at index %d is empty", ErrVolumeClaimTemplatesInvalid, i)
		}
		if _, exists := names[vct.Name]; exists {
			return fmt.Errorf("%w: duplicate name %q", ErrVolumeClaimTemplatesInvalid, vct.Name)
		}
		names[vct.Name] = struct{}{}
	}
	return nil
}

// migrateLegacyAssignedSandboxLabel migrates legacy assigned Sandbox name from label to annotation.
func (r *SandboxClaimReconciler) migrateLegacyAssignedSandboxLabel(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, sbName string) error {
	patch := client.MergeFrom(claim.DeepCopy())
	if claim.Annotations == nil {
		claim.Annotations = make(map[string]string)
	}
	claim.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation] = sbName
	delete(claim.Labels, extensionsv1beta1.DeprecatedAssignedSandboxNameLabel)
	return r.Patch(ctx, claim, patch)
}

// warmCandidateGracePeriod returns the configured warm-candidate grace period,
// falling back to the default for zero-value construction (tests, bare literals).
func (r *SandboxClaimReconciler) warmCandidateGracePeriod() time.Duration {
	if r.WarmCandidateGracePeriod > 0 {
		return r.WarmCandidateGracePeriod
	}
	return DefaultWarmCandidateGracePeriod
}

func (r *SandboxClaimReconciler) warmCandidateRetryAfter(claim *extensionsv1beta1.SandboxClaim, now time.Time) (time.Duration, bool) {
	if claim.CreationTimestamp.IsZero() {
		return 0, false
	}
	remaining := claim.CreationTimestamp.Add(r.warmCandidateGracePeriod()).Sub(now)
	if remaining <= 0 {
		return 0, false
	}
	return min(warmCandidateRetryInterval, remaining), true
}

// claimForcesColdStart reports whether the claim asks for configuration a
// warm Sandbox cannot have, so it never adopts from the warm pool.
func claimForcesColdStart(claim *extensionsv1beta1.SandboxClaim) bool {
	return len(claim.Spec.Env) > 0 || len(claim.Spec.VolumeClaimTemplates) > 0
}

func (r *SandboxClaimReconciler) getOrCreateSandbox(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, _ *extensionsv1beta1.SandboxTemplate) (*v1beta1.Sandbox, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Executing getOrCreateSandbox", "claim", claim.Name)

	// Check if a previously adopted sandbox is recorded in claim status
	clearedStaleName := ""
	if statusName := claim.Status.SandboxStatus.Name; statusName != "" {
		logger.V(4).Info("Checking status for sandbox name", "claim.Status.SandboxStatus.Name", statusName, "claim", claim.Name)
		sandbox := &v1beta1.Sandbox{}
		key := client.ObjectKey{Namespace: claim.Namespace, Name: statusName}
		err := r.Get(ctx, key, sandbox)
		if k8errors.IsNotFound(err) {
			// Confirm with the API server. A cached 404 can lag a just-created Sandbox.
			err = r.authoritativeReader().Get(ctx, key, sandbox)
			if k8errors.IsNotFound(err) {
				// Drop the dead binding in memory (name and serviceFQDN) so the
				// end-of-pass status write persists the clear and cold create can run.
				logger.Info("Sandbox recorded in claim status not found, clearing stale binding", "claim", claim.Name, "sandbox", statusName)
				claim.Status.SandboxStatus = extensionsv1beta1.SandboxStatus{}
				clearedStaleName = statusName
			}
		}
		if err == nil {
			if metav1.IsControlledBy(sandbox, claim) {
				logger.V(4).Info("Found existing adopted sandbox from status", "claim.Status.SandboxStatus.Name", statusName, "claim", claim.Name)
				launchType := v1beta1.SandboxLaunchTypeCold
				if claim.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation] == statusName ||
					claim.Labels[extensionsv1beta1.DeprecatedAssignedSandboxNameLabel] == statusName ||
					statusName != claim.Name {
					launchType = v1beta1.SandboxLaunchTypeWarm
				}
				if err := r.initializeSandboxLaunchTypeLabel(ctx, sandbox, launchType); err != nil {
					return nil, fmt.Errorf("failed to initialize launch type label on sandbox %q: %w", sandbox.Name, err)
				}
				return sandbox, nil
			}
		} else if !k8errors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get sandbox %q from status: %w", statusName, err)
		}
	}

	// Check if a previously adopted sandbox is recorded in claim annotations or legacy labels
	var sbName string
	var fromLabel bool
	if claim.Annotations != nil {
		sbName = claim.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation]
	}
	if sbName == "" && claim.Labels != nil {
		sbName = claim.Labels[extensionsv1beta1.DeprecatedAssignedSandboxNameLabel]
		if sbName != "" {
			fromLabel = true
		}
	}

	if sbName != "" {
		logger.V(4).Info("Checking assigned sandbox name", "sandboxName", sbName, "fromLabel", fromLabel, "claim", claim.Name)
		sandbox := &v1beta1.Sandbox{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: sbName}, sandbox); err == nil {
			if metav1.IsControlledBy(sandbox, claim) {
				logger.V(4).Info("Found existing adopted sandbox", "sandbox", sbName, "claim", claim.Name)
				if fromLabel {
					if err := r.migrateLegacyAssignedSandboxLabel(ctx, claim, sbName); err != nil {
						logger.Error(err, "Failed to migrate legacy sandbox label to annotation (non-fatal)", "claim", claim.Name)
					} else {
						logger.Info("Successfully migrated legacy sandbox label to annotation", "claim", claim.Name)
					}
				}
				if err := r.initializeSandboxLaunchTypeLabel(ctx, sandbox, v1beta1.SandboxLaunchTypeWarm); err != nil {
					return nil, fmt.Errorf("failed to initialize launch type label on sandbox %q: %w", sandbox.Name, err)
				}
				return sandbox, nil
			}

			controllerRef := metav1.GetControllerOf(sandbox)
			if utils.MatchesGroupKind(controllerRef, extensionsv1beta1.GroupVersion.Group, extensionsv1beta1.SandboxWarmPoolKind) {
				// Still in warm pool. Try to complete adoption!
				logger.Info("Sandbox found in claim metadata still in warm pool, trying to complete adoption", "sandbox", sbName, "claim", claim.Name)
				if err := verifySandboxCandidate(sandbox, claim); err != nil {
					logger.Info("Sandbox recorded in claim metadata cannot be adopted, removing stale reference", "sandboxName", sbName, "fromLabel", fromLabel, "claim", claim.Name, "reason", err.Error())
					patch := client.MergeFrom(claim.DeepCopy())
					if fromLabel {
						delete(claim.Labels, extensionsv1beta1.DeprecatedAssignedSandboxNameLabel)
					} else {
						delete(claim.Annotations, extensionsv1beta1.AssignedSandboxNameAnnotation)
					}
					if err := r.Patch(ctx, claim, patch); err != nil {
						return nil, fmt.Errorf("failed to remove invalid sandbox reference: %w", err)
					}
				} else {
					if err := r.completeAdoption(ctx, claim, sandbox); err != nil {
						if !k8errors.IsNotFound(err) && !k8errors.IsConflict(err) {
							return nil, fmt.Errorf("failed to complete adoption of %q: %w", sbName, err)
						}
						// A 404/409 only proves the cached view is stale; never
						// fall through to another candidate while the claim
						// references this one — resolve authoritatively.
						resolved, resolveErr := r.resolveAdoptionCompletion(ctx, claim, sbName)
						if resolveErr != nil {
							return nil, resolveErr
						}
						sandbox = resolved
					}
					if fromLabel {
						if err := r.migrateLegacyAssignedSandboxLabel(ctx, claim, sbName); err != nil {
							logger.Error(err, "Failed to migrate legacy sandbox label to annotation during adoption completion", "claim", claim.Name)
						} else {
							logger.Info("Successfully migrated legacy sandbox label to annotation during adoption completion", "claim", claim.Name)
						}
					}
					// The server's response is in `sandbox`; returning it finalizes
					// status in this pass. No requeue: the Owns(&Sandbox{}) watch
					// drives convergence (#1107).
					logger.V(4).Info("Completed adoption for sandbox", "sandbox", sbName, "claim", claim.Name)
					return sandbox, nil
				}
			}
			if controllerRef != nil {
				if gv, gvErr := schema.ParseGroupVersion(controllerRef.APIVersion); gvErr == nil &&
					gv.Group == extensionsv1beta1.GroupVersion.Group &&
					controllerRef.Kind == "SandboxClaim" {
					logger.Info("Sandbox recorded in claim metadata belongs to another claim, removing stale reference", "sandboxName", sbName, "fromLabel", fromLabel, "claim", claim.Name, "ownerClaim", controllerRef.Name, "ownerUID", controllerRef.UID)
					patch := client.MergeFrom(claim.DeepCopy())
					if fromLabel {
						delete(claim.Labels, extensionsv1beta1.DeprecatedAssignedSandboxNameLabel)
					} else {
						delete(claim.Annotations, extensionsv1beta1.AssignedSandboxNameAnnotation)
					}
					if err := r.Patch(ctx, claim, patch); err != nil {
						return nil, fmt.Errorf("failed to remove sandbox reference owned by another claim: %w", err)
					}
				}
			}
			logger.V(4).Info("Sandbox recorded in claim metadata belongs to another claim, falling through", "sandbox", sbName, "claim", claim.Name)
		} else if k8errors.IsNotFound(err) {
			logger.Info("Sandbox recorded in claim metadata not found, removing stale reference", "sandboxName", sbName, "claim", claim.Name)
			patch := client.MergeFrom(claim.DeepCopy())
			if fromLabel {
				delete(claim.Labels, extensionsv1beta1.DeprecatedAssignedSandboxNameLabel)
			} else {
				delete(claim.Annotations, extensionsv1beta1.AssignedSandboxNameAnnotation)
			}
			if err := r.Patch(ctx, claim, patch); err != nil {
				return nil, fmt.Errorf("failed to remove stale sandbox reference from claim metadata: %w", err)
			}
			logger.Info("Successfully removed stale sandbox reference from claim metadata", "sandbox", sbName, "claim", claim.Name)
		} else {
			return nil, fmt.Errorf("failed to get sandbox %q for sandbox name lookup: %w", sbName, err)
		}
	}

	// A claim Patch above reloads the stale status from the server.
	if clearedStaleName != "" && claim.Status.SandboxStatus.Name == clearedStaleName {
		claim.Status.SandboxStatus = extensionsv1beta1.SandboxStatus{}
	}

	// Try name-based lookup (sandbox created by createSandbox uses claim.Name)
	logger.V(4).Info("Trying name-based lookup for sandbox", "claim", claim.Name)
	sandbox := &v1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: claim.Namespace,
			Name:      claim.Name,
		},
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(sandbox), sandbox); err != nil {
		sandbox = nil
		if !k8errors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get sandbox %q: %w", claim.Name, err)
		}
	}

	if sandbox != nil {
		logger.V(4).Info("sandbox already exists, skipping update", "name", sandbox.Name)
		if !metav1.IsControlledBy(sandbox, claim) {
			err := fmt.Errorf("sandbox %q is not controlled by claim %q. Please use a different claim name or delete the sandbox manually", sandbox.Name, claim.Name)
			logger.Error(err, "Sandbox controller mismatch")
			return nil, err
		}
		if err := r.initializeSandboxLaunchTypeLabel(ctx, sandbox, v1beta1.SandboxLaunchTypeCold); err != nil {
			return nil, fmt.Errorf("failed to initialize launch type label on sandbox %q: %w", sandbox.Name, err)
		}
		return sandbox, nil
	}

	// Implicit Cold Start Detection (Bypassing the Queue):
	// If len(claim.Spec.Env) > 0 or len(claim.Spec.VolumeClaimTemplates) > 0, the controller immediately bypasses the warm pool queue.
	if claimForcesColdStart(claim) {
		logger.Info("Bypassing warm pool adoption because custom configuration is provided (env or volume claim templates)", "claim", claim.Name)
		return nil, nil
	}

	// Go to the custom queue instead of standard r.List()
	adopted, pendingNetworkCandidates, err := r.adoptSandboxFromCandidates(ctx, claim)
	if err != nil {
		return nil, err
	}
	if adopted != nil {
		return adopted, nil
	}
	if pendingNetworkCandidates > 0 {
		if retryAfter, ok := r.warmCandidateRetryAfter(claim, time.Now()); ok {
			return nil, &warmCandidatesPendingError{
				pendingCandidates: pendingNetworkCandidates,
				retryAfter:        retryAfter,
			}
		}
		logger.V(4).Info("Warm pool candidates did not report Pod IPs within the grace period; falling back to cold creation",
			"claim", claim.Name,
			"warmPool", claim.Spec.WarmPoolRef.Name,
			"pendingCandidates", pendingNetworkCandidates,
			"gracePeriod", r.warmCandidateGracePeriod(),
			"reason", "warm_candidates_network_pending",
		)
	}

	// No warm pool sandbox available; caller decides whether to create
	return nil, nil
}

func (r *SandboxClaimReconciler) initializeSandboxLaunchTypeLabel(ctx context.Context, sandbox *v1beta1.Sandbox, launchType string) error {
	if sandbox.Labels != nil {
		if _, ok := sandbox.Labels[v1beta1.SandboxLaunchTypeLabel]; ok {
			return nil
		}
	}

	// Raw single-label merge patch: byte-identical to what DeepCopy+MergeFrom
	// computed here, without serializing the whole sandbox twice to diff out
	// one label (see internal/rawpatch).
	patch, err := rawpatch.Labels(map[string]string{v1beta1.SandboxLaunchTypeLabel: launchType})
	if err != nil {
		return err
	}
	if sandbox.Labels == nil {
		sandbox.Labels = make(map[string]string)
	}
	sandbox.Labels[v1beta1.SandboxLaunchTypeLabel] = launchType
	return r.Patch(ctx, sandbox, patch)
}

func (r *SandboxClaimReconciler) getWarmPool(ctx context.Context, claim *extensionsv1beta1.SandboxClaim) (*extensionsv1beta1.SandboxWarmPool, error) {
	warmPool := &extensionsv1beta1.SandboxWarmPool{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: claim.Spec.WarmPoolRef.Name}, warmPool); err != nil {
		if k8errors.IsNotFound(err) {
			return nil, fmt.Errorf("SandboxWarmPool %q not found: %w", claim.Spec.WarmPoolRef.Name, ErrWarmPoolNotFound)
		}
		return nil, fmt.Errorf("failed to get sandbox warm pool %q: %w", claim.Spec.WarmPoolRef.Name, err)
	}
	return warmPool, nil
}

func (r *SandboxClaimReconciler) getTemplate(ctx context.Context, claim *extensionsv1beta1.SandboxClaim) (*extensionsv1beta1.SandboxTemplate, error) {
	warmPool, err := r.getWarmPool(ctx, claim)
	if err != nil {
		return nil, err
	}
	return r.getTemplateForWarmPool(ctx, claim.Namespace, warmPool)
}

func (r *SandboxClaimReconciler) getTemplateForWarmPool(ctx context.Context, namespace string, warmPool *extensionsv1beta1.SandboxWarmPool) (*extensionsv1beta1.SandboxTemplate, error) {
	template := &extensionsv1beta1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      warmPool.Spec.TemplateRef.Name,
		},
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(template), template); err != nil {
		if k8errors.IsNotFound(err) {
			return nil, fmt.Errorf(`SandboxTemplate %q not found: %w`, warmPool.Spec.TemplateRef.Name, ErrTemplateNotFound)
		}
		return nil, fmt.Errorf("failed to get sandbox template %q: %w", warmPool.Spec.TemplateRef.Name, err)
	}

	return template, nil
}

// resolveTemplateName safely extracts the SandboxTemplate name from the Sandbox annotations.
func (r *SandboxClaimReconciler) resolveTemplateName(sandbox *v1beta1.Sandbox) string {
	if sandbox != nil && sandbox.Annotations != nil && sandbox.Annotations[v1beta1.SandboxTemplateRefAnnotation] != "" {
		return sandbox.Annotations[v1beta1.SandboxTemplateRefAnnotation]
	}
	return "__unknown__"
}

// getOrRecordObservedTime stores the first time an object is seen by the controller in an in-memory
// map observedTimes for latency tracking. It returns the resolved timestamp for the object.
func (r *SandboxClaimReconciler) getOrRecordObservedTime(obj client.Object) time.Time {
	key := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}

	// Fast path: Entry already exists and UID matches
	if entry, ok := r.observedTimes.Load(key); ok {
		if entry.uid == obj.GetUID() {
			return entry.timestamp
		}
	}

	// Slow path: Entry missing or UID mismatched
	newEntry := observedTimeEntry{timestamp: time.Now(), uid: obj.GetUID()}
	actual, loaded := r.observedTimes.LoadOrStore(key, newEntry)
	if loaded {
		// Handle concurrent insertion: check if we need to overwrite due to UID mismatch
		if actual.uid != obj.GetUID() {
			r.observedTimes.Store(key, newEntry)
			return newEntry.timestamp
		}
		// UID matches, return the loaded timestamp
		return actual.timestamp
	}
	return newEntry.timestamp
}

// getTimingPredicate returns a predicate that stores the first time an object is seen by the
// controller, and cleans up the in-memory map entry when the object is deleted.
//
// Every event handler returns true: updateStatus's benign drop of
// optimistic-lock 409s depends on the conflicting write's update event always
// passing this predicate (it is what re-enqueues the claim). Do not add event
// filtering here without revisiting that path.
func (r *SandboxClaimReconciler) getTimingPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			r.getOrRecordObservedTime(e.Object)
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			r.getOrRecordObservedTime(e.ObjectNew)
			return true
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			key := types.NamespacedName{Name: e.Object.GetName(), Namespace: e.Object.GetNamespace()}
			entry, ok := r.observedTimes.Load(key)
			if ok && entry.uid == e.Object.GetUID() {
				r.observedTimes.CompareAndDelete(key, entry)
			}
			return true
		},
	}
}

// mapWarmPoolToClaims maps a SandboxWarmPool to the SandboxClaims that reference it
// and still depend on warm-pool state.
//
// Claims that are already bound to a sandbox (status.sandboxStatus.name set) are
// skipped: pool events exist to wake claims that are still WAITING on the pool
// (binding/adoption), and a bound claim's reconciliation is driven by its own
// events and by the Owns(&Sandbox{}) watch. Note the bound path does still read
// the pool/template on reconcile (reconcileActive fetches them for metadata and
// NetworkPolicy reconciliation) — the deliberate trade-off here is that pool or
// template spec changes no longer proactively re-enqueue every bound claim;
// bound claims pick such changes up on their next reconcile from any other
// trigger. If the bound sandbox is later deleted, the sandbox delete event
// (Owns watch) re-reconciles the claim and clears status.sandboxStatus.name,
// after which the claim receives pool events again.
// Claims being deleted are likewise skipped since Reconcile returns immediately
// for them. Unbound claims are always enqueued: they may be waiting for the pool
// to appear (ErrWarmPoolNotFound requeue path) or for a usable pool spec.
func (r *SandboxClaimReconciler) mapWarmPoolToClaims(ctx context.Context, obj client.Object) []ctrl.Request {
	warmPool, ok := obj.(*extensionsv1beta1.SandboxWarmPool)
	if !ok {
		log.FromContext(ctx).Error(fmt.Errorf("unexpected object type %T", obj), "expected SandboxWarmPool in watch map function")
		return nil
	}

	claims, err := r.listClaimsForWarmPool(ctx, warmPool)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to list SandboxClaims for SandboxWarmPool", "namespace", warmPool.Namespace, "name", warmPool.Name)
		return nil
	}

	requests := make([]ctrl.Request, 0, len(claims))
	for i := range claims {
		claim := &claims[i]
		if claim.Status.SandboxStatus.Name != "" || !claim.DeletionTimestamp.IsZero() {
			continue
		}
		requests = append(requests, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name}})
	}
	return requests
}

// listClaimsForWarmPool lists SandboxClaims referencing warmPool without
// deep-copying. Callers must treat the returned items as read-only or DeepCopy
// them before mutating them or passing them to write operations.
func (r *SandboxClaimReconciler) listClaimsForWarmPool(ctx context.Context, warmPool *extensionsv1beta1.SandboxWarmPool) ([]extensionsv1beta1.SandboxClaim, error) {
	var claims extensionsv1beta1.SandboxClaimList
	if err := r.List(ctx, &claims, client.InNamespace(warmPool.Namespace), client.MatchingFields{extensionsv1beta1.WarmPoolRefField: warmPool.Name}, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	return claims.Items, nil
}

// mapSandboxTemplateToClaims maps a newly created SandboxTemplate to
// SandboxClaims whose referenced SandboxWarmPool uses that template. The
// TemplateRefField index is registered by SandboxWarmPoolReconciler before the
// manager starts. Unlike pool events, template creation also wakes bound claims:
// they can be waiting on a missing template to validate and propagate metadata.
func (r *SandboxClaimReconciler) mapSandboxTemplateToClaims(ctx context.Context, obj client.Object) []ctrl.Request {
	template, ok := obj.(*extensionsv1beta1.SandboxTemplate)
	if !ok {
		log.FromContext(ctx).Error(fmt.Errorf("unexpected object type %T", obj), "expected SandboxTemplate in watch map function")
		return nil
	}

	var warmPools extensionsv1beta1.SandboxWarmPoolList
	if err := r.List(ctx, &warmPools, client.InNamespace(template.Namespace), client.MatchingFields{extensionsv1beta1.TemplateRefField: template.Name}, client.UnsafeDisableDeepCopy); err != nil {
		log.FromContext(ctx).Error(err, "failed to list SandboxWarmPools for SandboxTemplate", "namespace", template.Namespace, "name", template.Name)
		return nil
	}

	seen := make(map[types.NamespacedName]struct{})
	var requests []ctrl.Request
	for i := range warmPools.Items {
		warmPool := &warmPools.Items[i]
		claims, err := r.listClaimsForWarmPool(ctx, warmPool)
		if err != nil {
			log.FromContext(ctx).Error(err, "failed to list SandboxClaims for SandboxWarmPool", "namespace", warmPool.Namespace, "name", warmPool.Name)
			continue
		}
		for j := range claims {
			claim := &claims[j]
			if !claim.DeletionTimestamp.IsZero() {
				continue
			}
			key := types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name}
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			requests = append(requests, ctrl.Request{NamespacedName: key})
		}
	}
	return requests
}

// sandboxTemplateCreatePredicate admits only template create events. Template
// updates are handled by warm-pool rollout semantics and must not fan out to
// claims through this latency-oriented watch.
func sandboxTemplateCreatePredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// sandboxStatusRelevantChange reports whether a Sandbox update changed a field
// the SandboxClaim reconciler actually consumes: the Ready condition, the
// Finished condition, PodIPs and ServiceFQDN (mirrored into
// claim.Status.SandboxStatus), or the DeletionTimestamp (the claim must react
// when its adopted Sandbox starts terminating). Of the condition slice, only
// the Ready and Finished condition types are compared — each looked up by
// type, not the slice as a whole — so churn on condition types the claim does
// not read (e.g. Suspended) does not trigger a needless claim reconcile.
//
// Each condition is compared in full (Status, Reason, Message, ...), NOT just
// its Status. This matters for expiry: expiry has no condition type of its own —
// hasSandboxExpiredCondition reads the Ready condition's Reason ==
// SandboxReasonExpired — so expiry propagates to claims only because we DeepEqual
// the entire Ready condition. Narrowing this to a Status-only compare would
// silently stop expiry from reaching claims.
//
// Invariant: this predicate drops most metadata- and spec-only updates on
// owned Sandboxes, but admits OwnerReferences changes (e.g. when an adopted
// sandbox's controller reference is transferred from SandboxWarmPool to
// SandboxClaim, waking the claim's Owns watch) and DeletionTimestamp.
func sandboxStatusRelevantChange(oldSb, newSb *v1beta1.Sandbox) bool {
	if oldSb.DeletionTimestamp.IsZero() != newSb.DeletionTimestamp.IsZero() {
		return true
	}
	if !equality.Semantic.DeepEqual(oldSb.OwnerReferences, newSb.OwnerReferences) {
		return true
	}
	if !equality.Semantic.DeepEqual(oldSb.Status.PodIPs, newSb.Status.PodIPs) {
		return true
	}
	// ServiceFQDN is mirrored into claim.Status.SandboxStatus like PodIPs.
	// Admit its changes so the claim converges whenever the Sandbox controller
	// sets or clears the field (it is cleared when the Service is deleted, so
	// it can change more than once over a sandbox's life).
	if oldSb.Status.ServiceFQDN != newSb.Status.ServiceFQDN {
		return true
	}
	for _, condType := range []string{
		string(v1beta1.SandboxConditionReady),
		string(v1beta1.SandboxConditionFinished),
	} {
		if !equality.Semantic.DeepEqual(
			meta.FindStatusCondition(oldSb.Status.Conditions, condType),
			meta.FindStatusCondition(newSb.Status.Conditions, condType),
		) {
			return true
		}
	}
	return false
}

// SetupWithManager sets up the controller with the Manager.
func (r *SandboxClaimReconciler) SetupWithManager(mgr ctrl.Manager, concurrentWorkers int) error {
	r.MaxConcurrentReconciles = concurrentWorkers

	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &extensionsv1beta1.SandboxClaim{}, extensionsv1beta1.WarmPoolRefField, func(rawObj client.Object) []string {
		claim, ok := rawObj.(*extensionsv1beta1.SandboxClaim)
		if !ok {
			return nil
		}
		if claim.Spec.WarmPoolRef.Name == "" {
			return nil
		}
		return []string{claim.Spec.WarmPoolRef.Name}
	}); err != nil {
		return err
	}

	sandboxOwnsPredicate := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSb, ok1 := e.ObjectOld.(*v1beta1.Sandbox)
			newSb, ok2 := e.ObjectNew.(*v1beta1.Sandbox)
			if !ok1 || !ok2 {
				return true
			}
			return sandboxStatusRelevantChange(oldSb, newSb)
		},
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&extensionsv1beta1.SandboxClaim{}, builder.WithPredicates(r.getTimingPredicate())).
		Owns(&v1beta1.Sandbox{}, builder.WithPredicates(sandboxOwnsPredicate)).
		Watches(&v1beta1.Sandbox{}, &sandboxEventHandler{sandboxQueue: r.WarmSandboxQueue}).
		Watches(&extensionsv1beta1.SandboxWarmPool{}, &warmPoolEventHandler{sandboxQueue: r.WarmSandboxQueue}).
		Watches(
			&extensionsv1beta1.SandboxWarmPool{},
			handler.EnqueueRequestsFromMapFunc(r.mapWarmPoolToClaims),
			// GenerationChangedPredicate (instead of ResourceVersionChangedPredicate)
			// drops pool STATUS-only updates, which churn on every adoption /
			// replenishment and previously fanned out to every claim referencing
			// the pool (O(pool status writes x claims) no-op reconciles during
			// bursts). Claims never wait on pool status: newly adoptable warm
			// sandboxes reach claims through the Sandbox watch feeding the
			// in-memory WarmSandboxQueue, and a claim that finds the queue empty
			// falls through to cold-start in the same reconcile rather than
			// blocking on pool capacity. Pool create/delete events and spec
			// (generation) changes still pass, covering claims requeueing on
			// ErrWarmPoolNotFound / ErrTemplateNotFound.
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Watches(
			&extensionsv1beta1.SandboxTemplate{},
			handler.EnqueueRequestsFromMapFunc(r.mapSandboxTemplateToClaims),
			builder.WithPredicates(sandboxTemplateCreatePredicate()),
		).
		WithOptions(controller.Options{MaxConcurrentReconciles: concurrentWorkers}).
		Complete(r)
}

// cleanupLegacyNetworkPolicy cleans up any deprecated per-claim NetworkPolicies.
func (r *SandboxClaimReconciler) cleanupLegacyNetworkPolicy(ctx context.Context, claim *extensionsv1beta1.SandboxClaim) error {
	logger := log.FromContext(ctx)
	npKey := types.NamespacedName{Name: claim.Name + "-network-policy", Namespace: claim.Namespace}

	existingNP := &networkingv1.NetworkPolicy{}
	if err := r.Get(ctx, npKey, existingNP); err == nil {

		// Verify this policy was actually created by this controller
		// before deleting it. We check if the SandboxClaim is the controller.
		controllerRef := metav1.GetControllerOf(existingNP)
		isControlledByClaim := utils.MatchesGroupKind(controllerRef, extensionsv1beta1.GroupVersion.Group, extensionsv1beta1.SandboxClaimKind) &&
			controllerRef.UID == claim.UID

		if !isControlledByClaim {
			// A user manually created a policy with our reserved name. We should not delete it, but log a warning so it can be resolved.
			logger.V(1).Info("Found NetworkPolicy with reserved name, but it is not controlled by this claim. Skipping deletion.", "name", existingNP.Name)
			return nil
		}

		// Use client.IgnoreNotFound to prevent benign race conditions
		// if the object is deleted between our Get and Delete calls.
		if deleteErr := r.Delete(ctx, existingNP); client.IgnoreNotFound(deleteErr) != nil {
			logger.Error(deleteErr, "Failed to clean up deprecated per-claim NetworkPolicy")
			return deleteErr
		}
		logger.Info("Cleaned up deprecated per-claim NetworkPolicy in favor of shared Template policy", "name", existingNP.Name)
	} else if !k8errors.IsNotFound(err) {
		logger.Error(err, "Failed to check cache for deprecated per-claim NetworkPolicy")
		return err
	}

	return nil
}

// getLaunchType determines the launch type based on the sandbox state.
func getLaunchType(sandbox *v1beta1.Sandbox) string {
	if sandbox == nil {
		return asmetrics.LaunchTypeUnknown
	}
	if sandbox.Labels[v1beta1.SandboxLaunchTypeLabel] == v1beta1.SandboxLaunchTypeWarm {
		return asmetrics.LaunchTypeWarm
	}
	return asmetrics.LaunchTypeCold
}

// recordClaimStartupLatency records the startup latency based on webhook annotation.
func (r *SandboxClaimReconciler) recordClaimStartupLatency(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, launchType string, templateName string) {
	logger := log.FromContext(ctx)
	webhookSeenTimeStr := claim.Annotations[asmetrics.WebhookAnnotation]
	if webhookSeenTimeStr == "" {
		logger.V(1).Info("Webhook first seen annotation missing, skipping ClaimStartupLatency metric", "claim", claim.Name)
		return
	}
	webhookSeenTime, err := time.Parse(time.RFC3339Nano, webhookSeenTimeStr)
	if err != nil {
		logger.Error(err, "Failed to parse webhook first seen time", "value", webhookSeenTimeStr)
		return
	}
	duration := time.Since(webhookSeenTime)
	if duration < 0 {
		logger.Error(errors.New("negative duration"), "Webhook seen time is in the future", "duration", duration, "webhookSeenTime", webhookSeenTime)
		return
	}
	asmetrics.RecordClaimStartupLatency(webhookSeenTime, launchType, templateName)
}

// recordControllerStartupLatency records the controller startup latency based on observed time.
func (r *SandboxClaimReconciler) recordControllerStartupLatency(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, launchType string, templateName string) {
	logger := log.FromContext(ctx)
	if observedTimeString := r.claimObservedTime(claim); observedTimeString != "" {
		defer r.drainObservedTime(claim)

		observedTime, err := time.Parse(time.RFC3339Nano, observedTimeString)
		if err != nil {
			logger.Error(err, "Failed to parse controller observation time", "value", observedTimeString)
			return
		}
		asmetrics.RecordClaimControllerStartupLatency(observedTime, launchType, templateName)
	}
}

// claimTraceContext returns the trace context to propagate to the claim's
// Sandbox. With DisableObservabilityAnnotations, the controller does not
// persist the annotation and any claim write drops it from the in-memory
// claim, so it falls back to the reconcile's trace context.
func (r *SandboxClaimReconciler) claimTraceContext(ctx context.Context, claim *extensionsv1beta1.SandboxClaim) (string, bool) {
	if traceContext, ok := claim.Annotations[asmetrics.TraceContextAnnotation]; ok || !r.DisableObservabilityAnnotations {
		return traceContext, ok
	}
	traceContext := r.Tracer.GetTraceContext(ctx)
	return traceContext, traceContext != ""
}

// claimObservedTime returns the claim's first-observed timestamp. With
// DisableObservabilityAnnotations, the controller does not persist the
// annotation and any claim write drops it from the in-memory claim, so it
// falls back to observedTimes without recording a new entry.
func (r *SandboxClaimReconciler) claimObservedTime(claim *extensionsv1beta1.SandboxClaim) string {
	if observedTime := claim.Annotations[asmetrics.ObservabilityAnnotation]; observedTime != "" || !r.DisableObservabilityAnnotations {
		return observedTime
	}
	key := types.NamespacedName{Name: claim.Name, Namespace: claim.Namespace}
	if entry, ok := r.observedTimes.Load(key); ok && entry.uid == claim.UID {
		return entry.timestamp.Format(time.RFC3339Nano)
	}
	return ""
}

// drainObservedTime removes the observedTimes entry for a claim if the UID
// matches. This is safe to call even when no entry exists.
func (r *SandboxClaimReconciler) drainObservedTime(claim *extensionsv1beta1.SandboxClaim) {
	key := types.NamespacedName{Name: claim.Name, Namespace: claim.Namespace}
	if entry, ok := r.observedTimes.Load(key); ok && entry.uid == claim.UID {
		r.observedTimes.CompareAndDelete(key, entry)
	}
}

// backfillFirstReadyAnnotation stamps the ClaimFirstReadyAnnotation with a
// sentinel value when the claim was previously Ready but the annotation is
// missing (e.g. a prior Patch failed). This arms the persistent guard so that
// future readiness flaps stop recording duplicate metrics. The guard fails open:
// if both the original timestamp Patch and this backfill Patch keep failing,
// each subsequent NotReady->Ready transition can re-record metrics until one of
// those Patches succeeds. The sentinel value is used instead of a timestamp to
// signal that the actual first-ready time is unknown.
func (r *SandboxClaimReconciler) backfillFirstReadyAnnotation(ctx context.Context, claim *extensionsv1beta1.SandboxClaim) error {
	if claim.Annotations[asmetrics.ClaimFirstReadyAnnotation] != "" {
		return nil
	}
	patch := client.MergeFrom(claim.DeepCopy())
	if claim.Annotations == nil {
		claim.Annotations = make(map[string]string)
	}
	claim.Annotations[asmetrics.ClaimFirstReadyAnnotation] = asmetrics.ClaimFirstReadyUnknownSentinel
	if err := r.Patch(ctx, claim, patch); err != nil {
		return fmt.Errorf("backfill claim first-ready annotation: %w", err)
	}
	return nil
}

// recordClientClaimStartupLatency records the client claim startup latency based on annotation.
func (r *SandboxClaimReconciler) recordClientClaimStartupLatency(ctx context.Context, claim *extensionsv1beta1.SandboxClaim, launchType string, templateName string) {
	logger := log.FromContext(ctx)
	clientRequestTime := claim.Annotations[asmetrics.ClientAnnotation]
	if clientRequestTime == "" {
		return
	}
	requestTime, err := time.Parse(time.RFC3339Nano, clientRequestTime)
	if err != nil {
		// Debug level: user-controlled annotation, avoid log spam on every reconcile.
		logger.V(1).Info("Failed to parse client request time", "value", clientRequestTime, "error", err)
		return
	}
	asmetrics.RecordClientClaimStartupLatency(ctx, requestTime, launchType, templateName)
}

// recordCreationLatencyMetric detects and records transitions to Ready state.
// It returns an error when the first-ready annotation fails to persist so that
// the reconciler retries. The retry is safe because the status already has
// Ready=True persisted, so the oldReady guard prevents duplicate metric recording.
func (r *SandboxClaimReconciler) recordCreationLatencyMetric(
	ctx context.Context,
	claim *extensionsv1beta1.SandboxClaim,
	oldStatus *extensionsv1beta1.SandboxClaimStatus,
	sandbox *v1beta1.Sandbox,
) error {
	logger := log.FromContext(ctx)

	newStatus := &claim.Status
	newReady := meta.FindStatusCondition(newStatus.Conditions, string(v1beta1.SandboxConditionReady))
	oldReady := meta.FindStatusCondition(oldStatus.Conditions, string(v1beta1.SandboxConditionReady))
	wasReady := oldReady != nil && oldReady.Status == metav1.ConditionTrue

	if newReady == nil || newReady.Status != metav1.ConditionTrue {
		// Not Ready yet. If the claim was previously Ready but the annotation
		// is missing (prior Patch failed), backfill it now so the persistent
		// guard is armed before the claim can flap back to Ready.
		if wasReady {
			r.drainObservedTime(claim)
			return r.backfillFirstReadyAnnotation(ctx, claim)
		}
		return nil
	}

	if wasReady {
		// Already Ready before this reconcile; drain any entry re-added by a
		// post-Ready UpdateFunc and backfill the annotation if needed.
		r.drainObservedTime(claim)
		return r.backfillFirstReadyAnnotation(ctx, claim)
	}

	// Persistent guard: if the first-ready annotation is already set, metrics were
	// already recorded for this claim on a previous reconcile. This prevents duplicate
	// histogram observations when readiness flaps (Ready → NotReady → Ready).
	if claim.Annotations[asmetrics.ClaimFirstReadyAnnotation] != "" {
		r.drainObservedTime(claim)
		return nil
	}

	launchType := getLaunchType(sandbox)

	sandboxName := "none"
	if sandbox != nil {
		sandboxName = sandbox.Name
	}

	templateName := r.resolveTemplateName(sandbox)

	logger.V(1).Info("SandboxClaim is marked as Ready", "claim", claim.Name, "sandbox", sandboxName, "duration", time.Since(claim.CreationTimestamp.Time))

	r.recordClaimStartupLatency(ctx, claim, launchType, templateName)
	r.recordControllerStartupLatency(ctx, claim, launchType, templateName)
	r.recordClientClaimStartupLatency(ctx, claim, launchType, templateName)

	// Stamp the first-ready annotation to prevent duplicate metric recording on
	// re-Ready events (e.g. readiness probe flaps).
	patch := client.MergeFrom(claim.DeepCopy())
	if claim.Annotations == nil {
		claim.Annotations = make(map[string]string)
	}
	claim.Annotations[asmetrics.ClaimFirstReadyAnnotation] = time.Now().UTC().Format(time.RFC3339Nano)
	if err := r.Patch(ctx, claim, patch); err != nil {
		return fmt.Errorf("stamp claim first-ready annotation: %w", err)
	}
	return nil
}

func hasSandboxExpiredCondition(conditions []metav1.Condition) bool {
	readyCondition := meta.FindStatusCondition(conditions, string(v1beta1.SandboxConditionReady))
	return readyCondition != nil && readyCondition.Reason == v1beta1.SandboxReasonExpired
}

func hasClaimExpiredCondition(conditions []metav1.Condition) bool {
	readyCondition := meta.FindStatusCondition(conditions, string(v1beta1.SandboxConditionReady))
	return readyCondition != nil && readyCondition.Reason == extensionsv1beta1.ClaimExpiredReason
}

// sandboxEventHandler implements handler.EventHandler for the SandboxClaimReconciler.
type sandboxEventHandler struct {
	sandboxQueue queue.SandboxQueue
}

func (h *sandboxEventHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.Update(ctx, event.UpdateEvent{ObjectOld: &v1beta1.Sandbox{}, ObjectNew: e.Object}, q)
}

func (h *sandboxEventHandler) Update(ctx context.Context, e event.UpdateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	newSandbox, ok := e.ObjectNew.(*v1beta1.Sandbox)
	if !ok {
		return
	}
	oldSandbox, ok := e.ObjectOld.(*v1beta1.Sandbox)
	if !ok {
		return
	}

	newAdoptable := isAdoptable(newSandbox) == nil
	oldAdoptable := isAdoptable(oldSandbox) == nil

	logger := log.FromContext(ctx)

	oldWarmPoolName := getWarmPoolName(oldSandbox)
	newWarmPoolName := getWarmPoolName(newSandbox)

	poolChanged := oldWarmPoolName != newWarmPoolName
	nodeScheduled := oldSandbox.Status.NodeName != newSandbox.Status.NodeName
	oldKey := sandboxKeyFromSandbox(oldSandbox)
	newKey := sandboxKeyFromSandbox(newSandbox)
	metadataChanged := oldKey.Ready != newKey.Ready ||
		!oldKey.ReadySince.Equal(newKey.ReadySince) ||
		oldKey.TemplateRefHash != newKey.TemplateRefHash ||
		oldKey.TemplateHash != newKey.TemplateHash

	if (!oldAdoptable && newAdoptable) || (newAdoptable && (poolChanged || nodeScheduled || metadataChanged)) {
		logger.V(1).Info("Adding/updating sandbox in warm pool queue", "warmPool", newWarmPoolName, "namespace", newSandbox.Namespace, "sandbox", newKey)
		if newWarmPoolName != "" {
			h.sandboxQueue.Add(queue.GetNamespacedWarmPoolName(newSandbox.Namespace, newWarmPoolName), newKey)
		}
	}
}

func sandboxKeyFromSandbox(sb *v1beta1.Sandbox) queue.SandboxKey {
	ready, readySince := sandboxReadyState(sb)
	rv, _ := strconv.ParseUint(sb.ResourceVersion, 10, 64)
	return queue.SandboxKey{
		Namespace:       sb.Namespace,
		Name:            sb.Name,
		ResourceVersion: rv,
		NodeName:        sb.Status.NodeName,
		TemplateRefHash: sb.Labels[sandboxTemplateRefHash],
		TemplateHash:    sandboxQueueTemplateHash(sb),
		Ready:           ready,
		ReadySince:      readySince,
	}
}

func sandboxQueueTemplateHash(sb *v1beta1.Sandbox) string {
	// Always derive the queue blueprint hash from the live semantic blueprint
	// fields of Spec.SandboxBlueprint so direct blueprint edits (even on labeled
	// sandboxes whose SandboxTemplateHashLabel is unchanged) immediately produce
	// a new hash and legacy unlabeled sandboxes with identical blueprints share
	// a single hash.
	hash, err := computeSemanticBlueprintHash(&sb.Spec.SandboxBlueprint)
	if err != nil {
		return ""
	}
	return hash
}

func sandboxReadyState(sb *v1beta1.Sandbox) (bool, time.Time) {
	cond := meta.FindStatusCondition(sb.Status.Conditions, string(v1beta1.SandboxConditionReady))
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return false, time.Time{}
	}
	return true, cond.LastTransitionTime.Time
}

func (h *sandboxEventHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	// Generic events are not typically used for pod lifecycle changes we care about.
}

func verifySandboxCandidate(candidate *v1beta1.Sandbox, claim *extensionsv1beta1.SandboxClaim) error {
	if candidate.Namespace != claim.Namespace {
		return fmt.Errorf("%w: sandbox is in %q, claim is in %q", ErrCrossNamespaceAdoption, candidate.Namespace, claim.Namespace)
	}

	if err := isAdoptable(candidate); err != nil {
		return err
	}

	warmPoolName := getWarmPoolName(candidate)
	if warmPoolName == "" || warmPoolName != claim.Spec.WarmPoolRef.Name {
		return fmt.Errorf("incorrect warm pool, expected %v", claim.Spec.WarmPoolRef.Name)
	}
	return nil
}

// isAdoptable evaluates static ownership and validity only.
// Transient runtime conditions (e.g., waiting for PodIPs or image pulling)
// MUST NOT be checked here; failures in isAdoptable trigger permanent queue
// eviction and premature claim unassignments. Transient checks belong in getCandidate.
func isAdoptable(candidate *v1beta1.Sandbox) error {
	if !candidate.DeletionTimestamp.IsZero() {
		return fmt.Errorf("sandbox is deleted")
	}
	if _, ok := candidate.Labels[warmPoolSandboxLabel]; !ok {
		return fmt.Errorf("sandbox is missing the warm pool sandbox label")
	}
	if _, ok := candidate.Labels[sandboxTemplateRefHash]; !ok {
		return fmt.Errorf("sandbox is missing the sandbox template ref hash label")
	}

	controllerRef := metav1.GetControllerOf(candidate)
	if controllerRef == nil {
		return fmt.Errorf("sandbox %s/%s is unowned and cannot be safely adopted", candidate.Namespace, candidate.Name)
	}
	// Owner references keep the apiVersion that was current when they were
	// written and are not rewritten by storage migration, so warm sandboxes
	// created by a pre-v1beta1 pool controller still carry the v1alpha1
	// group version after an upgrade. Match on group+kind, not version.
	if !utils.MatchesGroupKind(controllerRef, extensionsv1beta1.GroupVersion.Group, extensionsv1beta1.SandboxWarmPoolKind) {
		return fmt.Errorf("sandbox %s/%s is not managed by warm pool. Controller: %v", candidate.Namespace, candidate.Name, controllerRef)
	}
	return nil
}

func (h *sandboxEventHandler) Delete(ctx context.Context, e event.DeleteEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	sandbox, ok := e.Object.(*v1beta1.Sandbox)
	if !ok {
		return
	}

	warmPoolName := getWarmPoolName(sandbox)

	if warmPoolName != "" {
		key := queue.SandboxKey{
			Namespace: sandbox.Namespace,
			Name:      sandbox.Name,
		}

		namespacedWarmPoolName := queue.GetNamespacedWarmPoolName(sandbox.Namespace, warmPoolName)

		// Actively delete the Ghost Pod from the memory queue
		logger := log.FromContext(ctx)
		logger.V(1).Info("Removing deleted sandbox from warm pool queue", "namespace", sandbox.Namespace, "sandbox", key)
		h.sandboxQueue.RemoveItem(namespacedWarmPoolName, key)
	}
}

type warmPoolEventHandler struct {
	sandboxQueue queue.SandboxQueue
}

func (h *warmPoolEventHandler) Create(_ context.Context, _ event.CreateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}
func (h *warmPoolEventHandler) Update(_ context.Context, _ event.UpdateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}
func (h *warmPoolEventHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *warmPoolEventHandler) Delete(ctx context.Context, e event.DeleteEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	warmPool, ok := e.Object.(*extensionsv1beta1.SandboxWarmPool)
	if !ok {
		return
	}

	namespacedWarmPoolName := queue.GetNamespacedWarmPoolName(warmPool.Namespace, warmPool.Name)
	logger := log.FromContext(ctx)
	logger.Info("SandboxWarmPool deleted, cleaning up memory queue", "namespace", warmPool.Namespace, "warmPool", warmPool.Name)

	// Actively drop the entire queue from memory
	h.sandboxQueue.RemoveQueue(namespacedWarmPoolName)
}

func getWarmPoolName(obj metav1.Object) string {
	if ctrl := metav1.GetControllerOf(obj); utils.MatchesGroupKind(ctrl, extensionsv1beta1.GroupVersion.Group, extensionsv1beta1.SandboxWarmPoolKind) {
		return ctrl.Name
	}
	for _, ref := range obj.GetOwnerReferences() {
		if utils.MatchesGroupKind(&ref, extensionsv1beta1.GroupVersion.Group, extensionsv1beta1.SandboxWarmPoolKind) {
			return ref.Name
		}
	}
	return ""
}

func shouldSuppressError(err error) bool {
	for _, target := range suppressErrors {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}
