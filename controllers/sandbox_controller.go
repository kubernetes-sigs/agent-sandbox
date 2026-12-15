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
	"hash/fnv"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
	"sigs.k8s.io/agent-sandbox/internal/utils"
)

const (
	// podSandboxNameHashIndex is the cache field index over the
	// SandboxNameHashLabel value on Pods, so per-reconcile pod lookups are O(1).
	podSandboxNameHashIndex     = ".metadata.labels[" + sandboxv1beta1.SandboxNameHashLabel + "]"
	sandboxControllerFieldOwner = "sandbox-controller"
	immediateRequeueDelay       = time.Millisecond
	// podMetadataFlushBound caps how long a write-behind pod metadata patch
	// may stay pending. The pod metadata patch on the warm-pool adoption path
	// is what strips the cluster-autoscaler.kubernetes.io/safe-to-evict
	// annotation from the live Pod; the accepted risk bound for that eviction
	// window is <1s (cluster-autoscaler scan intervals are 10s+, so a
	// sub-second deferral cannot realistically lose the race), hence pod
	// patches always flush within min(window, 1s).
	podMetadataFlushBound = time.Second

	// recreateBackoffBase / recreateBackoffMax are Job-style intervals used by
	// Deployment-pattern in-memory backoff for failedPodPolicy=Recreate.
	recreateBackoffBase = 5 * time.Second
	recreateBackoffMax  = 5 * time.Minute
	// recreateBackoffResetAfter is how long a replacement Pod must have been
	// continuously observed Running before backoff is cleared. Matches kubelet
	// CrashLoopBackOff decay (2 × max backoff).
	recreateBackoffResetAfter  = 2 * recreateBackoffMax
	recreateBackoffEventReason = "SandboxPodRecreateBackoff"
	// Event reasons for Sandbox events that have no matching Ready condition reason to reuse.
	eventReasonSandboxReady           = "SandboxReady"
	eventReasonSandboxPodCreated      = "SandboxPodCreated"
	eventReasonSandboxPodCreateFailed = "SandboxPodCreateFailed"
)

// PodCacheTransform is a client-go informer transform for the manager's Pod
// cache. It strips fields the controllers never read, before the object is
// stored, so cache memory and per-event JSON decode garbage stay O(what we
// use) instead of O(pod spec):
//
//   - metadata.managedFields: written via server-side apply by the kubelet on
//     every status update and never read by any controller here.
//   - metadata.finalizers: never read on Pods by any controller in this repo
//     (the sandboxes/finalizers RBAC is for the Sandbox CR itself, not Pods).
//     Stripping is safe and saves a trivial amount of memory.
//   - spec: the only spec field any controller reads is spec.nodeName
//     (propagated to Sandbox status), so it is the only field preserved. The
//     pod spec the controller WRITES is built from the Sandbox's PodTemplate
//     (reconcilePod's create path), never from the cached pod, and every pod write in this
//     repo is a metadata-only merge patch diffed against the same transformed
//     cache object — stripped fields appear on neither side of the diff, so
//     they can never leak into (or be deleted by) a patch. See
//     TestPodCacheTransformMergePatchUnaffected.
//
// metadata (labels/annotations/ownerRefs) and status are kept in full.
// Non-pod inputs (e.g. cache.DeletedFinalStateUnknown tombstones) pass
// through unchanged.
func PodCacheTransform(obj any) (any, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	pod.ManagedFields = nil
	pod.Finalizers = nil
	pod.Spec = corev1.PodSpec{NodeName: pod.Spec.NodeName}
	return pod, nil
}

// resourceOwnership represents the ownership state of a Kubernetes resource relative to a Sandbox.
type resourceOwnership int

const (
	// resourceOwnedBySandbox indicates the resource's controllerRef points to this Sandbox.
	resourceOwnedBySandbox resourceOwnership = iota
	// resourceUnowned indicates the resource has no controllerRef.
	resourceUnowned
	// resourceOwnedByOther indicates the resource's controllerRef points to a different controller.
	resourceOwnedByOther
)

// checkOwnership determines whether a Kubernetes resource is owned by the given Sandbox,
// has no controller, or is owned by a different controller.
// It returns both the ownership classification and the controller reference (if any),
// so callers can log owner details without redundant GetControllerOf calls.
func checkOwnership(obj client.Object, sandbox *sandboxv1beta1.Sandbox) (resourceOwnership, *metav1.OwnerReference) {
	controllerRef := metav1.GetControllerOf(obj)
	if controllerRef == nil {
		return resourceUnowned, nil
	}
	if controllerRef.UID == sandbox.UID {
		return resourceOwnedBySandbox, controllerRef
	}
	return resourceOwnedByOther, controllerRef
}

// sandboxCanAdopt reports whether the Sandbox may take ownership of an
// unowned child. It reads the Sandbox from the API server because the
// informer cache can show a child released by an orphan delete before it
// shows the Sandbox's deletionTimestamp. The garbage collector orphans
// dependents only after the deletion is recorded, so a read made after the
// child was seen unowned observes it.
func (r *SandboxReconciler) sandboxCanAdopt(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) (bool, error) {
	live := &sandboxv1beta1.Sandbox{}
	if err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(sandbox), live); err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to read Sandbox before adopting a child: %w", err)
	}
	return live.UID == sandbox.UID && live.DeletionTimestamp.IsZero(), nil
}

// liveReader returns APIReader, or Client when it is unset.
func (r *SandboxReconciler) liveReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// isOwnedBySandbox reports whether pod is non-nil and owned by the given Sandbox.
func isOwnedBySandbox(pod *corev1.Pod, sandbox *sandboxv1beta1.Sandbox) bool {
	if pod == nil {
		return false
	}
	ownership, _ := checkOwnership(pod, sandbox)
	return ownership == resourceOwnedBySandbox
}

// multipleSandboxPodsError reports an ownership invariant violation. It is
// distinct from transient reconcile errors so the controller can surface a
// stable condition without hot-looping until a Pod event changes the state.
type multipleSandboxPodsError struct {
	count int
}

func (e *multipleSandboxPodsError) Error() string {
	return fmt.Sprintf("multiple Pods (%d) are controlled by this Sandbox; refusing to choose or create a Pod", e.count)
}

func asMultipleSandboxPodsError(err error) *multipleSandboxPodsError {
	if multiplePodsErr, ok := errors.AsType[*multipleSandboxPodsError](err); ok {
		return multiplePodsErr
	}
	return nil
}

func isMultipleSandboxPodsError(err error) bool {
	return asMultipleSandboxPodsError(err) != nil
}

// sandboxOwnedPods filters tracking-label candidates by controller owner UID.
// The tracking label is only an index; ownership is the authoritative mapping.
func sandboxOwnedPods(pods []corev1.Pod, sandbox *sandboxv1beta1.Sandbox) []*corev1.Pod {
	owned := make([]*corev1.Pod, 0, len(pods))
	for i := range pods {
		if isOwnedBySandbox(&pods[i], sandbox) {
			owned = append(owned, &pods[i])
		}
	}
	return owned
}

func containsPod(pods []*corev1.Pod, pod *corev1.Pod) bool {
	for _, candidate := range pods {
		if candidate.Namespace == pod.Namespace && candidate.Name == pod.Name {
			return true
		}
	}
	return false
}

// resolvePodName returns the name of the pod associated with the given Sandbox. A Sandbox that adopted a warm pool
// pod before the refactor to make the warm pool create full Sandbox CRs may still carry the agents.x-k8s.io/pod-name
// annotation which holds the Pod's real name. Otherwise, the Pod name is the same as the Sandbox name.
func resolvePodName(sandbox *sandboxv1beta1.Sandbox) string {
	if name, ok := sandbox.Annotations[sandboxv1beta1.SandboxPodNameAnnotation]; ok && name != "" {
		return name
	}
	return sandbox.Name
}

// MergeVolumeClaimVolumes merges PVC-backed volumes into an existing volume
// list, replacing any volumes with matching names. This follows StatefulSet
// semantics where volumeClaimTemplate volumes take priority.
func MergeVolumeClaimVolumes(existing []corev1.Volume, pvcVolumes []corev1.Volume) []corev1.Volume {
	if len(pvcVolumes) == 0 {
		return existing
	}
	vctNames := make(map[string]struct{}, len(pvcVolumes))
	for _, v := range pvcVolumes {
		vctNames[v.Name] = struct{}{}
	}
	filtered := make([]corev1.Volume, 0, len(existing))
	for _, v := range existing {
		if _, ok := vctNames[v.Name]; !ok {
			filtered = append(filtered, v)
		}
	}
	return append(filtered, pvcVolumes...)
}

var (
	// Scheme for use by sandbox controllers. Registers required types for client.
	Scheme = runtime.NewScheme()
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(Scheme))
	utilruntime.Must(sandboxv1beta1.AddToScheme(Scheme))
}

// lifecycleTimeEntry stores a controller-observed lifecycle start timestamp and
// the UID of the Sandbox so same-named successors cannot consume stale entries.
type lifecycleTimeEntry struct {
	timestamp     time.Time
	uid           types.UID
	errorRecorded bool
}

// lifecycleTimeMap is a type-safe wrapper around sync.Map that stores lifecycleTimeEntry values.
type lifecycleTimeMap struct {
	inner sync.Map
}

func (m *lifecycleTimeMap) Load(key types.NamespacedName) (lifecycleTimeEntry, bool) {
	val, ok := m.inner.Load(key)
	if !ok {
		return lifecycleTimeEntry{}, false
	}
	return val.(lifecycleTimeEntry), true
}

func (m *lifecycleTimeMap) Store(key types.NamespacedName, entry lifecycleTimeEntry) {
	m.inner.Store(key, entry)
}

func (m *lifecycleTimeMap) Delete(key types.NamespacedName) {
	m.inner.Delete(key)
}

// anchor seeds a start timestamp for key/uid unless uid already has one, and reports whether it did.
func (m *lifecycleTimeMap) anchor(key types.NamespacedName, uid types.UID, now time.Time) bool {
	if entry, ok := m.Load(key); ok && entry.uid == uid {
		return false
	}
	m.Store(key, lifecycleTimeEntry{timestamp: now, uid: uid})
	return true
}

// take removes and returns the start time for key if its entry belongs to uid.
func (m *lifecycleTimeMap) take(key types.NamespacedName, uid types.UID) (time.Time, bool) {
	entry, ok := m.Load(key)
	if !ok || entry.uid != uid {
		return time.Time{}, false
	}
	m.Delete(key)
	return entry.timestamp, true
}

// markError marks the anchored entry for key/uid as having recorded an error.
// Returns true only on the first call for that entry.
func (m *lifecycleTimeMap) markError(key types.NamespacedName, uid types.UID) bool {
	entry, ok := m.Load(key)
	if !ok || entry.uid != uid || entry.errorRecorded {
		return false
	}
	entry.errorRecorded = true
	m.Store(key, entry)
	return true
}

// SandboxReconciler reconciles a Sandbox object.
type SandboxReconciler struct {
	client.Client
	// APIReader reads directly from the API server, bypassing the informer
	// cache. Used to confirm that a Sandbox still exists and is not being
	// deleted before it adopts an unowned child, and to read a child that
	// Create reported as existing before the cache shows it. Falls back to
	// Client when unset (e.g. in unit tests with a fake client).
	APIReader     client.Reader
	Scheme        *runtime.Scheme
	Recorder      events.EventRecorder
	Tracer        asmetrics.Instrumenter
	ClusterDomain string

	// suspendStartTimes and resumeStartTimes self-time in-flight suspend and
	// resume transitions per Sandbox key (NamespacedName), guarded by UID.
	// In-memory only; transitions in flight across a controller restart are not timed.
	suspendStartTimes lifecycleTimeMap
	resumeStartTimes  lifecycleTimeMap

	// WriteBehindWindow, when > 0, defers this controller's RECOVERABLE
	// metadata-only write — the pod label/annotation reconciliation patch —
	// via RequeueAfter: the reconcile pass
	// that detects the drift SKIPS the patch and returns
	// ctrl.Result{RequeueAfter: <remaining window>}; the pass that runs once
	// the window has elapsed recomputes the desired metadata from informer
	// state and issues ONE targeted merge patch. Coalescing comes from the
	// workqueue itself: redeliveries of the object within the window dedup
	// in the queue, and every deferring pass recomputes the FULL desired
	// state, so N deferred detections still flush as a single patch.
	//
	// 0 (the default) preserves the fully synchronous behavior on the exact
	// same code paths. Only a write that the next level-based reconcile
	// recomputes verbatim from informer state is deferred, so no mutation
	// payload is ever held in memory and a crash cannot lose one. Writes
	// that are NOT recoverable this way (status writes, ownerRef changes,
	// creates/deletes) are never deferred. Gated by the
	// --sandbox-write-behind-window flag.
	WriteBehindWindow time.Duration

	// deferralClock records when each request's pending deferral was first
	// observed — timestamp-only, no mutation payload; see deferredWriteClock
	// for why this one piece of in-memory state is unavoidable and why
	// losing it is harmless.
	deferralClock deferredWriteClock

	// recreateBackoff delays Pod creates after failedPodPolicy=Recreate
	// deletes a Failed Pod (Deployment-style in-memory backoff).
	recreateBackoff recreateBackoff

	// Only Sandbox watch events admit new UIDs, excluding the initial inventory.
	// Removing a UID after Ready consumes its eligibility, so subsequent readiness
	// flaps cannot record again. A restart excludes even previously suspended
	// Sandboxes, at the cost of missing startups that span controller runs.
	creationMetricsMu      sync.Mutex
	pendingCreationMetrics map[types.UID]struct{}
}

