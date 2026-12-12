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
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	fakecore "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
	fakeagents "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
	fakeexttyped "sigs.k8s.io/agent-sandbox/clients/k8s/extensions/clientset/versioned/typed/api/v1beta1/fake"
	extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

func TestSuspend_SnapshotsFirst(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, agentsCS, dyn, _, h := newOpenedSandbox(t, cr)
	completeTriggerOnCreate(dyn, "snap-uid-1")
	w := newSandbox(sb, h, "default", logr.Discard())

	stop := controllerStop(t)
	simulateController(agentsCS, func(cr *sandboxv1beta1.Sandbox) {
		upsertCondition(cr, suspendedCond())
	}, stop)

	if err := w.Suspend(context.Background(), WithSuspendTimeout(10*time.Second)); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	if len(w.engine.triggers) != 1 {
		t.Fatalf("expected one recorded trigger, got %v", w.engine.triggers)
	}
	suspended, err := w.IsSuspended(context.Background())
	if err != nil || !suspended {
		t.Fatalf("IsSuspended = %v err=%v, want true", suspended, err)
	}
}

func TestSuspend_AlreadySuspendedSkipsSnapshot(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, agentsCS, dyn, _, h := newOpenedSandbox(t, cr)
	completeTriggerOnCreate(dyn, "snap-uid-1")
	w := newSandbox(sb, h, "default", logr.Discard())

	stop := controllerStop(t)
	simulateController(agentsCS, func(cr *sandboxv1beta1.Sandbox) {
		upsertCondition(cr, suspendedCond())
	}, stop)

	if err := w.Suspend(context.Background(), WithSuspendTimeout(10*time.Second)); err != nil {
		t.Fatalf("first Suspend: %v", err)
	}
	createsBefore := countCreates(dyn)
	// A retry after a timed-out Suspend must complete the suspension without
	// snapshotting a pod that is already gone.
	if err := w.Suspend(context.Background(), WithSuspendTimeout(10*time.Second)); err != nil {
		t.Fatalf("second Suspend: %v", err)
	}
	if len(w.engine.triggers) != 1 {
		t.Fatalf("second Suspend recorded a new trigger: %v", w.engine.triggers)
	}
	if creates := countCreates(dyn); creates != createsBefore {
		t.Fatalf("second Suspend issued %d creates, want %d", creates, createsBefore)
	}
}

func countCreates(dyn *dynamicfake.FakeDynamicClient) int {
	n := 0
	for _, a := range dyn.Actions() {
		if a.GetVerb() == "create" {
			n++
		}
	}
	return n
}

func TestSuspend_WithoutSnapshot(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, agentsCS, dyn, _, h := newOpenedSandbox(t, cr)
	w := newSandbox(sb, h, "default", logr.Discard())

	stop := controllerStop(t)
	simulateController(agentsCS, func(cr *sandboxv1beta1.Sandbox) {
		upsertCondition(cr, suspendedCond())
	}, stop)

	if err := w.Suspend(context.Background(), WithoutSnapshot(), WithSuspendTimeout(10*time.Second)); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	if len(w.engine.triggers) != 0 {
		t.Fatalf("WithoutSnapshot must not create triggers: %v", w.engine.triggers)
	}
	for _, a := range dyn.Actions() {
		if a.GetVerb() == "create" {
			t.Fatal("WithoutSnapshot issued a trigger create")
		}
	}
	suspended, err := w.IsSuspended(context.Background())
	if err != nil || !suspended {
		t.Fatalf("IsSuspended = %v err=%v, want true", suspended, err)
	}
}

func TestSuspend_SnapshotFailureAborts(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, agentsCS, dyn, _, h := newOpenedSandbox(t, cr)
	failTriggerOnCreate(dyn, "quota exceeded")
	w := newSandbox(sb, h, "default", logr.Discard())

	err := w.Suspend(context.Background(), WithSuspendTimeout(10*time.Second))
	if !errors.Is(err, ErrSnapshotFailed) {
		t.Fatalf("err = %v, want ErrSnapshotFailed", err)
	}
	for _, a := range agentsCS.Actions() {
		if a.GetVerb() == "patch" {
			t.Fatal("operatingMode patched despite snapshot failure")
		}
	}
}

