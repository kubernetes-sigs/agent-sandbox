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

// SandboxClaimDefaults defines lifecycle defaults for newly provisioned claims.
// +kubebuilder:validation:XValidation:rule="!has(self.shutdownPolicy) || has(self.ttlSecondsAfterCreated)",message="shutdownPolicy requires ttlSecondsAfterCreated"
type SandboxClaimDefaults struct {
	// ttlSecondsAfterCreated limits claim lifetime from its creation time.
	// The controller snapshots this default before provisioning a claim without
	// an explicit shutdownTime. Later pool changes do not modify this deadline.
	// Expiration deletes the backing resources, including Sandbox-owned
	// persistent volume claims and their data where
	// the storage reclaim policy deletes the volume.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TTLSecondsAfterCreated *int32 `json:"ttlSecondsAfterCreated,omitempty"`

	// shutdownPolicy controls whether expiry also deletes the Claim record.
	// It requires ttlSecondsAfterCreated and defaults to Retain.
	// A Claim with its own lifecycle uses that lifecycle's shutdownPolicy
	// instead, which the Claim API defaults to Retain.
	// The controller freezes this pool policy together with the deadline.
	// +optional
	ShutdownPolicy ShutdownPolicy `json:"shutdownPolicy,omitempty"`
}

// SandboxWarmPoolSpec defines the desired state of SandboxWarmPool.
type SandboxWarmPoolSpec struct {
	// claimDefaults applies only to claims without an explicit shutdownTime.
	// Existing assigned claims are not retroactively given a deadline.
	// +optional
	ClaimDefaults *SandboxClaimDefaults `json:"claimDefaults,omitempty"`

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
}

// SandboxWarmPoolUpdateStrategyType is a string enumeration type that enumerates
// all possible update strategies for the SandboxWarmPool controller.
// +kubebuilder:validation:Enum=Recreate;OnReplenish
type SandboxWarmPoolUpdateStrategyType string

const (
	// RecreateSandboxWarmPoolUpdateStrategyType deletes stale unclaimed sandboxes immediately
	// so the pool only holds fresh sandboxes matching the current template. Already-claimed
	// sandboxes are never touched.
	// Note: This applies to changes in the template's SandboxBlueprint only. Changes to annotations, labels, or template-level policies do not trigger recreate.
	// When the SandboxBlueprint changes, the pool resets the podTemplate labels and annotations of
	// its unclaimed sandboxes to match, dropping any set directly on those sandboxes. The Sandbox
	// controller applies them to the existing Pods without restarting them. Edits that only matter
	// at Pod creation, such as an annotation an admission webhook reads, take effect only on new Pods.
	RecreateSandboxWarmPoolUpdateStrategyType SandboxWarmPoolUpdateStrategyType = "Recreate"
	// OnReplenishSandboxWarmPoolUpdateStrategyType leaves stale unclaimed sandboxes in place.
	// A stale sandbox is only replaced with a fresh one when it is manually deleted, or when it
	// is claimed by a SandboxClaim (which removes it from the pool and triggers replenishment).
	// It does not apply podTemplate label and annotation edits to existing unclaimed sandboxes.
	// Already-claimed sandboxes are never touched.
	OnReplenishSandboxWarmPoolUpdateStrategyType SandboxWarmPoolUpdateStrategyType = "OnReplenish"
)

// SandboxWarmPoolUpdateStrategy defines the update strategy for the SandboxWarmPool.
type SandboxWarmPoolUpdateStrategy struct {
	// type indicates the type of the SandboxWarmPoolUpdateStrategy.
	// Default is OnReplenish.
	// +kubebuilder:default=OnReplenish
	// +optional
	Type SandboxWarmPoolUpdateStrategyType `json:"type,omitempty"`
}

// SandboxWarmPoolStatus defines the observed state of SandboxWarmPool.
type SandboxWarmPoolStatus struct {
	// replicas is the total number of sandboxes in the pool.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// readyReplicas is the total number of sandboxes in the pool that are in a ready state.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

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
// +kubebuilder:printcolumn:name="Template",type="string",JSONPath=".spec.sandboxTemplateRef.name",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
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