//+kubebuilder:rbac:groups=agents.x-k8s.io,resources=sandboxes,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=agents.x-k8s.io,resources=sandboxes/finalizers,verbs=get;update;patch
//+kubebuilder:rbac:groups=agents.x-k8s.io,resources=sandboxes/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the Sandbox object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.14.1/pkg/reconcile
func (r *SandboxReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	sandbox := &sandboxv1beta1.Sandbox{}
	if err := r.Get(ctx, req.NamespacedName, sandbox); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("sandbox resource not found. Ignoring since object must be deleted")
			r.suspendStartTimes.Delete(req.NamespacedName)
			r.resumeStartTimes.Delete(req.NamespacedName)
			r.deferralClock.clear(req.NamespacedName)
			r.recreateBackoff.clear(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Start Tracing Span
	initialAttrs := map[string]string{
		"sandbox.name":      sandbox.Name,
		"sandbox.namespace": sandbox.Namespace,
	}
	if val, ok := sandbox.Labels[sandboxv1beta1.CreatedByLabel]; ok {
		initialAttrs[sandboxv1beta1.CreatedByLabel] = asmetrics.NormalizeCreatedBy(val)
	}
	ctx, end := r.Tracer.StartSpan(ctx, sandbox, "ReconcileSandbox", initialAttrs)
	defer end()

	// If the sandbox is being deleted, do nothing
	if !sandbox.DeletionTimestamp.IsZero() {
		logger.Info("Sandbox is being deleted")
		r.suspendStartTimes.Delete(req.NamespacedName)
		r.resumeStartTimes.Delete(req.NamespacedName)
		r.deferralClock.clear(req.NamespacedName)
		r.recreateBackoff.clear(req.NamespacedName)
		r.forgetSandboxCreationMetrics(sandbox.UID)
		return ctrl.Result{}, nil
	}

	// Backoff only has meaning while this Sandbox can recreate Failed Pods.
	// Clearing it when the policy is disabled or the Sandbox is suspended also
	// prevents retained, inactive Sandboxes from accumulating controller memory.
	if !sandboxRecreatesFailedPods(sandbox) || sandbox.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended {
		r.recreateBackoff.clear(req.NamespacedName)
	}

	// Initialize trace ID for active resources missing an ID (inline, no re-reconcile)
	tc := r.Tracer.GetTraceContext(ctx)
	if tc != "" && (sandbox.Annotations == nil || sandbox.Annotations[asmetrics.TraceContextAnnotation] == "") {
		patch := client.MergeFrom(sandbox.DeepCopy())
		if sandbox.Annotations == nil {
			sandbox.Annotations = make(map[string]string)
		}
		sandbox.Annotations[asmetrics.TraceContextAnnotation] = tc

		if err := r.Patch(ctx, sandbox, patch); err != nil {
			return ctrl.Result{}, err
		}
	}

	oldStatus := sandbox.Status.DeepCopy()
	oldResourceVersion := sandbox.ResourceVersion
	var err error
	sandboxDeleted := false
	result := ctrl.Result{}

	expired, _ := checkSandboxExpiry(sandbox, time.Now())
	if expired {
		r.recreateBackoff.clear(req.NamespacedName)
		if !sandboxMarkedExpired(sandbox) {
			setSandboxExpiredCondition(sandbox)
			if statusUpdateErr := r.updateStatus(ctx, oldStatus, oldResourceVersion, sandbox); statusUpdateErr != nil {
				return ctrl.Result{}, statusUpdateErr
			}
			return ctrl.Result{RequeueAfter: immediateRequeueDelay}, nil
		}

		logger.Info("Sandbox has expired, deleting child resources and checking shutdown policy")
		sandboxDeleted, err = r.handleSandboxExpiry(ctx, sandbox)
	} else {
		// Per-pass deferral view for the recoverable pod metadata patch
		// (--sandbox-write-behind-window > 0). The pod patch bound caps the
		// deferral: the safe-to-evict strip must land within
		// min(window, podMetadataFlushBound).
		var wd *writeDeferral
		if r.WriteBehindWindow > 0 {
			wd = &writeDeferral{
				clock:  &r.deferralClock,
				key:    req.NamespacedName,
				window: min(r.WriteBehindWindow, podMetadataFlushBound),
			}
		}
		var recreateRequeue time.Duration
		recreateRequeue, err = r.reconcileChildResources(ctx, sandbox, wd)
		if _, conflict := errors.AsType[*childResourceConflictError](err); conflict {
			// Retry without publishing status derived from stale child objects.
			return ctrl.Result{}, err
		}
		expiredAfterReconcile, requeueAfter := checkSandboxExpiry(sandbox, time.Now())
		result.RequeueAfter = requeueAfter
		if expiredAfterReconcile {
			r.recreateBackoff.clear(req.NamespacedName)
			setSandboxExpiredCondition(sandbox)
			result.RequeueAfter = immediateRequeueDelay
		}
		if recreateRequeue > 0 && (result.RequeueAfter == 0 || recreateRequeue < result.RequeueAfter) {
			result.RequeueAfter = recreateRequeue
		}
		if wd != nil && err == nil {
			if wd.deferred {
				// A recoverable write was skipped this pass: wake this
				// request when its deferral window elapses. The requeue is
				// rate-limit-free (RequeueAfter → Forget + AddAfter) and
				// dedups with any earlier pending requeue for the key.
				if result.RequeueAfter == 0 || wd.wait < result.RequeueAfter {
					result.RequeueAfter = wd.wait
				}
			} else {
				// Nothing pending (no drift, or the due write flushed):
				// drop the deferral clock entry for this request.
				r.deferralClock.clear(req.NamespacedName)
			}
		}
	}

	if !sandboxDeleted {
		// Update status
		if statusUpdateErr := r.updateStatus(ctx, oldStatus, oldResourceVersion, sandbox); statusUpdateErr != nil {
			// Surface update error
			err = errors.Join(err, statusUpdateErr)
		}
	}

	// Avoid a retry thundering-herd when we delete a namespace and the pod happens to be deleted before the sandbox.
	if isNamespaceTerminatingError(err) {
		return ctrl.Result{RequeueAfter: namespaceTerminatingRequeue}, nil
	}

	// return errors seen
	return result, err
}

// namespaceTerminatingRequeue is how long to wait before re-checking a
// Sandbox whose namespace is terminating; normally it is gone by then.
const namespaceTerminatingRequeue = 30 * time.Second

type childResourceConflictError struct {
	err error
}

func (e *childResourceConflictError) Error() string { return e.err.Error() }
func (e *childResourceConflictError) Unwrap() error { return e.err }

func (r *SandboxReconciler) reconcileChildResources(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, wd *writeDeferral) (time.Duration, error) {
	// Create a hash from the sandbox.Name and use it as label value
	nameHash := NameHash(sandbox.Name)

	var allErrors error
	var conditionErrors error

	// recordChildErr routes a child-resource reconcile error. It always feeds the
	// condition error set (so the Ready condition reflects the failure), but a
	// permanent apiserver validation error (Invalid) is deliberately kept out of
	// allErrors, which is what Reconcile returns. Returning such an error would
	// make controller-runtime requeue and re-log (at error level, with a
	// stacktrace) a create that can never succeed on retry -- for example a
	// Sandbox name that yields a Service name over Kubernetes' 63-character limit
	// -- hot-looping until the Sandbox is recreated. These permanent
	// misconfigurations surface only through Ready=False/InvalidConfiguration.
	recordChildErr := func(err error) {
		if err == nil {
			return
		}
		conditionErrors = errors.Join(conditionErrors, err)
		if k8serrors.IsInvalid(err) {
			return
		}
		allErrors = errors.Join(allErrors, err)
	}

	// Reconcile PVCs from volumeClaimTemplates
	recordChildErr(r.reconcilePVCs(ctx, sandbox, nameHash))

	pod, recreateRequeue, podErr := r.reconcilePod(ctx, sandbox, nameHash, wd)
	if isMultipleSandboxPodsError(podErr) {
		conditionErrors = errors.Join(conditionErrors, podErr)
		r.recordMultiplePodsEvent(sandbox, podErr)
	} else {
		recordChildErr(podErr)
	}

	// Ambiguous Pod ownership leaves enabled or unset Services unchanged.
	// Other Pod errors defer existing routing changes, but not creation or ports.
	// Explicit Service removal does not depend on Pod reconciliation succeeding.
	serviceDisabled := sandbox.Spec.Service != nil && !*sandbox.Spec.Service
	var svc *corev1.Service
	var svcErr error
	if serviceDisabled || !isMultipleSandboxPodsError(podErr) {
		svc, svcErr = r.reconcileService(ctx, sandbox, nameHash, podErr == nil)
		recordChildErr(svcErr)
	}

	// A failed PodDisruptionBudget is reported by DisruptionProtected, not by
	// Ready, because the Sandbox still serves traffic without it.
	protectionRequeue, protectionErr := r.reconcileDisruptionProtection(ctx, sandbox, nameHash, podErr)
	// A PodDisruptionBudget held by another owner is a permanent conflict, so
	// it is reported by DisruptionProtected only, not returned for retry.
	if !errors.Is(protectionErr, errDisruptionBudgetNotOwned) {
		allErrors = errors.Join(allErrors, protectionErr)
	}
	if protectionRequeue > 0 && (recreateRequeue == 0 || protectionRequeue < recreateRequeue) {
		recreateRequeue = protectionRequeue
	}

	if k8serrors.IsConflict(podErr) || k8serrors.IsConflict(svcErr) {
		// Include any independent errors in the retry, but defer all status
		// changes until the conflicting child writes can be reevaluated.
		return recreateRequeue, &childResourceConflictError{err: conditionErrors}
	}

	if svcErr == nil && podErr == nil && sandbox.UID != "" && (pod != nil || sandbox.Status.LabelSelector != "") {
		sandbox.Status.LabelSelector = sandboxv1beta1.SandboxNameHashLabel + "=" + nameHash + "," + sandboxv1beta1.SandboxUIDLabel + "=" + string(sandbox.UID)
	}
	if isOwnedBySandbox(pod, sandbox) {
		sandbox.Status.PodIPs = podIPsFromStatus(pod.Status.PodIPs)
		sandbox.Status.NodeName = pod.Spec.NodeName
	} else {
		sandbox.Status.PodIPs = nil
		sandbox.Status.NodeName = ""
	}

	// compute and set overall conditions
	for _, condition := range r.computeConditions(sandbox, conditionErrors, svc, pod, podErr) {
		meta.SetStatusCondition(&sandbox.Status.Conditions, condition)
	}

	return recreateRequeue, allErrors
}

func (r *SandboxReconciler) recordMultiplePodsEvent(sandbox *sandboxv1beta1.Sandbox, err error) {
	if r.Recorder == nil {
		return
	}
	ready := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	if ready != nil && ready.Reason == sandboxv1beta1.SandboxReasonMultiplePods {
		return
	}
	r.Recorder.Eventf(sandbox, nil, corev1.EventTypeWarning, sandboxv1beta1.SandboxReasonMultiplePods, "Reconciling", "%s", err.Error())
}

func (r *SandboxReconciler) computeConditions(sandbox *sandboxv1beta1.Sandbox, err error, svc *corev1.Service, pod *corev1.Pod, podErr error) []metav1.Condition {
	var conditions []metav1.Condition

	conditions = append(conditions, r.computeSuspendedCondition(sandbox, pod, podErr))

	if finished := r.computeFinishedCondition(sandbox, pod, podErr); finished != nil {
		conditions = append(conditions, *finished)
	}

	conditions = append(conditions, r.computePodScheduledCondition(sandbox, pod, podErr))

	conditions = append(conditions, r.computeReadyCondition(sandbox, err, svc, pod))

	return conditions
}

// computePodScheduledCondition mirrors the backing Pod's PodScheduled
// condition into the Sandbox so consumers can tell why a Sandbox is not
// scheduled (Unschedulable, SchedulingGated, ...) without Pod access. The
// Pod condition's status, reason and message are copied verbatim so future
// scheduler reasons flow through unchanged, except when an unscheduled Pod
// is terminating (DeletionTimestamp is set), which reports False with reason
// PodTerminating. metav1.Condition requires a non-empty reason, so an empty
// Pod reason maps to a fallback: PodScheduled for status True (the scheduler
// sets no reason on success — the expected case) and PodSchedulingUnknown
// for any other status missing a reason.
// When the Pod is confirmed absent, the condition reports False with reason
// PodAbsent. A Pod this Sandbox does not own counts as absent, so a foreign Pod
// holding the name cannot leak its scheduling state into this Sandbox's status.
func (r *SandboxReconciler) computePodScheduledCondition(sandbox *sandboxv1beta1.Sandbox, pod *corev1.Pod, podErr error) metav1.Condition {
	condition := metav1.Condition{
		Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
		ObservedGeneration: sandbox.Generation,
	}

	// Reconciling the Pod failed, so a nil pod does not prove the Pod is gone.
	// Report the scheduling state as unknown instead of PodAbsent, which would
	// read as "no backing Pod" on a transient API error.
	if pod == nil && podErr != nil {
		condition.Status = metav1.ConditionUnknown
		condition.Reason = sandboxv1beta1.SandboxReasonPodSchedulingUnknown
		condition.Message = "Pod state is unknown. Pod scheduling cannot be determined"
		return condition
	}

	if !isOwnedBySandbox(pod, sandbox) {
		condition.Status = metav1.ConditionFalse
		condition.Reason = sandboxv1beta1.SandboxReasonPodAbsent
		condition.Message = "Sandbox has no backing Pod"
		return condition
	}

	for _, podCond := range pod.Status.Conditions {
		if podCond.Type != corev1.PodScheduled {
			continue
		}
		if podCond.Status != corev1.ConditionTrue && !pod.DeletionTimestamp.IsZero() {
			condition.Status = metav1.ConditionFalse
			condition.Reason = sandboxv1beta1.SandboxReasonPodTerminating
			condition.Message = "Pod is terminating"
			return condition
		}
		condition.Status = metav1.ConditionStatus(podCond.Status)
		condition.Reason = podCond.Reason
		condition.Message = podCond.Message
		if condition.Reason == "" {
			if condition.Status == metav1.ConditionTrue {
				condition.Reason = sandboxv1beta1.SandboxReasonPodScheduled
			} else {
				condition.Reason = sandboxv1beta1.SandboxReasonPodSchedulingUnknown
			}
		}
		return condition
	}

	// Pod exists but the scheduler has not reported yet.
	condition.Status = metav1.ConditionUnknown
	condition.Reason = sandboxv1beta1.SandboxReasonPodSchedulingUnknown
	condition.Message = "Pod has not reported a PodScheduled condition yet"
	return condition
}

func (r *SandboxReconciler) computeSuspendedCondition(sandbox *sandboxv1beta1.Sandbox, pod *corev1.Pod, podErr error) metav1.Condition {
	// Initialize the Suspended condition which tracks only the suspension state, persisting once set.
	suspended := metav1.Condition{
		Type:               string(sandboxv1beta1.SandboxConditionSuspended),
		ObservedGeneration: sandbox.Generation,
		Status:             metav1.ConditionFalse,
		Reason:             sandboxv1beta1.SandboxReasonNotSuspended,
		Message:            "Sandbox is not suspended",
	}

	if sandbox.Spec.OperatingMode != sandboxv1beta1.SandboxOperatingModeSuspended {
		return suspended
	}

	if pod == nil && podErr != nil {
		suspended.Status = metav1.ConditionUnknown
		suspended.Reason = sandboxv1beta1.SandboxReasonSuspendedPodStateUnknown
		suspended.Message = "Pod state is unknown. Sandbox suspension cannot be confirmed"
		return suspended
	}

	if pod == nil {
		// Stable State: Fully Suspended
		suspended.Status = metav1.ConditionTrue
		suspended.Reason = sandboxv1beta1.SandboxReasonSuspendedPodTerminated
		suspended.Message = "Pod has been terminated. Sandbox is suspended"
		return suspended
	}

	if !isOwnedBySandbox(pod, sandbox) {
		suspended.Reason = sandboxv1beta1.SandboxReasonSuspendedPodNotOwned
		suspended.Message = "Refused to delete pod because it is not owned by this sandbox"
		return suspended
	}

	suspended.Reason = sandboxv1beta1.SandboxReasonSuspendedPodTerminating
	suspended.Message = "Pod is terminating. Sandbox is suspending"
	return suspended
}

func (r *SandboxReconciler) computeReadyCondition(sandbox *sandboxv1beta1.Sandbox, err error, svc *corev1.Service, pod *corev1.Pod) metav1.Condition {
	readyCondition := metav1.Condition{
		Type:               string(sandboxv1beta1.SandboxConditionReady),
		ObservedGeneration: sandbox.Generation,
		Message:            "",
		Status:             metav1.ConditionFalse,
		Reason:             sandboxv1beta1.SandboxReasonDependenciesNotReady,
	}

	if err != nil {
		if multiplePodsErr := asMultipleSandboxPodsError(err); multiplePodsErr != nil {
			readyCondition.Reason = sandboxv1beta1.SandboxReasonMultiplePods
			readyCondition.Message = multiplePodsErr.Error()
			return readyCondition
		}
		// A permanent apiserver validation error (e.g. a derived Service name over
		// the 63-character limit) is reported with a specific, actionable reason
		// rather than the generic ReconcilerError, and is not requeued upstream.
		if k8serrors.IsInvalid(err) {
			readyCondition.Reason = sandboxv1beta1.SandboxReasonInvalidConfiguration
			readyCondition.Message = err.Error()
			return readyCondition
		}
		readyCondition.Reason = sandboxv1beta1.SandboxReasonReconcilerError
		readyCondition.Message = "Error seen: " + err.Error()
		return readyCondition
	}

	isSuspended := sandbox.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended
	if isSuspended {
		readyCondition.Reason = sandboxv1beta1.SandboxReasonSuspended
		if pod != nil {
			readyCondition.Message = "Sandbox is suspending"
		} else {
			readyCondition.Message = "Sandbox is suspended"
		}
		return readyCondition
	}

	// A terminating Pod stays Running and Ready until its containers exit, and
	// the kubelet then sets Failed or Succeeded before removing it. Report the
	// whole window as not ready, including those terminal phases.
	if pod != nil && !pod.DeletionTimestamp.IsZero() {
		readyCondition.Reason = sandboxv1beta1.SandboxReasonPodTerminating
		readyCondition.Message = "Pod is terminating"
		return readyCondition
	}

	if pod != nil {
		switch pod.Status.Phase {
		case corev1.PodSucceeded:
			readyCondition.Reason = sandboxv1beta1.SandboxReasonPodSucceeded
			readyCondition.Message = "Pod completed successfully"
			return readyCondition
		case corev1.PodFailed:
			readyCondition.Reason = sandboxv1beta1.SandboxReasonPodFailed
			readyCondition.Message = "Pod failed"
			return readyCondition
		}
	}

	message := ""
	podReady := false
	if pod != nil {
		message = "Pod exists with phase: " + string(pod.Status.Phase)
		// Check if pod Ready condition is true
		if pod.Status.Phase == corev1.PodRunning {
			message = "Pod is Running but not Ready"
			for _, condition := range pod.Status.Conditions {
				if condition.Type == corev1.PodReady {
					if condition.Status == corev1.ConditionTrue {
						if len(pod.Status.PodIPs) == 0 {
							message = "Pod is Ready but has no podIPs yet"
						} else {
							message = "Pod is Ready"
							podReady = true
						}
					}
					break
				}
			}
		}
	} else {
		message = "Pod does not exist"
	}
	if pod != nil && !podReady && isOwnedBySandbox(pod, sandbox) {
		if issue := podContainerIssue(pod); issue != "" {
			message += "; " + issue
		}
	}

	// svcRequired: true if the sandbox explicitly requests a service or if a
	// service already exists.
	svcRequired := false
	if sandbox.Spec.Service != nil {
		svcRequired = *sandbox.Spec.Service
	} else if svc != nil {
		// Backward compatibility: require service readiness
		svcRequired = true
	}

	svcReady := true
	if svcRequired {
		svcReady = false
		if svc != nil {
			message += "; Service Exists"
			svcReady = true
		} else {
			message += "; Service does not exist"
		}
	}

	readyCondition.Message = message
	if podReady && svcReady {
		readyCondition.Status = metav1.ConditionTrue
		readyCondition.Reason = sandboxv1beta1.SandboxReasonDependenciesReady
	}

	return readyCondition
}

// startingWaitingReasons are the kubelet waiting reasons of a container that is
// starting normally, so they are not reported as an issue.
var startingWaitingReasons = map[string]bool{
	"ContainerCreating": true,
	"PodInitializing":   true,
}

// podContainerIssue describes the first container of pod that cannot start, or
// "" if there is none. Init containers come first because they gate the rest.
func podContainerIssue(pod *corev1.Pod) string {
	if issue := containerIssue("init container", pod.Status.InitContainerStatuses); issue != "" {
		return issue
	}
	return containerIssue("container", pod.Status.ContainerStatuses)
}

// containerIssue is built from stable fields only (name, reason, last exit
// reason). Kubelet messages and the restart count change on every backoff and
// would cost a status write each time.
func containerIssue(kind string, statuses []corev1.ContainerStatus) string {
	for _, cs := range statuses {
		waiting := cs.State.Waiting
		if waiting == nil || waiting.Reason == "" || startingWaitingReasons[waiting.Reason] {
			continue
		}
		if waiting.Reason != "CrashLoopBackOff" {
			return fmt.Sprintf("%s %q is waiting: %s", kind, cs.Name, waiting.Reason)
		}
		if last := cs.LastTerminationState.Terminated; last != nil && last.Reason != "" {
			return fmt.Sprintf("%s %q is in CrashLoopBackOff (last exit: %s)", kind, cs.Name, last.Reason)
		}
		return fmt.Sprintf("%s %q is in CrashLoopBackOff", kind, cs.Name)
	}
	return ""
}

func (r *SandboxReconciler) computeFinishedCondition(sandbox *sandboxv1beta1.Sandbox, pod *corev1.Pod, podErr error) *metav1.Condition {
	existing := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionFinished))
	suspended := sandbox.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended
	// Reconciling the Pod failed, so a nil pod does not prove the Pod is gone.
	lookupFailed := pod == nil && podErr != nil
	terminating := isOwnedBySandbox(pod, sandbox) && !pod.DeletionTimestamp.IsZero()

	// Keep the recorded value while suspended, while the Pod is terminating, and
	// when the Pod can't be read. Deleting the Pod doesn't undo a finished run,
	// the terminal phase the kubelet sets on a deleted Pod isn't a finish, and a
	// failed read proves nothing. Changing the status would move
	// lastTransitionTime, which restarts a SandboxClaim's ttlSecondsAfterFinished
	// and counts the finish again in agent_sandbox_finished_total.
	if suspended || terminating || lookupFailed {
		if existing == nil {
			return nil
		}
		kept := *existing
		kept.ObservedGeneration = sandbox.Generation
		return &kept
	}

	condition := &metav1.Condition{
		Type:               string(sandboxv1beta1.SandboxConditionFinished),
		Status:             metav1.ConditionFalse,
		ObservedGeneration: sandbox.Generation,
		Reason:             sandboxv1beta1.SandboxReasonNotFinished,
		Message:            "Sandbox has no backing Pod",
	}

	// Only a Pod this Sandbox owns may drive its Finished condition
	if isOwnedBySandbox(pod, sandbox) {
		switch pod.Status.Phase {
		case corev1.PodSucceeded:
			condition.Status = metav1.ConditionTrue
			condition.Reason = sandboxv1beta1.SandboxReasonPodSucceeded
			condition.Message = "Pod completed successfully"
		case corev1.PodFailed:
			condition.Status = metav1.ConditionTrue
			condition.Reason = sandboxv1beta1.SandboxReasonPodFailed
			condition.Message = "Pod failed"
		default:
			condition.Message = "Pod has not reached a terminal phase"
		}
	}

	if existing == nil && condition.Status != metav1.ConditionTrue {
		return nil
	}

	return condition
}

