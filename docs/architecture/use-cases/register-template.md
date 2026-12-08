# Registering a SandboxTemplate (extensions)

- **Trigger:** Message · HTTPS :443 · Cluster administrators → `SandboxTemplate.secure-datascience-template`
- **Steps:** 2 · [Back to overview](../README.md)

An administrator registers a sandbox blueprint (SandboxTemplate), and the extensions controller creates one NetworkPolicy for that template.
Every Pod made from the template is covered by that NetworkPolicy.
The template in the diagram is the upstream example (secure-datascience-template, with a 1 GiB working PVC).
In this example the runtimeClassName: gvisor line is commented out, so it runs on the default runtime.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Registering a SandboxTemplate (extensions)](diagrams/register-template.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | Cluster administrators → `SandboxTemplate.secure-datascience-template` | Message trigger | 443 |
| 1 | `SandboxTemplate.secure-datascience-template` → `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller-extensions` | Controller (extensions; receives the template) | 443 |
| 2 | `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller-extensions` → Per-template NetworkPolicy (created by the controller) | NetworkPolicy (one per template) | 443 |

- **T.** kubectl apply creates a SandboxTemplate (extensions.agents.x-k8s.io/v1beta1).
- **1.** The extensions controllers run in the same Deployment as the core when it is started with --extensions (the kustomization in k8s/ adds it with a patch). Their permissions come from the ClusterRole agent-sandbox-controller-extensions (read and write NetworkPolicies and the three extension kinds; create and delete Sandboxes).
- **2.** It creates &lt;template name&gt;-network-policy. networkPolicyManagement defaults to Managed; when the template has no networkPolicy, the default rules apply (ingress only from sandbox-router; egress excluding private addresses and the cluster DNS). With Unmanaged it creates none and deletes the one it owns. Objects are created and deleted through the Kubernetes API server.
