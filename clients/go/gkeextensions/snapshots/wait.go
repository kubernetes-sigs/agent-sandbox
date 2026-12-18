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
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
	agentsv1beta1 "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/typed/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/clients/k8s/extensions/clientset/versioned/typed/api/v1beta1"
)

func sleepWithContext(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// waitForTrigger lists and watches the trigger until its Triggered
// condition reports completion or failure, mirroring the core SDK's
// backoff loop (clients/go/sandbox/k8s.go).
func (e *Engine) waitForTrigger(ctx context.Context, name, resourceVersion string) (*Snapshot, error) {
	listOpts := metav1.ListOptions{
		FieldSelector:   "metadata.name=" + name,
		ResourceVersion: resourceVersion,
	}
	backoff := 100 * time.Millisecond
	const maxBackoff = 5 * time.Second

	for {
		if err := ctx.Err(); err != nil {
			return nil, triggerWaitErr(name, err)
		}
		list, err := e.k8s.DynamicClient.Resource(manualTriggerGVR).Namespace(e.namespace).List(ctx, listOpts)
		if err != nil {
			if permanentAPIError(err) {
				return nil, fmt.Errorf("snapshots: list triggers for %s: %w", name, err)
			}
		} else {
			for i := range list.Items {
				obj := &list.Items[i]
				if obj.GetName() != name {
					continue
				}
				snap, done, fail := triggerOutcome(obj)
				if fail != nil {
					return nil, fail
				}
				if done {
					return snap, nil
				}
			}
			listOpts.ResourceVersion = list.GetResourceVersion()
		}

		watcher, err := e.k8s.DynamicClient.Resource(manualTriggerGVR).Namespace(e.namespace).Watch(ctx, listOpts)
		if err != nil {
			if ctx.Err() != nil {
				return nil, triggerWaitErr(name, ctx.Err())
			}
			if permanentAPIError(err) {
				return nil, fmt.Errorf("snapshots: watch trigger %s: %w", name, err)
			}
			listOpts.ResourceVersion = ""
			sleepWithContext(ctx, backoff)
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		snap, done, watchErr := e.drainTriggerWatch(ctx, watcher, name)
		watcher.Stop()
		if done {
			return snap, nil
		}
		if watchErr != nil {
			return nil, watchErr
		}
		listOpts.ResourceVersion = ""
		sleepWithContext(ctx, backoff)
		backoff = min(backoff*2, maxBackoff)
	}
}

func triggerWaitErr(name string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: trigger %s was not processed in time: %v", sandbox.ErrTimeout, name, err)
	}
	return fmt.Errorf("snapshots: trigger %s wait cancelled: %w", name, err)
}

func (e *Engine) drainTriggerWatch(ctx context.Context, watcher watch.Interface, name string) (*Snapshot, bool, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, false, triggerWaitErr(name, ctx.Err())
		case event, ok := <-watcher.ResultChan():
			if !ok {
				return nil, false, nil
			}
			switch event.Type {
			case watch.Deleted:
				return nil, false, fmt.Errorf("snapshots: trigger %s was deleted before completion", name)
			case watch.Error:
				return nil, false, nil // transient: re-list
			case watch.Added, watch.Modified:
				obj, ok := event.Object.(*unstructured.Unstructured)
				if !ok {
					continue
				}
				snap, done, fail := triggerOutcome(obj)
				if fail != nil {
					return nil, false, fail
				}
				if done {
					return snap, true, nil
				}
			}
		}
	}
}

// triggerOutcome inspects the Triggered condition: Complete yields the
// snapshot, Failed/Error yields ErrSnapshotFailed, anything else is pending.
func triggerOutcome(obj *unstructured.Unstructured) (*Snapshot, bool, error) {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		cond, ok := c.(map[string]any)
		if !ok || cond["type"] != "Triggered" {
			continue
		}
		status, _ := cond["status"].(string)
		reason, _ := cond["reason"].(string)
		switch {
		case status == "True" && reason == "Complete":
			uid, _, _ := unstructured.NestedString(obj.Object, "status", "snapshotCreated", "name")
			if uid == "" {
				return nil, false, fmt.Errorf("%w: trigger completed without a snapshot name", ErrSnapshotFailed)
			}
			ts, _ := cond["lastTransitionTime"].(string)
			created, _ := time.Parse(time.RFC3339, ts)
			return &Snapshot{UID: uid, Status: "Ready", CreatedAt: created}, true, nil
		case status == "False" && (reason == "Failed" || reason == "Error"):
			msg, _ := cond["message"].(string)
			return nil, false, fmt.Errorf("%w: %s", ErrSnapshotFailed, msg)
		}
	}
	return nil, false, nil
}

