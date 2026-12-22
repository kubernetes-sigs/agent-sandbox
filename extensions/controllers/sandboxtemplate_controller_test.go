/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	k8errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
)

// assertManagedNetworkPolicySelectsTemplateBackedPod verifies the managed
// NetworkPolicy podSelector matches labels propagated to template-backed Pods
// by the core Sandbox controller (sandbox-template-ref-hash).
func assertManagedNetworkPolicySelectsTemplateBackedPod(t *testing.T, templateName string, np *networkingv1.NetworkPolicy) {
	t.Helper()

	selector, err := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector)
	if err != nil {
		t.Fatalf("pod selector: %v", err)
	}

	expectedHash := SandboxTemplateRefHash(templateName)
	podLabels := labels.Set{
		sandboxv1beta1.SandboxTemplateRefHashLabel: expectedHash,
	}
	if selector.Empty() {
		t.Errorf("managed NetworkPolicy podSelector is empty (selects all pods in namespace)")
	} else if !selector.Matches(podLabels) {
		gotHash := np.Spec.PodSelector.MatchLabels[sandboxv1beta1.SandboxTemplateRefHashLabel]
		t.Errorf("managed NetworkPolicy podSelector: %s: expected %q, got %q",
			sandboxv1beta1.SandboxTemplateRefHashLabel, expectedHash, gotHash)
	}
}

