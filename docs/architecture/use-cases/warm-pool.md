# Keeping a warm pool ready (SandboxWarmPool, extensions)

- **Trigger:** Message · HTTPS :443 · Cluster administrators → Kubernetes API server (kube-apiserver)
- **Steps:** 5 · [Back to overview](../README.md)

An administrator creates a SandboxWarmPool through the API server.
The warm pool reconciler (extensions) gets it over its watch and has the API server create the set number of Sandboxes; the core reconciler gets those over the controller's shared Sandbox watch and has their Pods and PVCs created.
The pool is refilled as sandboxes are handed out.
A Ready warm Sandbox is handed out at once; if none is Ready, a claim can take one that has a Pod IP and becomes Ready with it.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Keeping a warm pool ready (SandboxWarmPool, extensions)](diagrams/warm-pool.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | Cluster administrators → Kubernetes API server (kube-apiserver) | Message trigger | 443 |
| 1 | Kubernetes API server (kube-apiserver) → `Deployment.agent-sandbox-controller` | Controller (the SandboxWarmPool reconciler's watch gets it) | 443 |
| 2 | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | Create the warm Sandboxes (from the template) | 443 |
| 3 | Kubernetes API server (kube-apiserver) → `Deployment.agent-sandbox-controller` | Controller (the Sandbox reconciler's watch gets the new Sandboxes) | 443 |
| 4 | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | Create the PVCs (for the warm Sandboxes) | 443 |
| 5 | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | Create the Pods (for the warm Sandboxes) | 443 |

- **T.** kubectl apply sends the SandboxWarmPool to the API server. The example (replicas: 1, updateStrategy: Recreate) points to secure-datascience-template.
- **1.** The SandboxWarmPool reconciler (extensions, in the same Deployment as the core) receives the pool over the controller's watch on the API server (port 443). It also watches Sandboxes, so it sees when one of the pool's Sandboxes is handed out.
- **2.** The controller asks the API server to create as many Sandboxes from the template as spec.replicas (default 1) still needs, with names starting with &lt;pool name&gt;-. It starts with one and doubles the batch each time. The pool is their owner. updateStrategy defaults to OnReplenish; with Recreate, unused Sandboxes from an old template are deleted right away, but a change only to podTemplate labels or annotations is applied in place.
- **3.** The warm pool reconciler only creates the Sandbox objects. The core Sandbox reconciler in the same Deployment receives them over the controller's shared Sandbox watch on the API server. The Deployment's ServiceAccount agent-sandbox-controller is bound to both ClusterRoles; Pod, Service and PVC create/delete rights come from agent-sandbox-controller (agent-sandbox-controller-extensions has none).
- **4.** For each warm Sandbox the controller asks the API server to create PVCs from the template's volumeClaimTemplates (1 GiB in the example template). They are created ahead of time, while the sandbox waits. The controller skips this step when the template has no volumeClaimTemplates.
- **5.** For each warm Sandbox the controller asks the API server to create a Pod. The Pods carry the pool's labels and, with --enable-warm-pool-eviction (default true), the annotation cluster-autoscaler.kubernetes.io/safe-to-evict: "true" when the template does not set it. A value set in the template is kept. A Service is created only when the template sets spec.service to true.