func TestSuspend_MissingNameHashFails(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	// no status.selector
	sb, _, _, _, h := newOpenedSandbox(t, cr)
	w := newSandbox(sb, h, "default", logr.Discard())
	if err := w.Suspend(context.Background(), WithSuspendTimeout(5*time.Second)); err == nil {
		t.Fatal("expected failure without a name hash")
	}
}

func seedRestoredPod(t *testing.T, coreCS *fakecore.Clientset, name, uid string) {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
			Type: "PodRestored", Status: corev1.ConditionTrue,
			Message: "restored from snapshot " + uid,
		}}},
	}
	if _, err := coreCS.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed pod: %v", err)
	}
}

// suspendCR flips an opened sandbox to suspended through the fake, so Resume
// tests start from the suspended state without driving a full Suspend.
func suspendCR(t *testing.T, cs *fakeagents.Clientset) {
	t.Helper()
	ctx := context.Background()
	cr, err := cs.AgentsV1beta1().Sandboxes("default").Get(ctx, "sb-1", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get cr: %v", err)
	}
	cr.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	upsertCondition(cr, suspendedCond())
	if _, err := cs.AgentsV1beta1().Sandboxes("default").Update(ctx, cr, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("suspend cr: %v", err)
	}
}

func TestResume_RestoresFromLatest(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, agentsCS, dyn, coreCS, h := newOpenedSandbox(t, cr)
	suspendCR(t, agentsCS)
	if err := dyn.Tracker().Add(newPodSnapshot("snap-a", "hash-1", true, time.Now())); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	seedRestoredPod(t, coreCS, "sb-1", "snap-a")
	w := newSandbox(sb, h, "default", logr.Discard())

	// Resume pins the restore annotation to snap-a; simulate the claim
	// controller propagating it to the podTemplate.
	stop := controllerStop(t)
	simulateRestorePropagation(t, h, agentsCS, w.ClaimName(), "sb-1", stop)

	res, err := w.Resume(context.Background(), WithTimeout(10*time.Second))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if !res.RestoredFromSnapshot || res.SnapshotUID != "snap-a" {
		t.Fatalf("result = %+v, want restored from snap-a", res)
	}
}

func TestResume_NoSnapshots(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, agentsCS, _, _, h := newOpenedSandbox(t, cr)
	suspendCR(t, agentsCS)
	w := newSandbox(sb, h, "default", logr.Discard())

	stop := controllerStop(t)
	simulateController(agentsCS, func(cr *sandboxv1beta1.Sandbox) {
		upsertCondition(cr, readyCond())
	}, stop)

	res, err := w.Resume(context.Background(), WithTimeout(10*time.Second))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res.RestoredFromSnapshot || res.SnapshotUID != "" {
		t.Fatalf("result = %+v, want no restore", res)
	}
}

func TestResume_AlreadyRunning(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, _, _, _, h := newOpenedSandbox(t, cr)
	w := newSandbox(sb, h, "default", logr.Discard())
	res, err := w.Resume(context.Background(), WithTimeout(10*time.Second))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res.RestoredFromSnapshot {
		t.Fatalf("running sandbox must not report a restore: %+v", res)
	}
}

