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

package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/test/e2e/framework"
	"sigs.k8s.io/agent-sandbox/test/e2e/framework/predicates"
)

func TestSandboxVolumeClaimTemplates(t *testing.T) {
	tc := framework.NewTestContext(t)

	ns := &corev1.Namespace{}
	ns.Name = fmt.Sprintf("sandbox-vct-test-%d", time.Now().UnixNano())
	require.NoError(t, tc.CreateWithCleanup(t.Context(), ns))

	sandboxObj := &sandboxv1beta1.Sandbox{}
	sandboxObj.Name = "vct-sandbox"
	sandboxObj.Namespace = ns.Name
	sandboxObj.Spec.Service = new(true)
	sandboxObj.Spec.PodTemplate = sandboxv1beta1.PodTemplate{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "pause",
					Image: "registry.k8s.io/pause:3.10",
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "data",
							MountPath: "/data",
						},
					},
				},
			},
		},
	}
	sandboxObj.Spec.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{
		{
			EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{
				Name: "data",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
		},
	}
	require.NoError(t, tc.CreateWithCleanup(t.Context(), sandboxObj))

	nameHash := NameHash(sandboxObj.Name)

	// Wait for the sandbox to become ready
	p := []predicates.ObjectPredicate{
		predicates.SandboxHasStatus(sandboxv1beta1.SandboxStatus{
			Service:       "vct-sandbox",
			ServiceFQDN:   fmt.Sprintf("vct-sandbox.%s.svc.cluster.local", ns.Name),
			LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + NameHash(sandboxObj.Name) + "," + sandboxv1beta1.SandboxUIDLabel + "=" + string(sandboxObj.UID),
			Conditions: []metav1.Condition{
				{
					Type:               string(sandboxv1beta1.SandboxConditionDisruptionProtected),
					Status:             metav1.ConditionFalse,
					ObservedGeneration: 1,
					Reason:             sandboxv1beta1.SandboxReasonDisruptionProtectionNotRequested,
					Message:            "Disruption protection is not requested",
				},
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
					Type:               "Ready",
					Status:             metav1.ConditionTrue,
					ObservedGeneration: 1,
					Reason:             sandboxv1beta1.SandboxReasonDependenciesReady,
					Message:            "Pod is Ready; Service Exists",
				},
			},
		}),
	}
	require.NoError(t, tc.WaitForObject(t.Context(), sandboxObj, p...))

	// Verify the PVC was created with the expected name (template name + "-" + sandbox name)
	pvc := &corev1.PersistentVolumeClaim{}
	pvcName := "data-vct-sandbox"
	require.NoError(t, tc.Get(t.Context(), types.NamespacedName{Name: pvcName, Namespace: ns.Name}, pvc))

	// Verify PVC is owned by the sandbox
	require.Len(t, pvc.OwnerReferences, 1)
	require.Equal(t, "Sandbox", pvc.OwnerReferences[0].Kind)
	require.Equal(t, sandboxObj.Name, pvc.OwnerReferences[0].Name)
	require.Equal(t, sandboxObj.UID, pvc.OwnerReferences[0].UID)
	require.NotNil(t, pvc.OwnerReferences[0].Controller)
	require.True(t, *pvc.OwnerReferences[0].Controller)

	// Verify PVC has the sandbox label
	require.Equal(t, nameHash, pvc.Labels[sandboxv1beta1.SandboxNameHashLabel])

	// Verify the pod has a PVC volume mounted
	pod := &corev1.Pod{}
	pod.Name = "vct-sandbox"
	pod.Namespace = ns.Name
	tc.MustExist(pod)

	// Find the "data" volume in the pod spec and verify it references the PVC
	var found bool
	for _, vol := range pod.Spec.Volumes {
		if vol.Name == "data" {
			require.NotNil(t, vol.PersistentVolumeClaim, "expected data volume to be a PVC volume")
			require.Equal(t, pvcName, vol.PersistentVolumeClaim.ClaimName)
			found = true
			break
		}
	}
	require.True(t, found, "expected pod to have a 'data' volume backed by PVC")
}

