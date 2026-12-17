# Testing guide

Three ways to exercise the fleet layer, ordered by cost:

1. **Unit tests** — no infra, seconds.
2. **Offline planner preflight** — no infra, proves a spec plans to the totals
   you intended before you spend a fleet on finding out it doesn't.
3. **Real GKE** — N clusters + a GCS bucket + Workload Identity. Either driven
   by hand (§3) or by the one-command driver (§4).

There is no kind path. The fleet layer's whole subject is per-cluster capacity
reporting and cross-cluster placement, and neither is meaningfully exercised by
two single-node clusters on one laptop.

## Prereqs

```bash
gcloud auth login
gcloud auth application-default login
gcloud config set project <YOUR_PROJECT>
gcloud services enable container.googleapis.com storage.googleapis.com \
  iam.googleapis.com artifactregistry.googleapis.com
```

`artifactregistry.googleapis.com` is needed by §3d and by the XS driver's
Phase 3, both of which push the fleet-member image to Artifact Registry.

Local: `python` 3.11+ (the in-repo SDK requires it), `kubectl` 1.31+, `docker` 26+, gcloud SDK 500+.

## 1. Unit tests — no infra

```bash
cd examples/multi-cluster-fleet/python
python3 -m venv .venv && . .venv/bin/activate
pip install -e '.[test]'
pytest -v
```

Covers the placement selectors, the Hamilton largest-remainder budget split,
replica sizing, the planner end to end, both inventory sources, the
`ClusterProfile` publisher, hub auth, the object store, and the fleet-member's
reconcile loop against a fake API server.

The budget parity assertions in `tests/test_budget.py` are pinned to reference
values, not recomputed — the split is the one thing here that has to be exact,
because a rounding error becomes a fleet that lands short.

## 2. Offline planner preflight — no infra

A spec with `cluster_weights: {}` moves the budget split out of the file and
into whatever the members publish as `agents.x-k8s.io/sandbox-capacity`. That
is the point of the `ClusterProfile` integration, and it is also the failure
mode: the spec no longer states the answer, so nothing catches a wrong capacity
until a six-cluster run has already been spent.

`preflight-cp-plan.py` runs the real `ClusterProfileInventory.load()` and the
real `planner.plan()` against synthetic profiles — only `list_profiles()` is
substituted, so the Hamilton split, `compute_replicas`, the spread-first
pre-pass and the `min_clusters` round-robin all execute as they will on the day.

It runs in one of two modes, chosen from the spec rather than from a flag:

| spec shape | mode | `--capacities` | what is asserted |
|---|---|---|---|
| `min_clusters: N > 0`, `cluster_weights: {}` | hub-driven | **required** — the spec names no clusters | planned == the spec's own per-cluster arithmetic |
| `min_clusters: 0`, `cluster_weights` populated | spec-driven | optional, defaults to the named clusters | the fleet total, and that no named cluster is left empty |

`demo/fleet-spec-xs.yaml` is the second kind: it names three clusters and uses
`placement_policy: image-affinity`, which decides per pool by hashing the
image. There is deliberately no per-cluster figure to check against — that is
what `image-affinity` is for — so the per-cluster split is reported, and what
is asserted is the fleet total plus that no named cluster lands empty
(spread-first guarantees the latter whenever there are at least as many models
as clusters, and the XS spec has six models on three clusters).

```bash
# spec-driven: runs as shipped
./demo/preflight-cp-plan.py demo/fleet-spec-xs.yaml

# state what is actually published instead of the spec's own cluster set
./demo/preflight-cp-plan.py demo/fleet-spec-xs.yaml \
  --capacities std-multi-1=199000,std-multi-2=199000,std-multi-3=199000

# what happens if one member never publishes?
./demo/preflight-cp-plan.py demo/fleet-spec-xs.yaml --omit std-multi-3
```

Exit 0 = the plan matches what the spec describes. Exit 1 = it does not, and
the per-cluster diff is printed. Exit 2 = the invocation is wrong (a hub-driven
spec without `--capacities`, or a count that disagrees with `min_clusters`).

Run the `--omit` case at least once **against a hub-driven spec**. A cluster
with no `sandbox-capacity` property does not drop out — it gets weight 1.0,
stays eligible, and takes a rounding-error share. Nothing errors; the fleet
simply lands short. Note that `--omit` is a no-op on a spec that sets
`cluster_weights` explicitly, as `fleet-spec-xs.yaml` does: the spec's weight
wins, so there is nothing for a missing property to change. Omitting a member
only has consequences where the hub is the source of the weights, which is
precisely why the hub-driven case is the one worth rehearsing.

