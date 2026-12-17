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

package sandbox

import (
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

const volumeExpansionTestClaimUID = types.UID("claim-uid")

func newVolumeExpansionTestObjects() (*sandboxv1beta1.Sandbox, *corev1.PersistentVolumeClaim) {
	cr := newOperatingModeCR("sbx", sandboxv1beta1.SandboxOperatingModeRunning)
	claim := &extv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", UID: volumeExpansionTestClaimUID},
	}
	cr.OwnerReferences = []metav1.OwnerReference{
		*metav1.NewControllerRef(claim, extv1beta1.GroupVersion.WithKind(extv1beta1.SandboxClaimKind)),
	}
	cr.Spec.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{
		{EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "workspace"}},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "workspace-sbx",
			Namespace:       "default",
			UID:             "pvc-uid",
			ResourceVersion: "10",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cr, sandboxv1beta1.GroupVersion.WithKind("Sandbox"))},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
		},
	}
	return cr, pvc
}

func newVolumeExpansionTestSandbox(t *testing.T, cr *sandboxv1beta1.Sandbox) *Sandbox {
	t.Helper()
	sb, _ := newSuspendTestSandbox(t, cr, false)
	sb.claimName = "claim"
	sb.claimUID = volumeExpansionTestClaimUID
	return sb
}

func TestVolumeExpansionResult_IsCompletePreservesObservedCapacity(t *testing.T) {
	observed := resource.MustParse("1536Mi")
	requested := resource.MustParse("1.5Gi")
	result := VolumeExpansionResult{RequestedCapacity: requested, ObservedCapacity: &observed}
	_, observedIsInt := observed.AsInt64()
	_, requestedIsInt := requested.AsInt64()
	require.True(t, observedIsInt)
	require.False(t, requestedIsInt)

	require.True(t, result.IsComplete())
	capacity, observedIsInt := observed.AsInt64()
	require.True(t, observedIsInt)
	require.EqualValues(t, 1536*1024*1024, capacity)
}

func TestSandbox_ExpandVolume_ReportsRequestedAndObservedCapacity(t *testing.T) {
	cr, pvc := newVolumeExpansionTestObjects()
	sb := newVolumeExpansionTestSandbox(t, cr)
	clientset := fake.NewSimpleClientset(pvc)
	sb.k8s.CoreClient = clientset.CoreV1()

	result, err := sb.ExpandVolume(t.Context(), "workspace", resource.MustParse("30Gi"))
	require.NoError(t, err)
	require.Equal(t, "30Gi", result.RequestedCapacity.String())
	require.NotNil(t, result.ObservedCapacity)
	require.Equal(t, "10Gi", result.ObservedCapacity.String())
	require.False(t, result.IsComplete())

	claims := clientset.CoreV1().PersistentVolumeClaims(pvc.Namespace)
	updated, err := claims.Get(t.Context(), pvc.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "30Gi", updated.Spec.Resources.Requests.Storage().String())

	updated.Status.Capacity[corev1.ResourceStorage] = resource.MustParse("30Gi")
	_, err = claims.UpdateStatus(t.Context(), updated, metav1.UpdateOptions{})
	require.NoError(t, err)
	clientset.ClearActions()

	result, err = sb.ExpandVolume(t.Context(), "workspace", resource.MustParse("30720Mi"))
	require.NoError(t, err)
	require.True(t, result.IsComplete())
	require.Len(t, clientset.Actions(), 1)
	require.Equal(t, "get", clientset.Actions()[0].GetVerb())
}

func TestSandbox_ExpandVolume_RejectsWireCapacityMismatch(t *testing.T) {
	finerThanNano := resource.MustParse("10G")
	finerThanNano.Add(*resource.NewScaledQuantity(1, -10))
	for _, tc := range []struct {
		name    string
		current string
		target  resource.Quantity
	}{
		{
			name:    "decimal precision finer than Nano",
			current: "9Gi",
			target:  finerThanNano,
		},
		{
			name:    "unsupported DecimalSI exponent would lower a pending request",
			current: "30Gi",
			target:  *resource.NewScaledQuantity(20_000_000_001, 21),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, pvc := newVolumeExpansionTestObjects()
			pvc.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(tc.current)
			sb := newVolumeExpansionTestSandbox(t, cr)
			clientset := fake.NewSimpleClientset(pvc)
			sb.k8s.CoreClient = clientset.CoreV1()

			_, err := sb.ExpandVolume(t.Context(), "workspace", tc.target)
			require.ErrorContains(t, err, "target capacity cannot be represented exactly")
			require.Empty(t, clientset.Actions())
		})
	}
}

