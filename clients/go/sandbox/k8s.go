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

package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/trace"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	discoveryv1client "k8s.io/client-go/kubernetes/typed/discovery/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	agentsclientset "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned"
	agentsv1beta1 "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/typed/api/v1beta1"
	extensionsclientset "sigs.k8s.io/agent-sandbox/clients/k8s/extensions/clientset/versioned"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/clients/k8s/extensions/clientset/versioned/typed/api/v1beta1"
	extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

const clientAnnotation = "agents.x-k8s.io/client-first-requested-at"

const claimDeletePollInterval = 500 * time.Millisecond

// sandboxState holds the identity metadata returned when a sandbox becomes ready.
type sandboxState struct {
	SandboxName string
	UID         types.UID
	PodName     string
	PodIP       string
	ServiceFQDN string
	Annotations map[string]string
}

// K8sHelper encapsulates all Kubernetes API interactions for sandbox lifecycle
// management. It can be shared across multiple Sandbox instances.
type K8sHelper struct {
	AgentsClient     agentsv1beta1.AgentsV1beta1Interface
	ExtensionsClient extensionsv1beta1.ExtensionsV1beta1Interface
	DynamicClient    dynamic.Interface
	CoreClient       corev1client.CoreV1Interface
	DiscoveryClient  discoveryv1client.DiscoveryV1Interface
	RestConfig       *rest.Config

	Log logr.Logger
}

// NewK8sHelper creates a K8sHelper by loading kubeconfig and constructing
// all required clientsets. If restConfig is non-nil it is used directly;
// otherwise in-cluster config is tried first, then ~/.kube/config.
func NewK8sHelper(restConfig *rest.Config, log logr.Logger) (*K8sHelper, error) {
	config := restConfig
	if config == nil {
		var err error
		config, err = rest.InClusterConfig()
		if err != nil {
			config, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
				clientcmd.NewDefaultClientConfigLoadingRules(),
				&clientcmd.ConfigOverrides{},
			).ClientConfig()
			if err != nil {
				return nil, fmt.Errorf("sandbox: failed to load kubeconfig: %w", err)
			}
		}
	}

	httpClient, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, fmt.Errorf("sandbox: failed to create shared HTTP client: %w", err)
	}

	agentsCS, err := agentsclientset.NewForConfigAndClient(config, httpClient)
	if err != nil {
		return nil, fmt.Errorf("sandbox: failed to create agents clientset: %w", err)
	}

	extensionsCS, err := extensionsclientset.NewForConfigAndClient(config, httpClient)
	if err != nil {
		return nil, fmt.Errorf("sandbox: failed to create extensions clientset: %w", err)
	}

	dynClient, err := dynamic.NewForConfigAndClient(config, httpClient)
	if err != nil {
		return nil, fmt.Errorf("sandbox: failed to create dynamic client: %w", err)
	}

	coreClient, err := corev1client.NewForConfigAndClient(config, httpClient)
	if err != nil {
		return nil, fmt.Errorf("sandbox: failed to create core client: %w", err)
	}

	discClient, err := discoveryv1client.NewForConfigAndClient(config, httpClient)
	if err != nil {
		return nil, fmt.Errorf("sandbox: failed to create discovery client: %w", err)
	}

	return &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		DynamicClient:    dynClient,
		CoreClient:       coreClient,
		DiscoveryClient:  discClient,
		RestConfig:       config,
		Log:              log,
	}, nil
}

// stampClientRequestTime records the client-side request start time on the
// claim annotations, allocating the map if needed. An existing value is left
// untouched: callers may stamp the true start of the request earlier in their
// own stack, and that is more accurate than the moment we build the claim.
// This mirrors the Python clients, which also only set the key when absent.
func stampClientRequestTime(annotations map[string]string, now time.Time) map[string]string {
	if annotations == nil {
		annotations = map[string]string{}
	}
	if _, ok := annotations[clientAnnotation]; !ok {
		annotations[clientAnnotation] = now.UTC().Format(time.RFC3339Nano)
	}
	return annotations
}

