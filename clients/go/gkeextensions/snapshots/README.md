# GKE Pod Snapshots Extension for the Go SDK

This package adds GKE Pod Snapshot support to the agent-sandbox Go SDK. It
snapshots a running sandbox, suspends it with a snapshot, resumes it from the
latest snapshot, and restores it from a specific snapshot. It requires the
[GKE Pod Snapshot Controller](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/pod-snapshots).

## Components

- **`Client`** wraps the core SDK client and validates at construction that
  the cluster serves the `PodSnapshot` CRD. `CreateSandbox` and `GetSandbox`
  return snapshot-aware handles. `DeleteSandbox` and `EnableAutoCleanup`
  clean up recorded manual triggers before deleting claims; `DeleteAll`
  deletes claims first, then attempts trigger cleanup. Cleanup failures
  are logged without failing the deletion, so triggers may remain. The
  remaining client methods work unchanged.
- **`Sandbox`** wraps a core SDK sandbox handle. `Suspend` takes a snapshot
  before terminating the pod (skip it with `WithoutSnapshot()`). `Resume`
  restores from the latest snapshot and verifies the restore; with no Ready
  snapshots it starts fresh and returns `RestoredFromSnapshot=false` without
  verification, so check the result before assuming state was restored.
  `Restore` targets a specific snapshot. `Close` cleans up manual triggers
  before deleting the claim.
- **`Engine`** (via `Sandbox.Snapshots()`) manages snapshots directly:
  `Create`, `List`, `Delete`, `DeleteAll`, and `CleanupTriggers`.

A sandbox restores only from its own snapshots. You cannot restore a new or
different sandbox from another sandbox's snapshot.

## Usage

```go
// run returns errors instead of calling log.Fatal so the deferred Close
// also runs when a later operation fails.
func run(ctx context.Context) error {
    client, err := snapshots.NewClient(ctx, sandbox.Options{Namespace: "sandbox-test"})
    if err != nil {
        // snapshots.ErrCRDNotInstalled means the controller is absent OR discovery
        // returned 403: check discovery permissions before reinstalling anything.
        return err
    }

    sb, err := client.CreateSandbox(ctx, "python-counter-pool", "sandbox-test")
    if err != nil {
        return err
    }
    defer func() {
        if err := sb.Close(context.Background()); err != nil {
            log.Printf("sandbox close: %v", err)
        }
    }()

    snap, err := sb.Snapshots().Create(ctx, "my-first-snapshot")
    if err != nil {
        return err
    }
    fmt.Println(snap.UID)

    if err = sb.Suspend(ctx); err != nil { // snapshots first, then suspends
        return err
    }
    res, err := sb.Resume(ctx) // restores from the latest snapshot
    if err != nil {
        return err
    }
    fmt.Println(res.RestoredFromSnapshot, res.SnapshotUID)

    if err = sb.Suspend(ctx, snapshots.WithoutSnapshot()); err != nil {
        return err
    }
    res, err = sb.Restore(ctx, snap.UID) // restores the specific snapshot
    return err
}

func main() {
    if err := run(context.Background()); err != nil {
        log.Fatal(err)
    }
}
```

Errors classify with `errors.Is`: `ErrCRDNotInstalled`, `ErrSnapshotNotFound`,
`ErrSnapshotFailed`, `ErrNotSuspended`, `ErrRestoreVerification`, plus the
core SDK's `sandbox.ErrTimeout` and `sandbox.ErrSandboxDeleted`.

## Prerequisites

1. A **GKE standard cluster** (version >= 1.35.2-gke.1842000) running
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

## Differences from the Python SDK

- `Resume` pins the restore annotation to the latest snapshot's UID and
  `Restore` pins the requested snapshot. Both usually remove the annotation
  when they return. If Kubernetes denies the Sandbox watch after the SDK
  requests `Running`, the SDK returns Forbidden and keeps the target for Pod
  creation. When a retry on the same handle reconnects, `Resume` verifies and
  clears the pending target if the same claim still has it. If you no longer have
  the handle or cannot reconnect, verify that the new Pod restored the intended
  snapshot before removing the SandboxClaim annotation. The SDK logs cleanup
  failures.
  Python clears the annotation and lets the controller choose the snapshot.
  Python `Restore` leaves the annotation on the claim.
- Suspend/Resume wait on Sandbox conditions (generation-gated) instead of
  polling pods, reusing the core Go SDK lifecycle.
- Operations return `(result, error)` with sentinel errors instead of
  response models with `success`/`error_code` fields.
- The core SDK lifecycle operations (Suspend/Resume) carry OpenTelemetry
  spans; Engine operations add no spans of their own. The Go SDK has no
  Prometheus metrics.

## Integration test

`integration_test.go` runs against a real GKE cluster when
`INTEGRATION_TEST=1` is set; it is skipped otherwise. Configure the target
with `SNAPSHOT_WARMPOOL` and `SNAPSHOT_NAMESPACE`. The test uses a 15-minute
context, so pass `-timeout 20m` to leave room for deferred cleanup:

```bash
INTEGRATION_TEST=1 SNAPSHOT_WARMPOOL=python-counter-pool SNAPSHOT_NAMESPACE=sandbox-test \
  go test -race -timeout 20m ./clients/go/gkeextensions/snapshots/ -run TestIntegration -v
```