// podIPsFromStatus converts the K8s PodIP slice to a plain string slice.
func podIPsFromStatus(podIPs []corev1.PodIP) []string {
	if len(podIPs) == 0 {
		return nil
	}
	ips := make([]string, len(podIPs))
	for i, pip := range podIPs {
		ips[i] = pip.IP
	}
	return ips
}

func (r *SandboxReconciler) updateStatus(ctx context.Context, oldStatus *sandboxv1beta1.SandboxStatus, oldResourceVersion string, sandbox *sandboxv1beta1.Sandbox) error {
	logger := log.FromContext(ctx)

	if apiequality.Semantic.DeepEqual(oldStatus, &sandbox.Status) {
		return nil
	}

	// Pod scheduling produces a status change containing nothing but the
	// node name (the pod is bound seconds before it runs, so nodeName lands
	// in its own reconcile, then podIPs and Ready land together shortly
	// after). While the sandbox is still transitioning, don't spend an API
	// request on the node name alone: it rides along with the next status
	// write instead, normally the Ready transition. Once the sandbox is
	// Ready the deferral no longer applies -- a node change on a Ready
	// sandbox should be impossible, but if it happens, write it through
	// rather than leave a Ready sandbox with a wrong or missing node name.
	if nodeNameOnlyChange(oldStatus, &sandbox.Status) &&
		!meta.IsStatusConditionTrue(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady)) {
		return nil
	}

	// Lock to the version oldStatus was read at; clearPodNameAnnotation may
	// have bumped sandbox.ResourceVersion mid-pass.
	base := sandbox.DeepCopy()
	base.Status = *oldStatus
	base.ResourceVersion = oldResourceVersion
	patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	if err := r.Status().Patch(ctx, sandbox, patch); err != nil {
		if k8serrors.IsNotFound(err) {
			// Sandbox was deleted mid-reconcile
			r.forgetSandboxCreationMetrics(sandbox.UID)
			return nil
		}
		if k8serrors.IsConflict(err) {
			// Dropping the conflict with a nil error and no requeue relies on the
			// conflicting write emitting a Sandbox watch event that re-enqueues
			// this key. That holds because sandboxCreationMetricsPredicate returns
			// true for every update; if the Sandbox watch ever gains an
			// event-filtering predicate, this path must requeue explicitly.
			logger.V(4).Info("Dropping sandbox status patch computed from a stale cache view (optimistic-lock conflict); awaiting converged watch event",
				"staleResourceVersion", base.ResourceVersion)
			return nil
		}
		logger.Error(err, "Failed to patch sandbox status")
		return err
	}

	// Events and lifecycle metrics are only emitted once the new status is persisted, so a failed patch does not
	// produce a misleading event or metric observation, and a no-op reconcile does not re-emit one.
	r.recordReadyTransitionEvent(sandbox, oldStatus)
	r.recordLifecycleMetrics(ctx, oldStatus, sandbox)
	r.recordSandboxCreationMetrics(ctx, sandbox, oldStatus)

	// Surface error
	return nil
}

// sandboxCreationMetricsPredicate maintains eligibility before enqueueing a
// reconcile. Every notification still reaches the normal reconciliation queue.
//
// Every event handler returns true: updateStatus's benign drop of
// optimistic-lock 409s depends on the conflicting write's update event always
// passing this predicate (it is what re-enqueues the Sandbox). Do not add event
// filtering here without revisiting that path.
func (r *SandboxReconciler) sandboxCreationMetricsPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			if !e.IsInInitialList {
				r.trackSandboxCreationMetrics(e.Object.(*sandboxv1beta1.Sandbox))
			}
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			// A delete followed by creation under the same name can be delivered
			// as an update when the informer misses the intermediate deletion.
			if e.ObjectOld.GetUID() != e.ObjectNew.GetUID() {
				r.forgetSandboxCreationMetrics(e.ObjectOld.GetUID())
				r.trackSandboxCreationMetrics(e.ObjectNew.(*sandboxv1beta1.Sandbox))
			}
			return true
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			r.forgetSandboxCreationMetrics(e.Object.GetUID())
			return true
		},
	}
}

func (r *SandboxReconciler) trackSandboxCreationMetrics(sandbox *sandboxv1beta1.Sandbox) {
	if sandbox.UID == "" || !sandbox.DeletionTimestamp.IsZero() ||
		meta.IsStatusConditionTrue(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady)) {
		return
	}
	r.creationMetricsMu.Lock()
	defer r.creationMetricsMu.Unlock()
	if r.pendingCreationMetrics == nil {
		r.pendingCreationMetrics = make(map[types.UID]struct{})
	}
	r.pendingCreationMetrics[sandbox.UID] = struct{}{}
}

func (r *SandboxReconciler) forgetSandboxCreationMetrics(uid types.UID) {
	r.creationMetricsMu.Lock()
	defer r.creationMetricsMu.Unlock()
	delete(r.pendingCreationMetrics, uid)
}

// recordSandboxCreationMetrics consumes eligibility only after Ready status has
// been persisted. Invalid timestamps also consume it to prevent a later recovery
// or resume from being measured as initial creation latency.
func (r *SandboxReconciler) recordSandboxCreationMetrics(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, oldStatus *sandboxv1beta1.SandboxStatus) {
	ready := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	if ready == nil || ready.Status != metav1.ConditionTrue {
		return
	}
	r.creationMetricsMu.Lock()
	_, eligible := r.pendingCreationMetrics[sandbox.UID]
	delete(r.pendingCreationMetrics, sandbox.UID)
	r.creationMetricsMu.Unlock()
	if !eligible || meta.IsStatusConditionTrue(oldStatus.Conditions, string(sandboxv1beta1.SandboxConditionReady)) ||
		sandbox.CreationTimestamp.IsZero() || ready.LastTransitionTime.IsZero() {
		return
	}
	latency := ready.LastTransitionTime.Sub(sandbox.CreationTimestamp.Time)
	if latency < 0 {
		return
	}
	logger := log.FromContext(ctx)

	// Resolve metric labels.
	launchType := asmetrics.LaunchTypeCold
	if sandbox.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] == sandboxv1beta1.SandboxLaunchTypeWarm {
		launchType = asmetrics.LaunchTypeWarm
	}

	templateName := "__unknown__"
	if tmpl, ok := sandbox.Annotations[sandboxv1beta1.SandboxTemplateRefAnnotation]; ok && tmpl != "" {
		templateName = tmpl
	}

	logger.V(1).Info("Sandbox reached Ready state", "sandbox", sandbox.Name, "launchType", launchType)
	asmetrics.RecordSandboxCreationLatency(latency, sandbox.Namespace, launchType, templateName)
}

func (r *SandboxReconciler) recordReadyTransitionEvent(sandbox *sandboxv1beta1.Sandbox, oldStatus *sandboxv1beta1.SandboxStatus) {
	if r.Recorder == nil {
		return
	}
	oldReady := meta.FindStatusCondition(oldStatus.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	newReady := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	if newReady == nil || (oldReady != nil && oldReady.Status == newReady.Status && oldReady.Reason == newReady.Reason) {
		return
	}
	switch newReady.Status {
	case metav1.ConditionTrue:
		if newReady.Reason == sandboxv1beta1.SandboxReasonDependenciesReady {
			r.Recorder.Eventf(sandbox, nil, corev1.EventTypeNormal, eventReasonSandboxReady, "Ready", "Sandbox is ready")
		}
	case metav1.ConditionFalse:
		switch newReady.Reason {
		case sandboxv1beta1.SandboxReasonExpired:
			// This event should only be emitted when ShutdownPolicy=Retain since in the Delete case, the Sandbox is torn down immediately on expiry.
			// The ShutdownPolicy is checked here because updateStatus is called before handleSandboxExpiry's later policy check.
			if sandbox.Spec.ShutdownPolicy == nil || *sandbox.Spec.ShutdownPolicy != sandboxv1beta1.ShutdownPolicyDelete {
				r.Recorder.Eventf(sandbox, nil, corev1.EventTypeNormal, sandboxv1beta1.SandboxReasonExpired, "Expiry", "Sandbox has expired")
			}
		case sandboxv1beta1.SandboxReasonSuspended:
			r.Recorder.Eventf(sandbox, nil, corev1.EventTypeNormal, sandboxv1beta1.SandboxReasonSuspended, "Suspension", "Sandbox is suspended")
		case sandboxv1beta1.SandboxReasonPodSucceeded:
			r.Recorder.Eventf(sandbox, nil, corev1.EventTypeNormal, sandboxv1beta1.SandboxReasonPodSucceeded, "PodCompletion", "Pod completed successfully")
		case sandboxv1beta1.SandboxReasonPodFailed:
			r.Recorder.Eventf(sandbox, nil, corev1.EventTypeWarning, sandboxv1beta1.SandboxReasonPodFailed, "PodCompletion", "Pod failed")
		}
	}
}

func (r *SandboxReconciler) recordLifecycleMetrics(ctx context.Context, oldStatus *sandboxv1beta1.SandboxStatus, sandbox *sandboxv1beta1.Sandbox) {
	key := types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}
	logger := log.FromContext(ctx).WithName("lifecycle-metrics").WithValues("uid", string(sandbox.UID))

	ownedBy := asmetrics.SandboxOwnedByLabel(sandbox)
	templateName := asmetrics.UnknownTemplateSentinel
	// On direct Sandboxes this annotation is user input, not a template name.
	if ownedBy != asmetrics.OwnedByNone {
		templateName = asmetrics.SandboxTemplateLabel(sandbox)
	}

	oldReady := meta.FindStatusCondition(oldStatus.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	newReady := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))

	oldFinished := meta.FindStatusCondition(oldStatus.Conditions, string(sandboxv1beta1.SandboxConditionFinished))
	newFinished := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionFinished))
	if newFinished != nil && newFinished.Status == metav1.ConditionTrue &&
		(oldFinished == nil || oldFinished.Status != metav1.ConditionTrue || oldFinished.Reason != newFinished.Reason) {
		asmetrics.RecordSandboxFinished(sandbox.Namespace, templateName, ownedBy, newFinished.Reason)
	}

	if newReady != nil && newReady.Reason == sandboxv1beta1.SandboxReasonExpired &&
		(oldReady == nil || oldReady.Reason != sandboxv1beta1.SandboxReasonExpired) {
		r.suspendStartTimes.Delete(key)
		r.resumeStartTimes.Delete(key)
		asmetrics.RecordSandboxExpired(sandbox.Namespace, templateName, ownedBy, asmetrics.SandboxShutdownPolicyLabel(sandbox))
		return
	}

	oldSuspended := meta.FindStatusCondition(oldStatus.Conditions, string(sandboxv1beta1.SandboxConditionSuspended))
	newSuspended := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionSuspended))

	if sandbox.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended {
		r.resumeStartTimes.Delete(key)

		wasJustAnchored := false
		if oldSuspended != nil && oldSuspended.Reason == sandboxv1beta1.SandboxReasonNotSuspended &&
			newSuspended != nil && newSuspended.Reason != sandboxv1beta1.SandboxReasonNotSuspended {
			asmetrics.RecordSandboxSuspend(sandbox.Namespace, templateName, ownedBy, asmetrics.SuspendResultRequested)
			wasJustAnchored = r.suspendStartTimes.anchor(key, sandbox.UID, time.Now())
			logger.V(4).Info("Observed Sandbox suspend requested", "justAnchored", wasJustAnchored)
		}

		if newSuspended != nil &&
			(newSuspended.Reason == sandboxv1beta1.SandboxReasonSuspendedPodStateUnknown ||
				newSuspended.Reason == sandboxv1beta1.SandboxReasonSuspendedPodNotOwned) &&
			r.suspendStartTimes.markError(key, sandbox.UID) {
			asmetrics.RecordSandboxSuspend(sandbox.Namespace, templateName, ownedBy, asmetrics.SuspendResultError)
		}

		if oldSuspended != nil && oldSuspended.Status != metav1.ConditionTrue &&
			newSuspended != nil && newSuspended.Status == metav1.ConditionTrue {
			if startTime, ok := r.suspendStartTimes.take(key, sandbox.UID); ok {
				asmetrics.RecordSandboxSuspend(sandbox.Namespace, templateName, ownedBy, asmetrics.SuspendResultPodTerminated)
				if !wasJustAnchored {
					duration := time.Since(startTime)
					logger.V(4).Info("Recording Sandbox suspend latency", "duration_ms", duration.Milliseconds())
					asmetrics.RecordSandboxSuspendLatency(duration, sandbox.Namespace, templateName, ownedBy)
				}
			}
		}
		return
	}

	r.suspendStartTimes.Delete(key)

	wasJustAnchored := false
	if oldSuspended != nil && oldSuspended.Status == metav1.ConditionTrue &&
		newSuspended != nil && newSuspended.Status == metav1.ConditionFalse {
		asmetrics.RecordSandboxResume(sandbox.Namespace, templateName, ownedBy, asmetrics.ResumeResultRequested)
		wasJustAnchored = r.resumeStartTimes.anchor(key, sandbox.UID, time.Now())
		logger.V(4).Info("Observed Sandbox resume requested", "justAnchored", wasJustAnchored)
	}

	if meta.IsStatusConditionTrue(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady)) {
		if startTime, ok := r.resumeStartTimes.take(key, sandbox.UID); ok {
			asmetrics.RecordSandboxResume(sandbox.Namespace, templateName, ownedBy, asmetrics.ResumeResultReady)
			if !wasJustAnchored {
				duration := time.Since(startTime)
				logger.V(4).Info("Recording Sandbox resume latency", "duration_ms", duration.Milliseconds())
				asmetrics.RecordSandboxResumeLatency(duration, sandbox.Namespace, templateName, ownedBy)
			}
		}
		return
	}

	if newReady != nil {
		isErrReason := newReady.Reason == sandboxv1beta1.SandboxReasonReconcilerError ||
			newReady.Reason == sandboxv1beta1.SandboxReasonInvalidConfiguration ||
			newReady.Reason == sandboxv1beta1.SandboxReasonMultiplePods
		if isErrReason && r.resumeStartTimes.markError(key, sandbox.UID) {
			asmetrics.RecordSandboxResume(sandbox.Namespace, templateName, ownedBy, asmetrics.ResumeResultError)
		}
	}
}

