# KEP-968: Automatic Suspension of Idle Sandboxes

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
    - [API Changes](#api-changes)
- [Scalability](#scalability)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

This KEP covers the idleness portion of [#968](https://github.com/kubernetes-sigs/agent-sandbox/issues/968): deciding that a Sandbox is idle, suspending it, and resuming it when traffic returns or a user asks. A Sandbox opts in with an `autoSuspension` field among its lifecycle fields. `sandbox-router` tells the Sandbox controller when the Sandbox is in use. Once the Sandbox has been idle for its timeout, the controller deletes the backing Pod and keeps the volumes, as it does for `operatingMode: Suspended`. It leaves `spec.operatingMode` at `Running`. Resume is minimal: the next request through the router gets a 503 that the client must retry, and causes the controller to create the Pod again.

## Motivation

A `Running` Sandbox keeps its Pod until a user suspends it ([KEP-694](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/docs/keps/694-kep-for-suspend-and-resume-for-beta/README.md)) or `spec.shutdownTime` passes. No component decides that a Sandbox is idle, so a Sandbox that nobody is using holds its resources. The [roadmap](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/roadmap.md) plans to "Automatically suspend inactive sandboxes and resume them upon traffic or API invocation".

The review of [#1160](https://github.com/kubernetes-sigs/agent-sandbox/pull/1160) asked for "a short KEP" that covers "the activity signal, who updates it, how often it's written, and how long-running work with no inbound traffic counts as activity". The review of [#1296](https://github.com/kubernetes-sigs/agent-sandbox/pull/1296) sketched a reconciler that decides from `spec.operatingMode` and `status.lastActivityTime` "without mutating spec". This KEP builds on that sketch and on #1296's activity endpoint, and adds authentication to the endpoint.

### Goals

- Define what counts as activity and which component records it.
- Suspend an idle Sandbox without the controller writing `spec`, and define how the Sandbox resumes.
- Change no behavior in a cluster whose operator leaves the feature off.

### Non-Goals

- Holding the request that resumes a Sandbox until its Pod is Ready ([#968](https://github.com/kubernetes-sigs/agent-sandbox/issues/968)).
- Deleting a Sandbox that has stayed suspended ([#849](https://github.com/kubernetes-sigs/agent-sandbox/issues/849)).

## Proposal

### User Stories

- As a platform operator with one long-lived Sandbox per user, I want the controller to delete an unused Sandbox's Pod and keep its volume, so that idle users do not hold compute.
- As a user whose agent runs a long build after I disconnect, I want the workload to report that it is busy, so that the controller does not suspend it mid-build.

### High-Level Design

```text
router: sees activity for Sandbox S (a request, an open connection, or a busy answer)
  → adds S to its list of unconfirmed Sandboxes
  → sends the list to each controller Pod in turn until the leader accepts it
leader: checks the caller, records the time for S, and confirms S in its response
router: keeps any activity for S newer than the confirmed report
leader: no new activity for the timeout, and every Ready router Pod is reporting
  → records the suspension in status, deletes the Pod, keeps the volumes
router: request for automatically suspended S → 503 with Retry-After, reports S
leader: sees the new activity → creates the Pod again
```

This KEP prefers to leave an idle Sandbox running rather than suspend one that someone is using, arguing that there is greater harm in suspending in-progress work. The controller leaves the Sandbox running when router reports are missing. A workload can answer a probe to say it is busy. A busy limit bounds how long those answers alone can postpone suspension.

**The controller decides from status.** `spec.operatingMode` records what the user asked for, so it stays `Running` through an automatic suspension. The Sandbox reports `Ready=False` with reason `SandboxAutoSuspended`, and the `Suspended` condition follows the same sequence as for `operatingMode: Suspended`, so `kubectl wait --for=condition=Suspended` works for both. For an automatic suspension the `Suspended` condition has the reason `AutoSuspended`. `spec.shutdownTime` still expires an automatically suspended Sandbox. Setting `operatingMode: Suspended` turns an automatic suspension into a manual one, and setting it back to `Running` resumes the Sandbox. The controller does not set `Finished` to `True` when it automatically suspends a Sandbox, because that would start a SandboxClaim's `ttlSecondsAfterFinished`. The controller does not automatically suspend a Sandbox whose `Finished` condition is `True`, so a Pod kept by `failedPodPolicy: Retain` stays.

**The router observes activity** (#1160: "the activity signal"). `sandbox-router` counts a request that passed its authorization check, and a request or connection that is still open. This traffic already passes through the router, so counting it changes no client, SDK or workload.

**The router's `--authz-mode` decides which requests count as activity.** The default mode, `allow-all`, allows every request. Anyone who can reach the router can then keep a Sandbox running, or resume it after an automatic suspension. Operators can restrict who reaches the router or use `scoped-token`. A request for an automatically suspended Sandbox resumes it, so that request has to pass the same check. The Sandbox has no Pod for the router to look up, so the router takes the UID from the Sandbox it watches instead. It returns 503 with `Retry-After` and sends a report only if the check passes.

**Traffic that bypasses the router does not count as activity.** A port-forward to the Pod is one example. The controller suspends a Sandbox that is used only that way, unless its workload answers the busy probe. Busy answers postpone suspension only up to the busy limit, if one is set. The proposed `sandboxd` endpoint answers busy while a client is connected to its gRPC port. When a new claim supplies its own timeout and omits the probe, the SDKs default the probe to that endpoint.

**The router reports, and only the controller writes** (#1160: "who updates it"). The router sends reports to an endpoint on the controller, and the controller writes `status.lastActivityTime`. The router has no write access to Sandboxes. The router has to know each Sandbox's `busyProbe` and whether the Sandbox is suspended. Today it watches Pods but not Sandboxes, so it gains a read-only watch on Sandboxes. The endpoint is off by default. Where the CNI does not enforce NetworkPolicies, a NetworkPolicy alone would let any Pod send reports. The router presents a ServiceAccount token that names the controller as its audience and lasts 10 minutes. The controller checks it with a TokenReview and then a SubjectAccessReview for `create` on `sandboxes/activity` in the Sandbox's namespace. Only the router's ServiceAccount gets that permission. The endpoint requires TLS.

**Only the leader accepts activity reports.** The leader decides when to suspend using the newest activity it holds between status writes. A dedicated headless Service gives each router Pod the address of every controller Pod, and the router Pod tries them in turn until the leader accepts its report. Each report includes that Pod's list of Sandboxes with activity the leader has not yet confirmed. The router clears only the activity the leader confirms. It includes newer or unconfirmed activity in its next report.

**The controller limits how often it writes activity** (#1160: "how often it's written"). Status writes are this feature's load on the API server and etcd, and a write for every request or busy answer would grow with traffic. The controller therefore writes the activity time to status only when it is at least half a timeout newer than the stored one. The number of writes is then limited by how many Sandboxes are in use, however many requests or probes arrive. The controller suspends a Sandbox one timeout after the newest reported activity time.

**The controller runs the idle timer.** The idle timer starts when a new Pod for the Sandbox becomes Ready, and each reported activity restarts it. Enabling `autoSuspension` on a Sandbox whose Pod is already Ready starts the timer then, including when a claim takes the Sandbox from a warm pool. Changing the timeout of an enabled policy does not restart the timer, so lowering it can suspend the Sandbox at once.

**The controller puts automatic suspension on hold while any Ready router Pod is not reporting.** A router Pod that cannot report may be the only one that saw a Sandbox in use. The ServiceAccount token sent with each report names the router Pod that sent it. The leader compares those names with the router's Ready Pods to see which ones are reporting. Automatic suspension is also on hold when no router Pod is Ready, or while a newly Ready router Pod has yet to report. The controller sets a new condition, `AutoSuspensionActive`, on each Sandbox that sets `autoSuspension`. While automatic suspension is on hold, a Sandbox whose idle timer runs out keeps its Pod, and the controller sets its condition to `False` so that a user can see why it is still running. The condition stays `True` on every other Sandbox, so a hold does not cause a status write for each one.

**After a restart or a leader change, the controller waits before it suspends anything.** A restart or a leader change loses the activity that the leader had not yet written to status. The new leader cannot tell which Sandboxes that activity belonged to, so the stored times alone are not enough to suspend from. It waits for a report from every Ready router Pod. After that, it suspends no Sandbox until that Sandbox's own timeout has passed. It does the same after a gap in reporting.

**A busy probe covers work with no traffic** (#1160: "long-running work with no inbound traffic"). An agent can keep working after its user disconnects, and without a signal from the workload the controller would suspend the Sandbox mid-task. A Sandbox can name a port and path. The router sends an HTTP GET there. A 200 response means the workload is busy, and any other response or a failed request means it is not. The router does not follow a redirect. A busy answer counts as activity, but it cannot resume a suspended Sandbox. The router sends the busy probe because it already has a network path to the Pod.

**A SandboxTemplate can set a busy limit for its claims.** Without one, a workload that keeps answering busy is never suspended. With `busyProbe.maxBusySeconds` set, busy answers alone keep a Sandbox running until at most one timeout plus `maxBusySeconds` after its last request, open connection or `resumeRequests` increase. If there has been none, the limit runs from the start of the idle timer. For example, with a timeout of 10 minutes and a limit of 30 minutes, a Sandbox whose last request came at 12:00 is suspended by 12:40, unless automatic suspension is on hold. The controller suspends it then even if work is still in progress or a client that bypasses the router is still connected. A new request through the router or a `resumeRequests` increase restarts the limit.

**A controller restart does not reset the busy limit.** The leader holds the time that the limit runs from in memory. A restart or leader change would lose it, and a workload that keeps answering busy would then get a new limit each time. The controller therefore needs that time in status. `status.lastActivityTime` cannot serve, because a busy answer moves it too. The controller stores the time in a separate field, `status.lastRoutedActivityTime`. For each Sandbox in a report, the router says whether it saw a request or an open connection, or only busy answers, so the controller knows when to update the field. It writes the field under the same rule as `lastActivityTime`, so the stored time can be up to half a timeout older than the last request. A new leader has only the stored time, so after a restart or leader change the limit can end that much early.

**The controller records the suspension, then deletes the Pod.** A request can arrive just as the timer runs out, and a delete with no check would remove the Pod under it. The controller first copies `status.lastActivityTime` to `status.autoSuspendedActivityTime`, with a write that fails if the Sandbox has changed, and deletes the Pod only if that write succeeded. The router reports a request at once when it has not recently reported that Sandbox. A report of a request or an open connection recorded before that write cancels the suspension, and a later one resumes the Sandbox. A user can also resume a Sandbox by raising `resumeRequests` on its `SandboxClaim`, and the SDKs' resume call does this. Removing `autoSuspension` from the Sandbox resumes it. A user who sets `operatingMode: Suspended` wants the Sandbox to stay suspended, so no request resumes it, and a client should not keep retrying. If that Sandbox sets `autoSuspension`, the router runs the same authorization check. After the request passes authorization, the router returns HTTP 409 with the reason and without `Retry-After`, or `FAILED_PRECONDITION` for gRPC, and sends no report. The controller rejects a report for it. If an automatically suspended Sandbox loses its status, the controller resumes it and starts its idle timer again.

**Suspension ends running work.** The controller deletes the Pod the same way as for `operatingMode: Suspended`. The Sandbox keeps the persistent volume claims created from `volumeClaimTemplates`. The workload loses its processes, memory and files stored only in the Pod. Its only chance to save anything is the Pod's termination grace period, including any `preStop` hook. Data can be lost if the workload needs longer, or if another component has to save data or unmount storage first. A template's `autoSuspension` applies to every SandboxClaim that uses it, with no separate opt-in.

**Metrics.** Names are proposals. The controller excludes automatic suspensions and resumes from the existing suspend and resume metrics.

| Metric | What it records | Label |
| --- | --- | --- |
| `agent_sandbox_auto_suspend_total` | Completed idle suspensions | None |
| `agent_sandbox_auto_resume_total` | Resumes from an automatic suspension | `trigger`: `request`, `resume_requests`, `spec_change` (`autoSuspension` removed), `other` |
| `agent_sandbox_auto_resume_latency_ms` | Time from the first accepted resume trigger to Sandbox Ready | None |
| `agent_sandbox_activity_reports_rejected_total` | Rejected reports | `reason`: `unauthenticated`, `forbidden`, `invalid`, `suspended` |
| `agent_sandbox_auto_suspend_on_hold` | 1 while the controller suspends no Sandbox because a Ready router Pod is not reporting, no router Pod is Ready, or the wait after a restart or leader change is running. Otherwise 0 | None |

#### API Changes

A user writes:

```yaml
spec:
  autoSuspension:
    inactivityTimeoutSeconds: 900
    busyProbe:
      port: 8080
      path: /busy
```

A `SandboxClaim` takes the same field under `spec.lifecycle`.

```go
// BusyProbe names an HTTP endpoint that the workload serves to report work in progress.
type BusyProbe struct {
	// +required
	Port int32 `json:"port"`
	// +required
	Path string `json:"path"`

	// maxBusySeconds is the longest that busy answers alone postpone suspension.
	// Unset means no limit.
	// +kubebuilder:validation:Minimum=300
	// +optional
	MaxBusySeconds *int32 `json:"maxBusySeconds,omitempty"`
}

// AutoSuspension configures automatic suspension of an idle Sandbox.
type AutoSuspension struct {
	// inactivityTimeoutSeconds is how long the Sandbox may go without activity
	// before the controller suspends it. A Sandbox must set it, and a
	// SandboxClaim may omit it when its SandboxTemplate sets it.
	// +kubebuilder:validation:Minimum=300
	// +optional
	InactivityTimeoutSeconds *int32 `json:"inactivityTimeoutSeconds,omitempty"`

	// busyProbe is the endpoint that sandbox-router polls for work in progress.
	// +optional
	BusyProbe *BusyProbe `json:"busyProbe,omitempty"`

	// resumeRequests is a number that a user increases to resume an automatically
	// suspended Sandbox, or to restart the idle timer of a running one. The
	// controller treats an absent value as zero. It acts once on an increase that
	// it observes above status.observedResumeRequests. A lower value, or removing
	// the field, only updates status.observedResumeRequests. While operatingMode
	// is Suspended, the controller records the value without restarting the timer
	// or queuing a resume.
	// Setting resumeRequests alone does not enable automatic suspension.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ResumeRequests *int32 `json:"resumeRequests,omitempty"`
}

// Added to Lifecycle on Sandbox and on SandboxClaim:
// +optional
AutoSuspension *AutoSuspension `json:"autoSuspension,omitempty"`

// Added to SandboxSpec, so that a Sandbox that sets autoSuspension sets a timeout:
// +kubebuilder:validation:XValidation:rule="!has(self.autoSuspension) || has(self.autoSuspension.inactivityTimeoutSeconds)",message="autoSuspension requires inactivityTimeoutSeconds"

// Added to SandboxTemplateSpec. It applies to every Sandbox claimed from the
// template. It must set inactivityTimeoutSeconds and may not set resumeRequests.
// +kubebuilder:validation:XValidation:rule="has(self.inactivityTimeoutSeconds) && !has(self.resumeRequests)",message="a template sets inactivityTimeoutSeconds and not resumeRequests"
// +optional
AutoSuspension *AutoSuspension `json:"autoSuspension,omitempty"`

// Added to SandboxStatus:
// +optional
LastActivityTime *metav1.Time `json:"lastActivityTime,omitempty"`
// +optional
AutoSuspendedActivityTime *metav1.Time `json:"autoSuspendedActivityTime,omitempty"`
// +optional
LastRoutedActivityTime *metav1.Time `json:"lastRoutedActivityTime,omitempty"`
// +optional
ObservedResumeRequests *int32 `json:"observedResumeRequests,omitempty"`
```

`autoSuspension` sits with the other lifecycle fields, as the #1160 review asked. The SandboxClaim controller copies the claim's `autoSuspension` to the Sandbox. After creating a claim, a user can add, change or remove only `resumeRequests`. A `SandboxTemplate` can also set the timeout and `busyProbe` for every Sandbox claimed from it. The SandboxClaim controller then refuses a claim that sets its own timeout or `busyProbe`. Such a claim can still set `resumeRequests`, so the timeout is optional on a claim. The SandboxClaim controller copies the template's policy when it creates the Sandbox or takes it from a warm pool. Later template edits apply only to future bindings. A user with permission to edit the bound Sandbox can change its policy directly. The SandboxClaim controller copies `resumeRequests` only when the Sandbox has an `autoSuspension` policy. The API refuses `busyProbe` on a Sandbox that uses `hostNetwork`, because the probe would reach node ports.

## Scalability

Status writes reach the API server and etcd. Routers send probe GETs directly to Pods. The table shows separate, rounded ceilings for sustained rates at the minimum 300-second timeout.

| Sandboxes in use | Sandboxes with a busy limit | Activity writes per second | Sent to etcd per minute | GETs per second per router replica | GETs per second, 2 router replicas |
| --- | --- | --- | --- | --- | --- |
| 10,000 | None | 67 | 40 MB | 133 | 267 |
| 10,000 | All | 133 | 80 MB | 133 | 267 |
| 15,000 | None | 100 | 60 MB | 200 | 400 |
| 15,000 | All | 200 | 120 MB | 200 | 400 |

Per timeout, count two activity writes per Sandbox in use and two more for each of those with a busy limit. The GET columns assume each router replica probes every Sandbox four times per timeout. Divide each total by the timeout in seconds to get rates per second. Both halve when the timeout doubles. For example, at a timeout of 600 seconds, 30,000 Sandboxes produce the same load as 15,000 do in the table.

**Status writes.** The rows marked All assume that `status.lastActivityTime` and `status.lastRoutedActivityTime` trigger writes separately as often as possible. The controller writes both fields together when both are due. The table excludes writes solely for resumes, `resumeRequests` changes or condition transitions. Each write stores the whole Sandbox, about 10 KB in the [tuning guide](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/docs/performance-tuning.md#managed-kubernetes-control-plane-checklist). During sustained claim creation, the tuning guide identifies a possible control-plane bottleneck around 100 Sandbox writes per second alongside Pod writes. The tuning guide gives no measured limit for activity writes.

**Busy probes.** Each router replica probes each Sandbox that sets `busyProbe` once per quarter of the timeout. It skips a Sandbox while it has an open request or connection to that Sandbox, because that already counts as activity. A busy answer from any replica restarts the idle timer, subject to the busy limit, so one replica that cannot reach a Pod cannot get a busy Sandbox suspended. Adding a replica does not raise any replica's rate. It adds that replica's probes to the total, and one more network path to each Pod.

**Reports and watches.** When reporting is on, each router replica sends at least one report to the controller every 5 seconds and holds one watch on Sandboxes.

## Alternatives

**1. A component patches `spec.operatingMode`.** [#970](https://github.com/kubernetes-sigs/agent-sandbox/pull/970), [#972](https://github.com/kubernetes-sigs/agent-sandbox/pull/972), #1160 and #1296 as first proposed did this. The patch writes a field that belongs to the user, so a user can no longer tell their own intent from the system's.

**2. A separate CRD and controller hold the policy.** The #1296 review offered this option beside the status-based sketch. It would add a second place to configure a Sandbox's lifecycle, and the #1160 review asked that new fields "consolidate with" `spec.lifecycle`.

**3. The router writes `status.lastActivityTime` itself, limited by an admission policy.** The controller would need no listener. However, the limit on the router would be a separate object that fails open wherever it is missing. The feature would also need Kubernetes 1.30, and the Sandbox would gain a second status writer.

**4. Activity lives in a `Lease` per Sandbox.** The #1296 review noted that a `Lease` would give "better robustness" but "will be much more complex". A `Lease` would make each activity write a tenth to a twentieth of the size, so etcd would keep less and the Sandbox watch would not include these writes. It would not reduce the number of writes, and it adds one object per Sandbox to create and clean up.

**5. Only a NetworkPolicy protects the endpoint.** This is #1296 after its first review, and its reviewers accepted it as a first step. Access control then "rests entirely on the NetworkPolicy, which not all CNIs enforce", and the review asked for authentication as a follow-up.

**6. The workload sends its own reports.** Each report would need its token checked against the API server, and those checks would grow with the number of busy Sandboxes. Each Pod would also need a network path to the controller, which the default NetworkPolicy blocks.
