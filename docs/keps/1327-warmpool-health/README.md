# KEP-1327: SandboxWarmPool health and template transition status

Status: provisional. Tracking: [#1326](https://github.com/kubernetes-sigs/agent-sandbox/issues/1326) and [#1327](https://github.com/kubernetes-sigs/agent-sandbox/issues/1327).

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
  - [High-Level Design](#high-level-design)
    - [API Changes](#api-changes)
    - [Passive Observation (Phase 1)](#passive-observation-phase-1)
    - [Source Receipts and Deadlines (Follow-up)](#source-receipts-and-deadlines-follow-up)
    - [Implementation Guidance](#implementation-guidance)
  - [Compatibility and Delivery](#compatibility-and-delivery)
  - [Validation](#validation)
  - [Design Review Decisions](#design-review-decisions)
- [Scalability](#scalability)
- [Alternatives](#alternatives)
- [References](#references)
<!-- /toc -->

## Summary

Define a common status model for SandboxWarmPool replenishment health and template transitions. A warm pool stores idle resources that Claims consume and the controller replenishes. The API should expose current stock, its relationship to the desired template, and durable evidence about replenishment or template evaluation. This KEP covers the semantics and naming requested by Janet Kuo for both issues. Phase 1 proposes extension-owned inventory, replenishment diagnosis, and passive template-readiness observation. Core Sandbox observation requests, source receipts, and evidence-dependent deadlines are follow-up work. Condition names and revision semantics remain under review.

## Motivation

The existing status reports `replicas`, `readyReplicas`, `selector`, and `observedGeneration`. Template content can change independently of the pool's generation. OnReplenish preserves existing Ready members until they are consumed or removed, so a pool with Ready stock can still have an unevaluated template. Recreate removes stale members, but continuous consumption can keep a healthy pool below desired stock throughout a template transition.

Operators need to answer several questions with distinct evidence:

| Question | Evidence |
| --- | --- |
| How much Ready stock exists now? | Current inventory counters; Claim-specific eligibility still applies. |
| Does stock meet the configured target? | Current counters and `spec.replicas`. |
| Which effective template has the controller observed? | Template source identity and an effective revision. |
| Does replenishment face a diagnosed obstruction? | Template errors and member conditions, interpreted with grace/admission rules. |
| Has the effective template produced an observed Ready member? | A durable observation associated with that revision. |
| How much old-template stock remains? | Membership and freshness observations, including terminating stale members where relevant. |

The goals are durable, queryable status; correct behavior through Claim consumption and restarts; and a common API foundation for [RollingUpdate #426](https://github.com/kubernetes-sigs/agent-sandbox/issues/426). The design preserves each strategy's replacement policy and limits additional status to information with a defined consumer and evidence source.

## Proposal

### User Stories

An operator diagnosing an empty pool can see whether normal refill is under way, creation is blocked, or members remain unschedulable beyond the configured grace period.

A GitOps controller applying a template can identify the observed source and distinguish an unevaluated template from one with recorded readiness evidence. Its policy can separately check the desired amount of Ready stock.

A platform using OnReplenish can retain existing stock without declaring an untested template successful or treating a lack of rotation demand as a timeout.

### High-Level Design

The recommended direction is to expose inventory facts continuously, diagnose specific replenishment obstructions, and evaluate template evidence in the context of actual refill or rotation demand. Phase 1 stores observations in `SandboxWarmPool.status` and uses the existing member status. Its template result records positive evidence or explicit uncertainty. A follow-up may add deadlines after specifying how to recover every relevant readiness observation.

Descriptive state names in this table are concepts under discussion:

| Scenario | Inventory and template evidence | Required interpretation |
| --- | --- | --- |
| Healthy refill with continuous Claims | Ready stock fluctuates below target; members can leave immediately after becoming Ready. | Report stock accurately. A deficit alone establishes demand, not a diagnosed template fault. |
| Idle OnReplenish after a template edit | Old Ready members remain; the new revision can have no members. | Existing stock can serve eligible Claims; current-template evaluation is pending. |
| First natural refill under OnReplenish | A member is requested from the current effective revision. | Evaluate that refill attempt; retain the lazy rotation policy. |
| Recreate with a valid template | Stale members drain and fresh members become Ready. | Record revision-scoped readiness evidence and current rotation facts. |
| Unscheduled members past grace | Member status supplies a specific scheduling diagnosis. | Surface the obstruction while preserving usable stock facts. |
| Scheduling-gated members | Admission policy intentionally delays scheduling. | Describe the admission wait using the existing readiness-grace rules. |
| Missing or unreadable template | Template identity or content cannot be freshly evaluated. | Expose the lookup failure and preserve the previous observation with its identity. |
| Desired replicas equals zero | There is no requested idle stock; old members can still be terminating. | Describe the zero-stock intent and actual members. Empty stock supplies no new readiness evidence. |
| Restart or status conflict | Committed status and persisted objects remain authoritative. | Resume the same evaluation and retain committed evidence. |
| Corrected template | The effective revision changes. | Scope evaluation and result to the new revision. |

#### API Changes

Candidate shared facts are `updatedReplicas`, `updatedReadyReplicas`, and observed template identity. Counts cover active, pool-owned members, with ownership and termination filtering consistent with current accounting. A successful controller list establishes observed inventory.

The proposed `updatedReplicas` and `updatedReadyReplicas` fields are optional `*int32` values with `omitempty` and `Minimum=0`. A non-nil value records an observed count, including an explicit zero. An unavailable member list or unresolved effective revision sets both fields to nil, which serializes as omitted and means unknown. Publish both counts with the source identity used to evaluate them. Existing `replicas` and `readyReplicas` retain their `int32,omitempty` representation. The new counters carry the known-versus-unknown distinction independently of conditions, which describe the observation failure separately.

This KEP defines the shared counter contract, including when to omit the fields. [KEP-426](https://github.com/kubernetes-sigs/agent-sandbox/pull/2569) consumes these counters for RollingUpdate. Whichever implementation lands first can add the shared fields and accounting using this contract for all update strategies.

When the member list fails, set both updated counters to nil and set `ReplenishmentBlocked` to `Unknown / ObservationFailed`. Still resolve the template source so the controller can retain `TemplateReadyObserved=True` for matching committed evidence. The outer reconcile attempts the status update on the list error path and retries on list or status errors. Existing integer counters remain last-known values on this path; generation equality alone does not certify fresh inventory. A successful list and source lookup recompute the updated counters.

The observed source needs enough identity to reject a stale result after a template edit or delete/recreate. Candidate information is reference name, UID, generation, and an opaque effective revision. UID/generation establish the observed source; the effective revision groups content with equivalent replacement semantics. Their exact representation requires API review.

The effective revision must handle metadata-only changes, secure defaults, failed-pod-policy normalization, and ordered volume-claim templates. The current raw blueprint hash includes metadata and has a semantic fallback during staleness evaluation. Hash-label compatibility and [#2075's metadata behavior](https://github.com/kubernetes-sigs/agent-sandbox/pull/2075) must be preserved. Policy-only changes that influence defaulting require an explicit decision: the raw-hash fast path can accept an unchanged blueprint while semantic comparison uses defaults influenced by template policy. The implementation must define this equivalence without changing existing replacement behavior implicitly.

`updatedReplicas` and `updatedReadyReplicas` use the same effective-revision definition. An equivalent member can count even when its raw hash label differs. Terminating members stay outside the active counters. A rotation-completion predicate must also inspect terminating stale members; subtracting the two active counters alone does not establish that stale stock has disappeared. A stock-fullness or rotation-completion observation remains a current fact and may change after another Claim.

Add a `conditions` array with the agreed condition contract. Use `metav1.Condition`, map semantics keyed by type, observed pool generation, and persistent True/False/Unknown states. Template-scoped results also require their associated source/revision. A condition's presence alone conveys no success.

Candidate condition responsibilities for discussion are:

| Responsibility | Candidate name | Contract requiring review |
| --- | --- | --- |
| A diagnosed obstruction to required replenishment | `ReplenishmentBlocked` | **AbnormalTrue:** True means replenishment is obstructed; False means the observation found no replenishment obstruction; Unknown means observations are unavailable. Partial obstruction can coexist with useful Ready stock. |
| Durable evidence that a member matching the effective template reached Ready | `TemplateReadyObserved` | True means the pool committed a compatible Ready observation for the identified evaluation. Unknown means evaluation is deferred or a Ready observation could have been missed. Phase 1 exposes no negative deadline outcome. |

`ReplenishmentBlocked` has the `AbnormalTrue` polarity. Clients wait for it to be False when checking for replenishment health, and also verify observation freshness. `TemplateReadyObserved` is positive: clients wait for True when they require recorded template-readiness evidence. These names illustrate the semantic split and remain proposals. Compare `Progressing` against the same scenario table. Keep derivable inventory fullness in the existing counters unless an additional condition has a demonstrated client need. Evidence of one Ready member has a narrower meaning than sustained runtime health; readiness probes and any stabilization requirement need documentation.

The proposed Phase 1 condition table makes the naming review concrete. Reason names are proposals alongside the condition names.

| Condition | Situation | Status and reason |
| --- | --- | --- |
| `ReplenishmentBlocked` | A required observation failed, so obstruction cannot be determined | Unknown / `ObservationFailed` |
| `ReplenishmentBlocked` | Desired stock is zero, or healthy stock satisfies demand and no members are held past grace | False / `NoReplenishmentRequired` |
| `ReplenishmentBlocked` | A create deficit requires a template that cannot be resolved or hashed | True / `SandboxTemplateError` |
| `ReplenishmentBlocked` | Required creation or replacement was rejected by the API server | True / `ReplenishmentError`; clear after a successful reevaluation |
| `ReplenishmentBlocked` | Pool-owned members remain unschedulable or scheduling-gated past grace | True / `HoldingUnschedulable`, `HoldingSchedulingGated`, or `HoldingUnschedulableAndSchedulingGated` |
| `ReplenishmentBlocked` | Refill is proceeding or waiting for its configured pacing budget | False / `ReplenishmentPending` |
| `TemplateReadyObserved` | Source lookup failure | Unknown / `TemplateObservationFailed`; retain previous evidence and its identity |
| `TemplateReadyObserved` | Resolved source matches the evaluation with committed Ready evidence, including on a member-list failure or at zero replicas | True / `ReadyObserved` |
| `TemplateReadyObserved` | Source is resolved, member listing failed, and the current evaluation has no committed Ready evidence | Unknown / `ObservationFailed` |
| `TemplateReadyObserved` | No committed Ready observation and no evaluation demand, including zero replicas | Unknown / `EvaluationDeferred` |
| `TemplateReadyObserved` | Demand exists and passive observation has no committed Ready evidence, including readiness changes, transfer, deletion, or controller unavailability | Unknown / `ObservationIncomplete`; a currently non-Ready member cannot establish the full readiness history. |

For replenishment, evaluate observation availability first, then zero demand, required template, API errors, and post-grace holds. Report both hold types using the combined reason when present. A missing template on a full idle OnReplenish pool affects template observation; it does not create a refill obstruction without a create deficit. These rules reuse the existing event diagnostics. A scheduling gate is an intentional admission wait, and its condition message must identify that wait explicitly.

Evaluate the template condition separately from current inventory. Resolve the source first. If resolution fails, retain the prior evidence with its identity and report `Unknown / TemplateObservationFailed`. Once the source is known, apply the evaluation identity rules below. Matching committed evidence keeps `ReadyObserved` even when the member list fails or demand is zero. Preserve `lastTransitionTime` when the status stays True. A list failure prevents recording new evidence for that pass. Without committed evidence for the resolved evaluation, report `Unknown / ObservationFailed` when listing fails, or evaluate current members and demand after a successful list.

Automation first verifies the pool generation and observed template identity. It can then distinguish `ReadyObserved` from the deferred, failed-lookup, or incomplete observations. The condition message can describe current non-Ready members, while the status remains Unknown until positive evidence is committed. Ready-count checks remain available for clients that require a particular stock level.

#### Passive Observation (Phase 1)

A Sandbox can become Ready and be claimed between two pool reconciliations. The current Claim controller can also adopt a non-Ready member with observed Pod IPs as a fallback. `completeAdoption` removes the warm-pool and blueprint-hash labels and transfers ownership to the Claim. The pool's ordinary membership query consequently loses that member before its eventual readiness may be observable. A current list or an in-memory watch callback provides an incomplete history.

Phase 1 uses passive observation. The WarmPool controller records a positive observation in pool status when it reads a non-terminating, pool-owned member that matches the current effective revision and has `Ready=True` for its observed Sandbox generation. Check the owner UID and the Ready condition's `observedGeneration` against the same Sandbox snapshot used for the compatibility check. A stale Ready condition cannot certify a newly changed spec. Reuse the existing inventory predicates for counts; the durable template observation additionally requires this generation attribution.

An evaluation identifies the source and effective revision whose readiness the pool is observing. Pool status holds one evaluation identifier associated with the pool UID, template reference, template UID, and effective revision, plus at most one accepted Ready observation. The observation records its source Sandbox UID, generation, and Ready transition time. It describes a compatible member observed Ready; current inventory continues to follow later readiness changes and consumption.

Persist the evaluation and accepted observation together with the corresponding template identity in a coordinated pool status update. An evaluation identifier is local to pool status. Member creation, Claim adoption, and deletion proceed through their existing paths. Phase 1 adds no observation requests, receipts, or retention finalizers to Sandboxes, and no acknowledgment write to the Claim path.

A committed positive result survives member adoption, deletion, stock depletion, and controller restart while the same evaluation remains current. Repeated observations are idempotent. If a status write conflicts, read the current pool and template and recompute before retrying. If its response is lost, read back pool status to determine whether the evidence committed. If the result is absent and its source observation is no longer available, report `ObservationIncomplete` when demand exists. The Claim proceeds without waiting for evidence persistence.

Every changed pool status write must carry the `metadata.resourceVersion` of the pool snapshot used to compute it. Use `client.MergeFromWithOptions(oldPool, client.MergeFromWithOptimisticLock{})` on the status subresource. Plain `client.MergeFrom` omits that precondition and permits a stale cached reconcile to overwrite newer evidence. On conflict or an uncertain response, read the pool directly from the API server, verify its UID, and recompute against current template/member observations. Preserve a newer evaluation and its accepted evidence; attaching a fresh resource version to an old computation is insufficient. These rules also apply to observation-failure updates.

With fresh source and membership observations, a demanded evaluation without committed evidence reports `Unknown / ObservationIncomplete`. This applies even when all currently listed members are non-Ready: a consumed member or a missed True-to-False transition may already have supplied readiness evidence. An evaluation with no demand and no evidence reports `EvaluationDeferred`. A later compatible Ready observation can establish `ReadyObserved`.

Use the persisted evaluation identity to fence delayed computations. When the controller observes a change in template reference, UID, or effective revision, it starts a new evaluation and discards prior success for that evaluation. An observed A-to-B-to-A sequence creates distinct evaluation identifiers. Metadata-only edits with equivalent runtime content refresh source identity and preserve accepted evidence. The effective-revision definition follows existing replacement semantics, including its treatment of equivalent content. A delayed update must match the current pool UID, source, and evaluation before committing evidence.

The Phase 1 lifecycle is:

| Event | Behavior |
| --- | --- |
| First observation of a template or an observed source/revision change | Record the new evaluation and source identity; accept compatible current Ready evidence, otherwise report deferred or incomplete observation according to demand. |
| Idle OnReplenish after a template edit | Preserve lazy rotation and report `EvaluationDeferred` until demand or compatible Ready evidence is observed. |
| Metadata-only edit with equivalent effective content | Refresh source identity and preserve the evaluation and committed evidence. |
| Continued Claims, positive scaling, or a strategy change | Reevaluate current demand and inventory; retain committed evidence for the same source/effective revision. |
| Scale to zero | Preserve committed success; report `EvaluationDeferred` for an evaluation without accepted evidence. |
| Member-list failure | Clear both updated counters and report `ReplenishmentBlocked` as `Unknown / ObservationFailed`. Resolve the source independently. Retain True and its transition time for matching committed evidence; a resolved evaluation without evidence reports `ObservationFailed`. |
| Source lookup failure | Retain previous evidence with its identity and report `TemplateObservationFailed`; restore it only after the same source/evaluation is resolved. |
| Ownership transfer, deletion, or restart before evidence commits | Reuse committed pool status; an unrecorded observation that cannot be recovered leaves `ObservationIncomplete` when demand exists. |
| Pool delete/recreate under the same name | Use the new pool UID; old evidence and delayed writes belong to the previous pool. |

Passive observation bounds its claim to evidence the pool has committed. Reliable negative readiness deadlines require the additional protocol below and are outside Phase 1.

#### Source Receipts and Deadlines (Follow-up)

A follow-up can evaluate source receipts if consumers need stronger history coverage or a negative deadline outcome. It requires separate API and behavior review before implementation. The protocol options remain:

| Protocol | Benefit | Requirement or tradeoff |
| --- | --- | --- |
| Persisted source provenance and readiness receipt | A published Ready observation survives later readiness changes and ownership transfer. | The core controller publishes Ready and an opaque request receipt atomically. Retention, discovery, and cleanup must cover deletion and restart. |
| Observation acknowledgment before relevant Claim transfer | An observed Ready member can leave after its evidence is committed. | Adds persistence to the Claim path and changes latency/failure behavior; pre-Ready adoption needs a separate policy decision. |
| Passive pool observation | Supplies Phase 1 positive evidence with existing Claim behavior. | Missing history remains `ObservationIncomplete`. |

If source receipts are selected, place the typed request directly on `SandboxSpec`, outside `SandboxBlueprint`, and its receipt in `Sandbox.status`. The request declares intent and carries an opaque token that the core controller copies verbatim. The WarmPool controller owns evaluation semantics and provenance. Keep this bookkeeping outside blueprint hashes and Pod replacement decisions. These additions affect core `agents.x-k8s.io/v1beta1` and require root-approver review.

Use one persisted token per evaluation before issuing `GenerateName`/`slowStartBatch` creates. New members carry it in the create call; existing-member enrollment uses a conditional spec update. Sandbox UID and verified generation identify each source, keeping pool status free of per-member pending-token lists or enrollment writes. The shared token groups evidence and preserves the existing creation-expectations behavior for uncertain create responses.

The core writer must publish Ready and its receipt atomically, retaining the receipt across later readiness changes while the request remains active. The pool validates provenance and commits accepted evidence before retiring the request. Retirement checks the Sandbox UID, expected token, and resource version. Request or finalizer cleanup after Claim adoption writes across controller ownership and needs explicit agreement. Crash recovery, lost responses, newer requests, and pool deletion require bounded, replayable cleanup and indexed discovery of retained sources. Legacy writers or clients that drop requests leave evidence incomplete.

A negative deadline result additionally requires complete enrollment and recovery of every relevant source through the deadline. A proposed readiness-evaluation budget would start at refill or replacement demand, persist its identity and start time, and retain that clock across retry/restart. Use an optional `*int32` spec field with a `Seconds` suffix and `Minimum=1`; omission disables expiry. Idle OnReplenish defers the start, and scale-to-zero or strategy changes need explicit pause/restart rules. `lastTransitionTime` alone cannot identify successive evaluations.

`ReadinessObservationDeadlineExceeded` remains a follow-up result. Evidence gaps produce `ObservationIncomplete`, and pending receipt recovery delays a negative decision. Review must establish retention bounds, upgrade/downgrade behavior, and the cost of spec/finalizer writes and Claim coordination before accepting this protocol.

#### Implementation Guidance

Start from [the WarmPool API](../../../extensions/api/v1beta1/sandboxwarmpool_types.go), [the WarmPool controller](../../../extensions/controllers/sandboxwarmpool_controller.go), and [Claim adoption](../../../extensions/controllers/sandboxclaim_controller.go). Phase 1 uses existing Sandbox status and adds fields only to the extension API. The follow-up source-receipt option would also require [the core Sandbox API](../../../api/v1beta1/sandbox_types.go) and [the core controller's Ready calculation and status write](../../../controllers/sandbox_controller.go). Reuse membership/ownership filtering, readiness-grace logic, template comparison, and error evidence. The current in-memory `notProgressing` map controls event emission; durable evaluation history belongs in persisted state.

Use one defined owner for each condition and a coordinated, resource-version-conditional pool status update. Recompute from a fresh pool object after conflicts; preserve unrelated conditions. A failed member List must reach the shared status writer with omitted updated counters and the independently evaluated template condition. Commit template source observation consistently with its associated outcome. Controller memory is an optimization over persisted facts.

Coordinate revision and inventory fields with #426 and metadata semantics with #2075. [Warmup concurrency #2104](https://github.com/kubernetes-sigs/agent-sandbox/pull/2104) also affects wait duration and the definition of outstanding warmup. Audit callers of shared lifecycle predicates so exposing status preserves adoption, deletion, and refill capacity behavior.

### Compatibility and Delivery

Phase 1 defines the shared updated counters and adds observed template identity, `ReplenishmentBlocked`, and passive `TemplateReadyObserved` to the extension API. It reuses the counter implementation if RollingUpdate ships it first. Its additions are optional and preserve existing replacement, adoption, and stock-count behavior. A KEP approval must state the accepted scope; `provisional` records the current review status.

Older extension controllers omit these fields when decoding a pool, so their merge patches can retain frozen Phase 1 state while keeping `status.observedGeneration` current. An unchanged template identity and matching generation therefore cannot detect an unsupported writer. Phase 1 requires explicit downgrade cleanup.

The implementation must ship a downgrade procedure with these steps:

1. Pause automation that relies on Phase 1 observations. Stop every Phase 1 extension-controller replica and wait for in-flight status writes to finish before cleanup.
2. With the Phase 1 CRD still installed, freshly read each pool and patch its status using an unstructured or raw client with a resource-version precondition. Remove both updated counters, observed template identity, evaluation identity, and accepted evidence. Set the two Phase 1 conditions to `Unknown / ControllerVersionUnsupported`, retaining their entries and updating `lastTransitionTime` only when status changes. Preserve unrelated status, user spec, and existing inventory fields.
3. Verify cleanup for every existing pool before starting the older controller or reverting the CRD. Retry conflicts and keep Phase 1 automation paused if cleanup fails. Verify that old-controller reconciles leave the new fields absent and their conditions Unknown or absent. Pools created by the older controller start without these observations.

Consumers treat absent counters or missing/Unknown Phase 1 conditions as unavailable even when the pool generation matches. Phase 1-dependent actions remain disabled while the older controller runs. If an older schema prunes the conditions, their absence has the same Unknown meaning. On re-upgrade, the controller starts a fresh evaluation from current compatible Ready observations. Historical evidence discarded during downgrade remains incomplete until a new observation commits.

Core Sandbox request/receipt fields, cross-owner writes, retention finalizers, Claim acknowledgment, and readiness deadlines belong to a separately reviewed follow-up. Its rollout needs writer-compatibility detection, cleanup limits, and migration guidance for any behavior changes. Phase 1 requires no core controller protocol support.

### Validation

Phase 1 implementation acceptance requirements are:

| Layer | Requirement |
| --- | --- |
| Semantic table tests | Cover every scenario above. Assert `ReplenishmentBlocked=True` means obstruction and False means no diagnosed obstruction. Cover committed success at zero replicas, source lookup failure, and restoration of the same source. |
| API representation | Round-trip omitted and explicit-zero updated counters; reject negative counts. Verify condition persistence and association with template/evaluation identity. Core Sandbox schemas remain unchanged. |
| Member-list failure | Start with nonzero updated counters and committed success. Fail the next List without changing pool generation. Assert both updated counters are omitted and `ReplenishmentBlocked` is `Unknown / ObservationFailed`. For a matching source, verify `ReadyObserved` stays True with its original transition time. For a new evaluation, verify `ObservationFailed` with no inherited success. If source resolution fails too, verify `TemplateObservationFailed` and retain prior evidence under its own identity. Recover the observations and recompute the counters. |
| Real apiserver | Template-only edits preserve pool generation; status identifies the external source; metadata-equivalent changes preserve the evaluation. Pool status writes preserve spec intent and generation. |
| Conflict and crash boundaries | Against a real apiserver, read pool resource version R1, commit newer evidence at R2, and submit the stale R1 status patch. Assert HTTP 409 and preservation of the newer evidence, including for a delayed failure update. Re-read and recompute; also lose a successful response and restart. Lost uncommitted observations yield `ObservationIncomplete` when demand exists. |
| Readiness and attribution | Accept only pool-owned compatible members with current-generation Ready evidence. Race Claim-specific edits, a True-to-False transition, ownership transfer, and deletion with observation. Preserve accepted success; report uncertainty when evidence was missed. |
| Evaluation identity | Reject delayed writes from an old pool UID, template source, or observed A-to-B-to-A evaluation. Preserve accepted evidence on metadata-equivalent edits and demand changes. |
| Claim traffic and write cost | Keep Ready and pre-Ready adoption working without an observation acknowledgment. Exercise 300-member `GenerateName`/`slowStartBatch` refills and continuous Claims. Verify bounded pool status, existing creation expectations, and zero additional per-member or per-Claim observation writes. |
| Strategy and demand | Cover idle OnReplenish, first refill, Recreate, zero replicas, scaling, and strategy switches. A stock deficit alone supplies no template-failure diagnosis. |
| Actual readiness | Kind exercises a good template, failing container/readiness probe, scheduling pressure, and recovery with real ownership transfer. |
| Capacity and cleanup | Terminating stale members and failed deletes remain visible to the relevant inventory/rotation predicates. |
| Compatibility | Existing clients and hash labels retain their contracts. Populate nonzero counts and True evidence, stop the new writer, run downgrade cleanup, then run an old writer with unchanged pool generation and template. Assert new fields stay absent and consumers see Unknown while legacy inventory updates. Cover cleanup conflicts/failures, unrelated conditions, old-schema pruning, newly created pools, and fresh evaluation after re-upgrade. |

A source-receipt follow-up must additionally validate atomic Ready/receipt publication, conditional request retirement, bounded retention through adoption/deletion, source recovery after lost create responses, legacy writers, and deadline decisions at every crash boundary. These are prerequisites for that follow-up rather than Phase 1 implementation work.

### Design Review Decisions

Review Phase 1's condition names and polarity, the effective revision under policy/defaulting changes, and passive readiness semantics. Agree the exact optional status fields and their update rules with #426. Consumers need to confirm that positive evidence plus explicit uncertainty meets their first-stage needs.

Source-receipt storage, cross-owner cleanup, and negative deadlines require a separate decision once their costs and recovery guarantees are established. Their design details remain available above for that discussion.

## Scalability

Compute inventory in the existing reconciliation pass and reuse per-pass template comparisons. Phase 1 retains one evaluation and at most one accepted source observation in pool status. The storage bound is independent of the number of replenished or consumed members. Commit the first accepted success once; coalesce inventory and condition updates and write only when exposed facts change.

Passive observation adds no observation bookkeeping to Sandbox creation, Claim transfer, or deletion. It uses existing member discovery and avoids a history of consumed UIDs or namespace-wide scans for previously claimed members. High-churn validation measures pool status writes and verifies the absence of additional per-Claim or per-member observation writes. New metrics use bounded labels.

A follow-up receipt protocol must separately bound per-Sandbox provenance and retention during controller outages, retired evaluations, and pool deletion, and measure write amplification before adoption.

## Alternatives

Using only `observedGeneration` leaves external template changes untracked. A simple `Available` condition based on full stock conflates a target with the ability to provide a warm member; #1328 documents the project's decision.

A generic `Progressing` condition requires a definition for an idle pool, a busy replenishing pool, and lazy rotation. Its suitability is part of this KEP's review. Copying a workload rollout timer without that definition allows normal Claim traffic to change the apparent outcome.

Phase 1 selects passive observation with committed positive evidence and explicit uncertainty. Source receipts offer stronger coverage at the cost of core API changes and retention work; the follow-up requires a consumer need for that guarantee.

## References

- [Slack design discussion](https://kubernetes.slack.com/archives/C09QC8C676E/p1786602888722509): Janet requested one KEP covering both issues' condition semantics and naming.
- [Janet's architectural review on #1328](https://github.com/kubernetes-sigs/agent-sandbox/pull/1328#discussion_r3787632556).
- [#188 closing clarification](https://github.com/kubernetes-sigs/agent-sandbox/issues/188#issuecomment-5299659513).
- [#426 RollingUpdate proposal](https://github.com/kubernetes-sigs/agent-sandbox/issues/426#issuecomment-6436524333).
- [#2075 in-place metadata update](https://github.com/kubernetes-sigs/agent-sandbox/pull/2075).
