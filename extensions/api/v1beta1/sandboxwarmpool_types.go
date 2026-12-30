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

package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// NOTE: json tags are required. Any new fields you add must have json tags for the fields to be serialized.
// Important: Run "make" to regenerate code after modifying this file

const (
	// TemplateRefField is the field used for indexing SandboxWarmPools by their template reference name.
	// Warning: This path must exactly match the JSON tag path of SandboxWarmPoolSpec.TemplateRef.Name.
	// If the JSON tags are changed, this constant must be updated to avoid indexer failures.
	TemplateRefField = ".spec.sandboxTemplateRef.name"
)

// SandboxTemplateRef references a SandboxTemplate.
type SandboxTemplateRef struct {
	// name of the SandboxTemplate
	// +required
	Name string `json:"name"`
}

// SandboxWarmPoolSpec defines the desired state of SandboxWarmPool.
type SandboxWarmPoolSpec struct {
	// replicas is the desired number of sandboxes in the pool.
	// This field is controlled by an HPA if specified.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	Replicas *int32 `json:"replicas,omitempty"`

	// sandboxTemplateRef - name of the SandboxTemplate to be used for creating a Sandbox
	// Warning: Any change to the json tag "sandboxTemplateRef" must be synchronized with the TemplateRefField constant.
	// +required
	TemplateRef SandboxTemplateRef `json:"sandboxTemplateRef,omitempty"`

	// updateStrategy controls how the pool replaces its stale sandboxes. A sandbox is
	// considered stale when the effective SandboxBlueprint derived from the referenced
	// SandboxTemplate (or the sandboxTemplateRef name) changes; metadata-only edits
	// (annotations or labels) do not make a sandbox stale and never trigger replacement.
	// It applies only to sandboxes still owned by the pool (i.e. unclaimed). Once a sandbox
	// is claimed by a SandboxClaim, ownership transfers to the claim and the pool no longer
	// manages or replaces it.
	// Defaults to OnReplenish.
	// +optional
	UpdateStrategy *SandboxWarmPoolUpdateStrategy `json:"updateStrategy,omitempty"`

	// readinessGracePeriodSeconds is how long a sandbox in this pool may stay
	// non-Ready before the controller treats it as stuck and replaces it. The
	// period is counted from the later of the sandbox's creation and its Pod
	// being scheduled, not from when it last lost readiness. A sandbox whose Pod
	// is unschedulable or waiting on scheduling gates is held rather than
	// replaced. Pools backed by slow-starting runtimes generally
	// need a longer grace period than pools backed by fast ones.
	// If unset, the controller-level value is used (the
	// --sandbox-warm-pool-readiness-grace-period flag or the controller
	// ConfigMap), which defaults to 300 seconds.
	// Changing this field does not mark existing sandboxes stale. Shortening it
	// can still replace a non-Ready sandbox that is already older than the new
	// value.
	// The minimum is 30 seconds: a shorter period would delete members before
	// they could start, and the pool would keep recreating them.
	// +kubebuilder:validation:Minimum=30
	// +optional
	ReadinessGracePeriodSeconds *int32 `json:"readinessGracePeriodSeconds,omitempty"`

	// minReadySeconds is the minimum number of seconds for which a newly Ready
	// warm pool sandbox must remain Ready before it is considered available
	// during a RollingUpdate (allowing stale sandboxes to be deleted and
	// preferring fresh sandboxes over stabilized stale stock during claim adoption).
	// Defaults to 0 (a sandbox is considered available as soon as it is Ready).
	// +kubebuilder:validation:Minimum=0
	// +optional
	MinReadySeconds *int32 `json:"minReadySeconds,omitempty"`
}

// SandboxWarmPoolUpdateStrategyType is a string enumeration type that enumerates
// all possible update strategies for the SandboxWarmPool controller.
// +kubebuilder:validation:Enum=Recreate;OnReplenish;RollingUpdate
type SandboxWarmPoolUpdateStrategyType string

