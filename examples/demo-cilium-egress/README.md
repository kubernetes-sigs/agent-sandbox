# Per-identity egress allowlisting for agent-sandbox (Cilium FQDN policy)

This self-contained example demonstrates, end-to-end on GKE, that **a network
policy bound to a workload identity controls which external domains a sandbox can
reach**.

Two agent-sandbox sandboxes get **distinct Kubernetes identities**. A Cilium
policy lets **identity A** reach `github.com` while **identity B** is denied —
proven by `git clone` succeeding in A and failing in B. Then a second policy
**allowlists identity B**, and its clone starts working too.

## Architecture

```mermaid
flowchart TB
  EXT["external client (curl)<br/>optional ingress"]
  GH["github.com:443<br/>(public internet)"]

  subgraph CL["GKE Standard cluster — CNI: self-managed upstream Cilium"]
    subgraph KS["kube-system"]
      CIL["Cilium agent<br/>+ L7 DNS proxy"]
      KD["kube-dns"]
    end
    subgraph AS["namespace: agent-sandbox-system"]
      GWY["GKE Gateway + sandbox-router<br/>(optional ingress add-on)"]
    end
    subgraph ND["namespace: sandbox-demo"]
      SA["Sandbox A (pod)<br/>SA: sa-team-a<br/>label: demo.identity=team-a"]
      SB["Sandbox B (pod)<br/>SA: sa-team-b<br/>label: demo.identity=team-b"]
      NP["CiliumNetworkPolicies<br/>• allow-dns (both identities)<br/>• team-a-allow-github<br/>• team-b-allow-github (phase 2)"]
    end
  end

  NP -->|program identity-based egress rules| CIL

  EXT -.optional.-> GWY
  GWY -.routes by X-Sandbox-ID.-> SA
  GWY -.->  SB

  SA -.->|DNS via proxy| CIL
  SB -.->|DNS via proxy| CIL
  CIL --> KD

  SA ==>|443 ALLOWED| GH
  SB -.->|443 DENIED until phase 2| GH

  classDef allow stroke:#2e7d32,stroke-width:2px,fill:#e8f5e9;
  classDef deny stroke:#c62828,stroke-width:2px,fill:#ffebee;
  classDef opt stroke:#1565c0,stroke-width:1px,stroke-dasharray:4 3,fill:#e3f2fd;
  class SA allow;
  class SB deny;
  class GWY,EXT opt;
```

Each sandbox pod carries a `demo.identity` label (and its own ServiceAccount).
Cilium derives the pod's **security identity from the label, not the SA** — the
SA is kept only for hygiene (see "A note on the ServiceAccount" below). Every
egress packet is evaluated by the Cilium dataplane against
the `CiliumNetworkPolicies`: DNS is allowed for both identities (and snooped by
the L7 DNS proxy so `toFQDNs` can resolve `github.com`), but only the identity
named in a `*-allow-github` policy may open 443 to github. The blue dashed path
is the **optional gateway routing** ingress add-on (see below); the egress
decision is identical regardless of how the request arrives.

### Phase flow (the demo story)

```mermaid
flowchart LR
  subgraph P1["Phase 1 — one policy, mapped to team-a"]
    A1["team-a:<br/>git clone github"] --> RA{"matches<br/>team-a-allow-github?"}
    RA -->|yes| OKA["✅ clone succeeds"]
    B1["team-b:<br/>git clone github"] --> RB{"matches any<br/>allow policy?"}
    RB -->|no → default-deny| NOB["⛔ blocked (timeout)"]
  end
  subgraph P2["Phase 2 — allowlist team-b's identity"]
    APPLY["kubectl apply<br/>team-b-allow-github"] --> B2["team-b:<br/>git clone github"]
    B2 --> RB2{"matches<br/>team-b-allow-github?"}
    RB2 -->|yes| OKB["✅ clone succeeds"]
  end
  P1 --> P2

  classDef ok stroke:#2e7d32,stroke-width:2px,fill:#e8f5e9;
  classDef no stroke:#c62828,stroke-width:2px,fill:#ffebee;
  class OKA,OKB ok;
  class NOB no;
```

## Why Cilium + GKE Standard (not Autopilot)

Upstream Kubernetes `NetworkPolicy` can only match IP CIDRs — **not domains**.
Allowing `github.com` by name requires a CNI extension. This demo uses real
**`CiliumNetworkPolicy` with `toFQDNs`**, which needs control of the CNI. GKE
Autopilot (and Dataplane V2) only exposes GKE's `FQDNNetworkPolicy` wrapper, not
raw Cilium policy — so we run **GKE Standard with self-managed upstream Cilium**.

