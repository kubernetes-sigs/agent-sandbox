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

package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/test/e2e/framework"
	"sigs.k8s.io/agent-sandbox/test/e2e/framework/predicates"
)

func TestSandboxManagedByImmutable(t *testing.T) {
	managedBy := "kueue.x-k8s.io/multikueue"
	other := "other.io/foo"
	pausePod := sandboxv1beta1.PodTemplate{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "pause", Image: "registry.k8s.io/pause:3.10"}}}}

	cases := []struct {
		name    string
		initial *string
		mutate  func(*string) *string
	}{
		{"set→modified-set", &managedBy, func(*string) *string { return &other }},
		{"unset→set", nil, func(*string) *string { return &managedBy }},
		{"set→unset", &managedBy, func(*string) *string { return nil }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tc := framework.NewTestContext(t)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("sandbox-managedby-immutable-%d", time.Now().UnixNano())}}
			require.NoError(t, tc.CreateWithCleanup(t.Context(), ns))

			sb := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "managedby-immutable", Namespace: ns.Name},
				Spec: sandboxv1beta1.SandboxSpec{
					SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: pausePod},
					ManagedBy:        c.initial,
				},
			}
			require.NoError(t, tc.CreateWithCleanup(t.Context(), sb))

			err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				latest := &sandboxv1beta1.Sandbox{}
				if err := tc.Get(t.Context(), types.NamespacedName{Name: sb.Name, Namespace: ns.Name}, latest); err != nil {
					return err
				}
				latest.Spec.ManagedBy = c.mutate(latest.Spec.ManagedBy)
				return tc.Update(t.Context(), latest)
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), "managedBy is immutable")
		})
	}
}

func TestSandboxManagedByValidation(t *testing.T) {
	pausePod := sandboxv1beta1.PodTemplate{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "pause", Image: "registry.k8s.io/pause:3.10"}}}}

	cases := []struct {
		name      string
		managedBy *string
		wantErr   string
	}{
		{"domain-prefixed path", new("kueue.x-k8s.io/multikueue"), ""},
		{"reserved controller value", new(sandboxv1beta1.SandboxControllerName), ""},
		{"no path", new("multikueue"), "spec.managedBy in body should match"},
		{"empty string", new(""), "spec.managedBy in body should match"},
		{"invalid subdomain", new("kueue.x_k8s.io/multikueue"), "spec.managedBy in body should match"},
		{"uppercase domain", new("Kueue.x-k8s.io/multikueue"), "spec.managedBy in body should match"},
		{"too long", new("kueue.x-k8s.io/" + strings.Repeat("m", 48)), "spec.managedBy in body should be at most 63 chars long"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tc := framework.NewTestContext(t)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("sandbox-managedby-valid-%d", time.Now().UnixNano())}}
			require.NoError(t, tc.CreateWithCleanup(t.Context(), ns))

			sb := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "managedby-validation", Namespace: ns.Name},
				Spec: sandboxv1beta1.SandboxSpec{
					SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: pausePod},
					ManagedBy:        c.managedBy,
				},
			}
			err := tc.CreateWithCleanup(t.Context(), sb)
			if c.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, c.wantErr)
			}
		})
	}
}

func TestSandboxManagedByOtherControllerIsIgnored(t *testing.T) {
	tc := framework.NewTestContext(t)

	ns := &corev1.Namespace{}
	ns.Name = fmt.Sprintf("sandbox-managedby-ns-%d", time.Now().UnixNano())
	require.NoError(t, tc.CreateWithCleanup(t.Context(), ns))

	// Kueue's MultiKueue dispatches a Sandbox with spec.managedBy set to a worker
	// cluster and copies the status back, so the Sandbox controller on this
	// cluster must not touch the Sandbox at all.
	managedBy := "kueue.x-k8s.io/multikueue"
	foreign := simpleSandbox(ns.Name)
	foreign.Spec.ManagedBy = &managedBy
	require.NoError(t, tc.CreateWithCleanup(t.Context(), foreign))

	// A plain Sandbox in the same namespace proves the controller is up and has
	// reconciled before the ignore assertions below are made.
	control := simpleSandbox(ns.Name)
	control.Name = "control-sandbox"
	require.NoError(t, tc.CreateWithCleanup(t.Context(), control))
	tc.MustWaitForObject(control, predicates.SandboxHasStatus(sandboxv1beta1.SandboxStatus{
		Service:       "control-sandbox",
		ServiceFQDN:   fmt.Sprintf("control-sandbox.%s.svc.cluster.local", ns.Name),
		LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + NameHash(control.Name) + "," + sandboxv1beta1.SandboxUIDLabel + "=" + string(control.UID),
		Conditions: []metav1.Condition{
			{
				Type:               string(sandboxv1beta1.SandboxConditionSuspended),
				Status:             metav1.ConditionFalse,
				ObservedGeneration: 1,
				Reason:             sandboxv1beta1.SandboxReasonNotSuspended,
				Message:            "Sandbox is not suspended",
			},
			{
				Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
				Status:             metav1.ConditionTrue,
				ObservedGeneration: 1,
				Reason:             sandboxv1beta1.SandboxReasonPodScheduled,
			},
			{
				Type:               string(sandboxv1beta1.SandboxConditionReady),
				Status:             metav1.ConditionTrue,
				ObservedGeneration: 1,
				Reason:             sandboxv1beta1.SandboxReasonDependenciesReady,
				Message:            "Pod is Ready; Service Exists",
			},
		},
	}))

	pod := &corev1.Pod{}
	pod.Name = foreign.Name
	pod.Namespace = ns.Name
	require.NoError(t, tc.WaitForObjectNotFound(t.Context(), pod))
	service := &corev1.Service{}
	service.Name = foreign.Name
	service.Namespace = ns.Name
	require.NoError(t, tc.WaitForObjectNotFound(t.Context(), service))

	live := &sandboxv1beta1.Sandbox{}
	require.NoError(t, tc.Get(t.Context(), types.NamespacedName{Name: foreign.Name, Namespace: ns.Name}, live))
	require.Empty(t, live.Status.Conditions, "the controller must not write status for a Sandbox managed by another controller")
	require.Empty(t, live.Status.Service)
	require.Empty(t, live.Status.LabelSelector)
}
