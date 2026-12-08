# Creating a Sandbox directly (core)

- **Trigger:** Message · HTTPS :443 · Developers (who create Sandboxes with kubectl) → `Sandbox.hello-world`
- **Steps:** 4 · [Back to overview](../README.md)

A developer sends a Sandbox definition with kubectl.
The controller reconciles, in this order, the PVCs (only when volumeClaimTemplates is set), the Pod, and a headless Service (only when spec.service is true).
The hello-world example sets neither, so only the Pod is created.
Sandbox is the core resource; no template or warm pool is used.
The Sandbox in the diagram is the upstream example (hello-world), whose podTemplate has a single container.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Creating a Sandbox directly (core)](diagrams/create-sandbox.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | Developers (who create Sandboxes with kubectl) → `Sandbox.hello-world` | Message trigger | 443 |
| 1 | `Sandbox.hello-world` → `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` | Controller (receives the Sandbox change) | 443 |
| 2 | `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` → Sandbox PVCs (created by the controller) | PVCs (from volumeClaimTemplates) | 443 |
| 3 | `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` → Sandbox Pod (created by the controller) | Pod (from podTemplate) | 443 |
| 4 | `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` → Sandbox headless Service (created by the controller) | Headless Service (when spec.service is true) | 443 |

- **T.** kubectl apply creates a Sandbox (agents.x-k8s.io/v1beta1) on the API server. The diagram uses that definition (the hello-world example) as the destination.
- **1.** The controller watches Sandboxes and starts reconciling when it receives a change. Its permissions come from the ClusterRole agent-sandbox-controller (create and delete Pods, Services and PVCs; read and write Sandboxes). It runs one replica, and --leader-elect=true makes only one instance active, using a lease.
- **2.** Only when volumeClaimTemplates is set, it creates one PVC per template, named &lt;template name&gt;-&lt;Sandbox name&gt;. The hello-world example has none, so the minimum ratio is 0. Objects are created and deleted through the Kubernetes API server.
- **3.** It creates a Pod with the Sandbox's name from the podTemplate, with the PVC volumes added. It sets the label agents.x-k8s.io/sandbox-name-hash and makes the Sandbox its owner. runtimeClassName is passed through as is. Objects are created and deleted through the Kubernetes API server.
- **4.** Only when spec.service is true, it creates a headless Service with the Sandbox's name. Its ports come from the containers' containerPort values. The hello-world example does not set it, so the minimum ratio is 0. Objects are created and deleted through the Kubernetes API server.