## 3. Real GKE — by hand

### 3a. Bucket and service account

```bash
export PROJECT=<YOUR_PROJECT>
export REGION=us-central1
export FLEET_BUCKET=agent-sandbox-fleet-$USER
export GSA_EMAIL=fleet-agent@$PROJECT.iam.gserviceaccount.com

gcloud storage buckets create gs://$FLEET_BUCKET --project=$PROJECT --location=$REGION
gcloud iam service-accounts create fleet-agent --display-name="Fleet member GCS access"
gcloud storage buckets add-iam-policy-binding gs://$FLEET_BUCKET \
    --member="serviceAccount:$GSA_EMAIL" --role=roles/storage.objectAdmin
```

`gcloud storage`, not `gsutil`, throughout. On a Compute Engine VM gsutil's own
credential lookup order (metadata SA → `.boto` → legacy_credentials) diverges
from gcloud's, so it can report invalid credentials while every other command
in this guide works. The scripts follow the same rule.

### 3b. Clusters

Two is the minimum useful test. Each cluster costs roughly $70/mo idle.

```bash
export CLUSTERS=(fleet-a fleet-b fleet-c)

for c in "${CLUSTERS[@]}"; do
  gcloud container clusters create-auto $c \
      --project=$PROJECT --region=$REGION --release-channel=rapid
done
```

Autopilot is recommended here because it removes node-pool sizing from the
test. `deploy/create-gke-standard-fleet.sh` builds Standard clusters with image
streaming enabled instead, which is what you want once you start caring about
warm-pool fill time rather than correctness.

**`deploy/example-templates-xs.yaml` does not fit this path.** Those templates
are written for the XS driver's Standard clusters and pin
`nodeSelector: cloud.google.com/gke-nodepool: sandbox-pool` plus
`runtimeClassName: gvisor` and a toleration for the gVisor node taint — none of
which exist on an Autopilot cluster, so every sandbox pod stays `Pending` and
the warm pools never fill. Either drop those three stanzas from a local copy,
or take the Standard path in §4 and use the file as shipped. Whichever you
choose, §3g's `fleetctl apply` assumes the `SandboxTemplate` CRs already exist:
templates are operator-managed, and the fleet-member verifies them rather than
creating them.

### 3c. agent-sandbox, RBAC, and Workload Identity, per cluster

```bash
for c in "${CLUSTERS[@]}"; do
  gcloud container clusters get-credentials $c --region=$REGION --project=$PROJECT

  # agent-sandbox itself — the release manifests install the CRDs AND the
  # controllers. The CRDs alone (../k8s/crds/) admit the objects but leave
  # nothing reconciling them, so no warm pool ever fills and §3f/§3g below
  # wait forever.
  kubectl apply -f https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v0.5.1/manifest.yaml
  kubectl apply -f https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v0.5.1/extensions.yaml
  # On clusters from deploy/create-gke-standard-fleet.sh, also apply the
  # controller-pool patch its post-create output prints — the release
  # manifest does not know about the pool taint.

  kubectl apply -f deploy/rbac.yaml

  # SandboxTemplates are operator-managed — the fleet-member checks that they
  # exist and will not create them. Use your edited copy on Autopilot; see §3b.
  kubectl apply -f deploy/example-templates-xs.yaml

  gcloud iam service-accounts add-iam-policy-binding $GSA_EMAIL \
      --role=roles/iam.workloadIdentityUser \
      --member="serviceAccount:$PROJECT.svc.id.goog[multi-cluster-fleet/fleet-member]"
  kubectl annotate serviceaccount fleet-member -n multi-cluster-fleet \
      iam.gke.io/gcp-service-account=$GSA_EMAIL --overwrite
done
```

### 3d. Build and push the member image

```bash
gcloud artifacts repositories create fleet-images \
    --repository-format=docker --location=$REGION 2>/dev/null || true
gcloud auth configure-docker $REGION-docker.pkg.dev

export FLEET_MEMBER_IMAGE=$(REGION=$REGION REPO=fleet-images ./deploy/build-push.sh)
```