// nodeNameOnlyChange reports whether the node assignment is the only
// difference between the two statuses.
func nodeNameOnlyChange(oldStatus, newStatus *sandboxv1beta1.SandboxStatus) bool {
	if oldStatus.NodeName == newStatus.NodeName {
		return false
	}
	scratch := newStatus.DeepCopy()
	scratch.NodeName = oldStatus.NodeName
	return apiequality.Semantic.DeepEqual(oldStatus, scratch)
}

// GetNumericHash generates a raw FNV-1a hash value.
func GetNumericHash(input string) uint32 {
	h := fnv.New32a()
	h.Write([]byte(input))
	return h.Sum32()
}

// NameHash generates an FNV-1a hash from a string and returns
// it as a fixed-length hexadecimal string.
func NameHash(objectName string) string {
	h := GetNumericHash(objectName)
	const hex = "0123456789abcdef"
	var buf [8]byte
	buf[0] = hex[(h>>28)&0xf]
	buf[1] = hex[(h>>24)&0xf]
	buf[2] = hex[(h>>20)&0xf]
	buf[3] = hex[(h>>16)&0xf]
	buf[4] = hex[(h>>12)&0xf]
	buf[5] = hex[(h>>8)&0xf]
	buf[6] = hex[(h>>4)&0xf]
	buf[7] = hex[h&0xf]
	return string(buf[:])
}

// releaseRetainedPVC removes the sandbox's owner references from pvc and
// replaces its tracking label with the retained annotation, so that the PVC is
// not deleted with the sandbox, even after a controller downgrade.
func (r *SandboxReconciler) releaseRetainedPVC(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, pvc *corev1.PersistentVolumeClaim, nameHash string) error {
	patch := client.MergeFromWithOptions(pvc.DeepCopy(), client.MergeFromWithOptimisticLock{})
	removedOwner := removeSandboxOwnerReferences(pvc, sandbox)
	marked := markPVCRetained(pvc, nameHash)
	if !removedOwner && !marked {
		return nil
	}
	log.FromContext(ctx).Info("Releasing PVC because retention policy is Retain", "PVC.Name", pvc.Name, "Sandbox.Name", sandbox.Name,
		"RemovedOwnerReference", removedOwner, "MovedTrackingLabel", marked)
	if err := r.Patch(ctx, pvc, patch); err != nil {
		return fmt.Errorf("failed to patch retained PVC: %w", err)
	}
	return nil
}

// markPVCRetained replaces the tracking label on pvc with the retained
// annotation and reports whether it changed pvc.
func markPVCRetained(pvc *corev1.PersistentVolumeClaim, nameHash string) bool {
	changed := false
	if _, ok := pvc.Labels[sandboxv1beta1.SandboxNameHashLabel]; ok {
		delete(pvc.Labels, sandboxv1beta1.SandboxNameHashLabel)
		changed = true
	}
	if pvc.Annotations[sandboxv1beta1.SandboxRetainedNameHashAnnotation] != nameHash {
		if pvc.Annotations == nil {
			pvc.Annotations = make(map[string]string)
		}
		pvc.Annotations[sandboxv1beta1.SandboxRetainedNameHashAnnotation] = nameHash
		changed = true
	}
	return changed
}

// retainExistingPVCs applies a Retain policy to the sandbox's existing PVCs
// without creating any: it is the expiry path's counterpart of reconcilePVCs,
// which an expired sandbox no longer reaches. Under Delete it does nothing.
func (r *SandboxReconciler) retainExistingPVCs(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) error {
	if sandbox.Spec.PersistentVolumeClaimRetentionPolicy.EffectiveWhenDeleted() != sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain {
		return nil
	}
	nameHash := NameHash(sandbox.Name)
	for _, pvcTemplate := range sandbox.Spec.VolumeClaimTemplates {
		pvc := &corev1.PersistentVolumeClaim{}
		pvcName := pvcTemplate.Name + "-" + sandbox.Name
		if err := r.Get(ctx, types.NamespacedName{Name: pvcName, Namespace: sandbox.Namespace}, pvc); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to get PVC: %w", err)
		}
		// PVC names can collide across Sandboxes, so the name alone does not
		// prove that this PVC belongs to this sandbox.
		if !pvcBelongsToSandbox(pvc, sandbox, nameHash) {
			continue
		}
		if err := r.releaseRetainedPVC(ctx, sandbox, pvc, nameHash); err != nil {
			return err
		}
	}
	return nil
}

// pvcBelongsToSandbox reports whether pvc carries an owner reference to
// sandbox, its tracking label, or its retained annotation, and no other owner
// controls it. Adopting a PVC through the adoptable label keeps its earlier
// tracking label, so the label alone does not prove ownership.
func pvcBelongsToSandbox(pvc *corev1.PersistentVolumeClaim, sandbox *sandboxv1beta1.Sandbox, nameHash string) bool {
	if ownership, _ := checkOwnership(pvc, sandbox); ownership == resourceOwnedByOther {
		return false
	}
	for _, ref := range pvc.OwnerReferences {
		if ref.UID == sandbox.UID {
			return true
		}
	}
	return pvc.Labels[sandboxv1beta1.SandboxNameHashLabel] == nameHash ||
		pvc.Annotations[sandboxv1beta1.SandboxRetainedNameHashAnnotation] == nameHash
}

// removeSandboxOwnerReferences drops every owner reference to sandbox from
// obj and reports whether any was removed.
func removeSandboxOwnerReferences(obj client.Object, sandbox *sandboxv1beta1.Sandbox) bool {
	ownerRefs := obj.GetOwnerReferences()
	filtered := make([]metav1.OwnerReference, 0, len(ownerRefs))
	removed := false
	for _, ref := range ownerRefs {
		if ref.UID == sandbox.UID {
			removed = true
			continue
		}
		filtered = append(filtered, ref)
	}
	if removed {
		obj.SetOwnerReferences(filtered)
	}
	return removed
}

// hasSystemReservedPrefix reports whether a key uses a label/annotation prefix
// reserved for the sandbox system or its extensions.
func hasSystemReservedPrefix(key string) bool {
	return strings.HasPrefix(key, "agents.x-k8s.io/") ||
		strings.HasPrefix(key, "extensions.agents.x-k8s.io/")
}

// isSystemLabel reports whether a label key is reserved for the sandbox system.
// Such keys must never be settable through a user-supplied PodTemplate, otherwise a
// tenant could override security-critical labels (e.g. the headless Service selector
// label) and hijack another Sandbox's network traffic.
func isSystemLabel(key string) bool {
	return hasSystemReservedPrefix(key)
}

// extensionPodLabelKeys must stay in sync with computeExtensionPodLabels so reconcile
// removes stale extension labels when they are no longer expected on the Pod.
var extensionPodLabelKeys = []string{
	extensionsv1beta1.SandboxIDLabel,
	sandboxv1beta1.SandboxWarmPoolLabel,
	sandboxv1beta1.SandboxTemplateRefHashLabel,
}

// extensionPodAnnotationKeys must stay in sync with computeExtensionPodAnnotations so
// reconcile removes stale extension annotations when they are no longer expected on the Pod.
var extensionPodAnnotationKeys = []string{
	extensionsv1beta1.SandboxClaimNameAnnotation,
}

// extensionOwner returns the controller owner reference of the Sandbox and its kind
// when the Sandbox is owned by an extensions controller (SandboxClaim or
// SandboxWarmPool). It returns a nil reference otherwise.
func extensionOwner(sandbox *sandboxv1beta1.Sandbox) (*metav1.OwnerReference, string) {
	ref := metav1.GetControllerOf(sandbox)
	if ref == nil {
		return nil, ""
	}
	g, k := utils.GetGroupKind(ref)
	if g != extensionsv1beta1.GroupVersion.Group {
		return nil, ""
	}
	return ref, k
}

// reconcileOwnedKeys makes current hold exactly the values in want for the given
// controller-owned keys, deleting keys that are no longer wanted. It reports
// whether current changed.
func reconcileOwnedKeys(current map[string]string, keys []string, want map[string]string) bool {
	changed := false
	for _, key := range keys {
		if val, ok := want[key]; ok {
			if current[key] != val {
				current[key] = val
				changed = true
			}
		} else if _, exists := current[key]; exists {
			delete(current, key)
			changed = true
		}
	}
	return changed
}

// computeExtensionPodAnnotations returns extension-owned annotations that should be
// propagated from a Sandbox CR to its Pod. The claim name comes from the owner
// reference, so it follows warm pool adoption without extra state on the Sandbox.
func computeExtensionPodAnnotations(sandbox *sandboxv1beta1.Sandbox) map[string]string {
	ref, k := extensionOwner(sandbox)
	if ref == nil || k != extensionsv1beta1.SandboxClaimKind || ref.Name == "" {
		return nil
	}
	return map[string]string{extensionsv1beta1.SandboxClaimNameAnnotation: ref.Name}
}

// computeExtensionPodLabels returns extension-owned labels that should be propagated
// from a Sandbox CR to its Pod. Labels are only returned when the Sandbox is owned
// by an extensions controller (SandboxClaim or SandboxWarmPool).
func computeExtensionPodLabels(sandbox *sandboxv1beta1.Sandbox) map[string]string {
	ref, k := extensionOwner(sandbox)
	if ref == nil {
		return nil
	}

	var labels map[string]string

	if k == extensionsv1beta1.SandboxClaimKind {
		if val, ok := sandbox.Labels[extensionsv1beta1.SandboxIDLabel]; ok && val != "" {
			if labels == nil {
				labels = make(map[string]string, 3)
			}
			labels[extensionsv1beta1.SandboxIDLabel] = val
		}
	}
	if k == extensionsv1beta1.SandboxWarmPoolKind {
		if val, ok := sandbox.Labels[sandboxv1beta1.SandboxWarmPoolLabel]; ok && val != "" {
			if labels == nil {
				labels = make(map[string]string, 3)
			}
			labels[sandboxv1beta1.SandboxWarmPoolLabel] = val
		}
	}
	if val, ok := sandbox.Labels[sandboxv1beta1.SandboxTemplateRefHashLabel]; ok && val != "" {
		if labels == nil {
			labels = make(map[string]string, 3)
		}
		labels[sandboxv1beta1.SandboxTemplateRefHashLabel] = val
	}
	return labels
}

// isSystemAnnotation reports whether an annotation key is reserved for the sandbox
// system and therefore must not be settable through a user-supplied PodTemplate.
func isSystemAnnotation(key string) bool {
	return hasSystemReservedPrefix(key) ||
		key == asmetrics.TraceContextAnnotation
}

// isControllerManagedPodAnnotation reports whether a system-reserved annotation is one
// the core controller itself sets on a Pod during metadata reconciliation, and
// therefore must not be scrubbed during cleanup of previously-propagated annotations.
func isControllerManagedPodAnnotation(key string) bool {
	switch key {
	case sandboxv1beta1.SandboxPropagatedLabelsAnnotation,
		sandboxv1beta1.SandboxPropagatedAnnotationsAnnotation,
		extensionsv1beta1.SandboxClaimNameAnnotation:
		return true
	default:
		return false
	}
}

func servicePortsForSandbox(sandbox *sandboxv1beta1.Sandbox) []corev1.ServicePort {
	type servicePortKey struct {
		port     int32
		protocol corev1.Protocol
	}

	explicitNamesByPort := map[servicePortKey]string{}
	reservedNames := map[string]struct{}{}
	addContainerPorts := func(container corev1.Container) {
		for _, containerPort := range container.Ports {
			if containerPort.ContainerPort == 0 {
				continue
			}
			protocol := containerPort.Protocol
			if protocol == "" {
				protocol = corev1.ProtocolTCP
			}
			key := servicePortKey{
				port:     containerPort.ContainerPort,
				protocol: protocol,
			}
			if _, ok := explicitNamesByPort[key]; !ok {
				explicitNamesByPort[key] = ""
			}
			// Deduplicate Service ports by (port, protocol). Preserve the first
			// explicit container port name for each Service port. If another
			// Service port reuses that explicit name, the first one keeps it,
			// matching apiserver named-port lookup behavior.
			if containerPort.Name == "" || explicitNamesByPort[key] != "" {
				continue
			}
			if _, reserved := reservedNames[containerPort.Name]; reserved {
				continue
			}
			explicitNamesByPort[key] = containerPort.Name
			reservedNames[containerPort.Name] = struct{}{}
		}
	}
	for _, container := range sandbox.Spec.PodTemplate.Spec.Containers {
		addContainerPorts(container)
	}
	for _, container := range sandbox.Spec.PodTemplate.Spec.InitContainers {
		if container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			addContainerPorts(container)
		}
	}
	if len(explicitNamesByPort) == 0 {
		return nil
	}

	keys := make([]servicePortKey, 0, len(explicitNamesByPort))
	for key := range explicitNamesByPort {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b servicePortKey) int {
		if a.port < b.port {
			return -1
		}
		if a.port > b.port {
			return 1
		}
		return strings.Compare(string(a.protocol), string(b.protocol))
	})

	servicePorts := make([]corev1.ServicePort, 0, len(keys))
	for _, key := range keys {
		name := explicitNamesByPort[key]
		if name == "" {
			// Unnamed Service ports use a generated name. If the generated name
			// conflicts with a reserved explicit name, change the generated name
			// to preserve the user provided names for ports.
			name = generatedServicePortName(key.port, key.protocol, reservedNames)
		}
		reservedNames[name] = struct{}{}
		servicePorts = append(servicePorts, corev1.ServicePort{
			Name:       name,
			Protocol:   key.protocol,
			Port:       key.port,
			TargetPort: intstr.FromInt32(key.port),
		})
	}
	return servicePorts
}