func TestResume_VerificationFailure(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, agentsCS, dyn, coreCS, h := newOpenedSandbox(t, cr)
	suspendCR(t, agentsCS)
	if err := dyn.Tracker().Add(newPodSnapshot("snap-a", "hash-1", true, time.Now())); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	// The pod exists but carries no PodRestored condition: a fresh instance.
	freshPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "sb-1", Namespace: "default"}}
	if _, err := coreCS.CoreV1().Pods("default").Create(context.Background(), freshPod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed fresh pod: %v", err)
	}
	w := newSandbox(sb, h, "default", logr.Discard())

	stop := controllerStop(t)
	simulateRestorePropagation(t, h, agentsCS, w.ClaimName(), "sb-1", stop)

	_, err := w.Resume(context.Background(), WithTimeout(10*time.Second))
	if !errors.Is(err, ErrRestoreVerification) {
		t.Fatalf("err = %v, want ErrRestoreVerification", err)
	}
}

func TestResume_ClearsStaleRestoreAnnotation(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	cr.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{restoreAnnotation: "stale-uid"}
	sb, agentsCS, _, _, h := newOpenedSandbox(t, cr)
	suspendCR(t, agentsCS)
	w := newSandbox(sb, h, "default", logr.Discard())

	ctx := context.Background()
	claimName := w.ClaimName()
	claim, err := h.ExtensionsClient.SandboxClaims("default").Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get claim: %v", err)
	}
	claim.Spec.AdditionalPodMetadata.Annotations = map[string]string{restoreAnnotation: "stale-uid"}
	if _, err := h.ExtensionsClient.SandboxClaims("default").Update(ctx, claim, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("seed claim annotation: %v", err)
	}

	// Stand in for the claim controller: once the claim drops the restore
	// annotation, the shared simulator removes it from the podTemplate and
	// marks Ready with field-scoped patches.
	stop := controllerStop(t)
	simulateRestorePropagation(t, h, agentsCS, claimName, "sb-1", stop)

	res, err := w.Resume(context.Background(), WithTimeout(10*time.Second))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res.RestoredFromSnapshot {
		t.Fatalf("no snapshots seeded, want a fresh resume: %+v", res)
	}
	final, err := agentsCS.AgentsV1beta1().Sandboxes("default").Get(ctx, "sb-1", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get cr: %v", err)
	}
	if _, ok := final.Spec.PodTemplate.ObjectMeta.Annotations[restoreAnnotation]; ok {
		t.Fatal("stale restore annotation survived Resume")
	}
}

func TestRestore_SpecificSnapshot(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	// Propagation is immediate: the CR already carries the target annotation.
	cr.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{restoreAnnotation: "snap-a"}
	sb, agentsCS, dyn, coreCS, h := newOpenedSandbox(t, cr)
	suspendCR(t, agentsCS)
	if err := dyn.Tracker().Add(newPodSnapshot("snap-a", "hash-1", true, time.Now())); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	seedRestoredPod(t, coreCS, "sb-1", "snap-a")
	w := newSandbox(sb, h, "default", logr.Discard())

	stop := controllerStop(t)
	simulateController(agentsCS, func(cr *sandboxv1beta1.Sandbox) {
		upsertCondition(cr, readyCond())
	}, stop)

	res, err := w.Restore(context.Background(), "snap-a", WithTimeout(10*time.Second))
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !res.RestoredFromSnapshot || res.SnapshotUID != "snap-a" {
		t.Fatalf("result = %+v, want restored from snap-a", res)
	}
}