// claimLifecycle returns the claim lifecycle from opts, or nil when opts sets
// none of ShutdownAfter, ShutdownPolicy, and TTLSecondsAfterFinished. The API
// keeps whole seconds and truncates, so the deadline is rounded up to keep a
// short ShutdownAfter from expiring early. The policy defaults to Delete
// because the API's own default, Retain, would leave every expired claim behind.
func claimLifecycle(now time.Time, opts *Options) *extv1beta1.Lifecycle {
	if opts.ShutdownAfter <= 0 && opts.ShutdownPolicy == "" && opts.TTLSecondsAfterFinished == nil {
		return nil
	}
	lifecycle := &extv1beta1.Lifecycle{
		ShutdownPolicy:          cmp.Or(opts.ShutdownPolicy, extv1beta1.ShutdownPolicyDelete),
		TTLSecondsAfterFinished: opts.TTLSecondsAfterFinished,
	}
	if opts.ShutdownAfter > 0 {
		shutdownTime := metav1.NewTime(now.Add(opts.ShutdownAfter).Add(time.Second - 1).Truncate(time.Second))
		lifecycle.ShutdownTime = &shutdownTime
	}
	return lifecycle
}

// newClaim builds the SandboxClaim that Open creates from opts. The claim
// shares opts' maps and slices, so callers must not mutate its spec.
func newClaim(opts *Options, now time.Time) *extv1beta1.SandboxClaim {
	claimLabels := make(map[string]string, len(opts.Labels)+1)
	maps.Copy(claimLabels, opts.Labels)
	claimLabels[sandboxv1beta1.CreatedByLabel] = "go-client"

	claim := &extv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   opts.Namespace,
			Annotations: stampClientRequestTime(nil, now),
			Labels:      claimLabels,
		},
		Spec: extv1beta1.SandboxClaimSpec{
			WarmPoolRef: extv1beta1.SandboxWarmPoolRef{
				Name: opts.WarmPoolName,
			},
			Env:                  opts.Env,
			Lifecycle:            claimLifecycle(now, opts),
			VolumeClaimTemplates: opts.VolumeClaimTemplates,
		},
	}
	if opts.ClaimName != "" {
		claim.Name = opts.ClaimName
	} else {
		claim.GenerateName = "sandbox-claim-"
	}
	if len(opts.PodLabels) > 0 {
		claim.Spec.AdditionalPodMetadata.Labels = opts.PodLabels
	}
	if len(opts.PodAnnotations) > 0 {
		claim.Spec.AdditionalPodMetadata.Annotations = opts.PodAnnotations
	}
	return claim
}

// createClaim creates claim and returns the stored object. Errors, including
// AlreadyExists, are wrapped in ErrClaimFailed.
func (h *K8sHelper) createClaim(ctx context.Context, claim *extv1beta1.SandboxClaim, tracer trace.Tracer, svcName string) (*extv1beta1.SandboxClaim, error) {
	ctx, span := startSpan(ctx, tracer, svcName, "create_claim")
	defer span.End()

	if traceCtx := traceContextJSON(ctx); traceCtx != "" {
		claim.Annotations["opentelemetry.io/trace-context"] = traceCtx
	}

	namespace := claim.Namespace
	created, err := h.ExtensionsClient.SandboxClaims(namespace).Create(ctx, claim, metav1.CreateOptions{})
	if err != nil {
		recordError(span, err)
		return nil, fmt.Errorf("%w: warmpool=%s namespace=%s: %w", ErrClaimFailed, claim.Spec.WarmPoolRef.Name, namespace, err)
	}

	span.SetAttributes(AttrClaimName.String(created.Name))
	h.Log.Info("claim created", "claim", created.Name, "namespace", namespace)
	return created, nil
}

// getClaim fetches a SandboxClaim.
func (h *K8sHelper) getClaim(ctx context.Context, name, namespace string, tracer trace.Tracer, svcName string) (*extv1beta1.SandboxClaim, error) {
	ctx, span := startSpan(ctx, tracer, svcName, "get_claim")
	defer span.End()

	claim, err := h.ExtensionsClient.SandboxClaims(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		recordError(span, err)
		return nil, err
	}
	span.SetAttributes(AttrClaimName.String(name))
	return claim, nil
}

// deleteClaim deletes a SandboxClaim. Returns nil if the claim is already gone.
func (h *K8sHelper) deleteClaim(ctx context.Context, name, namespace string) error {
	return h.deleteClaimWithOptions(ctx, name, namespace, metav1.DeleteOptions{})
}