func generatedServicePortName(port int32, protocol corev1.Protocol, reservedNames map[string]struct{}) string {
	baseName := fmt.Sprintf("p-%d-%s", port, strings.ToLower(string(protocol)))
	if _, reserved := reservedNames[baseName]; !reserved {
		return baseName
	}
	for suffix := 2; ; suffix++ {
		name := fmt.Sprintf("%s-%d", baseName, suffix)
		if _, reserved := reservedNames[name]; !reserved {
			return name
		}
	}
}

// updateRouting gates selector changes and adoption of existing Services until
// Pod reconciliation succeeds. New Services can safely use UID routing immediately.
func (r *SandboxReconciler) reconcileService(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, nameHash string, updateRouting bool) (*corev1.Service, error) {
	if sandbox.UID == "" {
		return nil, fmt.Errorf("cannot reconcile Service for Sandbox %q without a UID", sandbox.Name)
	}
	logger := log.FromContext(ctx)
	desired := sandbox.Spec.Service
	desiredPorts := servicePortsForSandbox(sandbox)

	service := &corev1.Service{}
	if err := r.Get(ctx, types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}, service); err != nil {
		if !k8serrors.IsNotFound(err) {
			logger.Error(err, "Failed to get Service")
			return nil, fmt.Errorf("service get failed: %w", err)
		}
		// Service does not exist, and desired is true — create service
		if desired != nil && *desired {
			logger.Info("Creating a new Headless Service", "Service.Namespace", sandbox.Namespace, "Service.Name", sandbox.Name)
			service = &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandbox.UID),
					},
					Ports: desiredPorts,
				},
			}
			service.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Service"))
			if err := ctrl.SetControllerReference(sandbox, service, r.Scheme); err != nil {
				logger.Error(err, "Failed to set controller reference")
				return nil, fmt.Errorf("SetControllerReference for Service failed: %w", err)
			}
			err := r.Create(ctx, service, client.FieldOwner(sandboxControllerFieldOwner))
			if err != nil {
				if k8serrors.IsInvalid(err) {
					logger.V(4).Info("Refusing to create Service: invalid configuration",
						"Service.Namespace", service.Namespace, "Service.Name", service.Name, "error", err)
					return nil, err
				}
				logger.Error(err, "Failed to create", "Service.Namespace", service.Namespace, "Service.Name", service.Name)
				return nil, err
			}
			r.setServiceStatus(sandbox, service)
			return service, nil
		}
		// nil or false — do not create
		r.clearServiceStatus(sandbox)
		return nil, nil
	}

	// Service exists
	logger.Info("Found Service", "Service.Namespace", service.Namespace, "Service.Name", service.Name)

	ownership, controllerRef := checkOwnership(service, sandbox)

	if desired != nil && !*desired {
		// desired is false — delete owned service
		if ownership == resourceOwnedBySandbox {
			logger.Info("Deleting owned service because service is disabled",
				"Service.Name", service.Name, "Sandbox.Name", sandbox.Name)
			if err := r.Delete(ctx, service); err != nil && !k8serrors.IsNotFound(err) {
				return nil, fmt.Errorf("failed to delete service: %w", err)
			}
		}
		r.clearServiceStatus(sandbox)
		return nil, nil
	}

	// desired == nil or true
	switch ownership {
	case resourceOwnedByOther:
		logger.Info("Refusing to use service: service is owned by a different controller",
			"Service.Name", service.Name, "Sandbox.Name", sandbox.Name,
			"Owner.Kind", controllerRef.Kind, "Owner.Name", controllerRef.Name, "Owner.UID", controllerRef.UID)
		return nil, fmt.Errorf("service %q is owned by %s/%s (UID: %s), not by sandbox %q",
			service.Name, controllerRef.Kind, controllerRef.Name, controllerRef.UID, sandbox.Name)

	case resourceUnowned:
		if desired == nil {
			// desired is nil + unowned service — do not adopt
			r.clearServiceStatus(sandbox)
			return nil, nil
		}
		if !updateRouting {
			// Adoption changes ownership and routing together.
			logger.V(4).Info("Deferring Service adoption until Pod reconciliation succeeds",
				"Service.Name", service.Name, "Sandbox.Name", sandbox.Name)
			return nil, nil
		}
		// desired is true + unowned service — adopt
		isAdoptablePool := service.Labels != nil && service.Labels[sandboxv1beta1.SandboxAdoptableLabel] == "true"
		hasTrackingLabel := service.Labels != nil && service.Labels[sandboxv1beta1.SandboxNameHashLabel] == nameHash
		if !isAdoptablePool && !hasTrackingLabel {
			logger.V(4).Info("Refusing to adopt unowned service: missing pool authorization label or sandbox tracking label",
				"Service.Name", service.Name, "Sandbox.Name", sandbox.Name,
				"RequiredLabel", sandboxv1beta1.SandboxAdoptableLabel, "TrackingLabel", sandboxv1beta1.SandboxNameHashLabel)
			return nil, fmt.Errorf("cannot adopt unowned service %q: missing required pool authorization label (%q) or sandbox tracking label (%q)",
				service.Name, sandboxv1beta1.SandboxAdoptableLabel, sandboxv1beta1.SandboxNameHashLabel)
		}
		if service.Spec.ClusterIP != corev1.ClusterIPNone && service.Spec.ClusterIP != "" {
			logger.V(4).Info("Refusing to adopt service: ClusterIP mismatch (immutable, expected None)",
				"Service.Name", service.Name, "Sandbox.Name", sandbox.Name,
				"Service.ClusterIP", service.Spec.ClusterIP)
			return nil, fmt.Errorf("cannot adopt service %q: ClusterIP is %q (expected %q, field is immutable)",
				service.Name, service.Spec.ClusterIP, corev1.ClusterIPNone)
		}

		canAdopt, err := r.sandboxCanAdopt(ctx, sandbox)
		if err != nil {
			return nil, err
		}
		if !canAdopt {
			logger.V(4).Info("Refusing to adopt unowned service: Sandbox is gone or being deleted",
				"Service.Name", service.Name, "Sandbox.Name", sandbox.Name)
			r.clearServiceStatus(sandbox)
			return nil, nil
		}

		logger.Info("Adopting unowned service", "Service.Name", service.Name, "Sandbox.Name", sandbox.Name)

		if service.Labels == nil {
			service.Labels = make(map[string]string)
		}
		service.Labels[sandboxv1beta1.SandboxNameHashLabel] = nameHash
		service.Spec.Selector = map[string]string{
			sandboxv1beta1.SandboxUIDLabel: string(sandbox.UID),
		}
		service.Spec.Ports = desiredPorts

		if err := ctrl.SetControllerReference(sandbox, service, r.Scheme); err != nil {
			return nil, fmt.Errorf("SetControllerReference for Service failed: %w", err)
		}
		if err := r.Update(ctx, service); err != nil {
			return nil, fmt.Errorf("failed to update service with owner reference: %w", err)
		}

	case resourceOwnedBySandbox:
		desiredSelector := map[string]string{
			sandboxv1beta1.SandboxUIDLabel: string(sandbox.UID),
		}
		// All owned-Service updates, including ports and labels, require the
		// resourceVersion to match so changes after the ownership check cause a retry.
		patch := client.MergeFromWithOptions(service.DeepCopy(), client.MergeFromWithOptimisticLock{})
		needsUpdate := false

		if service.Labels == nil {
			service.Labels = make(map[string]string)
		}
		if service.Labels[sandboxv1beta1.SandboxNameHashLabel] != nameHash {
			service.Labels[sandboxv1beta1.SandboxNameHashLabel] = nameHash
			needsUpdate = true
		}
		if updateRouting && !apiequality.Semantic.DeepEqual(service.Spec.Selector, desiredSelector) {
			service.Spec.Selector = desiredSelector
			needsUpdate = true
		}
		if desired != nil && *desired && !servicePortsEqual(service.Spec.Ports, desiredPorts) {
			service.Spec.Ports = desiredPorts
			needsUpdate = true
		}

		if needsUpdate {
			logger.Info("Reconciling owned service drift", "Service.Namespace", service.Namespace, "Service.Name", service.Name, "Sandbox.Namespace", sandbox.Namespace, "Sandbox.Name", sandbox.Name)
			if err := r.Patch(ctx, service, patch); err != nil {
				return nil, fmt.Errorf("failed to patch owned service: %w", err)
			}
		}
	}

	r.setServiceStatus(sandbox, service)
	return service, nil
}

func servicePortsEqual(a, b []corev1.ServicePort) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name ||
			a[i].Protocol != b[i].Protocol ||
			a[i].Port != b[i].Port ||
			a[i].TargetPort != b[i].TargetPort {
			return false
		}
	}
	return true
}

// clearPodNameAnnotation removes the pod name annotation from the sandbox if it exists.
func (r *SandboxReconciler) clearPodNameAnnotation(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) error {
	if _, exists := sandbox.Annotations[sandboxv1beta1.SandboxPodNameAnnotation]; !exists {
		return nil
	}
	logger := log.FromContext(ctx)
	patch := client.MergeFrom(sandbox.DeepCopy())
	delete(sandbox.Annotations, sandboxv1beta1.SandboxPodNameAnnotation)
	if err := r.Patch(ctx, sandbox, patch); err != nil {
		return fmt.Errorf("failed to clear pod name annotation: %w", err)
	}
	logger.Info("Removed pod name annotation from sandbox", "Sandbox.Name", sandbox.Name)
	return nil
}

// setServiceStatus updates the sandbox status with the service name and FQDN.
func (r *SandboxReconciler) setServiceStatus(sandbox *sandboxv1beta1.Sandbox, service *corev1.Service) {
	sandbox.Status.Service = service.Name
	sandbox.Status.ServiceFQDN = service.Name + "." + service.Namespace + ".svc." + r.ClusterDomain
}

// clearServiceStatus clears the service-related fields from sandbox status.
func (r *SandboxReconciler) clearServiceStatus(sandbox *sandboxv1beta1.Sandbox) {
	sandbox.Status.Service = ""
	sandbox.Status.ServiceFQDN = ""
}

func sandboxRecreatesFailedPods(sandbox *sandboxv1beta1.Sandbox) bool {
	return sandbox != nil && sandbox.Spec.FailedPodPolicy == sandboxv1beta1.FailedPodPolicyRecreate
}

func (r *SandboxReconciler) recordRecreateBackoffEvent(sandbox *sandboxv1beta1.Sandbox, pod *corev1.Pod, delay time.Duration) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(sandbox, pod, corev1.EventTypeNormal, recreateBackoffEventReason, "Recreating",
		"Backing Pod %q failed; delaying replacement creation by %s", pod.Name, delay)
}