`build-push.sh` composes the full reference itself (`IMAGE` is the bare image
*name* inside it, default `fleet-member`) and prints the pushed ref as its only
stdout — capture it, don't hand it a full `ref:tag`.

The build context is the **repo root**, not `examples/multi-cluster-fleet/` — the Dockerfile copies
both `clients/python/agentic-sandbox-client` (the SDK) and `examples/multi-cluster-fleet/python`.

### 3e. Deploy one member per cluster

```bash
for c in "${CLUSTERS[@]}"; do
  gcloud container clusters get-credentials $c --region=$REGION --project=$PROJECT
  CLUSTER_NAME=$c FLEET_BUCKET=$FLEET_BUCKET FLEET_MEMBER_IMAGE=$FLEET_MEMBER_IMAGE \
    ./deploy/render.sh deploy/fleet-member-deployment-wi.yaml | kubectl apply -f -
  kubectl -n multi-cluster-fleet rollout status deployment/fleet-member --timeout=120s
done
```

Use `render.sh`, not bare `envsubst`. `envsubst` expands an unset variable to
empty and emits the manifest anyway; `render.sh` refuses. This matters most for
`--cluster-manager`, where empty is falsy and drops the label selector, so the
member inventories every `ClusterProfile` on the hub — including other fleets'.

### 3f. Verify the members are reporting

```bash
gcloud storage ls gs://$FLEET_BUCKET/fleet/capacity/
gcloud storage cat gs://$FLEET_BUCKET/fleet/capacity/fleet-a.json | jq
```

Expected: one `fleet/capacity/<cluster>.json` per cluster, `updated_at` within
the last 60 s, `warmpool_depth: 0` initially.

### 3g. Apply a spec and watch placement

Edit `demo/fleet-spec-xs.yaml` so `cluster_weights` names your clusters, then:

```bash
pip install -e ./python
fleetctl apply -f demo/fleet-spec-xs.yaml
fleetctl status
gcloud storage cat gs://$FLEET_BUCKET/fleet/assignments.json | jq

CLUSTERS="${CLUSTERS[*]}" PROJECT=$PROJECT REGION=$REGION ./demo/observe.sh
```

`observe.sh` prints a per-cluster snapshot plus the GCS side. Two inputs to get
right:

- Bash does not export arrays — pass `CLUSTERS="${CLUSTERS[*]}"` as shown, or
  the script silently falls back to its two-cluster default.
- Set `REGION` for the regional (Autopilot) clusters above, or `ZONE` for zonal
  Standard clusters such as the XS driver's. `get-credentials` does not find a
  zonal cluster by region, and vice versa.

Expected: `assignments.json` in the bucket, members reconcile within 30 s, and
the per-cluster budgets sum to exactly `max_concurrent`, each model's pool
sized by its `target_tasks`-proportional share (clamped by `max_pool`).

### 3h. Failure injection

```bash
FLEET_SPEC=demo/fleet-spec-xs.yaml CLUSTERS="${CLUSTERS[*]}" \
  PROJECT=$PROJECT REGION=$REGION FLEET_BUCKET=$FLEET_BUCKET \
  ./demo/observe.sh --fail-modes
```

`FLEET_SPEC` is required and must be the **same spec this fleet was built
from**. Fail modes 1 and 3 recover by re-applying it; pointing it at a
different spec replaces the live assignment instead of restoring it, and the
recovery you then observe is a re-plan of something else.

Runs all three: kill a member (its capacity report ages out; the next `apply`
freezes its entry — pools kept, `stale_since` set, nothing routed there — and
places its models again on the live clusters), hand-delete a warm pool (the
member recreates it on the next reconcile), and corrupt `assignments.json`
(members log a parse error and keep serving last-known-good).

Each should recover without operator intervention. The corrupt-JSON case is the
one worth watching closely — a member that *stops* serving on a bad read is a
regression, because the bucket is a shared blast radius.

### 3i. Teardown

Drain **through** the fleet layer first:

```bash
fleetctl apply -f demo/fleet-spec-drain.yaml
```

Do not just scale the members to zero. A member that restarts reads whatever
assignment is still in the bucket and begins reconciling it immediately — that
has silently re-warmed a fleet well before its intended start time and made the
measurement that followed unusable.

Then:

```bash
for c in "${CLUSTERS[@]}"; do
  gcloud container clusters delete $c --region=$REGION --project=$PROJECT --quiet
done
gcloud storage rm -r "gs://$FLEET_BUCKET/**"
gcloud storage buckets delete gs://$FLEET_BUCKET
gcloud iam service-accounts delete $GSA_EMAIL --quiet
```