// waitForSnapshotDeletion polls and watches until the PodSnapshot is gone.
// Each watch starts from the preceding Get's resourceVersion. NotFound means
// deleted; permanent API errors return immediately, transient ones back off.
func (e *Engine) waitForSnapshotDeletion(ctx context.Context, uid string) error {
	listOpts := metav1.ListOptions{FieldSelector: "metadata.name=" + uid}
	backoff := 100 * time.Millisecond
	const maxBackoff = 5 * time.Second

	for {
		if err := ctx.Err(); err != nil {
			return deletionWaitErr(uid, err)
		}
		obj, err := e.k8s.DynamicClient.Resource(podSnapshotGVR).Namespace(e.namespace).Get(ctx, uid, metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			if permanentAPIError(err) {
				return fmt.Errorf("snapshots: get snapshot %s: %w", uid, err)
			}
			// Retry a transient Get with backoff instead of watching
			// unanchored: a deletion before an unanchored watch is missed.
			sleepWithContext(ctx, backoff)
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		// Anchor the watch at the Get's resourceVersion like waitForTrigger
		// does with its List.
		listOpts.ResourceVersion = obj.GetResourceVersion()
		watcher, err := e.k8s.DynamicClient.Resource(podSnapshotGVR).Namespace(e.namespace).Watch(ctx, listOpts)
		if err != nil {
			if ctx.Err() != nil {
				return deletionWaitErr(uid, ctx.Err())
			}
			if permanentAPIError(err) {
				return fmt.Errorf("snapshots: watch snapshot %s: %w", uid, err)
			}
			sleepWithContext(ctx, backoff)
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		gone, watchErr := drainDeletionWatch(ctx, watcher)
		watcher.Stop()
		if gone {
			return nil
		}
		if watchErr != nil {
			return deletionWaitErr(uid, watchErr)
		}
		sleepWithContext(ctx, backoff)
		backoff = min(backoff*2, maxBackoff)
	}
}

func deletionWaitErr(uid string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: snapshot %s deletion not confirmed in time: %v", sandbox.ErrTimeout, uid, err)
	}
	return fmt.Errorf("snapshots: snapshot %s deletion wait cancelled: %w", uid, err)
}

func drainDeletionWatch(ctx context.Context, watcher watch.Interface) (bool, error) {
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case event, ok := <-watcher.ResultChan():
			if !ok {
				return false, nil
			}
			if event.Type == watch.Deleted {
				return true, nil
			}
		}
	}
}

// permanentAPIError reports errors waiting cannot fix, so polls surface them
// instead of burning the whole budget on a timeout.
func permanentAPIError(err error) bool {
	return k8serrors.IsForbidden(err) || k8serrors.IsUnauthorized(err)
}