func TestSandboxVolumeClaimTemplatesImmutable(t *testing.T) {
	vct := sandboxv1beta1.PersistentVolumeClaimTemplate{
		EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "data"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}
	pausePod := sandboxv1beta1.PodTemplate{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "pause", Image: "registry.k8s.io/pause:3.10"}}}}

	cases := []struct {
		name    string
		initial []sandboxv1beta1.PersistentVolumeClaimTemplate
		mutate  func([]sandboxv1beta1.PersistentVolumeClaimTemplate) []sandboxv1beta1.PersistentVolumeClaimTemplate
	}{
		{"set→modified-set", []sandboxv1beta1.PersistentVolumeClaimTemplate{vct}, func(v []sandboxv1beta1.PersistentVolumeClaimTemplate) []sandboxv1beta1.PersistentVolumeClaimTemplate {
			return append(v, vct)
		}},
		{"unset→set", nil, func(_ []sandboxv1beta1.PersistentVolumeClaimTemplate) []sandboxv1beta1.PersistentVolumeClaimTemplate {
			return []sandboxv1beta1.PersistentVolumeClaimTemplate{vct}
		}},
		{"set→unset", []sandboxv1beta1.PersistentVolumeClaimTemplate{vct}, func(_ []sandboxv1beta1.PersistentVolumeClaimTemplate) []sandboxv1beta1.PersistentVolumeClaimTemplate {
			return nil
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tc := framework.NewTestContext(t)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("sandbox-vct-immutable-%d", time.Now().UnixNano())}}
			require.NoError(t, tc.CreateWithCleanup(t.Context(), ns))

			sb := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "vct-immutable", Namespace: ns.Name},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					PodTemplate:          pausePod,
					VolumeClaimTemplates: c.initial,
				}},
			}
			require.NoError(t, tc.CreateWithCleanup(t.Context(), sb))

			err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				latest := &sandboxv1beta1.Sandbox{}
				if err := tc.Get(t.Context(), types.NamespacedName{Name: sb.Name, Namespace: ns.Name}, latest); err != nil {
					return err
				}
				latest.Spec.VolumeClaimTemplates = c.mutate(latest.Spec.VolumeClaimTemplates)
				return tc.Update(t.Context(), latest)
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), "volumeClaimTemplates is immutable")
		})
	}
}

func TestSandboxVolumeClaimTemplatesValidation(t *testing.T) {
	newVCT := func(name string) sandboxv1beta1.PersistentVolumeClaimTemplate {
		return sandboxv1beta1.PersistentVolumeClaimTemplate{
			EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: name},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
			},
		}
	}
	var tooMany []sandboxv1beta1.PersistentVolumeClaimTemplate
	for i := range 129 {
		tooMany = append(tooMany, newVCT(fmt.Sprintf("vol-%d", i)))
	}

	cases := []struct {
		name    string
		vcts    []sandboxv1beta1.PersistentVolumeClaimTemplate
		wantErr string
	}{
		{"empty name", []sandboxv1beta1.PersistentVolumeClaimTemplate{newVCT("")}, "metadata.name must not be empty"},
		{"duplicate names", []sandboxv1beta1.PersistentVolumeClaimTemplate{newVCT("data"), newVCT("data")}, "volumeClaimTemplates names must be unique"},
		{"name too long", []sandboxv1beta1.PersistentVolumeClaimTemplate{newVCT(strings.Repeat("a", 64))}, "may not be more than 63 bytes"},
		{"too many", tooMany, "must have at most 128 items"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tc := framework.NewTestContext(t)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("sandbox-vct-invalid-%d", time.Now().UnixNano())}}
			require.NoError(t, tc.CreateWithCleanup(t.Context(), ns))

			sb := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "vct-invalid", Namespace: ns.Name},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					PodTemplate:          sandboxv1beta1.PodTemplate{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "pause", Image: "registry.k8s.io/pause:3.10"}}}},
					VolumeClaimTemplates: c.vcts,
				}},
			}
			require.ErrorContains(t, tc.CreateWithCleanup(t.Context(), sb), c.wantErr)
		})
	}
}