func TestSandboxTemplateReconcileNetworkPolicy(t *testing.T) {
	templateDefault := &extensionsv1beta1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "test-template", Namespace: "default"},
		Spec: extensionsv1beta1.SandboxTemplateSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c1", Image: "img"}}},
		}},
		},
	}

	templateWithNP := &extensionsv1beta1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "test-template-custom", Namespace: "default", UID: "template-custom-uid"},
		Spec: extensionsv1beta1.SandboxTemplateSpec{
			NetworkPolicy: &extensionsv1beta1.NetworkPolicySpec{
				Ingress: []networkingv1.NetworkPolicyIngressRule{
					{
						From: []networkingv1.NetworkPolicyPeer{
							{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ingress"}}},
						},
					},
				},
				Egress: []networkingv1.NetworkPolicyEgressRule{
					{
						To: []networkingv1.NetworkPolicyPeer{
							{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "metrics"}}},
						},
					},
				},
			},
		},
	}

	templateOptOut := &extensionsv1beta1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "test-template-optout", Namespace: "default", UID: "template-optout-uid"},
		Spec: extensionsv1beta1.SandboxTemplateSpec{
			NetworkPolicyManagement: extensionsv1beta1.NetworkPolicyManagementUnmanaged,
			NetworkPolicy: &extensionsv1beta1.NetworkPolicySpec{
				Egress: []networkingv1.NetworkPolicyEgressRule{{}}, // Should be ignored
			},
		},
	}

	existingNPToDelete := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-template-optout-network-policy",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: extensionsv1beta1.GroupVersion.String(),
					Kind:       extensionsv1beta1.SandboxTemplateKind,
					Name:       templateOptOut.Name,
					UID:        templateOptOut.UID,
					Controller: new(bool),
				},
			},
		},
		Spec: networkingv1.NetworkPolicySpec{},
	}
	*existingNPToDelete.OwnerReferences[0].Controller = true

	outdatedNPToUpdate := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-template-custom-network-policy",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: extensionsv1beta1.GroupVersion.String(),
					Kind:       extensionsv1beta1.SandboxTemplateKind,
					Name:       templateWithNP.Name,
					UID:        templateWithNP.UID,
					Controller: new(bool),
				},
			},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"old-label": "outdated"}}, // Will be overwritten
		},
	}
	*outdatedNPToUpdate.OwnerReferences[0].Controller = true

	markedNPToDelete := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-template-optout-network-policy",
			Namespace:   "default",
			Labels:      map[string]string{sandboxTemplateRefHash: SandboxTemplateRefHash(templateOptOut.Name)},
			Annotations: map[string]string{sandboxv1beta1.SandboxTemplateRefAnnotation: templateOptOut.Name},
		},
	}

	leftoverNP := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-template-custom-network-policy",
			Namespace:   "default",
			Labels:      map[string]string{sandboxTemplateRefHash: SandboxTemplateRefHash(templateWithNP.Name)},
			Annotations: map[string]string{sandboxv1beta1.SandboxTemplateRefAnnotation: templateWithNP.Name},
		},
		Spec: buildDefaultNetworkPolicySpec(templateWithNP.Name),
	}

	testCases := []struct {
		name                  string
		templateToReconcile   *extensionsv1beta1.SandboxTemplate
		existingObjects       []client.Object
		expectNetworkPolicy   bool
		validateNetworkPolicy func(t *testing.T, np *networkingv1.NetworkPolicy)
	}{
		{
			name:                "Creates Default Secure Policy (Strict Isolation) when template has none",
			templateToReconcile: templateDefault,
			existingObjects:     []client.Object{templateDefault},
			expectNetworkPolicy: true,
			validateNetworkPolicy: func(t *testing.T, np *networkingv1.NetworkPolicy) {
				if len(np.Spec.PolicyTypes) != 2 {
					t.Errorf("Expected 2 PolicyTypes, got %d", len(np.Spec.PolicyTypes))
				}
				if len(np.Spec.Ingress) != 1 || len(np.Spec.Ingress[0].From) != 1 {
					t.Fatalf("Expected Default Ingress rule to contain exactly 1 peer source, got %d", len(np.Spec.Ingress[0].From))
				}
				peer1 := np.Spec.Ingress[0].From[0]
				if peer1.PodSelector == nil || peer1.NamespaceSelector == nil {
					t.Fatalf("Expected both PodSelector and NamespaceSelector to be non-nil")
				}
				if peer1.PodSelector.MatchLabels["app"] != "sandbox-router" ||
					peer1.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "agent-sandbox-system" {
					t.Errorf("Expected first Ingress peer to target sandbox-router in agent-sandbox-system namespace")
				}
				if len(np.Spec.Egress) != 1 {
					t.Fatalf("Expected 1 Default Egress rule, got %d", len(np.Spec.Egress))
				}
				if len(np.Spec.Egress[0].To) != 2 {
					t.Fatalf("Expected 2 Egress peers (IPv4 and IPv6), got %d", len(np.Spec.Egress[0].To))
				}
				if np.Spec.Egress[0].To[0].IPBlock == nil || np.Spec.Egress[0].To[0].IPBlock.CIDR != "0.0.0.0/0" {
					t.Fatalf("Expected Default Egress IPBlock 0.0.0.0/0")
				}
				ipv6Peer := np.Spec.Egress[0].To[1]
				if ipv6Peer.IPBlock == nil || ipv6Peer.IPBlock.CIDR != "::/0" {
					t.Fatalf("Expected Default Egress IPv6 IPBlock ::/0")
				}
				hasIPv6LinkLocalExcept := slices.Contains(ipv6Peer.IPBlock.Except, "fe80::/10")
				if !hasIPv6LinkLocalExcept {
					t.Errorf("Expected IPv6 Egress Except list to contain fe80::/10, got %v", ipv6Peer.IPBlock.Except)
				}
			},
		},
		{
			name:                "Creates custom network policy when defined in template",
			templateToReconcile: templateWithNP,
			existingObjects:     []client.Object{templateWithNP},
			expectNetworkPolicy: true,
			validateNetworkPolicy: func(t *testing.T, np *networkingv1.NetworkPolicy) {
				if np.Spec.Ingress[0].From[0].PodSelector.MatchLabels["app"] != "ingress" {
					t.Errorf("unexpected custom ingress rule")
				}
			},
		},
		{
			name:                "NetworkPolicy is not created when template is Unmanaged",
			templateToReconcile: templateOptOut,
			existingObjects:     []client.Object{templateOptOut},
			expectNetworkPolicy: false,
		},
		{
			name:                "Existing NetworkPolicy is deleted when template updates to Unmanaged",
			templateToReconcile: templateOptOut,
			existingObjects:     []client.Object{templateOptOut, existingNPToDelete},
			expectNetworkPolicy: false,
		},
		{
			name:                "Marked NetworkPolicy is deleted when template updates to Unmanaged",
			templateToReconcile: templateOptOut,
			existingObjects:     []client.Object{templateOptOut, markedNPToDelete},
			expectNetworkPolicy: false,
		},
		{
			name:                "Existing NetworkPolicy is updated when template spec changes",
			templateToReconcile: templateWithNP,
			existingObjects:     []client.Object{templateWithNP, outdatedNPToUpdate},
			expectNetworkPolicy: true,
			validateNetworkPolicy: func(t *testing.T, np *networkingv1.NetworkPolicy) {
				if _, exists := np.Spec.PodSelector.MatchLabels["old-label"]; exists {
					t.Errorf("expected old outdated labels to be removed")
				}
				if np.Spec.Ingress[0].From[0].PodSelector.MatchLabels["app"] != "ingress" {
					t.Errorf("expected updated ingress rule with app: ingress")
				}
			},
		},
		{
			name:                "Recreated template takes over its leftover NetworkPolicy",
			templateToReconcile: templateWithNP,
			existingObjects:     []client.Object{templateWithNP, leftoverNP},
			expectNetworkPolicy: true,
			validateNetworkPolicy: func(t *testing.T, np *networkingv1.NetworkPolicy) {
				if np.Spec.Ingress[0].From[0].PodSelector.MatchLabels["app"] != "ingress" {
					t.Errorf("expected the NetworkPolicy to follow the recreated template's ingress rule")
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newScheme(t) // Assuming newScheme is in your other test file (it's package level)
			client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.existingObjects...).Build()

			reconciler := &SandboxTemplateReconciler{
				Client:   client,
				Scheme:   scheme,
				Recorder: events.NewFakeRecorder(10),
				Tracer:   asmetrics.NewNoOp(),
			}

			req := reconcile.Request{
				NamespacedName: types.NamespacedName{Name: tc.templateToReconcile.Name, Namespace: "default"},
			}

			_, err := reconciler.Reconcile(context.Background(), req)
			if err != nil {
				t.Fatalf("reconcile: (%v)", err)
			}

			var np networkingv1.NetworkPolicy
			npName := types.NamespacedName{Name: tc.templateToReconcile.Name + "-network-policy", Namespace: req.Namespace}
			err = client.Get(context.Background(), npName, &np)

			if tc.expectNetworkPolicy && err != nil {
				t.Fatalf("expected network policy to exist, got err: %v", err)
			}
			if !tc.expectNetworkPolicy && !k8errors.IsNotFound(err) {
				t.Fatalf("expected network policy to not exist (err: %v)", err)
			}

			if tc.expectNetworkPolicy && tc.validateNetworkPolicy != nil {
				tc.validateNetworkPolicy(t, &np)
			}
			if tc.expectNetworkPolicy {
				assertManagedNetworkPolicySelectsTemplateBackedPod(t, tc.templateToReconcile.Name, &np)
				if len(np.OwnerReferences) != 0 {
					t.Errorf("expected NetworkPolicy without owner references so that it outlives the template, got %v", np.OwnerReferences)
				}
			}

			var updatedTemplate extensionsv1beta1.SandboxTemplate
			if err := client.Get(context.Background(), req.NamespacedName, &updatedTemplate); err != nil {
				t.Fatalf("get sandbox template: %v", err)
			}
			expectedTemplateHash := SandboxTemplateRefHash(tc.templateToReconcile.Name)
			if val := updatedTemplate.Labels[sandboxTemplateRefHash]; val != expectedTemplateHash {
				t.Errorf("expected SandboxTemplate to have label %q=%q, got %q", sandboxTemplateRefHash, expectedTemplateHash, val)
			}

			resourceVersion := updatedTemplate.ResourceVersion
			_, err = reconciler.Reconcile(context.Background(), req)
			if err != nil {
				t.Fatalf("second reconcile: (%v)", err)
			}
			var relabeledTemplate extensionsv1beta1.SandboxTemplate
			if err := client.Get(context.Background(), req.NamespacedName, &relabeledTemplate); err != nil {
				t.Fatalf("get sandbox template after second reconcile: %v", err)
			}
			if relabeledTemplate.ResourceVersion != resourceVersion {
				t.Errorf("expected second reconcile to leave SandboxTemplate resourceVersion unchanged, got %q, want %q", relabeledTemplate.ResourceVersion, resourceVersion)
			}
			if tc.expectNetworkPolicy {
				var reconciledNP networkingv1.NetworkPolicy
				if err := client.Get(context.Background(), npName, &reconciledNP); err != nil {
					t.Fatalf("get network policy after second reconcile: %v", err)
				}
				if reconciledNP.ResourceVersion != np.ResourceVersion {
					t.Errorf("expected second reconcile to leave NetworkPolicy resourceVersion unchanged, got %q, want %q", reconciledNP.ResourceVersion, np.ResourceVersion)
				}
			}
		})
	}
}

