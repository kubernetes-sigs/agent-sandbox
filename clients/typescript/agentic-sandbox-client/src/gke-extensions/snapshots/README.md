# GKE Pod Snapshots Extension for the TypeScript SDK

This module adds GKE Pod Snapshot support to the agent-sandbox TypeScript SDK.
It snapshots a running sandbox, suspends it with a snapshot, resumes it from
the latest snapshot, and restores it from a specific snapshot. It requires the
[GKE Pod Snapshot Controller](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/pod-snapshots).

## Components

- **`PodSnapshotSandboxClient`** wraps the core SDK client. CRD discovery
  starts at construction; its result surfaces on the first create/get call.
  A failed check is cached, so construct a new client after fixing the
  cluster.
  `createSandbox` and `getSandbox` return snapshot-aware handles.
  `deleteSandbox` and `enableAutoCleanup` clean up recorded manual triggers
  before deleting claims; `deleteAll` deletes claims first, then attempts
  trigger cleanup. Cleanup failures are logged without failing the deletion,
  so triggers may remain. The remaining client methods delegate to the core
  client unchanged.
- **`SandboxWithSnapshotSupport`** wraps a core SDK sandbox handle. `suspend`
  takes a snapshot before terminating the pod (skip it with
  `snapshotBeforeSuspend: false`). `resume` restores from the latest snapshot
  and verifies the restore; with no Ready snapshots it starts fresh and
  returns `restoredFromSnapshot: false` without verification, so check the
  result before assuming state was restored. `restore` targets a specific
  snapshot. `close` cleans up manual triggers before deleting the claim.
  Files, commands, watcher, and health/metadata calls delegate to the core
  handle, available as `.core`.
- **`SnapshotEngine`** (via `sandbox.snapshots`) manages snapshots directly:
  `create`, `list`, `delete`, `deleteAll`, and `cleanupTriggers`.

A sandbox restores only from its own snapshots. You cannot restore a new or
different sandbox from another sandbox's snapshot.

## Usage

```ts
import { PodSnapshotSandboxClient } from "agentic-sandbox-client";

const client = new PodSnapshotSandboxClient({ namespace: "sandbox-test" });
const sandbox = await client.createSandbox("python-counter-pool");
try {
  const snap = await sandbox.snapshots.create("my-first-snapshot");
  console.log(snap.uid);

  await sandbox.suspend(); // snapshots first, then suspends
  const resumed = await sandbox.resume(); // restores the latest snapshot
  console.log(resumed.restoredFromSnapshot, resumed.snapshotUID);

  await sandbox.suspend({ snapshotBeforeSuspend: false });
  const restored = await sandbox.restore(snap.uid); // restores a specific snapshot
  console.log(restored.restoredFromSnapshot, restored.snapshotUID);
} finally {
  await sandbox.close(); // cleans up triggers, then deletes the claim
}
```

Operations reject on failure. Classify errors with `instanceof`:
`SnapshotCRDNotInstalledError`, `SnapshotNotFoundError`, `SnapshotFailedError`,
`SnapshotNotSuspendedError`, `RestoreVerificationError`,
`SnapshotPartialFailureError` (carries the `deleted` UIDs), plus the core SDK's
`SandboxTimeoutError` and `SandboxNotFoundError`. Every wait takes `timeoutMs`
(180000 by default) and an `AbortSignal` via `signal`.

The suspend and resume/restore lifecycle paths wrap `SnapshotFailedError` and
`RestoreVerificationError` in a `SandboxError` that adds context. Inspect
`err.cause` to identify the typed error inside.

`SnapshotCRDNotInstalledError` means the controller is absent OR discovery
returned 403: check discovery permissions before reinstalling anything.

## Prerequisites

1. A **GKE standard cluster** (version >= 1.35.3-gke.1234000) running
   **gVisor** workloads with the Pod Snapshot Controller installed, a GCS
   bucket for snapshot state, and the required IAM permissions. See the
   [GKE Pod Snapshots documentation](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/pod-snapshots).
2. `PodSnapshotStorageConfig` and `PodSnapshotPolicy` resources. The policy
   must group snapshots by the label `agents.x-k8s.io/sandbox-name-hash`:

   ```yaml
   apiVersion: podsnapshot.gke.io/v1
   kind: PodSnapshotPolicy
   metadata:
     name: example-psp-workload
     namespace: sandbox-test
   spec:
     storageConfigName: example-pssc-gcs
     selector:
       matchLabels:
         app: agent-sandbox-workload
     triggerConfig:
       type: manual
       postCheckpoint: resume
     snapshotGroupingRules:
       groupByLabelValue:
         labels: ["agents.x-k8s.io/sandbox-name-hash"]
         groupRetentionPolicy:
           maxSnapshotCountPerGroup: 3
   ```

3. A `SandboxTemplate` with the gVisor runtime class and pod labels matching
   the policy selector, and a `SandboxWarmPool` referencing it.

## Differences from the Python and Go SDKs

- `resume` pins the restore annotation to the latest snapshot's UID and
  removes it best-effort when it returns, on success and on failure, like the
  Go SDK. Cleanup failures are logged without changing the operation's
  result, so the annotation can remain on the claim; operators may need to
  inspect it. Python clears the annotation and lets the controller choose.
- `restore` also removes the restore annotation best-effort when it returns.
  Python leaves the annotation on the claim.
- Suspend/resume wait on Sandbox conditions (generation-gated) through the
  core TS SDK lifecycle instead of polling pods.
- Operations return results and reject with typed errors instead of Python's
  response models with `success`/`error_code` fields.
- CRD discovery starts at construction, but the error surfaces on the first
  `createSandbox`/`getSandbox` call and stays cached on that client; Python
  and Go fail at construction. Construct a new client after a failed check.
- A timed-out cleanup request is not cancelled (the TS Kubernetes client
  cannot abort a sent request), so like the core SDK's suspend/resume it can
  still take effect in the background. The value-tested removal only ever
  targets the snapshot UID this operation pinned.
- The restore annotation is patched with a JSON Patch guarded by `uid` and
  `resourceVersion` test ops (the TS Kubernetes client sends JSON Patch
  only); Go and Python use merge patches. Conflicts and failed test ops
  retry with a fresh resourceVersion but the original claim UID, so a
  replacement claim is never pinned.
- Auto-cleanup cleans up recorded triggers for every tracked handle,
  including named claims, before the core client releases the handles. The
  named claims themselves stay in the cluster. `await using` on a client or a
  handle cleans up triggers and keeps named claims in the same way.