// deleteClaimForeground deletes a SandboxClaim with foreground propagation. A
// non-empty uid makes the delete a no-op if a same-name claim has replaced the
// original.
func (h *K8sHelper) deleteClaimForeground(ctx context.Context, name, namespace string, uid types.UID) error {
	foreground := metav1.DeletePropagationForeground
	opts := metav1.DeleteOptions{PropagationPolicy: &foreground}
	if uid != "" {
		opts.Preconditions = &metav1.Preconditions{UID: &uid}
	}
	return h.deleteClaimWithOptions(ctx, name, namespace, opts)
}

func (h *K8sHelper) deleteClaimWithOptions(ctx context.Context, name, namespace string, opts metav1.DeleteOptions) error {
	if name == "" {
		return nil
	}
	err := h.ExtensionsClient.SandboxClaims(namespace).Delete(ctx, name, opts)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			h.Log.V(1).Info("claim already deleted (404)", "claim", name)
			return nil
		}
		if opts.Preconditions != nil && k8serrors.IsConflict(err) {
			h.Log.V(1).Info("claim was replaced, nothing to delete", "claim", name)
			return nil
		}
		return fmt.Errorf("sandbox: failed to delete claim %s: %w", name, err)
	}
	h.Log.Info("claim deleted", "claim", name)
	return nil
}

// waitForClaimDeleted waits until the claim is gone or replaced by a claim
// with a different UID. Foreground deletion keeps the claim until the
// dependents the garbage collector has seen are gone.
func (h *K8sHelper) waitForClaimDeleted(ctx context.Context, name, namespace string, uid types.UID) error {
	if name == "" {
		return nil
	}
	var lastErr error
	err := wait.PollUntilContextCancel(ctx, claimDeletePollInterval, true, func(ctx context.Context) (bool, error) {
		claim, err := h.ExtensionsClient.SandboxClaims(namespace).Get(ctx, name, metav1.GetOptions{})
		switch {
		case err == nil:
			return uid != "" && claim.UID != uid, nil
		case k8serrors.IsNotFound(err):
			return true, nil
		case k8serrors.IsForbidden(err) || k8serrors.IsUnauthorized(err):
			return false, err
		}
		// Keep the last transient error when the deadline cancels the GET.
		if ctx.Err() == nil {
			lastErr = err
		}
		return false, nil
	})
	if err == nil {
		return nil
	}
	if lastErr != nil && !errors.Is(err, lastErr) {
		err = errors.Join(err, lastErr)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: waiting for claim %s to be deleted: %w", ErrTimeout, name, err)
	}
	return fmt.Errorf("sandbox: waiting for claim %s to be deleted: %w", name, err)
}

// terminalReadyReasons are Ready=False reasons that the claim and Sandbox
// controllers do not retry on their own (see computeReadyCondition in
// extensions/controllers/sandboxclaim_controller.go). Transient reasons such as
// AdoptionPending, SandboxMissing, SandboxNotReady and ReconcilerError are
// left out because the controller recovers from them. PodTerminating is also
// left out: it is transient while the Pod is being deleted, and the terminal
// phase is reported on the Finished condition. Kept in sync with
// TERMINAL_CLAIM_READY_REASONS in the Python and TypeScript SDKs.
var terminalReadyReasons = map[string]bool{
	"InvalidMetadata":                                true,
	"EnvVarsInjectionRejected":                       true,
	"VolumeClaimTemplatesError":                      true,
	extv1beta1.ClaimExpiredReason:                    true,
	sandboxv1beta1.SandboxReasonExpired:              true,
	sandboxv1beta1.SandboxReasonInvalidConfiguration: true,
	sandboxv1beta1.SandboxReasonPodFailed:            true,
	sandboxv1beta1.SandboxReasonPodSucceeded:         true,
}

// currentNotReady returns the Ready=False condition, or nil if Ready is absent,
// not False, or describes an older generation than the object's current spec.
func currentNotReady(conditions []metav1.Condition, generation int64) *metav1.Condition {
	ready := meta.FindStatusCondition(conditions, string(sandboxv1beta1.SandboxConditionReady))
	if ready == nil || ready.Status != metav1.ConditionFalse {
		return nil
	}
	if ready.ObservedGeneration != 0 && ready.ObservedGeneration < generation {
		return nil
	}
	return ready
}

// terminalFailure returns ErrClaimFailed if ready carries a terminal reason.
func terminalFailure(kind, name string, ready *metav1.Condition) error {
	if ready == nil || !terminalReadyReasons[ready.Reason] {
		return nil
	}
	return fmt.Errorf("%w: %s %s has terminal reason %s: %s", ErrClaimFailed, kind, name, ready.Reason, ready.Message)
}