func TestSandboxTemplateReconcile_Vulnerability(t *testing.T) {
	scheme := newScheme(t)

	t.Run("Does not delete unowned NetworkPolicy when Unmanaged", func(t *testing.T) {
		template := &extensionsv1beta1.SandboxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "victim", Namespace: "default"},
			Spec: extensionsv1beta1.SandboxTemplateSpec{
				NetworkPolicyManagement: extensionsv1beta1.NetworkPolicyManagementUnmanaged,
			},
		}

		// This NetworkPolicy is NOT owned by the template
		unownedNP := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "victim-network-policy",
				Namespace: "default",
				Labels:    map[string]string{sandboxTemplateRefHash: SandboxTemplateRefHash("victim")},
			},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"keep": "me"}},
			},
		}

		client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(template, unownedNP).Build()
		reconciler := &SandboxTemplateReconciler{
			Client:   client,
			Scheme:   scheme,
			Recorder: events.NewFakeRecorder(10),
			Tracer:   asmetrics.NewNoOp(),
		}

		req := reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "victim", Namespace: "default"},
		}

		_, err := reconciler.Reconcile(context.Background(), req)
		if err != nil {
			t.Fatalf("reconcile: (%v)", err)
		}

		// Check if unownedNP still exists
		var np networkingv1.NetworkPolicy
		err = client.Get(context.Background(), types.NamespacedName{Name: "victim-network-policy", Namespace: "default"}, &np)
		if err != nil {
			if k8errors.IsNotFound(err) {
				t.Errorf("VULNERABILITY: Unowned NetworkPolicy was deleted!")
			} else {
				t.Fatalf("failed to get network policy: %v", err)
			}
		}
	})

	t.Run("Does not update unowned NetworkPolicy", func(t *testing.T) {
		template := &extensionsv1beta1.SandboxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "victim", Namespace: "default"},
			Spec: extensionsv1beta1.SandboxTemplateSpec{
				NetworkPolicyManagement: extensionsv1beta1.NetworkPolicyManagementManaged,
			},
		}

		// This NetworkPolicy is NOT owned by the template
		unownedNP := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "victim-network-policy",
				Namespace: "default",
				Labels:    map[string]string{sandboxTemplateRefHash: SandboxTemplateRefHash("victim")},
			},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"keep": "me"}},
			},
		}

		client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(template, unownedNP).Build()
		reconciler := &SandboxTemplateReconciler{
			Client:   client,
			Scheme:   scheme,
			Recorder: events.NewFakeRecorder(10),
			Tracer:   asmetrics.NewNoOp(),
		}

		req := reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "victim", Namespace: "default"},
		}

		_, err := reconciler.Reconcile(context.Background(), req)
		// We expect an error here once fixed, but currently it might succeed and overwrite
		if err != nil {
			t.Logf("Reconcile returned error (expected after fix): %v", err)
		}

		// Check if unownedNP was updated
		var np networkingv1.NetworkPolicy
		err = client.Get(context.Background(), types.NamespacedName{Name: "victim-network-policy", Namespace: "default"}, &np)
		if err != nil {
			t.Fatalf("failed to get network policy: %v", err)
		}

		if _, ok := np.Spec.PodSelector.MatchLabels["keep"]; !ok {
			t.Errorf("VULNERABILITY: Unowned NetworkPolicy was updated/overwritten!")
		}
	})

	t.Run("Does not update marked NetworkPolicy that another object controls", func(t *testing.T) {
		template := &extensionsv1beta1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Name: "victim", Namespace: "default"}}
		otherOwner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-uid"}}
		otherNP := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "victim-network-policy",
				Namespace:       "default",
				Labels:          map[string]string{sandboxTemplateRefHash: SandboxTemplateRefHash(template.Name)},
				Annotations:     map[string]string{sandboxv1beta1.SandboxTemplateRefAnnotation: template.Name},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(otherOwner, corev1.SchemeGroupVersion.WithKind("ConfigMap"))},
			},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"keep": "me"}},
			},
		}

		client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(template, otherNP).Build()
		reconciler := &SandboxTemplateReconciler{
			Client:   client,
			Scheme:   scheme,
			Recorder: events.NewFakeRecorder(10),
			Tracer:   asmetrics.NewNoOp(),
		}

		req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "victim", Namespace: "default"}}
		if _, err := reconciler.Reconcile(context.Background(), req); err == nil {
			t.Error("expected reconcile to refuse to update a NetworkPolicy that another object controls")
		}

		var np networkingv1.NetworkPolicy
		if err := client.Get(context.Background(), types.NamespacedName{Name: "victim-network-policy", Namespace: "default"}, &np); err != nil {
			t.Fatalf("failed to get network policy: %v", err)
		}
		if _, ok := np.Spec.PodSelector.MatchLabels["keep"]; !ok {
			t.Errorf("VULNERABILITY: NetworkPolicy controlled by another object was updated/overwritten!")
		}
	})
}

