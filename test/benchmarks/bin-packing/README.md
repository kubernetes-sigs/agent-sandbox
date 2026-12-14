# Compare scheduler profiles for Sandbox and SandboxWarmPool

Use this experiment to check whether packing the same number of sandboxes onto
fewer workers affects scheduling or claim latency. The stress harness keeps
background Sandboxes running while it fills a SandboxWarmPool, then issues a
burst of SandboxClaims.

## Choose a scheduler profile

Use a dedicated cluster with at least three similar workers, a fixed worker
count and the extensions controller enabled. The harness records cluster-wide
watch events. Keep the artifacts private.

[The scheduler example](scheduler.yaml) leaves the default profile in place.
The second profile uses [NodeResourcesFit with MostAllocated](https://kubernetes.io/docs/concepts/scheduling-eviction/resource-bin-packing/)
to favor nodes with a higher fraction of requested CPU and memory. Both resources
have equal weight. Other score plugins, placement constraints and available pod
slots still affect the result.

Ask the cluster operator to configure kube-scheduler with both profiles using
its [configuration file](https://kubernetes.io/docs/reference/scheduling/config/).
The example assumes the kubeadm scheduler kubeconfig path. Preserve your
cluster's client connection and existing scheduler settings when merging the
profiles. The scheduler reads this file via `--config`. An unknown scheduler
name can leave pods Pending.

For an individual workload, set these fields on the Sandbox or on the
SandboxTemplate referenced by the SandboxWarmPool. Use the container's actual
resource requirements.

```yaml
spec:
  podTemplate:
    spec:
      schedulerName: sandbox-packed
      containers:
        - name: main
          image: debian:bookworm-slim
          command: ["sleep", "infinity"]
          resources:
            requests:
              cpu: 500m
              memory: 512Mi
```

## Run the comparison

Use Python 3.11+ with the Kubernetes Python client installed. Run the following
from the repository root with KUBECONFIG pointing at the test cluster. Pre-pull
the same image on each worker. Keep the controller settings, image and background
load fixed between runs.

With three workers the example creates six background Sandboxes and six warm
sandboxes. Allow room for six more pods while the pool refills. Check CPU,
memory and pod slots before increasing concurrency. The harness checks pod
capacity only.

```bash
set -e
out=$(mktemp -d)
go build -o "$out/stress" ./test/stress
for scheduler in default-scheduler sandbox-packed; do
  dir="$out/$scheduler"
  mkdir -p "$dir"
  kubectl get nodes -l '!node-role.kubernetes.io/control-plane,!node-role.kubernetes.io/master' \
    -o json > "$dir/nodes.json"
  "$out/stress" --phases=fill,claims-warm --fill-per-node=2 --claims-warm-count=6 \
    --image=debian:bookworm-slim --cpu-request=500m --memory-request=512Mi \
    --scheduler-name="$scheduler" --output-dir="$dir" \
    --profile-controller=false --profile-apiserver=false --collect-metrics=false
  ns=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["config"]["namespace"])' "$dir/summary.json")
  kubectl wait --for=delete "namespace/$ns" --timeout=2m
  python3 test/benchmarks/bin-packing/report.py "$dir"
done
```

Repeat in reverse order and compare several runs at each load level. To examine
CPU-heavy and memory-heavy workloads, change the requests between pairs of runs.
The harness omits scheduler and request fields when you omit the corresponding
flags.

## Interpret the report

- `occupiedWorkers` counts workers hosting benchmark pods immediately before the
  first claim. The report excludes subsequent pool refills. A smaller footprint
  can leave more workers available for large pods.
- `workers` shows pod counts and the benchmark's configured requests as a
  percentage of each worker's allocatable resources. The report checks that
  admission preserved the main container's requests. It excludes sidecars,
  system pods and runtime overhead. Measure actual CPU and memory use separately
  under representative load.
- `fillScheduling` measures the time from first observing a background pod to
  observing PodScheduled. `claimToReady` measures the time from sending a
  SandboxClaim to observing it Ready. Both include watch delivery time.
  Compare p95 and p99 in milliseconds alongside the sample counts.

Inspect incomplete runs and Pending pods before drawing conclusions. Dense
placement increases the impact of a single worker failure. Keep capacity for
pool refills and use topology spread constraints where availability matters.
