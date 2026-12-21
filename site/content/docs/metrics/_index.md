---
title: "Controller Metrics Reference"
linkTitle: "Controller Metrics"
weight: 34
description: >
  Prometheus metric families exposed by the Agent Sandbox controller.
---
<!-- The metric and label tables on this page are generated into docs/metrics.md from the definitions in internal/metrics. -->
<!-- To regenerate them, run: `make generate-metrics-docs`. Everything else on this page is hand-written. -->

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

`agent_sandbox_claim_creation_total` is incremented once per Sandbox the controller creates or adopts for a claim, not once per claim reaching Ready. Claim latency histograms use the `agents.x-k8s.io/claim-first-ready-at` annotation to record only the first time a claim goes Ready.

`agent_sandbox_creation_latency_ms` records the first Ready transition for Sandboxes newly observed after the controller's initial inventory. The controller keeps eligible Sandbox UIDs in memory until their first Ready observation or deletion; it stores no metric bookkeeping in Sandbox status or annotations. Readiness flaps, pod restarts, and suspension/resumption do not add another sample. All Sandboxes in the initial inventory are excluded, regardless of readiness, so controller restarts, upgrades, or leader failover may omit samples for Sandboxes still starting. For warm-pool members, the sample is recorded when the member first becomes Ready, including members that are never claimed.

`agent_sandboxes` needs no guard because the collector recomputes it from a live `Sandbox` list on every scrape, so its series disappear along with the sandboxes they describe, whereas every label combination the counters and histograms have observed stays in the process until it restarts.

## Availability

The `agent_sandbox_claim_*` and `agent_sandbox_warmpool_*` families and `agent_sandbox_client_claim_startup_latency_ms` are recorded only when the controller runs with `--extensions`. Without that flag they are absent entirely, not zero. The other families do not need it.

The end-to-end latency families also need a timestamp the controller does not write. They measure from an annotation stamped by something upstream, and are not recorded when it is missing. `agent_sandbox_client_claim_startup_latency_ms` needs `agents.x-k8s.io/client-first-requested-at`, which the Go and Python SDKs stamp and hand-written manifests do not; a missing annotation is skipped silently, and only an unparseable one is logged, at `-v=1`. `agent_sandbox_claim_startup_latency_ms` needs `agents.x-k8s.io/webhook-first-observed-at` from the optional [timestamp-injection webhook](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/dev/load-test/webhook-inject-timestamp/testing_webhook_guide.md), and does log the skip at `-v=1` when it is absent.

Those last two measure across a process boundary and inherit any clock skew between the client or webhook and the controller; `agent_sandbox_claim_controller_startup_latency_ms` does not.

## See Also

- [Performance Assessment]({{< ref "/docs/performance-assessment" >}}) — the load-test recipes that query `agent_sandbox_claim_startup_latency_ms` and `agent_sandbox_claim_controller_startup_latency_ms`, with the Prometheus queries and default thresholds they assert.
- [Sandbox Metrics]({{< ref "/docs/sandbox/metrics" >}}) — OpenTelemetry traces and metrics from the Python SDK, which are separate from the controller metrics on this page.
