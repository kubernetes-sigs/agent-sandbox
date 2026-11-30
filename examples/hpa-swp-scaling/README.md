# SandboxWarmPool Scaling with HPA (GKE Specific)

This example demonstrates how to use the Kubernetes Horizontal Pod Autoscaler (HPA) to scale a `SandboxWarmPool` based on custom metrics emitted by the agent sandbox controller.

> **Note:**
> This example is tailored to Google Cloud Platform (GCP) / Google Kubernetes Engine (GKE). It depends on GKE Managed Service for Prometheus and the Stackdriver Custom Metrics Adapter.

## Overview

In this example, we show how to scale a pool of warm sandboxes dynamically based on the rate of sandbox claims being created. This allows the system to maintain a ready supply of sandboxes as demand increases.

## Prerequisites

- A Google Kubernetes Engine (GKE) cluster.
- GKE Managed Service for Prometheus enabled.
- Custom Metrics Adapter installed on your cluster as described in the [GKE Documentation](https://docs.cloud.google.com/kubernetes-engine/docs/tutorials/autoscaling-metrics#step1).

## Steps to Run

1. **Setup Agent Sandbox**: 
   Create the namespace and apply the template and warm pool manifests.
   ```bash
   kubectl create namespace hpa-test
   kubectl apply -f python-sandbox-template.yaml
   kubectl apply -f sandboxwarmpool.yaml
   ```

2. **Expose metrics via GKE Managed Service for Prometheus**:
   Apply the `pod-monitoring.yaml` to enable metric scraping.
   ```bash
   kubectl apply -f pod-monitoring.yaml
   ```

3. **Configure the HPA**:
   Once the custom metric is exposed in Prometheus, you can connect it to the HPA configuration. We set the guardrails for scaling:
   - **Minimum Capacity**: 10 sandboxes 
   - **Maximum Capacity**: 100 sandboxes (sets a hard budget ceiling).
   - **Metric**: Raw Prometheus metric `agent_sandbox_claim_creation_total`, which the GKE Custom Metrics Adapter exposes to the HPA as `prometheus.googleapis.com|agent_sandbox_claim_creation_total|counter`. This is a counter metric that is incremented every time a sandbox claim is created.
   - **The Target**: 0.05 claims per second for each warm sandbox (`AverageValue`). The HPA aims for the claim rate divided by 0.05 replicas, within the min and max, so 1 claim per second keeps about 20 sandboxes warm.

   > **Note:**
   > In the GKE Custom Metrics Adapter, metrics from Prometheus Managed Service are mapped to the `prometheus.googleapis.com|...` format. In this example, `hpa.yaml` uses the adapter-mapped metric name `prometheus.googleapis.com|agent_sandbox_claim_creation_total|counter`, and the counter is evaluated as a rate of change (rate per second).

   ```bash
   kubectl apply -f hpa.yaml
   ```

4. **Generate load** to trigger scaling:
   ```bash
   python create-claim.py
   ```

5. **Verify scaling**:
   Run the following command to watch the HPA scale:
   ```bash
   kubectl get hpa -n hpa-test -w
   ```
   *Note: If you have `ts` from `moreutils` installed and want timestamped output, you can use: `kubectl get hpa -n hpa-test -w | ts '[%Y-%m-%d %H:%M:%S]'`*

   Example output:
   ```text
   [2026-11-30 13:03:19] NAME                 REFERENCE                             TARGETS               MINPODS   MAXPODS   REPLICAS   AGE
   [2026-11-30 13:03:19] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   0/50m (avg)           10        100       10         0s
   [2026-11-30 13:04:35] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   34m/50m (avg)         10        100       10         76s
   [2026-11-30 13:04:50] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   67m/50m (avg)         10        100       10         91s
   [2026-11-30 13:05:05] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   72m/50m (avg)         10        100       14         106s
   [2026-11-30 13:05:20] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   50m/50m (avg)         10        100       20         2m1s
   [2026-11-30 13:06:20] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   49m/50m (avg)         10        100       20         3m1s
   [2026-11-30 13:10:21] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   35m/50m (avg)         10        100       20         7m2s
   [2026-11-30 13:10:36] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   18m/50m (avg)         10        100       20         7m17s
   [2026-11-30 13:10:51] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   2m/50m (avg)          10        100       20         7m32s
   [2026-11-30 13:11:06] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   0/50m (avg)           10        100       20         7m47s
   [2026-11-30 13:15:22] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   0/50m (avg)           10        100       14         12m
   [2026-11-30 13:15:37] agent-warmpool-hpa   SandboxWarmPool/python-sdk-warmpool   0/50m (avg)           10        100       10         12m
   ```
  