func (r *SandboxReconciler) reconcilePod(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, nameHash string, wd *writeDeferral) (*corev1.Pod, time.Duration, error) {
	logger := log.FromContext(ctx)

	// Start a child span of ReconcileSandbox
	ctx, end := r.Tracer.StartSpan(ctx, nil, "reconcilePod", nil)
	defer end()

	sandboxKey := types.NamespacedName{Namespace: sandbox.Namespace, Name: sandbox.Name}

	if sandbox.UID == "" {
		return nil, 0, fmt.Errorf("cannot reconcile Pod for Sandbox %q without a UID", sandbox.Name)
	}

	// List all pods carrying this sandbox's tracking label (sandboxv1beta1.SandboxNameHashLabel),
	// via the cache field index registered in SetupWithManager. The label only
	// identifies candidates; controller owner UID establishes the mapping.
	podList := &corev1.PodList{}
	if err := r.List(ctx, podList,
		client.InNamespace(sandbox.Namespace),
		client.MatchingFields{podSandboxNameHashIndex: nameHash},
	); err != nil {
		logger.Error(err, "Failed to list pods")
		return nil, 0, fmt.Errorf("pod list failed: %w", err)
	}

	ownedPods := sandboxOwnedPods(podList.Items, sandbox)

	// Determine the pod name to look up
	podName := resolvePodName(sandbox)
	_, podNameAnnotationExists := sandbox.Annotations[sandboxv1beta1.SandboxPodNameAnnotation]
	if podName != sandbox.Name {
		logger.Info("Using tracked pod name from sandbox annotation", "podName", podName)
	}

	pod := &corev1.Pod{}
	err := r.Get(ctx, types.NamespacedName{Name: podName, Namespace: sandbox.Namespace}, pod)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			logger.Error(err, "Failed to get Pod")
			return nil, 0, fmt.Errorf("pod get failed: %w", err)
		}
		if podNameAnnotationExists {
			logger.Info("Pod referenced by annotation not found, clearing annotation to recover state", "podName", podName)
			if err := r.clearPodNameAnnotation(ctx, sandbox); err != nil {
				return nil, 0, err
			}
		}
		pod = nil
	}

	// A tracked Pod may temporarily be absent from the label index (for
	// example, a legacy adopted Pod before its metadata patch is observed).
	// Include it in the ownership classification without double counting it.
	if pod != nil && isOwnedBySandbox(pod, sandbox) && !containsPod(ownedPods, pod) {
		ownedPods = append(ownedPods, pod)
	}
	if len(ownedPods) > 1 {
		return nil, 0, &multipleSandboxPodsError{count: len(ownedPods)}
	}

	// Owner UID is authoritative over the compatibility annotation. If an
	// owned Pod survives while the annotation is missing or stale, reconcile
	// that Pod instead of adopting or creating another one.
	if len(ownedPods) == 1 && (pod == nil || pod.Name != ownedPods[0].Name) {
		if podNameAnnotationExists {
			logger.Info("Tracked Pod differs from the owned Pod, repairing mapping",
				"trackedPodName", podName, "ownedPodName", ownedPods[0].Name)
			if err := r.clearPodNameAnnotation(ctx, sandbox); err != nil {
				return nil, 0, err
			}
		}
		pod = ownedPods[0].DeepCopy()
	}

	if sandbox.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended {
		if pod != nil {
			ownership, controllerRef := checkOwnership(pod, sandbox)
			switch ownership {
			case resourceOwnedBySandbox:
				if pod.DeletionTimestamp.IsZero() {
					logger.Info("Deleting Pod because .Spec.OperatingMode is Suspended", "Pod.Namespace", pod.Namespace, "Pod.Name", pod.Name)
					if err := r.Delete(ctx, pod); err != nil {
						return pod, 0, fmt.Errorf("failed to delete pod: %w", err)
					}
				} else {
					logger.V(4).Info("Pod is already being deleted", "Pod.Namespace", pod.Namespace, "Pod.Name", pod.Name)
				}
				// Return the deleting pod to track the transient suspending phase until garbage collection completes.
				return pod, 0, nil
			case resourceUnowned:
				logger.Info("Refusing to delete pod: pod has no controllerRef pointing to this sandbox",
					"Pod.Name", pod.Name, "Sandbox.Name", sandbox.Name)
			case resourceOwnedByOther:
				logger.Info("Refusing to delete pod: pod is owned by a different controller",
					"Pod.Name", pod.Name, "Sandbox.Name", sandbox.Name,
					"Owner.Kind", controllerRef.Kind, "Owner.Name", controllerRef.Name, "Owner.UID", controllerRef.UID)
			}
		}

		// Remove the pod name annotation from the sandbox if it exists
		if err := r.clearPodNameAnnotation(ctx, sandbox); err != nil {
			return pod, 0, err
		}

		return pod, 0, nil
	}

	reconcileExistingPod := func(pod *corev1.Pod) (*corev1.Pod, time.Duration, error) {
		logger.Info("Found Pod", "Pod.Namespace", pod.Namespace, "Pod.Name", pod.Name)

		if r.Tracer.IsRecording(ctx) {
			r.Tracer.AddEvent(ctx, "ExistingPodStatusObserved", map[string]string{
				"pod.Name":  pod.Name,
				"pod.Phase": string(pod.Status.Phase),
			})
		}

		patch := client.MergeFrom(pod.DeepCopy())
		needsUpdate := false
		ownership, controllerRef := checkOwnership(pod, sandbox)
		routingChanged := pod.Labels[sandboxv1beta1.SandboxUIDLabel] != string(sandbox.UID)
		if routingChanged || ownership == resourceUnowned {
			patch = client.MergeFromWithOptions(pod.DeepCopy(), client.MergeFromWithOptimisticLock{})
		}
		switch ownership {
		case resourceOwnedByOther:
			logger.V(4).Info("Refusing to adopt pod: pod is owned by a different controller",
				"Pod.Name", pod.Name, "Sandbox.Name", sandbox.Name,
				"Owner.Kind", controllerRef.Kind, "Owner.Name", controllerRef.Name, "Owner.UID", controllerRef.UID)

			if err := r.clearPodNameAnnotation(ctx, sandbox); err != nil {
				return nil, 0, err
			}

			return nil, 0, fmt.Errorf("pod %q is owned by %s/%s (UID: %s), not by sandbox %q",
				pod.Name, controllerRef.Kind, controllerRef.Name, controllerRef.UID, sandbox.Name)

		case resourceUnowned:
			isAdoptablePool := pod.Labels != nil && pod.Labels[sandboxv1beta1.SandboxAdoptableLabel] == "true"
			hasTrackingLabel := pod.Labels != nil && pod.Labels[sandboxv1beta1.SandboxNameHashLabel] == nameHash
			if !isAdoptablePool && !hasTrackingLabel {
				logger.V(4).Info("Refusing to adopt unowned pod: missing pool authorization label or sandbox tracking label",
					"Pod.Name", pod.Name, "Sandbox.Name", sandbox.Name,
					"RequiredLabel", sandboxv1beta1.SandboxAdoptableLabel, "TrackingLabel", sandboxv1beta1.SandboxNameHashLabel)
				return nil, 0, fmt.Errorf("cannot adopt unowned pod %q: missing required pool authorization label (%q) or sandbox tracking label (%q)",
					pod.Name, sandboxv1beta1.SandboxAdoptableLabel, sandboxv1beta1.SandboxNameHashLabel)
			}

			canAdopt, err := r.sandboxCanAdopt(ctx, sandbox)
			if err != nil {
				return nil, 0, err
			}
			if !canAdopt {
				logger.V(4).Info("Refusing to adopt unowned pod: Sandbox is gone or being deleted",
					"Pod.Name", pod.Name, "Sandbox.Name", sandbox.Name)
				return pod, 0, nil
			}

			if err := ctrl.SetControllerReference(sandbox, pod, r.Scheme); err != nil {
				return nil, 0, fmt.Errorf("SetControllerReference for Pod failed: %w", err)
			}
			needsUpdate = true

		case resourceOwnedBySandbox:
			// No additional action needed — label applied below.
		}

		recreateFailedPod := sandboxRecreatesFailedPods(sandbox) &&
			pod.Status.Phase == corev1.PodFailed

		// If we're about to recreate a Failed pod, only persist an ownership
		// adoption. Other metadata changes would be discarded by the delete.
		if recreateFailedPod {
			if needsUpdate {
				if err := r.Patch(ctx, pod, patch); err != nil {
					return nil, 0, fmt.Errorf("failed to patch pod: %w", err)
				}
			}
		} else {
			// The pod metadata patch on the warm-pool adoption path is always a
			// real patch: the adoption merge drops the warm-pool label from the
			// pod, strips the safe-to-evict marker the pool stamped on it, and
			// updates the propagated-keys tracking annotations.
			//
			// Once the routing label matches the Sandbox UID, every other
			// key it touches is recomputed from informer state on the next
			// reconcile — so it is RECOVERABLE and eligible for deferral, with
			// one bound: the safe-to-evict strip protects the adopted pod from
			// cluster-autoscaler eviction, so a deferred write must land within
			// min(window, podMetadataFlushBound) (<1s), well inside any
			// realistic autoscaler scan interval. Ordinary metadata updates keep
			// the optimistic-lock-free merge patch. Ownership and routing
			// updates require the resourceVersion to match.
			//
			// Deferral mechanism (RequeueAfter): while the window has
			// not elapsed, the patch is SKIPPED — the in-memory pod already
			// carries the desired metadata for everything downstream of this
			// pass (status/conditions computation) — and Reconcile returns
			// RequeueAfter with the remaining window. The pass that runs at/after
			// the deadline recomputes this exact drift from informer state and
			// falls through to the same synchronous r.Patch below: identical
			// targeted merge patch, no pending-mutation store.
			//
			// Ownership and routing changes stay synchronous and use optimistic
			// locking so a concurrent ownership change cannot be overwritten.
			metadataUpdated := r.updatePodMetadata(ctx, pod, sandbox, nameHash)
			if metadataUpdated || needsUpdate {
				// deferred: no write this pass; Reconcile requeues this request
				// for the flush pass.
				deferrable := wd != nil && ownership == resourceOwnedBySandbox && !needsUpdate && !routingChanged
				deferred := deferrable && !wd.shouldWrite()
				if !deferred {
					if err := r.Patch(ctx, pod, patch); err != nil {
						return nil, 0, fmt.Errorf("failed to patch pod: %w", err)
					}
				}
			}
		}

		// Opt-in Failed-pod recovery: delete the owned Failed pod so a later
		// reconcile hits the missing-pod create path (subject to recreate
		// backoff). Sandbox identity and PVCs are preserved. Ownership was
		// already established above. See
		// docs/keps/729-opt-in-pod-recreation-on-failure/.
		if recreateFailedPod {
			var recreateRequeue time.Duration
			if pod.DeletionTimestamp.IsZero() {
				logger.Info("Deleting Failed Pod because .Spec.FailedPodPolicy is Recreate",
					"Pod.Namespace", pod.Namespace, "Pod.Name", pod.Name)
				if r.Tracer.IsRecording(ctx) {
					r.Tracer.AddEvent(ctx, "FailedPodDeletedForRecreate", map[string]string{
						"pod.Name": pod.Name,
					})
				}
				if err := r.Delete(ctx, pod); err != nil {
					if !k8serrors.IsNotFound(err) {
						return nil, 0, fmt.Errorf("failed to delete Failed pod for recreate: %w", err)
					}
					// Stale-cache / already-gone: do not bump. A prior successful
					// delete already counted this failure.
				} else {
					// Only bump when this pass initiates the delete so a
					// terminating Pod or NotFound no-op does not double-count.
					// A pod continuously observed Running for
					// recreateBackoffResetAfter is treated as a new incident.
					recreateRequeue = r.recreateBackoff.recordFailure(sandboxKey, pod.UID)
					r.recordRecreateBackoffEvent(sandbox, pod, recreateRequeue)
				}
			} else {
				logger.V(4).Info("Failed Pod is already being deleted for recreate",
					"Pod.Namespace", pod.Namespace, "Pod.Name", pod.Name)
			}
			if err := r.clearPodNameAnnotation(ctx, sandbox); err != nil {
				return nil, 0, err
			}
			// Do not Create in this pass; next missing-pod reconcile observes backoff.
			if recreateRequeue == 0 {
				recreateRequeue = r.recreateBackoff.delay(sandboxKey)
			}
			return nil, recreateRequeue, nil
		}

		var resetRequeue time.Duration
		if sandboxRecreatesFailedPods(sandbox) && ownership == resourceOwnedBySandbox {
			switch pod.Status.Phase {
			case corev1.PodRunning:
				resetRequeue = r.recreateBackoff.observeRunning(sandboxKey, pod.UID)
			case corev1.PodSucceeded:
				r.recreateBackoff.clear(sandboxKey)
			default:
				r.recreateBackoff.resetRunningObservation(sandboxKey)
			}
		}

		// TODO - Do we enforce (change) spec if a pod exists ?
		// r.Patch(ctx, pod, client.Apply, client.ForceOwnership, client.FieldOwner("sandbox-controller"))
		return pod, resetRequeue, nil
	}

	// 2. PATH: Existing Pod found (e.g., adopted from WarmPool or already exists)
	if pod != nil {
		return reconcileExistingPod(pod)
	}

	// Deployment-style recreate backoff: Owns(Pod) watches are not workqueue
	// rate-limited, so gate Create after a Failed recreate delete.
	if sandboxRecreatesFailedPods(sandbox) {
		if wait := r.recreateBackoff.delay(sandboxKey); wait > 0 {
			logger.V(4).Info("Deferring Pod create due to recreate backoff",
				"Sandbox.Namespace", sandbox.Namespace, "Sandbox.Name", sandbox.Name, "wait", wait)
			return nil, wait, nil
		}
	}

	// Create new Pod
	logger.Info("Creating a new Pod", "Pod.Namespace", sandbox.Namespace, "Pod.Name", sandbox.Name)
	podLabels := make(map[string]string, len(sandbox.Spec.PodTemplate.ObjectMeta.Labels)+1)

	var managedLabelKeys []string
	for k, v := range sandbox.Spec.PodTemplate.ObjectMeta.Labels {
		// Never let a user-supplied template set system-reserved labels.
		if isSystemLabel(k) {
			logger.V(1).Info("Ignoring system-reserved label in Sandbox PodTemplate", "key", k)
			continue
		}
		podLabels[k] = v
		managedLabelKeys = append(managedLabelKeys, k)
	}
	// Assign system-owned labels after merging user input so they cannot be overridden.
	podLabels[sandboxv1beta1.SandboxNameHashLabel] = nameHash
	podLabels[sandboxv1beta1.SandboxUIDLabel] = string(sandbox.UID)

	// Propagate extension-owned labels from the Sandbox CR to the Pod, provided the Sandbox is
	// owned by an extensions controller (SandboxClaim or SandboxWarmPool).
	maps.Copy(podLabels, computeExtensionPodLabels(sandbox))

	// Propagate the created-by label from the Sandbox CR labels to the Pod if present,
	// normalizing it to a known allow-list to prevent invalid values or high cardinality.
	if val, ok := sandbox.Labels[sandboxv1beta1.CreatedByLabel]; ok && val != "" {
		podLabels[sandboxv1beta1.CreatedByLabel] = asmetrics.NormalizeCreatedBy(val)
	}

	annotations := map[string]string{}
	var managedAnnotationKeys []string
	for k, v := range sandbox.Spec.PodTemplate.ObjectMeta.Annotations {
		// Never let a user-supplied template set system-reserved annotations.
		if isSystemAnnotation(k) {
			logger.V(1).Info("Ignoring system-reserved annotation in Sandbox PodTemplate", "key", k)
			continue
		}
		annotations[k] = v
		managedAnnotationKeys = append(managedAnnotationKeys, k)
	}
	// Assign system-owned annotations after merging user input so they cannot be overridden.
	maps.Copy(annotations, computeExtensionPodAnnotations(sandbox))
	slices.Sort(managedLabelKeys)
	slices.Sort(managedAnnotationKeys)
	if len(managedLabelKeys) > 0 {
		annotations[sandboxv1beta1.SandboxPropagatedLabelsAnnotation] = strings.Join(managedLabelKeys, ",")
	}
	if len(managedAnnotationKeys) > 0 {
		annotations[sandboxv1beta1.SandboxPropagatedAnnotationsAnnotation] = strings.Join(managedAnnotationKeys, ",")
	}

	mutatedSpec := sandbox.Spec.PodTemplate.Spec.DeepCopy()

	// Build PVC volumes from volumeClaimTemplates
	var pvcVolumes []corev1.Volume
	for _, pvcTemplate := range sandbox.Spec.VolumeClaimTemplates {
		pvcName := pvcTemplate.Name + "-" + sandbox.Name
		pvcVolumes = append(pvcVolumes, corev1.Volume{
			Name: pvcTemplate.Name,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvcName,
				},
			},
		})
	}
	mutatedSpec.Volumes = MergeVolumeClaimVolumes(mutatedSpec.Volumes, pvcVolumes)
	pod = &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        sandbox.Name,
			Namespace:   sandbox.Namespace,
			Labels:      podLabels,
			Annotations: annotations,
		},
		Spec: *mutatedSpec,
	}
	pod.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Pod"))
	if err := ctrl.SetControllerReference(sandbox, pod, r.Scheme); err != nil {
		return nil, 0, fmt.Errorf("SetControllerReference for Pod failed: %w", err)
	}
	if err := r.Create(ctx, pod, client.FieldOwner(sandboxControllerFieldOwner)); err != nil {
		if k8serrors.IsAlreadyExists(err) {
			logger.Info("Pod already exists, fetching existing pod",
				"Pod.Namespace", pod.Namespace, "Pod.Name", pod.Name)
			existingPod := &corev1.Pod{}
			if getErr := r.Get(ctx, types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, existingPod); getErr != nil {
				return nil, 0, fmt.Errorf("pod already exists but failed to fetch: %w", getErr)
			}
			return reconcileExistingPod(existingPod)
		}
		logger.Error(err, "Failed to create", "Pod.Namespace", pod.Namespace, "Pod.Name", pod.Name)
		if r.Recorder != nil {
			r.Recorder.Eventf(sandbox, nil, corev1.EventTypeWarning, eventReasonSandboxPodCreateFailed, "PodCreation", "Failed to create Pod %q: %s", pod.Name, err.Error())
		}
		return nil, 0, err
	}

	if r.Recorder != nil {
		r.Recorder.Eventf(sandbox, pod, corev1.EventTypeNormal, eventReasonSandboxPodCreated, "PodCreation", "Created Pod %q", pod.Name)
	}

	if r.Tracer.IsRecording(ctx) {
		r.Tracer.AddEvent(ctx, "NewPodStatusObserved", map[string]string{
			"pod.Name":  pod.Name,
			"pod.Phase": string(pod.Status.Phase),
		})
	}

	return pod, 0, nil
}

