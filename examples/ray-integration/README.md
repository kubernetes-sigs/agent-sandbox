# Agentic Reinforcement Learning with Ray and Agent Sandbox

Demonstrate how to integrate the Ray framework with agent-sandbox to securely execute AI-generated code during Agentic Reinforcement Learning (RL) training.

## The Architecture: Proxy Execution

In Agentic RL, AI models generate and execute code during their training phase. Running this untrusted code directly on a Ray worker node introduces severe security risks to the distributed cluster.

To mitigate this, we use a Proxy Execution Model:

1. **The Trusted Actor:** The Ray rollout actor remains a standard Python process within the trusted Ray cluster.
2. **The Proxy Call:** When the actor needs to execute generated code, it uses the Agent Sandbox Python SDK to proxy the command execution to an isolated sandbox.
3. **The Secure Sandbox:** The code executes securely inside a gVisor-isolated container in GKE Autopilot (or Standard), physically separated from Ray's control plane (Redis, gRPC, Object Store).
4. **Low Latency Provisioning:** The SDK claims pre-warmed pods via a SandboxWarmPool, bypassing cold-start container provisioning.


## Deployment Playbook (GKE Autopilot)

### 1: Prepare and Push the Sandbox Image

GKE cluster requires images to be hosted in a reachable container registry. We use Google Artifact Registry (GAR) as an example.

Run the commands in this guide from the repository root. Replace
`your-project-id` with your GCP project ID.

```bash
export IMAGE_URL="us-central1-docker.pkg.dev/your-project-id/agent-sandbox-repo/python-runtime-sandbox:latest"
docker build -t "${IMAGE_URL}" examples/python-runtime-sandbox
docker push "${IMAGE_URL}"
```

### 2: Deploy Infrastructure and Router

