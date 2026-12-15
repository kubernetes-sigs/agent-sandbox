# Configuration

The `agent-sandbox-controller` supports several command-line flags to tune performance and scalability under high load or in large clusters.

For the benchmark data and sizing rationale behind these settings — including burst vs. sustained traffic profiles — see [Performance Tuning](performance-tuning.md).

## Concurrency Settings

* `--sandbox-concurrent-workers` (default: 100): The maximum number of concurrent reconciles for the Sandbox controller.
* `--sandbox-claim-concurrent-workers` (default: 50): The maximum number of concurrent reconciles for the SandboxClaim controller.
* `--sandbox-warm-pool-concurrent-workers` (default: 1): The maximum number of concurrent reconciles for the SandboxWarmPool controller. Reconciles for a given pool key are serialized by the workqueue, so workers provide concurrency across distinct warm pools rather than within a single pool. Size this to the number of active warm pools in the cluster and available API capacity (e.g. 1 is sufficient if managing a single warm pool).
* `--sandbox-template-concurrent-workers` (default: 1): The maximum number of concurrent reconciles for the SandboxTemplate controller.
* `--sandbox-warm-pool-max-batch-size` (default: 300): The maximum number of sandboxes the SandboxWarmPool controller will create/delete in a single batch. Creates advance one observed batch per watch round-trip (the expectations gate waits for a batch's add events before issuing the next), so a large pool fills in about `ceil(replicas/batchSize)` round-trips; raising this trades round-trips for burst size and is safe at any value under the gate.
* `--sandbox-claim-warm-candidate-grace-period` (default: `2s`): How long a newly created SandboxClaim waits for a warm pool candidate to report a Pod IP before falling back to cold creation. Raise this on clusters where warm pool members take longer than 2s to report a Pod IP (e.g. slow CNI, image pull, or virtual-kubelet status push) to avoid unnecessary cold creations during claim bursts. While waiting, a claim is requeued every 100ms and its status is not updated; if every pool member lacks a Pod IP (e.g. unschedulable Pods), each claim waits the full period before cold creation. Must be a positive duration.
* `--sandbox-warm-pool-readiness-grace-period` (default: `5m`): How long a warm pool sandbox may stay non-Ready, counted from when its pod is scheduled (or from creation if it has not been), before the SandboxWarmPool controller considers it stuck and replaces it (or holds it, if its pod is unschedulable or waiting on scheduling gates). Raise this for images with long initialization. Must be a positive duration.
* `--sandbox-warm-pool-unschedulable-recheck-interval` (default: `1m`): Requeue interval at which the SandboxWarmPool controller re-checks a pool holding unschedulable or scheduling-gated sandboxes past the readiness grace period. Must be a positive duration.
* `--kube-api-qps` (default: -1, no client-side rate limiting): Client-side QPS limit for the Kubernetes API client.
* `--kube-api-burst` (default: 10): The maximum burst for client-side throttling of the Kubernetes API client. Only applies when `--kube-api-qps` is set to a positive value (client-side rate limiting enabled). When running high worker concurrency with a positive `--kube-api-qps`, raise this (e.g. 100–200) to match or exceed worker concurrency to avoid client-side throttling.

## API Transport and Connection Settings

* `--separate-watch-connection` (default: `false`): Give the manager's informer cache (list/watch streams) a dedicated HTTP/2 connection to the API server. Watch events arrive on existing long-lived streams, so this isolates their frames from TCP/connection-level queuing behind bursts of request traffic on a shared connection (HTTP/2 stream prioritization does not help in practice). Strongly recommended for high-throughput or bursty environments to prevent watch starvation.
* `--api-connections` (default: `1`): Number of independent HTTP/2 connections to the API server for non-watch traffic (writes, uncached reads, events, leader election). The `kube-apiserver` caps concurrent in-flight requests per HTTP/2 connection (`SETTINGS_MAX_CONCURRENT_STREAMS`; 100 by default, configurable server-side via `--http2-max-streams-per-connection`), so a single connection bounds effective concurrency at the advertised limit regardless of worker count or QPS settings. Values > 1 shard requests round-robin across that many dedicated connections (~N x per-connection limit ceiling).

## Warm Pool Replenishment Shaping

* `--sandbox-warm-pool-max-refill-rate` (default: `0`, unpaced): Max rate (sandboxes/second, per pool) at which the SandboxWarmPool controller creates replacement sandboxes, pacing replenishment via a token bucket into a smooth stream instead of full-deficit bursts that flood the write path and compete with claim adoption. `0` (default) leaves refill unpaced (whole deficit per reconcile).
* `--sandbox-warm-pool-replenish-delay` (default: `0`): How long the SandboxWarmPool controller defers creating replacement sandboxes after pool members drop out of the pool (e.g. a burst of SandboxClaims adopting warm sandboxes), so the burst gets API server priority. The hold re-arms while members keep dropping. `0` (default) replenishes immediately. Caution: while refill is deferred, a failed claim create can leave the pool drained — see the fragility warning in [Performance Tuning](performance-tuning.md#warm-pool-refill-shaping) before enabling.
* `--enable-warm-pool-eviction` (default: `true`): Mark pods created by a warm pool as ready-to-evict by default.

## Warm Pool Readiness

A `SandboxWarmPool` can override the readiness grace period for its own sandboxes with `spec.readinessGracePeriodSeconds`, for example for a pool backed by a slower runtime. The effective value is the pool field, then an explicitly set `--sandbox-warm-pool-readiness-grace-period` flag, then the value from the [agent-sandbox-config ConfigMap](#agent-sandbox-config-configmap), then the built-in default. The unschedulable re-check interval stays controller-level.

## API Write and Cache Optimization

* `--disable-sandbox-events` (default: `false`): Disable Kubernetes Event emission from the Sandbox controller (its `Eventf` calls become no-ops), reducing API server and etcd write volume during large warm-pool fills and high-churn workloads.
* `--disable-claim-events` (default: `false`): Disable Kubernetes Event emission from the SandboxClaim controller (its `Eventf` calls become no-ops), reducing API server and etcd write volume during large claim bursts.
* `--disable-claim-observability-annotations` (default: `false`): Skip persisting the SandboxClaim observability annotations (controller first-observed timestamp, trace context), removing one API write per claim. The values are still stamped on the in-memory object, so startup-latency metrics and trace propagation keep working within the controller process.
* `--cache-label-selectors` (default: `false`): Scope the manager's Pod and Service informer caches to objects carrying the sandbox tracking label (`agents.x-k8s.io/sandbox-name-hash`). The controller only ever creates/looks up Pods and Services it labeled itself, so on shared or high-churn clusters this cuts informer list/watch volume, JSON decode CPU, and cache memory from O(cluster) to O(sandboxes). CAVEAT: externally pre-provisioned resources that rely on the `agents.x-k8s.io/adoptable=true` adoption path MUST also carry the tracking label (value = the owning sandbox's name hash) to remain visible to the controller when this flag is enabled.
* `--sandbox-write-behind-window` (default: `0`): Coalescing window for the Sandbox controller's recoverable metadata-only writes. `0` disables coalescing.

## Sandbox Router reachability (direct path)

The Sandbox controller gives every standalone `Sandbox` a NetworkPolicy that allows ingress only from the `sandbox-router` Pods. This keeps a caller from reaching the Sandbox's Service or Pod IP directly and skipping the router's per-request authorization. Sandboxes created from a `SandboxTemplate` are skipped because the `SandboxTemplate` controller owns their shared policy, or the template opts out with `networkPolicyManagement: Unmanaged`.

* `--sandbox-router-namespace` (default: `agent-sandbox-system`): Namespace that hosts the router Pods. Set it when the router is installed somewhere else. An empty value disables the policy for standalone Sandboxes and removes one the controller created earlier.
* `--sandbox-router-pod-selector` (default: `app=sandbox-router`): Comma-separated `key=value` labels that identify the router Pods in that namespace.

NetworkPolicies are additive. The controller's policy sets a floor; a namespace owner that needs direct access adds an allow rule with another NetworkPolicy rather than editing the controller-owned one. If the router is not installed in the cluster, set `--sandbox-router-namespace=` to avoid denying every direct path.

The controller's ServiceAccount needs `get`, `list`, `watch`, `create`, `update`, `patch`, and `delete` on `networkpolicies` in every namespace where it reconciles standalone Sandboxes. The shipped ClusterRole includes those rules; a namespace-scoped Role needs them added.

## Sandbox Service routing upgrades

For clusters using the [GKE Dataplane V2 identity exclusions](../examples/agent-sandbox-rl/examples/network_policy/README.md#gke-dataplane-v2-identities), add the `agents.x-k8s.io/sandbox-uid` exclusion to `labels` in `cilium-config` before upgrading the controller. First follow the guide's checks to confirm no network policy selects this label.

The controller selects backing Pods with `agents.x-k8s.io/sandbox-uid=<Sandbox metadata.uid>`. The Sandbox's `status.selector` is `agents.x-k8s.io/sandbox-name-hash=<hash>,agents.x-k8s.io/sandbox-uid=<Sandbox metadata.uid>`; both labels must match. Pod replacement, suspend/resume, and warm-pool Claim adoption preserve this identity because the Sandbox UID does not change. Deleting and recreating a Sandbox gives it a new identity. The controller retains the name-hash label for discovery and cache compatibility.

`status.selector` can be set even when no matching Pod exists or is ready. The controller does not add the Sandbox UID label to Pods owned by another controller. Such a Pod may match the old name-hash selector but not the new UID selector. Clients must handle no matching Pods and check Sandbox conditions before connecting to the workload.

On upgrade, reconciliation adds the UID label to an existing backing Pod while retaining its name-hash label, then updates the owned Service's selector. It preserves the Service object, name, ClusterIP, and DNS name, and does not recreate running workload Pods. If Pod reconciliation fails, the controller preserves existing Service selectors and defers Service adoption, but still reconciles owned-Service ports and tracking labels and creates missing Services with UID selectors. The controller publishes the combined `status.selector` only after Pod and Service reconciliation succeed. If the Service update fails, the Pod has both labels, so the legacy Service still selects it. An interrupted migration retries on subsequent reconciliations. Routing-label writes are synchronous even when write-behind is enabled. Existing orphan adoption rules still apply; Services owned by other controllers are not migrated.

Service migration and deletion errors do not block Pod creation, failed-Pod recreation, or suspension. The controller reconciles the Pod first, then reconciles the Service once, including deleting an owned Service when `spec.service: false`. A failed Service deletion is reported and retried. Suspension and failed-Pod recreation can leave a Service with no matching Pod.

If multiple owned Pods make the backing-Pod mapping ambiguous, the controller reports `Ready=False` with reason `MultiplePods` and does not choose or modify a backing Pod. For enabled or unset Services, it leaves the existing Service and `status.selector` unchanged and does not create a missing Service. Migration resumes after the ambiguity is resolved. Resolve these invalid states before upgrading where possible; otherwise, the affected Sandboxes retain their existing routing and their migration remains incomplete until resolution.

**This ordering reduces disruption but does not guarantee zero downtime.** It avoids switching a healthy Pod's Service to a label that has not been written yet. EndpointSlice and DNS propagation remain asynchronous, so successful API writes do not establish an atomic traffic cutover. Existing name-hash routing, including its collision risk, remains in effect until each Service migrates successfully. Verify convergence for every Sandbox before considering the upgrade complete, including suspended Sandboxes and warm-pool members.

Clients that read `status.selector` must refresh it after upgrade and use the full selector when selecting Pods. Custom Services or policies that independently select by name hash are not migrated by this controller.

Python SDK v1.0.0 and later can still read the name hash from `status.selector`, so they do not need to be upgraded before the controller. Users on Python SDK versions older than v1.0.0 must upgrade the SDK to v1.0.0 or later before upgrading the controller.

Do not run old and new controller writers concurrently. Downgrading to a controller that uses name-hash selectors can restore the old routing behavior. Keep this change in any rollback image, or treat a downgrade as a routing behavior rollback requiring separate qualification.

## Manager Settings

These flags govern the controller manager process itself — the endpoints it serves, its leader
election, and which controllers it registers — rather than cluster-wide behavior.

* `--metrics-bind-address` (default: `:8080`): Address the metrics endpoint binds to. When
  `--metrics-secure-serving` is enabled the conventional port is `:8443`; see [TLS Settings](#tls-settings).
* `--health-probe-bind-address` (default: `:8081`): Address the health probe endpoints
  (`/healthz`, `/readyz`) bind to.
* `--leader-elect` (default: `true`): Enable leader election for the controller manager so only
  one replica reconciles at a time. Disable it only for single-replica deployments that cannot
  create the leader-election Lease, for example a namespace-scoped install without
  `coordination.k8s.io` RBAC.
* `--leader-election-namespace` (default: `""`): Namespace in which the leader-election resource
  is created. When empty, the controller auto-detects the namespace it is running in.
* `--extensions` (default: `false`): Enable the extensions controllers (`SandboxTemplate`,
  `SandboxWarmPool`, `SandboxClaim`).
* `--version`: Print version information and exit.

## Namespace Scoping

By default the controller watches all namespaces. Use `--namespace` (or the `WATCH_NAMESPACE` environment variable) to restrict it to one or more namespaces.

* `--namespace` (default: `""`, cluster-scoped): Comma-separated list of namespaces to watch. When set, the controller only caches and reconciles resources in those namespaces. Falls back to the `WATCH_NAMESPACE` environment variable when the flag is not provided.

The controller does not register admission or conversion webhooks. All field defaults
are declared as `+kubebuilder:default` markers in the CRD schema and are applied by
the API server directly, so admission behavior is identical in namespaced and
cluster-scoped modes.

### Controller argument behavior

The following behavior assumes `--leader-elect=true`.

| `--namespace` | Leader namespace explicit | Leader namespace empty, in-cluster | Leader namespace empty, out-of-cluster |
|---|---|---|---|
| Empty | Starts cluster-scoped; Lease in specified namespace | Starts cluster-scoped; Lease in Pod namespace | Startup fails: leader-election namespace cannot be determined |
| Single | Starts single-namespace; Lease in specified namespace | Starts single-namespace; Lease in Pod namespace | Startup fails: explicit leader-election namespace required |
| Multiple | Starts multi-namespace; Lease in specified namespace | Starts multi-namespace; Lease in Pod namespace | Startup fails: explicit leader-election namespace required |

If leader-election RBAC is missing, the process can remain running while the
controllers fail to acquire leadership and therefore do not reconcile.

### Helm behavior

When `controller.watchNamespace` is set, the chart does not render controller
`ClusterRole` or `ClusterRoleBinding` resources and does not generate workload
or leader-election `Role` or `RoleBinding` resources. Installation NOTES leave
those namespace-scoped permissions to advanced users. They must create workload
permissions in every watched namespace and, when leader election is enabled,
leader-election permissions in the effective leader namespace, all bound to the
controller ServiceAccount.

### Single-namespace mode

```yaml
      containers:
      - name: agent-sandbox-controller
        image: ko://sigs.k8s.io/agent-sandbox/cmd/agent-sandbox-controller
        args:
        - --leader-elect=true
        - --namespace=my-team-ns
```

When `--leader-election-namespace` is not set and the controller is running in-cluster, controller-runtime resolves the lease namespace from the pod's own service-account namespace (typically `agent-sandbox-system`). When running out-of-cluster you must set `--leader-election-namespace` explicitly.

By default, the Helm chart injects `--leader-election-namespace=<release-namespace>` in namespaced mode. Advanced users must create the required leader-election Role and RoleBinding in that namespace, or in the namespace selected by `controller.leaderElectionNamespace`.

### Multi-namespace mode

```yaml
        args:
        - --leader-elect=true
        - --namespace=team-a,team-b,team-c
        - --leader-election-namespace=agent-sandbox-system
```

For multi-namespace deployments you must set `--leader-election-namespace` explicitly when running out-of-cluster; in-cluster the pod's own namespace is used.

### Downward API / environment variable

The `WATCH_NAMESPACE` environment variable follows the [Operator SDK convention](https://sdk.operatorframework.io/docs/building-operators/golang/operator-scope/) and is useful for Helm or OLM deployments where the watched namespace is the pod's own namespace:

```yaml
        env:
        - name: WATCH_NAMESPACE
          valueFrom:
            fieldRef:
              fieldPath: metadata.namespace
```

## Cluster Settings

* `--cluster-domain` (default: `cluster.local`): The Kubernetes cluster domain used to
  construct service FQDNs. Only change this if your cluster is configured with a non-default
  domain (e.g. `my-company.local`).

## Observability & Profiling

Tracing and profiling are opt-in. The profile endpoints are served by the metrics server, so
they share its address and TLS settings — keep that port cluster-internal before enabling the
debug endpoints.

* `--enable-tracing` (default: `false`): Enable OpenTelemetry tracing over OTLP. There is no flag
  for the collector endpoint or transport: the exporter reads the standard OpenTelemetry
  environment variables (`OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_INSECURE`). If the
  exporter cannot be initialized, the controller logs the error and exits at startup.
* `--enable-rest-client-metrics` (default: `true`): Enable the opt-in client-go REST client
  metric collectors (request latency, DNS resolution latency, request/response sizes,
  rate-limiter latency, request retries). These metrics provide visibility into Kubernetes API
  client health via the standard `rest_client_*` families on the metrics endpoint. Setting this
  flag to `false` disables all six opt-in metric families, including `rest_client_request_retries_total`.
  The latency and size collectors use histograms, which add per-request overhead; disable this flag
  in clusters where that overhead is not acceptable. The default `rest_client_requests_total` counter
  is always registered regardless of this flag.
* `--enable-pprof` (default: `false`): Enable the CPU profile endpoint (`/debug/pprof/profile`)
  on the metrics server.
* `--enable-pprof-debug` (default: `false`): Enable the remaining pprof endpoints — `/debug/pprof/`
  (index), `cmdline`, `symbol`, `heap`, `goroutine`, `allocs`, `block`, `mutex`, `trace` — plus
  `/debug/fgprof`. Implies `--enable-pprof`. The duration-based profilers — the CPU profile
  (`/debug/pprof/profile`), the execution trace (`/debug/pprof/trace`) and `/debug/fgprof` —
  reject a request while another run is in flight instead of queuing it; the point-in-time
  endpoints above return their snapshot immediately.
  **WARNING:** these endpoints expose process internals (heap contents, command line, goroutine
  stacks) and the sampling they enable adds runtime overhead. Leave this disabled in production,
  or expose the metrics port only to trusted scrapers.
* `--pprof-block-profile-rate` (default: `1000000`): Block-profile sampling rate applied when
  `--enable-pprof-debug` is set. `<=0` disables the block profile; `1` samples all blocking
  events; `>=2` sets the rate in nanoseconds (e.g. `1000000` ≈ 1ms). Negative values are clamped
  to `0` at startup.
* `--pprof-mutex-profile-fraction` (default: `10`): Mutex-contention sampling rate applied when
  `--enable-pprof-debug` is set. `<=0` disables the mutex profile; `1` samples all events;
  `N>1` samples roughly `1/N` events (e.g. `10` ≈ 1/10, `100` ≈ 1/100). Negative values are
  clamped to `0` at startup.

The Helm chart exposes the same settings as `controller.enableTracing`, `controller.enablePprof`,
`controller.enablePprofDebug`, `controller.pprofBlockProfileRate` and
`controller.pprofMutexProfileFraction`; see [helm/README.md](../helm/README.md).

The controller also binds controller-runtime's standard zap logging flags — `--zap-devel`,
`--zap-encoder`, `--zap-log-level`, `--zap-stacktrace-level` and `--zap-time-encoding`. Their
semantics are documented in [`zap.Options.BindFlags`][zap-bind-flags]
and are not repeated here.

[zap-bind-flags]: https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/log/zap#Options.BindFlags

## Deployment Example

To deploy the controller with custom concurrency settings, modify the `args` of the `agent-sandbox-controller` container within the project's installation manifests.

If using the core controller, update `sandbox.yaml`:

```yaml
      containers:
      - name: agent-sandbox-controller
        image: ko://sigs.k8s.io/agent-sandbox/cmd/agent-sandbox-controller 
        args:
        - --leader-elect=true
        - --sandbox-concurrent-workers=200
```

If you are deploying the extensions controller (which includes the core controllers + extensions), update the args in `extensions.yaml` instead:

```yaml
      containers:
      - name: agent-sandbox-controller
        image: ko://sigs.k8s.io/agent-sandbox/cmd/agent-sandbox-controller 
        args:
        - --leader-elect=true
        - --extensions
        - --sandbox-concurrent-workers=200
        - --sandbox-claim-concurrent-workers=150
        - --sandbox-warm-pool-concurrent-workers=4
        - --sandbox-warm-pool-max-batch-size=300
```
**Using `kubectl patch` (Live Cluster):**
If you have already deployed the controller (e.g., via `make deploy-kind`) and want to apply these concurrency flags dynamically to the running cluster, you can use a JSON patch:

```bash
kubectl patch deployment agent-sandbox-controller \
  -n agent-sandbox-system \
  --type='json' \
  -p='[
    {"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "--sandbox-concurrent-workers=200"},
    {"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "--sandbox-claim-concurrent-workers=150"},
    {"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "--sandbox-warm-pool-concurrent-workers=4"},
    {"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "--sandbox-warm-pool-max-batch-size=300"}
  ]'
```
This method safely appends the new flags without overwriting existing necessary arguments like `--leader-elect=true` or `--extensions=true`.

**Using Kustomize:**
If you prefer applying patches via Kustomize rather than modifying the base manifests directly, you can create a patch file (e.g., `patch-args.yaml`):

```yaml
# patch-args.yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: agent-sandbox-controller
  namespace: agent-sandbox-system
spec:
  template:
    spec:
      containers:
      - name: agent-sandbox-controller
        args:
        - --leader-elect=true
        - --extensions
        - --sandbox-concurrent-workers=200
        - --sandbox-claim-concurrent-workers=150
        - --sandbox-warm-pool-concurrent-workers=4
        - --sandbox-warm-pool-max-batch-size=300
```
Then include the patch in your `kustomization.yaml`:
```yaml
patches:
  - path: patch-args.yaml
```

## High-Throughput & Scale Tuning

When running high sustained claim rates (e.g., 10–20+ claims/second) or managing large warm pools (e.g., 1,000–2,500+ replicas), standard controller deployments can experience API server bottlenecks and warm-pool replenishment stalls. The benchmark evidence behind the recommendations below, plus burst-vs-sustained profile guidance, multi-pool sharding, and managed control plane considerations, is in [Performance Tuning](performance-tuning.md). The main bottlenecks and fixes:

1. **Watch Stream Starvation & The Expectations Gate**:
   The `SandboxWarmPool` reconciler gates sandbox creation using an in-flight expectations tracker (`warmPoolExpectations`). When creating replacement sandboxes, it waits for the informer cache to observe all watch `ADD` events before issuing further creates.
   If writes and watch streams share a single HTTP/2 connection (`--separate-watch-connection=false`), large write bursts queue or drop watch frames. This causes create expectations to remain unsatisfied, wedging the warm pool until the 5-minute fallback timeout (`expectationsTimeout = 5m`) expires.
   * **Fix**: Enable `--separate-watch-connection=true` and shard write traffic with `--api-connections=4` (or `8`).

2. **Replenishment Pacing & Warm Pool Sharding**:
   By default, replenishment is unpaced (`--sandbox-warm-pool-max-refill-rate=0`), causing the controller to create replacement sandboxes in repeated bursts bounded only by `--sandbox-warm-pool-max-batch-size` (default `300`), waiting for observed `ADD` events between batches. Firing up to 300 parallel `POST` requests per batch floods the API server, triggering API Priority & Fairness (APF) throttling and saturating watch delivery. Additionally, because reconciles and expectations gates are serialized per `SandboxWarmPool`, a single pool's sustained refill ceiling is ~70–85 sandboxes/s.
   * **Fix**: Set `--sandbox-warm-pool-max-refill-rate` (e.g. `25`–`30` for a sustained 20 claims/s workload, or `80`–`100` for higher rates) to pace replenishment smoothly, bound `--sandbox-warm-pool-max-batch-size=200`, and shard large warm pools (>500–1,000 replicas or >30 claims/s sustained) across multiple `SandboxWarmPool` resources with `--sandbox-warm-pool-concurrent-workers` matched to the pool count.

3. **Reducing API Server & etcd Pressure**:
   At high throughput, routine event generation and annotation updates write heavily to etcd:
   * **Fix**: Enable `--disable-sandbox-events=true`, `--disable-claim-events=true`, and `--disable-claim-observability-annotations=true` to eliminate redundant event and annotation writes per claim/sandbox lifecycle transition.
   * **Fix**: Enable `--cache-label-selectors=true` to avoid caching non-sandbox pods and services across the cluster.
   * **Fix**: Apply the APF insulation manifest ([`examples/apf-insulation/apf-insulation.yaml`](../examples/apf-insulation/apf-insulation.yaml); see [APF Insulation](apf-insulation.md)) so warm-pool refill creates do not queue out latency-critical claim adoption patches.
   * **Fix**: If using client-side rate limiting (`--kube-api-qps`), ensure `--kube-api-burst` (e.g. `200`) is sized to match or exceed worker concurrency to prevent client-side throttling. By default, `--kube-api-qps=-1` (client-side rate limiting is disabled).

### High-Throughput Deployment Example

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: agent-sandbox-controller
  namespace: agent-sandbox-system
  labels:
    app: agent-sandbox-controller
spec:
  replicas: 1
  selector:
    matchLabels:
      app: agent-sandbox-controller
  template:
    metadata:
      labels:
        app: agent-sandbox-controller
    spec:
      serviceAccountName: agent-sandbox-controller
      containers:
      - name: agent-sandbox-controller
        image: ko://sigs.k8s.io/agent-sandbox/cmd/agent-sandbox-controller # replace with published image or deploy with ko
        args:
        - --leader-elect=true
        - --extensions=true
        # Connection sharding and watch isolation
        - --separate-watch-connection=true
        - --api-connections=4
        # Replenishment pacing
        - --sandbox-warm-pool-max-refill-rate=25
        - --sandbox-warm-pool-max-batch-size=200
        # Write and cache optimization
        - --disable-sandbox-events=true
        - --disable-claim-events=true
        - --disable-claim-observability-annotations=true
        - --cache-label-selectors=true
        # Worker concurrency (size warm-pool workers to the number of distinct pools)
        - --sandbox-claim-concurrent-workers=100
        - --sandbox-concurrent-workers=150
        - --sandbox-warm-pool-concurrent-workers=1
```

## TLS Settings

The controller's metrics server can optionally serve over HTTPS with configurable TLS parameters. This is primarily useful for downstream distributions that enforce a cluster-wide TLS security profile.

* `--metrics-secure-serving` (default: `false`): Serve metrics over HTTPS instead of HTTP. When enabled without `--metrics-cert-dir`, a self-signed certificate is generated automatically.
* `--metrics-cert-dir` (default: `""`): Directory containing `tls.crt` and `tls.key` for the metrics server. Only used when `--metrics-secure-serving` is enabled. The controller exits at startup if either file is missing.
* `--tls-min-version` (default: Go default, currently TLS 1.2): Minimum TLS version for the metrics server. Accepted values: `VersionTLS10`, `VersionTLS11`, `VersionTLS12`, `VersionTLS13`.
* `--tls-cipher-suites` (default: Go defaults): Comma-separated list of cipher suites using Go cipher-suite names (e.g. `TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256`). TLS 1.3 cipher suites are not configurable in Go and are ignored when `--tls-min-version=VersionTLS13`.

### Enabling secure metrics end-to-end

`--metrics-secure-serving` enables HTTPS on the metrics endpoint but does not change the listen address. The listen port is controlled by `--metrics-bind-address` (default `:8080`); to serve on `:8443`, pass `--metrics-bind-address=:8443` alongside the secure-serving flag. Several manifests reference the metrics port and must be updated together. The full checklist:

1. **Deployment args** — uncomment the TLS flags in `k8s/controller.yaml` (or `k8s/extensions.controller.yaml`):
   ```yaml
   - --metrics-secure-serving
   - --metrics-bind-address=:8443
   - --metrics-cert-dir=/etc/metrics-certs       # omit to use an auto-generated self-signed certificate
   - --tls-min-version=VersionTLS12
   - --tls-cipher-suites=TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,...
   ```
   `--metrics-cert-dir` is optional. When omitted, the controller generates a self-signed certificate at startup. Supply it only when mounting your own certificate files (`tls.crt` and `tls.key`).
2. **Deployment containerPort** — change `containerPort` from `8080` to `8443`.
3. **Deployment volumes** — if using `--metrics-cert-dir`, uncomment the `metrics-certs` volumeMount and volume in the same file.
4. **Service port** — change `port` from `8080` to `8443` in the Service section of `k8s/controller.yaml`.
5. **Helm chart** — if using the Helm chart:
   - Pass the TLS flags via `controller.extraArgs` (including `--metrics-secure-serving` and `--metrics-bind-address=:8443`).
   - Change the metrics `containerPort` from `8080` to `8443` in `helm/templates/deployment.yaml`.
   - Change `port` from `8080` to `8443` in `helm/templates/service.yaml`.
   - Change `scheme` to `https` and configure `tlsConfig` for the serving certificate in `helm/templates/servicemonitor.yaml`.
   - If supplying your own certificate (via `--metrics-cert-dir`), add the corresponding Secret volume and volumeMount to the Helm Deployment template. The chart does not include a metrics certificate mount by default.
6. **NetworkPolicy** — if deploying the controller NetworkPolicy (`k8s/hardening/networkpolicy.yaml`), replace the `8080` ingress port with `8443`.
7. **OLM / kustomize** — `make bundle` regenerates `olm/` from `k8s/` and `olm/config/`, so the above changes propagate automatically. If you also enable the ServiceMonitor, update `scheme` from `http` to `https` and configure `tlsConfig` for the serving certificate in `olm/config/prometheus/monitor.yaml`.
8. **TLS certificate** — if `--metrics-cert-dir` is used, create a Kubernetes Secret named `agent-sandbox-metrics-tls` containing `tls.crt` and `tls.key` in the controller namespace. How you provision this depends on your environment (cert-manager, service-serving-cert-signer on OpenShift, manual, etc.).

A downstream operator can inject the cluster TLS profile by translating it into these flags and patching the controller Deployment.

## SandboxClaim identity on Pods

For a Sandbox owned by a SandboxClaim, the controller maintains these fields on
its Pod:

| Metadata | Key | Value |
| --- | --- | --- |
| Label | `agents.x-k8s.io/claim-uid` | The Claim's UID; identifies that specific Claim object. |
| Annotation | `agents.x-k8s.io/claim-name` | The Claim's full name, in the same namespace as the Pod. |

The Claim name is an annotation because resource names can be up to 253 characters,
while label values are limited to 63 characters. Deleting and recreating a Claim
with the same name produces a different UID; use the UID when distinguishing
Claim instances matters.

The metadata is set on newly created Pods and reconciled on existing Pods after
WarmPool adoption. Unclaimed WarmPool Pods and standalone Sandboxes do not receive
Claim identity metadata. Updates are asynchronous: consumers must handle missing
metadata while reconciliation is in progress.

```sh
kubectl get pod <pod-name> -n <namespace> \
  -o jsonpath='{.metadata.annotations.agents\.x-k8s\.io/claim-name}{"\t"}{.metadata.labels.agents\.x-k8s\.io/claim-uid}{"\n"}'
```

These keys are controller-owned; do not set them through `additionalPodMetadata`
or a Pod template. External services can use them to discover Claim identity, but
metadata alone does not authenticate a caller. Authenticate the caller (for example,
with TokenReview of a Pod-bound service account token) and enforce authorization
and any live-Claim UID checks required by the service.

## agent-sandbox-config ConfigMap

The controller reads runtime configuration from an optional ConfigMap named
`agent-sandbox-config` in the controller's namespace. The ConfigMap is
volume-mounted at `/etc/sandbox-config/`; each key becomes a file whose
contents are the value. The ConfigMap is not shipped with the controller —
create it yourself when you need to override defaults. Restart the
controller Deployment after creating or changing the ConfigMap:

```sh
kubectl -n agent-sandbox-system rollout restart deploy/agent-sandbox-controller
```

### SandboxClaim label-domain allowlist

Since v0.5.0, label keys in `SandboxClaim.spec.additionalPodMetadata.labels`
must carry a domain prefix from an allowlist; claims with any other label
domain are rejected with `Ready=False, reason=InvalidMetadata`. The default
allowlist is `sandbox.users.io` (subdomains of an allowed domain also pass).

The extensions controller reads the allowlist **once at startup** from
`/etc/sandbox-config/allowed-label-domains`. The value **replaces** the default rather than
extending it, so include `sandbox.users.io` if existing consumers rely on
it. Domains are separated by newlines or commas. An empty (or
separator-only) value does not disable the allowlist — the controller treats
it the same as an absent key and falls back to the `sandbox.users.io`
default.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: agent-sandbox-config
  namespace: agent-sandbox-system
data:
  allowed-label-domains: |
    example.com
    sandbox.users.io
```

Annotations in `additionalPodMetadata` are governed separately by a
restricted-domain blocklist (with `cluster-autoscaler.kubernetes.io/safe-to-evict`
exempted), not by this allowlist.

### Controller flag overrides

This mechanism is mainly useful for OLM-managed installs, where the
ClusterServiceVersion owns the Deployment args and editing them directly
is impractical. Non-OLM users can set flags in the Deployment manifest
or Helm values instead.

Keys that match one of the tunable flag names below override the compiled
default; explicit CLI flags always take precedence
(CLI > ConfigMap > compiled default). If a key has an invalid value (e.g. a
non-numeric string for an integer flag), the controller exits with an error
on startup. The controller also logs any ConfigMap key that is not in the
list, so typos surface immediately instead of silently falling back to
defaults. Keys set via CLI are also logged so the precedence decision is
visible.

Settable flags: `kube-api-qps`, `kube-api-burst`, `api-connections`,
`separate-watch-connection`, `sandbox-concurrent-workers`,
`sandbox-claim-concurrent-workers`, `sandbox-warm-pool-concurrent-workers`,
`sandbox-template-concurrent-workers`, `sandbox-warm-pool-max-batch-size`,
`sandbox-warm-pool-replenish-delay`, `sandbox-warm-pool-max-refill-rate`,
`sandbox-claim-warm-candidate-grace-period`,
`sandbox-warm-pool-readiness-grace-period`,
`sandbox-warm-pool-unschedulable-recheck-interval`,
`enable-warm-pool-eviction`, `disable-sandbox-events`,
`disable-claim-events`, `disable-claim-observability-annotations`,
`sandbox-write-behind-window`.

See the flag descriptions earlier in this document for defaults and
semantics. Keys not in this list are ignored and logged.
Documentation-only keys (prefixed with `_` or `.`) and the
`allowed-label-domains` key are silently skipped.
