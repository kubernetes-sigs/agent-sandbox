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
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	fakecore "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
	fakeagents "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
	fakeextensions "sigs.k8s.io/agent-sandbox/clients/k8s/extensions/clientset/versioned/fake"
	extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

// seedGeneration: the fake clientset does not bump generation on patch, so
// seeded CRs and controller-simulated conditions share this value.
const seedGeneration = int64(3)

// sandboxGVR: the fake tracker guesses "sandboxs" for this kind, so seed
// Sandbox CRs under the real GVR explicitly.
var sandboxGVR = schema.GroupVersionResource{
	Group: "agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxes",
}

func seedSandbox(t *testing.T, cs *fakeagents.Clientset, cr *sandboxv1beta1.Sandbox) {
	t.Helper()
	if err := cs.Tracker().Create(sandboxGVR, cr, cr.Namespace); err != nil {
		t.Fatalf("seed sandbox CR: %v", err)
	}
}

func newCR(mode sandboxv1beta1.SandboxOperatingMode, conditions ...metav1.Condition) *sandboxv1beta1.Sandbox {
	return &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name: "sb-1", Namespace: "default",
			Generation: seedGeneration, UID: types.UID("uid-sb-1"),
		},
		Spec:   sandboxv1beta1.SandboxSpec{OperatingMode: mode},
		Status: sandboxv1beta1.SandboxStatus{Conditions: conditions},
	}
}

func readyCond() metav1.Condition {
	return metav1.Condition{
		Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionTrue,
		Reason: "Ready", ObservedGeneration: seedGeneration,
	}
}

func suspendedCond() metav1.Condition {
	return metav1.Condition{
		Type: string(sandboxv1beta1.SandboxConditionSuspended), Status: metav1.ConditionTrue,
		Reason: sandboxv1beta1.SandboxReasonSuspendedPodTerminated, ObservedGeneration: seedGeneration,
	}
}

func newFakeDynamic(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			podSnapshotGVR:   "PodSnapshotList",
			manualTriggerGVR: "PodSnapshotManualTriggerList",
		},
		objects...)
}

// completeTriggerOnCreate makes the fake store every created trigger with a
// completed Triggered condition, so Create's first List observes completion
// deterministically (no watch-event race).
func completeTriggerOnCreate(dyn *dynamicfake.FakeDynamicClient, uid string) {
	dyn.PrependReactor("create", "podsnapshotmanualtriggers", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		_ = unstructured.SetNestedSlice(obj.Object, []any{map[string]any{
			"type": "Triggered", "status": "True", "reason": "Complete",
			"lastTransitionTime": "2026-12-08T00:00:00Z",
		}}, "status", "conditions")
		_ = unstructured.SetNestedField(obj.Object, uid, "status", "snapshotCreated", "name")
		if err := dyn.Tracker().Add(obj); err != nil {
			return true, nil, err
		}
		// Create waits for the PodSnapshot's Ready condition after the
		// trigger completes, so seed the finished snapshot too.
		if err := dyn.Tracker().Add(newPodSnapshot(uid, "hash-1", true, time.Now())); err != nil {
			return true, nil, err
		}
		return true, obj, nil
	})
}

func failTriggerOnCreate(dyn *dynamicfake.FakeDynamicClient, message string) {
	dyn.PrependReactor("create", "podsnapshotmanualtriggers", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		_ = unstructured.SetNestedSlice(obj.Object, []any{map[string]any{
			"type": "Triggered", "status": "False", "reason": "Failed", "message": message,
		}}, "status", "conditions")
		if err := dyn.Tracker().Add(obj); err != nil {
			return true, nil, err
		}
		return true, obj, nil
	})
}

func newPodSnapshot(name, hash string, ready bool, created time.Time) *unstructured.Unstructured {
	status := "False"
	if ready {
		status = "True"
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "podsnapshot.gke.io/v1",
		"kind":       "PodSnapshot",
		"metadata": map[string]any{
			"name": name, "namespace": "default",
			"creationTimestamp": created.UTC().Format(time.RFC3339),
			"labels":            map[string]any{"agents.x-k8s.io/sandbox-name-hash": hash},
			"annotations":       map[string]any{originPodAnnotation: "pod-" + name},
		},
		"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": status}},
		},
	}}
	return obj
}

// newTestEngine builds an Engine over the given helper for namespace
// "default" and sandbox "sb-1".
func newTestEngine(k8s *sandbox.K8sHelper) *Engine {
	return newEngine(k8s, "default", "sb-1", logr.Discard())
}

// newOpenedSandbox drives the real public Open path against fakes: the
// claim-create reactor stamps the resolved sandbox name, the seeded CR is
// Ready, and the DirectStrategy (APIURL) connects without network.
func newOpenedSandbox(t *testing.T, cr *sandboxv1beta1.Sandbox) (*sandbox.Sandbox, *fakeagents.Clientset, *dynamicfake.FakeDynamicClient, *fakecore.Clientset, *sandbox.K8sHelper) {
	sb, agentsCS, _, dyn, coreCS, h := newOpenedSandboxExt(t, cr)
	return sb, agentsCS, dyn, coreCS, h
}

