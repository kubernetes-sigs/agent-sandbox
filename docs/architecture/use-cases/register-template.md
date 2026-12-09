# Registering a SandboxTemplate (extensions)

- **Trigger:** Message · HTTPS :443 · Cluster administrators → Kubernetes API server (kube-apiserver)
- **Steps:** 2 · [Back to overview](../README.md)

An administrator creates a sandbox blueprint (SandboxTemplate) through the API server; it reaches the extensions controller by watch.
For a Managed template (the default) the controller has the API server create one NetworkPolicy covering every Pod made from the template; with networkPolicyManagement: Unmanaged it creates none.
The example, secure-datascience-template (1 GiB working PVC), has its runtimeClassName: gvisor line commented out, so it uses the default runtime.
Counts are estimated.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Registering a SandboxTemplate (extensions)](diagrams/register-template.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | Cluster administrators → Kubernetes API server (kube-apiserver) | Message trigger | 443 |
| 1 | Kubernetes API server (kube-apiserver) → `Deployment.agent-sandbox-controller` | Controller (the SandboxTemplate reconciler's watch gets it) | 443 |
| 2 | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | Create the NetworkPolicy (one per template) | 443 |

- **T.** kubectl apply sends the SandboxTemplate (extensions.agents.x-k8s.io/v1beta1) to the API server. Counts are estimated.
- **1.** The SandboxTemplate reconciler, one of the extensions reconcilers, receives the template over the controller's watch on the API server (port 443). The extensions reconcilers run in the same Deployment as the core one when it is started with --extensions (the kustomization in k8s/ adds it with a patch). The NetworkPolicy rights come from agent-sandbox-controller-extensions, one of the two ClusterRoles bound to the Deployment's ServiceAccount agent-sandbox-controller.
- **2.** The controller asks the API server to create &lt;template name&gt;-network-policy. networkPolicyManagement defaults to Managed; when the template has no networkPolicy, the default rules apply (ingress only from sandbox-router; egress to all addresses except 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, fc00::/7 and fe80::/10, which usually blocks the cluster DNS as well). With Unmanaged it creates none and deletes the one it owns.