func (r *SandboxReconciler) updatePodMetadata(ctx context.Context, pod *corev1.Pod, sandbox *sandboxv1beta1.Sandbox, nameHash string) bool {
	logger := log.FromContext(ctx)
	updated := false
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	if pod.Labels[sandboxv1beta1.SandboxNameHashLabel] != nameHash {
		pod.Labels[sandboxv1beta1.SandboxNameHashLabel] = nameHash
		updated = true
	}
	if pod.Labels[sandboxv1beta1.SandboxUIDLabel] != string(sandbox.UID) {
		pod.Labels[sandboxv1beta1.SandboxUIDLabel] = string(sandbox.UID)
		updated = true
	}
	// Propagate pod template labels to the existing pod (e.g., after warm pool adoption),
	// skipping system-reserved keys so a user-supplied template cannot override them.
	var managedLabelKeys []string
	for k, v := range sandbox.Spec.PodTemplate.ObjectMeta.Labels {
		if isSystemLabel(k) {
			logger.V(1).Info("Ignoring system-reserved label in Sandbox PodTemplate", "pod", pod.Name, "key", k)
			continue
		}
		if pod.Labels[k] != v {
			pod.Labels[k] = v
			updated = true
		}
		managedLabelKeys = append(managedLabelKeys, k)
	}
	// Handle deletion of labels removed from the template. System keys recorded in the
	// propagated list by an older (vulnerable) controller are also scrubbed, except the
	// controller-owned discovery and routing labels.
	propagatedLabelsStr := pod.Annotations[sandboxv1beta1.SandboxPropagatedLabelsAnnotation]
	if propagatedLabelsStr != "" {
		propagatedLabels := strings.SplitSeq(propagatedLabelsStr, ",")
		for k := range propagatedLabels {
			if k == "" {
				continue
			}
			if isSystemLabel(k) {
				if k == sandboxv1beta1.SandboxNameHashLabel || k == sandboxv1beta1.SandboxUIDLabel {
					continue
				}
				if _, exists := pod.Labels[k]; exists {
					delete(pod.Labels, k)
					updated = true
					logger.V(1).Info("Removed unauthorized system label from Pod", "pod", pod.Name, "key", k)
				}
				continue
			}
			if _, ok := sandbox.Spec.PodTemplate.ObjectMeta.Labels[k]; !ok {
				delete(pod.Labels, k)
				updated = true
			}
		}
	}
	// Reconcile extension-owned labels based on Sandbox ownership.
	if reconcileOwnedKeys(pod.Labels, extensionPodLabelKeys, computeExtensionPodLabels(sandbox)) {
		updated = true
	}

	// Ensure the created-by label is present on the Pod if it is present on the Sandbox.
	// We normalize it to a known allow-list to prevent invalid values or high cardinality on the Pod.
	var expectedCreatedBy string
	if val, ok := sandbox.Labels[sandboxv1beta1.CreatedByLabel]; ok && val != "" {
		expectedCreatedBy = asmetrics.NormalizeCreatedBy(val)
	}
	if expectedCreatedBy != "" {
		if pod.Labels[sandboxv1beta1.CreatedByLabel] != expectedCreatedBy {
			pod.Labels[sandboxv1beta1.CreatedByLabel] = expectedCreatedBy
			updated = true
		}
	} else {
		if _, exists := pod.Labels[sandboxv1beta1.CreatedByLabel]; exists {
			delete(pod.Labels, sandboxv1beta1.CreatedByLabel)
			updated = true
		}
	}
	// Propagate pod template annotations to the existing pod
	var managedAnnotationKeys []string
	if sandbox.Spec.PodTemplate.ObjectMeta.Annotations != nil {
		if pod.Annotations == nil {
			pod.Annotations = make(map[string]string)
		}
		for k, v := range sandbox.Spec.PodTemplate.ObjectMeta.Annotations {
			if isSystemAnnotation(k) {
				logger.V(1).Info("Ignoring system-reserved annotation in Sandbox PodTemplate", "pod", pod.Name, "key", k)
				continue
			}
			if pod.Annotations[k] != v {
				pod.Annotations[k] = v
				updated = true
			}
			managedAnnotationKeys = append(managedAnnotationKeys, k)
		}
	}
	// Handle deletion of annotations. System annotations that an older controller may
	// have recorded in the propagated list are scrubbed, except those the controller
	// itself manages on the Pod.
	propagatedAnnotationsStr := pod.Annotations[sandboxv1beta1.SandboxPropagatedAnnotationsAnnotation]
	if propagatedAnnotationsStr != "" {
		propagatedAnnotations := strings.SplitSeq(propagatedAnnotationsStr, ",")
		for k := range propagatedAnnotations {
			if k == "" {
				continue
			}
			if isSystemAnnotation(k) {
				if isControllerManagedPodAnnotation(k) {
					continue
				}
				if _, exists := pod.Annotations[k]; exists {
					delete(pod.Annotations, k)
					updated = true
				}
				continue
			}
			if _, ok := sandbox.Spec.PodTemplate.ObjectMeta.Annotations[k]; !ok {
				delete(pod.Annotations, k)
				updated = true
			}
		}
	}
	// Update tracked annotations on the pod
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	// Reconcile extension-owned annotations based on Sandbox ownership.
	if reconcileOwnedKeys(pod.Annotations, extensionPodAnnotationKeys, computeExtensionPodAnnotations(sandbox)) {
		updated = true
	}
	slices.Sort(managedLabelKeys)
	newLabelsStr := strings.Join(managedLabelKeys, ",")
	if pod.Annotations[sandboxv1beta1.SandboxPropagatedLabelsAnnotation] != newLabelsStr {
		pod.Annotations[sandboxv1beta1.SandboxPropagatedLabelsAnnotation] = newLabelsStr
		updated = true
	}
	slices.Sort(managedAnnotationKeys)
	newAnnotationsStr := strings.Join(managedAnnotationKeys, ",")
	if pod.Annotations[sandboxv1beta1.SandboxPropagatedAnnotationsAnnotation] != newAnnotationsStr {
		pod.Annotations[sandboxv1beta1.SandboxPropagatedAnnotationsAnnotation] = newAnnotationsStr
		updated = true
	}
	return updated
}

func (r *SandboxReconciler) reconcilePVCs(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, nameHash string) error {
	logger := log.FromContext(ctx)

	// Start a child span of ReconcileSandbox
	ctx, end := r.Tracer.StartSpan(ctx, nil, "reconcilePVCs", nil)
	defer end()

	retentionWhenDeleted := sandbox.Spec.PersistentVolumeClaimRetentionPolicy.EffectiveWhenDeleted()

	for _, pvcTemplate := range sandbox.Spec.VolumeClaimTemplates {
		pvc := &corev1.PersistentVolumeClaim{}
		pvcName := pvcTemplate.Name + "-" + sandbox.Name
		err := r.Get(ctx, types.NamespacedName{Name: pvcName, Namespace: sandbox.Namespace}, pvc)
		if err == nil {
			ownership, controllerRef := checkOwnership(pvc, sandbox)
			switch ownership {
			case resourceOwnedByOther:
				logger.V(4).Info("Refusing to use PVC: PVC is owned by a different controller",
					"PVC.Name", pvcName, "Sandbox.Name", sandbox.Name,
					"Owner.Kind", controllerRef.Kind, "Owner.Name", controllerRef.Name, "Owner.UID", controllerRef.UID)
				return fmt.Errorf("PVC %q is owned by %s/%s (UID: %s), not by sandbox %q",
					pvcName, controllerRef.Kind, controllerRef.Name, controllerRef.UID, sandbox.Name)

			case resourceUnowned:
				isAdoptablePool := pvc.Labels != nil && pvc.Labels[sandboxv1beta1.SandboxAdoptableLabel] == "true"
				hasTrackingLabel := pvc.Labels != nil && pvc.Labels[sandboxv1beta1.SandboxNameHashLabel] == nameHash
				retainedHash, isRetained := pvc.Annotations[sandboxv1beta1.SandboxRetainedNameHashAnnotation]
				retainedForSandbox := isRetained && retainedHash == nameHash
				if isRetained && !retainedForSandbox {
					// PVC names can collide across Sandboxes. The adoptable label does
					// not let this Sandbox take or re-mark a PVC that another Sandbox
					// retained.
					logger.V(4).Info("Refusing to use PVC retained for a different Sandbox",
						"PVC.Name", pvcName, "Sandbox.Name", sandbox.Name, "RetainedAnnotation", sandboxv1beta1.SandboxRetainedNameHashAnnotation)
					return fmt.Errorf("cannot use PVC %q: its retained annotation (%q) names a different sandbox than %q",
						pvcName, sandboxv1beta1.SandboxRetainedNameHashAnnotation, sandbox.Name)
				}
				if !isAdoptablePool && !hasTrackingLabel && !retainedForSandbox {
					logger.V(4).Info("Refusing to use unowned PVC: missing pool authorization label, sandbox tracking label, or retained annotation",
						"PVC.Name", pvcName, "Sandbox.Name", sandbox.Name,
						"RequiredLabel", sandboxv1beta1.SandboxAdoptableLabel, "TrackingLabel", sandboxv1beta1.SandboxNameHashLabel,
						"RetainedAnnotation", sandboxv1beta1.SandboxRetainedNameHashAnnotation)
					return fmt.Errorf("cannot adopt unowned PVC %q: missing required pool authorization label (%q), sandbox tracking label (%q), or retained annotation (%q)",
						pvcName, sandboxv1beta1.SandboxAdoptableLabel, sandboxv1beta1.SandboxNameHashLabel, sandboxv1beta1.SandboxRetainedNameHashAnnotation)
				}

				if retentionWhenDeleted == sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain {
					logger.V(4).Info("Using unowned PVC without adopting because retention policy is Retain", "PVC.Name", pvcName, "Sandbox.Name", sandbox.Name)
					// A non-controller owner reference to this sandbox would still
					// make the PVC a garbage-collection dependent; drop it too.
					if err := r.releaseRetainedPVC(ctx, sandbox, pvc, nameHash); err != nil {
						return err
					}
					continue
				}

				// A downgrade to a controller without PVC retention support drops
				// the whole policy. Only an explicit Delete, or the adoptable label,
				// lets a Sandbox take ownership of a PVC retained for it.
				explicitDelete := sandbox.Spec.PersistentVolumeClaimRetentionPolicy != nil &&
					sandbox.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted == sandboxv1beta1.PersistentVolumeClaimRetentionPolicyDelete
				if retainedForSandbox && !isAdoptablePool && !explicitDelete {
					logger.V(4).Info("Using retained PVC without adopting it; set whenDeleted to Delete or label the PVC adoptable to let this Sandbox take ownership",
						"PVC.Name", pvcName, "Sandbox.Name", sandbox.Name, "AdoptableLabel", sandboxv1beta1.SandboxAdoptableLabel)
					continue
				}

				canAdopt, err := r.sandboxCanAdopt(ctx, sandbox)
				if err != nil {
					return err
				}
				if !canAdopt {
					logger.V(4).Info("Refusing to adopt unowned PVC: Sandbox is gone or being deleted",
						"PVC.Name", pvcName, "Sandbox.Name", sandbox.Name)
					continue
				}

				logger.Info("Adopting unowned PVC", "PVC.Name", pvcName, "Sandbox.Name", sandbox.Name)

				// The optimistic lock makes the patch fail with a conflict if another
				// writer changed the PVC after the Get, instead of overwriting its owner
				// references.
				patch := client.MergeFromWithOptions(pvc.DeepCopy(), client.MergeFromWithOptimisticLock{})
				// An adopted PVC is no longer retained. Drop the retained annotation.
				// If the PVC was retained for this sandbox, restore its tracking label.
				delete(pvc.Annotations, sandboxv1beta1.SandboxRetainedNameHashAnnotation)
				if retainedForSandbox {
					if pvc.Labels == nil {
						pvc.Labels = make(map[string]string)
					}
					pvc.Labels[sandboxv1beta1.SandboxNameHashLabel] = nameHash
				}
				if err := ctrl.SetControllerReference(sandbox, pvc, r.Scheme); err != nil {
					return fmt.Errorf("SetControllerReference for PVC failed: %w", err)
				}
				if err := r.Patch(ctx, pvc, patch); err != nil {
					return fmt.Errorf("failed to patch PVC with owner reference: %w", err)
				}

			case resourceOwnedBySandbox:
				if retentionWhenDeleted == sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain {
					if err := r.releaseRetainedPVC(ctx, sandbox, pvc, nameHash); err != nil {
						return err
					}
				}
			}
			continue
		}

		if !k8serrors.IsNotFound(err) {
			logger.Error(err, "Failed to get PVC")
			return fmt.Errorf("failed to get PVC: %w", err)
		}

		pvcLabels := maps.Clone(pvcTemplate.Labels)
		if pvcLabels == nil {
			pvcLabels = make(map[string]string)
		}

		logger.Info("Creating a new PVC", "PVC.Namespace", sandbox.Namespace, "PVC.Name", pvcName)
		pvc = &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:        pvcName,
				Namespace:   sandbox.Namespace,
				Annotations: maps.Clone(pvcTemplate.Annotations),
				Labels:      pvcLabels,
			},
			Spec: pvcTemplate.Spec,
		}
		if retentionWhenDeleted == sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain {
			// A retained PVC gets no owner and no tracking label. See releaseRetainedPVC.
			markPVCRetained(pvc, nameHash)
		} else {
			pvcLabels[sandboxv1beta1.SandboxNameHashLabel] = nameHash
			if err := ctrl.SetControllerReference(sandbox, pvc, r.Scheme); err != nil {
				return fmt.Errorf("SetControllerReference for PVC failed: %w", err)
			}
		}
		if err := r.Create(ctx, pvc, client.FieldOwner(sandboxControllerFieldOwner)); err != nil {
			logger.Error(err, "Failed to create PVC", "PVC.Namespace", sandbox.Namespace, "PVC.Name", pvcName)
			return err
		}
	}
	return nil
}

// handles sandbox expiry by deleting child resources and the sandbox itself if needed.
func (r *SandboxReconciler) handleSandboxExpiry(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) (bool, error) {
	logger := log.FromContext(ctx)
	var allErrors error

	// Delete pod only if owned by this sandbox
	podName := resolvePodName(sandbox)
	pod := &corev1.Pod{}
	if err := r.Get(ctx, types.NamespacedName{Name: podName, Namespace: sandbox.Namespace}, pod); err != nil {
		if !k8serrors.IsNotFound(err) {
			allErrors = errors.Join(allErrors, fmt.Errorf("failed to get pod: %w", err))
		}
	} else {
		ownership, controllerRef := checkOwnership(pod, sandbox)
		switch ownership {
		case resourceOwnedBySandbox:
			if err := r.Delete(ctx, pod); err != nil && !k8serrors.IsNotFound(err) {
				allErrors = errors.Join(allErrors, fmt.Errorf("failed to delete pod: %w", err))
			}
		case resourceUnowned:
			logger.Info("Skipping pod deletion during expiry: pod has no controllerRef pointing to this sandbox",
				"Pod.Name", pod.Name, "Sandbox.Name", sandbox.Name)
		case resourceOwnedByOther:
			logger.Info("Skipping pod deletion during expiry: pod is owned by a different controller",
				"Pod.Name", pod.Name, "Sandbox.Name", sandbox.Name,
				"Owner.Kind", controllerRef.Kind, "Owner.Name", controllerRef.Name, "Owner.UID", controllerRef.UID)
		}
	}

	// Delete service only if owned by this sandbox
	service := &corev1.Service{}
	if err := r.Get(ctx, types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}, service); err != nil {
		if !k8serrors.IsNotFound(err) {
			allErrors = errors.Join(allErrors, fmt.Errorf("failed to get service: %w", err))
		}
	} else {
		ownership, controllerRef := checkOwnership(service, sandbox)
		switch ownership {
		case resourceOwnedBySandbox:
			if err := r.Delete(ctx, service); err != nil && !k8serrors.IsNotFound(err) {
				allErrors = errors.Join(allErrors, fmt.Errorf("failed to delete service: %w", err))
			}
		case resourceUnowned:
			logger.Info("Skipping service deletion during expiry: service has no controllerRef pointing to this sandbox",
				"Service.Name", service.Name, "Sandbox.Name", sandbox.Name)
		case resourceOwnedByOther:
			logger.Info("Skipping service deletion during expiry: service is owned by a different controller",
				"Service.Name", service.Name, "Sandbox.Name", sandbox.Name,
				"Owner.Kind", controllerRef.Kind, "Owner.Name", controllerRef.Name, "Owner.UID", controllerRef.UID)
		}
	}

	if pdb, err := r.getDisruptionBudget(ctx, sandbox); err != nil {
		allErrors = errors.Join(allErrors, err)
	} else if _, err := r.retireDisruptionBudget(ctx, sandbox, pdb); err != nil {
		allErrors = errors.Join(allErrors, err)
	} else if sandbox.Spec.DisruptionProtection != nil {
		setDisruptionProtectedCondition(sandbox, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonDisruptionProtectionExpired, "Sandbox has expired")
	} else {
		setDisruptionProtectedCondition(sandbox, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonDisruptionProtectionNotRequested, "Disruption protection is not requested")
	}

	// Release retained PVCs before the sandbox can be deleted below, so the
	// garbage collector never sees them as its dependents.
	retainErr := r.retainExistingPVCs(ctx, sandbox)
	if retainErr != nil {
		allErrors = errors.Join(allErrors, retainErr)
	}

	if retainErr == nil && sandbox.Spec.ShutdownPolicy != nil && *sandbox.Spec.ShutdownPolicy == sandboxv1beta1.ShutdownPolicyDelete {
		if err := r.Delete(ctx, sandbox); err != nil && !k8serrors.IsNotFound(err) {
			allErrors = errors.Join(allErrors, fmt.Errorf("failed to delete sandbox: %w", err))
		} else {
			return true, nil
		}
	}

	// If we reach here, sandbox is not deleted
	// Only update "expired" status if cleanup was successful
	if allErrors == nil {
		// Drop live-resource status while retaining terminal conditions and the
		// protection end, so a later un-expiry does not start a new period.
		sandbox.Status = sandboxv1beta1.SandboxStatus{Conditions: sandbox.Status.Conditions, DisruptionProtection: sandbox.Status.DisruptionProtection}
		setSandboxExpiredCondition(sandbox)
	}

	return false, allErrors
}