// claimFailure returns an error if the claim reports a failure that waiting
// longer cannot fix, so callers fail fast instead of burning the full timeout.
func claimFailure(claim *extv1beta1.SandboxClaim) error {
	ready := currentNotReady(claim.Status.Conditions, claim.Generation)
	if ready == nil {
		return nil
	}
	switch ready.Reason {
	case "TemplateNotFound":
		return fmt.Errorf("%w: claim %s: %s", ErrTemplateNotFound, claim.Name, ready.Message)
	case "WarmPoolNotFound":
		return fmt.Errorf("%w: claim %s: %s", ErrWarmPoolNotFound, claim.Name, ready.Message)
	}
	return terminalFailure("claim", claim.Name, ready)
}

// sandboxFailure is claimFailure for the Sandbox itself, which reports
// terminal reasons (PodFailed, SandboxExpired, ...) only after the claim has
// already resolved to its name.
func sandboxFailure(sb *sandboxv1beta1.Sandbox) error {
	return terminalFailure("sandbox", sb.Name, currentNotReady(sb.Status.Conditions, sb.Generation))
}

// claimIdentityFailure returns ErrSandboxDeleted when claim is no longer the
// object Open created or adopted: a same-name replacement with another UID, or
// the original being deleted. An empty expectedUID disables the check.
func claimIdentityFailure(claim *extv1beta1.SandboxClaim, expectedUID types.UID) error {
	if expectedUID == "" {
		return nil
	}
	if claim.UID != expectedUID {
		return fmt.Errorf("%w: claim %s was replaced (uid %s, want %s)", ErrSandboxDeleted, claim.Name, claim.UID, expectedUID)
	}
	if claim.DeletionTimestamp != nil {
		return fmt.Errorf("%w: claim %s is terminating", ErrSandboxDeleted, claim.Name)
	}
	return nil
}

// sandboxIdentityFailure is claimIdentityFailure for the Sandbox CR: it
// returns ErrSandboxDeleted when sb is a same-name replacement of the
// sandbox the caller opened, or the original being deleted. An empty
// expectedUID disables the check.
func sandboxIdentityFailure(sb *sandboxv1beta1.Sandbox, expectedUID types.UID) error {
	if expectedUID == "" {
		return nil
	}
	if sb.UID != expectedUID {
		return fmt.Errorf("%w: sandbox %s was replaced (uid %s, want %s)", ErrSandboxDeleted, sb.Name, sb.UID, expectedUID)
	}
	if sb.DeletionTimestamp != nil {
		return fmt.Errorf("%w: sandbox %s is terminating", ErrSandboxDeleted, sb.Name)
	}
	return nil
}

// resolveSandboxName watches SandboxClaim status until the sandbox name is
// populated. With warm pool, the sandbox name may differ from the claim name.
// It returns early with a claimFailure error if the claim can never become ready,
// and, when expectedUID is set, if the claim is replaced or starts terminating.
func (h *K8sHelper) resolveSandboxName(ctx context.Context, claimName, namespace string, expectedUID types.UID, timeout time.Duration, tracer trace.Tracer, svcName string) (string, error) {
	ctx, span := startSpan(ctx, tracer, svcName, "resolve_sandbox_name")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	listOpts := metav1.ListOptions{
		FieldSelector: fmt.Sprintf("metadata.name=%s", claimName),
	}

	watchBackoff := 100 * time.Millisecond
	const maxWatchBackoff = 5 * time.Second

	for {
		claim, err := h.ExtensionsClient.SandboxClaims(namespace).Get(ctx, claimName, metav1.GetOptions{})
		if err == nil {
			if failure := claimIdentityFailure(claim, expectedUID); failure != nil {
				recordError(span, failure)
				return "", failure
			}
			if failure := claimFailure(claim); failure != nil {
				recordError(span, failure)
				return "", failure
			}
			if name := claim.Status.SandboxStatus.Name; name != "" {
				h.Log.Info("sandbox name resolved", "claim", claimName, "sandbox", name)
				return name, nil
			}
		} else if k8serrors.IsNotFound(err) {
			retErr := fmt.Errorf("%w: claim %s deleted during name resolution", ErrSandboxDeleted, claimName)
			recordError(span, retErr)
			return "", retErr
		} else {
			h.Log.V(1).Info("get claim failed, falling through to watch", "error", err, "claim", claimName)
		}

		watcher, err := h.ExtensionsClient.SandboxClaims(namespace).Watch(ctx, listOpts)
		if err != nil {
			if ctx.Err() != nil {
				retErr := fmt.Errorf("%w: sandbox name not resolved for claim %s within %s", ErrTimeout, claimName, timeout)
				recordError(span, retErr)
				return "", retErr
			}
			h.Log.V(1).Info("claim watch creation failed, retrying", "error", err, "claim", claimName)
			sleepWithContext(ctx, watchBackoff)
			watchBackoff *= 2
			if watchBackoff > maxWatchBackoff {
				watchBackoff = maxWatchBackoff
			}
			continue
		}

		name, done, watchErr := h.drainClaimWatch(ctx, watcher, claimName, expectedUID, timeout)
		watcher.Stop()
		if done {
			h.Log.Info("sandbox name resolved", "claim", claimName, "sandbox", name)
			return name, nil
		}
		if watchErr != nil {
			recordError(span, watchErr)
			return "", watchErr
		}
		h.Log.V(1).Info("claim watch closed, re-establishing", "claim", claimName)

		sleepWithContext(ctx, watchBackoff)
		watchBackoff *= 2
		if watchBackoff > maxWatchBackoff {
			watchBackoff = maxWatchBackoff
		}
	}
}

