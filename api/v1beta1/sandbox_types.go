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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ConditionType is a type of condition for a resource.
//
// Terminology: a Sandbox has two distinct notions that are easy to confuse.
//   - "running" is a desired state expressed by the user via spec.operatingMode
//     (see SandboxOperatingModeRunning). It says the controller should create and
//     keep a backing Pod. It does not, by itself, mean the Pod is up yet.
//   - "readiness" is an observed state reported by the Ready condition
//     (see SandboxConditionReady). It becomes True only once the backing Pod is
//     actually Running and Ready with an assigned IP (and its Service exists, if
//     requested). Note there is deliberately no separate "Running" status
//     condition: whether the Pod is running is subsumed by Ready (an unready Pod
//     that is still starting reports Ready=False with reason DependenciesNotReady).
//
// Condition names and semantics follow the Kubernetes/Gateway API conventions for
// status conditions (abnormal-true vs. normal-true polarity, stable reason strings,
// observedGeneration) so consumers can reason about them uniformly. See the Gateway
// API condition guidelines as a model:
// https://gateway-api.sigs.k8s.io/geps/gep-1364/
type ConditionType string

func (c ConditionType) String() string { return string(c) }

const (
	// SandboxConditionSuspended reports progress of an administrative suspension.
	// While operatingMode is Suspended, Status is True once the backing Pod has been
	// terminated (reason PodTerminated), and False while the Pod is still terminating
	// (reason PodTerminating).
	// The condition is never removed: once the Sandbox runs again it reports False with
	// reason NotSuspended. Consumers should treat Ready as the authoritative signal.
	SandboxConditionSuspended ConditionType = "Suspended"
	// SandboxReasonSuspendedPodTerminated indicates the Suspended condition is True because the backing Pod has been terminated.
	SandboxReasonSuspendedPodTerminated = "PodTerminated"
	// SandboxReasonSuspendedPodNotTerminated indicates the pod has not been terminated yet.
	// Deprecated: Use SandboxReasonSuspendedPodTerminating instead.
	SandboxReasonSuspendedPodNotTerminated = "PodNotTerminated"
	// SandboxReasonSuspendedPodTerminating indicates the Suspended condition is False because the backing Pod is still terminating.
	SandboxReasonSuspendedPodTerminating = "PodTerminating"
	// SandboxReasonSuspendedPodNotOwned indicates the Suspended condition is False because a Pod exists with the Sandbox's name but is not owned by this Sandbox.
	SandboxReasonSuspendedPodNotOwned = "PodNotOwned"
	// SandboxReasonNotSuspended indicates the Suspended condition is False because the Sandbox is running.
	SandboxReasonNotSuspended = "NotSuspended"
	// SandboxReasonSuspendedPodStateUnknown indicates the Suspended condition is Unknown because reconciling the Pod failed, so its state cannot be determined.
	SandboxReasonSuspendedPodStateUnknown = "PodStateUnknown"

	// SandboxConditionReady summarizes whether the Sandbox is fully operational and
	// able to serve traffic. This is the observed "readiness" of the Sandbox, and is
	// distinct from the desired "running" state requested via spec.operatingMode: a
	// Sandbox with operatingMode Running is not Ready until its Pod actually comes up.
	// Status is True only when the backing Pod is in the Running phase with its Pod
	// Ready condition True and at least one pod IP assigned, and, when a Service is
	// required, that Service exists. A Service is required when it is explicitly
	// requested (see SandboxBlueprint.Service) or, for backward compatibility, when a
	// Service already exists even though one was not explicitly requested.
	// In all other states Status is False with a reason describing why: the Sandbox is
	// still provisioning (DependenciesNotReady), suspended (SandboxSuspended), its Pod
	// is terminating (PodTerminating) or terminal (PodSucceeded/PodFailed), it has
	// expired (SandboxExpired), or the controller hit an error (ReconcilerError).
	SandboxConditionReady ConditionType = "Ready"
	// SandboxReasonDependenciesReady is the Ready=True reason: the Pod (and Service, if
	// requested) are provisioned and the Pod reports Ready with an assigned IP.
	SandboxReasonDependenciesReady = "DependenciesReady"
	// SandboxReasonDependenciesNotReady is a Ready=False reason: the Sandbox is expected
	// to be running but its underlying dependencies (Pod and/or Service) are not fully
	// provisioned or not yet reporting Ready.
	SandboxReasonDependenciesNotReady = "DependenciesNotReady"
	// SandboxReasonReconcilerError is a Ready=False reason: reconciling a child
	// resource failed with an error that is not covered by a more specific reason.
	// The controller retries, so this is typically transient.
	SandboxReasonReconcilerError = "ReconcilerError"
	// SandboxReasonMultiplePods indicates the Sandbox cannot become ready because
	// more than one Pod is controlled by its UID and the controller cannot choose
	// a canonical stateful Pod safely.
	SandboxReasonMultiplePods = "MultiplePods"
	// SandboxReasonInvalidConfiguration is a Ready=False reason: reconciling a
	// child resource failed with a permanent apiserver validation error that
	// retrying cannot fix. The common trigger is a Sandbox name that yields a
	// derived Service name exceeding Kubernetes' 63-character limit (Sandbox and
	// Pod names may be up to 253 characters, but a Service name is a DNS-1035
	// label). The controller reports the failure here and stops requeuing instead
	// of hot-looping on a create that can never succeed; recreate the Sandbox with
	// a shorter name to resolve it.
	SandboxReasonInvalidConfiguration = "InvalidConfiguration"
	// SandboxReasonSuspended is a Ready=False reason: the Sandbox has been administratively
	// suspended (i.e., intentional action by the user to suspend the Sandbox).
	SandboxReasonSuspended = "SandboxSuspended"

	// SandboxConditionPodScheduled mirrors the backing Pod's PodScheduled
	// condition so consumers can see why a Sandbox is not scheduled (e.g.
	// Unschedulable, SchedulingGated) without reading the Pod. The Pod
	// condition's status, reason and message are copied through verbatim,
	// except when an unscheduled Pod is terminating (Status is False with
	// reason PodTerminating). The condition is never removed: while the
	// Sandbox has no backing Pod it reports False with reason PodAbsent, and
	// once the Sandbox has expired, False with reason SandboxExpired.
	SandboxConditionPodScheduled ConditionType = "PodScheduled"
	// SandboxReasonPodScheduled indicates the backing Pod has been scheduled
	// to a node. Used when the Pod's PodScheduled condition carries no reason
	// of its own (the scheduler sets none on success).
	SandboxReasonPodScheduled = "PodScheduled"
	// SandboxReasonPodSchedulingUnknown indicates the scheduling state cannot be
	// determined: the Pod has not reported PodScheduled yet, reports it without a
	// reason (and not True), or could not be read.
	SandboxReasonPodSchedulingUnknown = "PodSchedulingUnknown"
	// SandboxReasonPodTerminating indicates the backing Pod has a deletion
	// timestamp. Ready keeps it even after the Pod reaches Failed or Succeeded,
	// and Finished stays unchanged rather than reporting that phase. With
	// failedPodPolicy Recreate, the controller replaces a Failed Pod instead, so
	// Ready is DependenciesNotReady and Finished stays absent unless it was
	// already set.
	SandboxReasonPodTerminating = "PodTerminating"
	// SandboxReasonPodAbsent indicates the PodScheduled condition is False because
	// the Sandbox has no backing Pod, for example before the Pod is created, while
	// a failed Pod is replaced, or while the Sandbox is suspended. While the Sandbox
	// is suspended, a Pod with its name that it does not own counts as absent.
	SandboxReasonPodAbsent = "PodAbsent"

	// SandboxConditionFinished reports whether the backing Pod reached a terminal phase.
	// It is absent until the Pod first has Succeeded or Failed, and then set (Status
	// True) with the reason recording which. Once set, it is never removed. It keeps
	// its last value while the Sandbox is suspended, while its Pod is terminating, and
	// when a later Pod read fails. Otherwise it is False with reason NotFinished until
	// a later Pod finishes.
	SandboxConditionFinished ConditionType = "Finished"
	// SandboxReasonPodSucceeded indicates the backing Pod completed successfully.
	SandboxReasonPodSucceeded = "PodSucceeded"
	// SandboxReasonPodFailed indicates the backing Pod completed unsuccessfully.
	SandboxReasonPodFailed = "PodFailed"
	// SandboxReasonNotFinished indicates the Finished condition is False because the
	// Sandbox has no backing Pod or its Pod has not reached a terminal phase.
	SandboxReasonNotFinished = "NotFinished"

	// SandboxConditionDisruptionProtected reports whether the controller-managed
	// PodDisruptionBudget requested by spec.disruptionProtection is in place. It is
	// absent until the Sandbox first requests protection. Once set, it is never
	// removed.
	SandboxConditionDisruptionProtected ConditionType = "DisruptionProtected"
	// SandboxReasonDisruptionProtectionActive indicates the PodDisruptionBudget exists
	// and protection lasts until status.disruptionProtection.protectedUntil.
	SandboxReasonDisruptionProtectionActive = "Active"
	// SandboxReasonDisruptionProtectionExpired indicates the protection period ended and
	// the controller removed the PodDisruptionBudget.
	SandboxReasonDisruptionProtectionExpired = "Expired"
	// SandboxReasonDisruptionProtectionNotRequested indicates spec.disruptionProtection
	// is unset, so the controller keeps no PodDisruptionBudget.
	SandboxReasonDisruptionProtectionNotRequested = "NotRequested"
	// SandboxReasonDisruptionProtectionFailed indicates the controller could not
	// create or update the PodDisruptionBudget, for example because an unrelated
	// PodDisruptionBudget already has its name.
	SandboxReasonDisruptionProtectionFailed = "Failed"

	// SandboxReasonExpired is a Ready=False and PodScheduled=False reason: the Sandbox reached its shutdownTime.
	// Teardown of its underlying resources may still be pending (see Lifecycle).
	SandboxReasonExpired = "SandboxExpired"

	// SandboxPodNameAnnotation is the annotation used to track the pod name adopted from a warm pool.
	// Deprecated: New Sandboxes use their own name for the backing pod while non-empty legacy annotations may still be honored.
	SandboxPodNameAnnotation = "agents.x-k8s.io/pod-name"
	// SandboxTemplateRefAnnotation is the annotation used to track the sandbox template ref.
	SandboxTemplateRefAnnotation = "agents.x-k8s.io/sandbox-template-ref"
	// SandboxLaunchTypeLabel is the label used to track whether the Sandbox was cold-created or originated from a warm pool.
	SandboxLaunchTypeLabel = "agents.x-k8s.io/launch-type"
	// CreatedByLabel is the label used to track which component created the resource (e.g. client, controller, etc.).
	CreatedByLabel = "agents.x-k8s.io/created-by"
	// SandboxLaunchTypeCold indicates the Sandbox was cold-created.
	SandboxLaunchTypeCold = "cold"
	// SandboxLaunchTypeWarm indicates the Sandbox was pre-provisioned by or adopted from a SandboxWarmPool.
	SandboxLaunchTypeWarm = "warm"
	// DeprecatedSandboxPodTemplateHashLabel is the label used to track the pod template hash.
	// Deprecated: Use SandboxTemplateHashLabel instead.
	DeprecatedSandboxPodTemplateHashLabel = "agents.x-k8s.io/sandbox-pod-template-hash"
	// SandboxTemplateHashLabel is the label used to track the blueprint hash.
	SandboxTemplateHashLabel = "agents.x-k8s.io/sandbox-template-hash"
	// SandboxPropagatedLabelsAnnotation is the annotation used to track the labels explicitly propagated from sandbox spec to pod.
	SandboxPropagatedLabelsAnnotation = "agents.x-k8s.io/propagated-labels"
	// SandboxPropagatedAnnotationsAnnotation is the annotation used to track the annotations explicitly propagated from sandbox spec to pod.
	SandboxPropagatedAnnotationsAnnotation = "agents.x-k8s.io/propagated-annotations"
	// SandboxAdoptableLabel is the label used to authorize a Sandbox to adopt an existing unowned resource.
	SandboxAdoptableLabel = "agents.x-k8s.io/adoptable"
	// SandboxWarmPoolLabel is the label used to track the warm pool that owns the Sandbox.
	SandboxWarmPoolLabel = "agents.x-k8s.io/warm-pool-sandbox"
	// SandboxTemplateRefHashLabel identifies which SandboxTemplate a Sandbox originated from.
	SandboxTemplateRefHashLabel = "agents.x-k8s.io/sandbox-template-ref-hash"
	// SandboxNameHashLabel is the tracking label the controller stamps on every
	// Pod, Service and PVC it creates or adopts for a Sandbox, except retained
	// PVCs. Its value is the hash of the Sandbox name.
	SandboxNameHashLabel = "agents.x-k8s.io/sandbox-name-hash"
	// SandboxRetainedNameHashAnnotation replaces SandboxNameHashLabel on retained
	// PVCs, so that controllers without PVC retention support do not adopt them.
	// Its value is the hash of the Sandbox name.
	SandboxRetainedNameHashAnnotation = "agents.x-k8s.io/retained-sandbox-name-hash"
	// SandboxUIDLabel identifies the Sandbox incarnation backing a Pod.
	// Controller-managed Services select Pods using this label.
	SandboxUIDLabel = "agents.x-k8s.io/sandbox-uid"
)

