---
title: "Controller Metrics Reference"
linkTitle: "Controller Metrics"
weight: 34
description: >
  Prometheus metric families exposed by the Agent Sandbox controller.
---
<!-- The metric table on this page is generated into docs/metrics.md from the definitions in internal/metrics. -->
<!-- To regenerate it, run: `make generate-metrics-docs`. Everything else on this page is hand-written. -->

## Scraping the endpoint

The controller serves Prometheus metrics from `/metrics` on the address given by `--metrics-bind-address`, which defaults to `:8080`. The bundled manifests expose that port as the `metrics` port of the `agent-sandbox-controller` Service in the `agent-sandbox-system` namespace.

For a one-off local check, port-forward the Service:

```bash
kubectl -n agent-sandbox-system port-forward svc/agent-sandbox-controller 8080:8080
curl http://127.0.0.1:8080/metrics
```

For continuous collection with the Prometheus Operator:

- **Helm chart** — set `metrics.serviceMonitor.enabled=true` to create a `ServiceMonitor`, and `metrics.prometheusRule.enabled=true` to create a starter `PrometheusRule`. Both require the Prometheus Operator CRDs, and you will usually also need `metrics.serviceMonitor.additionalLabels` to match your Prometheus `serviceMonitorSelector`. See the [chart values](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/helm/README.md).
- **Plain manifests** — apply the standalone `ServiceMonitor` at [`dev/load-test/test-recipes/monitor/agent-sandbox-controller-monitor.yaml`](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/dev/load-test/test-recipes/monitor/agent-sandbox-controller-monitor.yaml), which scrapes the same port every 10 seconds.

{{% include-file file="additional/docs/metrics.md" %}}

## Availability

Not every family above is exported in every install.

- **Available in every install.** `agent_sandboxes`, recomputed on each scrape by a collector that lists every `Sandbox`; `agent_sandbox_build_info`, a constant gauge present for the whole life of the process; `agent_sandbox_creation_latency_ms`, emitted after an eligible Sandbox first reaches Ready; and the Sandbox lifecycle families (`agent_sandbox_suspend_*`, `agent_sandbox_resume_*`, `agent_sandbox_finished_total`, `agent_sandbox_expired_total`), which the core Sandbox controller records.
- **Require `--extensions`.** Every `SandboxClaim` family (`agent_sandbox_claim_*`) is recorded by the SandboxClaim controller, and `agent_sandbox_warmpool_size` is computed on each scrape by the warm pool collector. The manager only starts that controller and registers that collector when it is run with `--extensions`. Without that flag those families are absent entirely, not zero.
- **Require a timestamp the controller does not write.** The end-to-end latency families measure from an annotation stamped by something upstream, and are not recorded when it is missing. `agent_sandbox_client_claim_startup_latency_ms` needs `agents.x-k8s.io/client-first-requested-at`, which the Go and Python SDKs stamp and hand-written manifests do not; a missing annotation is skipped silently, and only an unparseable one is logged, at `-v=1`. `agent_sandbox_claim_startup_latency_ms` needs `agents.x-k8s.io/webhook-first-observed-at` from the optional [timestamp-injection webhook](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/dev/load-test/webhook-inject-timestamp/testing_webhook_guide.md), and does log the skip at `-v=1` when it is absent.

Those last two measure across a process boundary and inherit any clock skew between the client or webhook and the controller; `agent_sandbox_claim_controller_startup_latency_ms` does not.

## Label values