func TestSandbox_ExpandVolume_RejectsExponentSignFlip(t *testing.T) {
	cr, pvc := newVolumeExpansionTestObjects()
	sb := newVolumeExpansionTestSandbox(t, cr)
	clientset := fake.NewSimpleClientset(pvc)
	sb.k8s.CoreClient = clientset.CoreV1()
	// Stop at the Claim precondition if the unsafe target passes validation,
	// so this regression never compares or submits the wrapped quantity.
	sb.claimUID = ""
	target := resource.NewScaledQuantity(1, resource.Scale(math.MinInt32+1))
	target.Format = resource.DecimalExponent

	_, err := sb.ExpandVolume(t.Context(), "workspace", *target)
	require.ErrorContains(t, err, "target capacity cannot be represented exactly")
	require.Empty(t, clientset.Actions())
}

func TestSandbox_ExpandVolume_UsesVerifiedWireCapacity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		current string
		target  resource.Quantity
		want    string
	}{
		{"DecimalSI", "10Gi", *resource.NewScaledQuantity(3, 10), "30G"},
		{"trailing zeroes below Nano scale", "1", *resource.NewScaledQuantity(15_000_000_000, -10), "1500m"},
		{"decimal value above MaxInt64", "10Gi", resource.MustParse("9223372036854775808"), "9223372036854775808"},
		{"scientific notation beyond DecimalSI", "10Gi", resource.MustParse("1e21"), "1e21"},
		{"formatting exponent boundary", "10Gi", resource.MustParse("1e100"), "10e99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, pvc := newVolumeExpansionTestObjects()
			pvc.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(tc.current)
			sb := newVolumeExpansionTestSandbox(t, cr)
			clientset := fake.NewSimpleClientset(pvc)
			sb.k8s.CoreClient = clientset.CoreV1()

			result, err := sb.ExpandVolume(t.Context(), "workspace", tc.target)
			require.NoError(t, err)
			require.Zero(t, result.RequestedCapacity.Cmp(tc.target))
			require.Len(t, clientset.Actions(), 2)
			require.JSONEq(t, fmt.Sprintf(`{
				"metadata": {"uid": "pvc-uid", "resourceVersion": "10"},
				"spec": {"resources": {"requests": {"storage": %q}}}
			}`, tc.want), string(clientset.Actions()[1].(ktesting.PatchAction).GetPatch()))
		})
	}
}

func TestSandbox_ExpandVolume_RejectsOversizedExponent(t *testing.T) {
	for _, exponent := range []resource.Scale{101, 1_000_000_000} {
		t.Run(fmt.Sprint(exponent), func(t *testing.T) {
			cr, pvc := newVolumeExpansionTestObjects()
			sb := newVolumeExpansionTestSandbox(t, cr)
			clientset := fake.NewSimpleClientset(pvc)
			sb.k8s.CoreClient = clientset.CoreV1()
			sb.claimUID = ""
			target := resource.NewScaledQuantity(1, exponent)
			target.Format = resource.DecimalExponent

			_, err := sb.ExpandVolume(t.Context(), "workspace", *target)
			require.ErrorContains(t, err, "target capacity exponent exceeds")
			require.Empty(t, clientset.Actions())
		})
	}
}

func TestSandbox_ExpandVolume_LeavesExistingLargeRequestInPlace(t *testing.T) {
	cr, pvc := newVolumeExpansionTestObjects()
	current := resource.NewScaledQuantity(1, 1_000_000_000)
	current.Format = resource.DecimalExponent
	pvc.Spec.Resources.Requests[corev1.ResourceStorage] = *current
	sb := newVolumeExpansionTestSandbox(t, cr)
	clientset := fake.NewSimpleClientset(pvc)
	sb.k8s.CoreClient = clientset.CoreV1()

	result, err := sb.ExpandVolume(t.Context(), "workspace", resource.MustParse("30Gi"))
	require.NoError(t, err)
	require.Equal(t, *current, result.RequestedCapacity)
	require.False(t, result.IsComplete())
	require.Len(t, clientset.Actions(), 1)
	require.Equal(t, "get", clientset.Actions()[0].GetVerb())
}