// waitForSnapshotReady polls until the PodSnapshot reports Ready, so callers
// never act on a snapshot the controller has not finished storing.
func (e *Engine) waitForSnapshotReady(ctx context.Context, uid string) error {
	err := wait.PollUntilContextCancel(ctx, propagationPollInterval, true, func(ctx context.Context) (bool, error) {
		obj, err := e.k8s.DynamicClient.Resource(podSnapshotGVR).Namespace(e.namespace).Get(ctx, uid, metav1.GetOptions{})
		if err != nil {
			if permanentAPIError(err) {
				return false, fmt.Errorf("snapshots: read snapshot %s: %w", uid, err)
			}
			return false, nil // not visible yet or transient: keep polling
		}
		return snapshotReady(obj), nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: snapshot %s did not become ready: %v", sandbox.ErrTimeout, uid, err)
	}
	return err
}

var propagationTimeout = 30 * time.Second

const propagationPollInterval = 500 * time.Millisecond

// patchRestoreAnnotation sets (or, with uid "", removes) the restore-target
// annotation on the claim. The claim controller merges additional pod
// metadata into the Sandbox podTemplate and removes keys the claim dropped.
func patchRestoreAnnotation(ctx context.Context, ext extensionsv1beta1.ExtensionsV1beta1Interface, namespace, claimName, uid string) (types.UID, error) {
	var value any
	if uid != "" {
		value = uid
	}
	patch, err := json.Marshal(map[string]any{
		"spec": map[string]any{"additionalPodMetadata": map[string]any{
			"annotations": map[string]any{restoreAnnotation: value},
		}},
	})
	if err != nil {
		return "", fmt.Errorf("snapshots: build restore annotation patch: %w", err)
	}
	claim, err := ext.SandboxClaims(namespace).Patch(ctx, claimName, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return "", fmt.Errorf("snapshots: patch claim %s restore annotation: %w", claimName, err)
	}
	return claim.UID, nil
}

// clearRestoreAnnotationIf removes the restore annotation only when it still
// equals uid. A JSON Patch test op makes the check atomic on the API server,
// so a target written by another client between read and write survives.
func clearRestoreAnnotationIf(ctx context.Context, ext extensionsv1beta1.ExtensionsV1beta1Interface, namespace, claimName, uid string, claimUID types.UID) error {
	path := "/spec/additionalPodMetadata/annotations/" + strings.ReplaceAll(restoreAnnotation, "/", "~1")
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": claimUID},
		{"op": "test", "path": path, "value": uid},
		{"op": "remove", "path": path},
	})
	if err != nil {
		return fmt.Errorf("snapshots: build restore annotation cleanup patch: %w", err)
	}
	_, err = ext.SandboxClaims(namespace).Patch(ctx, claimName, types.JSONPatchType, patch, metav1.PatchOptions{})
	if k8serrors.IsConflict(err) || k8serrors.IsInvalid(err) || k8serrors.IsNotFound(err) {
		return nil // test failed or claim gone: a newer target (or none) stands
	}
	if err != nil {
		return fmt.Errorf("snapshots: clear claim %s restore annotation: %w", claimName, err)
	}
	return nil
}

// waitForRestoreAnnotation waits until the Sandbox podTemplate reflects the
// claim's restore annotation (or its removal, when want is ""). Resuming
// earlier lets the controller build the pod from stale metadata.
func waitForRestoreAnnotation(ctx context.Context, agents agentsv1beta1.AgentsV1beta1Interface, namespace, sandboxName, want string) (*sandboxv1beta1.Sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, propagationTimeout)
	defer cancel()
	var sb *sandboxv1beta1.Sandbox
	err := wait.PollUntilContextCancel(ctx, propagationPollInterval, true, func(ctx context.Context) (bool, error) {
		var err error
		sb, err = agents.Sandboxes(namespace).Get(ctx, sandboxName, metav1.GetOptions{})
		if err != nil {
			if k8serrors.IsNotFound(err) {
				return false, fmt.Errorf("%w: %w", sandbox.ErrSandboxDeleted, err)
			}
			if permanentAPIError(err) {
				return false, fmt.Errorf("snapshots: read sandbox %s: %w", sandboxName, err)
			}
			return false, nil // transient: keep polling
		}
		return sb.Spec.PodTemplate.ObjectMeta.Annotations[restoreAnnotation] == want, nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("%w: restore annotation did not propagate to sandbox %s", sandbox.ErrTimeout, sandboxName)
	}
	return sb, err
}

