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
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxcontrollers "sigs.k8s.io/agent-sandbox/controllers"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestNeedsWarmLaunchTypeLabelDoesNotMutateReadOnlyInput(t *testing.T) {
	nilLabels := &sandboxv1beta1.Sandbox{}
	require.True(t, needsWarmLaunchTypeLabel(nilLabels))
	require.Nil(t, nilLabels.Labels, "read-only label check must not allocate a labels map")

	labels := map[string]string{"existing": "value"}
	sb := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Labels: labels}}
	require.True(t, needsWarmLaunchTypeLabel(sb))
	require.Equal(t, map[string]string{"existing": "value"}, labels, "read-only label check must not write to labels")
}

func TestFilterActiveSandboxesDoesNotMutateListedCacheObjects(t *testing.T) {
	scheme := newTestScheme()
	poolName, poolNamespace := "pool", "default"
	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: poolNamespace, UID: "pool-uid"},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			UpdateStrategy: &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
				Type: extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType,
			},
		},
	}
	template := createTemplate(poolNamespace)
	sb := createPoolSandbox(poolName, poolNamespace, sandboxcontrollers.NameHash(poolName), template, "-abc")
	require.NoError(t, controllerutil.SetControllerReference(warmPool, sb, scheme))

	// Metadata drift in the template triggers both the launch-type label backfill
	// and the pod-metadata sync paths during filterActiveSandboxes.
	template.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"template-annotation": "new"}
	before := sb.DeepCopy()

	k8sClient := newFakeClient(scheme, warmPool, template, sb)
	r := &SandboxWarmPoolReconciler{Client: k8sClient, Scheme: scheme}
	ctx := context.Background()
	poolKey := types.NamespacedName{Namespace: poolNamespace, Name: poolName}
	_, _, err := r.filterActiveSandboxes(ctx, poolKey, warmPool, []sandboxv1beta1.Sandbox{*sb}, template, "new-pod-hash", "new-blueprint-hash", nil)
	require.NoError(t, err)

	require.NotContains(t, sb.Labels, sandboxv1beta1.SandboxLaunchTypeLabel, "cached Sandbox labels must not be mutated in place")
	require.NotContains(t, sb.Spec.PodTemplate.ObjectMeta.Annotations, "template-annotation", "cached Sandbox pod metadata must not be mutated in place")
	require.Equal(t, before.Labels, sb.Labels)
	require.Equal(t, before.Spec.PodTemplate.ObjectMeta, sb.Spec.PodTemplate.ObjectMeta)

	updated := &sandboxv1beta1.Sandbox{}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Name}, updated))
	require.Equal(t, sandboxv1beta1.SandboxLaunchTypeWarm, updated.Labels[sandboxv1beta1.SandboxLaunchTypeLabel])
	require.Equal(t, "new", updated.Spec.PodTemplate.ObjectMeta.Annotations["template-annotation"])
}
