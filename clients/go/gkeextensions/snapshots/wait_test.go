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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakecore "k8s.io/client-go/kubernetes/fake"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
	fakeagents "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
	fakeextensions "sigs.k8s.io/agent-sandbox/clients/k8s/extensions/clientset/versioned/fake"
	extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

func TestPatchRestoreAnnotation(t *testing.T) {
	ext := fakeextensions.NewSimpleClientset(&extv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-1", Namespace: "default"},
	})
	ctx := context.Background()
	if _, err := patchRestoreAnnotation(ctx, ext.ExtensionsV1beta1(), "default", "claim-1", "snap-a"); err != nil {
		t.Fatalf("set: %v", err)
	}
	claim, _ := ext.ExtensionsV1beta1().SandboxClaims("default").Get(ctx, "claim-1", metav1.GetOptions{})
	if claim.Spec.AdditionalPodMetadata.Annotations[restoreAnnotation] != "snap-a" {
		t.Fatalf("annotation not set: %v", claim.Spec.AdditionalPodMetadata.Annotations)
	}
	if _, err := patchRestoreAnnotation(ctx, ext.ExtensionsV1beta1(), "default", "claim-1", ""); err != nil {
		t.Fatalf("clear: %v", err)
	}
	claim, _ = ext.ExtensionsV1beta1().SandboxClaims("default").Get(ctx, "claim-1", metav1.GetOptions{})
	if _, ok := claim.Spec.AdditionalPodMetadata.Annotations[restoreAnnotation]; ok {
		t.Fatal("annotation not removed by null patch")
	}
}

func TestWaitForRestoreAnnotation(t *testing.T) {
	old := propagationTimeout
	propagationTimeout = 500 * time.Millisecond
	t.Cleanup(func() { propagationTimeout = old })

	cs := fakeagents.NewSimpleClientset()
	cr := newCR(sandboxv1beta1.SandboxOperatingModeSuspended)
	seedSandbox(t, cs, cr)
	ctx := context.Background()

	// Absent already: waiting for absence succeeds immediately.
	if _, err := waitForRestoreAnnotation(ctx, cs.AgentsV1beta1(), "default", "sb-1", ""); err != nil {
		t.Fatalf("absence: %v", err)
	}
	// Waiting for a value that never lands times out.
	_, err := waitForRestoreAnnotation(ctx, cs.AgentsV1beta1(), "default", "sb-1", "snap-a")
	if !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("err = %v, want sandbox.ErrTimeout", err)
	}
	// Value present: succeeds.
	cr.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{restoreAnnotation: "snap-a"}
	if _, err := cs.AgentsV1beta1().Sandboxes("default").Update(ctx, cr, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := waitForRestoreAnnotation(ctx, cs.AgentsV1beta1(), "default", "sb-1", "snap-a"); err != nil {
		t.Fatalf("present: %v", err)
	}
}

func TestCheckPodRestored(t *testing.T) {
	pod := func(cond *corev1.PodCondition) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "sb-1", Namespace: "default"}}
		if cond != nil {
			p.Status.Conditions = []corev1.PodCondition{*cond}
		}
		return p
	}
	tests := []struct {
		name    string
		cond    *corev1.PodCondition
		wantErr bool
	}{
		{"restored from uid", &corev1.PodCondition{Type: "PodRestored", Status: corev1.ConditionTrue, Message: "restored from snap-a"}, false},
		{"wrong uid", &corev1.PodCondition{Type: "PodRestored", Status: corev1.ConditionTrue, Message: "restored from snap-b"}, true},
		{"not true", &corev1.PodCondition{Type: "PodRestored", Status: corev1.ConditionFalse, Reason: "Failed"}, true},
		{"fresh instance", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core := fakecore.NewSimpleClientset(pod(tt.cond))
			err := checkPodRestored(context.Background(), core.CoreV1(), "default", "sb-1", "snap-a")
			if tt.wantErr {
				if !errors.Is(err, ErrRestoreVerification) {
					t.Fatalf("err = %v, want ErrRestoreVerification", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