// newOpenedSandboxExt also returns the extensions fake for tests that need
// to register claim reactors after the harness's own.
func newOpenedSandboxExt(t *testing.T, cr *sandboxv1beta1.Sandbox) (*sandbox.Sandbox, *fakeagents.Clientset, *fakeextensions.Clientset, *dynamicfake.FakeDynamicClient, *fakecore.Clientset, *sandbox.K8sHelper) {
	t.Helper()
	agentsCS := fakeagents.NewSimpleClientset()
	seedSandbox(t, agentsCS, cr)
	extCS := fakeextensions.NewSimpleClientset()
	// The reactor runs under the fake's lock, so it cannot call
	// extCS.Actions() (deadlock); a closure counter names claims uniquely.
	claimSeq := 0
	extCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		claim := action.(ktesting.CreateAction).GetObject().(*extv1beta1.SandboxClaim)
		if claim.Name == "" {
			claim.Name = fmt.Sprintf("claim-test-%d", claimSeq)
			claimSeq++
		}
		claim.UID = types.UID("uid-claim-test")
		claim.Status.SandboxStatus.Name = cr.Name
		return false, nil, nil // fall through: default reactor stores the mutated claim
	})
	dyn := newFakeDynamic()
	coreCS := fakecore.NewSimpleClientset()
	h := &sandbox.K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extCS.ExtensionsV1beta1(),
		DynamicClient:    dyn,
		CoreClient:       coreCS.CoreV1(),
		RestConfig:       &rest.Config{},
		Log:              logr.Discard(),
	}
	opts := sandbox.Options{
		Namespace:           cr.Namespace,
		WarmPoolName:        "pool-test",
		APIURL:              "http://localhost:9999",
		SandboxReadyTimeout: 5 * time.Second,
		Quiet:               true,
		K8sHelper:           h,
	}
	sb, err := sandbox.New(context.Background(), opts)
	if err != nil {
		t.Fatalf("sandbox.New: %v", err)
	}
	if err := sb.Open(context.Background()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = sb.Disconnect(context.Background()) })
	return sb, agentsCS, extCS, dyn, coreCS, h
}

// simulateController repeatedly applies mutate until stop closes, standing
// in for the controller observing a patch. It patches status only, so it
// never reverts spec.operatingMode the core SDK patched meanwhile.
func simulateController(cs *fakeagents.Clientset, mutate func(*sandboxv1beta1.Sandbox), stop <-chan struct{}) {
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				ctx := context.Background()
				cr, err := cs.AgentsV1beta1().Sandboxes("default").Get(ctx, "sb-1", metav1.GetOptions{})
				if err != nil {
					return
				}
				mutate(cr)
				patch, err := json.Marshal(map[string]any{"status": cr.Status})
				if err != nil {
					return
				}
				_, _ = cs.AgentsV1beta1().Sandboxes("default").Patch(ctx, "sb-1", types.MergePatchType, patch, metav1.PatchOptions{})
			}
		}
	}()
}

func controllerStop(t *testing.T) chan struct{} {
	t.Helper()
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	return stop
}

func upsertCondition(cr *sandboxv1beta1.Sandbox, cond metav1.Condition) {
	for i := range cr.Status.Conditions {
		if cr.Status.Conditions[i].Type == cond.Type {
			cr.Status.Conditions[i] = cond
			return
		}
	}
	cr.Status.Conditions = append(cr.Status.Conditions, cond)
}

// simulateRestorePropagation stands in for the claim and sandbox controllers:
// it mirrors the claim's restore annotation onto the Sandbox podTemplate and
// marks the sandbox Ready. It patches only those fields, so it never reverts
// spec.operatingMode the core SDK patched meanwhile.
func simulateRestorePropagation(t *testing.T, h *sandbox.K8sHelper, agentsCS *fakeagents.Clientset, claimName, sandboxName string, stop <-chan struct{}) {
	t.Helper()
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				ctx := context.Background()
				claim, err := h.ExtensionsClient.SandboxClaims("default").Get(ctx, claimName, metav1.GetOptions{})
				if err != nil {
					return
				}
				var value any
				if want := claim.Spec.AdditionalPodMetadata.Annotations[restoreAnnotation]; want != "" {
					value = want
				}
				cr, err := agentsCS.AgentsV1beta1().Sandboxes("default").Get(ctx, sandboxName, metav1.GetOptions{})
				if err != nil {
					return
				}
				upsertCondition(cr, readyCond())
				patch, err := json.Marshal(map[string]any{
					"status": cr.Status,
					"spec": map[string]any{"podTemplate": map[string]any{"metadata": map[string]any{
						"annotations": map[string]any{restoreAnnotation: value},
					}}},
				})
				if err != nil {
					return
				}
				_, _ = agentsCS.AgentsV1beta1().Sandboxes("default").Patch(ctx, sandboxName, types.MergePatchType, patch, metav1.PatchOptions{})
			}
		}
	}()
}
