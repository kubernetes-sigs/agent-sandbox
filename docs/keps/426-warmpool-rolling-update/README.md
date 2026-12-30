# KEP-426: Support RollingUpdate Strategy for SandboxWarmPool

<!--
TOC is auto-generated via `make toc-update`.
-->

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
  - [High-Level Design](#high-level-design)
    - [Rolling Update Algorithm](#rolling-update-algorithm)
    - [Interaction with Claims, Broken Templates, and Mid-Rollout Changes](#interaction-with-claims-broken-templates-and-mid-rollout-changes)
    - [Coordination with KEP-1327 (#2204)](#coordination-with-kep-1327-2204)
    - [API Changes](#api-changes)
    - [Implementation Guidance](#implementation-guidance)
  - [Upgrade and Rollback](#upgrade-and-rollback)
- [Scalability](#scalability)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

Add a `RollingUpdate` update strategy to `SandboxWarmPool` (`extensions.agents.x-k8s.io/v1beta1`) with Kubernetes Deployment-style `maxSurge` and `maxUnavailable` knobs, an optional `minReadySeconds` stabilization window, fresh-first warm claim adoption during rollouts, and template-freshness inventory counters (`updatedReplicas` and `updatedReadyReplicas`) coordinated with [KEP-1327 (#2204)](https://github.com/kubernetes-sigs/agent-sandbox/pull/2204). When the referenced `SandboxTemplate` changes, `RollingUpdate` incrementally replaces stale unclaimed sandboxes with fresh ones while keeping warm capacity available for incoming `SandboxClaim`s.

## Motivation

`SandboxWarmPool` currently supports two update strategies:

- **`OnReplenish` (default):** Retains stale unclaimed sandboxes indefinitely until they are claimed or deleted. Warm availability is never disrupted, but old template revisions can linger indefinitely on quiet or partially utilized pools.
- **`Recreate`:** Deletes all stale unclaimed sandboxes immediately and causes `SandboxClaim` adoption (`getCandidate`) to reject stale candidates. On large production pools (for example, 15,000 warm pods taking ~7 minutes to recreate), `Recreate` drops warm capacity to zero and prevents warm sandbox creation for the entire rollout window, defeating the purpose of maintaining a warm pool.

Operators need a middle ground that refreshes the entire warm pool within a bounded time while preserving warm availability and serving warm sandboxes throughout the rollout, and without destroying warm stock if a newly pushed template is broken (for example, `ImagePullBackOff` or `CrashLoopBackOff`).

### Goals

- Introduce `updateStrategy.type: RollingUpdate` with Deployment-style `maxSurge` (default `25%`) and `maxUnavailable` (default `0`) parameters.
- Support an optional `spec.minReadySeconds` (default `0`) stabilization window before a Ready fresh member counts as available for replacing stale members.
- Preserve warm availability during rollouts: `SandboxClaim` adoption prefers Ready fresh members when available and falls back to Ready stale members rather than cold-starting.
- Protect warm capacity against broken templates: if fresh replacements fail to become available, stale Ready members are retained.
- Expose `status.updatedReplicas` and `status.updatedReadyReplicas` using the exact optional `*int32` known-versus-unknown contract coordinated with [KEP-1327 (#2204)](https://github.com/kubernetes-sigs/agent-sandbox/pull/2204).
- Remain non-breaking: `OnReplenish` stays the default strategy, and `Recreate` behavior is unchanged.

### Non-Goals

- Replacing already-claimed `Sandbox` objects (once claimed, ownership transfers to `SandboxClaim` and the pool no longer manages them).
- Rollout pause/resume, revision history, or automatic rollback.
- Replacing or duplicating KEP-1327's durable template-readiness conditions (`ReplenishmentBlocked`, `TemplateReadyObserved`), observed template source identity, or readiness observation deadlines; KEP-1327 owns the shared inventory counter contract consumed by this KEP (and composes cleanly on top of those counters if this implementation ships them first).
- Changing staleness semantics: metadata-only template edits (annotations or labels) still do not trigger replacement.

## Proposal

### User Stories

- **Zero-downtime large-fleet rollouts:** As a platform operator running a 15,000-sandbox warm pool under continuous claim traffic, I want template rollouts to replace stale sandboxes incrementally (`maxSurge: 25%`, `maxUnavailable: 0`) while claims continue receiving warm sandboxes, avoiding multi-minute availability blackouts.
- **Capacity-constrained rollouts:** As a cluster operator without headroom for surge pods, I want to configure `maxSurge: 0` and `maxUnavailable: 10%` so rollouts stay strictly within `spec.replicas` while maintaining at least 90% warm capacity.
- **Guard against crash-looping templates:** As an operator whose sandbox images lack strict readiness probes, I want to set `minReadySeconds: 30` so a broken image that briefly passes initial readiness does not cause the rollout to delete healthy stale sandboxes.
- **Rollout progress observability:** As an operator or GitOps controller, I want `status.updatedReplicas` and `status.updatedReadyReplicas` to show how many active pool members match the current template and are Ready, cleanly distinguishing `0` (observed zero matching members) from `nil` (member listing or template resolution failed / unknown).

### High-Level Design

#### Rolling Update Algorithm

Staleness detection reuses the existing `isSandboxStale` logic (fast path on `SandboxTemplateHashLabel` with semantic fallback via `compareSandboxBlueprint`, ignoring metadata-only edits).

When `updateStrategy.type == RollingUpdate` and the referenced `SandboxTemplate` resolves cleanly:

1. **Do not bulk-delete pool-owned stale members during filtering.** Unlike `Recreate`, `filterActiveSandboxes` retains pool-owned stale sandboxes as active members (orphaned stale sandboxes are still deleted immediately).
2. **Partition active members** (after stuck-sandbox GC):
   - `freshActive`: active pool-owned members deemed non-stale by `isSandboxStale` (matching both `sandboxTemplateRefHash` and the current effective `SandboxBlueprint`; `len == updatedReplicas`).
   - `staleActive`: active pool-owned members deemed stale by `isSandboxStale` (mismatched `sandboxTemplateRefHash` or non-equivalent `SandboxBlueprint`).
   - A **stale** member is **available** whenever its `Ready` condition is `True` (it is already serving warm claims; `minReadySeconds` does not disqualify recently-Ready stale stock).
   - A **fresh** member is **available** when its `Ready` condition is `True` and `now - Ready.LastTransitionTime >= minReadySeconds`.
   - `availableReplicas = freshAvailable + staleAvailable`.
   - `totalReplicas = len(activeSandboxes) + inactiveReplicas` (includes terminating and pending-deletion members so creates never overshoot while deletes lag).
3. **Resolve bounds** (for `desired = *spec.replicas > 0`):
   - `maxSurge`: `GetScaledValueFromIntOrPercent(rollingUpdate.maxSurge, desired, true)` (rounds **up**, default `25%`).
   - `maxUnavailable`: `GetScaledValueFromIntOrPercent(rollingUpdate.maxUnavailable, desired, false)` (rounds **down**, default `0`), capped at `desired`.
   - **Deadlock guard:** If `maxSurge == 0 && maxUnavailable == 0` (possible when `maxSurge: 0` and a small `maxUnavailable` percentage rounds down to `0` on a small pool), clamp `maxUnavailable = 1`, matching Kubernetes `Deployment` semantics.
   - `maxTotal = desired + maxSurge`.
   - `minAvailable = desired - maxUnavailable`.
4. **Active rollout (`len(staleActive) > 0 && desired > 0`):**
   - **Fresh creation (surge + refill):**
     ```text
     neededFresh = max(0, desired - len(freshActive))
     headroom    = max(0, maxTotal - totalReplicas)
     wantCreate  = min(neededFresh, headroom)
     ```
     Creates flow through the existing `maxBatchSize` cap, `MaxRefillRate` token bucket, `ReplenishDelay` (only active when `currentReplicas < desired`), and `expectations` gate. Rollout-initiated stale deletions do **not** arm the `ReplenishDelay` hold: when the controller deletes `N` stale members during a rollout, it decrements `observeMembersForReplenish`'s `lastMembers` baseline by `N` (symmetric to `noteReplenishCreates`), so `maxSurge: 0` waves replace deleted stale members immediately without waiting a full `ReplenishDelay`, while concurrent Claim-adoption drops still arm the hold as before.
   - **Stale deletion vs. excess deletion (mutually exclusive per reconcile pass):**
     Both deletion paths are gated on satisfied expectations (preventing phantom-surplus deletes against a stale cache) and **never run in the same reconcile pass**, so no member is double-counted and combined deletions cannot dip below `minAvailable`:
     - **When `currentReplicas > maxTotal` (excess deletion, e.g., mid-rollout scale-down):** Only excess deletion runs, targeting up to `min(currentReplicas - maxTotal, maxBatchSize)` members while **preserving the availability floor (`minAvailable`)**. Candidates are prioritized **unavailable before available**, and **stale before fresh** within each availability tier (`unready stale -> unready fresh -> stabilizing fresh -> available stale -> available fresh`), with deletions of available members capped at `max(0, availableReplicas - minAvailable)`. Thus, if scale-down leaves Ready stale members alongside unready or stabilizing fresh surge members, excess deletion trims unavailable members first and never reduces `availableReplicas` below `minAvailable`. Stale deletion is deferred until those deletion expectations are observed.
     - **When `currentReplicas <= maxTotal` (rolling-update stale deletion):** Excess deletion does not run (the excess threshold is `maxTotal`, preserving surge members). Partition `staleActive` into `staleUnavailable` and `staleAvailable`:
       - **Unavailable stale members** do not contribute to `availableReplicas` and may be deleted first (up to `maxBatchSize`) without violating `maxUnavailable`.
       - **Available stale members** may be deleted only while preserving `minAvailable`:
         ```text
         deleteAvailable = min(len(staleAvailable), max(0, availableReplicas - minAvailable))
         ```
         Stale deletions prioritize unavailable stale members first (newest first), then oldest available stale members first, and use `deletePoolSandbox` with UID/ResourceVersion preconditions so concurrent Claim adoption wins safely on `Conflict`.
5. **Stabilization requeue (`minReadySeconds > 0`):**
   If any Ready fresh sandbox has not yet elapsed `minReadySeconds` while `len(staleActive) > 0`, schedule a deterministic requeue for the earliest remaining stabilization duration (`minReadyDuration - elapsed`) so the rollout resumes immediately without waiting for resync.
6. **Rollout completion (`len(staleActive) == 0`):**
   Once no active stale members remain, the excess threshold returns from `maxTotal` to `desired` and creation/refill behaves identically to steady-state reconciliation, while excess trimming under `RollingUpdate` continues to delete unavailable and stabilizing (`< minReadySeconds`) members ahead of available members and cap available-member deletions at `max(0, availableReplicas - minAvailable)` (for `desired > 0`) so trimming after the last stale member leaves cannot drop `availableReplicas` below `minAvailable`. Note that as in KEP-1327, `updatedReadyReplicas == spec.replicas` alone does not guarantee zero terminating stale members (complete drain requires `replicas == updatedReplicas` and no terminating stale members), and until KEP-1327 publishes observed template identity, clients must account for the fact that editing `SandboxTemplate` does not bump `SandboxWarmPool.metadata.generation` (see [Coordination with KEP-1327 (#2204)](#coordination-with-kep-1327-2204)).
7. **Transient template resolution failure (`tmplErr != nil`):**
   While the referenced `SandboxTemplate` cannot be resolved or hashed, staleness is unknown: `status.updatedReplicas` and `status.updatedReadyReplicas` are set to `nil`, rollout creations and stale deletions are paused, and for `desired > 0` the excess-deletion threshold remains `maxTotal = desired + maxSurge` (rather than collapsing back to `desired`). Because a recently-Ready member (`elapsed < minReadySeconds`) could be either a stale member already serving warm Claims or a stabilizing fresh member, excess deletion uses a **conservative availability fallback** while `tmplErr != nil`: only **stabilized Ready** members (`Ready` and elapsed `minReadySeconds`) count toward `availableReplicas` (so `availableBudget = max(0, stabilizedReady - minAvailable)` never overestimates availability using potentially-stabilizing fresh members), while **all Ready members** (both recently-Ready and stabilized) are protected by `availableBudget` (so a recently-Ready stale member is never deleted when `stabilizedReady <= minAvailable`). Only unready (`!Ready`) members are trimmed unconstrained; when `availableBudget > 0`, recently-Ready members are trimmed ahead of stabilized Ready members, and if excess remains capped while any Ready member is still within `minReadySeconds`, the controller requeues for the earliest remaining stabilization duration. Retaining `maxTotal` avoids deleting in-flight surge members on a transient template error mid-rollout only to recreate them once the template resolves, while still allowing genuine scale-downs (including scale-to-zero, where `maxTotal = 0`) to proceed safely without violating `minAvailable`.

#### Interaction with Claims, Broken Templates, and Mid-Rollout Changes

- **Claim adoption (`SandboxClaimReconciler.getCandidate`):**
  - `Recreate`: stale candidates remain rejected.
  - `OnReplenish`: candidate selection is unchanged.
  - `RollingUpdate`: `SandboxClaim` **continues to adopt Ready stale members** rather than cold-starting, while **preferring available fresh members once they pass `minReadySeconds`**. To avoid O(N) cache `Get` scans through unready surge pods on 15k-pod pools while matching `isSandboxStale` semantics exactly, `queue.SandboxKey` carries `ResourceVersion uint64`, `Ready bool`, `ReadySince time.Time` (from the `Ready` condition's `LastTransitionTime`), `TemplateRefHash string` (from `sandboxTemplateRefHash`), and `TemplateHash string` — always derived directly from the semantic blueprint fields of `sandbox.Spec.SandboxBlueprint` (`PodTemplate.Spec`, `VolumeClaimTemplates` name+spec, `Service`, and normalized `FailedPodPolicy`, excluding metadata) in `sandboxEventHandler` for **both labeled and unlabeled** sandboxes. Because `TemplateHash` is always derived from the member's live `Spec.SandboxBlueprint`, any direct edit to a sandbox's blueprint (even without changing `SandboxTemplateHashLabel`) immediately produces a new hash, metadata-only template edits leave the expected semantic hash unchanged, and identical blueprints across legacy or labeled sandboxes collapse onto one hash. `SandboxClaimReconciler` maintains a per-template revision bucket (`namespace/name -> {UID, ResourceVersion, verdicts map[string]bool}`), automatically replaced/invalidated whenever `template.UID` or `template.ResourceVersion` changes and bounded to at most 64 cached non-current hash verdicts per template revision (falling back to a per-call verdict map if the cap is reached). Any candidate whose `TemplateRefHash != expectedRefHash` is stale; any candidate matching both `expectedRefHash` and the template's expected semantic blueprint hash (after `ApplySandboxSecureDefaults`) is fresh in O(1); and any non-matching `TemplateHash` under the matching `expectedRefHash` is evaluated via `compareSandboxBlueprint` **outside** the queue lock and cached in the revision bucket (handling any subtle `equality.Semantic.DeepEqual` equivalences such as nil vs. empty slices). To prevent requeued snapshots from overwriting newer metadata, `getCandidate` refreshes skipped/fallback keys from the fetched `Sandbox` object before re-adding, and `synchronizedQueue.Push` enforces monotonic `ResourceVersion` updates (ignoring duplicate `Push` calls with a strictly lower `ResourceVersion`). Candidates are ranked **Available+Fresh (`Ready` and elapsed `minReadySeconds`) -> Available+Stale (`Ready`) -> Stabilizing+Fresh (`Ready` fresh still within `minReadySeconds`) -> Unready+Fresh -> Unready+Stale** (with `NodeSpread` + FIFO within each tier). When `minReadySeconds > 0`, a briefly-Ready broken fresh image will not steal Claims from stabilized Ready stale stock until it passes `minReadySeconds`; if no Ready stale stock remains, Claims still adopt a stabilizing fresh member rather than cold-starting. When `minReadySeconds == 0`, the stabilizing tier is empty and selection reduces to `Ready+Fresh -> Ready+Stale -> Unready+Fresh -> Unready+Stale`. If template resolution transiently fails during adoption, `RollingUpdate` gracefully falls back to adopting any Ready member rather than stalling claims.
- **Claims shrinking the pool during a rollout:**
  - `maxUnavailable` bounds deletions initiated by the rollout controller, not Claim consumption. If heavy Claims push `availableReplicas <= minAvailable`, the rollout automatically stops deleting Ready stale members while normal refill creates fresh replacements. Every claimed stale member is replaced by a fresh one, accelerating convergence without sacrificing availability.
- **Broken new template:**
  - With default `maxUnavailable: 0` and `maxSurge: 25%`, surge creates up to `ceil(0.25 * desired)` fresh members. Because they never become available, `availableReplicas` never exceeds `minAvailable`, so zero Ready stale members are deleted and the pool continues serving 100% warm capacity. Stuck fresh members continue to follow `readinessGracePeriodSeconds` and `#1215` unschedulable/scheduling-gated holding (`WarmPoolNotProgressing`).
- **Second template edit mid-rollout (A -> B -> C):**
  - Requires no special state: `isSandboxStale` evaluates against template C, treating both A and B as stale and converging directly to C.
- **Scale to zero (`spec.replicas == 0`):**
  - `maxTotal = 0`; standard excess deletion drains all members cleanly.
- **Strategy switch:**
  - Switching `OnReplenish -> RollingUpdate` begins rolling out any existing stale members. Switching `RollingUpdate -> OnReplenish` halts stale deletions and trims any surge above `spec.replicas`. Switching `RollingUpdate -> Recreate` immediately deletes remaining stale members.

#### Coordination with KEP-1327 (#2204)

[KEP-1327 (#2204)](https://github.com/kubernetes-sigs/agent-sandbox/pull/2204) defines the broader `SandboxWarmPool.status` health and template-transition model and owns the single contract for the shared inventory counters:

- `status.updatedReplicas` (`*int32`, `omitempty`, `Minimum=0`)
- `status.updatedReadyReplicas` (`*int32`, `omitempty`, `Minimum=0`)

Both fields are populated on every reconcile for **all** update strategies (`OnReplenish`, `Recreate`, `RollingUpdate`), counting active pool-owned members deemed non-stale by `isSandboxStale` — matching both the referenced template identity (`sandboxTemplateRefHash`) and the current effective `SandboxBlueprint` (excluding terminating members, consistent with `freshActive` and coordinated with KEP-1327's source-identity and effective-revision contract). Following KEP-1327's omission contract, both fields are set to `nil` (omitted in JSON, meaning unknown) whenever **either member listing fails or effective template resolution/hashing fails**, rather than `0`. On a member-list error, the outer reconcile clears both updated counters (leaving existing `replicas` and `readyReplicas` at their last-known values) and attempts a status update before returning the error. Whichever implementation lands first can add these shared fields and accounting under this single contract.

**Client and GitOps gating before KEP-1327 lands:** Editing a `SandboxTemplate` in place does **not** increment `SandboxWarmPool.metadata.generation`, so immediately after a template edit (before the pool controller reconciles the updated template), `status.updatedReplicas == status.replicas` still describes the previous template. Until KEP-1327 publishes observed template source identity (`UID`/generation/effective revision) alongside these counters, GitOps clients that need to distinguish a finished rollout from an unstarted one should either:

1. **Use versioned `SandboxTemplate` names** and update `spec.sandboxTemplateRef.name`, which bumps `SandboxWarmPool.metadata.generation` so clients can gate on `status.observedGeneration == metadata.generation` together with `status.updatedReadyReplicas >= spec.replicas` and `status.replicas == *status.updatedReplicas` (and zero terminating stale members), or
2. **Verify pool members directly** after an in-place `SandboxTemplate` edit by confirming that active pool-owned `Sandbox` objects carry the new template hash/blueprint alongside the counter checks above.

KEP-1327 retains ownership of observed template source identity, durable conditions (`ReplenishmentBlocked`, `TemplateReadyObserved`), and readiness observation deadlines, which layer directly onto these counters without breaking changes.

#### API Changes

In `extensions/api/v1beta1/sandboxwarmpool_types.go`:

1. Add `RollingUpdate` to `SandboxWarmPoolUpdateStrategyType`:

```go
// +kubebuilder:validation:Enum=Recreate;OnReplenish;RollingUpdate
type SandboxWarmPoolUpdateStrategyType string

const (
	RecreateSandboxWarmPoolUpdateStrategyType      SandboxWarmPoolUpdateStrategyType = "Recreate"
	OnReplenishSandboxWarmPoolUpdateStrategyType   SandboxWarmPoolUpdateStrategyType = "OnReplenish"
	RollingUpdateSandboxWarmPoolUpdateStrategyType SandboxWarmPoolUpdateStrategyType = "RollingUpdate"
)
```

2. Extend `SandboxWarmPoolUpdateStrategy` with `rollingUpdate` and add `RollingUpdateSandboxWarmPool`:

```go
// SandboxWarmPoolUpdateStrategy defines the update strategy for the SandboxWarmPool.
// +kubebuilder:validation:XValidation:rule="self.type == 'RollingUpdate' || !has(self.rollingUpdate)",message="rollingUpdate may only be specified when type is RollingUpdate"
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
// +kubebuilder:validation:XValidation:rule="!((!has(self.maxUnavailable) || self.maxUnavailable == 0 || self.maxUnavailable == '0%') && (has(self.maxSurge) && (self.maxSurge == 0 || self.maxSurge == '0%')))",message="maxUnavailable and maxSurge cannot both be 0"
type RollingUpdateSandboxWarmPool struct {
	// maxUnavailable is the maximum number of sandboxes that can be unavailable
	// during the update. Value can be an absolute number (ex: 5) or a percentage
	// of desired replicas (ex: 10%). Absolute number is calculated from percentage
	// by rounding down. This cannot be 0 if maxSurge is 0.
	// Defaults to 0 so warm capacity is preserved during rollouts.
	// +optional
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:validation:XValidation:rule="type(self) == int ? self >= 0 : self.matches('^(100|[1-9]?[0-9])%$')",message="maxUnavailable must be a non-negative integer or a percentage between 0% and 100%"
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// maxSurge is the maximum number of sandboxes that can be created above the
	// desired number of replicas during a rolling update. Value can be an absolute
	// number (ex: 5) or a percentage of desired replicas (ex: 25%). Absolute number
	// is calculated from percentage by rounding up. This cannot be 0 if
	// maxUnavailable is 0.
	// Defaults to 25%.
	// +optional
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:validation:XValidation:rule="type(self) == int ? self >= 0 : self.matches('^(0|[1-9][0-9]*)%$')",message="maxSurge must be a non-negative integer or a non-negative percentage"
	MaxSurge *intstr.IntOrString `json:"maxSurge,omitempty"`
}
```

3. Add optional `minReadySeconds` to `SandboxWarmPoolSpec`:

```go
// minReadySeconds is the minimum number of seconds for which a newly Ready
// warm pool sandbox must remain Ready before it is considered available during
// a RollingUpdate (allowing stale sandboxes to be deleted). Defaults to 0
// (a sandbox is considered available as soon as it is Ready).
// +kubebuilder:validation:Minimum=0
// +optional
MinReadySeconds *int32 `json:"minReadySeconds,omitempty"`
```

4. Add `updatedReplicas` and `updatedReadyReplicas` to `SandboxWarmPoolStatus` (coordinated with KEP-1327):

```go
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
```

Example manifest:

```yaml
apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxWarmPool
metadata:
  name: my-warm-pool
spec:
  replicas: 100
  sandboxTemplateRef:
    name: my-template
  minReadySeconds: 10
  updateStrategy:
    type: RollingUpdate
    rollingUpdate:
      maxSurge: 25%
      maxUnavailable: 0
```

#### Implementation Guidance

- **API types & generation:** Update `extensions/api/v1beta1/sandboxwarmpool_types.go`, then run `make fix-go-generate`, `make fix-api-docs`, and `make lint-api`.
- **WarmPool reconciler (`extensions/controllers/sandboxwarmpool_controller.go`):**
  - Extend `resolveUpdateStrategy` to return `RollingUpdateSandboxWarmPoolUpdateStrategyType`.
  - In `filterActiveSandboxes`, keep pool-owned stale sandboxes active under `RollingUpdate` (delete stale immediately only under `Recreate` or for orphans).
  - In `reconcilePool`, compute fresh vs. stale membership once per pass (reusing `vettedHashes`) to populate `UpdatedReplicas` and `UpdatedReadyReplicas` across all strategies (setting both to `nil` whenever member listing or effective template resolution fails, while preserving last-known `Replicas`/`ReadyReplicas` on list errors).
  - Implement rolling-update create/delete budgets respecting `expectations`, `maxBatchSize`, `MaxRefillRate`, `ReplenishDelay` (discounting rollout-initiated stale deletions from `observeMembersForReplenish`'s `lastMembers` baseline so `maxSurge: 0` waves do not self-arm the hold), and `minReadySeconds` requeue deadlines, keeping stale deletion (`currentReplicas <= maxTotal`) and excess deletion (`currentReplicas > maxTotal`) mutually exclusive per pass.
  - Raise the excess-deletion threshold from `desiredReplicas` to `maxTotal` while stale members remain (`len(staleActive) > 0`) or while template resolution fails (`tmplErr != nil`, preventing surge churn on transient template errors). For **all** `RollingUpdate` excess deletions (whenever `desiredReplicas > 0`), cap protected deletions at `max(0, availableReplicas - minAvailable)`: when `tmplErr == nil`, sort unready and stabilizing (`< minReadySeconds`) fresh members ahead of available members (stale ahead of fresh within each tier); when `tmplErr != nil`, apply the conservative availability fallback (count only stabilized Ready members toward `availableReplicas`, trim unready members unconstrained, and protect all Ready members under `availableBudget` with recently-Ready trimmed ahead of stabilized Ready).
- **Claim adoption (`extensions/controllers/queue/simple_sandbox_queue.go`, `extensions/controllers/sandboxclaim_controller.go`):**
  - Add `ResourceVersion uint64`, `Ready bool`, `ReadySince time.Time`, `TemplateRefHash string`, and `TemplateHash string` to `queue.SandboxKey` and update them in `sandboxEventHandler` (`Create` and `Update`) and `synchronizedQueue.Push`, always deriving `TemplateHash` from the semantic fields of `sandbox.Spec.SandboxBlueprint`. Extend `sandboxEventHandler.Update` (which today pushes only on adoptability, warm pool, or `NodeName` changes) to **also push whenever `Ready`, `ReadySince`, `TemplateRefHash`, or `TemplateHash` changes** so queued readiness and blueprint metadata stay fresh. In `synchronizedQueue.Push`, reject duplicate metadata updates carrying a strictly older `ResourceVersion`, and in `getCandidate`, refresh skipped/fallback keys from the fetched `Sandbox` before re-adding them so requeued snapshots never overwrite newer readiness or template metadata.
  - In `getCandidate`, resolve `expectedRefHash`, `expectedSemanticBlueprintHash`, and `minReadySeconds` lazily for `RollingUpdate` pools, cache semantic freshness (`compareSandboxBlueprint`) in a per-template revision bucket (`{UID, ResourceVersion, verdicts map[string]bool}`, invalidated on revision change and bounded to 64 hash verdicts per template) outside the queue lock, and prefer `Available+Fresh -> Available+Stale -> Stabilizing+Fresh -> Unready+Fresh -> Unready+Stale` in `pickSmart`, falling back cleanly to any Ready member on transient template lookup error.
- **Testing:** Cover unit tests for surge-first, unavailable-first (including `maxSurge: 0` with `ReplenishDelay > 0` verifying rollout deletions do not arm the hold), combined, `minReadySeconds` (including claim adoption preferring stabilized stale over stabilizing fresh and post-rollout excess trimming preferring stabilizing over available fresh), transient template error mid-rollout (preserving surge and protecting recently-Ready members under the conservative availability fallback during scale-down), template-rename, labeled and unlabeled in-place blueprint edits, monotonic `ResourceVersion` queue updates, and spec+metadata-edit freshness in claim adoption, broken template preservation, active claims + fresh-first fallback, A->B->C mid-rollout change, mid-rollout scale-down (verifying mutually exclusive excess vs. stale deletion and unavailable-first excess trimming never dip below `minAvailable`), deadlock guard, and `updatedReplicas`/`updatedReadyReplicas` `nil`-vs-`0` semantics (including member-list failure and template-rename staleness); add an E2E test verifying zero warm-availability drops during template update.

### Upgrade and Rollback

- **Upgrade:** All schema additions (`RollingUpdate` enum value, `updateStrategy.rollingUpdate`, `spec.minReadySeconds`, `status.updatedReplicas`, `status.updatedReadyReplicas`) are additive and optional, and `OnReplenish` remains the default strategy. Apply the updated `SandboxWarmPool` CRD before rolling out the new controller binary so the API server accepts `RollingUpdate` specs and persists the new status fields.
- **Controller downgrade (CRD retained, older controller binary):** An older controller whose `resolveUpdateStrategy` only handles `Recreate` falls through to `OnReplenish` for any pool with `updateStrategy.type: RollingUpdate`. Stale-member replacement stops immediately, Claims continue adopting warm stock, and any in-flight surge above `spec.replicas` is trimmed back down to `spec.replicas` through normal excess deletion. Because an older controller omits `status.updatedReplicas` and `status.updatedReadyReplicas` on decode, its merge patches leave previously stored counter values frozen in etcd while still advancing `status.observedGeneration`. To match KEP-1327's shared counter downgrade contract, downgrade must run the same explicit cleanup before starting the older controller: (1) pause rollout-gating automation and stop all newer controller replicas, (2) with the newer CRD still installed, clear `status.updatedReplicas` and `status.updatedReadyReplicas` on each `SandboxWarmPool` via a resource-version-conditional status patch (preserving unrelated status, spec, and existing `replicas`/`readyReplicas` fields), and (3) verify cleanup completes before starting the older controller so consumers observe absent/unknown counters rather than stale persisted values.
- **CRD rollback (reverting the `SandboxWarmPoolUpdateStrategyType` enum):** Existing `SandboxWarmPool` objects already persisted in etcd with `updateStrategy.type: RollingUpdate` remain readable. When `CRDValidationRatcheting` is **disabled or unsupported** (Kubernetes `< 1.28`, by default on `1.28`–`1.29`, or on `1.30+` where the gate is explicitly disabled), any ordinary resource update or manifest re-apply to a stored `RollingUpdate` pool fails OpenAPI enum validation (`Recreate;OnReplenish`), whereas `/status` subresource updates validate only the status schema and can still succeed. When `CRDValidationRatcheting` is **enabled** (opt-in on Kubernetes `1.28`–`1.29`, enabled by default on `1.30+`), ordinary updates that leave `spec.updateStrategy.type` unchanged pass validation, while creating new `RollingUpdate` pools or changing `spec.updateStrategy.type` to `RollingUpdate` is rejected. Across all versions and gate states, structural schema pruning strips removed optional fields on write (`updateStrategy.rollingUpdate` and `spec.minReadySeconds` on resource writes; `status.updatedReplicas` and `status.updatedReadyReplicas` on `/status` writes). Before rolling back the CRD, switch any `RollingUpdate` pools back to `OnReplenish` (or `Recreate`) and remove `updateStrategy.rollingUpdate` and `spec.minReadySeconds` from manifests; any active surge will be trimmed automatically.

## Scalability

- **Large-pool rollout pacing (15,000+ pods):** Surge creations and stale deletions both remain bounded per reconcile by `maxBatchSize` (default `300`) and `slowStartBatch`, and surge creations consume tokens from `--sandbox-warm-pool-max-refill-rate`. A template edit affecting many large pools simultaneously will not overwhelm the API server or kube-scheduler.
- **Memory & API overhead:**
  - Staleness evaluation reuses the existing `vettedHashes` map per reconcile, keeping semantic `DeepEqual` comparisons O(unique template hashes) rather than O(replicas).
  - Storing `ResourceVersion`, `Ready`, `ReadySince`, `TemplateRefHash`, and `TemplateHash` on `queue.SandboxKey` adds five small fields per queued warm member (~80 bytes) and keeps `SandboxClaim` candidate selection O(1) in cache `Get` calls when thousands of unready surge pods are booting. The per-template verdict bucket retains up to 64 distinct non-current semantic blueprint hashes per template revision: in the common case (<= 64 concurrent distinct non-current blueprints under one template revision), semantic comparison runs at most once per unique blueprint; if more than 64 distinct non-current blueprints coexist under one revision, overflow hashes fall back to per-claim comparison (at most one comparison per overflow hash per claim, not per pod).
- **Cluster capacity headroom:** With default `maxSurge: 25%`, a pool briefly requests up to `1.25x` its steady-state pod count during rollout. Operators on tight quotas can tune `maxSurge` lower (for example, `5%` or `0` with `maxUnavailable: 5%`).
- **Status write amplification:** `updateStatus` already diffs against `oldStatus` before patching, so steady-state reconciles emit zero extra status writes.

## Alternatives

- **Default `maxUnavailable: 25%` (exact Kubernetes Deployment defaults):** Rejected because warm pools exist primarily to serve instant zero-cold-start capacity; defaulting `maxUnavailable` to `0` ensures out-of-the-box rollouts never intentionally dip below `spec.replicas` while still allowing operators to opt into non-zero `maxUnavailable` when cluster headroom is constrained.
- **Keep `minReadySeconds` nested inside `updateStrategy.rollingUpdate`:** Rejected in favor of top-level `spec.minReadySeconds` to match core Kubernetes workload APIs (`DeploymentSpec`, `DaemonSetSpec`, `StatefulSetSpec`), where `minReadySeconds` defines replica availability independently of the update strategy struct.
- **Reject stale members during `RollingUpdate` in `SandboxClaim` adoption (like `Recreate`):** Rejected because during the initial surge phase (or if a new template is broken), rejecting stale members forces cold starts and defeats the zero-downtime goal. Fresh-first with stale fallback gives the best of both worlds.
- **Omit `updatedReplicas` / `updatedReadyReplicas` until KEP-1327 lands:** Rejected because operators rolling out large pools need immediate visibility into rollout progress, and adopting KEP-1327's exact `*int32` optional contract avoids any future schema churn or breaking change when KEP-1327 lands.