// A suspension request can precede Pod deletion. Record the old UID unless
// the controller has already confirmed termination for this generation.
func (e *Engine) previousPodUID(ctx context.Context, sb *sandboxv1beta1.Sandbox) (types.UID, bool) {
	cond := meta.FindStatusCondition(sb.Status.Conditions, string(sandboxv1beta1.SandboxConditionSuspended))
	if sb.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended &&
		cond != nil && cond.Status == metav1.ConditionTrue && cond.ObservedGeneration == sb.Generation {
		return "", true
	}
	// This optional read must not consume the full resume budget.
	ctx, cancel := context.WithTimeout(ctx, propagationPollInterval)
	defer cancel()
	pod, err := e.k8s.CoreClient.Pods(e.namespace).Get(ctx, sb.Name, metav1.GetOptions{})
	if err != nil {
		return "", k8serrors.IsNotFound(err)
	}
	return pod.UID, pod.UID != ""
}

type restorePin struct {
	target      string
	claimUID    types.UID
	sandboxUID  types.UID
	oldPodUID   types.UID
	oldPodKnown bool
}

// The controller creates the replacement Pod under the Sandbox name, even
// after warm pool adoption.
func (e *Engine) restorePod(ctx context.Context, pin *restorePin) (*corev1.Pod, error) {
	pod, err := e.k8s.CoreClient.Pods(e.namespace).Get(ctx, e.sandboxName, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		pin.oldPodKnown = true
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("snapshots: read pod %s: %w", e.sandboxName, err)
	}
	// The controller can copy annotations to an existing Pod. A later
	// metadata update cannot make that Pod a new restore.
	owner := metav1.GetControllerOfNoCopy(pod)
	if !pin.oldPodKnown || pod.DeletionTimestamp != nil || owner == nil ||
		owner.UID != pin.sandboxUID || pod.Annotations[restoreAnnotation] != pin.target {
		pin.oldPodUID, pin.oldPodKnown = pod.UID, true
		return nil, nil
	}
	if pod.UID == "" || pod.UID == pin.oldPodUID {
		return nil, nil
	}
	return pod, nil
}

// Initial cleanup need not wait for PodRestored or Ready.
func (e *Engine) waitForRestorePod(ctx context.Context, pin *restorePin) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return wait.PollUntilContextCancel(ctx, propagationPollInterval, true, func(ctx context.Context) (bool, error) {
		pod, err := e.restorePod(ctx, pin)
		if permanentAPIError(err) {
			return false, err
		}
		return pod != nil, nil
	})
}

// A reconnect can succeed long after the initial Pod polling budget expired.
func (e *Engine) retryRestoreCleanup(ctx context.Context, claimName string) {
	pin := e.pendingRestore
	if pin == nil {
		return
	}
	pod, err := e.restorePod(ctx, pin)
	if pod != nil {
		err = verifyPodRestored(pod, pin.target)
	}
	if err != nil {
		e.log.Error(err, "cannot verify restore after reconnect, keeping restore annotation")
	} else if pod != nil {
		e.clearPin(ctx, claimName, pin)
	}
}

// checkPodRestored verifies the GKE controller restored the pod from the
// expected snapshot: the PodRestored condition must be True and name the
// snapshot UID in its message (the controller's reporting convention).
func checkPodRestored(ctx context.Context, core corev1client.CoreV1Interface, namespace, podName, uid string) error {
	pod, err := core.Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("snapshots: read pod %s: %w", podName, err)
	}
	return verifyPodRestored(pod, uid)
}

// Snapshot UIDs are object names. Skip the description (even "snapshot" is
// a valid name) and match whole names, including dotted labels.
var (
	restorePrefix = regexp.MustCompile(`(?i)^.*\brestored\s+from\s+(?:snapshot\s+)?`)
	snapshotNames = regexp.MustCompile(`[\w-]+(?:\.[\w-]+)*`)
)

func verifyPodRestored(pod *corev1.Pod, uid string) error {
	for _, cond := range pod.Status.Conditions {
		if cond.Type != "PodRestored" {
			continue
		}
		message := restorePrefix.ReplaceAllString(cond.Message, "")
		if cond.Status == corev1.ConditionTrue && slices.Contains(snapshotNames.FindAllString(message, -1), uid) {
			return nil
		}
		return fmt.Errorf("%w: PodRestored=%s reason=%s message=%q", ErrRestoreVerification, cond.Status, cond.Reason, cond.Message)
	}
	return fmt.Errorf("%w: pod %s started as a fresh instance (no PodRestored condition)", ErrRestoreVerification, pod.Name)
}