## 4. Real GKE — the XS driver

`demo/run-xs-e2e.sh` is §3 in one command, across three XS Standard clusters
with image streaming on. Every phase is idempotent, so re-running after a
failure resumes rather than duplicates.

```bash
PROJECT=my-proj FLEET_BUCKET=my-bucket ./demo/run-xs-e2e.sh
```

| phase | what it does |
|---|---|
| 1 | verify prereqs — env vars, gcloud auth, quota estimate |
| 2 | create N clusters via `deploy/create-gke-standard-fleet.sh` |
| 3 | install agent-sandbox + fleet-member on each; bucket + WI binding |
| 4 | apply `demo/fleet-spec-xs.yaml`, measure cold wall-clock to fully warm |
| 5 | claim stress test, print summary |
| 6 | optional `--spindown` — node pools to zero, control planes left up |

Overridable: `ZONE`, `CLUSTER_PREFIX`, `N_CLUSTERS`, `FLEET_MEMBER_IMAGE`,
`USE_GVISOR`, `STRESS_RATE`, `STRESS_DURATION`, `SKIP_STRESS`, `SKIP_TEARDOWN`,
and `PHASE` to run exactly one phase.

`USE_GVISOR` defaults to `yes` and must agree with
`deploy/example-templates-xs.yaml`, which ships requesting
`runtimeClassName: gvisor`. Phase 3 checks both directions and stops if they
disagree — otherwise the mismatch only shows up as Phase 4 timing out after 15
minutes on pods that could never be admitted.

Phase 6 does not delete anything — it scales node pools to zero and leaves the
control planes billing at roughly $0.30/hr. For a real teardown use
`./deploy/create-gke-standard-fleet.sh delete`.

`deploy/example-templates-xs.yaml` holds the `SandboxTemplate` CRs the XS spec
expects, and Phase 3 applies them. Templates are operator-managed; the
fleet-member only verifies they exist and will not create them for you.

## 5. Claim load test

§3 and §4 exercise the WarmPool → Sandbox path. `stress-e2e.py` exercises the
full lifecycle — WarmPool → Sandbox → **SandboxClaim adoption** → Ready →
delete — and is what makes the capacity-aware selector respond to real load.

```bash
cd python && . .venv/bin/activate
export FLEET_BUCKET=<your-bucket> PROJECT=<your-project> REGION=us-central1

python ../demo/stress-e2e.py --rate 5 --duration 60
```

It reads the current `assignments.json`, rotates through every pool weighted by
size, refreshes kubeconfig contexts itself, and cleans up after itself unless
told otherwise. It prints per-cluster counts and latency percentiles.

- `--rate` claims/sec. Ramp to 20+ to stress warm-pool replenishment.
- `--duration` seconds. `--rate 20 --duration 300` ≈ 6k claims — but see
  `--max-outstanding`: the *offered* rate is what you set, and the summary
  reports how much of it was actually served.
- `--keep-claims` leaves the `SandboxClaim`s in place for inspection.
- `--concurrency` worker threads, default 128. This is a worker count, not a
  rate limit.
- `--per-cluster-concurrency` in-flight claims per cluster, default 20. This is
  the one that protects a single control plane.
- `--max-outstanding` cap on total in-flight claims, default `4 ×
  --concurrency`. Once it is reached, further ticks are **skipped and counted**
  rather than queued, so a rate the fleet cannot drain shows up as
  `ticks SKIPPED` instead of silently extending the run past `--duration`.
- `--strategy` defaults to `hash`. `round-robin` is refused at startup when any
  template is hosted on more than one cluster: `create_sandbox` resolves again
  internally, and a stateful strategy makes that second resolution disagree
  with the one this harness used to pick a semaphore, so claims land on a
  different cluster than the summary reports.

Check the `claims LEAKED` line before trusting anything else. A failed delete
leaves a claim holding a warm sandbox for the remainder of the run, so the pool
drains and the latency numbers after that point are measuring cold creation.

Watch `fleetctl status` in another terminal: `wp_depth` should stay roughly
constant, `wp_ready` may dip and recover, and `active_claims` should climb to a
plateau and return to 0 afterwards.