const (
	// RecreateSandboxWarmPoolUpdateStrategyType deletes stale unclaimed sandboxes immediately
	// so the pool only holds fresh sandboxes matching the current template. Already-claimed
	// sandboxes are never touched.
	// Note: This applies to changes in the template's SandboxBlueprint only. Changes to annotations, labels, or template-level policies do not trigger recreate.
	// Edits to podTemplate labels and annotations reach unclaimed sandboxes in place instead. The
	// pool resets their podTemplate labels and annotations to match the template, dropping any
	// set directly on those sandboxes. The Sandbox controller applies them to the existing Pods
	// without restarting them. Edits that only matter at Pod creation, such as an annotation an
	// admission webhook reads, take effect only on new Pods.
	RecreateSandboxWarmPoolUpdateStrategyType SandboxWarmPoolUpdateStrategyType = "Recreate"
	// OnReplenishSandboxWarmPoolUpdateStrategyType leaves stale unclaimed sandboxes in place.
	// A stale sandbox is only replaced with a fresh one when it is manually deleted, or when it
	// is claimed by a SandboxClaim (which removes it from the pool and triggers replenishment).
	// It does not apply podTemplate label and annotation edits to existing unclaimed sandboxes.
	// Already-claimed sandboxes are never touched.
	OnReplenishSandboxWarmPoolUpdateStrategyType SandboxWarmPoolUpdateStrategyType = "OnReplenish"
	// RollingUpdateSandboxWarmPoolUpdateStrategyType incrementally replaces stale unclaimed
	// sandboxes with fresh ones matching the current template while preserving warm availability
	// according to rollingUpdate.maxSurge and rollingUpdate.maxUnavailable. Already-claimed
	// sandboxes are never touched.
	// Note: Replacement applies to changes in the template's SandboxBlueprint only. Changes to
	// annotations, labels, or template-level policies do not trigger replacement. Edits to
	// podTemplate labels and annotations reach non-stale unclaimed sandboxes in place instead,
	// matching Recreate: the pool resets their podTemplate labels and annotations to match the
	// template, dropping any set directly on those sandboxes, and the Sandbox controller applies
	// them to the existing Pods without restarting them. Edits that only matter at Pod creation,
	// such as an annotation an admission webhook reads, take effect only on new Pods.
	RollingUpdateSandboxWarmPoolUpdateStrategyType SandboxWarmPoolUpdateStrategyType = "RollingUpdate"
)

// SandboxWarmPoolUpdateStrategy defines the update strategy for the SandboxWarmPool.
// +kubebuilder:validation:XValidation:rule="(has(self.type) && self.type == 'RollingUpdate') || !has(self.rollingUpdate)",message="rollingUpdate may only be specified when type is RollingUpdate"
type SandboxWarmPoolUpdateStrategy struct {
	// type indicates the type of the SandboxWarmPoolUpdateStrategy.
	// Default is OnReplenish.
	// +kubebuilder:default=OnReplenish
	// +optional
	Type SandboxWarmPoolUpdateStrategyType `json:"type,omitempty"`

	// rollingUpdate specifies parameters used to control the desired behavior
	// of a rolling update. Only valid when type is RollingUpdate.
	// +optional
	RollingUpdate *RollingUpdateSandboxWarmPool `json:"rollingUpdate,omitempty"`
}