func TestSnapshotResumeAndRestore_WatchForbidden(t *testing.T) {
	const target = "snapshot"
	ready := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	ready.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	ready.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{restoreAnnotation: target}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: ready.Name, Namespace: ready.Namespace, UID: "new-pod",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ready, sandboxGVR.GroupVersion().WithKind("Sandbox"))},
		Annotations:     map[string]string{restoreAnnotation: target},
	}}
	old, deleting, foreign := pod.DeepCopy(), pod.DeepCopy(), pod.DeepCopy()
	old.UID = "old"
	now := metav1.Now()
	deleting.UID, deleting.DeletionTimestamp = "deleting", &now
	foreign.UID, foreign.OwnerReferences[0].UID = "foreign", "replacement-sandbox"
	// A metadata update can put the target on a Pod that started without it.
	other := old.DeepCopy()
	other.Annotations[restoreAnnotation] = "snap-b"
	forbidden := k8serrors.NewForbidden(sandboxGVR.GroupResource(), "", errors.New("watch denied"))
	unavailable := k8serrors.NewServiceUnavailable("retry")

	for _, tc := range []struct {
		name         string
		restore      bool
		noSnapshot   bool
		before       []*corev1.Pod
		preReadErr   error
		watchCtxErr  error
		newerTarget  string
		replaceClaim bool
		getErr       error
		cancel       bool
		timeout      time.Duration
		wantPin      string
	}{
		{name: "Resume"},
		{name: "Restore", restore: true},
		{name: "NoReadySnapshot", noSnapshot: true},
		{name: "OldPod", restore: true, before: []*corev1.Pod{old}},
		{name: "UnknownOldPod", before: []*corev1.Pod{old}, preReadErr: unavailable},
		{name: "DeletingPod", before: []*corev1.Pod{deleting}},
		{name: "ForeignOwner", before: []*corev1.Pod{foreign}},
		{name: "UpdatedPod", before: []*corev1.Pod{other, old}},
		{name: "CanceledDuringWatch", watchCtxErr: context.Canceled, wantPin: target},
		{name: "DeadlineDuringWatch", watchCtxErr: sandbox.ErrTimeout, wantPin: target},
		{name: "SupersededRestore", restore: true, newerTarget: "snap-b", wantPin: "snap-b"},
		{name: "ReplacedClaim", restore: true, replaceClaim: true, wantPin: target},
		{name: "NoPodPermission", getErr: k8serrors.NewForbidden(corev1.Resource("pods"), ready.Name, errors.New("get denied")), wantPin: target},
		{name: "PersistentFailure", restore: true, before: []*corev1.Pod{old}, getErr: unavailable, wantPin: target},
		{name: "UnknownPodOnReconnect", before: []*corev1.Pod{old}, preReadErr: unavailable, getErr: unavailable, wantPin: target},
		{name: "NewTargetOnReconnect", getErr: unavailable, newerTarget: "snap-b", wantPin: target},
		{name: "NewClaimOnReconnect", getErr: unavailable, replaceClaim: true, wantPin: target},
		{name: "Canceled", cancel: true, wantPin: target},
		{name: "Deadline", timeout: 750 * time.Millisecond, wantPin: target},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr := ready.DeepCopy()
			if tc.noSnapshot {
				cr.Spec.PodTemplate.ObjectMeta.Annotations = nil
			}
			sb, agentsCS, extCS, dyn, coreCS, h := newOpenedSandboxExt(t, cr)
			w := newSandbox(sb, h, cr.Namespace, logr.Discard())
			ctx := context.Background()

			cr.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
			cr.Status.Conditions = []metav1.Condition{suspendedCond()}
			if len(tc.before) > 0 && tc.before[0] == old {
				cr.Status.Conditions[0].ObservedGeneration--
			}
			sandboxes := h.AgentsClient.Sandboxes(cr.Namespace)
			if _, err := sandboxes.Update(ctx, cr, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			require.NoError(t, dyn.Tracker().Add(newPodSnapshot(target, "hash-1", !tc.noSnapshot, time.Now())))
			claims := h.ExtensionsClient.SandboxClaims(cr.Namespace)
			changeClaim := func(t *testing.T, claim *extv1beta1.SandboxClaim) {
				t.Helper()
				if tc.replaceClaim {
					require.NoError(t, claims.Delete(ctx, claim.Name, metav1.DeleteOptions{}))
					claim.UID, claim.ResourceVersion = "replacement-claim", ""
					require.NoError(t, extCS.Tracker().Add(claim))
				}
				if tc.newerTarget != "" {
					claim.Spec.AdditionalPodMetadata.Annotations[restoreAnnotation] = tc.newerTarget
					_, err := claims.Update(ctx, claim, metav1.UpdateOptions{})
					require.NoError(t, err)
				}
			}
			attempt, created := 0, false
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				agentsCS.PrependWatchReactor("sandboxes", func(ktesting.Action) (bool, watch.Interface, error) {
					switch tc.watchCtxErr {
					case context.Canceled:
						cancel()
					case sandbox.ErrTimeout:
						<-ctx.Done()
					}
					return true, nil, forbidden
				})
				coreCS.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
					current, err := sandboxes.Get(ctx, cr.Name, metav1.GetOptions{})
					require.NoError(t, err)
					if current.Spec.OperatingMode != sandboxv1beta1.SandboxOperatingModeRunning {
						return true, old, tc.preReadErr
					}
					attempt++
					switch {
					case tc.cancel && attempt == 1:
						cancel()
						return true, nil, ctx.Err()
					case tc.getErr != nil && (attempt == 1 || k8serrors.IsServiceUnavailable(tc.getErr)):
						return true, nil, tc.getErr
					case attempt <= len(tc.before):
						return true, tc.before[attempt-1], nil
					case attempt == 1:
						return true, nil, k8serrors.NewNotFound(corev1.Resource("pods"), cr.Name)
					case attempt == 2:
						return true, nil, unavailable
					}
					claim, err := claims.Get(ctx, w.ClaimName(), metav1.GetOptions{})
					require.NoError(t, err)
					require.Equal(t, target, claim.Spec.AdditionalPodMetadata.Annotations[restoreAnnotation])
					created = true
					changeClaim(t, claim)
					return true, pod, nil
				})
				start := time.Now()
				var err error
				if tc.restore {
					_, err = w.Restore(ctx, target)
				} else {
					_, err = w.Resume(ctx, WithTimeout(tc.timeout))
				}
				if tc.watchCtxErr != nil {
					require.ErrorIs(t, err, tc.watchCtxErr)
					require.False(t, k8serrors.IsForbidden(err))
					return
				}
				require.ErrorIs(t, err, forbidden)
				require.True(t, k8serrors.IsForbidden(err))
				require.NotErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				require.LessOrEqual(t, time.Since(start), 5*time.Second)
			})
			claim, err := claims.Get(ctx, w.ClaimName(), metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, tc.wantPin, claim.Spec.AdditionalPodMetadata.Annotations[restoreAnnotation], "restore pin after first call")
			if tc.noSnapshot {
				require.Zero(t, attempt, "an unpinned resume must not poll the Pod")
				return
			}
			if tc.watchCtxErr == nil {
				require.Positive(t, attempt, "expected Pod polling after requesting Running")
			}
			if tc.wantPin == "" {
				require.True(t, created, "cleared the target before Pod creation")
			}
			if tc.getErr == nil {
				return
			}

			// The Pod becomes readable only after the first call returned.
			_, err = sandboxes.UpdateStatus(ctx, ready.DeepCopy(), metav1.UpdateOptions{})
			require.NoError(t, err)
			reconnect := func(current *corev1.Pod, restoredFrom, want string) {
				t.Helper()
				restored := current.DeepCopy()
				restored.Status.Conditions = []corev1.PodCondition{{
					Type: "PodRestored", Status: corev1.ConditionTrue, Message: "restored from snapshot " + restoredFrom,
				}}
				coreCS.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, restored, nil
				})
				_, err := w.Resume(ctx)
				require.NoError(t, err)
				claim, err := claims.Get(ctx, w.ClaimName(), metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, want, claim.Spec.AdditionalPodMetadata.Annotations[restoreAnnotation], "restore pin after reconnect")
			}
			if len(tc.before) > 0 {
				reconnect(old, target, target)
			}
			reconnect(pod, target+"-2", target)
			reconnect(foreign, target, target)
			reconnect(deleting, target, target)
			changeClaim(t, claim)
			want := tc.newerTarget
			if tc.replaceClaim {
				want = target
			}
			reconnect(pod, target, want)
		})
	}
}