func TestSandboxTemplateDeleteUnusedNetworkPolicy(t *testing.T) {
	hashLabels := map[string]string{sandboxTemplateRefHash: SandboxTemplateRefHash("demo")}
	markerAnnotations := map[string]string{sandboxv1beta1.SandboxTemplateRefAnnotation: "demo"}
	npKey := types.NamespacedName{Name: "demo-network-policy", Namespace: "default"}
	managedNP := func() *networkingv1.NetworkPolicy {
		return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
			Name: npKey.Name, Namespace: npKey.Namespace, Labels: hashLabels, Annotations: markerAnnotations,
		}}
	}
	sandbox := func(namespace string) *sandboxv1beta1.Sandbox {
		return &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "sb", Namespace: namespace, Labels: hashLabels}}
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default", Labels: hashLabels}}
	poolFor := func(template string) *extensionsv1beta1.SandboxWarmPool {
		return &extensionsv1beta1.SandboxWarmPool{
			ObjectMeta: metav1.ObjectMeta{Name: "pool-" + template, Namespace: "default"},
			Spec:       extensionsv1beta1.SandboxWarmPoolSpec{TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template}},
		}
	}
	otherOwner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-uid"}}

	testCases := []struct {
		name string
		// objects are in both the informer cache and the API server.
		objects []client.Object
		// liveObjects are on the API server but not yet in the informer cache.
		liveObjects []client.Object
		// beforeDelete changes the API server right before the controller deletes the policy.
		beforeDelete func(ctx context.Context, c client.Client) error
		wantKept     bool
	}{
		{
			name:     "kept while a Sandbox uses it",
			objects:  []client.Object{managedNP(), sandbox("default")},
			wantKept: true,
		},
		{
			name:     "kept while a Pod outlives its Sandbox",
			objects:  []client.Object{managedNP(), pod},
			wantKept: true,
		},
		{
			name:     "kept while a SandboxWarmPool references the template",
			objects:  []client.Object{managedNP(), poolFor("demo")},
			wantKept: true,
		},
		{
			name:    "deleted once nothing uses it",
			objects: []client.Object{managedNP()},
		},
		{
			name:    "deleted when only another namespace uses the label",
			objects: []client.Object{managedNP(), sandbox("other")},
		},
		{
			name:    "deleted when the only SandboxWarmPool references another template",
			objects: []client.Object{managedNP(), poolFor("other")},
		},
		{
			name:        "kept while a Sandbox missing from the cache uses it",
			objects:     []client.Object{managedNP()},
			liveObjects: []client.Object{sandbox("default")},
			wantKept:    true,
		},
		{
			name:        "kept when the template is created again but missing from the cache",
			objects:     []client.Object{managedNP()},
			liveObjects: []client.Object{&extensionsv1beta1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"}}},
			wantKept:    true,
		},
		{
			name:     "labeled policy without the marker is left alone",
			objects:  []client.Object{&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: npKey.Name, Namespace: npKey.Namespace, Labels: hashLabels}}},
			wantKept: true,
		},
		{
			name: "marked policy that another object controls is left alone",
			objects: []client.Object{&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
				Name: npKey.Name, Namespace: npKey.Namespace, Labels: hashLabels, Annotations: markerAnnotations,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(otherOwner, corev1.SchemeGroupVersion.WithKind("ConfigMap"))},
			}}},
			wantKept: true,
		},
		{
			name:    "kept when the policy changes before the delete",
			objects: []client.Object{managedNP()},
			beforeDelete: func(ctx context.Context, c client.Client) error {
				np := &networkingv1.NetworkPolicy{}
				if err := c.Get(ctx, npKey, np); err != nil {
					return err
				}
				np.Labels["edited"] = "true"
				return c.Update(ctx, np)
			},
			wantKept: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := newScheme(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if tc.beforeDelete != nil {
							if err := tc.beforeDelete(ctx, c); err != nil {
								return err
							}
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
			reconciler := &SandboxTemplateReconciler{
				Client:    c,
				APIReader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(slices.Concat(tc.objects, tc.liveObjects)...).Build(),
				Scheme:    scheme,
				Recorder:  events.NewFakeRecorder(10),
				Tracer:    asmetrics.NewNoOp(),
			}

			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "demo", Namespace: "default"}}
			result, err := reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			// A user that only the API server shows may never produce a cache event.
			if wantRequeue := len(tc.liveObjects) > 0; (result.RequeueAfter > 0) != wantRequeue {
				t.Fatalf("expected requeue %v, got RequeueAfter %v", wantRequeue, result.RequeueAfter)
			}
			err = c.Get(ctx, npKey, &networkingv1.NetworkPolicy{})
			if tc.wantKept && err != nil {
				t.Fatalf("expected NetworkPolicy to be kept, got err: %v", err)
			}
			if !tc.wantKept && !k8errors.IsNotFound(err) {
				t.Fatalf("expected NetworkPolicy to be deleted, got err: %v", err)
			}
		})
	}
}