Install the controller and extensions from an
[Agent Sandbox release](https://github.com/kubernetes-sigs/agent-sandbox/releases).
Run this example in a dedicated cluster and use the Go router image from the
same release.

```bash
export VERSION=v1.0.13
kubectl apply -f "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${VERSION}/sandbox-with-extensions.yaml"

export ROUTER_IMAGE="registry.k8s.io/agent-sandbox/sandbox-router-go:${VERSION}"
kubectl kustomize examples/ray-integration/router/ \
    | sed "s|registry.k8s.io/agent-sandbox/sandbox-router-go:latest|${ROUTER_IMAGE}|" \
    | kubectl apply -f -
kubectl rollout status deployment/sandbox-router -n agent-sandbox-system --timeout=120s
```

The Python SDK opens a local tunnel to `sandbox-router-svc` in the
`agent-sandbox-system` namespace. The Ray overlay replaces the base NetworkPolicy
rule for the router's proxy port with one that allows the Ray Gateway's Envoy
Pods. The router uses `--authz-mode=allow-all`. Callers with router port-forward
access and callers with a JWT accepted by the Gateway can reach sandboxes in any
namespace that the router serves. Grant those permissions only to trusted
callers. Use a cluster that enforces NetworkPolicy, restrict who can create
workloads in the Gateway namespace, and keep other policies from granting
unrelated workloads access to the router's proxy port.

### 3: Configure the Sandbox Template and Warm Pool

The [manifest](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/examples/ray-integration/ray-autopilot-setup.yaml) defines the gVisor sandbox and a pool
of five ready Pods. Set its image to the one you pushed.

```bash
sed "s|REPLACE_WITH_YOUR_IMAGE|${IMAGE_URL}|" examples/ray-integration/ray-autopilot-setup.yaml \
    | kubectl apply -n default -f -
kubectl wait -n default --for=jsonpath='{.status.readyReplicas}'=5 sandboxwarmpool/ray-pool --timeout=300s
```

### 4: The Ray Actor Script

Install Ray and the Python SDK in a virtual environment.

```bash
python -m venv .venv
source .venv/bin/activate
pip install ray "k8s-agent-sandbox==${VERSION#v}"
```

The script `rl_poc_local.py` (provided in this directory) transforms a Ray Rollout Worker into a formal RL Environment.

Instead of running untrusted code locally, it uses the Agent Sandbox SDK to seamlessly tunnel into the GKE cluster and claim a warm pod. Here is the core logic making that possible:

```python
# From rl_poc_local.py
config = SandboxLocalTunnelConnectionConfig(server_port=8888)
self.client = SandboxClient(connection_config=config, cleanup=True)

# Claim a hot sandbox from the warm pool instantly
self.sandbox = self.client.create_sandbox(
    warmpool="ray-pool"
)
```

## Execution

```bash
python examples/ray-integration/rl_poc_local.py
```

You should see something like the following: 

```bash
2026-05-01 20:54:02,832 INFO worker.py:2012 -- Started a local Ray instance.
Spawning Ray RL Environment Worker...

[Episode 1] Agent attempts a destructive action during exploration...
(RLEnvironmentWorker pid=1682391) Initializing RL Environment Worker...
(RLEnvironmentWorker pid=1682391) Environment ready in remote GKE sandbox: sandbox-claim-bb2b0d31
Observation (Exit 1): Traceback (most recent call last):
  File "/app/agent_action.py", line 5, in <module>
Exception: Self-destructing the agent!
Reward: -1.0 | Done: False
Result: Sandbox contained the destruction. Ray worker remains healthy.

[Episode 2] Agent learns and attempts the correct coding action...
Observation (Exit 0): 55
Reward: 1.0 | Done: True
Result: Agent successfully solved the task securely.
```


## Using an authenticated Gateway

To connect through a Gateway, install
[Envoy Gateway v1.9](https://gateway.envoyproxy.io/v1.9/install/install-helm/)
in the `envoy-gateway-system` namespace. The Ray Gateway uses a private
ClusterIP Service, terminates TLS, and validates JWTs before forwarding to
the router.

Provide `tls.crt` and `tls.key` for the hostname the workers will use. Save
your JWT issuer's public key set as `jwks.json`, and replace
`https://issuer.example.com` in `examples/ray-integration/gateway.yaml` with
the issuer URL. The issuer must mint tokens with the `ray-router` audience.

Install `jq` before running these commands. The setup names the immutable
JWKS ConfigMap by its contents so a key-set change also updates the JWT policy.
You can rerun the block after a timeout. The HTTPRoute applies once Envoy
reports `Accepted=True` for the current policy generation.

```bash
(
    set -o pipefail

    kubectl -n agent-sandbox-system create secret tls ray-router-tls \
        --cert=tls.crt --key=tls.key --dry-run=client -o yaml \
        | kubectl apply --server-side -f - &&
    jwks_name="$(
        kubectl -n agent-sandbox-system create configmap ray-router-jwks \
            --from-file=jwks=jwks.json --append-hash --dry-run=client -o json \
            | jq '.immutable = true | .metadata.labels["app.kubernetes.io/instance"] = "ray-router-jwks"' \
            | kubectl apply --server-side -f - -o jsonpath='{.metadata.name}'
    )" &&
    sed "s|name: ray-router-jwks$|name: ${jwks_name}|" examples/ray-integration/gateway.yaml \
        | kubectl apply -f - &&
    bash examples/ray-integration/wait-for-jwt-policy.sh &&
    kubectl apply -f examples/ray-integration/httproute.yaml
)
```

Find the Service that Envoy created for the Ray Gateway.

```bash
kubectl -n agent-sandbox-system wait --for=condition=Programmed gateway/ray-router --timeout=180s
envoy_service="$(kubectl -n envoy-gateway-system get services \
    -l 'gateway.envoyproxy.io/owning-gateway-namespace=agent-sandbox-system,gateway.envoyproxy.io/owning-gateway-name=ray-router' \
    -o jsonpath='{.items[0].metadata.name}')"
kubectl -n envoy-gateway-system get "service/${envoy_service}" -o wide
```

Run Ray workers inside the cluster or on a network that can reach the
Service's ClusterIP. Point a private DNS record for the certificate hostname,
such as `ray-router.example.internal`, to that IP. Workers also need access to
the Kubernetes API for SandboxClaims.

For local testing, run the following port-forward on the same machine as the Ray
workers. Use local DNS or a hosts entry to resolve the certificate hostname to
`127.0.0.1`, and use port `18443` in the router URL.

```bash
kubectl -n envoy-gateway-system port-forward --address 127.0.0.1 "service/${envoy_service}" 18443:443
```

For a multi-node KubeRay cluster, set the router URL and a Secret reference
in the Ray container's `env` list in each worker group Pod template. Include
the head Pod template if it can also schedule actors. Provision the
`ray-router-client` Secret in the Ray Pods' namespace through your secret
manager.

```yaml
env:
- name: RAY_SANDBOX_ROUTER_URL
  value: https://ray-router.example.internal
- name: RAY_SANDBOX_ROUTER_TOKEN
  valueFrom:
    secretKeyRef:
      name: ray-router-client
      key: token
```

If you use a private CA, mount its PEM bundle in each Ray Pod and set
`REQUESTS_CA_BUNDLE` in the same container environment to the mounted path.
Run the driver with `RAY_ADDRESS=auto` from the Ray head Pod to attach to the
existing cluster.

For a local run, set `RAY_SANDBOX_ROUTER_TOKEN` through your secret manager in
the shell that starts Ray. Set `REQUESTS_CA_BUNDLE` there too if you use a
private CA.

```bash
export RAY_SANDBOX_ROUTER_URL="https://ray-router.example.internal:18443"
python examples/ray-integration/rl_poc_prod.py
```

## Clean up

If you deployed the optional Gateway, delete its route, Gateway resources,
and credentials first.

```bash
kubectl delete -f examples/ray-integration/httproute.yaml
kubectl delete -f examples/ray-integration/gateway.yaml
kubectl -n agent-sandbox-system delete secret ray-router-tls
kubectl -n agent-sandbox-system delete configmap -l app.kubernetes.io/instance=ray-router-jwks
```

If you created the remaining resources for this example, delete them as follows.

```bash
kubectl delete -n default -f examples/ray-integration/ray-autopilot-setup.yaml
kubectl delete -k examples/ray-integration/router/
kubectl delete -f "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${VERSION}/sandbox-with-extensions.yaml"
```
