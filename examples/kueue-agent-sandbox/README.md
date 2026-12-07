# Using Kueue with Agent Sandbox

## Overview

This example shows how to use [Kueue](https://kueue.sigs.k8s.io/) to control the admission of Agent Sandbox workloads and defines a default ResourceFlavor required by the ClusterQueue.

Kueue is designed for batch workloads that run to completion, while Agent Sandbox workloads are long-running. Instead of managing execution, Kueue acts as an admission controller to decide when sandbox workloads can start.

## Use Cases

- **Compute quota management**: Limit number of active sandbox workloads  
- **Admission control**: Queue workloads until resources are available  
- **Warm pool access**: Control access to limited resources (e.g., GPUs)  

## Prerequisites

- A cluster with Agent Sandbox installed.
- [Kueue](https://kueue.sigs.k8s.io/docs/installation/) v0.16 or later installed. Its default configuration already manages plain Pods, which is what the Sandbox controller creates.

## Step 1: Create the queue

From the repository root, move into this example:

```bash
cd examples/kueue-agent-sandbox
kubectl apply -f kueue-resources.yaml
```

[`kueue-resources.yaml`](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/examples/kueue-agent-sandbox/kueue-resources.yaml) creates three objects:

- `ClusterQueue` `cluster-queue` holds the quota, 1 CPU and 1Gi of memory in total.
- `LocalQueue` `user-queue` lets workloads in the `default` namespace use that quota.
- `ResourceFlavor` `default` is the one flavor the quota is defined for.

## Step 2: Create three sandboxes

```bash
kubectl apply -f sandboxes.yaml
```

[`sandboxes.yaml`](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/examples/kueue-agent-sandbox/sandboxes.yaml) creates three Sandboxes. Each one requests 500m CPU and 512Mi of memory, so two of them use the whole quota and the third has to wait.

The only Kueue-specific part is the label on the pod template:

```yaml
spec:
  podTemplate:
    metadata:
      labels:
        kueue.x-k8s.io/queue-name: user-queue
```

## Step 3: See one sandbox wait

Wait until Kueue has admitted two of the sandboxes, then look at the Kueue Workloads:

```bash
kubectl wait clusterqueue/cluster-queue --for=jsonpath='{.status.admittedWorkloads}'=2 --timeout=120s
kubectl get workloads -n default
```

Kueue creates one Workload per sandbox Pod. Two Workloads are admitted. The third one is not, because the queue has no quota left.

```bash
kubectl get sandboxes -n default
```

The two admitted sandboxes become Ready once their Pods start. The third stays not Ready, and its status only says that its Pod is Pending. Which of the three waits can differ between runs.

## Step 4: Free a slot

Delete one of the Ready sandboxes from Step 3, then wait for the remaining ones:

```bash
kubectl delete sandbox <ready-sandbox-name> -n default
kubectl wait --for=condition=Ready sandbox --all -n default --timeout=120s
kubectl get workloads -n default
```

Deleting it returns its quota. Kueue admits the waiting Workload, removes the scheduling gate, and the third sandbox starts. Its Workload now shows `ADMITTED` `True`.

## How it works

1. The Sandbox controller creates a Pod from the pod template, including the `kueue.x-k8s.io/queue-name` label.
2. Kueue's webhook adds a scheduling gate to the Pod, and Kueue creates a Workload for it.
3. Kueue admits the Workload once its requests fit in the ClusterQueue's remaining quota.
4. Kueue removes the scheduling gate, the Pod is scheduled, and the sandbox becomes Ready.
5. When the sandbox is deleted, its quota is returned and the next waiting Workload is admitted.

Only Pods with the queue label go through Kueue. Sandboxes without it start as usual.

## Important Note

Kueue controls when the sandbox starts, not how long it runs.

## Cleanup

```bash
kubectl delete -f sandboxes.yaml --ignore-not-found
kubectl delete -f kueue-resources.yaml
```