func TestSandbox_ExpandVolume_RereadsAfterConflict(t *testing.T) {
	for _, tc := range []struct {
		name        string
		change      func(*corev1.PersistentVolumeClaim)
		wantRequest string
		wantError   string
		wantPatches int
	}{
		{
			name: "larger request wins",
			change: func(pvc *corev1.PersistentVolumeClaim) {
				pvc.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("50Gi")
			},
			wantRequest: "50Gi",
			wantPatches: 1,
		},
		{
			name:        "retry uses the new resource version",
			change:      func(*corev1.PersistentVolumeClaim) {},
			wantRequest: "30Gi",
			wantPatches: 2,
		},
		{
			name: "ownership changed",
			change: func(pvc *corev1.PersistentVolumeClaim) {
				pvc.OwnerReferences[0].UID = "other-sandbox"
			},
			wantError:   "not controlled by sandbox",
			wantPatches: 1,
		},
		{
			name: "PVC was replaced",
			change: func(pvc *corev1.PersistentVolumeClaim) {
				pvc.UID = "replacement-pvc"
			},
			wantError:   "PVC identity changed",
			wantPatches: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, pvc := newVolumeExpansionTestObjects()
			sb := newVolumeExpansionTestSandbox(t, cr)
			clientset := fake.NewSimpleClientset(pvc)
			sb.k8s.CoreClient = clientset.CoreV1()

			patches := 0
			clientset.PrependReactor("patch", "persistentvolumeclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
				patches++
				patch := action.(ktesting.PatchAction)
				require.Equal(t, types.MergePatchType, patch.GetPatchType())
				require.Equal(t, pvc.Namespace, patch.GetNamespace())
				require.Equal(t, pvc.Name, patch.GetName())
				version := "10"
				if patches > 1 {
					version = "11"
				}
				require.JSONEq(t, fmt.Sprintf(`{
					"metadata": {"uid": "pvc-uid", "resourceVersion": %q},
					"spec": {"resources": {"requests": {"storage": "30Gi"}}}
				}`, version), string(patch.GetPatch()))
				if patches > 1 {
					return false, nil, nil
				}

				updated := pvc.DeepCopy()
				updated.ResourceVersion = "11"
				tc.change(updated)
				require.NoError(t, clientset.Tracker().Update(corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims"), updated, pvc.Namespace))
				return true, nil, k8serrors.NewConflict(schema.GroupResource{Resource: "persistentvolumeclaims"}, pvc.Name, errors.New("resource version changed"))
			})

			result, err := sb.ExpandVolume(t.Context(), "workspace", resource.MustParse("30Gi"))
			require.Equal(t, tc.wantPatches, patches)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantRequest, result.RequestedCapacity.String())
			require.False(t, result.IsComplete())
		})
	}
}

func TestSandbox_ExpandVolume_RejectsUnsafeTargets(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prepare   func(*Sandbox, *corev1.PersistentVolumeClaim)
		template  string
		capacity  string
		wantError string
		sentinel  error
	}{
		{
			name: "handle never bound a UID",
			prepare: func(sb *Sandbox, _ *corev1.PersistentVolumeClaim) {
				sb.sandboxUID = ""
			},
			template: "workspace", capacity: "30Gi",
			wantError: "needs a sandbox resolved by Open",
			sentinel:  ErrNotReady,
		},
		{
			name: "same-name replacement Sandbox",
			prepare: func(sb *Sandbox, _ *corev1.PersistentVolumeClaim) {
				sb.sandboxUID = "previous-sandbox-uid"
			},
			template: "workspace", capacity: "30Gi",
			wantError: "was replaced",
			sentinel:  ErrSandboxDeleted,
		},
		{
			name: "wrong owner",
			prepare: func(_ *Sandbox, pvc *corev1.PersistentVolumeClaim) {
				pvc.OwnerReferences[0].UID = "other-sandbox"
			},
			template: "workspace", capacity: "30Gi",
			wantError: "not controlled by sandbox",
		},
		{
			name:     "undeclared template",
			template: "other", capacity: "30Gi",
			wantError: "no volume claim template",
		},
		{
			name: "terminating PVC",
			prepare: func(_ *Sandbox, pvc *corev1.PersistentVolumeClaim) {
				pvc.DeletionTimestamp = new(metav1.Now())
			},
			template: "workspace", capacity: "30Gi",
			wantError: "PVC is terminating",
		},
		{
			name:     "nonpositive capacity",
			template: "workspace", capacity: "0",
			wantError: "positive capacity",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, pvc := newVolumeExpansionTestObjects()
			sb := newVolumeExpansionTestSandbox(t, cr)
			if tc.prepare != nil {
				tc.prepare(sb, pvc)
			}
			clientset := fake.NewSimpleClientset(pvc)
			sb.k8s.CoreClient = clientset.CoreV1()

			_, err := sb.ExpandVolume(t.Context(), tc.template, resource.MustParse(tc.capacity))
			require.ErrorContains(t, err, tc.wantError)
			if tc.sentinel != nil {
				require.ErrorIs(t, err, tc.sentinel)
			}
			for _, action := range clientset.Actions() {
				require.Equal(t, "get", action.GetVerb())
			}
		})
	}
}

