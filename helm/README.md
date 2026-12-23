# Agent Sandbox Helm Chart

This Helm chart installs the Agent Sandbox controller, which manages `Sandbox` resources on Kubernetes.
CRDs are bundled in the `crds/` directory and are installed automatically by Helm before any other resources.

## Installation

Starting with the first stable release containing this change, stable releases publish an OCI Helm chart to `registry.k8s.io`. Earlier releases are not backfilled; install from source until a chart version is published.

```bash
helm install agent-sandbox \
  oci://registry.k8s.io/agent-sandbox/charts/agent-sandbox \
  --version <chart-version> \
  --namespace agent-sandbox-system \
  --create-namespace \
  --set namespace.create=false
```

`<chart-version>` is the release version without a leading `v` (for example, `1.0.0`). Published charts set `appVersion` to the matching `agent-sandbox-controller` release tag (`vX.Y.Z`), which `image.tag` defaults to when unset — pick the controller version by installing the matching chart `--version`. Add `--set controller.extensions=true` to enable `SandboxWarmPool`, `SandboxTemplate`, and `SandboxClaim` support. To install into an existing namespace, omit `--create-namespace` and pass `--namespace my-namespace --set namespace.name=my-namespace`.

### Upgrading

```bash
helm upgrade agent-sandbox \
  oci://registry.k8s.io/agent-sandbox/charts/agent-sandbox \
  --version <new-chart-version> \
  --namespace agent-sandbox-system \
  --reset-then-reuse-values
```

If you previously pinned `image.tag` explicitly (for example, on a release installed from source), pass `--set image.tag=""` (with `--reset-then-reuse-values`) to clear the pin so `.Chart.AppVersion` takes over on this and future upgrades, or pass `--set image.tag=v<new-chart-version>`.

> **Note**: Helm does not upgrade CRDs automatically. To update CRDs manually after a chart version bump, apply them from the chart directly:
>
> ```bash
> helm show crds oci://registry.k8s.io/agent-sandbox/charts/agent-sandbox \
>   --version <new-chart-version> | kubectl apply -f -
> ```

### Upgrading from v1alpha1

