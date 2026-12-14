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
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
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
	waitForServiceEndpoints(t, tc, service, pod)
}

func waitForServiceEndpoints(t *testing.T, tc *framework.TestContext, service *corev1.Service, pods ...*corev1.Pod) {
	t.Helper()
	wantUIDs := make(map[types.UID]bool, len(pods))
	for _, pod := range pods {
		wantUIDs[pod.UID] = true
	}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		slices := &discoveryv1.EndpointSliceList{}
		require.NoError(collect, tc.List(t.Context(), slices, client.InNamespace(service.Namespace),
			client.MatchingLabels{discoveryv1.LabelServiceName: service.Name}))
		gotUIDs := make(map[types.UID]bool)
		for _, slice := range slices.Items {
			for _, endpoint := range slice.Endpoints {
				require.NotNil(collect, endpoint.TargetRef)
				gotUIDs[endpoint.TargetRef.UID] = true
				require.NotNil(collect, endpoint.Conditions.Ready)
				assert.True(collect, *endpoint.Conditions.Ready)
			}
		}
		assert.Equal(collect, wantUIDs, gotUIDs)
	}, time.Minute, time.Second)
}

func TestSandboxServiceRoutingMigration(t *testing.T) {
	tc := framework.NewTestContext(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("sandbox-routing-migration-%d", time.Now().UnixNano())}}
	require.NoError(t, tc.CreateWithCleanup(t.Context(), ns))
	sandbox := simpleSandbox(ns.Name)
	require.NoError(t, tc.CreateWithCleanup(t.Context(), sandbox))
	require.NoError(t, tc.WaitForObject(t.Context(), sandbox, predicates.ReadyConditionIsTrue))

	pod := &corev1.Pod{}
	service := &corev1.Service{}
	key := client.ObjectKeyFromObject(sandbox)
	require.NoError(t, tc.Get(t.Context(), key, sandbox))
	require.NoError(t, tc.Get(t.Context(), key, pod))
	require.NoError(t, tc.Get(t.Context(), key, service))
	podUID, serviceUID := pod.UID, service.UID
	clusterIP, serviceFQDN := service.Spec.ClusterIP, sandbox.Status.ServiceFQDN
	nameHash := NameHash(sandbox.Name)
	legacySelector := sandboxv1beta1.SandboxNameHashLabel + "=" + nameHash

	// The MultiplePods guard holds migration while we install legacy metadata,
	// without stopping the controller shared by other e2e tests.
	other := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other-pod", Namespace: ns.Name,
			Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
			OwnerReferences: pod.OwnerReferences,
		},
		Spec: *sandbox.Spec.PodTemplate.Spec.DeepCopy(),
	}
	require.NoError(t, tc.CreateWithCleanup(t.Context(), other))
	require.NoError(t, tc.WaitForObject(t.Context(), other, predicates.ReadyConditionIsTrue))
	require.NoError(t, tc.WaitForObject(t.Context(), sandbox,
		predicates.ConditionReasonEquals("Ready", sandboxv1beta1.SandboxReasonMultiplePods)))

	framework.MustUpdateObject(tc.ClusterClient, pod, func(pod *corev1.Pod) {
		delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
	})
	framework.MustUpdateObject(tc.ClusterClient, service, func(service *corev1.Service) {
		service.Spec.Selector = map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash}
	})
	_, err := tc.DynamicClient().Resource(sandboxv1beta1.SchemeGroupVersion.WithResource("sandboxes")).
		Namespace(ns.Name).Patch(t.Context(), sandbox.Name, types.MergePatchType,
		[]byte(fmt.Sprintf(`{"status":{"selector":%q}}`, legacySelector)), metav1.PatchOptions{}, "status")
	require.NoError(t, err)

	require.NoError(t, tc.Get(t.Context(), key, pod))
	require.NoError(t, tc.Get(t.Context(), key, service))
	require.NoError(t, tc.Get(t.Context(), key, sandbox))
	require.Empty(t, pod.Labels[sandboxv1beta1.SandboxUIDLabel])
	require.Equal(t, map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash}, service.Spec.Selector)
	require.Equal(t, legacySelector, sandbox.Status.LabelSelector)
	waitForServiceEndpoints(t, tc, service, pod, other)

	// Resolve the duplicate ownership, but retain the hash-matching Pod to
	// verify that migrating the Service removes it from the endpoints.
	framework.MustUpdateObject(tc.ClusterClient, other, func(pod *corev1.Pod) {
		pod.OwnerReferences = nil
	})
	require.NoError(t, tc.WaitForObject(t.Context(), sandbox, predicates.ReadyConditionIsTrue))
	require.NoError(t, tc.Get(t.Context(), key, sandbox))
	require.NoError(t, tc.Get(t.Context(), key, pod))
	require.NoError(t, tc.Get(t.Context(), key, service))
	assert.Equal(t, podUID, pod.UID, "migration must not recreate the workload")
	assert.Equal(t, serviceUID, service.UID, "migration must preserve the Service")
	assert.Equal(t, clusterIP, service.Spec.ClusterIP)
	assert.Equal(t, service.Name, sandbox.Status.Service)
	assert.Equal(t, serviceFQDN, sandbox.Status.ServiceFQDN)
	assert.Equal(t, nameHash, pod.Labels[sandboxv1beta1.SandboxNameHashLabel])
	assert.Equal(t, string(sandbox.UID), pod.Labels[sandboxv1beta1.SandboxUIDLabel])
	assert.Equal(t, map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sandbox.UID)}, service.Spec.Selector)
	assert.Equal(t, legacySelector+","+sandboxv1beta1.SandboxUIDLabel+"="+string(sandbox.UID), sandbox.Status.LabelSelector)

	selector, err := labels.Parse(sandbox.Status.LabelSelector)
	require.NoError(t, err)
	selected := &corev1.PodList{}
	require.NoError(t, tc.List(t.Context(), selected, client.InNamespace(ns.Name),
		client.MatchingLabelsSelector{Selector: selector}))
	require.Len(t, selected.Items, 1)
	assert.Equal(t, podUID, selected.Items[0].UID)
	require.NoError(t, tc.Get(t.Context(), client.ObjectKeyFromObject(other), other))
	assert.Empty(t, other.OwnerReferences)
	assert.Empty(t, other.Labels[sandboxv1beta1.SandboxUIDLabel])
	waitForServiceEndpoints(t, tc, service, pod)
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
