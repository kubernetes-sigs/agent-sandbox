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

package extensions

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/test/e2e/framework"
	"sigs.k8s.io/agent-sandbox/test/e2e/framework/predicates"
)

// TestTemplateNetworkPolicyOutlivesTemplate checks that a claimed Sandbox keeps
// its template's NetworkPolicy after its SandboxWarmPool and SandboxTemplate
// are gone, and that the controller deletes the policy once the claim is
// deleted.
func TestTemplateNetworkPolicyOutlivesTemplate(t *testing.T) {
	tc := framework.NewTestContext(t)

	ns := &corev1.Namespace{}
	ns.Name = fmt.Sprintf("template-networkpolicy-%d", time.Now().UnixNano())
	require.NoError(t, tc.CreateWithCleanup(t.Context(), ns))

	template := createSandboxTemplate(ns, "test-template")
	require.NoError(t, tc.CreateWithCleanup(t.Context(), template))
	warmPool := createSandboxWarmPool(ns, template, nil)
	require.NoError(t, tc.CreateWithCleanup(t.Context(), warmPool))

	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "test-claim", Namespace: ns.Name},
		Spec:       extensionsv1beta1.SandboxClaimSpec{WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: warmPool.Name}},
	}
	require.NoError(t, tc.CreateWithCleanup(t.Context(), claim))
	tc.MustWaitForObject(claim, predicates.ReadyConditionIsTrue)

	npKey := types.NamespacedName{Name: template.Name + "-network-policy", Namespace: ns.Name}
	np := &networkingv1.NetworkPolicy{}
	require.Eventually(t, func() bool {
		return tc.Get(t.Context(), npKey, np) == nil
	}, defaultTestTimeout, defaultPollingInterval, "expected the template's NetworkPolicy to be created")

	require.NoError(t, tc.Delete(t.Context(), warmPool))
	require.NoError(t, tc.WaitForObjectNotFound(t.Context(), warmPool))

	err := tc.DynamicClient().Resource(extensionsv1beta1.GroupVersion.WithResource("sandboxtemplates")).
		Namespace(ns.Name).Delete(t.Context(), template.Name, metav1.DeleteOptions{
		PropagationPolicy: ptr.To(metav1.DeletePropagationForeground),
	})
	require.NoError(t, err)
	require.NoError(t, tc.WaitForObjectNotFound(t.Context(), template))

	require.Never(t, func() bool {
		return tc.Get(t.Context(), npKey, &networkingv1.NetworkPolicy{}) != nil
	}, 5*time.Second, defaultPollingInterval, "NetworkPolicy was deleted while the claimed Sandbox still uses it")

	require.NoError(t, tc.Delete(t.Context(), claim))
	require.NoError(t, tc.WaitForObjectNotFound(t.Context(), np))
}
