# Creating a Sandbox directly (core)

- **Trigger:** Message · HTTPS :443 · Developers (who create Sandboxes with kubectl) → Kubernetes API server (kube-apiserver)
- **Steps:** 4 · [Back to overview](../README.md)

A developer creates a Sandbox through the Kubernetes API server with kubectl.
The change reaches the controller over its watch, and the controller asks the API server to create, in this order, the PVCs (only when volumeClaimTemplates is set), the Pod, and a headless Service (only when spec.service is true).
The hello-world example sets neither, so only the Pod is created.
Sandbox is the core resource; no template or warm pool is used.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Creating a Sandbox directly (core)](diagrams/create-sandbox.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | Developers (who create Sandboxes with kubectl) → Kubernetes API server (kube-apiserver) | Message trigger | 443 |
| 1 | Kubernetes API server (kube-apiserver) → `Deployment.agent-sandbox-controller` | Controller (the Sandbox reconciler's watch gets the change) | 443 |
| 2 | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | Create the PVCs (from volumeClaimTemplates) | 443 |
| 3 | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | Create the Pod (from podTemplate) | 443 |
| 4 | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | Create the headless Service (when spec.service is true) | 443 |

- **T.** kubectl apply sends the Sandbox (agents.x-k8s.io/v1beta1) to the API server, which stores it. The example, hello-world, has a single container in its podTemplate.
- **1.** The controller keeps a watch open to the API server on port 443, and the new Sandbox arrives over it; the Sandbox reconciler then starts. The Deployment's ServiceAccount agent-sandbox-controller is bound to both ClusterRoles; Pod, Service and PVC create/delete rights come from agent-sandbox-controller (agent-sandbox-controller-extensions has none). One replica runs, and --leader-elect=true keeps only one instance active, using a lease.
- **2.** The controller asks the API server to create one PVC per volumeClaimTemplates entry, named &lt;template name&gt;-&lt;Sandbox name&gt;. The PVCs stay while the Sandbox is suspended. They are garbage-collected when it is deleted, unless persistentVolumeClaimRetentionPolicy.whenDeleted is Retain (default: Delete). The controller skips this step when volumeClaimTemplates is not set; the hello-world example does not set it.
- **3.** The controller asks the API server to create a Pod with the Sandbox's name from the podTemplate, with the PVC volumes added. It sets the label agents.x-k8s.io/sandbox-name-hash and makes the Sandbox its owner. runtimeClassName is passed through as is.
- **4.** The controller asks the API server to create a headless Service (no ClusterIP) with the Sandbox's name. Its ports come from the containers' containerPort values, and it gives the Pod the stable name &lt;name&gt;.&lt;namespace&gt;.svc.&lt;cluster domain&gt; (the controller's --cluster-domain flag, cluster.local by default). The controller skips this step when spec.service is not true; the hello-world example does not set it.