| Label | Values |
| --- | --- |
| `namespace` | Namespace of the `Sandbox`, `SandboxClaim` or `SandboxWarmPool`. |
| `launch_type` | `warm` when the Sandbox came from a `SandboxWarmPool`, `cold` otherwise. The claim latency histograms additionally report `unknown` when no Sandbox was resolved; `agent_sandboxes` never does, and reports a Sandbox carrying no launch-type label as `cold`. |
| `sandbox_template` | Name of the `SandboxTemplate` resolved for the object. When none can be resolved, `agent_sandboxes` and the lifecycle families report `unknown`, and the claim families and `agent_sandbox_creation_latency_ms` report `__unknown__`. The lifecycle families also report `unknown` whenever `owned_by` is `None`. `agent_sandbox_warmpool_size` has no `unknown` fallback. It counts a pool member without the `agents.x-k8s.io/sandbox-template-ref` annotation under the pool's `spec.sandboxTemplateRef.name`. |
| `created_by` | Component that created the object, normalized to `go-client`, `python-client`, `controller`, or `unknown`. |
| `owned_by` | `SandboxClaim` or `SandboxWarmPool` when one of those controls the `Sandbox`; `None` for any other controller, or for none at all. |
| `ready_condition` | `true` or `false`, from the `Ready` condition of the `Sandbox`. |
| `expired` | `true` when the `Ready` condition reason is `SandboxExpired`, otherwise `false`. |
| `operating_mode` | `Running` or `Suspended`, from `spec.operatingMode`. A Sandbox in `Suspended` mode frees its node capacity only once its `Suspended` condition is `True`. |
| `pod_condition` | `ready` when the adopted Sandbox was already Ready at adoption, `not_ready` otherwise. Despite the name this reads the Sandbox's `Ready` condition rather than the Pod's, and cold launches are always recorded as `not_ready`. |
| `warmpool_name` | The claim's `spec.warmPoolRef.name`. On a warm launch the adopted Sandbox's owning `SandboxWarmPool` is guaranteed to match it, since `verifySandboxCandidate` rejects a candidate owned by any other pool. On `agent_sandbox_warmpool_size`, the name of the `SandboxWarmPool`. |
| `result` | `requested`, `pod_terminated` or `error` on `agent_sandbox_suspend_total`. `requested`, `ready` or `error` on `agent_sandbox_resume_total`. |
| `reason` | `PodSucceeded` or `PodFailed`, the reason on the Sandbox's `Finished` condition. |
| `shutdown_policy` | `Retain` or `Delete`, from `spec.shutdownPolicy`. `Retain` is the default. |
| `sandbox_status` | `succeeded` or `failed` when the Sandbox's `Finished` condition is `True` (reason `PodSucceeded` or `PodFailed`), otherwise `ready` when its `Ready` condition is `True`, otherwise `pending`. |
| `git_version`, `git_commit`, `build_date`, `go_version`, `compiler`, `platform` | Build metadata baked into the controller binary. Constant for the lifetime of a process. |

`agent_sandbox_claim_creation_total` is incremented once per Sandbox the controller creates or adopts for a claim, not once per claim reaching Ready. Claim latency histograms use the `agents.x-k8s.io/claim-first-ready-at` annotation to record only the first time a claim goes Ready.

`agent_sandbox_creation_latency_ms` records the first Ready transition for Sandboxes newly observed after the controller's initial inventory. The controller keeps eligible Sandbox UIDs in memory until their first Ready observation or deletion; it stores no metric bookkeeping in Sandbox status or annotations. Readiness flaps, pod restarts, and suspension/resumption do not add another sample. All Sandboxes in the initial inventory are excluded, regardless of readiness, so controller restarts, upgrades, or leader failover may omit samples for Sandboxes still starting. For warm-pool members, the sample is recorded when the member first becomes Ready, including members that are never claimed.

`agent_sandboxes` needs no guard because the collector recomputes it from a live `Sandbox` list on every scrape, so its series disappear along with the sandboxes they describe, whereas every label combination the counters and histograms have observed stays in the process until it restarts.

## See Also

- [Performance Assessment]({{< ref "/docs/performance-assessment" >}}) — the load-test recipes that query `agent_sandbox_claim_startup_latency_ms` and `agent_sandbox_claim_controller_startup_latency_ms`, with the Prometheus queries and default thresholds they assert.
- [Sandbox Metrics]({{< ref "/docs/sandbox/metrics" >}}) — OpenTelemetry traces and metrics from the Python SDK, which are separate from the controller metrics on this page.