func TestSandbox_ExpandVolume_RequiresOriginalClaimOwner(t *testing.T) {
	for _, tc := range []struct {
		name        string
		claimUID    types.UID
		changeOwner func(*metav1.OwnerReference)
		wantError   error
	}{
		{
			name:      "missing recorded Claim UID",
			wantError: ErrNotReady,
		},
		{
			name:     "same-name replacement Claim",
			claimUID: volumeExpansionTestClaimUID,
			changeOwner: func(owner *metav1.OwnerReference) {
				owner.UID = "replacement-claim-uid"
			},
			wantError: ErrSandboxDeleted,
		},
		{
			name:     "wrong API group",
			claimUID: volumeExpansionTestClaimUID,
			changeOwner: func(owner *metav1.OwnerReference) {
				owner.APIVersion = "other.example/v1"
			},
			wantError: ErrSandboxDeleted,
		},
		{
			name:     "wrong kind",
			claimUID: volumeExpansionTestClaimUID,
			changeOwner: func(owner *metav1.OwnerReference) {
				owner.Kind = "SandboxWarmPool"
			},
			wantError: ErrSandboxDeleted,
		},
		{
			name:     "Claim is not the controller",
			claimUID: volumeExpansionTestClaimUID,
			changeOwner: func(owner *metav1.OwnerReference) {
				owner.Controller = new(false)
			},
			wantError: ErrSandboxDeleted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, pvc := newVolumeExpansionTestObjects()
			if tc.changeOwner != nil {
				tc.changeOwner(&cr.OwnerReferences[0])
			}
			sb := newVolumeExpansionTestSandbox(t, cr)
			sb.claimUID = tc.claimUID
			clientset := fake.NewSimpleClientset(pvc)
			sb.k8s.CoreClient = clientset.CoreV1()

			_, err := sb.ExpandVolume(t.Context(), "workspace", resource.MustParse("30Gi"))
			require.ErrorIs(t, err, tc.wantError)
			require.Empty(t, clientset.Actions())
		})
	}
}

func TestSandbox_ExpandVolume_ReturnsPermissionError(t *testing.T) {
	cr, pvc := newVolumeExpansionTestObjects()
	sb := newVolumeExpansionTestSandbox(t, cr)
	clientset := fake.NewSimpleClientset(pvc)
	sb.k8s.CoreClient = clientset.CoreV1()

	clientset.PrependReactor("patch", "persistentvolumeclaims", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"}, pvc.Name, errors.New("patch denied"))
	})

	_, err := sb.ExpandVolume(t.Context(), "workspace", resource.MustParse("30Gi"))
	require.Error(t, err)
	require.True(t, k8serrors.IsForbidden(err))
	require.Len(t, clientset.Actions(), 2)
}

func TestSandbox_ExpandVolume_ReportsResizeProgress(t *testing.T) {
	for _, tc := range []struct {
		name       string
		capacity   string
		resize     corev1.ClaimResourceStatus
		conditions []corev1.PersistentVolumeClaimCondition
		complete   bool
	}{
		{name: "capacity unknown"},
		{name: "storage resize in progress", capacity: "30Gi", resize: corev1.PersistentVolumeClaimNodeResizeInProgress},
		{name: "storage resize infeasible", capacity: "30Gi", resize: corev1.PersistentVolumeClaimNodeResizeInfeasible},
		{
			name:     "filesystem resize pending",
			capacity: "30Gi",
			conditions: []corev1.PersistentVolumeClaimCondition{
				{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue},
			},
		},
		{
			name:     "completed",
			capacity: "32Gi",
			conditions: []corev1.PersistentVolumeClaimCondition{
				{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionFalse},
			},
			complete: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, pvc := newVolumeExpansionTestObjects()
			pvc.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("30Gi")
			if tc.capacity == "" {
				pvc.Status.Capacity = nil
			} else {
				pvc.Status.Capacity[corev1.ResourceStorage] = resource.MustParse(tc.capacity)
			}
			pvc.Status.AllocatedResourceStatuses = map[corev1.ResourceName]corev1.ClaimResourceStatus{corev1.ResourceStorage: tc.resize}
			pvc.Status.Conditions = tc.conditions
			sb := newVolumeExpansionTestSandbox(t, cr)
			clientset := fake.NewSimpleClientset(pvc)
			sb.k8s.CoreClient = clientset.CoreV1()

			result, err := sb.ExpandVolume(t.Context(), "workspace", resource.MustParse("20Gi"))
			require.NoError(t, err)
			require.Equal(t, "30Gi", result.RequestedCapacity.String())
			require.Equal(t, tc.resize, result.ResizeStatus)
			require.Equal(t, tc.conditions, result.Conditions)
			if tc.capacity == "" {
				require.Nil(t, result.ObservedCapacity)
			}
			require.Equal(t, tc.complete, result.IsComplete())
			require.Len(t, clientset.Actions(), 1)
			require.Equal(t, "get", clientset.Actions()[0].GetVerb())
		})
	}
}
