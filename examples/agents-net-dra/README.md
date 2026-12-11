# Isolated Sandbox Egress with `dra.agents.net`

This example isolates `agent-sandbox` Pods and sends all outbound TCP, UDP, and DNS traffic through a mandatory mTLS Policy Enforcement Point (PEP) using [`aojea/agents.net`](https://github.com/aojea/agents.net). It works with `Sandbox`, `SandboxTemplate`, `SandboxWarmPool`, and `SandboxClaim` without sidecars, extra Pod capabilities, `HTTP_PROXY` variables, or changes to `agent-sandbox`.

See [`agents.net/docs/architecture.md`](https://github.com/aojea/agents.net/blob/main/docs/architecture.md) for the broader design.

## How it works

`Sandbox` and `SandboxTemplate` expose a standard `PodSpec` at `spec.podTemplate.spec`. A workload attaches `dra.agents.net` by referencing a `ResourceClaimTemplate` in `podTemplate.spec.resourceClaims`.

```text
Sandbox Pod in agents-net-demo (SA=coding-agent, restricted PSS, read-only rootfs, no sidecar, tun0)
   |  tun0 packets (literal IPs & direct DNS blocked locally)
   v
kube-netstack (uid 65534, 0 caps, userspace TCP/IP + Virtual DNS)
   |  AF_UNIX socketpair
   v
kube-net-driver (DRA + NRI DaemonSet, node mTLS + attested identity headers)
   |  mTLS HTTP/2 CONNECT / connect-udp / DoH (client SAN pinned)
   v
Policy Enforcement Point in agents-net-pep (kube-pep, Envoy, Istio, kgateway, ...)
```

On each node, the `kube-net-driver` DaemonSet splits packet parsing from node credentials across two containers. During NRI `RunPodSandbox`, `kube-net-driver` creates `tun0` inside the Pod network namespace, hands the `/dev/net/tun` file descriptor to `kube-netstack` over `AF_UNIX`, and closes its own copy. `kube-netstack` runs as UID `65534` with zero capabilities, a read-only root filesystem, an `AF_UNIX`-only seccomp filter, and no mTLS keys or Kubernetes service account token. It runs the userspace TCP/IP stack and Virtual DNS for the Pod. `kube-net-driver` holds the node mTLS credentials, adds node-attested identity headers (`Agents-Net-Principal`, `Agents-Net-Generation`, `Agents-Net-Attributes`), and opens mTLS HTTP/2 `CONNECT` and RFC 9298 `connect-udp` tunnels to the PEP.

During NRI `CreateContainer`, `kube-net-driver` replaces `/etc/resolv.conf` with `nameserver 198.19.255.253`. In the default `Synthetic` DNS mode, `kube-netstack` maps hostnames locally to `198.18.0.0/15` for IPv4 and `100::/64` for IPv6. With `allowLiteralIPs: false` (the default), both unmapped synthetic IPs and raw literal IPs (such as ClusterIPs or `169.254.169.254`) fail closed locally before reaching the PEP. You can also set `dns.mode: DoH` in the `DeviceClass` to forward RFC 8484 DNS-over-HTTPS queries to the PEP. Because traffic enters `tun0` as regular IP packets, unmodified apps that ignore `HTTP_PROXY` work over TCP and UDP.

`kube-controller-manager` creates one Pod-owned `ResourceClaim` per Pod. Suspending or deleting a `Sandbox` deletes the Pod, garbage-collects its `ResourceClaim`, and frees the node slot. Resuming creates a new Pod and a fresh claim. Each `SandboxWarmPool` replica gets its own `ResourceClaim` and keeps it after a `SandboxClaim` adopts the Pod.

## Security model and defense-in-depth

### Three-namespace separation and `restricted` Pod Security

This example splits components across separate namespaces, all enforcing `pod-security.kubernetes.io/enforce: restricted`:

- `agents-net-pep`: admin-owned namespace holding `kube-pep`, its TLS key (`Secret/pep-tls`), and its allowlist (`ConfigMap/pep-policy`). Tenant users in `agents-net-demo` cannot edit the PEP or its allowlist.
- `agents-net-demo`: tenant workload namespace holding `ServiceAccount/coding-agent`, the public CA bundle (`ConfigMap/demo-ca`), `ResourceClaimTemplate/agents-net-egress`, Sandboxes, and deny-all `NetworkPolicy` objects.
- `agents-net-target` (deployed by [demo.sh](demo.sh)): upstream `echo` service with a `NetworkPolicy` allowing ingress only from `kube-pep` in `agents-net-pep`.

All Pods (`coding-agent`, `agent-template`, `kube-pep`, and `echo`) run non-root with `seccompProfile: RuntimeDefault`, `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, `capabilities.drop: ["ALL"]`, and `automountServiceAccountToken: false`.

### PEP authentication and immutable Pod identity

Every `kube-net-driver` connection to the PEP requires mTLS (`MTLS`, `SPIFFE`, or KEP-4317 `PodCertificate`). In this example, `kube-pep` pins the driver's mTLS client SAN (`-tls-allowed-client-san=kube-net-driver-demo-client`) and checks the attested Pod identity (`allowed_namespaces` and `allowed_service_accounts`) against `Agents-Net-Principal` (`k8s://<ns>/<sa>/<pod>`) and `Agents-Net-Attributes`.

Sandboxes run under a dedicated `ServiceAccount` (`coding-agent`) with `automountServiceAccountToken: false`. That gives every Pod an immutable `(namespace, serviceAccount)` identity for PEP policy and KEP-4317 `PodCertificate` auth without mounting a Kubernetes API token inside the container.

Do not use mutable `agent-sandbox` Pod labels or annotations (`agents.x-k8s.io/*`) as PEP authentication identity: anyone with `pods/patch` in the tenant namespace can rewrite them until the next reconcile. Use them only for CNI `NetworkPolicy` selectors. For `SandboxWarmPool`, `serviceAccountName` is immutable once a warm Pod starts, so workloads that need different PEP policies should use separate namespaces or separate `SandboxTemplate` + `SandboxWarmPool` + `ServiceAccount` pairs.

### Cross-tenant `DeviceClass` scoping

Because a Kubernetes `DeviceClass` is cluster-scoped, any namespace could reference `dra.agents.net-demo` and inherit its PEP endpoint, node mTLS credentials, and static `custom` attributes (`tenant: team-alpha`) unless access is restricted. [manifests/01-device-class.yaml](manifests/01-device-class.yaml) enforces namespace scoping at two layers:

1. **Admission time:** Two `ValidatingAdmissionPolicy` + `ValidatingAdmissionPolicyBinding` objects reject `ResourceClaim` and `ResourceClaimTemplate` objects from any namespace other than `agents-net-demo`, covering both `exactly.deviceClassName` and `firstAvailable[].deviceClassName`.
2. **Node prepare time:** `allowedNamespaces: ["agents-net-demo"]` in `DriverConfig` makes `kube-net-driver` reject claims from any other namespace fail-closed.

If you use a single shared `DeviceClass` across multiple tenant namespaces, omit static `custom` tenant labels and authorize in the PEP using the Pod's immutable `(namespace, serviceAccount)` identity.

`kube-net-driver` also locks `allowedNamespaces`, `allowLiteralIPs`, `confinementMode`, `nicBlockMode`, `dns`, `policyEnforcementPoint`, `custom`, and limits strictly to `DeviceClass` (`FromClass`). A namespace `ResourceClaimTemplate` can only layer `caTrust` (`ConfigMap` or `ClusterTrustBundle`) and cannot weaken `DeviceClass` `caTrust` settings.

### Confinement today and KEP-6313

[manifests/01-device-class.yaml](manifests/01-device-class.yaml) sets `confinementMode: NetworkPolicyDenyAll` and `nicBlockMode: DropAll`. Today, `agent-sandbox` waits for a non-empty `status.podIPs` before it marks a `Sandbox` `Ready=True` or adopts a `SandboxWarmPool` replica. `NetworkPolicyDenyAll` keeps a CNI-assigned Pod IP so unmodified `agent-sandbox` passes that check. `nicBlockMode: DropAll` flushes `eth0` routes and attaches `tc clsact` drop filters on `eth0`, failing closed during `RunPodSandbox` if attachment fails.

As CNI-layer defense-in-depth, [manifests/03-sandbox.yaml](manifests/03-sandbox.yaml) includes a deny-all `NetworkPolicy` (`sandbox-deny-all`) selecting all Sandbox Pods (`agents.x-k8s.io/sandbox-name-hash`), and [manifests/04-warmpool.yaml](manifests/04-warmpool.yaml) keeps `networkPolicyManagement: Managed` with an explicit empty `networkPolicy: { ingress: [], egress: [] }`. Because `kube-net-driver` dials the PEP from the host network namespace, these deny-all policies do not affect `tun0` egress.

Keeping a CNI interface on an untrusted sandbox is still only a bridge. It couples isolation to the Pod network and CNI behavior, leaving extra attack surface and failure modes. Once [KEP-6313](https://github.com/kubernetes/enhancements/issues/6313) (`PodNetworkIsolated`) lands and `agent-sandbox` allows Pods without a Pod IP, the Pod starts loopback-only with no CNI interface at all, taking the Pod network out of the security boundary completely.

### Inbound traffic and `sandbox-router`

With `nicBlockMode: DropAll`, blocking `eth0` with `tc clsact` also blocks direct `sandbox-router` traffic to `PodIP:8888` and kubelet HTTP or TCP probes over `PodIP`. In that mode, route inbound traffic through `kube-net-driver`'s mTLS ingress bridge (`kube-inbound`) instead of the Pod IP.

If you want `sandbox-router` and kubelet probes to keep using `PodIP` over `eth0`, set `nicBlockMode: Disabled` in the `DeviceClass` and enforce an explicit deny-all egress `NetworkPolicy`. On a `SandboxTemplate`, either keep `networkPolicyManagement: Managed` with an explicit `networkPolicy` setting `egress: []` plus `sandbox-router` ingress, or use `networkPolicyManagement: Unmanaged` with your own restrictive CNI `NetworkPolicy`. Never combine the default `Managed` policy (which allows public Internet egress) with a separate deny-all `NetworkPolicy`, because Kubernetes `NetworkPolicy` rules are additive. In `Disabled` mode, `kube-net-driver` installs source-IP policy routing so `PodIP` replies exit `eth0`, but egress isolation relies solely on your CNI `NetworkPolicy`.

### DRA Extended Resources

This example uses a `ResourceClaimTemplate` so the namespace can mount `caTrust` from `ConfigMap/demo-ca`. If the `DeviceClass` carries all required settings and workloads do not need per-namespace `caTrust` or `ingressPorts` overrides, you can use [DRA Extended Resources](https://kubernetes.io/docs/concepts/resource-management/dynamic-resource-allocation/dra-api/#extended-resource): set `DeviceClass.spec.extendedResourceName` and request the network with a container `resources.limits` entry on the `Sandbox` (Kubernetes defaults the matching request). If you enable `extendedResourceName` on a tenant-scoped `DeviceClass`, also restrict which namespaces can request that extended resource on `Pod`s using a `ValidatingAdmissionPolicy` or `ResourceQuota`.

## Quickstart

[demo.sh](demo.sh) creates a disposable kind `v1.36.1` cluster with containerd NRI enabled, installs `agent-sandbox` with extensions, deploys `kube-net-driver`, `kube-netstack`, `kube-pep` (in `agents-net-pep`), and `echo` (in `agents-net-target`), and verifies both the happy path and the defense mechanisms:

- **Happy path:** transparent HTTPS and UDP (`connect-udp`) to `echo`, `Sandbox` suspend and resume (`ResourceClaim` reclamation), and `SandboxWarmPool` adoption via `SandboxClaim`.
- **Defense mechanisms:**
  - Cross-namespace `DeviceClass` theft (`exactly` and `firstAvailable`) blocked `Forbidden` by `ValidatingAdmissionPolicy`.
  - Namespace `FromClass` override (`confinementMode` / `policyEnforcementPoint`) rejected by `kube-net-driver` (`AgentsNetPrepareFailed`).
  - Unauthorized `default` `ServiceAccount` in `agents-net-demo` blocked by `kube-pep` (`service-account-not-allowed`).
  - External (`blocked.example`) and internal (`kubernetes.default.svc.cluster.local`) denied hostnames blocked at `kube-pep`; unmapped synthetic IPs (`198.18.9.9`) and raw literal IPs (`echo`, `kube-pep`, Kubernetes API server, and `169.254.169.254` IMDS) blocked locally in `kube-netstack` with zero leaks to `kube-pep`.
  - Live Pod spec and runtime checks (`restricted` PSS, read-only rootfs, zero capabilities, no sidecars, no mounted SA token) plus managed and standalone deny-all `NetworkPolicy` verification.

```bash
# Run on a disposable kind v1.36.1 cluster using published v0.0.2 images:
./demo.sh

# Run against an existing Kubernetes 1.36+ cluster with NRI enabled:
# (Installs/patches kube-system/daemonset/kube-net-driver unless SKIP_DRIVER_INSTALL=true)
USE_EXISTING_CLUSTER=true KUBE_CONTEXT=<context> ./demo.sh

# Build kube-net-driver, kube-netstack, and kube-pep from a local agents.net checkout:
AGENTS_NET_DIR=/path/to/agents.net ./demo.sh
```

Set `KEEP_CLUSTER=true` to leave the kind cluster running after the checks pass. The script writes the kubeconfig outside its temp directory (`0600`) and prints the path, while still deleting temporary private keys.

## Manual walkthrough

### Prerequisites

1. Kubernetes 1.36+ with `containerd` or `CRI-O` NRI enabled. DRA `resource.k8s.io/v1` is GA and `DRAConsumableCapacity` is on by default in 1.36.
2. `agent-sandbox` core and extensions controllers installed.
3. `kube-net-driver` and `kube-netstack` installed in `kube-system` from the digest-pinned `v0.0.2` release manifest:

   ```bash
   kubectl apply -f https://github.com/aojea/agents.net/releases/download/v0.0.2/install.yaml
   kubectl -n kube-system rollout status daemonset/kube-net-driver
   kubectl get resourceslices --field-selector=spec.driver=dra.agents.net
   ```

   That release manifest pins `kube-net-driver` (`v0.0.2@sha256:7a9a819bbfdb4ff8162854ec8a016c9730aac22d2601840121e3f0a315227bce`) and `kube-netstack` (`v0.0.2@sha256:a1008040af0c7846797574b31f9fa75d2b17f9948a60e650b6b7188222dfa8c6`). Note the node privileges on the DaemonSet: `kube-net-driver` runs on every node with `privileged: true`, `hostNetwork: true`, `hostPID: true`, and `hostPath` mounts for kubelet DRA plugin sockets, `/var/run/netns`, and `/var/run/nri`; `kube-netstack` runs unprivileged (`runAsNonRoot: true`, UID/GID `65534`, all capabilities dropped).

   `install.yaml` does not mount mTLS credentials by default. Patch `daemonset/kube-net-driver` so the `kube-net-driver` container only (never `kube-netstack`) mounts your node client cert at `/etc/dra-agents-net/client` and PEP CA cert at `/etc/dra-agents-net/ca/ca.crt`, or adjust the paths in [manifests/01-device-class.yaml](manifests/01-device-class.yaml). See [demo.sh](demo.sh) for the exact patch.
4. A reachable mTLS PEP running in `agents-net-pep` (supporting HTTP/2 or HTTP/1.1 `CONNECT`, client SAN pinning, and `(namespace, serviceAccount)` identity checks), plus an allowed HTTPS endpoint behind it.

### 1. Create the namespaces, CA bundle, `DeviceClass`, and `ResourceClaimTemplate`

Update `policyEnforcementPoint.url`, `tls`, and `auth` in [manifests/01-device-class.yaml](manifests/01-device-class.yaml) for your PEP, then apply:

```bash
kubectl apply -f manifests/00-namespace.yaml
kubectl -n agents-net-demo create configmap demo-ca --from-file=ca.crt=/path/to/ca.crt
kubectl apply -f manifests/01-device-class.yaml
kubectl apply -f manifests/02-resource-claim-template.yaml
```

If your allowed endpoints chain to standard system roots and you do not need a custom CA, drop the `caTrust` block from [manifests/02-resource-claim-template.yaml](manifests/02-resource-claim-template.yaml) instead of creating `demo-ca`.

### 2. Deploy a `Sandbox`

Apply [manifests/03-sandbox.yaml](manifests/03-sandbox.yaml) (which also adds a namespace-wide deny-all `NetworkPolicy/sandbox-deny-all` with `podSelector: {}`) and wait for readiness:

```bash
kubectl apply -f manifests/03-sandbox.yaml
kubectl -n agents-net-demo wait --for=condition=Ready sandbox/coding-agent --timeout=60s
kubectl -n agents-net-demo get sandbox,resourceclaim,networkpolicy,pod
```

### 3. Verify confinement and egress

Set `ALLOWED_URL` to an HTTPS URL your PEP permits. If you ran `KEEP_CLUSTER=true ./demo.sh`, export the printed `KUBECONFIG` first and `https://echo.agents-net-target.svc.cluster.local:8443/hello` works as written:

```bash
# NRI replaces /etc/resolv.conf with the Virtual DNS resolver (198.19.255.253)
kubectl -n agents-net-demo exec coding-agent -- cat /etc/resolv.conf

# All non-loopback routes point to tun0 (eth0 routes are flushed)
kubectl -n agents-net-demo exec coding-agent -- cat /proc/net/route

# Check zero proxy env vars, allowed HTTPS egress, and fail-closed denials
kubectl -n agents-net-demo exec -i coding-agent -- env ALLOWED_URL="https://echo.agents-net-target.svc.cluster.local:8443/hello" python3 - <<'PY'
import os, socket, urllib.error, urllib.request

assert not os.environ.get("HTTP_PROXY") and not os.environ.get("HTTPS_PROXY")

with urllib.request.urlopen(os.environ["ALLOWED_URL"], timeout=10) as resp:
    print("Allowed HTTPS:", resp.status, resp.read().decode())

try:
    urllib.request.urlopen("https://blocked.example:443/", timeout=5)
    raise SystemExit("UNEXPECTED: blocked.example succeeded")
except urllib.error.URLError as e:
    if not isinstance(e.reason, (ConnectionRefusedError, ConnectionResetError)):
        raise SystemExit(f"UNEXPECTED network error for blocked.example: {e!r}")
    print("Denied host blocked by PEP:", e.reason)

for desc, ip, port in (("unmapped synthetic IP", "198.18.9.9", 443), ("IMDS literal IP", "169.254.169.254", 80)):
    try:
        socket.create_connection((ip, port), timeout=5).close()
        raise SystemExit(f"UNEXPECTED: {desc} succeeded")
    except (ConnectionRefusedError, ConnectionResetError) as e:
        print(f"{desc} blocked locally:", e)
PY
```

Check your PEP logs (`kubectl -n agents-net-pep logs deploy/kube-pep`) to confirm `Agents-Net-Principal` (`k8s://agents-net-demo/coding-agent/...`) is logged and neither `198.18.9.9` nor `169.254.169.254` ever reached the PEP.

### 4. Verify suspend and resume

Suspending the `Sandbox` deletes its Pod and garbage-collects the Pod-owned `ResourceClaim` (GC can take a few seconds). Resuming creates a new Pod and a fresh claim:

```bash
kubectl -n agents-net-demo patch sandbox coding-agent --type=merge -p '{"spec":{"operatingMode":"Suspended"}}'
kubectl -n agents-net-demo wait --for=delete pod/coding-agent --timeout=30s
kubectl -n agents-net-demo get resourceclaims

kubectl -n agents-net-demo patch sandbox coding-agent --type=merge -p '{"spec":{"operatingMode":"Running"}}'
kubectl -n agents-net-demo wait --for=condition=Ready sandbox/coding-agent --timeout=60s
kubectl -n agents-net-demo get resourceclaims
```

### 5. Deploy a `SandboxTemplate`, `SandboxWarmPool`, and `SandboxClaim`

Apply [manifests/04-warmpool.yaml](manifests/04-warmpool.yaml) (which keeps `networkPolicyManagement: Managed` with an explicit deny-all `networkPolicy: { ingress: [], egress: [] }`):

```bash
kubectl apply -f manifests/04-warmpool.yaml
kubectl -n agents-net-demo wait --for=condition=Ready sandboxclaim/coding-session --timeout=60s
kubectl -n agents-net-demo get sandboxwarmpool,sandboxclaim,sandbox,resourceclaim,networkpolicy
```

## Cleanup

```bash
kubectl delete -f manifests/04-warmpool.yaml --ignore-not-found
kubectl delete -f manifests/03-sandbox.yaml --ignore-not-found
kubectl delete -f manifests/02-resource-claim-template.yaml --ignore-not-found
kubectl delete -f manifests/01-device-class.yaml --ignore-not-found
kubectl delete -f manifests/00-namespace.yaml --ignore-not-found
kubectl delete namespace agents-net-target --ignore-not-found
kubectl -n kube-system delete secret demo-driver-client-tls --ignore-not-found
kubectl -n kube-system delete configmap demo-ca --ignore-not-found
```