Cilium derives a label-based **security identity** for every pod, which is the
natural carrier of "the identity a policy maps to": each sandbox pod carries a
`demo.identity=<team>` label, and each policy's `endpointSelector` matches that
label. (The pod also has its own Kubernetes ServiceAccount, but that is *not*
what Cilium keys on — see "A note on the ServiceAccount" below.)

## How "policy maps to identity" works here

- Each Sandbox carries a propagated pod label **`demo.identity: team-a|team-b`**
  (this is what Cilium turns into a security identity) and runs as its own
  **ServiceAccount** (`sa-team-a` / `sa-team-b`).
- `10-cilium-allow-dns.yaml` selects **both** identities. In Cilium, once any
  egress rule selects an endpoint it becomes **default-deny egress** — so this
  both (a) locks egress down to DNS only and (b) enables the L7 DNS proxy that
  `toFQDNs` needs to resolve domains.
- `20-cilium-team-a-allow-github.yaml` opens `github.com:443` for **team-a only**.
- team-b has no such rule → its github traffic is dropped.
- `40-cilium-team-b-allow-github.yaml` (phase 2) adds the same allow for team-b.

### A note on the ServiceAccount

The two ServiceAccounts (`sa-team-a` / `sa-team-b`) are **not required** for the
egress demo. Cilium builds each pod's security identity from its **labels**, so
the `CiliumNetworkPolicy` `endpointSelector` matches `demo.identity`, never the
SA. The sandboxes also set `automountServiceAccountToken: false`, so no token is
even mounted. You could delete the SAs and the allow/deny behavior would be
unchanged.

They're kept on purpose, for realism rather than function:

- **Hygiene** — without `serviceAccountName`, the pods would run as the namespace
  `default` SA. A dedicated SA per workload is good practice.
- **Workload Identity anchor** — if a sandbox ever needs to call a Google Cloud
  API (e.g. read a GCS bucket), this KSA is exactly what you'd map to an IAM
  principal via Workload Identity Federation. The SA is the GCP-facing identity;
  the label is the network-facing identity. They are independent layers that
  happen to move together here.

## Requirements

- `gcloud` (authenticated; project access to create a GKE cluster)
- `kubectl`
- `cilium` CLI — https://github.com/cilium/cilium-cli/releases (or `brew install cilium-cli`)
- `hubble` CLI — only for the optional flow-log inspection in Observability
  (`hubble observe`). It's a **separate** binary from `cilium-cli`:
  https://github.com/cilium/hubble/releases (or `brew install hubble`)
- The optional gateway-routing add-on needs the Cloud Build API enabled. Cloud
  Build builds the exec-server image remotely, so you need no local `docker`.
  The add-on also needs a local `python3`, which `scripts/test-ingress.sh` uses
  to parse gateway responses.

## Quick start

```bash
cd examples/demo-cilium-egress

# Provision everything: cluster -> Cilium -> agent-sandbox -> demo resources.
./scripts/setup-all.sh

# Run the e2e assertions (phase 1 deny/allow, phase 2 allowlist).
./scripts/test.sh
```

Override defaults via env vars (see `env.sh`), e.g. `ZONE=us-west1-a ./scripts/setup-all.sh`.

## What each script does

| Script | Purpose |
|---|---|
| `scripts/01-create-cluster.sh` | GKE Standard cluster, **no** Dataplane V2 (guards against `anetd`). |
| `scripts/02-install-cilium.sh` | Installs upstream Cilium (`gke.enabled`, `ipam=kubernetes`) + DNS proxy. |
| `scripts/03-install-agent-sandbox.sh` | Applies the latest agent-sandbox core + extensions release. |
| `scripts/04-deploy-demo.sh` | Namespace, identities, baseline DNS policy, team-a allow, two sandboxes. |
| `scripts/setup-all.sh` | Runs 01→04 (idempotent). |
| `scripts/test.sh` | E2E verification; exits non-zero on any failed assertion. |
| `scripts/teardown.sh` | Removes demo resources; `--all` also deletes the cluster. |
| `scripts/optional-gateway-routing.sh` | **Optional**: builds the exec-server image (Cloud Build) and deploys the Go sandbox-router + GKE Gateway (ingress). |
| `scripts/05-observability.sh` | **Optional**: enables Managed Prometheus + Hubble metrics and ships egress-violation metrics to Cloud Monitoring. |

## Manifests