// RollingUpdateSandboxWarmPool controls the desired behavior of a rolling update.
// +kubebuilder:validation:XValidation:rule="!((!has(self.maxUnavailable) || (type(self.maxUnavailable) == int ? self.maxUnavailable == 0 : self.maxUnavailable == '0%')) && (has(self.maxSurge) && (type(self.maxSurge) == int ? self.maxSurge == 0 : self.maxSurge == '0%')))",message="maxUnavailable and maxSurge cannot both be 0"
type RollingUpdateSandboxWarmPool struct {
	// maxUnavailable is the maximum number of sandboxes that can be unavailable
	// during the update. Value can be an absolute number (ex: 5) or a percentage
	// of desired replicas (ex: 10%). Absolute number is calculated from percentage
	// by rounding down. This cannot be 0 if maxSurge is 0; if both maxSurge and
	// maxUnavailable resolve to 0 for a positive desired replica count (for example,
	// maxSurge: 0 with a small percentage that rounds down to 0), the controller
	// clamps effective maxUnavailable to 1 to prevent rollout deadlock.
	// Defaults to 0 so warm capacity is preserved during rollouts.
	// +optional
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:validation:XValidation:rule="type(self) == int ? (self >= 0 && self <= 2147483647) : self.matches('^(100|[1-9]?[0-9])%$')",message="maxUnavailable must be an int32 >= 0 or a percentage between 0% and 100%"
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// maxSurge is the maximum number of sandboxes that can be created above the
	// desired number of replicas during a rolling update. Value can be an absolute
	// number (ex: 5) or a percentage of desired replicas (ex: 25%). Absolute number
	// is calculated from percentage by rounding up. This cannot be 0 if maxUnavailable is 0.
	// Defaults to 25%.
	// +optional
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:validation:XValidation:rule="type(self) == int ? (self >= 0 && self <= 2147483647) : self.matches('^(0|[1-9][0-9]{0,8})%$')",message="maxSurge must be an int32 >= 0 or a non-negative percentage up to 999999999%"
	MaxSurge *intstr.IntOrString `json:"maxSurge,omitempty"`
}

// SandboxWarmPoolStatus defines the observed state of SandboxWarmPool.
type SandboxWarmPoolStatus struct {
	// replicas is the total number of sandboxes in the pool.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// readyReplicas is the total number of sandboxes in the pool that are in a ready state.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// updatedReplicas is the total number of active, pool-owned sandboxes that
	// match the referenced SandboxTemplate (both template reference identity and
	// effective SandboxBlueprint, i.e., non-stale per isSandboxStale).
	// Nil when member listing or effective template resolution fails (unknown);
	// explicit 0 when resolved and no active members match.
	// +optional
	// +kubebuilder:validation:Minimum=0
	UpdatedReplicas *int32 `json:"updatedReplicas,omitempty"`

	// updatedReadyReplicas is the total number of active, pool-owned sandboxes
	// that match the referenced SandboxTemplate (both template reference identity
	// and effective SandboxBlueprint, i.e., non-stale per isSandboxStale) and are
	// in a ready state.
	// Nil when member listing or effective template resolution fails (unknown);
	// explicit 0 when resolved and no active ready members match.
	// +optional
	// +kubebuilder:validation:Minimum=0
	UpdatedReadyReplicas *int32 `json:"updatedReadyReplicas,omitempty"`

	// selector is the label selector used to find the pods in the pool.
	// +optional
	Selector string `json:"selector,omitempty"`

	// observedGeneration is the most recent generation observed by the controller.
	// It corresponds to the SandboxWarmPool's metadata.generation, which is bumped
	// on spec mutations such as replicas changes. Note that SandboxTemplate content
	// changes do not bump the pool's generation, so this does not track template
	// rollout progress.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:resource:scope=Namespaced,shortName=swp
// +kubebuilder:printcolumn:name="Ready",type="integer",JSONPath=".status.readyReplicas"
// +kubebuilder:printcolumn:name="Desired",type="integer",JSONPath=".spec.replicas"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:printcolumn:name="Template",type="string",JSONPath=".spec.sandboxTemplateRef.name",priority=1
// +kubebuilder:storageversion
// SandboxWarmPool is the Schema for the sandboxwarmpools API.
type SandboxWarmPool struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of SandboxWarmPool
	// +required
	Spec SandboxWarmPoolSpec `json:"spec"`

	// status defines the observed state of SandboxWarmPool
	// +optional
	Status SandboxWarmPoolStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// SandboxWarmPoolList contains a list of SandboxWarmPool.
type SandboxWarmPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxWarmPool `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &SandboxWarmPool{}, &SandboxWarmPoolList{})
		return nil
	})
}