func (h *K8sHelper) drainClaimWatch(ctx context.Context, watcher watch.Interface, claimName string, expectedUID types.UID, timeout time.Duration) (string, bool, error) {
	for {
		select {
		case <-ctx.Done():
			return "", false, fmt.Errorf("%w: sandbox name not resolved for claim %s within %s", ErrTimeout, claimName, timeout)
		case event, ok := <-watcher.ResultChan():
			if !ok {
				return "", false, nil
			}
			if event.Type == watch.Error {
				h.Log.V(1).Info("transient claim watch error, will re-list", "error", event.Object)
				return "", false, nil
			}
			if event.Type == watch.Deleted {
				return "", false, fmt.Errorf("%w: claim %s deleted during name resolution", ErrSandboxDeleted, claimName)
			}
			claim, ok := event.Object.(*extv1beta1.SandboxClaim)
			if !ok {
				continue
			}
			if failure := claimIdentityFailure(claim, expectedUID); failure != nil {
				return "", false, failure
			}
			if failure := claimFailure(claim); failure != nil {
				return "", false, failure
			}
			if name := claim.Status.SandboxStatus.Name; name != "" {
				return name, true, nil
			}
		}
	}
}

// WaitForSandboxReady waits until the named Sandbox has a true Ready condition.
// sandboxName is the backing Sandbox name, not the SandboxClaim name. It does not
// connect to the runtime. Use a context deadline to bound the wait; cancellation
// and deadline errors are detectable with errors.Is. A missing Sandbox is waited
// for, while deletion observed during the watch returns ErrSandboxDeleted.
// A terminal Ready=False reason such as PodFailed returns ErrClaimFailed.
// API list/watch failures are retried until ctx ends.
func (h *K8sHelper) WaitForSandboxReady(ctx context.Context, sandboxName, namespace string) error {
	if sandboxName == "" || namespace == "" {
		return fmt.Errorf("sandbox: sandbox name and namespace are required")
	}
	_, err := h.waitForSandboxState(ctx, sandboxName, namespace, "readiness", "", isSandboxReady)
	return err
}

// waitForSandboxReady adds SDK tracing and timeout semantics to the shared
// wait. When minGeneration is greater than zero, only a Ready condition
// observed at that generation or later satisfies the wait; pass 0 to accept
// any Ready=True. When expectedUID is set, a same-name replacement sandbox
// fails the wait instead of satisfying it. When expectedMode is set, a
// Ready=True stamped while spec.operatingMode points the other way — another
// client re-suspended the sandbox mid-wait — does not satisfy the wait.
func (h *K8sHelper) waitForSandboxReady(ctx context.Context, sandboxName, namespace string, timeout time.Duration, minGeneration int64, expectedUID types.UID, expectedMode sandboxv1beta1.SandboxOperatingMode, tracer trace.Tracer, svcName string) (*sandboxState, error) {
	ctx, span := startSpan(ctx, tracer, svcName, "wait_for_sandbox_ready")
	defer span.End()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	done := func(sb *sandboxv1beta1.Sandbox) bool {
		if expectedMode != "" && sb.Spec.OperatingMode != expectedMode {
			return false
		}
		if minGeneration > 0 {
			return conditionObserved(sb, sandboxv1beta1.SandboxConditionReady, minGeneration)
		}
		return isSandboxReady(sb)
	}
	state, err := h.waitForSandboxState(ctx, sandboxName, namespace, "readiness", expectedUID, done)
	if err != nil {
		// Only a deadline maps to ErrTimeout. A caller cancellation (or a
		// Close/Disconnect interrupt) must stay discoverable through
		// errors.Is(err, context.Canceled), as in waitForSandboxSuspended.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%w: sandbox %s did not become ready within %s: %v", ErrTimeout, sandboxName, timeout, err)
		}
		recordError(span, err)
	}
	return state, err
}