// reconcileDisruptionProtection keeps a PodDisruptionBudget for the Sandbox's
// Pod while spec.disruptionProtection asks for one and the protection period
// has not ended. It returns how long to wait before the period ends. A failed
// Pod reconcile (podErr) defers creating the budget until the Pod carries the
// labels its selector needs.
func (r *SandboxReconciler) reconcileDisruptionProtection(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, nameHash string, podErr error) (time.Duration, error) {
	pdb, err := r.getDisruptionBudget(ctx, sandbox)
	if err != nil {
		return 0, err
	}
	dp := sandbox.Spec.DisruptionProtection
	if dp == nil {
		retained, err := r.retireDisruptionBudget(ctx, sandbox, pdb)
		if err != nil {
			return 0, err
		}
		setDisruptionProtectedCondition(sandbox, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonDisruptionProtectionNotRequested, "Disruption protection is not requested")
		if retained {
			return time.Second, nil
		}
		return 0, nil
	}

	now := time.Now()
	period := time.Duration(dp.DurationSeconds) * time.Second
	var until time.Time
	status := sandbox.Status.DisruptionProtection
	switch {
	case status != nil && status.EndTime != nil:
		until = status.EndTime.Time
	case pdb != nil && ownedBySandbox(pdb, sandbox) && parseDisruptionEnd(pdb) != nil:
		// The budget outlived a failed status write, so its recorded end anchors the period.
		until = *parseDisruptionEnd(pdb)
	default:
		until = now.Add(period)
	}

	if !now.Before(until) {
		retained, err := r.retireDisruptionBudget(ctx, sandbox, pdb)
		recordDisruptionEnd(sandbox, until)
		setDisruptionProtectedCondition(sandbox, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonDisruptionProtectionExpired, "Disruption protection period ended")
		if retained {
			return time.Second, err
		}
		return 0, err
	}

	if podErr != nil {
		setDisruptionProtectedCondition(sandbox, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonDisruptionProtectionFailed, "Pod is not reconciled: "+podErr.Error())
		if (status != nil && status.EndTime != nil) || (pdb != nil && ownedBySandbox(pdb, sandbox) && parseDisruptionEnd(pdb) != nil) {
			// Keep the wake-up for the end of an existing period.
			return max(until.Sub(now), time.Second), nil
		}
		return 0, nil
	}
	if err := r.ensureDisruptionBudget(ctx, sandbox, nameHash, pdb, until); err != nil {
		setDisruptionProtectedCondition(sandbox, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonDisruptionProtectionFailed, err.Error())
		if errors.Is(err, errDisruptionBudgetNotOwned) {
			// Nothing watches a PodDisruptionBudget this Sandbox does not own, so poll for its removal.
			return time.Minute, err
		}
		return 0, err
	}
	recordDisruptionEnd(sandbox, until)
	setDisruptionProtectedCondition(sandbox, metav1.ConditionTrue, sandboxv1beta1.SandboxReasonDisruptionProtectionActive, "PodDisruptionBudget protects the Pod until "+until.UTC().Format(time.RFC3339))
	return max(until.Sub(now), time.Second), nil
}

func setDisruptionProtectedCondition(sandbox *sandboxv1beta1.Sandbox, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&sandbox.Status.Conditions, metav1.Condition{
		Type:               string(sandboxv1beta1.SandboxConditionDisruptionProtected),
		Status:             status,
		ObservedGeneration: sandbox.Generation,
		Reason:             reason,
		Message:            message,
	})
}

// disruptionProtectionEndAnnotation records the protection end on the budget, so a
// retry after a failed status write keeps the original end.
const disruptionProtectionEndAnnotation = "agents.x-k8s.io/disruption-protection-end"

var errDisruptionBudgetNotOwned = errors.New("PodDisruptionBudget is not owned by this Sandbox")

func parseDisruptionEnd(pdb *policyv1.PodDisruptionBudget) *time.Time {
	t, err := time.Parse(time.RFC3339Nano, pdb.Annotations[disruptionProtectionEndAnnotation])
	if err != nil {
		return nil
	}
	return &t
}

func recordDisruptionEnd(sandbox *sandboxv1beta1.Sandbox, until time.Time) {
	if status := sandbox.Status.DisruptionProtection; status == nil || status.EndTime == nil {
		endTime := metav1.NewTime(until)
		sandbox.Status.DisruptionProtection = &sandboxv1beta1.DisruptionProtectionStatus{EndTime: &endTime}
	}
}

func ownedBySandbox(obj client.Object, sandbox *sandboxv1beta1.Sandbox) bool {
	ownership, _ := checkOwnership(obj, sandbox)
	return ownership == resourceOwnedBySandbox
}

// getDisruptionBudget returns the PodDisruptionBudget named after the Sandbox,
// or nil if there is none.
func (r *SandboxReconciler) getDisruptionBudget(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) (*policyv1.PodDisruptionBudget, error) {
	pdb := &policyv1.PodDisruptionBudget{}
	err := r.Get(ctx, types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}, pdb)
	if k8serrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get PodDisruptionBudget: %w", err)
	}
	return pdb, nil
}

// ensureDisruptionBudget creates the PodDisruptionBudget or corrects its spec.
// It never takes over a PodDisruptionBudget that another owner or a user made.
func (r *SandboxReconciler) ensureDisruptionBudget(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, nameHash string, existing *policyv1.PodDisruptionBudget, until time.Time) error {
	minAvailable := intstr.FromInt32(1)
	desired := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:        sandbox.Name,
			Namespace:   sandbox.Namespace,
			Labels:      map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
			Annotations: map[string]string{disruptionProtectionEndAnnotation: until.UTC().Format(time.RFC3339Nano)},
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: &minAvailable,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{
				sandboxv1beta1.SandboxNameHashLabel: nameHash,
				sandboxv1beta1.SandboxUIDLabel:      string(sandbox.UID),
			}},
		},
	}
	if err := ctrl.SetControllerReference(sandbox, desired, r.Scheme); err != nil {
		return fmt.Errorf("failed to set owner on PodDisruptionBudget: %w", err)
	}

	if existing == nil {
		err := r.Create(ctx, desired)
		if err == nil {
			return nil
		}
		if !k8serrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create PodDisruptionBudget: %w", err)
		}
		// The cache has not shown the budget yet. Check the live one.
		existing = &policyv1.PodDisruptionBudget{}
		if getErr := r.liveReader().Get(ctx, client.ObjectKeyFromObject(desired), existing); getErr != nil {
			return fmt.Errorf("PodDisruptionBudget already exists but failed to fetch: %w", getErr)
		}
	}
	if !ownedBySandbox(existing, sandbox) {
		return fmt.Errorf("PodDisruptionBudget %q exists and is not owned by this Sandbox: %w", existing.Name, errDisruptionBudgetNotOwned)
	}
	if apiequality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
		return nil
	}
	existing.Spec = desired.Spec
	if err := r.Update(ctx, existing); err != nil {
		return fmt.Errorf("failed to update PodDisruptionBudget: %w", err)
	}
	return nil
}

// retireDisruptionBudget deletes pdb once the status records its end. Until
// then it records the end from pdb and stops pdb blocking evictions, so a retry
// keeps the original end. It reports whether pdb is retained.
func (r *SandboxReconciler) retireDisruptionBudget(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, pdb *policyv1.PodDisruptionBudget) (bool, error) {
	if pdb == nil || !ownedBySandbox(pdb, sandbox) {
		return false, nil
	}
	if status := sandbox.Status.DisruptionProtection; status == nil || status.EndTime == nil {
		if end := parseDisruptionEnd(pdb); end != nil {
			recordDisruptionEnd(sandbox, *end)
			return true, r.releaseDisruptionBudget(ctx, pdb)
		}
	}
	return false, r.deleteOwnedDisruptionBudget(ctx, sandbox, pdb)
}

func (r *SandboxReconciler) releaseDisruptionBudget(ctx context.Context, pdb *policyv1.PodDisruptionBudget) error {
	zero := intstr.FromInt32(0)
	alwaysAllow := policyv1.AlwaysAllow
	if pdb.Spec.MinAvailable != nil && *pdb.Spec.MinAvailable == zero &&
		pdb.Spec.UnhealthyPodEvictionPolicy != nil && *pdb.Spec.UnhealthyPodEvictionPolicy == alwaysAllow {
		return nil
	}
	// The default policy still blocks evicting an unready Pod once minAvailable is 0.
	pdb.Spec.MinAvailable = &zero
	pdb.Spec.UnhealthyPodEvictionPolicy = &alwaysAllow
	if err := r.Update(ctx, pdb); err != nil {
		return fmt.Errorf("failed to release PodDisruptionBudget: %w", err)
	}
	return nil
}

// deleteOwnedDisruptionBudget deletes pdb unless it is nil or not owned by the
// Sandbox. The UID precondition keeps a same-named replacement safe.
func (r *SandboxReconciler) deleteOwnedDisruptionBudget(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, pdb *policyv1.PodDisruptionBudget) error {
	if pdb == nil {
		return nil
	}
	if !ownedBySandbox(pdb, sandbox) {
		return nil
	}
	if err := r.Delete(ctx, pdb, client.Preconditions{UID: &pdb.UID}); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete PodDisruptionBudget: %w", err)
	}
	return nil
}

// checks if the sandbox has expired
// returns true if expired, false otherwise
// if not expired, also returns the duration to requeue after.
func checkSandboxExpiry(sandbox *sandboxv1beta1.Sandbox, now time.Time) (bool, time.Duration) {
	if sandbox.Spec.ShutdownTime == nil {
		return false, 0
	}
	shutdownTime := sandbox.Spec.ShutdownTime.Time
	if !now.Before(shutdownTime) {
		return true, 0
	}
	remainingTime := shutdownTime.Sub(now)

	// TODO(barney-s): Do we need a inverse exponential backoff here ?
	// requeueAfter := max(remainingTime/2, 2*time.Second)

	// Requeue at expiry time or in 2 seconds whichever is later
	requeueAfter := max(remainingTime, 2*time.Second)
	return false, requeueAfter
}

func setSandboxExpiredCondition(sandbox *sandboxv1beta1.Sandbox) {
	meta.SetStatusCondition(&sandbox.Status.Conditions, metav1.Condition{
		Type:               string(sandboxv1beta1.SandboxConditionReady),
		Status:             metav1.ConditionFalse,
		ObservedGeneration: sandbox.Generation,
		Reason:             sandboxv1beta1.SandboxReasonExpired,
		Message:            "Sandbox has expired",
	})
	// Expiry tears down the backing pod and skips reconcileChildResources
	// (where PodScheduled is normally maintained), so report the final state
	// here or the condition would keep its stale pre-expiry contents.
	meta.SetStatusCondition(&sandbox.Status.Conditions, metav1.Condition{
		Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
		Status:             metav1.ConditionFalse,
		ObservedGeneration: sandbox.Generation,
		Reason:             sandboxv1beta1.SandboxReasonExpired,
		Message:            "Sandbox has expired",
	})
	// Finished, by contrast, is deliberately preserved across expiry.
}

// sandboxMarkedExpired checks if the sandbox is already marked as expired.
func sandboxMarkedExpired(sandbox *sandboxv1beta1.Sandbox) bool {
	cond := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	return cond != nil && (cond.Reason == sandboxv1beta1.SandboxReasonExpired)
}

// podSandboxNameHashIndexer extracts the sandboxv1beta1.SandboxNameHashLabel value for the
// podSandboxNameHashIndex cache field index. Shared with tests so fake
// clients register the same index the manager does.
func podSandboxNameHashIndexer(obj client.Object) []string {
	if v, ok := obj.GetLabels()[sandboxv1beta1.SandboxNameHashLabel]; ok {
		return []string{v}
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *SandboxReconciler) SetupWithManager(mgr ctrl.Manager, concurrentWorkers int) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Pod{}, podSandboxNameHashIndex,
		podSandboxNameHashIndexer); err != nil {
		return fmt.Errorf("failed to index pods by sandbox label: %w", err)
	}

	labelSelectorPredicate, err := predicate.LabelSelectorPredicate(metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      sandboxv1beta1.SandboxNameHashLabel,
				Operator: metav1.LabelSelectorOpExists,
				Values:   []string{},
			},
		},
	})
	if err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&sandboxv1beta1.Sandbox{}, builder.WithPredicates(r.sandboxCreationMetricsPredicate())).
		Owns(&corev1.Pod{}, builder.WithPredicates(labelSelectorPredicate)).
		Owns(&corev1.Service{}, builder.WithPredicates(labelSelectorPredicate)).
		Owns(&policyv1.PodDisruptionBudget{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: concurrentWorkers}).
		Complete(r)
}

// In-memory exponential backoff for failedPodPolicy=Recreate.
//
// This follows the Deployment / workqueue pattern: retry state lives in the
// controller process rather than SandboxStatus (the Job pattern). Watch-driven
// Owns(Pod) events are not rate-limited by the workqueue, so Create must be
// gated here; RequeueAfter wakes the request once the delay elapses.
//
// State is lost on process restart / leader failover (at most one immediate
// recreate burst until the next Failed bump). Persisted status backoff remains
// a possible follow-up.

type recreateBackoffEntry struct {
	failures      int
	nextCreate    time.Time
	runningPodUID types.UID
	runningSince  time.Time
}

// recreateBackoff tracks per-Sandbox recreate delays after Failed-pod deletes.
type recreateBackoff struct {
	mu      sync.Mutex
	entries map[types.NamespacedName]recreateBackoffEntry
	// now is time.Now in production; tests override it.
	now func() time.Time
}

func (b *recreateBackoff) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// delay returns how long to wait before creating a replacement Pod, or 0 if
// create is allowed now.
func (b *recreateBackoff) delay(key types.NamespacedName) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.entries == nil {
		return 0
	}
	e, ok := b.entries[key]
	if !ok {
		return 0
	}
	wait := e.nextCreate.Sub(b.clock())
	if wait <= 0 {
		return 0
	}
	return wait
}

// has reports whether backoff state exists for key, including after the
// delay has elapsed (failures still counted until reset).
func (b *recreateBackoff) has(key types.NamespacedName) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.entries == nil {
		return false
	}
	_, ok := b.entries[key]
	return ok
}

// observeRunning records when a replacement Pod UID is first observed Running.
// It clears backoff after that same UID remains continuously Running for the
// reset window, and otherwise returns the remaining wait for RequeueAfter.
func (b *recreateBackoff) observeRunning(key types.NamespacedName, podUID types.UID) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.entries[key]
	if !ok {
		return 0
	}
	now := b.clock()
	if e.runningPodUID != podUID || e.runningSince.IsZero() {
		e.runningPodUID = podUID
		e.runningSince = now
		b.entries[key] = e
		return recreateBackoffResetAfter
	}
	elapsed := now.Sub(e.runningSince)
	if elapsed >= recreateBackoffResetAfter {
		delete(b.entries, key)
		return 0
	}
	return recreateBackoffResetAfter - elapsed
}

// resetRunningObservation prevents a non-Running observation from counting
// toward the stable-run decay window if the same Pod later becomes Running.
func (b *recreateBackoff) resetRunningObservation(key types.NamespacedName) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.entries[key]
	if !ok || e.runningSince.IsZero() {
		return
	}
	e.runningPodUID = ""
	e.runningSince = time.Time{}
	b.entries[key] = e
}

// recordFailure records a Failed-pod recreate delete and schedules the next
// create after 5s * 2^(failures-1), capped at 5m. If this Pod UID was
// continuously observed Running for the reset window, it starts a new incident
// at the base delay.
func (b *recreateBackoff) recordFailure(key types.NamespacedName, podUID types.UID) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.entries == nil {
		b.entries = make(map[types.NamespacedName]recreateBackoffEntry)
	}
	now := b.clock()
	e := b.entries[key]
	if e.runningPodUID == podUID && !e.runningSince.IsZero() && now.Sub(e.runningSince) >= recreateBackoffResetAfter {
		e.failures = 0
	}
	e.failures++
	e.runningPodUID = ""
	e.runningSince = time.Time{}
	delay := recreateDelayForFailures(e.failures)
	e.nextCreate = now.Add(delay)
	b.entries[key] = e
	return delay
}

func recreateDelayForFailures(failures int) time.Duration {
	delay := recreateBackoffBase
	for i := 1; i < failures; i++ {
		if delay >= recreateBackoffMax/2 {
			return recreateBackoffMax
		}
		delay *= 2
	}
	return min(delay, recreateBackoffMax)
}

// clear drops backoff state when the Sandbox can no longer recreate this Pod,
// or after a replacement Pod reaches a successful terminal/stable state.
func (b *recreateBackoff) clear(key types.NamespacedName) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.entries == nil {
		return
	}
	delete(b.entries, key)
}