| File | Role |
|---|---|
| `manifests/00-namespace-and-identities.yaml` | Namespace + `sa-team-a` / `sa-team-b`. |
| `manifests/10-cilium-allow-dns.yaml` | Baseline: default-deny egress + DNS (for both identities). |
| `manifests/20-cilium-team-a-allow-github.yaml` | Allow `github.com` for team-a. |
| `manifests/30-sandboxes.yaml` | Two Sandboxes with distinct identities. |
| `manifests/40-cilium-team-b-allow-github.yaml` | Phase 2: allow `github.com` for team-b. |
| `manifests/router/` | Optional Go sandbox-router overlay, TokenReview binding, and GKE Gateway (used by the ingress script). |
| `manifests/observability/` | Optional GMP `ClusterPodMonitoring` (scrape Hubble) + `ClusterRules` (alert). |

## Manual verification

```bash
# team-a: succeeds
kubectl exec -n sandbox-demo sandbox-team-a -- \
  sh -c 'git clone --depth 1 https://github.com/rtyley/small-test-repo /tmp/r && echo OK'

# team-b: fails (DNS resolves, but 443 to github is dropped)
kubectl exec -n sandbox-demo sandbox-team-b -- \
  sh -c 'timeout 30 git clone --depth 1 https://github.com/rtyley/small-test-repo /tmp/r; echo exit=$?'

# allowlist team-b, then it succeeds
kubectl apply -f manifests/40-cilium-team-b-allow-github.yaml
```

See drops with Hubble:

```bash
cilium hubble enable
hubble observe -n sandbox-demo --from-label demo.identity=team-b --verdict DROPPED
```

## Optional: gateway routing (full ingress + egress path)

The core demo proves egress via `kubectl exec`. To also exercise agent-sandbox's
**ingress "gateway routing"** — an external client → **Gateway** → **sandbox-router**
→ **sandbox** `/execute` → `git clone` — run the add-on. It builds the exec-server
image with **Cloud Build** (no local docker needed), enables the GKE Gateway API,
swaps the sandboxes to an HTTP exec-server image (same identities/policies), and
deploys the router + Gateway. (This script uses GKE's built-in Gateway API
controller; on other clusters, you would use Istio or another Gateway API
implementation — see the comments in `manifests/router/gateway.yaml`.) Another
gateway class also needs a NetworkPolicy change. The overlay admits only the
Google front end ranges on the router's proxy port, so change that rule's `from`
in `manifests/router/kustomization.yaml` to the gateway's Pods or proxy subnet.

