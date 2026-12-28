# Multi-cluster fleet for agent-sandbox

**Status: example.** Not part of the supported `sigs.k8s.io/agent-sandbox` API
surface. A Python package plus deployment manifests, opt-in and out of the
controller's path.

Pre-warms `SandboxWarmPool` capacity across many clusters from a single fleet
spec, so an RL rollout or batch-eval workload can reach a scale no single
cluster can hold. It is **not** a general-purpose multi-cluster scheduler and is
not trying to become one — no federation, no cross-cluster control plane. See
[What this deliberately does not do](#what-this-deliberately-does-not-do).

Two moving parts: `fleetctl`, which plans; and an in-cluster `fleet-member`
per cluster (a two-replica Deployment; the Lease holder reconciles that plan
locally).

## How it works

```
                    ┌─────────────────┐
   fleetctl apply ──▶  object store   ◀── capacity reports
   (spec + plan)    │  (GCS bucket)   │
                    └────────┬────────┘
                             │ assignments.json
            ┌────────────────┼────────────────┐
            ▼                ▼                ▼
      ┌───────────┐    ┌───────────┐    ┌───────────┐
      │ cluster A │    │ cluster B │    │ cluster C │
      │fleet-member│   │fleet-member│   │fleet-member│
      │     ↓      │   │     ↓      │   │     ↓      │
      │SandboxWarm │   │SandboxWarm │   │SandboxWarm │
      │   Pools    │   │   Pools    │   │   Pools    │
      └───────────┘    └───────────┘    └───────────┘
            │                │                │
            └────────────────┼────────────────┘
                             ▼  (optional)
                   ClusterProfile CRs on a hub
                   — inventory + published capacity
```

1. **Placement is object-storage-mediated.** No Karmada / KubeFleet / OCM. A
   per-cluster `fleet-member` reads its slice of `assignments.json` from a shared
   bucket and reconciles local `SandboxWarmPool` objects. `SandboxTemplate` CRs
   are operator-managed (kubectl or GitOps); the fleet-member only verifies they
   exist. Members pull; nothing reaches into a cluster from outside.
2. **Placement is capacity-aware.** Each `fleet-member` publishes warm-pool
   depth, ready count, in-flight claims and node pressure on an interval
   (`--capacity-interval`, default 30 s). The planner weights the split by what
   clusters actually report, using a Hamilton largest-remainder split so
   per-cluster totals sum exactly to the fleet target.
3. **Inventory is pluggable.** By default the planner discovers clusters from
   capacity reports in the bucket. With `--inventory=clusterprofile` it reads
   SIG-Multicluster [`ClusterProfile`](https://github.com/kubernetes-sigs/cluster-inventory-api)
   CRs from a hub instead, and each member publishes its own capacity into its
   own profile. The spec and `assignments.json` still travel through the bucket
   either way.
4. **Failure is graded, and teardown is never implicit.** A cluster whose
   capacity report goes stale (>90 s) leaves new placement at once, but the
   pools it holds are frozen (`stale_since` in `assignments.json`) and claims
   stop routing there; its entry is emptied only after `stale_teardown_after_s`
   (default 15 min, `0` = never) or an explicit drain (weight `0`,
   `models: []`). The member also refuses an empty pool set while its own
   capacity publishes are failing, so a broken credential cannot drain a
   healthy cluster. `fleetctl apply --dry-run` prints every teardown before
   anything is written.

[ARCHITECTURE.md](ARCHITECTURE.md) has the design in full.

## Prerequisites

- `kubectl`, `python` 3.11+ (the in-repo SDK requires it), `docker`, and `gcloud`
- A GCS bucket the planner and every member can read/write
- agent-sandbox installed on every member cluster, with the extension
  controllers enabled (`SandboxTemplate`, `SandboxWarmPool`)

On GKE, prefer Workload Identity over a service-account key — the
ClusterProfile path assumes it.

## Install

```bash
cd examples/multi-cluster-fleet
export FLEET_BUCKET=agent-sandbox-fleet-$USER

pip install -e ./python                        # provides `fleetctl`
export FLEET_MEMBER_IMAGE=$(./deploy/build-push.sh)
```

`build-push.sh` composes the full image reference itself — registry host and
project from `gcloud config`, a content-addressed tag from the build inputs —
and prints the pushed ref as its only stdout, which is why it is captured
rather than supplied. Do not pass it a full `ref:tag` via `IMAGE`; that
variable is the bare image *name* inside the composed reference (override
`REGION`/`REPO`/`IMAGE` individually if the defaults don't fit).

The image build context is the **repo root**, not `examples/multi-cluster-fleet/` — the Dockerfile
copies both the in-repo Python SDK and `examples/multi-cluster-fleet/python`.

Deploy one member per cluster. `CLUSTER_NAME` must match the context it is
applied to — it is the identity the member reports capacity under, so a
mismatch makes two clusters overwrite one capacity object:

```bash
for ctx in cluster-a cluster-b cluster-c; do
  CLUSTER_NAME="$ctx" FLEET_BUCKET="$FLEET_BUCKET" \
  FLEET_MEMBER_IMAGE="$FLEET_MEMBER_IMAGE" \
    ./deploy/render.sh deploy/fleet-member-deployment-wi.yaml \
    | kubectl --context "$ctx" apply -f -
done
```

Render with `render.sh`, never bare `envsubst`: it refuses to emit a manifest
containing an unsubstituted variable. Bare `envsubst` expands an unset variable
to empty, and several of these flags are silently permissive when empty.

Apply a spec and watch it land:

```bash
fleetctl apply -f demo/fleet-spec.yaml
fleetctl status
kubectl --context cluster-a -n multi-cluster-fleet get sandboxwarmpools
```

Within about 30 s you should see `SandboxWarmPool` objects on each cluster, and
`fleetctl status` reporting per-cluster depth and claim-latency P90.

Their **requested** replicas (`spec.replicas`) land exactly where the plan put
them: the largest-remainder split divides `max_concurrent` across clusters by
weight, summing to exactly that budget whatever the clusters report, and each
model's pool takes its `target_tasks`-proportional share of it (clamped by
`max_pool`, floored at one replica per placed pool). **Ready** replicas are a
separate question — they trail while
pods pull and start, and they stay short if a cluster was assigned more than it
can actually hold, which is precisely what a cluster publishing no
`sandbox-capacity` causes. A plan that sums correctly and a fleet that is
actually full are not the same claim; see
[Two things that will bite you](#two-things-that-will-bite-you).

Tear the fleet down **through the fleet layer**, with the zero-model spec:

```bash
fleetctl apply -f demo/fleet-spec-drain.yaml
```

Do not just scale the members to zero. A member that restarts reads whatever
assignment is still in the bucket and begins reconciling it immediately, which
has silently re-warmed a fleet well before its intended start time.

## Using ClusterProfile for inventory

Instead of inferring the fleet from whoever wrote a capacity report, read it
from `ClusterProfile` CRs on a hub cluster. Members publish their own capacity
into their own profile via server-side apply, so the fleet describes itself.

The hub should not be a cluster under test — the planner depends on it.

```bash
# 1. install the CRD + per-member RBAC on the hub
./deploy/setup-hub.sh \
  --hub-cluster my-hub --hub-location us-central1-a \
  --project my-project \
  --members cluster-a,cluster-b,cluster-c \
  --bucket "$FLEET_BUCKET" --dry-run     # drop --dry-run when it looks right
```

`--bucket` is required: the script annotates each member's ServiceAccount with a
new per-member GSA, and that redirects *every* Google API call from the pod,
including the bucket writes the fleet already depends on.

```bash
# 2. give EVERY member a credential-free kubeconfig for the hub.
#    This emits the PUBLIC hub endpoint; add --private-endpoint only for
#    members that share a VPC with the hub (see below).
./deploy/gen-hub-kubeconfig.sh \
  --hub-cluster my-hub --hub-location us-central1-a --project my-project \
  > hub-cm.yaml
for ctx in cluster-a cluster-b cluster-c; do
  kubectl --context "$ctx" apply -f hub-cm.yaml
done
```

Every member, not just the first: a member without this ConfigMap cannot reach
the hub, so its `ClusterProfile` is never updated and it drops out of the
inventory — while still writing capacity to the bucket, so it looks alive.
`setup-hub.sh` distributes the same ConfigMap itself, to the members *and* to
the planner's cluster if that is not one of them; this step is for members
added afterwards.

The ConfigMap holds only an address and a CA certificate — no token, no key.
Authentication happens at runtime via `--hub-token-source=gke-metadata`.

Endpoint mode follows the network path, and it is **not necessarily uniform
across a fleet** — it is a property of each member's route to the hub, not of
the fleet as a whole. Add `--private-endpoint` for members that share a VPC
with the hub; leave it off for a member that reaches the hub over the internet,
for example one in a separate VPC egressing through Cloud NAT, where the
private address is simply unroutable. A hub whose private endpoint must serve
members in other regions also needs `--enable-master-global-access` before the
private form works at all. If a fleet spans both kinds, generate two ConfigMaps
and apply each to its own set of contexts.

Reachability is the usual failure here and it looks like an auth problem: if
the member's bucket writes keep working while every hub call times out, it is
routing, not credentials. A GKE control plane's public IP is not a Google API
endpoint, so Private Google Access does not cover it. Members read this ConfigMap once at
startup, so after any change restart all of them — a partial restart leaves the
fleet split across two hub addresses:

```bash
for ctx in cluster-a cluster-b cluster-c; do
  kubectl --context "$ctx" -n multi-cluster-fleet \
    rollout restart deployment/fleet-member
done
```

```bash
# 3. turn on publishing, on every member. The capacity is PER CLUSTER --
#    substitute each cluster's own measured ceiling, not one figure for all.
for pair in cluster-a:50000 cluster-b:50000 cluster-c:20000; do
  ctx="${pair%%:*}" cap="${pair##*:}"
  CLUSTER_NAME="$ctx" FLEET_BUCKET="$FLEET_BUCKET" SANDBOX_CAPACITY="$cap" \
    ./deploy/render.sh deploy/fleet-member-clusterprofile-patch.yaml \
    | kubectl --context "$ctx" patch deployment fleet-member \
        -n multi-cluster-fleet --patch-file /dev/stdin
done
```

`SANDBOX_CAPACITY` is how many sandboxes *that* cluster can hold — schedulable
nodes times pods per node, whichever of max-pods or CPU/memory requests binds
first — so it differs per cluster whenever the node pools do. Copying one
number across a heterogeneous fleet overstates the small clusters, and an
overstated cluster is weighted as if it were large: it is assigned replicas it
cannot make Ready, which is the same underfill as publishing nothing at all,
just harder to spot because a value *is* present. When in doubt, understate it;
an under-weighted cluster costs you distribution, not readiness.

Leaving a member out of this loop is the failure described under
[Two things that will bite you](#two-things-that-will-bite-you): it publishes no
`sandbox-capacity`, is weighted 1.0 rather than dropped, and quietly absorbs a
share of the fleet it cannot hold.

An empty `--cluster-manager=` is falsy, which drops the label selector and
quietly inventories every `ClusterProfile` on the hub — including other fleets'.
This is the concrete reason for `render.sh`.

Verify **ownership**, not just that the value is present — a client-side apply
would land the data and own nothing:

```bash
for c in cluster-a cluster-b cluster-c; do
  printf '%s: ' "$c"
  kubectl --context my-hub get clusterprofile "$c" -n fleet-system \
    -o jsonpath='{.metadata.managedFields[*].manager}{"\n"}'
done
# every line must contain agent-sandbox-fleet-member
```

```bash
# 4. plan against the hub
fleetctl apply -f demo/fleet-spec.yaml \
  --inventory=clusterprofile --hub-context=my-hub --require-heartbeat
```

Pass `--hub-context` explicitly. Without it the planner silently uses your
current context, which is rarely the hub.

Properties the members publish, all under `agents.x-k8s.io/`:
`heartbeat`, `warmpool-depth`, `warmpool-ready`, `active-claims`,
`node-pressure-score`, `max-replicas`, `sandbox-capacity`. Profiles live in
`fleet-system` at `v1alpha1` by default; override with `--hub-namespace` and
`--hub-api-version`.

### Two things that will bite you

**A cluster with no `sandbox-capacity` property does not drop out — it gets
weight 1.0.** It stays eligible, receives pools, and takes a rounding-error
share of the fleet. The plan succeeds and no error is raised — the assignment
still sums to `max_concurrent` — but the cluster cannot fill what it was
given, so the fleet lands short on *ready* capacity.
Check the published properties on every profile before a large apply.
Note that `fleetctl show-registry` always describes the *published* spec and
takes no `-f`, so it answers "is every member fresh?" and not "what will this
spec do?".

**Avoid `--loop` for a one-shot fill.** A heartbeat that goes stale mid-run
triggers a replan; the stale cluster's pools are frozen rather than reaped, but
its models are placed again on the live clusters, so the fleet grows past
`max_concurrent` until the heartbeat returns and the next replan removes the
duplicates — churn either way.

## `fleetctl`

| command | what it does |
|---|---|
| `apply -f SPEC` | plan and write spec + `assignments.json` to the bucket |
| `status` | per-cluster table: depth, ready, claim P90 |
| `show-assignments` | dump the current `assignments.json` |
| `show-registry` | dump the live planner registry (freshness check) |
| `route --template NAME` | which cluster hosts a template, plus a ready-to-run `gcloud get-credentials` |

Inventory flags apply to every subcommand: `--inventory`, `--hub-kubeconfig`,
`--hub-context`, `--hub-namespace`, `--hub-token-source`, `--hub-api-version`,
`--cluster-manager`, `--require-heartbeat`. The bucket comes from `--bucket` or
`$FLEET_BUCKET`.

Each `apply` advances the assignment generation by one, derived from whatever
is already published — there is no `generation` field to author in the spec,
and one left over in an old spec file is warned about and ignored. `apply
--generation N` overrides that for replay and disaster recovery; it is
rejected unless `N` is strictly greater than the published generation. Two
concurrent applies do not interleave: the loser gets a `CASConflict` instead
of overwriting a plan it never read.

## What this deliberately does not do

- **CRD-ify the fleet spec.** It ships as JSON in a bucket. Promoting it to a
  `SandboxFleet` CRD on the hub is future work.
- **Route user-facing `SandboxClaim`s across clusters.** This is fleet-driven
  pre-warming only; claim routing is a separate concern.
- **Distribute model weights.** `python/agent_sandbox_fleet/trainer.py` writes
  manifests and fake deltas to the bucket for reference, but nothing consumes
  them. A real loop needs a counterpart in the inference backend.
- **Generic multi-cluster anything.** Scope is RL and batch workloads on
  agent-sandbox. This is not a Karmada/KubeFleet/OCM/MultiKueue alternative and
  will not grow into one.

## Layout

```
fleet/
├── ARCHITECTURE.md              deep design
├── python/agent_sandbox_fleet/  reuses the agent-sandbox Python SDK
│   ├── fleet_member.py          per-cluster daemon: reconcile + publish capacity
│   ├── planner.py               the plan behind `fleetctl apply`
│   ├── cli.py                   fleetctl
│   ├── inventory.py             GCS and ClusterProfile inventory sources
│   ├── publisher.py             writes capacity into a ClusterProfile (SSA)
│   ├── hubauth.py / hubcheck.py hub credentials and preflight
│   ├── placement.py             cluster selectors
│   ├── budget.py                Hamilton largest-remainder split
│   ├── sizing.py                replica sizing
│   ├── resolver.py              template → cluster routing
│   └── objectstore.py           GCS client
├── deploy/                      Dockerfile, RBAC, Deployments, hub setup scripts
└── demo/                        example specs and the claim-path benchmark
```
