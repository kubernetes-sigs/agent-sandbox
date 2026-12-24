# API Reference

## Packages
- [agents.x-k8s.io/v1beta1](#agentsx-k8siov1beta1)
- [extensions.agents.x-k8s.io/v1beta1](#extensionsagentsx-k8siov1beta1)


## agents.x-k8s.io/v1beta1

Package v1beta1 contains API Schema definitions for the agents v1beta1 API group


Package v1beta1 contains API Schema definitions for the agents v1beta1 API group.

### Resource Types
- [Sandbox](#sandbox)





#### EmbeddedObjectMetadata







_Appears in:_
- [PersistentVolumeClaimTemplate](#persistentvolumeclaimtemplate)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | name is the pod volume name and the prefix of the PVC name, which is<br />named after the template and the Sandbox, joined by a hyphen. It can be at most 63 characters, the pod volume name limit. |  | MaxLength: 63 <br />Optional: \{\} <br /> |
| `labels` _object (keys:string, values:string)_ | labels defines the map of string keys and values that can be used to organize and categorize<br />(scope and select) objects. May match selectors of replication controllers<br />and services.<br />More info: https://kubernetes.io/docs/concepts/overview/working-with-objects/labels |  | Optional: \{\} <br /> |
| `annotations` _object (keys:string, values:string)_ | annotations is an unstructured key value map stored with a resource that may be<br />set by external tools to store and retrieve arbitrary metadata. They are not<br />queryable and should be preserved when modifying objects.<br />More info: https://kubernetes.io/docs/concepts/overview/working-with-objects/annotations |  | Optional: \{\} <br /> |


#### FailedPodPolicy

_Underlying type:_ _string_

FailedPodPolicy controls behavior when the backing Pod reaches phase Failed.

_Validation:_
- Enum: [Retain Recreate]

_Appears in:_
- [SandboxBlueprint](#sandboxblueprint)
- [SandboxSpec](#sandboxspec)
- [SandboxTemplateSpec](#sandboxtemplatespec)

| Field | Description |
| --- | --- |
| `Retain` | FailedPodPolicyRetain leaves a Failed Pod in place and surfaces Finished=True.<br />This is the default.<br /> |
| `Recreate` | FailedPodPolicyRecreate deletes the controller-owned Failed Pod so a new one<br />is created. The Sandbox identity and any Sandbox-owned PVCs are retained.<br /> |


#### Lifecycle



Lifecycle defines the lifecycle management for the Sandbox.



_Appears in:_
- [SandboxSpec](#sandboxspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `shutdownTime` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_ | shutdownTime is the absolute time at which the Sandbox expires. When the current<br />time reaches shutdownTime, the controller tears down the underlying resources<br />(Pod and Service) and then applies shutdownPolicy to the Sandbox object itself.<br />If unset, the Sandbox never expires and lives until it is explicitly deleted. |  | Format: date-time <br />Optional: \{\} <br /> |
| `shutdownPolicy` _[ShutdownPolicy](#shutdownpolicy)_ | shutdownPolicy determines what happens to the Sandbox object itself when it expires<br />(i.e. when shutdownTime is reached). The underlying resources (Pod, Service) are<br />always deleted on expiry regardless of this policy; shutdownPolicy governs only the<br />Sandbox object:<br />  - Retain (default): the Sandbox object is kept after its resources are torn down.<br />    Its live status fields are cleared and a Ready=False condition with reason<br />    SandboxExpired is set so the expiry is observable.<br />  - Delete: the Sandbox object is deleted once its underlying resources are removed.<br />This field has no effect while shutdownTime is unset, since the Sandbox never expires. | Retain | Enum: [Delete Retain] <br />Optional: \{\} <br /> |


#### PersistentVolumeClaimRetentionPolicy



PersistentVolumeClaimRetentionPolicy controls lifecycle of PVCs created from volumeClaimTemplates.
Set whenDeleted to Retain to preserve PVC data after Sandbox deletion; users are
responsible for deleting retained PVCs when they are no longer needed. When an
existing Sandbox switches from Delete to Retain, the switch takes effect when the
controller next reconciles it; deleting the Sandbox before that, or while the
controller is unavailable, can leave the owner reference in place and allow
garbage collection to delete the PVC. A SandboxClaim that takes a Sandbox from
a warm pool whose SandboxTemplate sets Retain is such a switch.

A retained PVC keeps its name. A new Sandbox with the same name in the same
namespace, and a volumeClaimTemplates entry of the same name, mounts the
retained PVC instead of creating one. If that Sandbox sets whenDeleted to
Delete, it takes ownership of the PVC, and the PVC is deleted with it. If the
Sandbox does not set this policy, the PVC stays unowned, because a downgrade
to a controller without PVC retention support drops the policy from
Sandboxes. To let such a Sandbox take ownership, label the PVC
agents.x-k8s.io/adoptable=true. The Sandbox then takes ownership the next
time the controller reconciles it. Delete a retained PVC before reusing its
Sandbox's name if the new Sandbox must not see the old data.

Retained PVCs carry the agents.x-k8s.io/retained-sandbox-name-hash
annotation instead of the agents.x-k8s.io/sandbox-name-hash label, so that
controllers without PVC retention support do not take ownership of them.
PVCs retained by earlier versions keep the label until a Sandbox under
Retain reconciles them. Until then, a Sandbox that does not use Retain takes
ownership of them, as it does for any unowned PVC that carries its label.



_Appears in:_
- [SandboxBlueprint](#sandboxblueprint)
- [SandboxSpec](#sandboxspec)
- [SandboxTemplateSpec](#sandboxtemplatespec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `whenDeleted` _[PersistentVolumeClaimRetentionPolicyType](#persistentvolumeclaimretentionpolicytype)_ | whenDeleted controls whether PVCs created from volumeClaimTemplates are<br />deleted when the owning Sandbox is deleted. When set to Retain, PVCs are<br />orphaned and survive Sandbox deletion. Defaults to Delete for backward compatibility. | Delete | Enum: [Delete Retain] <br />Optional: \{\} <br /> |


#### PersistentVolumeClaimRetentionPolicyType

_Underlying type:_ _string_

PersistentVolumeClaimRetentionPolicyType describes how PVCs created from
volumeClaimTemplates are handled when the owning Sandbox is deleted.



_Appears in:_
- [PersistentVolumeClaimRetentionPolicy](#persistentvolumeclaimretentionpolicy)

| Field | Description |
| --- | --- |
| `Delete` | PersistentVolumeClaimRetentionPolicyDelete deletes PVCs when the Sandbox is deleted.<br /> |
| `Retain` | PersistentVolumeClaimRetentionPolicyRetain keeps PVCs when the Sandbox is deleted.<br /> |


#### PersistentVolumeClaimTemplate







_Appears in:_
- [SandboxBlueprint](#sandboxblueprint)
- [SandboxClaimSpec](#sandboxclaimspec)
- [SandboxSpec](#sandboxspec)
- [SandboxTemplateSpec](#sandboxtemplatespec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `metadata` _[EmbeddedObjectMetadata](#embeddedobjectmetadata)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  | Optional: \{\} <br /> |
| `spec` _[PersistentVolumeClaimSpec](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#persistentvolumeclaimspec-v1-core)_ | spec is the PVC's spec |  | Required: \{\} <br /> |


#### PodMetadata







_Appears in:_
- [PodTemplate](#podtemplate)
- [SandboxClaimSpec](#sandboxclaimspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `labels` _object (keys:string, values:string)_ | labels defines the map of string keys and values that can be used to organize and categorize<br />(scope and select) objects. May match selectors of replication controllers<br />and services.<br />More info: https://kubernetes.io/docs/concepts/overview/working-with-objects/labels |  | Optional: \{\} <br /> |
| `annotations` _object (keys:string, values:string)_ | annotations is an unstructured key value map stored with a resource that may be<br />set by external tools to store and retrieve arbitrary metadata. They are not<br />queryable and should be preserved when modifying objects.<br />More info: https://kubernetes.io/docs/concepts/overview/working-with-objects/annotations |  | Optional: \{\} <br /> |


#### PodTemplate







_Appears in:_
- [SandboxBlueprint](#sandboxblueprint)
- [SandboxSpec](#sandboxspec)
- [SandboxTemplateSpec](#sandboxtemplatespec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `spec` _[PodSpec](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#podspec-v1-core)_ | spec is the Pod's spec |  | Required: \{\} <br /> |
| `metadata` _[PodMetadata](#podmetadata)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  | Optional: \{\} <br /> |


#### Sandbox



Sandbox is the Schema for the sandboxes API.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `agents.x-k8s.io/v1beta1` | | |
| `kind` _string_ | `Sandbox` | | |
| `kind` _string_ | Kind is a string value representing the REST resource this object represents.<br />Servers may infer this from the endpoint the client submits requests to.<br />Cannot be updated.<br />In CamelCase.<br />More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds |  | Optional: \{\} <br /> |
| `apiVersion` _string_ | APIVersion defines the versioned schema of this representation of an object.<br />Servers should convert recognized schemas to the latest internal value, and<br />may reject unrecognized values.<br />More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources |  | Optional: \{\} <br /> |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  | Optional: \{\} <br /> |
| `spec` _[SandboxSpec](#sandboxspec)_ | spec defines the desired state of Sandbox |  | Required: \{\} <br /> |
| `status` _[SandboxStatus](#sandboxstatus)_ | status defines the observed state of Sandbox |  | Optional: \{\} <br /> |


#### SandboxBlueprint



SandboxBlueprint defines the configuration shared between Sandbox and SandboxTemplate.
It deliberately excludes runtime-only fields (operatingMode, lifecycle).



_Appears in:_
- [SandboxSpec](#sandboxspec)
- [SandboxTemplateSpec](#sandboxtemplatespec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `podTemplate` _[PodTemplate](#podtemplate)_ | podTemplate describes the pod that will be created in the sandbox.<br />Note: When provisioned via a SandboxTemplate (such as by a SandboxClaim or SandboxWarmPool),<br />if AutomountServiceAccountToken is not specified in the PodSpec, the controller defaults it<br />to false to ensure a secure-by-default environment.<br />Changes after creation:<br />  - On a Sandbox, labels and annotations in podTemplate.metadata are propagated to the<br />    existing Pod. Other changes do not affect a running Pod; they take effect when the<br />    controller next creates the Pod, for example after the Pod is deleted or the<br />    Sandbox is resumed.<br />  - On a SandboxTemplate, pod spec changes do not update existing Sandboxes directly.<br />    A SandboxWarmPool using Recreate deletes stale, unclaimed Sandboxes and creates<br />    replacements from the updated template. The pool also applies label and annotation<br />    changes in podTemplate.metadata to its unclaimed Sandboxes in place, and the Sandbox<br />    controller propagates them to the existing Pods. OnReplenish leaves unclaimed<br />    Sandboxes unchanged, even when they are stale. Claimed Sandboxes are never replaced. |  | Required: \{\} <br /> |
| `volumeClaimTemplates` _[PersistentVolumeClaimTemplate](#persistentvolumeclaimtemplate) array_ | volumeClaimTemplates is a list of claims that the sandbox pod is allowed to reference.<br />When creating a sandbox, PVCs will be created from these templates.<br />Every claim in this list must have at least one matching access mode with a provisioner volume.<br />Each PVC is named after the template and the Sandbox, joined by a hyphen. It is kept<br />while the Sandbox is suspended or retained after expiry, so a resumed Pod reattaches it<br />with its data. Under the default whenDeleted: Delete, the Sandbox owns each PVC and it is<br />garbage collected when the Sandbox object is deleted; under whenDeleted: Retain it is not<br />owned and outlives the Sandbox (see persistentVolumeClaimRetentionPolicy).<br />On a Sandbox this list is immutable after creation.<br />NOTE: This list is atomic. Updates to this field will replace the entire list rather than merging with existing entries.<br />Each entry must have a unique, non-empty metadata.name.<br />At most 128 entries: the cap only bounds the CEL cost of the uniqueness rule. |  | MaxItems: 128 <br />Optional: \{\} <br /> |
| `persistentVolumeClaimRetentionPolicy` _[PersistentVolumeClaimRetentionPolicy](#persistentvolumeclaimretentionpolicy)_ | persistentVolumeClaimRetentionPolicy controls lifecycle of PVCs created<br />from volumeClaimTemplates.<br />Defaults to Delete for backward compatibility.<br />A SandboxWarmPool creates its Sandboxes without this policy, so the PVCs of a<br />Sandbox that the pool removes before any SandboxClaim takes it are deleted.<br />A Sandbox that a SandboxClaim takes from a warm pool gets its SandboxTemplate's<br />policy at handover, or Retain if the template cannot be read then (with a<br />warning event on the claim); later template edits don't change a claimed Sandbox. |  | Optional: \{\} <br /> |
| `service` _boolean_ | service controls whether the controller should automatically create a<br />headless Service for the Sandbox workload.<br />When unset, the controller preserves existing Services for backward<br />compatibility but does not create new ones. Set to true to enable or false<br />to explicitly disable and remove the Service. |  | Optional: \{\} <br /> |
| `failedPodPolicy` _[FailedPodPolicy](#failedpodpolicy)_ | failedPodPolicy controls what happens when the backing Pod enters phase Failed.<br />Retain (default): leave the Failed pod and surface Finished=True.<br />Recreate: delete the controller-owned Failed pod so a new one is created;<br />the Sandbox identity and any Sandbox-owned PVCs are retained.<br />Combined with restartPolicy Never and a container that always exits non-zero,<br />Recreate can recreate the Pod repeatedly; the controller applies Deployment-style<br />in-memory exponential backoff (5s, doubling up to 5m) between creates so a crash<br />loop cannot hot-loop the API server. Backoff resets after the replacement Pod has<br />been continuously observed Running for 10 minutes. Backoff state is not persisted<br />in status. | Retain | Enum: [Retain Recreate] <br />Optional: \{\} <br /> |


#### SandboxOperatingMode

_Underlying type:_ _string_

SandboxOperatingMode defines the desired operational state of the Sandbox.

It expresses intent ("running" vs. "suspended"), not observed status; whether the
Sandbox has actually reached that state is reported by conditions (see
SandboxConditionReady and SandboxConditionSuspended).

_Validation:_
- Enum: [Running Suspended]

_Appears in:_
- [SandboxSpec](#sandboxspec)

| Field | Description |
| --- | --- |
| `Running` | SandboxOperatingModeRunning indicates the Sandbox should be actively running:<br />the controller ensures a backing Pod (and Service, if requested) is created and<br />kept running. This is a desired-state declaration only; observed readiness is<br />reported separately by the Ready condition (see SandboxConditionReady), which<br />stays False until the Pod is actually Running and Ready.<br /> |
| `Suspended` | SandboxOperatingModeSuspended indicates the Sandbox should be suspended: the<br />controller terminates the backing Pod while retaining the Sandbox object and its<br />volumes. Progress of the suspension is reported by the Suspended condition (see<br />SandboxConditionSuspended).<br /> |


#### SandboxSpec



SandboxSpec defines the desired state of Sandbox.
volumeClaimTemplates is immutable after creation.



_Appears in:_
- [Sandbox](#sandbox)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `podTemplate` _[PodTemplate](#podtemplate)_ | podTemplate describes the pod that will be created in the sandbox.<br />Note: When provisioned via a SandboxTemplate (such as by a SandboxClaim or SandboxWarmPool),<br />if AutomountServiceAccountToken is not specified in the PodSpec, the controller defaults it<br />to false to ensure a secure-by-default environment.<br />Changes after creation:<br />  - On a Sandbox, labels and annotations in podTemplate.metadata are propagated to the<br />    existing Pod. Other changes do not affect a running Pod; they take effect when the<br />    controller next creates the Pod, for example after the Pod is deleted or the<br />    Sandbox is resumed.<br />  - On a SandboxTemplate, pod spec changes do not update existing Sandboxes directly.<br />    A SandboxWarmPool using Recreate deletes stale, unclaimed Sandboxes and creates<br />    replacements from the updated template. The pool also applies label and annotation<br />    changes in podTemplate.metadata to its unclaimed Sandboxes in place, and the Sandbox<br />    controller propagates them to the existing Pods. OnReplenish leaves unclaimed<br />    Sandboxes unchanged, even when they are stale. Claimed Sandboxes are never replaced. |  | Required: \{\} <br /> |
| `volumeClaimTemplates` _[PersistentVolumeClaimTemplate](#persistentvolumeclaimtemplate) array_ | volumeClaimTemplates is a list of claims that the sandbox pod is allowed to reference.<br />When creating a sandbox, PVCs will be created from these templates.<br />Every claim in this list must have at least one matching access mode with a provisioner volume.<br />Each PVC is named after the template and the Sandbox, joined by a hyphen. It is kept<br />while the Sandbox is suspended or retained after expiry, so a resumed Pod reattaches it<br />with its data. Under the default whenDeleted: Delete, the Sandbox owns each PVC and it is<br />garbage collected when the Sandbox object is deleted; under whenDeleted: Retain it is not<br />owned and outlives the Sandbox (see persistentVolumeClaimRetentionPolicy).<br />On a Sandbox this list is immutable after creation.<br />NOTE: This list is atomic. Updates to this field will replace the entire list rather than merging with existing entries.<br />Each entry must have a unique, non-empty metadata.name.<br />At most 128 entries: the cap only bounds the CEL cost of the uniqueness rule. |  | MaxItems: 128 <br />Optional: \{\} <br /> |
| `persistentVolumeClaimRetentionPolicy` _[PersistentVolumeClaimRetentionPolicy](#persistentvolumeclaimretentionpolicy)_ | persistentVolumeClaimRetentionPolicy controls lifecycle of PVCs created<br />from volumeClaimTemplates.<br />Defaults to Delete for backward compatibility.<br />A SandboxWarmPool creates its Sandboxes without this policy, so the PVCs of a<br />Sandbox that the pool removes before any SandboxClaim takes it are deleted.<br />A Sandbox that a SandboxClaim takes from a warm pool gets its SandboxTemplate's<br />policy at handover, or Retain if the template cannot be read then (with a<br />warning event on the claim); later template edits don't change a claimed Sandbox. |  | Optional: \{\} <br /> |
| `service` _boolean_ | service controls whether the controller should automatically create a<br />headless Service for the Sandbox workload.<br />When unset, the controller preserves existing Services for backward<br />compatibility but does not create new ones. Set to true to enable or false<br />to explicitly disable and remove the Service. |  | Optional: \{\} <br /> |
| `failedPodPolicy` _[FailedPodPolicy](#failedpodpolicy)_ | failedPodPolicy controls what happens when the backing Pod enters phase Failed.<br />Retain (default): leave the Failed pod and surface Finished=True.<br />Recreate: delete the controller-owned Failed pod so a new one is created;<br />the Sandbox identity and any Sandbox-owned PVCs are retained.<br />Combined with restartPolicy Never and a container that always exits non-zero,<br />Recreate can recreate the Pod repeatedly; the controller applies Deployment-style<br />in-memory exponential backoff (5s, doubling up to 5m) between creates so a crash<br />loop cannot hot-loop the API server. Backoff resets after the replacement Pod has<br />been continuously observed Running for 10 minutes. Backoff state is not persisted<br />in status. | Retain | Enum: [Retain Recreate] <br />Optional: \{\} <br /> |
| `shutdownTime` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_ | shutdownTime is the absolute time at which the Sandbox expires. When the current<br />time reaches shutdownTime, the controller tears down the underlying resources<br />(Pod and Service) and then applies shutdownPolicy to the Sandbox object itself.<br />If unset, the Sandbox never expires and lives until it is explicitly deleted. |  | Format: date-time <br />Optional: \{\} <br /> |
| `shutdownPolicy` _[ShutdownPolicy](#shutdownpolicy)_ | shutdownPolicy determines what happens to the Sandbox object itself when it expires<br />(i.e. when shutdownTime is reached). The underlying resources (Pod, Service) are<br />always deleted on expiry regardless of this policy; shutdownPolicy governs only the<br />Sandbox object:<br />  - Retain (default): the Sandbox object is kept after its resources are torn down.<br />    Its live status fields are cleared and a Ready=False condition with reason<br />    SandboxExpired is set so the expiry is observable.<br />  - Delete: the Sandbox object is deleted once its underlying resources are removed.<br />This field has no effect while shutdownTime is unset, since the Sandbox never expires. | Retain | Enum: [Delete Retain] <br />Optional: \{\} <br /> |
| `operatingMode` _[SandboxOperatingMode](#sandboxoperatingmode)_ | operatingMode specifies the desired operational state of the Sandbox:<br />  - Running (default): the controller keeps a backing Pod running.<br />  - Suspended: the controller terminates the backing Pod but retains the<br />    Sandbox object and its volumes so it can later be resumed. Resuming creates a new<br />    Pod from the current podTemplate that reattaches the retained volumes.<br />This field declares intent only. The observed readiness of the Sandbox is<br />reported by the Ready condition, and the progress of a suspension by the<br />Suspended condition; a Sandbox in Running mode is not Ready until its Pod is<br />actually up (see SandboxConditionReady).<br />Defaults to Running if not specified. | Running | Enum: [Running Suspended] <br />Optional: \{\} <br /> |


#### SandboxStatus



SandboxStatus defines the observed state of Sandbox.



_Appears in:_
- [Sandbox](#sandbox)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `serviceFQDN` _string_ | serviceFQDN that is valid for default cluster settings<br />The domain defaults to cluster.local but is configurable via the controller's --cluster-domain flag. |  | Optional: \{\} <br /> |
| `service` _string_ | service is the name of the headless Service created for this Sandbox. It is empty<br />when no Service exists for the Sandbox (for example when spec.service is false, or<br />unset with no pre-existing Service). See serviceFQDN for the fully qualified<br />in-cluster DNS name of this Service. |  | Optional: \{\} <br /> |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_ | conditions defines the status conditions array |  | Optional: \{\} <br /> |
| `selector` _string_ | selector is the label selector for pods. |  | Optional: \{\} <br /> |
| `podIPs` _string array_ | podIPs are the IP addresses of the underlying pod.<br />A pod may have multiple IPs in dual-stack clusters.<br />This field is populated only while a backing pod exists. It is cleared whenever<br />the pod is absent, for example when the Sandbox is suspended<br />(operatingMode: Suspended) or before the pod has been created. |  | Optional: \{\} <br /> |
| `nodeName` _string_ | nodeName is the name of the node where the underlying pod is scheduled.<br />Like podIPs, it is cleared whenever the pod is absent (e.g. while suspended). |  | Optional: \{\} <br /> |


#### ShutdownPolicy

_Underlying type:_ _string_

ShutdownPolicy describes the policy for deleting the Sandbox when it expires.

_Validation:_
- Enum: [Delete Retain]

_Appears in:_
- [Lifecycle](#lifecycle)
- [SandboxSpec](#sandboxspec)

| Field | Description |
| --- | --- |
| `Delete` | ShutdownPolicyDelete deletes the Sandbox when expired.<br /> |
| `Retain` | ShutdownPolicyRetain keeps the Sandbox when expired (Status will show Expired).<br /> |



## extensions.agents.x-k8s.io/v1beta1

Package v1beta1 contains API Schema definitions for the extensions v1beta1 API group

Package v1beta1 contains API Schema definitions for the extensions.agents v1beta1 API group.

### Resource Types
- [SandboxClaim](#sandboxclaim)
- [SandboxTemplate](#sandboxtemplate)
- [SandboxWarmPool](#sandboxwarmpool)



#### EnvVar



EnvVar represents a custom environment variable key-value pair.



_Appears in:_
- [SandboxClaimSpec](#sandboxclaimspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | name of the environment variable. |  | Required: \{\} <br /> |
| `value` _string_ | value of the environment variable. |  | Required: \{\} <br /> |
| `containerName` _string_ | containerName specifies the target container for the environment variable.<br />If not specified, it defaults to the first container defined in the template. |  | Optional: \{\} <br /> |


#### EnvVarsInjectionPolicy

_Underlying type:_ _string_

EnvVarsInjectionPolicy defines whether a SandboxClaim is allowed to inject or override environment variables.

_Validation:_
- Enum: [Allowed Overrides Disallowed]

_Appears in:_
- [SandboxTemplateSpec](#sandboxtemplatespec)

| Field | Description |
| --- | --- |
| `Allowed` | EnvVarsInjectionPolicyAllowed allows a SandboxClaim to inject new environment variables, but not override existing ones.<br /> |
| `Overrides` | EnvVarsInjectionPolicyOverrides allows a SandboxClaim to inject new and override existing environment variables.<br /> |
| `Disallowed` | EnvVarsInjectionPolicyDisallowed prevents a SandboxClaim from injecting any environment variables.<br /> |


#### Lifecycle



Lifecycle defines the lifecycle management for the SandboxClaim.



_Appears in:_
- [SandboxClaimSpec](#sandboxclaimspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `shutdownTime` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_ | shutdownTime is the absolute time when the SandboxClaim expires.<br />This time governs the lifecycle of the claim. It is not propagated to the<br />underlying Sandbox. Instead, the SandboxClaim controller enforces this<br />expiration by deleting the Sandbox resources when the time is reached.<br />If this field is omitted or set to nil, the SandboxClaim does not expire at a<br />scheduled time. It can still expire through ttlSecondsAfterFinished.<br />This implies unsetting a Sandbox's ShutdownTime via SandboxClaim isn't supported. |  | Format: date-time <br />Optional: \{\} <br /> |
| `ttlSecondsAfterFinished` _integer_ | ttlSecondsAfterFinished is how long after its Sandbox finishes the claim<br />expires. The shutdownPolicy decides whether expiry deletes the claim.<br />The timer starts from the mirrored Finished condition's LastTransitionTime. |  | Minimum: 0 <br />Optional: \{\} <br /> |
| `shutdownPolicy` _[ShutdownPolicy](#shutdownpolicy)_ | shutdownPolicy determines what happens to the SandboxClaim object when it<br />expires, either at shutdownTime or after ttlSecondsAfterFinished, whichever<br />comes first. The controller always deletes the underlying Sandbox on expiry.<br />  - Retain (default): the controller keeps the SandboxClaim and sets its Ready<br />    condition to False with reason ClaimExpired.<br />  - Delete: the controller deletes the SandboxClaim.<br />  - DeleteForeground: like Delete, but uses foreground cascading deletion.<br />This field has no effect while the SandboxClaim cannot expire. | Retain | Enum: [Delete DeleteForeground Retain] <br />Optional: \{\} <br /> |


#### NetworkPolicyManagement

_Underlying type:_ _string_

NetworkPolicyManagement defines whether the controller automatically generates
and manages a shared NetworkPolicy for this template.

_Validation:_
- Enum: [Managed Unmanaged]

_Appears in:_
- [SandboxTemplateSpec](#sandboxtemplatespec)

| Field | Description |
| --- | --- |
| `Managed` | NetworkPolicyManagementManaged means the controller will ensure a shared NetworkPolicy exists.<br />This shared NetworkPolicy will be a user provide one or a default controller created policy.<br />This is the default behavior if the field is omitted.<br /> |
| `Unmanaged` | NetworkPolicyManagementUnmanaged means the controller will skip NetworkPolicy<br />creation entirely, allowing external systems (like Cilium) to manage networking.<br /> |


#### NetworkPolicySpec



NetworkPolicySpec defines the desired state of the NetworkPolicy.



_Appears in:_
- [SandboxTemplateSpec](#sandboxtemplatespec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `ingress` _[NetworkPolicyIngressRule](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#networkpolicyingressrule-v1-networking) array_ | ingress is a list of ingress rules to be applied to the sandbox.<br />Traffic is allowed to the sandbox if it matches at least one rule.<br />If this list is empty, all ingress traffic is blocked (Default Deny). |  | Optional: \{\} <br /> |
| `egress` _[NetworkPolicyEgressRule](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#networkpolicyegressrule-v1-networking) array_ | egress is a list of egress rules to be applied to the sandbox.<br />Traffic is allowed out of the sandbox if it matches at least one rule.<br />If this list is empty, all egress traffic is blocked (Default Deny). |  | Optional: \{\} <br /> |


#### RollingUpdateSandboxWarmPool



RollingUpdateSandboxWarmPool controls the desired behavior of a rolling update.



_Appears in:_
- [SandboxWarmPoolUpdateStrategy](#sandboxwarmpoolupdatestrategy)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `maxUnavailable` _[IntOrString](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#intorstring-intstr-util)_ | maxUnavailable is the maximum number of sandboxes that can be unavailable<br />during the update. Value can be an absolute number (ex: 5) or a percentage<br />of desired replicas (ex: 10%). Absolute number is calculated from percentage<br />by rounding down. This cannot be 0 if maxSurge is 0; if both maxSurge and<br />maxUnavailable resolve to 0 for a positive desired replica count (for example,<br />maxSurge: 0 with a small percentage that rounds down to 0), the controller<br />clamps effective maxUnavailable to 1 to prevent rollout deadlock.<br />Defaults to 0 so warm capacity is preserved during rollouts. |  | XIntOrString: \{\} <br />Optional: \{\} <br /> |
| `maxSurge` _[IntOrString](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#intorstring-intstr-util)_ | maxSurge is the maximum number of sandboxes that can be created above the<br />desired number of replicas during a rolling update. Value can be an absolute<br />number (ex: 5) or a percentage of desired replicas (ex: 25%). Absolute number<br />is calculated from percentage by rounding up. This cannot be 0 if maxUnavailable is 0.<br />Defaults to 25%. |  | XIntOrString: \{\} <br />Optional: \{\} <br /> |


#### SandboxClaim



SandboxClaim is the Schema for the sandbox Claim API.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `extensions.agents.x-k8s.io/v1beta1` | | |
| `kind` _string_ | `SandboxClaim` | | |
| `kind` _string_ | Kind is a string value representing the REST resource this object represents.<br />Servers may infer this from the endpoint the client submits requests to.<br />Cannot be updated.<br />In CamelCase.<br />More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds |  | Optional: \{\} <br /> |
| `apiVersion` _string_ | APIVersion defines the versioned schema of this representation of an object.<br />Servers should convert recognized schemas to the latest internal value, and<br />may reject unrecognized values.<br />More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources |  | Optional: \{\} <br /> |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  | Optional: \{\} <br /> |
| `spec` _[SandboxClaimSpec](#sandboxclaimspec)_ | spec defines the desired state of Sandbox |  | Required: \{\} <br /> |
| `status` _[SandboxClaimStatus](#sandboxclaimstatus)_ | status defines the observed state of Sandbox |  | Optional: \{\} <br /> |


#### SandboxClaimSpec



SandboxClaimSpec defines the desired state of Sandbox.



_Appears in:_
- [SandboxClaim](#sandboxclaim)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `warmPoolRef` _[SandboxWarmPoolRef](#sandboxwarmpoolref)_ | warmPoolRef targets the specific pre-warmed infrastructure pool to check out from. |  | Required: \{\} <br /> |
| `lifecycle` _[Lifecycle](#lifecycle)_ | lifecycle defines when and how the SandboxClaim should be shut down. |  | Optional: \{\} <br /> |
| `additionalPodMetadata` _[PodMetadata](#podmetadata)_ | additionalPodMetadata defines the labels and annotations to be propagated to the Sandbox Pod.<br />Label keys must carry a domain prefix from the controller's label-domain allowlist<br />(default: sandbox.users.io, including subdomains), configured via the<br />allowed-label-domains key of the optional agent-sandbox-config ConfigMap.<br />Label values are limited to 63 characters and must match Kubernetes label value patterns.<br />Annotations in restricted system domains are rejected, except cluster-autoscaler.kubernetes.io/safe-to-evict. |  | Optional: \{\} <br /> |
| `env` _[EnvVar](#envvar) array_ | env is a list of environment variables to inject into the sandbox.<br />Please note adding this field means the Sandbox will always be cold-started from the<br />template of the warmpool. |  | Optional: \{\} <br /> |
| `volumeClaimTemplates` _[PersistentVolumeClaimTemplate](#persistentvolumeclaimtemplate) array_ | volumeClaimTemplates is a list of persistent volume claims to be created for the sandbox.<br />Specifying this field forces a cold start because warm pool pods will not have these volumes.<br />Each entry must have a unique, non-empty metadata.name.<br />At most 128 entries: the cap only bounds the CEL cost of the uniqueness rule. |  | MaxItems: 128 <br />Optional: \{\} <br /> |


#### SandboxClaimStatus



SandboxClaimStatus defines the observed state of Sandbox.



_Appears in:_
- [SandboxClaim](#sandboxclaim)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_ | conditions represent the latest available observations of a Sandbox's current state. |  | Optional: \{\} <br /> |
| `sandbox` _[SandboxStatus](#sandboxstatus)_ | sandbox defines the state of Sandbox |  | Optional: \{\} <br /> |


#### SandboxStatus







_Appears in:_
- [SandboxClaimStatus](#sandboxclaimstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | name is the name of the Sandbox created from this claim |  | Optional: \{\} <br /> |
| `podIPs` _string array_ | podIPs are the IP addresses of the underlying pod, mirrored from the backing<br />Sandbox's status. A pod may have multiple IPs in dual-stack clusters.<br />This is populated only while the backing Sandbox has a running pod with assigned<br />IPs; it is cleared whenever the pod is absent (e.g. before the pod has been<br />created or while the Sandbox is suspended). |  | Optional: \{\} <br /> |
| `serviceFQDN` _string_ | serviceFQDN is the in-cluster DNS name of the bound Sandbox's service,<br />mirrored from the Sandbox's status.serviceFQDN so consumers can reach<br />the sandbox from the claim alone. Like name and podIPs, it is eventually<br />consistent: it may lag the Sandbox by a reconcile, and is cleared when<br />the claim loses its sandbox. |  | Optional: \{\} <br /> |


#### SandboxTemplate



SandboxTemplate is the Schema for the sandbox template API.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `extensions.agents.x-k8s.io/v1beta1` | | |
| `kind` _string_ | `SandboxTemplate` | | |
| `kind` _string_ | Kind is a string value representing the REST resource this object represents.<br />Servers may infer this from the endpoint the client submits requests to.<br />Cannot be updated.<br />In CamelCase.<br />More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds |  | Optional: \{\} <br /> |
| `apiVersion` _string_ | APIVersion defines the versioned schema of this representation of an object.<br />Servers should convert recognized schemas to the latest internal value, and<br />may reject unrecognized values.<br />More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources |  | Optional: \{\} <br /> |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  | Optional: \{\} <br /> |
| `spec` _[SandboxTemplateSpec](#sandboxtemplatespec)_ | spec defines the desired state of Sandbox |  | Required: \{\} <br /> |


#### SandboxTemplateRef



SandboxTemplateRef references a SandboxTemplate.



_Appears in:_
- [SandboxWarmPoolSpec](#sandboxwarmpoolspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | name of the SandboxTemplate |  | Required: \{\} <br /> |


#### SandboxTemplateSpec



SandboxTemplateSpec defines the desired state of Sandbox.



_Appears in:_
- [SandboxTemplate](#sandboxtemplate)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `podTemplate` _[PodTemplate](#podtemplate)_ | podTemplate describes the pod that will be created in the sandbox.<br />Note: When provisioned via a SandboxTemplate (such as by a SandboxClaim or SandboxWarmPool),<br />if AutomountServiceAccountToken is not specified in the PodSpec, the controller defaults it<br />to false to ensure a secure-by-default environment.<br />Changes after creation:<br />  - On a Sandbox, labels and annotations in podTemplate.metadata are propagated to the<br />    existing Pod. Other changes do not affect a running Pod; they take effect when the<br />    controller next creates the Pod, for example after the Pod is deleted or the<br />    Sandbox is resumed.<br />  - On a SandboxTemplate, pod spec changes do not update existing Sandboxes directly.<br />    A SandboxWarmPool using Recreate deletes stale, unclaimed Sandboxes and creates<br />    replacements from the updated template. The pool also applies label and annotation<br />    changes in podTemplate.metadata to its unclaimed Sandboxes in place, and the Sandbox<br />    controller propagates them to the existing Pods. OnReplenish leaves unclaimed<br />    Sandboxes unchanged, even when they are stale. Claimed Sandboxes are never replaced. |  | Required: \{\} <br /> |
| `volumeClaimTemplates` _[PersistentVolumeClaimTemplate](#persistentvolumeclaimtemplate) array_ | volumeClaimTemplates is a list of claims that the sandbox pod is allowed to reference.<br />When creating a sandbox, PVCs will be created from these templates.<br />Every claim in this list must have at least one matching access mode with a provisioner volume.<br />Each PVC is named after the template and the Sandbox, joined by a hyphen. It is kept<br />while the Sandbox is suspended or retained after expiry, so a resumed Pod reattaches it<br />with its data. Under the default whenDeleted: Delete, the Sandbox owns each PVC and it is<br />garbage collected when the Sandbox object is deleted; under whenDeleted: Retain it is not<br />owned and outlives the Sandbox (see persistentVolumeClaimRetentionPolicy).<br />On a Sandbox this list is immutable after creation.<br />NOTE: This list is atomic. Updates to this field will replace the entire list rather than merging with existing entries.<br />Each entry must have a unique, non-empty metadata.name.<br />At most 128 entries: the cap only bounds the CEL cost of the uniqueness rule. |  | MaxItems: 128 <br />Optional: \{\} <br /> |
| `persistentVolumeClaimRetentionPolicy` _[PersistentVolumeClaimRetentionPolicy](#persistentvolumeclaimretentionpolicy)_ | persistentVolumeClaimRetentionPolicy controls lifecycle of PVCs created<br />from volumeClaimTemplates.<br />Defaults to Delete for backward compatibility.<br />A SandboxWarmPool creates its Sandboxes without this policy, so the PVCs of a<br />Sandbox that the pool removes before any SandboxClaim takes it are deleted.<br />A Sandbox that a SandboxClaim takes from a warm pool gets its SandboxTemplate's<br />policy at handover, or Retain if the template cannot be read then (with a<br />warning event on the claim); later template edits don't change a claimed Sandbox. |  | Optional: \{\} <br /> |
| `service` _boolean_ | service controls whether the controller should automatically create a<br />headless Service for the Sandbox workload.<br />When unset, the controller preserves existing Services for backward<br />compatibility but does not create new ones. Set to true to enable or false<br />to explicitly disable and remove the Service. |  | Optional: \{\} <br /> |
| `failedPodPolicy` _[FailedPodPolicy](#failedpodpolicy)_ | failedPodPolicy controls what happens when the backing Pod enters phase Failed.<br />Retain (default): leave the Failed pod and surface Finished=True.<br />Recreate: delete the controller-owned Failed pod so a new one is created;<br />the Sandbox identity and any Sandbox-owned PVCs are retained.<br />Combined with restartPolicy Never and a container that always exits non-zero,<br />Recreate can recreate the Pod repeatedly; the controller applies Deployment-style<br />in-memory exponential backoff (5s, doubling up to 5m) between creates so a crash<br />loop cannot hot-loop the API server. Backoff resets after the replacement Pod has<br />been continuously observed Running for 10 minutes. Backoff state is not persisted<br />in status. | Retain | Enum: [Retain Recreate] <br />Optional: \{\} <br /> |
| `networkPolicy` _[NetworkPolicySpec](#networkpolicyspec)_ | networkPolicy defines the network policy to be applied to the sandboxes<br />created from this template. A single shared NetworkPolicy is created per Template.<br />Behavior is dictated by the NetworkPolicyManagement field:<br />- If Management is "Unmanaged": This field is completely ignored.<br />- If Management is "Managed" (default) and this field is omitted (nil): The controller<br />  automatically applies a strict Secure Default policy:<br />    * Ingress: Allow traffic only from the Sandbox Router.<br />    * Egress: Allow Public Internet only. Blocks internal IPs (RFC1918), Metadata Server, etc.<br />- If Management is "Managed" and this field is provided: The controller applies your custom rules.<br />Update Behavior:<br />Because the NetworkPolicy is shared at the template level, any updates to these rules<br />will be applied to the single shared policy object. The underlying Kubernetes CNI will then<br />dynamically enforce the updated rules across all existing and future sandboxes<br />referencing this template.<br />NOTE: This is a restricted subset of the standard Kubernetes NetworkPolicySpec.<br />Fields like 'PodSelector' and 'PolicyTypes' are intentionally excluded because<br />they are managed by the controller to ensure strict isolation and default-deny posture.<br />WARNING: This policy enforces a strict "Default Deny" ingress posture.<br />If your Pod uses sidecars (e.g., Istio proxy, monitoring agents) that listen<br />on their own ports, the NetworkPolicy will BLOCK traffic to them by default.<br />You MUST explicitly allow traffic to these sidecar ports using 'Ingress',<br />otherwise the sidecars may fail health checks. |  | Optional: \{\} <br /> |
| `networkPolicyManagement` _[NetworkPolicyManagement](#networkpolicymanagement)_ | networkPolicyManagement defines whether the controller manages the NetworkPolicy.<br />Valid values are "Managed" (default) or "Unmanaged". | Managed | Enum: [Managed Unmanaged] <br />Optional: \{\} <br /> |
| `envVarsInjectionPolicy` _[EnvVarsInjectionPolicy](#envvarsinjectionpolicy)_ | envVarsInjectionPolicy controls whether a SandboxClaim may set environment variables<br />(spec.env) on sandboxes created from this template:<br />  - Disallowed (default): claims may not set any environment variables; a claim that<br />    specifies spec.env is rejected.<br />  - Allowed: claims may add environment variables whose names are not already defined<br />    in the template, but may not change the value of a name the template already defines.<br />  - Overrides: claims may add new environment variables and override the values of names<br />    the template already defines.<br />Note: environment variables are baked into the Pod before it is created; they cannot be<br />injected into an already-running warm pool Pod. Consequently, allowing injection here<br />(Allowed or Overrides) only takes effect on a per-claim basis: any claim that actually<br />sets spec.env is forced to cold-start a fresh Sandbox and cannot adopt a warm pool<br />Sandbox. Claims that set no environment variables still use the warm pool normally. | Disallowed | Enum: [Allowed Overrides Disallowed] <br />Optional: \{\} <br /> |
| `volumeClaimTemplatesPolicy` _[VolumeClaimTemplatesPolicy](#volumeclaimtemplatespolicy)_ | volumeClaimTemplatesPolicy allows a SandboxClaim to inject or override volume claim templates defined in the template.<br />If set to Disallowed, the SandboxClaim will be rejected if it specifies any volume claim templates. | Disallowed | Enum: [Disallowed Allowed Overrides] <br />Optional: \{\} <br /> |


#### SandboxWarmPool



SandboxWarmPool is the Schema for the sandboxwarmpools API.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `extensions.agents.x-k8s.io/v1beta1` | | |
| `kind` _string_ | `SandboxWarmPool` | | |
| `kind` _string_ | Kind is a string value representing the REST resource this object represents.<br />Servers may infer this from the endpoint the client submits requests to.<br />Cannot be updated.<br />In CamelCase.<br />More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds |  | Optional: \{\} <br /> |
| `apiVersion` _string_ | APIVersion defines the versioned schema of this representation of an object.<br />Servers should convert recognized schemas to the latest internal value, and<br />may reject unrecognized values.<br />More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources |  | Optional: \{\} <br /> |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  | Optional: \{\} <br /> |
| `spec` _[SandboxWarmPoolSpec](#sandboxwarmpoolspec)_ | spec defines the desired state of SandboxWarmPool |  | Required: \{\} <br /> |
| `status` _[SandboxWarmPoolStatus](#sandboxwarmpoolstatus)_ | status defines the observed state of SandboxWarmPool |  | Optional: \{\} <br /> |


#### SandboxWarmPoolRef



SandboxWarmPoolRef references a SandboxWarmPool.



_Appears in:_
- [SandboxClaimSpec](#sandboxclaimspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | name of the SandboxWarmPool |  | Required: \{\} <br /> |


#### SandboxWarmPoolSpec



SandboxWarmPoolSpec defines the desired state of SandboxWarmPool.



_Appears in:_
- [SandboxWarmPool](#sandboxwarmpool)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `replicas` _integer_ | replicas is the desired number of sandboxes in the pool.<br />This field is controlled by an HPA if specified. | 1 | Minimum: 0 <br />Optional: \{\} <br /> |
| `sandboxTemplateRef` _[SandboxTemplateRef](#sandboxtemplateref)_ | sandboxTemplateRef - name of the SandboxTemplate to be used for creating a Sandbox<br />Warning: Any change to the json tag "sandboxTemplateRef" must be synchronized with the TemplateRefField constant. |  | Required: \{\} <br /> |
| `updateStrategy` _[SandboxWarmPoolUpdateStrategy](#sandboxwarmpoolupdatestrategy)_ | updateStrategy controls how the pool replaces its stale sandboxes. A sandbox is<br />considered stale when the effective SandboxBlueprint derived from the referenced<br />SandboxTemplate (or the sandboxTemplateRef name) changes; metadata-only edits<br />(annotations or labels) do not make a sandbox stale and never trigger replacement.<br />It applies only to sandboxes still owned by the pool (i.e. unclaimed). Once a sandbox<br />is claimed by a SandboxClaim, ownership transfers to the claim and the pool no longer<br />manages or replaces it.<br />Defaults to OnReplenish. |  | Optional: \{\} <br /> |
| `readinessGracePeriodSeconds` _integer_ | readinessGracePeriodSeconds is how long a sandbox in this pool may stay<br />non-Ready before the controller treats it as stuck and replaces it. The<br />period is counted from the later of the sandbox's creation and its Pod<br />being scheduled, not from when it last lost readiness. A sandbox whose Pod<br />is unschedulable or waiting on scheduling gates is held rather than<br />replaced. Pools backed by slow-starting runtimes generally<br />need a longer grace period than pools backed by fast ones.<br />If unset, the controller-level value is used (the<br />--sandbox-warm-pool-readiness-grace-period flag or the controller<br />ConfigMap), which defaults to 300 seconds.<br />Changing this field does not mark existing sandboxes stale. Shortening it<br />can still replace a non-Ready sandbox that is already older than the new<br />value.<br />The minimum is 30 seconds: a shorter period would delete members before<br />they could start, and the pool would keep recreating them. |  | Minimum: 30 <br />Optional: \{\} <br /> |
| `minReadySeconds` _integer_ | minReadySeconds is the minimum number of seconds for which a newly Ready<br />warm pool sandbox must remain Ready before it is considered available<br />during a RollingUpdate (allowing stale sandboxes to be deleted and<br />preferring fresh sandboxes over stabilized stale stock during claim adoption).<br />Defaults to 0 (a sandbox is considered available as soon as it is Ready). |  | Minimum: 0 <br />Optional: \{\} <br /> |


#### SandboxWarmPoolStatus



SandboxWarmPoolStatus defines the observed state of SandboxWarmPool.



_Appears in:_
- [SandboxWarmPool](#sandboxwarmpool)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `replicas` _integer_ | replicas is the total number of sandboxes in the pool. |  | Optional: \{\} <br /> |
| `readyReplicas` _integer_ | readyReplicas is the total number of sandboxes in the pool that are in a ready state. |  | Optional: \{\} <br /> |
| `updatedReplicas` _integer_ | updatedReplicas is the total number of active, pool-owned sandboxes that<br />match the referenced SandboxTemplate (both template reference identity and<br />effective SandboxBlueprint, i.e., non-stale per isSandboxStale).<br />Nil when member listing or effective template resolution fails (unknown);<br />explicit 0 when resolved and no active members match. |  | Minimum: 0 <br />Optional: \{\} <br /> |
| `updatedReadyReplicas` _integer_ | updatedReadyReplicas is the total number of active, pool-owned sandboxes<br />that match the referenced SandboxTemplate (both template reference identity<br />and effective SandboxBlueprint, i.e., non-stale per isSandboxStale) and are<br />in a ready state.<br />Nil when member listing or effective template resolution fails (unknown);<br />explicit 0 when resolved and no active ready members match. |  | Minimum: 0 <br />Optional: \{\} <br /> |
| `selector` _string_ | selector is the label selector used to find the pods in the pool. |  | Optional: \{\} <br /> |
| `observedGeneration` _integer_ | observedGeneration is the most recent generation observed by the controller.<br />It corresponds to the SandboxWarmPool's metadata.generation, which is bumped<br />on spec mutations such as replicas changes. Note that SandboxTemplate content<br />changes do not bump the pool's generation, so this does not track template<br />rollout progress. |  | Minimum: 0 <br />Optional: \{\} <br /> |


#### SandboxWarmPoolUpdateStrategy



SandboxWarmPoolUpdateStrategy defines the update strategy for the SandboxWarmPool.



_Appears in:_
- [SandboxWarmPoolSpec](#sandboxwarmpoolspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `type` _[SandboxWarmPoolUpdateStrategyType](#sandboxwarmpoolupdatestrategytype)_ | type indicates the type of the SandboxWarmPoolUpdateStrategy.<br />Default is OnReplenish. | OnReplenish | Enum: [Recreate OnReplenish RollingUpdate] <br />Optional: \{\} <br /> |
| `rollingUpdate` _[RollingUpdateSandboxWarmPool](#rollingupdatesandboxwarmpool)_ | rollingUpdate specifies parameters used to control the desired behavior<br />of a rolling update. Only valid when type is RollingUpdate. |  | Optional: \{\} <br /> |


#### SandboxWarmPoolUpdateStrategyType

_Underlying type:_ _string_

SandboxWarmPoolUpdateStrategyType is a string enumeration type that enumerates
all possible update strategies for the SandboxWarmPool controller.

_Validation:_
- Enum: [Recreate OnReplenish RollingUpdate]

_Appears in:_
- [SandboxWarmPoolUpdateStrategy](#sandboxwarmpoolupdatestrategy)

| Field | Description |
| --- | --- |
| `Recreate` | RecreateSandboxWarmPoolUpdateStrategyType deletes stale unclaimed sandboxes immediately<br />so the pool only holds fresh sandboxes matching the current template. Already-claimed<br />sandboxes are never touched.<br />Note: This applies to changes in the template's SandboxBlueprint only. Changes to annotations, labels, or template-level policies do not trigger recreate.<br />Edits to podTemplate labels and annotations reach unclaimed sandboxes in place instead. The<br />pool resets their podTemplate labels and annotations to match the template, dropping any<br />set directly on those sandboxes. The Sandbox controller applies them to the existing Pods<br />without restarting them. Edits that only matter at Pod creation, such as an annotation an<br />admission webhook reads, take effect only on new Pods.<br /> |
| `OnReplenish` | OnReplenishSandboxWarmPoolUpdateStrategyType leaves stale unclaimed sandboxes in place.<br />A stale sandbox is only replaced with a fresh one when it is manually deleted, or when it<br />is claimed by a SandboxClaim (which removes it from the pool and triggers replenishment).<br />It does not apply podTemplate label and annotation edits to existing unclaimed sandboxes.<br />Already-claimed sandboxes are never touched.<br /> |
| `RollingUpdate` | RollingUpdateSandboxWarmPoolUpdateStrategyType incrementally replaces stale unclaimed<br />sandboxes with fresh ones matching the current template while preserving warm availability<br />according to rollingUpdate.maxSurge and rollingUpdate.maxUnavailable. Already-claimed<br />sandboxes are never touched.<br />Note: Replacement applies to changes in the template's SandboxBlueprint only. Changes to<br />annotations, labels, or template-level policies do not trigger replacement. Edits to<br />podTemplate labels and annotations reach non-stale unclaimed sandboxes in place instead,<br />matching Recreate: the pool resets their podTemplate labels and annotations to match the<br />template, dropping any set directly on those sandboxes, and the Sandbox controller applies<br />them to the existing Pods without restarting them. Edits that only matter at Pod creation,<br />such as an annotation an admission webhook reads, take effect only on new Pods.<br /> |


#### ShutdownPolicy

_Underlying type:_ _string_

ShutdownPolicy describes the policy for shutting down the underlying Sandbox when the SandboxClaim expires.

_Validation:_
- Enum: [Delete DeleteForeground Retain]

_Appears in:_
- [Lifecycle](#lifecycle)

| Field | Description |
| --- | --- |
| `Delete` | ShutdownPolicyDelete deletes the SandboxClaim on expiry.<br /> |
| `DeleteForeground` | ShutdownPolicyDeleteForeground deletes the SandboxClaim on expiry with foreground cascade deletion.<br /> |
| `Retain` | ShutdownPolicyRetain keeps the SandboxClaim on expiry and sets its Ready condition to False<br />with reason ClaimExpired.<br /> |


#### VolumeClaimTemplatesPolicy

_Underlying type:_ _string_

VolumeClaimTemplatesPolicy defines whether a SandboxClaim is allowed to inject or override volume claim templates.

_Validation:_
- Enum: [Disallowed Allowed Overrides]

_Appears in:_
- [SandboxTemplateSpec](#sandboxtemplatespec)

| Field | Description |
| --- | --- |
| `Disallowed` | VolumeClaimTemplatesPolicyDisallowed prevents a SandboxClaim from specifying any volume claim templates.<br /> |
| `Allowed` | VolumeClaimTemplatesPolicyAllowed allows a SandboxClaim to inject new volume claim templates, but not override existing ones.<br /> |
| `Overrides` | VolumeClaimTemplatesPolicyOverrides allows a SandboxClaim to inject new and override existing volume claim templates.<br /> |


