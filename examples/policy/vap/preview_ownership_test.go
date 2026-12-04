//go:build integration
// +build integration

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

package vap

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

func TestPreviewOwnershipAdmission(t *testing.T) {
	env := &envtest.Environment{}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, admissionv1.AddToScheme(scheme))
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)

	ctx := t.Context()
	config, err := os.ReadFile("preview-ownership.yaml")
	require.NoError(t, err)
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(config), 4096)
	policy := &admissionv1.ValidatingAdmissionPolicy{}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
	require.NoError(t, decoder.Decode(policy))
	require.NoError(t, decoder.Decode(binding))
	require.Contains(t, policy.Spec.MatchConstraints.ResourceRules[0].Resources, "pods/status")
	require.NoError(t, admin.Create(ctx, policy))
	require.NoError(t, admin.Create(ctx, binding))
	require.NoError(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "preview-admission", Labels: binding.Spec.MatchResources.NamespaceSelector.MatchLabels,
	}}))

	as := func(username string) client.Client {
		t.Helper()
		config := rest.CopyConfig(cfg)
		// Give each synthetic identity API access so the test isolates admission.
		config.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: []string{"system:masters"}}
		c, err := client.New(config, client.Options{Scheme: scheme})
		require.NoError(t, err)
		return c
	}
	controller := as("system:serviceaccount:agent-sandbox-system:agent-sandbox-controller")
	tenant := as("preview-tenant")
	pod := func(name string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "preview-admission", Name: name},
			Spec: corev1.PodSpec{
				Containers:      []corev1.Container{{Name: "app", Image: "test"}},
				SchedulingGates: []corev1.PodSchedulingGate{{Name: "preview-admission-test"}},
			},
		}
	}
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		p := pod("reserved-label")
		p.Labels = map[string]string{sandboxv1beta1.SandboxAdoptableLabel: "true"}
		err := tenant.Create(ctx, p, client.DryRunAll)
		assert.True(t, apierrors.IsForbidden(err), "expected the ownership policy to deny the request, got %v", err)
		assert.ErrorContains(t, err, "Only the Sandbox controller may modify preview ownership labels")
	}, 10*time.Second, 100*time.Millisecond)

	p := pod("ordinary")
	require.NoError(t, tenant.Create(ctx, p))
	p.Labels = map[string]string{"app": "demo"}
	require.NoError(t, tenant.Update(ctx, p))
	p.Labels[sandboxv1beta1.SandboxNameHashLabel] = "workspace"
	require.True(t, apierrors.IsForbidden(tenant.Update(ctx, p, client.DryRunAll)))

	owned := pod("controller-owned")
	owned.Labels = map[string]string{sandboxv1beta1.SandboxNameHashLabel: "workspace"}
	owned.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox",
		Name: "workspace", UID: "workspace-uid", Controller: new(true),
	}}
	require.NoError(t, controller.Create(ctx, owned))
	owned.Status.Message = "waiting for app readiness"
	require.NoError(t, tenant.Status().Update(ctx, owned))
	withOwner := pod("restricted-owner")
	withOwner.OwnerReferences = owned.OwnerReferences
	err = tenant.Create(ctx, withOwner, client.DryRunAll)
	require.True(t, apierrors.IsForbidden(err))
	require.ErrorContains(t, err, "Only the Sandbox controller may add or modify Sandbox owner references")
}