**Watch `wp_ready` in `fleetctl status`, not just the latency.** The harness
does not compute a warm-hit rate; `wp_ready` holding up is the signal that
claims are being served from the pre-warmed pool. If it collapses, the pool is
draining faster than the `SandboxWarmPool` controller replenishes it, and every
latency number in the summary is then measuring cold sandbox creation instead
of the fleet.

## 6. Acceptance checklist

- [ ] `pytest -v` in `examples/multi-cluster-fleet/python` — 100% pass
- [ ] `python -m agent_sandbox_fleet.fleet_member --help` — entrypoint works
- [ ] `./deploy/build-push.sh` — image builds from the repo root and prints
      the pushed ref on stdout
- [ ] `./demo/preflight-cp-plan.py demo/fleet-spec-xs.yaml` — exit 0
- [ ] the same against a hub-driven spec, which needs `--capacities`, and
      `--omit <cluster>` there shows the short landing rather than an error
- [ ] 3+ clusters, two member replicas each, all publishing capacity within
      60 s; `kubectl -n multi-cluster-fleet get lease fleet-member` names
      exactly one holder per cluster
- [ ] `fleetctl apply` on a 3-image spec spreads pools per the selected policy,
      and per-cluster totals sum **exactly** to `max_concurrent`
- [ ] Fail-mode 1 (kill both member replicas): the next `apply` freezes that
      cluster's entry (`stale_since`), re-places its models elsewhere, and
      deletes nothing; `fleetctl status` marks it `*`
- [ ] Fail-mode 2 (delete pool): member recreates within 60 s
- [ ] Fail-mode 3 (corrupt JSON): member logs the error and keeps serving
- [ ] `stress-e2e.py --rate 5 --duration 60` — >95% success, 0 leaked claims,
      0 skipped ticks at this rate
- [ ] `active_claims` climbs during the stress run and returns to 0
- [ ] Member memory stays under 200 MiB with 50 `SandboxWarmPool`s managed
- [ ] A second `fleetctl apply` while the first is in flight loses with
      `CASConflict` rather than overwriting a plan it never read
- [ ] `fleetctl apply -f demo/fleet-spec-drain.yaml` empties the fleet

## Troubleshooting

**`storage: NotAuthenticated`** — the WI binding didn't take:

```bash
kubectl -n multi-cluster-fleet describe sa fleet-member | grep iam.gke.io
gcloud iam service-accounts get-iam-policy $GSA_EMAIL
```

If you ran `setup-hub.sh`, note that it annotates each member's ServiceAccount
with a new per-member GSA, which redirects *every* Google API call from that
pod — including the bucket writes. That is why `--bucket` is required there.

**Capacity reports never appear** — check the member's logs for GCS 403s, then
bucket-level IAM for the GSA.

**Warm pools created but pods `Pending`** — not a fleet problem. That's the
sandbox controller or the GKE scheduler; `kubectl describe pod` in the target
cluster.

**Every hub call times out while bucket writes keep working** — routing, not
credentials. A GKE control plane's public IP is not a Google API endpoint, so
Private Google Access does not cover it. Use `--private-endpoint` when members
and hub share a VPC. Members read the hub ConfigMap once at startup, so
`kubectl rollout restart deployment/fleet-member` after any change to it.

**`fleetctl apply` succeeds but nothing reconciles** — compare the generation in
`assignments.json` against the `fleet.agent-sandbox.io/assignment-generation`
annotation on any managed pool, and check `--reconcile-interval`.

**Assignments keep churning mid-run** — you are probably using `--loop` for a
one-shot fill. A heartbeat that goes stale triggers a replan; the stale
cluster's pools are frozen rather than reaped, but its models are placed again
on the live clusters, so the fleet grows past `max_concurrent` until the
heartbeat returns and the next replan removes the duplicates — churn either
way.

**Two members in the same cluster fighting** — they should not be able to: the
Deployment runs two replicas and only the Lease holder
(`kubectl -n multi-cluster-fleet get lease fleet-member`) runs the loops. If
both are acting, one was started with `--no-leader-elect`, or a second
Deployment with a different `--lease-name` exists.

## Cost notes

A 3-cluster Autopilot test fleet, idle: roughly $219/mo in cluster management
fees, ~$5/mo for the member pods, under $1/mo for GCS and Artifact Registry.

Don't leave a test fleet running. §3i for the manual path,
`./deploy/create-gke-standard-fleet.sh delete` for the XS driver.