// waitForSandboxSuspended waits until the Sandbox reports the Suspended
// condition, meaning the controller has terminated the backing pod. The
// condition must have been observed at minGeneration or later, so a
// Suspended=True left over from an earlier suspend cycle does not satisfy
// the wait before the controller acts on the new patch. When expectedUID is
// set, a same-name replacement sandbox fails the wait instead of satisfying
// it.
func (h *K8sHelper) waitForSandboxSuspended(ctx context.Context, sandboxName, namespace string, timeout time.Duration, minGeneration int64, expectedUID types.UID, tracer trace.Tracer, svcName string) error {
	ctx, span := startSpan(ctx, tracer, svcName, "wait_for_sandbox_suspended")
	defer span.End()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	done := func(sb *sandboxv1beta1.Sandbox) bool {
		// A Suspended=True stamped while spec.operatingMode already points
		// back to Running describes a suspension nobody wants anymore: the
		// wait must not report success on it.
		return sb.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended &&
			conditionObserved(sb, sandboxv1beta1.SandboxConditionSuspended, minGeneration)
	}
	_, err := h.waitForSandboxState(ctx, sandboxName, namespace, "suspension", expectedUID, done)
	if err != nil {
		// Only a deadline maps to ErrTimeout. A caller cancellation (or a
		// Close/Disconnect interrupt) must stay discoverable through
		// errors.Is(err, context.Canceled).
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%w: sandbox %s did not suspend within %s: %v", ErrTimeout, sandboxName, timeout, err)
		}
		recordError(span, err)
	}
	return err
}

// getSandbox reads the Sandbox CR.
func (h *K8sHelper) getSandbox(ctx context.Context, name, namespace string) (*sandboxv1beta1.Sandbox, error) {
	return h.AgentsClient.Sandboxes(namespace).Get(ctx, name, metav1.GetOptions{})
}

// patchSandboxOperatingMode sets spec.operatingMode on the Sandbox CR, which
// is how a client asks the controller to suspend or resume the sandbox. It
// returns the patched object so the caller can gate status waits on the
// generation the controller must observe. When expectedUID is set, the patch
// carries a JSON Patch test op on metadata.uid, so the API server rejects it
// if a same-name replacement was created between the SDK's read and write;
// an empty expectedUID leaves the patch unguarded.
func (h *K8sHelper) patchSandboxOperatingMode(ctx context.Context, name, namespace string, mode sandboxv1beta1.SandboxOperatingMode, expectedUID types.UID, tracer trace.Tracer, svcName string) (*sandboxv1beta1.Sandbox, error) {
	ctx, span := startSpan(ctx, tracer, svcName, "patch_operating_mode")
	defer span.End()

	patchType := types.MergePatchType
	patch := []byte(fmt.Sprintf(`{"spec":{"operatingMode":%q}}`, mode))
	if expectedUID != "" {
		patchType = types.JSONPatchType
		patch = []byte(fmt.Sprintf(`[{"op":"test","path":"/metadata/uid","value":%q},{"op":"add","path":"/spec/operatingMode","value":%q}]`, expectedUID, mode))
	}
	patched, err := h.AgentsClient.Sandboxes(namespace).Patch(ctx, name, patchType, patch, metav1.PatchOptions{})
	if err != nil {
		recordError(span, err)
		return nil, fmt.Errorf("sandbox: failed to set operatingMode %s on %s: %w", mode, name, err)
	}
	h.Log.Info("operatingMode patched", "sandbox", name, "mode", mode)
	return patched, nil
}