func TestRestore_UnknownSnapshot(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, agentsCS, _, _, h := newOpenedSandbox(t, cr)
	suspendCR(t, agentsCS)
	w := newSandbox(sb, h, "default", logr.Discard())
	_, err := w.Restore(context.Background(), "nope", WithTimeout(5*time.Second))
	if !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("err = %v, want ErrSnapshotNotFound", err)
	}
}

func TestClose_CleansTriggers(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, _, dyn, _, h := newOpenedSandbox(t, cr)
	completeTriggerOnCreate(dyn, "uid-1")
	w := newSandbox(sb, h, "default", logr.Discard())
	if _, err := w.engine.Create(context.Background(), "t1", WithTimeout(5*time.Second)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(w.engine.triggers) != 0 {
		t.Fatalf("triggers not cleaned: %v", w.engine.triggers)
	}
}

func TestRestore_RunningSandbox(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, _, dyn, _, h := newOpenedSandbox(t, cr)
	if err := dyn.Tracker().Add(newPodSnapshot("snap-a", "hash-1", true, time.Now())); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	w := newSandbox(sb, h, "default", logr.Discard())
	_, err := w.Restore(context.Background(), "snap-a", WithTimeout(5*time.Second))
	if !errors.Is(err, ErrNotSuspended) {
		t.Fatalf("err = %v, want ErrNotSuspended", err)
	}
}

func TestOpen_RebindsEngineToNewSandbox(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, agentsCS, extCS, _, _, h := newOpenedSandboxExt(t, cr)
	w := newSandbox(sb, h, "default", logr.Discard())
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// A second Open creates a new claim that resolves to a different sandbox.
	cr2 := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr2.Name, cr2.UID = "sb-2", "uid-sb-2"
	cr2.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-2"
	seedSandbox(t, agentsCS, cr2)
	extCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		claim := action.(ktesting.CreateAction).GetObject().(*extv1beta1.SandboxClaim)
		if claim.Name == "" {
			claim.Name = "claim-test-rebind"
		}
		claim.UID = types.UID("uid-claim-rebind")
		claim.Status.SandboxStatus.Name = "sb-2"
		if err := extCS.Tracker().Add(claim); err != nil {
			return true, nil, err
		}
		return true, claim, nil // stop the chain: the harness reactor would re-stamp sb-1
	})

	if err := w.Open(context.Background()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := w.Snapshots().sandboxName; got != "sb-2" {
		t.Fatalf("engine still targets %q, want sb-2", got)
	}
}

