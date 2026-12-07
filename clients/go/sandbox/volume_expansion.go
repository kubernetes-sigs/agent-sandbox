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
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

// Formats like BinarySI and the Kubernetes parser can materialize powers of
// ten. Bound that implicit expansion while allowing practical storage sizes.
const maxVolumeExpansionExponent = 100

type decimalCapacity struct {
	sign     int
	mantissa string
	exponent int64
}

func exactDecimalCapacity(quantity resource.Quantity) decimalCapacity {
	decimal := quantity.AsDec()
	sign := decimal.Sign()
	if sign == 0 {
		return decimalCapacity{}
	}
	digits := strings.TrimPrefix(decimal.UnscaledBig().String(), "-")
	mantissa := strings.TrimRight(digits, "0")
	// Widen the scale before negating it or accounting for trailing zeros.
	exponent := int64(len(digits)-len(mantissa)) - int64(decimal.Scale())
	return decimalCapacity{sign: sign, mantissa: mantissa, exponent: exponent}
}

func (capacity decimalCapacity) compare(other decimalCapacity) int {
	if capacity.sign != other.sign {
		return cmp.Compare(capacity.sign, other.sign)
	}
	magnitude := int64(len(capacity.mantissa)) + capacity.exponent
	otherMagnitude := int64(len(other.mantissa)) + other.exponent
	order := cmp.Compare(magnitude, otherMagnitude)
	if order == 0 {
		// At equal magnitude, lexicographic order works because neither
		// mantissa has trailing zeros. No rescaling is needed.
		order = strings.Compare(capacity.mantissa, other.mantissa)
	}
	return capacity.sign * order
}

// VolumeExpansionResult reports the requested storage and the capacity and
// resize status Kubernetes returned for the PVC.
type VolumeExpansionResult struct {
	// RequestedCapacity is the effective storage request on the PVC.
	RequestedCapacity resource.Quantity
	// ObservedCapacity is nil until the PVC reports a storage capacity.
	ObservedCapacity *resource.Quantity
	// ResizeStatus is the allocated resource status for storage, when reported.
	ResizeStatus corev1.ClaimResourceStatus
	// Conditions contains the PVC conditions, including resize progress and errors.
	Conditions []corev1.PersistentVolumeClaimCondition
}

// IsComplete reports whether the PVC has reached its effective requested
// capacity and reports no active resize or resize error.
func (r VolumeExpansionResult) IsComplete() bool {
	if r.ObservedCapacity == nil || r.ResizeStatus != "" {
		return false
	}
	if exactDecimalCapacity(*r.ObservedCapacity).compare(exactDecimalCapacity(r.RequestedCapacity)) < 0 {
		return false
	}
	for _, condition := range r.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case corev1.PersistentVolumeClaimResizing, corev1.PersistentVolumeClaimFileSystemResizePending,
			corev1.PersistentVolumeClaimControllerResizeError, corev1.PersistentVolumeClaimNodeResizeError:
			return false
		}
	}
	return true
}