// waitForSandboxState shares the list/watch loop between SDK opens and public
// waits. The done predicate selects the awaited state and desc names it in
// error messages ("readiness", "suspension"). When expectedUID is set, a
// sandbox that matches the name but not the UID — a same-name replacement
// created while the wait ran — fails the wait instead of being evaluated
// against done.
func (h *K8sHelper) waitForSandboxState(ctx context.Context, sandboxName, namespace, desc string, expectedUID types.UID, done func(*sandboxv1beta1.Sandbox) bool) (*sandboxState, error) {
	listOpts := metav1.ListOptions{
		FieldSelector: fmt.Sprintf("metadata.name=%s", sandboxName),
	}

	watchBackoff := 100 * time.Millisecond
	const maxWatchBackoff = 5 * time.Second
	var lastConditions string

	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("sandbox %s %s wait ended (last conditions: %s): %w", sandboxName, desc, lastConditions, err)
		}
		list, listErr := h.AgentsClient.Sandboxes(namespace).List(ctx, listOpts)
		if listErr == nil {
			for i := range list.Items {
				if list.Items[i].Name != sandboxName {
					continue
				}
				if failure := sandboxIdentityFailure(&list.Items[i], expectedUID); failure != nil {
					return nil, failure
				}
				if done(&list.Items[i]) {
					return extractState(&list.Items[i]), nil
				}
				if failure := sandboxFailure(&list.Items[i]); failure != nil {
					return nil, failure
				}
				lastConditions = formatConditions(list.Items[i].Status.Conditions)
			}
			listOpts.ResourceVersion = list.ResourceVersion
		} else {
			h.Log.V(1).Info("list sandboxes failed, falling through to watch", "error", listErr, "sandbox", sandboxName)
		}

		watcher, err := h.AgentsClient.Sandboxes(namespace).Watch(ctx, listOpts)
		if err != nil {
			if ctx.Err() != nil {
				retErr := fmt.Errorf("sandbox %s %s wait ended (last conditions: %s): %w", sandboxName, desc, lastConditions, ctx.Err())
				return nil, retErr
			}
			h.Log.V(1).Info("watch creation failed, retrying", "error", err, "sandbox", sandboxName)
			listOpts.ResourceVersion = ""
			sleepWithContext(ctx, watchBackoff)
			watchBackoff *= 2
			if watchBackoff > maxWatchBackoff {
				watchBackoff = maxWatchBackoff
			}
			continue
		}

		state, reached, watchErr := h.drainSandboxWatch(ctx, watcher, sandboxName, &lastConditions, desc, expectedUID, done)
		watcher.Stop()
		if reached {
			return state, nil
		}
		if watchErr != nil {
			return nil, watchErr
		}
		h.Log.V(1).Info("sandbox watch closed, re-establishing", "sandbox", sandboxName)
		listOpts.ResourceVersion = ""

		sleepWithContext(ctx, watchBackoff)
		watchBackoff *= 2
		if watchBackoff > maxWatchBackoff {
			watchBackoff = maxWatchBackoff
		}
	}
}

func (h *K8sHelper) drainSandboxWatch(ctx context.Context, watcher watch.Interface, sandboxName string, lastConditions *string, desc string, expectedUID types.UID, done func(*sandboxv1beta1.Sandbox) bool) (*sandboxState, bool, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, false, fmt.Errorf("sandbox %s %s wait ended (last conditions: %s): %w", sandboxName, desc, *lastConditions, ctx.Err())
		case event, ok := <-watcher.ResultChan():
			if !ok {
				return nil, false, nil
			}
			if event.Type == watch.Error {
				h.Log.V(1).Info("transient watch error, will re-list", "error", event.Object)
				return nil, false, nil
			}
			if event.Type == watch.Deleted {
				return nil, false, ErrSandboxDeleted
			}
			sb, ok := event.Object.(*sandboxv1beta1.Sandbox)
			if !ok {
				continue
			}
			if sb.Name != sandboxName {
				continue
			}
			if failure := sandboxIdentityFailure(sb, expectedUID); failure != nil {
				return nil, false, failure
			}
			*lastConditions = formatConditions(sb.Status.Conditions)
			if done(sb) {
				return extractState(sb), true, nil
			}
			if failure := sandboxFailure(sb); failure != nil {
				return nil, false, failure
			}
		}
	}
}

