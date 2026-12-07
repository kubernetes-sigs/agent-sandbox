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
	"hash/fnv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/test/e2e/framework"
	"sigs.k8s.io/agent-sandbox/test/e2e/framework/predicates"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// NameHash generates an FNV-1a hash from a string and returns
// it as a fixed-length hexadecimal string.
func NameHash(objectName string) string {
	h := fnv.New32a()
	h.Write([]byte(objectName))
	hashValue := h.Sum32()

	// Convert the uint32 to a hexadecimal string.
	// This results in an 8-character string (e.g., "a5b3c2d1").
	const hex = "0123456789abcdef"
	var buf [8]byte
	buf[0] = hex[(hashValue>>28)&0xf]
	buf[1] = hex[(hashValue>>24)&0xf]
	buf[2] = hex[(hashValue>>20)&0xf]
	buf[3] = hex[(hashValue>>16)&0xf]
	buf[4] = hex[(hashValue>>12)&0xf]
	buf[5] = hex[(hashValue>>8)&0xf]
	buf[6] = hex[(hashValue>>4)&0xf]
	buf[7] = hex[hashValue&0xf]
	return string(buf[:])
}

func simpleSandbox(ns string) *sandboxv1beta1.Sandbox {
	sandboxObj := &sandboxv1beta1.Sandbox{}
	sandboxObj.Name = "my-sandbox"
	sandboxObj.Namespace = ns
	sandboxObj.Spec.Service = new(true)
	sandboxObj.Spec.PodTemplate = sandboxv1beta1.PodTemplate{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{ // Use a simple pause container as a basic test
					Name:  "pause",
					Image: "registry.k8s.io/pause:3.10",
				},
			},
		},
		ObjectMeta: sandboxv1beta1.PodMetadata{
			Annotations: map[string]string{"test-anno-key": "val-1"},
			Labels:      map[string]string{"test-label-key": "val-2"},
		},
	}
	return sandboxObj
}

func TestSimpleSandbox(t *testing.T) {
	tc := framework.NewTestContext(t)

	// Set up a namespace with unique name to avoid conflicts
	ns := &corev1.Namespace{}
	ns.Name = fmt.Sprintf("sandbox-basic-test-%d", time.Now().UnixNano())
	require.NoError(t, tc.CreateWithCleanup(t.Context(), ns))
	// Create a Sandbox Object
	sandboxObj := simpleSandbox(ns.Name)
	require.NoError(t, tc.CreateWithCleanup(t.Context(), sandboxObj))

	nameHash := NameHash(sandboxObj.Name)
	// Assert Sandbox object status reconciles as expected
	p := []predicates.ObjectPredicate{
		predicates.SandboxHasStatus(sandboxv1beta1.SandboxStatus{
			Service:       "my-sandbox",
			ServiceFQDN:   fmt.Sprintf("my-sandbox.%s.svc.cluster.local", ns.Name),
			LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + nameHash + "," + sandboxv1beta1.SandboxUIDLabel + "=" + string(sandboxObj.UID),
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
	// Assert Pod object exists with expected fields
	p = []predicates.ObjectPredicate{
		predicates.HasAnnotation("test-anno-key", "val-1"),
		predicates.HasLabel("test-label-key", "val-2"),
		predicates.HasLabel(sandboxv1beta1.SandboxUIDLabel, string(sandboxObj.UID)),
		predicates.HasOwnerReferences([]metav1.OwnerReference{
			{
				APIVersion:         "agents.x-k8s.io/v1beta1",
				BlockOwnerDeletion: new(true),
				Controller:         new(true),
				Kind:               "Sandbox",
				Name:               "my-sandbox",
				UID:                sandboxObj.UID,
			},
		}),
	}
	pod := &corev1.Pod{}
	pod.Name = "my-sandbox"
	pod.Namespace = ns.Name
	tc.MustMatchPredicates(pod, p...)
	// Assert Service object exists with expected fields
	p = []predicates.ObjectPredicate{
		predicates.HasOwnerReferences([]metav1.OwnerReference{
			{
				APIVersion:         "agents.x-k8s.io/v1beta1",
				BlockOwnerDeletion: new(true),
				Controller:         new(true),
				Kind:               "Sandbox",
				Name:               "my-sandbox",
				UID:                sandboxObj.UID,
			},
		}),
	}
	service := &corev1.Service{}
	service.Name = "my-sandbox"
	service.Namespace = ns.Name
	tc.MustMatchPredicates(service, p...)
	require.NoError(t, tc.Get(t.Context(), client.ObjectKeyFromObject(service), service))
	require.Equal(t, map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sandboxObj.UID)}, service.Spec.Selector)
	require.NoError(t, tc.Get(t.Context(), client.ObjectKeyFromObject(pod), pod))

	// Discovery labels alone must not add another Pod to the Service.
	other := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other-pod", Namespace: ns.Name,
			Labels: map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
		},
		Spec: *sandboxObj.Spec.PodTemplate.Spec.DeepCopy(),
	}
	require.NoError(t, tc.CreateWithCleanup(t.Context(), other))
	require.NoError(t, tc.WaitForObject(t.Context(), other, predicates.ReadyConditionIsTrue))
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		slices := &discoveryv1.EndpointSliceList{}
		require.NoError(collect, tc.List(t.Context(), slices, client.InNamespace(ns.Name),
			client.MatchingLabels{discoveryv1.LabelServiceName: service.Name}))
		endpoints := 0
		for _, slice := range slices.Items {
			for _, endpoint := range slice.Endpoints {
				endpoints++
				require.NotNil(collect, endpoint.TargetRef)
				assert.Equal(collect, pod.UID, endpoint.TargetRef.UID)
				require.NotNil(collect, endpoint.Conditions.Ready)
				assert.True(collect, *endpoint.Conditions.Ready)
			}
		}
		assert.NotZero(collect, endpoints)
	}, time.Minute, time.Second)
}

func TestSandboxServiceNameValidation(t *testing.T) {
	tc := framework.NewTestContext(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("sandbox-name-validation-%d", time.Now().UnixNano())}}
	require.NoError(t, tc.CreateWithCleanup(t.Context(), ns))

	newSandbox := func(name string, service *bool) *sandboxv1beta1.Sandbox {
		return &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
			Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				Service: service,
				PodTemplate: sandboxv1beta1.PodTemplate{Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name:  "pause",
					Image: "registry.k8s.io/pause:3.10",
				}}}},
			}},
		}
	}

	t.Run("63 characters with service succeeds", func(t *testing.T) {
		err := tc.CreateWithCleanup(t.Context(), newSandbox(strings.Repeat("a", 63), new(true)))
		require.NoError(t, err)
	})

	t.Run("64 characters with service is rejected", func(t *testing.T) {
		err := tc.CreateWithCleanup(t.Context(), newSandbox(strings.Repeat("b", 64), new(true)))
		require.ErrorContains(t, err, "metadata.name must not exceed 63 characters when spec.service is true")
	})

	t.Run("64 characters without service succeeds but enabling service is rejected", func(t *testing.T) {
		sandbox := newSandbox(strings.Repeat("c", 64), new(false))
		require.NoError(t, tc.CreateWithCleanup(t.Context(), sandbox))

		sandbox.Spec.Service = new(true)
		err := tc.Update(t.Context(), sandbox)
		require.ErrorContains(t, err, "metadata.name must not exceed 63 characters when spec.service is true")
	})

	t.Run("64 characters with service unset succeeds", func(t *testing.T) {
		err := tc.CreateWithCleanup(t.Context(), newSandbox(strings.Repeat("d", 64), nil))
		require.NoError(t, err)
	})
}