// ExpandVolume requests a storage increase for a named volume claim template
// on the Sandbox resolved by Open and returns the PVC state after submission.
// The original SandboxClaim must still control the Sandbox.
// Calling again with a target at or below the PVC's current request reads its
// progress without updating it.
// If that PVC is deleted, its replacement uses the size in the Sandbox's
// volume claim template.
//
// The caller needs permission to get the Sandbox and get and patch the PVC.
// Kubernetes and the storage driver apply the expansion asynchronously.
func (s *Sandbox) ExpandVolume(ctx context.Context, templateName string, target resource.Quantity) (VolumeExpansionResult, error) {
	if templateName == "" || target.Sign() <= 0 {
		return VolumeExpansionResult{}, fmt.Errorf("%s: ExpandVolume requires a volume claim template name and a positive capacity", s.errPrefix())
	}

	// A Quantity constructed in code can serialize to a different number when
	// its scale is outside the range of its format. Check the exact decimal
	// value before formatting, then verify the wire value without rescaling.
	targetCapacity := exactDecimalCapacity(target)
	if targetCapacity.exponent < int64(resource.Nano) {
		return VolumeExpansionResult{}, fmt.Errorf("%s: target capacity cannot be represented exactly in its Kubernetes quantity format", s.errPrefix())
	}
	if targetCapacity.exponent > maxVolumeExpansionExponent {
		return VolumeExpansionResult{}, fmt.Errorf("%s: target capacity exponent exceeds %d", s.errPrefix(), maxVolumeExpansionExponent)
	}
	storageRequest := target.String()
	wireTarget, err := resource.ParseQuantity(storageRequest)
	if err != nil {
		return VolumeExpansionResult{}, fmt.Errorf("%s: parse encoded target capacity: %w", s.errPrefix(), err)
	}
	if targetCapacity != exactDecimalCapacity(wireTarget) {
		return VolumeExpansionResult{}, fmt.Errorf("%s: target capacity cannot be represented exactly in its Kubernetes quantity format", s.errPrefix())
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer s.registerLifecycleCancel(cancel)()
	if err := s.acquireLifecycle(ctx); err != nil {
		return VolumeExpansionResult{}, err
	}
	defer func() { <-s.lifecycleSem }()

	s.mu.Lock()
	name, uid, claimUID := s.sandboxName, s.sandboxUID, s.claimUID
	s.mu.Unlock()
	if name == "" || uid == "" {
		return VolumeExpansionResult{}, fmt.Errorf("%s: %w: ExpandVolume needs a sandbox resolved by Open", s.errPrefix(), ErrNotReady)
	}
	if claimUID == "" {
		return VolumeExpansionResult{}, fmt.Errorf("%s: %w: ExpandVolume needs the original SandboxClaim UID", s.errPrefix(), ErrNotReady)
	}
	if s.k8s.CoreClient == nil {
		return VolumeExpansionResult{}, fmt.Errorf("%s: ExpandVolume needs a Kubernetes core client", s.errPrefix())
	}

	ctx, span := startSpan(ctx, s.tracer, s.traceServiceName, "expand_volume")
	defer span.End()

	pvcName := templateName + "-" + name
	claims := s.k8s.CoreClient.PersistentVolumeClaims(s.opts.Namespace)
	claimKind := extv1beta1.GroupVersion.WithKind(extv1beta1.SandboxClaimKind).GroupKind()
	sandboxKind := sandboxv1beta1.GroupVersion.WithKind("Sandbox").GroupKind()
	var pvcUID types.UID
	var current *corev1.PersistentVolumeClaim
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		cr, err := s.readSandboxCR(ctx, name)
		if err != nil {
			return err
		}
		if err := sandboxIdentityFailure(cr, uid); err != nil {
			return err
		}
		claimOwner := metav1.GetControllerOf(cr)
		if claimOwner == nil || claimOwner.UID != claimUID || schema.FromAPIVersionAndKind(claimOwner.APIVersion, claimOwner.Kind).GroupKind() != claimKind {
			return fmt.Errorf("%w: Sandbox %q is no longer controlled by the original SandboxClaim", ErrSandboxDeleted, name)
		}
		if !slices.ContainsFunc(cr.Spec.VolumeClaimTemplates, func(template sandboxv1beta1.PersistentVolumeClaimTemplate) bool {
			return template.Name == templateName
		}) {
			return fmt.Errorf("no volume claim template %q", templateName)
		}

		pvc, err := claims.Get(ctx, pvcName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		owner := metav1.GetControllerOf(pvc)
		if owner == nil || owner.UID != uid || schema.FromAPIVersionAndKind(owner.APIVersion, owner.Kind).GroupKind() != sandboxKind {
			return fmt.Errorf("PVC is not controlled by sandbox %q (UID %s)", name, uid)
		}
		if pvc.DeletionTimestamp != nil {
			return fmt.Errorf("PVC is terminating")
		}
		if pvc.UID == "" || (pvcUID != "" && pvc.UID != pvcUID) {
			return fmt.Errorf("PVC identity changed or could not be verified")
		}
		pvcUID = pvc.UID

		currentCapacity := exactDecimalCapacity(pvc.Spec.Resources.Requests[corev1.ResourceStorage])
		if targetCapacity.compare(currentCapacity) > 0 {
			if pvc.ResourceVersion == "" {
				return fmt.Errorf("PVC has no resource version")
			}
			// A concurrent write changes the resource version, so even a
			// request that would be a valid decrease cannot replace it.
			patch, err := json.Marshal(map[string]any{
				"metadata": map[string]string{"uid": string(pvcUID), "resourceVersion": pvc.ResourceVersion},
				"spec": map[string]any{
					"resources": map[string]any{
						"requests": map[corev1.ResourceName]string{corev1.ResourceStorage: storageRequest},
					},
				},
			})
			if err != nil {
				return err
			}
			pvc, err = claims.Patch(ctx, pvcName, types.MergePatchType, patch, metav1.PatchOptions{})
			if err != nil {
				return err
			}
		}
		current = pvc
		return nil
	})
	if err != nil {
		recordError(span, err)
		return VolumeExpansionResult{}, fmt.Errorf("%s: expand PVC %q: %w", s.errPrefix(), pvcName, err)
	}

	result := VolumeExpansionResult{
		RequestedCapacity: current.Spec.Resources.Requests[corev1.ResourceStorage],
		ResizeStatus:      current.Status.AllocatedResourceStatuses[corev1.ResourceStorage],
		Conditions:        current.Status.Conditions,
	}
	if capacity, ok := current.Status.Capacity[corev1.ResourceStorage]; ok {
		result.ObservedCapacity = &capacity
	}
	return result, nil
}
