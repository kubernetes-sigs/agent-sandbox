# Persistent Agent Workspaces on AKS with Azure Files SSD (NFS 4.1)

## Overview

This example demonstrates how to back Kubernetes Agent Sandbox workspaces with **Azure Files SSD Provisioned v2 (`PremiumV2_LRS`, NFS 4.1)** on Azure Kubernetes Service (AKS) using the built-in `file.csi.azure.com` CSI driver.

```mermaid
flowchart LR
    AF[(Azure Files SSD Provisioned v2<br/>NFS 4.1 · RWX PVC)]
    AF -->|subPath: agents/a1 · RW| S1[Sandbox 1 · Private Workspace]
    AF -->|subPath: shared/team · RW| S2[Sandbox 2 · Collaborative]
    AF -->|subPath: datasets · RO| S3[Sandbox N · Read-Only Data]
```

### Supported Storage Access Modes

Using a single `ReadWriteMany` (RWX) Azure Files SSD volume supports the three common agent storage patterns without hitting per-VM Managed Disk attach caps or cloud disk detach/attach delays:

- **Private Isolated Workspaces:** Mount a dedicated per-agent `subPath` (for example, `agents/<agent-id>`) into each `Sandbox` so an idle sandbox can be destroyed and resumed on any AKS node or availability zone with its git repo and files intact.
- **Collaborative Workspaces:** Mount the same `subPath` (for example, `shared/<team-id>`) read-write into multiple coordinating agent sandboxes (planner, coder, reviewer).
- **Shared Read-Only Datasets & Models:** Mount a common `subPath` with `readOnly: true` across many sandboxes simultaneously.

This pattern works on both **standard AKS (`containerd`)** node pools and **AKS Pod Sandboxing (`runtimeClassName: kata-vm-isolation`)** node pools (see [`examples/kata-aks-sandbox`](../kata-aks-sandbox)), where the AKS host mounts NFS 4.1 and projects `/workspace` into the Kata microVM via `virtiofs`.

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

> **Tip:** Coding-agent workloads are metadata- and IOPS-heavy (git, small files, unit tests). Provisioned v2 lets you dial up `provisionedIops` independently of capacity (up to 5× the recommended value for the provisioned size). Keep ephemeral virtualenvs (`.venv`, `node_modules`) in pod-local `/tmp` and store git repositories and generated artifacts on `/workspace`.

## Step 2: Run a Hardened Persistent Agent Sandbox (Destroy → Resume)

Deploy `sandbox-azurefiles.yaml`, which runs as non-root (`UID/GID 1000`), disables Kubernetes API token automounting (`automountServiceAccountToken: false`), drops all Linux capabilities, and mounts an isolated `subPath` (`agents/agent-1`) at `/workspace`:

```bash
kubectl apply -f sandbox-azurefiles.yaml
kubectl wait --for=condition=Ready sandbox/agent-af-turn1 --timeout=120s
```

Write workspace state (e.g., a git repo or file) inside the sandbox, then destroy it to simulate idle scale-to-zero:

```bash
kubectl exec agent-af-turn1 -- sh -c "mkdir -p /workspace/project && echo 'preserved across sandboxes' > /workspace/project/state.txt"
kubectl delete sandbox agent-af-turn1
```

Recreate the sandbox (on any AKS node) and verify the workspace persisted:

```bash
kubectl apply -f sandbox-azurefiles.yaml
kubectl wait --for=condition=Ready sandbox/agent-af-turn1 --timeout=120s
kubectl exec agent-af-turn1 -- cat /workspace/project/state.txt
```

## Step 3 (Optional): Pre-Mounted `SandboxWarmPool` + `SandboxClaim`

Apply `warmpool-azurefiles.yaml` to keep warm sandboxes pre-mounted on the RWX Azure Files PVC (with `networkPolicyManagement: Managed`) and claim one on demand:

```bash
kubectl apply -f warmpool-azurefiles.yaml
kubectl wait --for=jsonpath='{.status.readyReplicas}'=2 sandboxwarmpool/af-warmpool --timeout=180s
kubectl wait --for=condition=Ready sandboxclaim/agent-session-claim-1 --timeout=60s
```

> **Security note for multi-tenant warm pools:** Pre-mounting a shared RWX PVC root onto warm-pool pods is suited to single-tenant or collaborative agent pools. For strict multi-tenant isolation between unrelated users, either isolate each tenant with per-sandbox `subPath` mounts (Step 2) or separate PVCs per namespace/tenant.

## Cleanup

```bash
kubectl delete -f warmpool-azurefiles.yaml --ignore-not-found
kubectl delete -f sandbox-azurefiles.yaml --ignore-not-found
kubectl delete -f storage-azurefiles.yaml --ignore-not-found
```
