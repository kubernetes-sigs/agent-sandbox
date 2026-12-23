# OpenClaw Sandbox (gVisor + Template/Claim)

Runs [OpenClaw](https://github.com/openclaw/openclaw) inside the Agent Sandbox using the
`SandboxTemplate` + `SandboxWarmPool` + `SandboxClaim` pattern, under gVisor, with a
persistent workspace PVC. Ships access flows for both kind (NodePort) and GKE (LoadBalancer + IAP tunnel).

To run the same gateway in its own VM on Azure Kubernetes Service (AKS) instead,
see the [Kata Containers on AKS variant](#kata-containers-on-aks-variant).

## What you get

- `SandboxTemplate` with `runtimeClassName: gvisor`, an init container that seeds
  config from a ConfigMap, and a 2Gi PVC mounted at `/workspace/.openclaw`.
- **Security-hardened context** running as non-root user `1000:1000` with all linux capabilities dropped (`capabilities.drop: ["ALL"]`) and `allowPrivilegeEscalation: false`.
- `SandboxWarmPool` with one pre-warmed replica so claims resolve quickly.
- `SandboxClaim` that adopts a sandbox from the pool.
- Two Service variants — pick one for your environment:
  - `kind-service.yaml` — `NodePort` on `30789`, paired with the kind port mapping below.
  - `gke-service.yaml` — `LoadBalancer`, GKE provisions an external IP.
- `run-test-kind.sh` that applies everything, verifies the gateway via NodePort,
  checks that it rejects the warm-pool spare's token, and asserts the PVC survives a pod restart.

## Prerequisites

1. **Kind cluster with gVisor and NodePort mapping.** You need a KIND cluster configured with both gVisor containerd patches/mounts and the `extraPortMappings` for port `30789`.

   A complete, pre-configured [kind-config.yaml](kind-config.yaml) is provided in this directory. You can launch your cluster directly with:
   ```bash
   kind create cluster --name agent-sandbox --config kind-config.yaml
   ```

2. **gVisor available in the cluster.** A `RuntimeClass` named `gvisor` must
   exist and `runsc` must be installed on the node image. Register the `RuntimeClass` with:
   ```bash
   kubectl apply -f - <<EOF
   apiVersion: node.k8s.io/v1
   kind: RuntimeClass
   metadata:
     name: gvisor
   handler: runsc
   EOF
   ```
   See the [gVisor Kubernetes quickstart](https://gvisor.dev/docs/user_guide/quick_start/kubernetes/) for node installation details.

3. **`agent-sandbox` controllers installed**, including the extensions CRDs
   (`SandboxTemplate`, `SandboxWarmPool`, `SandboxClaim`).

4. **Hardened security policy compliant.** This template runs as non-root
   and drops all capabilities, making it compatible with the hardened policy in
   [`examples/policy/vap/secure-sandbox-policy.yaml`](../policy/vap/secure-sandbox-policy.yaml).

## Usage

For kind, the easiest path is the end-to-end test script:

```bash
./run-test-kind.sh
```

It pulls the image, loads it into kind, applies the manifests, waits for the
claim's pod to become ready, checks the gateway via `http://127.0.0.1:30789`,
checks gateway token isolation, and runs the PVC persistence test. If your CNI
enforces NetworkPolicy on NodePort traffic, allow ingress from the test host to
the claimed Pod on TCP port 18789 for the duration of the test.

### Apply manually

```bash
kubectl apply -f openclaw-config.yaml
kubectl apply -f openclaw-template.yaml
kubectl apply -f openclaw-warmpool.yaml
kubectl apply -f openclaw-claim.yaml
kubectl apply -f kind-service.yaml          # or gke-service.yaml on GKE
```

> **Note on `openclaw-config.yaml`** — the `allowedOrigins` list is pinned to
> the access ports used below (`30789` for kind NodePort, `18789` for the GKE
> IAP tunnel's local port). If you change either port, update `allowedOrigins`
> to match — under `--bind=lan` OpenClaw refuses to start with an unknown
> origin. For quick local-dev testing where you don't want to maintain the
> list, swap `allowedOrigins` for `"dangerouslyAllowHostHeaderOriginFallback": true`
> as a local-only escape hatch (not for anything exposed beyond your laptop).

## Accessing the UI

### On kind

The gateway is reachable directly at `http://127.0.0.1:30789` (assuming the
`extraPortMappings` from the kind config above). `localhost` satisfies the
browser's secure-context requirement, so the token form will accept input.

### On GKE

GKE needs three things: a sandbox-enabled node pool, the `LoadBalancer` Service,
and an IAP tunnel to satisfy OpenClaw's secure-context requirement. The
LoadBalancer's public IP loads the UI but the token form rejects input over
plain HTTP — IAP gives you a `localhost:PORT` that bypasses both the
secure-context gate and gVisor's port-forward incompatibility.

**1. Create a sandbox-enabled node pool** (one-time per cluster). Pods using
`runtimeClassName: gvisor` will only schedule onto nodes in a sandbox-enabled
pool — if none exist, they'll stay `Pending` indefinitely.

```bash
gcloud container node-pools create sandbox-pool \
  --cluster=CLUSTER_NAME \
  --location=CLUSTER_LOCATION \
  --sandbox type=gvisor \
  --machine-type=e2-standard-4 \
  --image-type=cos_containerd
```

See the [GKE Sandbox docs](https://cloud.google.com/kubernetes-engine/docs/how-to/sandbox-pods)
for caveats (no GPUs, Standard mode only, etc.).

**2. Apply `gke-service.yaml`** instead of `kind-service.yaml`. Wait for the
external IP to provision (only needed for visibility — the IAP tunnel uses the
NodePort under the hood):

```bash
kubectl get svc openclaw-gateway -w
```

**3. Open an IAP TCP tunnel** to one of the cluster nodes. IAP routes from your
laptop's `localhost:18789` straight to the node's NodePort — bypassing
`kubectl port-forward` (which doesn't work under gVisor) and putting the
browser in a secure context.

```bash
# Find the NodePort GKE allocated and pick any node
NODE_PORT="$(kubectl get svc openclaw-gateway -o jsonpath='{.spec.ports[0].nodePort}')"
NODE="$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')"

# One-time firewall rule so IAP can reach the NodePort
gcloud compute firewall-rules create allow-iap-openclaw \
  --direction=INGRESS \
  --source-ranges=35.235.240.0/20 \
  --allow="tcp:${NODE_PORT}" \
  --network=default
# If you ever change the NodePort (e.g., drop the pin in gke-service.yaml so GKE auto-allocates), update the rule to match the new port:
#   gcloud compute firewall-rules update allow-iap-openclaw --allow="tcp:${NODE_PORT}"
# Re-running the create above with a different port fails because the rule
# name already exists.

# Open the tunnel (leave running)
gcloud compute start-iap-tunnel "$NODE" "$NODE_PORT" \
  --local-host-port=localhost:18789 \
  --zone=CLUSTER_ZONE
```

Then browse to `http://localhost:18789`. Common failure modes:

- `PERMISSION_DENIED` on `start-iap-tunnel` → add the IAP tunnel IAM role:
  `gcloud projects add-iam-policy-binding PROJECT_ID --member=user:YOU@example.com --role=roles/iap.tunnelResourceAccessor`
- Connection times out → wrong NodePort or firewall rule didn't apply; re-run the lookup
- `502 Bad Gateway` → no ready endpoint behind the Service; check `kubectl get endpoints openclaw-gateway`

## Retrieve the gateway token

On first startup, each OpenClaw gateway generates a random token and saves it
in its Pod's writable config. Once the gateway is ready, retrieve the token
from the Pod belonging to your claim:

```bash
SANDBOX_NAME=$(kubectl get sandboxclaim openclaw-sandbox-claim -o jsonpath='{.status.sandbox.name}')
POD="$SANDBOX_NAME"
kubectl exec "$POD" -c openclaw -- node -p 'require(process.env.OPENCLAW_CONFIG_PATH).gateway.auth.token'
```

Copy the printed value into the UI's token form. If the controller replaces the
Pod, retrieve its new token. The workspace and browser pairing stay on the PVC.

Existing claims and warm-pool spares keep their original Pod spec. When upgrading
from the shared-token template, back up any workspace data, then recreate the
claim, warm pool, and template using the updated manifests. Deleting the claim
in this example also deletes its PVC.

## Browser pairing / device authorization

OpenClaw uses a zero-trust device authorization policy. Even with a valid token,
the first connection from a new browser tab shows a **"pairing required"**
message. To approve without copy-pasting IDs:

```bash
# 1. Get the active pod name
SANDBOX_NAME=$(kubectl get sandboxclaim openclaw-sandbox-claim -o jsonpath='{.status.sandbox.name}')
POD_NAME="$SANDBOX_NAME"

# 2. Find the pending request ID and approve it
REQUEST_ID=$(kubectl exec $POD_NAME -- node dist/index.js devices list | grep -oE '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}' | head -n 1)

if [ -n "$REQUEST_ID" ]; then
  echo "Found pending pairing request: $REQUEST_ID"
  kubectl exec $POD_NAME -- node dist/index.js devices approve $REQUEST_ID
  echo "Successfully paired! Refresh your browser tab to access the dashboard."
else
  echo "No pending pairing requests found. Make sure you have accessed the browser page first!"
fi
```

The pairing is stored under `/workspace/.openclaw`, which is on the PVC — so it
survives pod restarts. You only do this once per browser.

## Provider API keys

After pairing, the dashboard loads but chat will fail until OpenClaw has a
provider API key (Anthropic, OpenAI, Gemini, etc.). Inject it as a Kubernetes
Secret and mount it into the container as an environment variable.

### Before first deployment (recommended)

Set the API key up before running the initial apply from the Usage section.

1. Create the Secret (Anthropic shown; use whichever provider you want):

```bash
kubectl create secret generic openclaw-provider-keys \
  --from-literal=ANTHROPIC_API_KEY="sk-ant-..."
```

2. Uncomment the `ANTHROPIC_API_KEY` env block in `openclaw-template.yaml`
   (placeholder is already there next to the existing env vars). For other
   providers, swap the var name (`OPENAI_API_KEY`, `GEMINI_API_KEY`, etc.) —
   the secret key name and env name should match.

3. Continue with the standard apply flow from the Usage section.

### Adding a key to an existing deployment (destructive)

**This deletes the PVC, so device pairing state and any workspace files are
lost.** You'll need to re-pair your browser afterwards.

The `SandboxClaim` controller snapshots the template's pod spec into the
`Sandbox` at adoption time and never re-syncs. Updating the template and
deleting the pod won't help — the Sandbox controller respawns from the
unchanged snapshot. Recreating just the claim isn't enough either: the new
claim can adopt a stale warm-pool spare built from the pre-update template.
You need to tear down claim + warmpool + template together, then redeploy.

1. Create or update the Secret with your API key:

```bash
kubectl create secret generic openclaw-provider-keys \
  --from-literal=ANTHROPIC_API_KEY="sk-ant-..." \
  --dry-run=client -o yaml | kubectl apply -f -
```

2. Uncomment the API key env block in `openclaw-template.yaml`.

3. Tear down claim, warmpool, and template (in that order):

```bash
kubectl delete -f openclaw-claim.yaml
kubectl delete -f openclaw-warmpool.yaml
kubectl delete -f openclaw-template.yaml
```

4. Redeploy with the updated template:

```bash
kubectl apply -f openclaw-template.yaml
kubectl apply -f openclaw-warmpool.yaml
kubectl apply -f openclaw-claim.yaml
```

5. Once the gateway is ready, [retrieve the new token](#retrieve-the-gateway-token)
   and [pair your browser](#browser-pairing--device-authorization) again.

To inject multiple provider keys at once, use `envFrom` instead:

```yaml
envFrom:
  - secretRef:
      name: openclaw-provider-keys
```

See [OpenClaw provider docs](https://docs.openclaw.ai/providers) for
the env-var name per provider.

## Persistence model

PVCs are named `<vctName>-<sandboxName>` and owned by the `Sandbox` CR. So:

- **Delete the pod** → controller respawns the pod, reattaches the same PVC →
  workspace data persists. The `run-test-kind.sh` persistence test exercises
  exactly this path.
- **Delete the `Sandbox`** (or the `SandboxClaim` with `shutdownPolicy: Delete`)
  → PVC is garbage-collected, data is gone.

Do not put `volumeClaimTemplates` on the `SandboxClaim`. This template leaves `volumeClaimTemplatesPolicy` at its default (`Disallowed`), so a claim carrying its own VCTs is rejected outright; even on templates that allow them, such a claim bypasses the pre-warmed pool and cold-starts a fresh sandbox, defeating the purpose of the warm pool.

## Kata Containers on AKS variant

`openclaw-sandbox-kata-aks.yaml` runs the same OpenClaw gateway Pod under
[Kata Containers](https://github.com/kata-containers/kata-containers) on AKS,
through the AKS [Pod Sandboxing](https://learn.microsoft.com/azure/aks/use-pod-sandboxing)
feature. The Pod runs in its own lightweight VM with a dedicated guest kernel.
If model-generated code escapes the container, it reaches the Pod VM and not
the node kernel.

The variant differs from the gVisor manifests in these ways:

- It sets `runtimeClassName: kata-vm-isolation`.
- It is a single `Sandbox`, so it needs only the core controller and no
  extensions.
- It sets resource requests and limits, because AKS sizes the Pod VM from them.
- Its init container generates the gateway token. In the gVisor manifests, the
  gateway generates its own token on first startup.
- `kubectl port-forward` works, so it needs no Service.
- It pins a newer OpenClaw release than the gVisor template. Compare the
  `image:` lines of the two manifests before you attribute a difference in
  behavior to the runtime.

It uses the same `openclaw-config.yaml` ConfigMap.

### Kata prerequisites

1. An AKS cluster with a Pod Sandboxing (Kata) node pool and the
   `kata-vm-isolation` RuntimeClass. The [kata-aks-sandbox example](../kata-aks-sandbox)
   provides a `setup.sh` that creates one. See also the
   [AKS Pod Sandboxing documentation](https://learn.microsoft.com/azure/aks/use-pod-sandboxing).
2. The Agent Sandbox controller installed on the cluster
   ([Installation Guide](../../README.md#installation)).
3. A default StorageClass for the workspace `PersistentVolumeClaim`. AKS
   provides one.

### Deploy the Kata Sandbox

```bash
kubectl apply -f openclaw-config.yaml
kubectl apply -f openclaw-sandbox-kata-aks.yaml
```

Wait for the Sandbox to become ready:

```bash
kubectl wait --for=condition=Ready sandbox/openclaw-kata-aks-sandbox --timeout=5m
kubectl get pod openclaw-kata-aks-sandbox
```

No readiness probe gates the gateway. It starts listening a few seconds after
the Pod is Running.

### Reach the Control UI on AKS

```bash
kubectl port-forward openclaw-kata-aks-sandbox 18789:18789
```

The init container generates a random gateway token when the Pod starts, so the
manifest holds no token. Retrieve it from the Pod:

```bash
TOKEN="$(kubectl exec openclaw-kata-aks-sandbox -c openclaw -- \
  node -p 'require(process.env.OPENCLAW_CONFIG_PATH).gateway.auth.token')"
echo "http://localhost:18789/#token=${TOKEN}"
```

Open the printed URL. The gateway rejects a load without the token fragment. If
the controller replaces the Pod, the new Pod generates a new token, so retrieve
it again.

### Add a provider API key to the Kata Sandbox

The gateway starts with `--allow-unconfigured`, so it runs without a model
provider. To let the agent answer, create the Secret. If the gVisor walkthrough
already created `openclaw-provider-keys` with an `ANTHROPIC_API_KEY` entry in
this namespace, skip this command and reuse that Secret.

```bash
kubectl create secret generic openclaw-provider-keys \
  --from-literal=ANTHROPIC_API_KEY="sk-ant-..."
```

Then uncomment the `ANTHROPIC_API_KEY` block in `openclaw-sandbox-kata-aks.yaml`
and re-apply it. A change to the Pod spec in the template does not affect the
running Pod, so delete the Pod and wait for the controller to create its replacement:

```bash
kubectl apply -f openclaw-sandbox-kata-aks.yaml
kubectl delete pod openclaw-kata-aks-sandbox
kubectl wait --for=condition=Ready sandbox/openclaw-kata-aks-sandbox --timeout=5m
```

The replacement Pod generates a new gateway token, and a port-forward to the
old Pod ends with it. Restart the port-forward and retrieve the token again
before you open the UI. Run an agent turn from inside the sandbox:

```bash
kubectl exec openclaw-kata-aks-sandbox -- \
  openclaw agent --local --session-id demo -m "Say hi in three words"
```

A turn that runs inside the sandbox stays on the gateway's loopback interface,
so it skips the device-pairing flow that a remote client needs.

### Verify the Kata isolation

```bash
# Kernel inside the sandbox (the guest kernel of the Kata Pod VM)
kubectl exec openclaw-kata-aks-sandbox -- uname -r

# Kernel on the node hosting the sandbox
SANDBOX_NODE="$(kubectl get pod openclaw-kata-aks-sandbox -o jsonpath='{.spec.nodeName}')"
kubectl get node "${SANDBOX_NODE}" -o jsonpath='{.status.nodeInfo.kernelVersion}'
```

The two versions differ, which shows that the agent runtime runs in its own VM
and does not share the host kernel.

### Pod VM sizing

AKS sizes the Pod VM from the container's resource limits. The Node.js gateway
needs considerably more memory than the default Pod VM size, and an embedded
agent turn (`--local`) needs more still. With too little guest memory, the
kernel in the VM OOM-kills the gateway. The manifest requests 2Gi and limits
memory to 4Gi, which leaves room for both. See the AKS
[Pod Sandboxing resource management notes](https://learn.microsoft.com/azure/aks/considerations-pod-sandboxing#resource-management)
for how Pod VM sizing and RuntimeClass overhead interact.

### Clean up the Kata Sandbox

The gVisor manifests use the same `openclaw-config` ConfigMap and the same
`openclaw-provider-keys` Secret. If the gVisor `SandboxTemplate`,
`SandboxWarmPool`, or a `SandboxClaim` still exists in the same namespace,
run only the first command. A replacement Pod cannot start without the
ConfigMap, or without the Secret when the template reads it.

```bash
kubectl delete -f openclaw-sandbox-kata-aks.yaml
kubectl delete -f openclaw-config.yaml
kubectl delete secret openclaw-provider-keys --ignore-not-found
```

The Sandbox owns the workspace `PersistentVolumeClaim`, so deleting the Sandbox
also deletes the PVC and the agent's state.

## Known limitations

- **`kubectl port-forward` does not work under gVisor.** The application binds
  inside gVisor's user-space netstack; `kubectl port-forward` enters the host
  kernel's view of the pod's network namespace and finds nothing listening.
  Use a Service path (NodePort on kind, IAP tunnel on GKE) instead.
- **Exposure is environment-specific.** `kind-service.yaml` only works locally
  with the kind port mapping; `gke-service.yaml` provisions a public IP on GKE.