The router is the Go
[`sandbox-router`](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/sandbox-router/README.md).
The script applies the `manifests/router/` overlay on top of
[`sandbox-router/deploy/`](https://github.com/kubernetes-sigs/agent-sandbox/tree/main/sandbox-router/deploy),
so the router and the Gateway run in the `agent-sandbox-system` namespace. The
script uses the router image from the same release as the installed controller.
Set `ROUTER_IMAGE` to use another image.

The manifests come from your checkout and the image comes from the installed
release. Run the add-on from a checkout that has the
`manifests/router/kustomization.yaml` file. The `v1.0.13` tag and earlier tags
do not have it. They have an earlier version of the add-on, which builds the
Python router.

The overlay requires a router image with target authorization: a build that
includes this change, or a release after `v1.0.14`. The `v1.0.13` and earlier
router images accept `--authz-mode=tokenreview` but not
`--authz-tokenreview-authorize-target`, so the overlay's explicit
`--authz-tokenreview-authorize-target=true` makes those router Pods fail to
start instead of running authenticate-only. The script prints the last lines of
their logs. Set `ROUTER_IMAGE` to a compatible image, or check out the tag of
the installed release when that tag has the `kustomization.yaml` file.

Run the add-on on a cluster that has no other sandbox-router. The router's
namespace and cluster-scoped RBAC are shared, so the script stops when it finds a
sandbox-router that this demo did not install. The overlay labels everything it
installs with `app.kubernetes.io/part-of: demo-cilium-egress`, and
`teardown.sh` deletes only router and Gateway objects that carry the label.
After the new router is running and the new Gateway has an address,
`optional-gateway-routing.sh` deletes the
Python router, its `sandbox-router-auth` Secret, and its Gateway that an earlier
version of this add-on left in `sandbox-demo`.

> ⚠️ **DEMO ONLY — do not run on a long-lived or shared cluster.** This add-on
> fronts the sandbox-router with a **public** external L7 Gateway, so the sandbox
> `/execute` endpoint is reachable from the internet. The router runs with
> `--authz-mode=tokenreview` and `--authz-tokenreview-require-token=true`, so it
> rejects every sandbox request that has no valid Bearer token with `401`. Only
> `/healthz` answers without a token. It accepts
> only tokens that the Kubernetes API server validates for the `sandbox-router`
> audience. `test-ingress.sh` mints a short-lived token for the
> `sandbox-router-client` ServiceAccount and sends it. The script also sends a
> token for another audience and expects `401`.
>
> TokenReview establishes who the caller is. Target authorization, which is on
> by default in `tokenreview` mode, then issues a `SubjectAccessReview` for
> `get` on the Sandbox named by `X-Sandbox-ID` in `X-Sandbox-Namespace`. The
> `sandbox-router-client` Role grants that permission only on
> `sandbox-team-a` and `sandbox-team-b`; a token for any other Sandbox gets
> `403`. The router resolves the authorized Sandbox to its Pod IP from the
> informer cache and rejects `X-Sandbox-Pod-IP`, so a caller cannot redirect
> the upstream to another Pod. It does not restrict the port: the caller still
> chooses it with `X-Sandbox-Port`, and the NetworkPolicy permits any TCP port
> on the authorized Sandbox Pod. The router's own egress to port 53, TCP
> 443/6443, and 4317 serves its API access and telemetry, separate from the
> Sandbox traffic.
>
> The Gateway listener is plain HTTP, so the token crosses the internet
> unencrypted. Use a throwaway demo cluster and tear it down when finished
> (`./scripts/teardown.sh --all`). For real use, also terminate TLS and restrict
> the Gateway to an internal/allowlisted front end.

```bash
./scripts/optional-gateway-routing.sh   # build the exec-server image, enable Gateway API, deploy router+Gateway
./scripts/test-ingress.sh               # drive git clone THROUGH the gateway; asserts auth + allow/deny/allowlist
```

To call the router yourself, mint a token and send it as a Bearer token.

```bash
TOKEN="$(kubectl -n sandbox-demo create token sandbox-router-client --audience=sandbox-router --duration=10m)"
GW="$(kubectl -n agent-sandbox-system get gateway external-http-gateway -o jsonpath='{.status.addresses[0].value}')"
curl -s -X POST "http://$GW/execute" \
  -H "Authorization: Bearer $TOKEN" \
  -H "X-Sandbox-ID: sandbox-team-a" -H "X-Sandbox-Namespace: sandbox-demo" \
  -H 'Content-Type: application/json' -d '{"command":"echo hello"}'
```

```mermaid
flowchart LR
  C["curl<br/>POST /execute<br/>X-Sandbox-ID: team-a|b"] --> GWY["GKE Gateway<br/>(gke-l7 external LB)"]
  GWY --> RT["sandbox-router<br/>(HTTP proxy)"]
  RT -->|":8888 /execute"| SBX["sandbox pod<br/>(exec-server + git)"]
  SBX --> EVAL{"Cilium egress<br/>policy for identity"}
  EVAL ==>|team-a allowed| GH["github.com"]
  EVAL -.->|team-b denied| GH
  classDef ok stroke:#2e7d32,stroke-width:2px,fill:#e8f5e9;
  class SBX ok;
```

The same per-identity Cilium policy still decides the outcome — now the request
arrives through the gateway instead of `kubectl exec`. Ingress to the sandbox is
unaffected because the policies are egress-only (Cilium default-deny is
per-direction). The router has its own Kubernetes `NetworkPolicy`, which Cilium
also enforces. The overlay limits the router's proxy port to the Google front end
ranges that the GKE Gateway sends traffic from (`35.191.0.0/16` and
`130.211.0.0/22`), so Pods on the Pod network cannot call the router's proxy
port directly. The rule does not stop the nodes themselves or Pods that use
`hostNetwork`.

## Optional: observability — catching egress violations

As the cluster admin you want to know when a sandbox tries something it isn't
allowed to. A denied egress is **not** silent inside Cilium — it's a Hubble
policy-verdict / drop event. This add-on enables **Hubble metrics** and scrapes
them into **Google Managed Prometheus** (Cloud Monitoring), so violations are
queryable and alertable.

```bash
./scripts/05-observability.sh   # enable Managed Prometheus + Hubble metrics, install scrape + alert rule
```

```mermaid
flowchart LR
  SBX["sandbox pod<br/>(denied egress)"] --> CIL["Cilium / Hubble<br/>policy verdict: DROPPED"]
  CIL -->|":9965 /metrics"| CPM["GMP ClusterPodMonitoring<br/>(scrape)"]
  CPM --> GMP["Managed Prometheus<br/>(Cloud Monitoring)"]
  GMP --> DASH["dashboards / PromQL"]
  GMP --> ALERT["ClusterRules alert<br/>SandboxEgressPolicyDenied"]
```

**The signal.** Each Cilium agent exports flow metrics on port `9965`. The two
that matter, with the labels this example configures (`sourceContext=pod`,
`destinationContext=dns`):

```text
hubble_policy_verdicts_total{action="dropped", direction="egress",
    source="sandbox-demo/sandbox-team-b", destination="github.com"}
hubble_drop_total{reason="POLICY_DENIED",
    source="sandbox-demo/sandbox-team-b", destination="github.com"}
```

So a violation tells you **who** (`source` = namespace/sandbox = identity) and
**what** (`destination` = the FQDN), e.g. *sandbox-team-b → github.com, denied*.

**Query it** (PromQL, for a dashboard or alert):

```promql
sum by (source, destination) (
  rate(hubble_policy_verdicts_total{action="dropped", direction="egress"}[5m])
)
```

**See it in the Google Cloud Console (Metrics Explorer):**

1. Open **Monitoring → Metrics explorer**:
   `https://console.cloud.google.com/monitoring/metrics-explorer?project=<PROJECT>`
2. Click the **PromQL** tab (toggles the visual builder to a code editor).
3. Paste a query and **Run**, with the time range set to **Last 1 hour**:
   ```promql
   hubble_policy_verdicts_total{action="dropped", direction="egress"}
   ```
   You'll see a series labeled `source="sandbox-demo/sandbox-team-b"`,
   `destination="github.com"` — that's the denial (a counter that steps up on each
   blocked attempt). For a rate line, query the recording rule
   `sandbox:egress_policy_denied:rate5m` instead.
