# Running AI Agent Code in Isolation on Kubernetes (agent-sandbox)

- **Source:** [kubernetes-sigs/agent-sandbox@8e2f984](https://github.com/kubernetes-sigs/agent-sandbox/tree/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2) · `k8s/controller.yaml`, `k8s/rbac.generated.yaml`, `k8s/extensions.yaml`, `k8s/extensions-rbac.generated.yaml`, `k8s/hardening/networkpolicy.yaml`, `sandbox-router/deploy/serviceaccount.yaml`, `sandbox-router/deploy/rbac.yaml`, `sandbox-router/deploy/deployment.yaml`, `sandbox-router/deploy/service.yaml`, `sandbox-router/deploy/pdb.yaml`, `sandbox-router/deploy/networkpolicy.yaml`, `sandbox-router/deploy/rbac-tokenreview.yaml`, `sandbox-router/deploy/examples/gateway-gke.yaml`, `examples/hello-world-sandbox/hello-world.yaml`, `examples/warmpool-quickstart/sandboxtemplate.yaml`, `examples/warmpool-quickstart/sandboxwarmpool.yaml`, `examples/warmpool-quickstart/sandbox-claim.yaml`, `examples/gpu-l4-snapshot-sandbox/30-snapshot-trigger.yaml`
  - Links go to the file at the imported commit. If you don't have access to the repository, you'll see a sign-in or error page instead.
- **Status:** prepared
- **License:** Source files: Apache-2.0

An unofficial architecture diagram made by IceShore.
It is not affiliated with or endorsed or recommended by the agent-sandbox project of Kubernetes SIG Apps, its contributors, or The Linux Foundation.
"agent-sandbox" and "Kubernetes" are used only as software names, and no logo is used (Kubernetes is a registered trademark of The Linux Foundation).
agent-sandbox runs untrusted work, such as code written by AI agents, in isolation.
It adds a Sandbox resource (a CRD) and a controller to Kubernetes; each Sandbox becomes one Pod with a stable name and, optionally, persistent storage (one PVC per volumeClaimTemplates entry).
Isolation is left to RuntimeClasses such as gVisor and Kata Containers.
Drawn: the controller in agent-sandbox-system (ClusterRoles for core and extensions), the optional sandbox-router (Service, NetworkPolicy, ClusterRole for its cache; PDB in text only), and a Gateway and HTTPRoute in front of it (GKE example).
The Sandbox, template, warm pool, claim and snapshot trigger are upstream examples.
Pods, headless Services, PVCs and NetworkPolicies that the controller creates at run time are not in the manifests, so they are drawn as external systems.
The controller is drawn with the k8s/ kustomization patch (--extensions, optional agent-sandbox-config ConfigMap); the controller.yaml shown is pre-patch.
Not drawn: Kubernetes itself, the CRDs, metrics, leader election, the router's Pod watch, the Python router, and OLM or Helm installs.
The optional controller NetworkPolicy and rbac-tokenreview.yaml (tokenreview mode only) are included as files only.

![Overview](diagrams/overview.svg)

## Use cases

| Use case | Trigger | Steps |
|---|---|---|
| [Creating a Sandbox directly (core)](use-cases/create-sandbox.md) | Message | 4 |
| [Registering a SandboxTemplate (extensions)](use-cases/register-template.md) | Message | 2 |
| [Keeping a warm pool ready (SandboxWarmPool, extensions)](use-cases/warm-pool.md) | Message | 4 |
| [Getting a sandbox with a SandboxClaim (extensions)](use-cases/claim-sandbox.md) | Message | 4 |
| [Running a command through the Gateway and sandbox-router](use-cases/run-via-gateway.md) | Message | 3 |
| [Using sandboxd for commands and files (through the router)](use-cases/run-sandboxd.md) | Message | 2 |
| [Suspending and resuming (operatingMode)](use-cases/suspend-resume.md) | Message | 2 |
| [Taking a snapshot (GKE Pod Snapshot)](use-cases/snapshot.md) | Message | 1 |
| [Stopping a sandbox at its scheduled time (shutdownTime)](use-cases/expire.md) | State change | 0 |

## Deployed resources

Links go to the file at the imported commit. If you don't have access to the repository, you'll see a sign-in or error page instead.

### `k8s/controller.yaml`

| Name | Kind | Source |
|---|---|---|
| `Namespace.agent-sandbox-system` | `Namespace` | [L5](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/k8s/controller.yaml#L5) |
| `ServiceAccount.agent-sandbox-controller` | `ServiceAccount` | [L12](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/k8s/controller.yaml#L12) |
| `ClusterRoleBinding.agent-sandbox-controller` | `ClusterRoleBinding` | [L22](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/k8s/controller.yaml#L22) |
| `Service.agent-sandbox-controller` | `Service` | [L37](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/k8s/controller.yaml#L37) |
| `Deployment.agent-sandbox-controller` | `Deployment` | [L55](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/k8s/controller.yaml#L55) |

### `k8s/rbac.generated.yaml`

| Name | Kind | Source |
|---|---|---|
| `ClusterRole.agent-sandbox-controller` | `ClusterRole` | [L5](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/k8s/rbac.generated.yaml#L5) |

### `k8s/extensions.yaml`

| Name | Kind | Source |
|---|---|---|
| `ClusterRoleBinding.agent-sandbox-controller-extensions` | `ClusterRoleBinding` | [L6](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/k8s/extensions.yaml#L6) |

### `k8s/extensions-rbac.generated.yaml`

| Name | Kind | Source |
|---|---|---|
| `ClusterRole.agent-sandbox-controller-extensions` | `ClusterRole` | [L5](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/k8s/extensions-rbac.generated.yaml#L5) |

### `k8s/hardening/networkpolicy.yaml`

| Name | Kind | Source |
|---|---|---|
| `NetworkPolicy.agent-sandbox-controller` | `NetworkPolicy` | [L33](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/k8s/hardening/networkpolicy.yaml#L33) |

### `sandbox-router/deploy/serviceaccount.yaml`

| Name | Kind | Source |
|---|---|---|
| `ServiceAccount.sandbox-router` | `ServiceAccount` | [L4](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/sandbox-router/deploy/serviceaccount.yaml#L4) |

### `sandbox-router/deploy/rbac.yaml`

| Name | Kind | Source |
|---|---|---|
| `ClusterRole.sandbox-router` | `ClusterRole` | [L39](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/sandbox-router/deploy/rbac.yaml#L39) |
| `ClusterRoleBinding.sandbox-router` | `ClusterRoleBinding` | [L55](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/sandbox-router/deploy/rbac.yaml#L55) |

### `sandbox-router/deploy/deployment.yaml`

| Name | Kind | Source |
|---|---|---|
| `Deployment.sandbox-router` | `Deployment` | [L10](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/sandbox-router/deploy/deployment.yaml#L10) |

### `sandbox-router/deploy/service.yaml`

| Name | Kind | Source |
|---|---|---|
| `Service.sandbox-router-svc` | `Service` | [L8](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/sandbox-router/deploy/service.yaml#L8) |

### `sandbox-router/deploy/pdb.yaml`

| Name | Kind | Source |
|---|---|---|
| `PodDisruptionBudget.sandbox-router` | `PodDisruptionBudget` | [L8](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/sandbox-router/deploy/pdb.yaml#L8) |

### `sandbox-router/deploy/networkpolicy.yaml`

| Name | Kind | Source |
|---|---|---|
| `NetworkPolicy.sandbox-router` | `NetworkPolicy` | [L34](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/sandbox-router/deploy/networkpolicy.yaml#L34) |

### `sandbox-router/deploy/rbac-tokenreview.yaml`

| Name | Kind | Source |
|---|---|---|
| `ClusterRoleBinding.sandbox-router-auth-delegator` | `ClusterRoleBinding` | [L18](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/sandbox-router/deploy/rbac-tokenreview.yaml#L18) |

### `sandbox-router/deploy/examples/gateway-gke.yaml`

| Name | Kind | Source |
|---|---|---|
| `Gateway.external-http-gateway` | `Gateway` | [L8](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/sandbox-router/deploy/examples/gateway-gke.yaml#L8) |
| `HTTPRoute.sandbox-router-route` | `HTTPRoute` | [L24](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/sandbox-router/deploy/examples/gateway-gke.yaml#L24) |
| `HealthCheckPolicy.router-health-check-policy` | `HealthCheckPolicy` | [L43](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/sandbox-router/deploy/examples/gateway-gke.yaml#L43) |

### `examples/hello-world-sandbox/hello-world.yaml`

| Name | Kind | Source |
|---|---|---|
| `Sandbox.hello-world` | `Sandbox` | [L4](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/examples/hello-world-sandbox/hello-world.yaml#L4) |

### `examples/warmpool-quickstart/sandboxtemplate.yaml`

| Name | Kind | Source |
|---|---|---|
| `SandboxTemplate.secure-datascience-template` | `SandboxTemplate` | [L4](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/examples/warmpool-quickstart/sandboxtemplate.yaml#L4) |

### `examples/warmpool-quickstart/sandboxwarmpool.yaml`

| Name | Kind | Source |
|---|---|---|
| `SandboxWarmPool.sandboxwarmpool-example` | `SandboxWarmPool` | [L4](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/examples/warmpool-quickstart/sandboxwarmpool.yaml#L4) |

### `examples/warmpool-quickstart/sandbox-claim.yaml`

| Name | Kind | Source |
|---|---|---|
| `SandboxClaim.my-secure-sandbox` | `SandboxClaim` | [L5](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/examples/warmpool-quickstart/sandbox-claim.yaml#L5) |

### `examples/gpu-l4-snapshot-sandbox/30-snapshot-trigger.yaml`

| Name | Kind | Source |
|---|---|---|
| `PodSnapshotManualTrigger.gpu-l4-sandbox-${TRIGGER_SUFFIX}` | `PodSnapshotManualTrigger` | [L7](https://github.com/kubernetes-sigs/agent-sandbox/blob/8e2f9845f01cf05a79bf3ae7c9f2b90665196dc2/examples/gpu-l4-snapshot-sandbox/30-snapshot-trigger.yaml#L7) |

## Use cases by resource

Only resources that start or receive a call in a use case are listed. Others may still be needed or mentioned in the use-case text.

- `Deployment.agent-sandbox-controller`
  - [Creating a Sandbox directly (core)](use-cases/create-sandbox.md)
  - [Registering a SandboxTemplate (extensions)](use-cases/register-template.md)
  - [Keeping a warm pool ready (SandboxWarmPool, extensions)](use-cases/warm-pool.md)
  - [Getting a sandbox with a SandboxClaim (extensions)](use-cases/claim-sandbox.md)
  - [Suspending and resuming (operatingMode)](use-cases/suspend-resume.md)
  - [Stopping a sandbox at its scheduled time (shutdownTime)](use-cases/expire.md)
- `ClusterRole.agent-sandbox-controller`
  - [Creating a Sandbox directly (core)](use-cases/create-sandbox.md)
  - [Keeping a warm pool ready (SandboxWarmPool, extensions)](use-cases/warm-pool.md)
  - [Getting a sandbox with a SandboxClaim (extensions)](use-cases/claim-sandbox.md)
  - [Suspending and resuming (operatingMode)](use-cases/suspend-resume.md)
- `ClusterRole.agent-sandbox-controller-extensions`
  - [Registering a SandboxTemplate (extensions)](use-cases/register-template.md)
  - [Keeping a warm pool ready (SandboxWarmPool, extensions)](use-cases/warm-pool.md)
  - [Getting a sandbox with a SandboxClaim (extensions)](use-cases/claim-sandbox.md)
- `ClusterRole.sandbox-router`
  - [Running a command through the Gateway and sandbox-router](use-cases/run-via-gateway.md)
  - [Using sandboxd for commands and files (through the router)](use-cases/run-sandboxd.md)
- `Deployment.sandbox-router`
  - [Running a command through the Gateway and sandbox-router](use-cases/run-via-gateway.md)
  - [Using sandboxd for commands and files (through the router)](use-cases/run-sandboxd.md)
- `Service.sandbox-router-svc`
  - [Running a command through the Gateway and sandbox-router](use-cases/run-via-gateway.md)
  - [Using sandboxd for commands and files (through the router)](use-cases/run-sandboxd.md)
- `NetworkPolicy.sandbox-router`
  - [Running a command through the Gateway and sandbox-router](use-cases/run-via-gateway.md)
  - [Using sandboxd for commands and files (through the router)](use-cases/run-sandboxd.md)
- `Gateway.external-http-gateway`
  - [Running a command through the Gateway and sandbox-router](use-cases/run-via-gateway.md)
- `HTTPRoute.sandbox-router-route`
  - [Running a command through the Gateway and sandbox-router](use-cases/run-via-gateway.md)
- `Sandbox.hello-world`
  - [Creating a Sandbox directly (core)](use-cases/create-sandbox.md)
  - [Suspending and resuming (operatingMode)](use-cases/suspend-resume.md)
- `SandboxTemplate.secure-datascience-template`
  - [Registering a SandboxTemplate (extensions)](use-cases/register-template.md)
- `SandboxWarmPool.sandboxwarmpool-example`
  - [Keeping a warm pool ready (SandboxWarmPool, extensions)](use-cases/warm-pool.md)
- `SandboxClaim.my-secure-sandbox`
  - [Getting a sandbox with a SandboxClaim (extensions)](use-cases/claim-sandbox.md)
- `PodSnapshotManualTrigger.gpu-l4-sandbox-${TRIGGER_SUFFIX}`
  - [Taking a snapshot (GKE Pod Snapshot)](use-cases/snapshot.md)

---

Generated with IceShore.