Support for the `v1alpha1` API has been removed. If you are upgrading from an older release that uses `v1alpha1`, you must upgrade to a `v0.5.x` release and run the storage migration first. Note that this upgrade inverts the general order above: you must apply the `v1beta1` CRDs **before** running `helm upgrade` to prevent conversion errors during webhook service teardown. See the [Helm Upgrade Ordering section in `docs/api-migration-guide.md`](../docs/api-migration-guide.md#helm-upgrade-ordering) for the full sequence.

### Uninstallation

```bash
helm uninstall agent-sandbox --namespace agent-sandbox-system
```

> **Note**: Helm does not delete CRDs on uninstall. To remove all CRDs and their associated custom resources:
>
> ```bash
> helm show crds oci://registry.k8s.io/agent-sandbox/charts/agent-sandbox \
>   --version <chart-version> | kubectl delete -f -
> ```
>
> Warning: This will delete **all** `Sandbox`, `SandboxWarmPool`, `SandboxTemplate`, and `SandboxClaim` objects across all namespaces.

## Installing from source

For local development, or to install a chart version that has not been released yet, install directly from this checkout instead of the published OCI chart. Unlike the published chart, `Chart.yaml` does not set `appVersion`, so `image.tag` must always be set explicitly.

### Basic install

```bash
helm install agent-sandbox ./helm/ \
  --namespace agent-sandbox-system \
  --create-namespace \
  --set namespace.create=false \
  --set image.tag=<version>
```

### Install with extensions enabled

Extensions add support for `SandboxWarmPool`, `SandboxTemplate`, and `SandboxClaim` resources.

```bash
helm install agent-sandbox ./helm/ \
  --namespace agent-sandbox-system \
  --create-namespace \
  --set namespace.create=false \
  --set image.tag=<version> \
  --set controller.extensions=true
```

### Install into an existing namespace

```bash
helm install agent-sandbox ./helm/ \
  --namespace my-namespace \
  --set image.tag=<version> \
  --set namespace.create=false \
  --set namespace.name=my-namespace
```

### Upgrading from source

```bash
helm upgrade agent-sandbox ./helm/ \
  --namespace agent-sandbox-system \
  --reuse-values \
  --set image.tag=<new-version>
```

> **Note**: Helm does not upgrade CRDs placed in `crds/` automatically. To update CRDs manually after a chart version bump, apply them directly:
>
> ```bash
> kubectl apply -f helm/crds/
> ```

### Uninstalling a source install

```bash
helm uninstall agent-sandbox --namespace agent-sandbox-system
```

> **Note**: Helm does not delete CRDs on uninstall. To remove all CRDs and their associated custom resources:
>
> ```bash
> kubectl delete -f helm/crds/
> ```
>
> Warning: This will delete **all** `Sandbox`, `SandboxWarmPool`, `SandboxTemplate`, and `SandboxClaim` objects across all namespaces.

## Configuration

The following table lists the configurable parameters and their defaults. For flag details and recommended profiles at high scale, see [`docs/configuration.md`](../docs/configuration.md) and [`docs/performance-tuning.md`](../docs/performance-tuning.md).

| Parameter | Description | Default |
|-----------|-------------|---------|
| `image.tag` | Controller image tag (defaults to `.Chart.AppVersion` when packaged; **required** when installing from source) | `""` |
| `image.repository` | Controller image repository | `registry.k8s.io/agent-sandbox/agent-sandbox-controller` |
| `image.pullPolicy` | Image pull policy | `IfNotPresent` |
| `imagePullSecrets` | List of image pull secrets (e.g. `[{name: my-secret}]`) to add to the Deployment | `[]` |
| `replicaCount` | Number of controller replicas | `1` |
| `deploymentLabels` | Extra labels added to the controller Deployment (chart labels take precedence on conflict) | `{}` |
| `namespace.create` | Create the namespace as part of the release | `true` |
| `namespace.name` | Namespace to deploy into | `agent-sandbox-system` |
| `controller.leaderElect` | Enable leader election | `true` |
| `controller.leaderElectionNamespace` | Namespace for the leader election resource (auto-detected if empty). The chart does not generate namespace-specific leader-election RBAC; advanced users must configure it when using namespace-scoped RBAC. | `""` |
| `controller.watchNamespace` | Namespace(s) to watch; comma-separated for multi-namespace mode. Falls back to `WATCH_NAMESPACE` env var. Empty means cluster-scoped. When set, the chart injects `--leader-election-namespace=<release-namespace>`. ClusterRoles and ClusterRoleBindings are not rendered, and NOTES leaves workload and leader-election Roles and RoleBindings to advanced users. See [configuration](../docs/configuration.md#helm-behavior) for details. | `""` |
| `controller.leaderElectLeaseDuration` | How long other candidates wait after the last Lease renewal before taking over leadership | unset (controller default `15s`) |
| `controller.leaderElectRenewDeadline` | How long the leader retries a Lease renewal before it gives up leadership and exits | unset (controller default `10s`) |
| `controller.leaderElectRetryPeriod` | How long leader-election clients wait between attempts to acquire or renew the Lease | unset (controller default `2s`) |
| `controller.clusterDomain` | Kubernetes cluster domain for service FQDN generation | `"cluster.local"` |
| `controller.kubeApiQps` | Client-side QPS limit for the Kubernetes API client (`-1` = unlimited) | `-1.0` |
| `controller.kubeApiBurst` | Burst limit for the Kubernetes API client | `10` |
| `controller.apiConnections` | Number of independent HTTP/2 connections to `kube-apiserver` for non-watch traffic | unset (controller default `1`) |
| `controller.separateWatchConnection` | Give the manager's informer cache (list/watch streams) a dedicated HTTP/2 connection | unset (controller default `false`) |
| `controller.sandboxConcurrentWorkers` | Max concurrent reconciles for the Sandbox controller | unset (controller default `100`) |
| `controller.cacheLabelSelectors` | Scope Pod and Service informer caches to sandbox-labeled objects | unset (controller default `false`) |
| `controller.disableSandboxEvents` | Disable Kubernetes `Event` emission from the Sandbox controller | unset (controller default `false`) |
| `controller.sandboxWriteBehindWindow` | Coalescing window for recoverable metadata-only writes on Sandbox objects (`0` disables) | unset (controller default `0s`) |
| `controller.sandboxClaimConcurrentWorkers` | Max concurrent reconciles for the SandboxClaim controller (extensions only) | unset (controller default `50`) |
| `controller.sandboxWarmPoolConcurrentWorkers` | Max concurrent reconciles for the SandboxWarmPool controller (extensions only) | `1` |
| `controller.sandboxTemplateConcurrentWorkers` | Max concurrent reconciles for the SandboxTemplate controller (extensions only) | `1` |
| `controller.sandboxWarmPoolMaxBatchSize` | Max batch size for parallel sandbox create/delete in the SandboxWarmPool controller (extensions only) | `300` |
| `controller.sandboxWarmPoolReplenishDelay` | Defer replacement sandbox creation after warm pool members drop out during claim bursts (extensions only) | unset (controller default `0s`) |
| `controller.sandboxWarmPoolMaxRefillRate` | Max rate (sandboxes/second, per pool) for warm pool replenishment (`0` = unpaced, extensions only) | unset (controller default `0`) |
| `controller.sandboxClaimWarmCandidateGracePeriod` | How long a newly created SandboxClaim waits for a warm pool candidate to report a Pod IP before falling back to cold creation (extensions only) | unset (controller default `2s`) |
| `controller.sandboxWarmPoolReadinessGracePeriod` | How long a warm pool sandbox may stay non-Ready, counted from pod scheduling, before it is considered stuck and replaced, or held if unschedulable or scheduling-gated (extensions only) | unset (controller default `5m`) |
| `controller.sandboxWarmPoolUnschedulableRecheckInterval` | Re-check interval for pools holding unschedulable or scheduling-gated sandboxes past the readiness grace period (extensions only) | unset (controller default `1m`) |
| `controller.enableWarmPoolEviction` | Mark pods created by a warm pool as safe to evict (extensions only) | `true` |
| `controller.disableClaimEvents` | Disable Kubernetes `Event` emission from the SandboxClaim controller (extensions only) | unset (controller default `false`) |
| `controller.disableClaimObservabilityAnnotations` | Skip persisting SandboxClaim observability annotations to save one API write per claim (extensions only) | unset (controller default `false`) |
| `controller.enableTracing` | Enable OpenTelemetry tracing via OTLP | `false` |
| `controller.enablePprof` | Enable CPU profiling endpoint on the metrics server | `false` |
| `controller.enablePprofDebug` | Enable all pprof endpoints (implies enablePprof) | `false` |
| `controller.enableRESTClientMetrics` | Enable client-go REST client histogram metrics (latency, size, DNS, rate-limiter, retries); default true, set false to disable the histogram overhead | `true` |
| `controller.pprofBlockProfileRate` | Block profile sampling rate when pprof debug is enabled | `1000000` |
| `controller.pprofMutexProfileFraction` | Mutex contention sampling rate when pprof debug is enabled | `10` |
| `controller.extraArgs` | Additional flags not listed above (e.g. zap logging flags) | `[]` |
| `controller.extensions` | Enable extensions controller (WarmPool, Template, Claim) | `false` |
| `resources` | CPU/memory resource requests and limits | `{}` |
| `nodeSelector` | Node selector for the controller pod | `{}` |
| `tolerations` | Tolerations for the controller pod | `[]` |
| `affinity` | Affinity rules for the controller pod | `{}` |
| `priorityClassName` | `priorityClassName` for the controller pod (must already exist); omitted when empty | `""` |
| `topologySpreadConstraints` | Topology spread constraints for the controller pod | `[]` |
| `pdb.enabled` | Create a `PodDisruptionBudget` for the controller | `false` |
| `pdb.minAvailable` | Controller pods that must stay available during voluntary disruptions | `1` |
| `podSecurityContext` | Pod `securityContext`; only rendered when set (e.g. Kyverno / Pod Security) | `null` |
| `containerSecurityContext` | Container `securityContext` for the controller; only rendered when set | `null` |
| `podAnnotations` | Annotations added to the controller pod template (e.g. service-mesh sidecar toggles, Prometheus scrape autodiscovery) | `{}` |
| `podLabels` | Extra labels added to the controller pod template alongside the chart's selector labels (selector labels take precedence on conflict) | `{}` |
| `service.name` | Name of the controller Service that exposes the metrics endpoint | `agent-sandbox-controller` |
| `metrics.serviceMonitor.enabled` | Create a Prometheus Operator `ServiceMonitor` for the controller metrics endpoint (requires the prometheus-operator CRDs) | `false` |
| `metrics.serviceMonitor.additionalLabels` | Extra labels on the `ServiceMonitor` (often required to match the Prometheus `serviceMonitorSelector`, e.g. `release: kube-prometheus-stack`) | `{}` |
| `metrics.serviceMonitor.interval` | Scrape interval | `30s` |
| `metrics.serviceMonitor.scrapeTimeout` | Scrape timeout (omitted unless set) | `""` |
| `metrics.prometheusRule.enabled` | Create a Prometheus Operator `PrometheusRule` for the controller metrics endpoint (requires the prometheus-operator CRDs) | `false` |
| `metrics.prometheusRule.additionalLabels` | Extra labels on the `PrometheusRule` (often required to match the Prometheus `ruleSelector`, e.g. `release: kube-prometheus-stack`) | `{}` |
| `metrics.prometheusRule.additionalGroups` | Additional Prometheus rule groups appended after the chart's starter rule group | `[]` |

### High availability

With `replicaCount` of 2 or more, these opt-in settings protect the controller replicas from being evicted together (the PDB covers voluntary disruptions only) and spread them across nodes. `ScheduleAnyway` is best-effort: both replicas can still land on one node if only one fits. Use `DoNotSchedule` to forbid that.

```yaml
# ha-values.yaml
replicaCount: 2
priorityClassName: agent-sandbox-controller  # an existing PriorityClass
pdb:
  enabled: true
  minAvailable: 1  # keep this below replicaCount, or node drains will block
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: kubernetes.io/hostname
    whenUnsatisfiable: ScheduleAnyway
    labelSelector:
      matchLabels:
        app.kubernetes.io/name: agent-sandbox
        app.kubernetes.io/instance: agent-sandbox  # your Helm release name
```

For an existing release, use the release namespace shown by `helm list -A`. If you change `namespace.create` from `true` to `false`, Helm deletes the namespace and everything in it.

```bash
helm upgrade agent-sandbox ./helm/ \
  --namespace <release namespace> \
  --reset-then-reuse-values \
  --set image.tag=<version> \
  -f ha-values.yaml
```

`--reset-then-reuse-values` needs Helm 3.14 or later. It applies the new chart defaults and then reuses the release's custom values.

For a new release, run the following command.

```bash
helm install agent-sandbox ./helm/ \
  --namespace agent-sandbox-system \
  --create-namespace \
  --set namespace.create=false \
  --set image.tag=<version> \
  -f ha-values.yaml
```

## Metrics

The controller serves Prometheus metrics over HTTP at `:8080/metrics` (exposed by the controller `Service` on the `metrics` port).

To let the Prometheus Operator both scrape the controller and load the chart's starter alerting rule, enable the bundled `ServiceMonitor` and `PrometheusRule`:

```bash
helm install agent-sandbox ./helm/ \
  --namespace agent-sandbox-system \
  --create-namespace \
  --set namespace.create=false \
  --set image.tag=<version> \
  --set metrics.serviceMonitor.enabled=true \
  --set metrics.prometheusRule.enabled=true \
  --set metrics.serviceMonitor.additionalLabels.release=kube-prometheus-stack \
  --set metrics.prometheusRule.additionalLabels.release=kube-prometheus-stack
```

> **Note**: The `ServiceMonitor` and `PrometheusRule` kinds are provided by the prometheus-operator CRDs (`monitoring.coreos.com/v1`). Enabling either one without those CRDs installed will fail at apply time.
>
> The bundled `PrometheusRule` starter set is intentionally small and is most useful once scrape discovery is configured via the chart `ServiceMonitor` or an equivalent Prometheus configuration.

## Development

The chart embeds content generated by the `//go:generate` directives in [`codegen.go`](../codegen.go): the CRDs in `crds/`, and the controller-gen RBAC rules in `files/rbac.generated.yaml` and `files/extensions-rbac.generated.yaml`. Regenerate them with `make fix-go-generate`.

That content is versioned by `Chart.yaml` rather than by its own contents, so **any change to it requires a chart version bump** — otherwise two charts with different contents claim the same version. This is enforced in presubmit by `dev/tools/verify-chart-version`.

```bash
make verify-chart-version   # check
make bump-chart-version     # increment the patch version (bump minor/major by hand)
```

`make lint-helm` lints the chart with [chart-testing](https://github.com/helm/chart-testing), running `helm lint` once per `ci/*-values.yaml` file. Add a values file there when adding a template that is only rendered under non-default values.

The committed `Chart.yaml` continues to follow the source-chart versioning policy above. Published OCI release artifacts (starting with the first stable release containing chart publishing — see [Installation](#installation)) are packaged with `helm package --version X.Y.Z --app-version vX.Y.Z` without rewriting the committed `Chart.yaml`. See [`docs/release.md`](../docs/release.md#helm-chart-staging-and-promotion) for the staging and promotion flow.
