# Taking a snapshot (GKE Pod Snapshot)

- **Trigger:** Message · HTTPS :443 · AI agent apps (programs using the Python SDK) → Kubernetes API server (kube-apiserver)
- **Steps:** 1 · [Back to overview](../README.md)

On GKE, when the Python SDK creates a PodSnapshotManualTrigger through the API server, GKE Pod Snapshot picks it up and checkpoints the whole Pod (memory and filesystem) to Cloud Storage.
It requires GKE Standard, Pods on gVisor, a PodSnapshotStorageConfig and a PodSnapshotPolicy that selects the Pod; a trigger alone sets nothing up.
The agent-sandbox controller takes no part; the policy groups snapshots by the label it sets (sandbox-name-hash).
This applies only when the GKE feature is used.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Taking a snapshot (GKE Pod Snapshot)](diagrams/snapshot.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | AI agent apps (programs using the Python SDK) → Kubernetes API server (kube-apiserver) | Message trigger | 443 |
| 1 | Kubernetes API server (kube-apiserver) → GKE Pod Snapshot (a GKE feature) | GKE Pod Snapshot (picks up the trigger, saves to Cloud Storage) | 443 |

- **T.** The Python SDK's GKE extension creates a PodSnapshotManualTrigger with the Pod name in targetPod on the API server, then watches it until its condition reports Complete. The Go SDK has no snapshot API. In the upstream example the end of the trigger's name is substituted before applying. Counts are estimated.
- **1.** GKE picks up the trigger from the API server (this is GKE's own component, not part of agent-sandbox), checkpoints the Pod, and saves it to the Cloud Storage bucket named in the PodSnapshotStorageConfig. The example policy (10-podsnapshotpolicy.yaml, not included) keeps the Pod running after the checkpoint and keeps up to three snapshots per Sandbox.