func TestRestore_NotReadySnapshotWaits(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, agentsCS, dyn, _, h := newOpenedSandbox(t, cr)
	suspendCR(t, agentsCS)
	if err := dyn.Tracker().Add(newPodSnapshot("snap-a", "hash-1", false, time.Now())); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	w := newSandbox(sb, h, "default", logr.Discard())
	_, err := w.Restore(context.Background(), "snap-a", WithTimeout(300*time.Millisecond))
	if !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("err = %v, want sandbox.ErrTimeout while snapshot is NotReady", err)
	}
	for _, a := range h.ExtensionsClient.(*fakeexttyped.FakeExtensionsV1beta1).Actions() {
		if a.GetVerb() == "patch" {
			t.Fatal("NotReady snapshot must not be pinned on the claim")
		}
	}
}

func TestRestore_RejectsConcurrentLifecycle(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, _, _, _, h := newOpenedSandbox(t, cr)
	w := newSandbox(sb, h, "default", logr.Discard())
	w.lifecycleMu.Lock()
	_, err := w.Restore(context.Background(), "snap-a", WithTimeout(time.Second))
	w.lifecycleMu.Unlock()
	if !errors.Is(err, ErrLifecycleBusy) {
		t.Fatalf("err = %v, want ErrLifecycleBusy", err)
	}
}