type PodMetadata struct {
	// labels defines the map of string keys and values that can be used to organize and categorize
	// (scope and select) objects. May match selectors of replication controllers
	// and services.
	// More info: https://kubernetes.io/docs/concepts/overview/working-with-objects/labels
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// annotations is an unstructured key value map stored with a resource that may be
	// set by external tools to store and retrieve arbitrary metadata. They are not
	// queryable and should be preserved when modifying objects.
	// More info: https://kubernetes.io/docs/concepts/overview/working-with-objects/annotations
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

type EmbeddedObjectMetadata struct {
	// name is the pod volume name and the prefix of the PVC name, which is
	// named after the template and the Sandbox, joined by a hyphen. It can be at most 63 characters, the pod volume name limit.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Name string `json:"name,omitempty"`

	// labels defines the map of string keys and values that can be used to organize and categorize
	// (scope and select) objects. May match selectors of replication controllers
	// and services.
	// More info: https://kubernetes.io/docs/concepts/overview/working-with-objects/labels
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// annotations is an unstructured key value map stored with a resource that may be
	// set by external tools to store and retrieve arbitrary metadata. They are not
	// queryable and should be preserved when modifying objects.
	// More info: https://kubernetes.io/docs/concepts/overview/working-with-objects/annotations
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

type PodTemplate struct {
	// spec is the Pod's spec
	// +required
	Spec corev1.PodSpec `json:"spec"`

	// metadata is the Pod's metadata. Only labels and annotations are used.
	// +optional
	ObjectMeta PodMetadata `json:"metadata"`
}

// +kubebuilder:validation:XValidation:rule="has(self.metadata) && has(self.metadata.name) && size(self.metadata.name) > 0",message="metadata.name must not be empty"
type PersistentVolumeClaimTemplate struct {
	// metadata is the PVC's metadata.
	// +optional
	EmbeddedObjectMetadata `json:"metadata"`

	// spec is the PVC's spec
	// +required
	Spec corev1.PersistentVolumeClaimSpec `json:"spec"`
}

// PersistentVolumeClaimRetentionPolicyType describes how PVCs created from
// volumeClaimTemplates are handled when the owning Sandbox is deleted.
type PersistentVolumeClaimRetentionPolicyType string

const (
	// PersistentVolumeClaimRetentionPolicyDelete deletes PVCs when the Sandbox is deleted.
	PersistentVolumeClaimRetentionPolicyDelete PersistentVolumeClaimRetentionPolicyType = "Delete"
	// PersistentVolumeClaimRetentionPolicyRetain keeps PVCs when the Sandbox is deleted.
	PersistentVolumeClaimRetentionPolicyRetain PersistentVolumeClaimRetentionPolicyType = "Retain"
)

// PersistentVolumeClaimRetentionPolicy controls lifecycle of PVCs created from volumeClaimTemplates.
// Set whenDeleted to Retain to preserve PVC data after Sandbox deletion; users are
// responsible for deleting retained PVCs when they are no longer needed. When an
// existing Sandbox switches from Delete to Retain, the switch takes effect when the
// controller next reconciles it; deleting the Sandbox before that, or while the
// controller is unavailable, can leave the owner reference in place and allow
// garbage collection to delete the PVC. A SandboxClaim that takes a Sandbox from
// a warm pool whose SandboxTemplate sets Retain is such a switch.
//
// A retained PVC keeps its name. A new Sandbox with the same name in the same
// namespace, and a volumeClaimTemplates entry of the same name, mounts the
// retained PVC instead of creating one. If that Sandbox sets whenDeleted to
// Delete, it takes ownership of the PVC, and the PVC is deleted with it. If the
// Sandbox does not set this policy, the PVC stays unowned, because a downgrade
// to a controller without PVC retention support drops the policy from
// Sandboxes. To let such a Sandbox take ownership, label the PVC
// agents.x-k8s.io/adoptable=true. The Sandbox then takes ownership the next
// time the controller reconciles it. Delete a retained PVC before reusing its
// Sandbox's name if the new Sandbox must not see the old data.
//
// Retained PVCs carry the agents.x-k8s.io/retained-sandbox-name-hash
// annotation instead of the agents.x-k8s.io/sandbox-name-hash label, so that
// controllers without PVC retention support do not take ownership of them.
// PVCs retained by earlier versions keep the label until a Sandbox under
// Retain reconciles them. Until then, a Sandbox that does not use Retain takes
// ownership of them, as it does for any unowned PVC that carries its label.
type PersistentVolumeClaimRetentionPolicy struct {
	// whenDeleted controls whether PVCs created from volumeClaimTemplates are
	// deleted when the owning Sandbox is deleted. When set to Retain, PVCs are
	// orphaned and survive Sandbox deletion. Defaults to Delete for backward compatibility.
	// +kubebuilder:validation:Enum=Delete;Retain
	// +kubebuilder:default=Delete
	// +optional
	WhenDeleted PersistentVolumeClaimRetentionPolicyType `json:"whenDeleted,omitempty"`
}

// EffectiveWhenDeleted returns the configured PVC retention behavior, defaulting
// to Delete when the policy or its field is unset.
func (p *PersistentVolumeClaimRetentionPolicy) EffectiveWhenDeleted() PersistentVolumeClaimRetentionPolicyType {
	if p == nil || p.WhenDeleted == "" {
		return PersistentVolumeClaimRetentionPolicyDelete
	}
	return p.WhenDeleted
}

// SandboxOperatingMode defines the desired operational state of the Sandbox.
// +kubebuilder:validation:Enum=Running;Suspended
//
// It expresses intent ("running" vs. "suspended"), not observed status; whether the
// Sandbox has actually reached that state is reported by conditions (see
// SandboxConditionReady and SandboxConditionSuspended).
type SandboxOperatingMode string

const (
	// SandboxOperatingModeRunning indicates the Sandbox should be actively running:
	// the controller ensures a backing Pod (and Service, if requested) is created and
	// kept running. This is a desired-state declaration only; observed readiness is
	// reported separately by the Ready condition (see SandboxConditionReady), which
	// stays False until the Pod is actually Running and Ready.
	SandboxOperatingModeRunning SandboxOperatingMode = "Running"
	// SandboxOperatingModeSuspended indicates the Sandbox should be suspended: the
	// controller terminates the backing Pod while retaining the Sandbox object and its
	// volumes. Progress of the suspension is reported by the Suspended condition (see
	// SandboxConditionSuspended).
	SandboxOperatingModeSuspended SandboxOperatingMode = "Suspended"
)

// FailedPodPolicy controls behavior when the backing Pod reaches phase Failed.
// +kubebuilder:validation:Enum=Retain;Recreate
type FailedPodPolicy string

const (
	// FailedPodPolicyRetain leaves a Failed Pod in place and surfaces Finished=True.
	// This is the default.
	FailedPodPolicyRetain FailedPodPolicy = "Retain"
	// FailedPodPolicyRecreate deletes the controller-owned Failed Pod so a new one
	// is created. The Sandbox identity and any Sandbox-owned PVCs are retained.
	FailedPodPolicyRecreate FailedPodPolicy = "Recreate"
)

// NOTE: When adding, removing, or renaming a field in SandboxBlueprint,
// also update compareSandboxBlueprint() in extensions/controllers/sandboxwarmpool_controller.go
// so the SandboxWarmPool staleness check accounts for it. A field left out of that comparison
// is not tracked for drift, so warm sandboxes will not be detected as stale when it changes.

// SandboxBlueprint defines the configuration shared between Sandbox and SandboxTemplate.
// It deliberately excludes runtime-only fields (operatingMode, lifecycle).
type SandboxBlueprint struct {
	// podTemplate describes the pod that will be created in the sandbox.
	// Note: When provisioned via a SandboxTemplate (such as by a SandboxClaim or SandboxWarmPool),
	// if AutomountServiceAccountToken is not specified in the PodSpec, the controller defaults it
	// to false to ensure a secure-by-default environment.
	// Changes after creation:
	//   - On a Sandbox, labels and annotations in podTemplate.metadata are propagated to the
	//     existing Pod. Other changes do not affect a running Pod; they take effect when the
	//     controller next creates the Pod, for example after the Pod is deleted or the
	//     Sandbox is resumed.
	//   - On a SandboxTemplate, pod spec changes do not update existing Sandboxes directly.
	//     A SandboxWarmPool using Recreate deletes stale, unclaimed Sandboxes and creates
	//     replacements from the updated template. The pool also applies label and annotation
	//     changes in podTemplate.metadata to its unclaimed Sandboxes in place, and the Sandbox
	//     controller propagates them to the existing Pods. OnReplenish leaves unclaimed
	//     Sandboxes unchanged, even when they are stale. Claimed Sandboxes are never replaced.
	// +required
	PodTemplate PodTemplate `json:"podTemplate"`

	// volumeClaimTemplates is a list of claims that the sandbox pod is allowed to reference.
	// When creating a sandbox, PVCs will be created from these templates.
	// Every claim in this list must have at least one matching access mode with a provisioner volume.
	// Each PVC is named after the template and the Sandbox, joined by a hyphen. It is kept
	// while the Sandbox is suspended or retained after expiry, so a resumed Pod reattaches it
	// with its data. Under the default whenDeleted: Delete, the Sandbox owns each PVC and it is
	// garbage collected when the Sandbox object is deleted; under whenDeleted: Retain it is not
	// owned and outlives the Sandbox (see persistentVolumeClaimRetentionPolicy).
	// On a Sandbox this list is immutable after creation.
	// NOTE: This list is atomic. Updates to this field will replace the entire list rather than merging with existing entries.
	// Each entry must have a unique, non-empty metadata.name.
	// At most 128 entries: the cap only bounds the CEL cost of the uniqueness rule.
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:XValidation:rule="self.all(a, !has(a.metadata) || !has(a.metadata.name) || self.exists_one(b, has(b.metadata) && has(b.metadata.name) && b.metadata.name == a.metadata.name))",message="volumeClaimTemplates names must be unique"
	// +optional
	// +listType=atomic
	VolumeClaimTemplates []PersistentVolumeClaimTemplate `json:"volumeClaimTemplates,omitempty"`

	// persistentVolumeClaimRetentionPolicy controls lifecycle of PVCs created
	// from volumeClaimTemplates.
	// Defaults to Delete for backward compatibility.
	// A SandboxWarmPool creates its Sandboxes without this policy, so the PVCs of a
	// Sandbox that the pool removes before any SandboxClaim takes it are deleted.
	// A Sandbox that a SandboxClaim takes from a warm pool gets its SandboxTemplate's
	// policy at handover, or Retain if the template cannot be read then (with a
	// warning event on the claim); later template edits don't change a claimed Sandbox.
	// +optional
	PersistentVolumeClaimRetentionPolicy *PersistentVolumeClaimRetentionPolicy `json:"persistentVolumeClaimRetentionPolicy,omitempty"`

	// service controls whether the controller should automatically create a
	// headless Service for the Sandbox workload.
	// When unset, the controller preserves existing Services for backward
	// compatibility but does not create new ones. Set to true to enable or false
	// to explicitly disable and remove the Service.
	//nolint:kubeapilinter // Enum not used to avoid duplicating the Service API; field is not expected to extend (issue #746).
	// +optional
	Service *bool `json:"service,omitempty"`

	// failedPodPolicy controls what happens when the backing Pod enters phase Failed.
	// Retain (default): leave the Failed pod and surface Finished=True.
	// Recreate: delete the controller-owned Failed pod so a new one is created;
	// the Sandbox identity and any Sandbox-owned PVCs are retained.
	// Combined with restartPolicy Never and a container that always exits non-zero,
	// Recreate can recreate the Pod repeatedly; the controller applies Deployment-style
	// in-memory exponential backoff (5s, doubling up to 5m) between creates so a crash
	// loop cannot hot-loop the API server. Backoff resets after the replacement Pod has
	// been continuously observed Running for 10 minutes. Backoff state is not persisted
	// in status.
	// +kubebuilder:default=Retain
	// +optional
	FailedPodPolicy FailedPodPolicy `json:"failedPodPolicy,omitempty"`
}

// DisruptionProtection asks the controller to keep a PodDisruptionBudget for the
// Sandbox's Pod for a limited time. The PodDisruptionBudget blocks voluntary
// evictions, such as node drains, so a long-running tool call is not cut short.
// It does not stop involuntary disruptions such as node failure, spot
// interruption or a node group scale-in that ignores PodDisruptionBudgets.
type DisruptionProtection struct {
	// duration is how long the protection lasts. The period starts when the controller
	// first creates the PodDisruptionBudget, and the controller records its end in
	// status.disruptionProtection.protectedUntil. Changing duration afterwards does
	// not change that end time. To start a new period, remove disruptionProtection and
	// set it again. Must be greater than zero and at most 24h.
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s') && duration(self) <= duration('24h')",message="duration must be greater than 0s and at most 24h"
	// +required
	Duration metav1.Duration `json:"duration"`
}

// DisruptionProtectionStatus is the observed state of the disruption protection.
type DisruptionProtectionStatus struct {
	// protectedUntil is when the protection period ends. The controller sets it once,
	// when it first creates the PodDisruptionBudget, and keeps it after the period
	// ends so a later reconcile does not start a new period.
	// +optional
	ProtectedUntil *metav1.Time `json:"protectedUntil,omitempty"`
}

// SandboxSpec defines the desired state of Sandbox.
// volumeClaimTemplates is immutable after creation.
// +kubebuilder:validation:XValidation:rule="has(self.volumeClaimTemplates) == has(oldSelf.volumeClaimTemplates) && (!has(self.volumeClaimTemplates) || self.volumeClaimTemplates == oldSelf.volumeClaimTemplates)",message="volumeClaimTemplates is immutable"
type SandboxSpec struct {
	// The following markers will use OpenAPI v3 schema to validate the value
	// More info: https://book.kubebuilder.io/reference/markers/crd-validation.html

	// SandboxBlueprint defines the workload configuration shared with SandboxTemplate.
	// NOTE: Once a field is added here, it is promoted to both Sandbox and SandboxTemplate.
	// Since moving fields out is breaking, if unsure whether a new field should be shared,
	// define it in SandboxSpec (or SandboxTemplateSpec) first and promote it here later.
	SandboxBlueprint `json:",inline"`

	// Lifecycle defines when and how the sandbox should be shut down.
	// +optional
	Lifecycle `json:",inline"`

	// operatingMode specifies the desired operational state of the Sandbox:
	//   - Running (default): the controller keeps a backing Pod running.
	//   - Suspended: the controller terminates the backing Pod but retains the
	//     Sandbox object and its volumes so it can later be resumed. Resuming creates a new
	//     Pod from the current podTemplate that reattaches the retained volumes.
	// This field declares intent only. The observed readiness of the Sandbox is
	// reported by the Ready condition, and the progress of a suspension by the
	// Suspended condition; a Sandbox in Running mode is not Ready until its Pod is
	// actually up (see SandboxConditionReady).
	// Defaults to Running if not specified.
	// +kubebuilder:default=Running
	// +optional
	OperatingMode SandboxOperatingMode `json:"operatingMode,omitempty"`

	// disruptionProtection makes the controller create a PodDisruptionBudget that
	// selects only this Sandbox's Pod and requires it to stay available, for the
	// requested duration. The controller removes the PodDisruptionBudget when the period
	// ends, when this field is removed, and when the Sandbox expires or is deleted.
	// Progress is reported by the DisruptionProtected condition and
	// status.disruptionProtection.
	// +optional
	DisruptionProtection *DisruptionProtection `json:"disruptionProtection,omitempty"`
}

// ShutdownPolicy describes the policy for deleting the Sandbox when it expires.
// +kubebuilder:validation:Enum=Delete;Retain
type ShutdownPolicy string

const (
	// ShutdownPolicyDelete deletes the Sandbox when expired.
	ShutdownPolicyDelete ShutdownPolicy = "Delete"

	// ShutdownPolicyRetain keeps the Sandbox when expired (Status will show Expired).
	ShutdownPolicyRetain ShutdownPolicy = "Retain"
)

// Lifecycle defines the lifecycle management for the Sandbox.
type Lifecycle struct {
	// shutdownTime is the absolute time at which the Sandbox expires. When the current
	// time reaches shutdownTime, the controller tears down the underlying resources
	// (Pod and Service) and then applies shutdownPolicy to the Sandbox object itself.
	// If unset, the Sandbox never expires and lives until it is explicitly deleted.
	// +kubebuilder:validation:Format="date-time"
	// +optional
	ShutdownTime *metav1.Time `json:"shutdownTime,omitempty"`

	// shutdownPolicy determines what happens to the Sandbox object itself when it expires
	// (i.e. when shutdownTime is reached). The underlying resources (Pod, Service) are
	// always deleted on expiry regardless of this policy; shutdownPolicy governs only the
	// Sandbox object:
	//   - Retain (default): the Sandbox object is kept after its resources are torn down.
	//     Its live status fields are cleared and a Ready=False condition with reason
	//     SandboxExpired is set so the expiry is observable.
	//   - Delete: the Sandbox object is deleted once its underlying resources are removed.
	// This field has no effect while shutdownTime is unset, since the Sandbox never expires.
	// +kubebuilder:default=Retain
	// +optional
	ShutdownPolicy *ShutdownPolicy `json:"shutdownPolicy,omitempty"`
}

// SandboxStatus defines the observed state of Sandbox.
type SandboxStatus struct {
	// serviceFQDN that is valid for default cluster settings
	// The domain defaults to cluster.local but is configurable via the controller's --cluster-domain flag.
	// +optional
	ServiceFQDN string `json:"serviceFQDN,omitempty"`

	// service is the name of the headless Service created for this Sandbox. It is empty
	// when no Service exists for the Sandbox (for example when spec.service is false, or
	// unset with no pre-existing Service). See serviceFQDN for the fully qualified
	// in-cluster DNS name of this Service.
	// +optional
	Service string `json:"service,omitempty"`

	// conditions defines the status conditions array
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// selector is the label selector for pods.
	// +optional
	LabelSelector string `json:"selector,omitempty"`

	// podIPs are the IP addresses of the underlying pod.
	// A pod may have multiple IPs in dual-stack clusters.
	// This field is populated only while a backing pod exists. It is cleared whenever
	// the pod is absent, for example when the Sandbox is suspended
	// (operatingMode: Suspended) or before the pod has been created.
	// +optional
	PodIPs []string `json:"podIPs,omitempty"`

	// nodeName is the name of the node where the underlying pod is scheduled.
	// Like podIPs, it is cleared whenever the pod is absent (e.g. while suspended).
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// disruptionProtection reports the period of the PodDisruptionBudget requested
	// by spec.disruptionProtection. It is cleared when that field is removed.
	// +optional
	DisruptionProtection *DisruptionProtectionStatus `json:"disruptionProtection,omitempty"`
}

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=sandbox
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].reason"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:printcolumn:name="IP",type="string",JSONPath=".status.podIPs[0]",priority=1
// +kubebuilder:printcolumn:name="Node",type="string",JSONPath=".status.nodeName",priority=1
// +kubebuilder:printcolumn:name="Controller",type="string",JSONPath=".metadata.ownerReferences[?(@.controller==true)].kind",priority=1
// +kubebuilder:storageversion
// +kubebuilder:validation:XValidation:rule="!has(self.spec.service) || !self.spec.service || size(self.metadata.name) <= 63",message="metadata.name must not exceed 63 characters when spec.service is true"
// Sandbox is the Schema for the sandboxes API.
type Sandbox struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of Sandbox
	// +required
	Spec SandboxSpec `json:"spec"`

	// status defines the observed state of Sandbox
	// +optional
	Status SandboxStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// SandboxList contains a list of Sandbox.
type SandboxList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Sandbox `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &Sandbox{}, &SandboxList{})
		return nil
	})
}
