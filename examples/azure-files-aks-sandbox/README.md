# Persistent Agent Workspaces on AKS with Azure Files SSD (NFS 4.1)

## Overview

This example demonstrates how to back Kubernetes Agent Sandbox workspaces with **Azure Files SSD Provisioned v2 (`PremiumV2_LRS`, NFS 4.1)** on Azure Kubernetes Service (AKS) using the built-in `file.csi.azure.com` CSI driver.

Using a `ReadWriteMany` (RWX) NFS 4.1 volume instead of a `ReadWriteOnce` (RWO) block disk enables:

- **Cross-node & cross-AZ resume:** Destroy an idle sandbox and resume on any AKS node without waiting for cloud disk detach/attach or being pinned to a single availability zone.
- **Pre-mounted `SandboxWarmPool`:** Pre-warm sandboxes with the shared RWX PVC already mounted so claimed sessions can enter `/workspaces/<agent-id>` immediately.
- **High sandbox density:** Avoid per-VM Managed Disk attachment limits when running many stateful agent sandboxes per node.
- **Multi-agent collaboration:** Mount the same workspace across coordinating agents (for example, planner, coder, and reviewer).

This pattern works on both **standard AKS (`containerd`)** node pools and **AKS Pod Sandboxing (`runtimeClassName: kata-vm-isolation`)** node pools (where the AKS host mounts NFS 4.1 and exposes `/workspace` into the Kata microVM via `virtiofs`).

## Prerequisites

1. An AKS cluster running Kubernetes 1.35+ (Azure Files SSD Provisioned v2 requires Azure Files CSI driver `v1.35.0+`; on AKS 1.33/1.34, use `skuName: Premium_LRS` and omit `provisionedBandwidth` / `provisionedIops`).
2. The Agent Sandbox controller installed (see the [Installation Guide](../../README.md#installation)).
3. `kubectl` configured for your AKS cluster.

## Step 1: Create the Azure Files SSD (NFS 4.1) StorageClass and RWX PVC

Apply `storage-azurefiles.yaml` to create a metadata-tuned NFS 4.1 `StorageClass` (`nconnect=4`, `noatime`, `actimeo=30`) and a `100Gi` `ReadWriteMany` PVC:

```bash
kubectl apply -f storage-azurefiles.yaml
kubectl wait --for=jsonpath='{.status.phase}'=Bound pvc/agent-workspace-af --timeout=120s
```

> **Tip:** Coding-agent workloads are metadata- and IOPS-heavy (git, small files, test runs). Provisioned v2 lets you dial up `provisionedIops` independently of capacity (up to 5× the recommended value for the provisioned size). Keep ephemeral virtualenvs (`.venv`, `node_modules`) in pod-local `/tmp` and store git repositories and generated artifacts on `/workspace`.

## Step 2: Run a Persistent Agent Sandbox (Cross-Node Destroy → Resume)

Deploy `sandbox-azurefiles.yaml` (uncomment `runtimeClassName: kata-vm-isolation` if targeting an AKS Kata node pool):

```bash
kubectl apply -f sandbox-azurefiles.yaml
kubectl wait --for=condition=Ready sandbox/agent-af-turn1 --timeout=120s
```

Write workspace state inside the sandbox, then destroy it:

```bash
kubectl exec agent-af-turn1 -- sh -c "mkdir -p /workspace/demo && echo 'preserved across sandboxes' > /workspace/demo/state.txt"
kubectl delete sandbox agent-af-turn1
```

Recreate the sandbox (on any node) and verify the workspace persisted:

```bash
kubectl apply -f sandbox-azurefiles.yaml
kubectl wait --for=condition=Ready sandbox/agent-af-turn1 --timeout=120s
kubectl exec agent-af-turn1 -- cat /workspace/demo/state.txt
```

## Step 3 (Optional): Pre-Mounted `SandboxWarmPool` + `SandboxClaim`

Apply `warmpool-azurefiles.yaml` to keep warm sandboxes pre-mounted on the RWX Azure Files PVC and claim one on demand:

```bash
kubectl apply -f warmpool-azurefiles.yaml
kubectl wait --for=jsonpath='{.status.readyReplicas}'=2 sandboxwarmpool/af-warmpool --timeout=180s
kubectl wait --for=condition=Ready sandboxclaim/agent-session-claim-1 --timeout=60s
```

## Cleanup

```bash
kubectl delete -f warmpool-azurefiles.yaml --ignore-not-found
kubectl delete -f sandbox-azurefiles.yaml --ignore-not-found
kubectl delete -f storage-azurefiles.yaml --ignore-not-found
```
