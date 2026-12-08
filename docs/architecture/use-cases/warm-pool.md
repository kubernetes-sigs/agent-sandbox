# Keeping a warm pool ready (SandboxWarmPool, extensions)

- **Trigger:** Message · HTTPS :443 · Cluster administrators → `SandboxWarmPool.sandboxwarmpool-example`
- **Steps:** 4 · [Back to overview](../README.md)

An administrator creates a SandboxWarmPool; the extensions controller creates a set number of Sandboxes from the template in advance, and the core controller creates their Pods and PVCs.
It refills the pool as sandboxes are handed out.
A Ready warm Sandbox is handed out at once; if none is Ready, a claim can take one that has a Pod IP and becomes Ready with it.
The pool in the diagram is the upstream example (one sandbox, secure-datascience-template).

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Keeping a warm pool ready (SandboxWarmPool, extensions)](diagrams/warm-pool.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | Cluster administrators → `SandboxWarmPool.sandboxwarmpool-example` | Message trigger | 443 |
| 1 | `SandboxWarmPool.sandboxwarmpool-example` → `ClusterRole.agent-sandbox-controller-extensions` | Extensions controller (creates the warm Sandboxes) | 443 |
| 2 | `ClusterRole.agent-sandbox-controller-extensions` → `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` | Core controller (receives the new Sandbox) | 443 |
| 3 | `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` → Sandbox PVCs (created by the controller) | PVCs (for the warm Sandboxes) | 443 |
| 4 | `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` → Sandbox Pod (created by the controller) | Pods (for the warm Sandboxes) | 443 |

- **T.** kubectl apply creates a SandboxWarmPool.
- **1.** It creates as many Sandboxes from the template as spec.replicas (default 1) still needs, with names starting with &lt;pool name&gt;-. It starts with one and doubles the batch each time. The pool is their owner. updateStrategy defaults to OnReplenish; with Recreate, unused Sandboxes from an old template are deleted right away. The extensions controllers run in the same Deployment as the core, with the ClusterRole agent-sandbox-controller-extensions.
- **2.** The warm pool controller only creates the Sandbox object. The core controller receives that Sandbox from its watch and creates the Pod and PVCs with the core ClusterRole agent-sandbox-controller (the extensions ClusterRole cannot create or delete Pods and has no PVC permissions). Both run in the same Deployment.
- **3.** For each warm Sandbox it creates PVCs from the template's volumeClaimTemplates (1 GiB in the example template). The PVCs are created ahead of time, while the sandbox waits. Objects are created and deleted through the Kubernetes API server.
- **4.** It creates a Pod for each warm Sandbox. The Pods carry the pool's labels and, with --enable-warm-pool-eviction (default true), the annotation cluster-autoscaler.kubernetes.io/safe-to-evict: "true" when the template does not set it. A value set in the template is kept. A Service is created only when the template sets spec.service to true. Objects are created and deleted through the Kubernetes API server.