// verifyClaimExists checks that the SandboxClaim still exists and returns it.
func (h *K8sHelper) verifyClaimExists(ctx context.Context, name, namespace string, tracer trace.Tracer, svcName string) (*extv1beta1.SandboxClaim, error) {
	ctx, span := startSpan(ctx, tracer, svcName, "verify_claim_exists")
	defer span.End()

	claim, err := h.ExtensionsClient.SandboxClaims(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		// Only NotFound means the claim is gone. Any other error, such as a
		// refused connection or a 503, says nothing about the claim.
		var retErr error
		if k8serrors.IsNotFound(err) {
			retErr = fmt.Errorf("%w: claim %s: %w", ErrSandboxDeleted, name, err)
		} else {
			retErr = fmt.Errorf("get claim %s: %w", name, err)
		}
		recordError(span, retErr)
		return nil, retErr
	}
	return claim, nil
}

// verifySandboxAlive checks that the sandbox still exists and is ready,
// returning updated state.
func (h *K8sHelper) verifySandboxAlive(ctx context.Context, name, namespace string, tracer trace.Tracer, svcName string) (*sandboxState, error) {
	ctx, span := startSpan(ctx, tracer, svcName, "verify_sandbox_alive")
	defer span.End()

	sb, err := h.AgentsClient.Sandboxes(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		retErr := fmt.Errorf("sandbox: pod no longer available for %s: %w", name, err)
		recordError(span, retErr)
		return nil, retErr
	}
	if !isSandboxReady(sb) {
		retErr := fmt.Errorf("sandbox: %s is no longer ready (conditions: %s)", name, formatConditions(sb.Status.Conditions))
		recordError(span, retErr)
		return nil, retErr
	}
	return extractState(sb), nil
}

func isSandboxReady(sb *sandboxv1beta1.Sandbox) bool {
	for _, cond := range sb.Status.Conditions {
		if cond.Type == string(sandboxv1beta1.SandboxConditionReady) && cond.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}

// conditionObserved reports whether the given condition is True and was
// written by a controller that had observed generation minGeneration or
// later. Without the generation floor, a condition left over from an
// earlier spec would report success before the controller acts on the
// current one — e.g. a Suspended=True from a previous suspend cycle, or a
// Ready=True from before an interrupted suspend.
func conditionObserved(sb *sandboxv1beta1.Sandbox, condType sandboxv1beta1.ConditionType, minGeneration int64) bool {
	for _, cond := range sb.Status.Conditions {
		if cond.Type == string(condType) && cond.Status == metav1.ConditionTrue {
			return cond.ObservedGeneration >= minGeneration
		}
	}
	return false
}

func extractState(sb *sandboxv1beta1.Sandbox) *sandboxState {
	state := &sandboxState{
		SandboxName: sb.Name,
		UID:         sb.UID,
	}
	if sb.Annotations != nil {
		state.Annotations = make(map[string]string, len(sb.Annotations))
		maps.Copy(state.Annotations, sb.Annotations)
	}
	if name, ok := sb.Annotations[PodNameAnnotation]; ok && name != "" {
		state.PodName = name
	} else {
		state.PodName = sb.Name
	}
	state.PodIP = selectPodIP(sb.Status.PodIPs)
	state.ServiceFQDN = sb.Status.ServiceFQDN
	return state
}

func formatConditions(conditions []metav1.Condition) string {
	if len(conditions) == 0 {
		return "none observed"
	}
	var b strings.Builder
	for i, cond := range conditions {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(cond.Type)
		b.WriteByte('=')
		b.WriteString(string(cond.Status))
	}
	return b.String()
}

// A delayed idle cleanup must never delete a replacement, even on retry.
// A conflict alone does not prove that the original claim is gone.
func (h *K8sHelper) deleteIdleClaim(ctx context.Context, name, namespace string, uid types.UID, foreground bool) error {
	claims := h.ExtensionsClient.SandboxClaims(namespace)
	opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
	if foreground {
		policy := metav1.DeletePropagationForeground
		opts.PropagationPolicy = &policy
	}
	err := claims.Delete(ctx, name, opts)
	if err == nil || k8serrors.IsNotFound(err) {
		return nil
	}
	if k8serrors.IsConflict(err) {
		claim, getErr := claims.Get(ctx, name, metav1.GetOptions{})
		if k8serrors.IsNotFound(getErr) || getErr == nil && claim.UID != uid {
			return nil
		}
		if getErr != nil {
			return fmt.Errorf("verify idle claim %s after delete conflict: %w", name, getErr)
		}
	}
	return fmt.Errorf("delete idle claim %s: %w", name, err)
}