func TestResume_RejectsConcurrentLifecycle(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, _, _, _, h := newOpenedSandbox(t, cr)
	w := newSandbox(sb, h, "default", logr.Discard())
	w.lifecycleMu.Lock()
	_, err := w.Resume(context.Background(), WithTimeout(time.Second))
	w.lifecycleMu.Unlock()
	if !errors.Is(err, ErrLifecycleBusy) {
		t.Fatalf("err = %v, want ErrLifecycleBusy", err)
	}
}

func TestSuspend_RejectsConcurrentLifecycle(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, _, _, _, h := newOpenedSandbox(t, cr)
	w := newSandbox(sb, h, "default", logr.Discard())
	w.lifecycleMu.Lock()
	err := w.Suspend(context.Background(), WithSuspendTimeout(time.Second))
	w.lifecycleMu.Unlock()
	if !errors.Is(err, ErrLifecycleBusy) {
		t.Fatalf("err = %v, want ErrLifecycleBusy", err)
	}
}

func TestOpen_ReregistersWrapperAfterRebind(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	_, agentsCS, extCS, dyn, _, h := newOpenedSandboxExt(t, cr)
	h.RestConfig = discoveryServer(t, 200, podSnapshotResources)
	c, err := NewClient(context.Background(), sandbox.Options{
		Namespace: "default", WarmPoolName: "pool-test",
		APIURL: "http://localhost:9999", SandboxReadyTimeout: 5 * time.Second,
		Quiet: true, K8sHelper: h,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	w, err := c.CreateSandbox(context.Background(), "pool-test", "default")
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// A second Open creates a new claim that resolves to a different sandbox.
	cr2 := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr2.Name, cr2.UID = "sb-2", "uid-sb-2"
	cr2.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-2"
	seedSandbox(t, agentsCS, cr2)
	extCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		claim := action.(ktesting.CreateAction).GetObject().(*extv1beta1.SandboxClaim)
		if claim.Name == "" {
			claim.Name = "claim-test-rebind"
		}
		claim.UID = types.UID("uid-claim-rebind")
		claim.Status.SandboxStatus.Name = "sb-2"
		if err := extCS.Tracker().Add(claim); err != nil {
			return true, nil, err
		}
		return true, claim, nil // stop the chain: the harness reactor would re-stamp sb-1
	})
	if err := w.Open(context.Background()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	key := wrapperKey{namespace: "default", claim: "claim-test-rebind"}
	c.mu.Lock()
	registered := c.wrappers[key] == w
	c.mu.Unlock()
	if !registered {
		t.Fatal("reopened wrapper must be registered under the new claim identity")
	}

	// DeleteAll must clean up triggers recorded after the rebind.
	completeTriggerOnCreate(dyn, "uid-2")
	if _, err := w.Snapshots().Create(context.Background(), "t", WithTimeout(5*time.Second)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	c.DeleteAll(context.Background())
	list, err := dyn.Resource(manualTriggerGVR).Namespace("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list triggers: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("DeleteAll leaked %d triggers after rebind", len(list.Items))
	}
}

func TestClose_CancelsAndDrainsInflightCreate(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	sb, _, dyn, _, h := newOpenedSandbox(t, cr)
	w := newSandbox(sb, h, "default", logr.Discard())

	// The trigger never completes, so Create stays in flight until Close
	// cancels it.
	createErr := make(chan error, 1)
	go func() {
		_, err := w.Snapshots().Create(context.Background(), "t", WithTimeout(30*time.Second))
		createErr <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w.engine.mu.Lock()
		n := len(w.engine.triggers)
		w.engine.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Create never recorded a trigger")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-createErr:
		if err == nil {
			t.Fatal("in-flight Create must fail after Close cancels it")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not drain the in-flight Create")
	}
	list, err := dyn.Resource(manualTriggerGVR).Namespace("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list triggers: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("Close leaked %d triggers from the drained Create", len(list.Items))
	}
	if _, err := w.Snapshots().Create(context.Background(), "t2"); err == nil {
		t.Fatal("Create after Close must be rejected")
	}
}