4. Prefer the visual builder? Click **Select a metric** and search for
   `hubble_policy_verdicts_total` (full type
   `prometheus.googleapis.com/hubble_policy_verdicts_total/counter`), then filter
   `action=dropped`, `direction=egress` and group by `source`, `destination`.
5. **Save Chart → to a new Dashboard** to keep a standing "egress violations" panel.

These metrics live under **Managed Service for Prometheus** (resource type
*Prometheus Target*); the PromQL tab is the natural way to query them. If a graph
looks empty, widen the time window and generate a fresh denial with the
`kubectl exec ... git clone` from "Manual verification" above.

Against Managed Prometheus directly (scripted) — this endpoint requires an
**Application Default Credentials** token (`gcloud auth application-default login`
first). A plain `gcloud auth print-access-token` is rejected here
(`ACCESS_TOKEN_TYPE_UNSUPPORTED`), so ADC is intentional:

```bash
curl -s -H "Authorization: Bearer $(gcloud auth application-default print-access-token)" \
  "https://monitoring.googleapis.com/v1/projects/<PROJECT>/location/global/prometheus/api/v1/query" \
  --data-urlencode 'query=hubble_policy_verdicts_total{action="dropped",direction="egress"}'
```

`manifests/observability/clusterrules.yaml` adds a recording rule
(`sandbox:egress_policy_denied:rate5m`) and an alert (`SandboxEgressPolicyDenied`)
evaluated by GMP's managed rule-evaluator. Delivering that alert to a channel
additionally needs an Alertmanager target (managed Alertmanager via
`OperatorConfig`, or your own) — see the GMP rule-evaluation docs.

**Per-event forensics** (which identity, which domain, when): use Hubble flow
logs rather than metrics —

```bash
cilium hubble enable        # already enabled by 05-observability.sh
hubble observe -n sandbox-demo --verdict DROPPED   # add --follow for live
```

…and ship those to Cloud Logging (fluent-bit) or run Hubble UI for a visual map.

> **Gotchas (handled by the script):**
> - GMP collectors that started **before** Cilium can be stuck with "no route to
>   host" to the API server — the script restarts the `gmp-system/collector`
>   daemonset so they pick up Cilium networking.
> - This uses **Cilium Hubble**, not GKE Dataplane-V2 network-policy logging
>   (we run self-managed Cilium). GMP scrapes regardless of CNI; the metrics just
>   come from Hubble.

## Teardown

```bash
./scripts/teardown.sh        # remove demo resources, keep cluster
./scripts/teardown.sh --all  # also delete the GKE cluster
```

## Notes / gotchas

- `toFQDNs` depends on the DNS proxy: `10-cilium-allow-dns.yaml` must be applied
  or even the allowed clone fails (DNS can't resolve through Cilium).
- HTTPS `git clone` uses `github.com:443`; `codeload.github.com` is allowed
  defensively. If a clone unexpectedly fails, widen to `*.github.com` and check
  Hubble.
- Image pulls happen on the node, not under the pod's egress policy, so
  `alpine/git` pulls fine even under default-deny.
- The cluster is **GKE Standard without Dataplane V2** on purpose; `01-create`
  fails fast if `anetd` is detected.