func TestSandboxTemplateNetworkPolicyWatches(t *testing.T) {
	ctx := context.Background()
	hashLabels := map[string]string{sandboxTemplateRefHash: SandboxTemplateRefHash("demo")}
	template := &extensionsv1beta1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"}}
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
		Name: "demo-network-policy", Namespace: "default", Labels: hashLabels,
		Annotations: map[string]string{sandboxv1beta1.SandboxTemplateRefAnnotation: template.Name},
	}}
	unmarkedNP := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "demo-network-policy", Namespace: "default", Labels: hashLabels}}
	labeled := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "sb", Namespace: "default", Labels: hashLabels}}
	unlabeled := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "sb", Namespace: "default"}}
	want := []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(template)}}
	newReconciler := func(objects ...client.Object) *SandboxTemplateReconciler {
		scheme := newScheme(t)
		return &SandboxTemplateReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), Scheme: scheme}
	}

	if got := findTemplateForNetworkPolicy(ctx, np); !slices.Equal(got, want) {
		t.Errorf("findTemplateForNetworkPolicy() = %v, want %v", got, want)
	}
	if got := findTemplateForNetworkPolicy(ctx, unmarkedNP); len(got) != 0 {
		t.Errorf("findTemplateForNetworkPolicy() for a policy without the marker = %v, want none", got)
	}

	if got := newReconciler(np).findDeletedTemplatesForConsumer(ctx, labeled); !slices.Equal(got, want) {
		t.Errorf("findDeletedTemplatesForConsumer() for a deleted template = %v, want %v", got, want)
	}
	if got := newReconciler(np, template).findDeletedTemplatesForConsumer(ctx, labeled); len(got) != 0 {
		t.Errorf("findDeletedTemplatesForConsumer() for an existing template = %v, want none", got)
	}

	pred := consumerReleasedPredicate()
	if !pred.Delete(event.DeleteEvent{Object: labeled}) {
		t.Error("expected delete of a labeled Sandbox to pass")
	}
	if pred.Delete(event.DeleteEvent{Object: unlabeled}) {
		t.Error("expected delete of an unlabeled Sandbox to be filtered")
	}
	if !pred.Update(event.UpdateEvent{ObjectOld: labeled, ObjectNew: unlabeled}) {
		t.Error("expected removal of the template ref hash label to pass")
	}
	if pred.Update(event.UpdateEvent{ObjectOld: labeled, ObjectNew: labeled}) {
		t.Error("expected updates that keep the label to be filtered")
	}

	poolOld := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"},
		Spec:       extensionsv1beta1.SandboxWarmPoolSpec{TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name}},
	}
	poolNew := poolOld.DeepCopy()
	poolNew.Spec.TemplateRef.Name = "other"
	if got := newReconciler().findDeletedTemplateForPool(ctx, poolOld); !slices.Equal(got, want) {
		t.Errorf("findDeletedTemplateForPool() for a deleted template = %v, want %v", got, want)
	}
	if got := newReconciler(template).findDeletedTemplateForPool(ctx, poolOld); len(got) != 0 {
		t.Errorf("findDeletedTemplateForPool() for an existing template = %v, want none", got)
	}

	poolPred := poolTemplateReleasedPredicate()
	if !poolPred.Update(event.UpdateEvent{ObjectOld: poolOld, ObjectNew: poolNew}) {
		t.Error("expected a sandboxTemplateRef change to pass")
	}
	if poolPred.Update(event.UpdateEvent{ObjectOld: poolOld, ObjectNew: poolOld.DeepCopy()}) {
		t.Error("expected pool updates that keep sandboxTemplateRef to be filtered")
	}
	if !poolPred.Delete(event.DeleteEvent{Object: poolOld}) {
		t.Error("expected a pool delete to pass")
	}
}
