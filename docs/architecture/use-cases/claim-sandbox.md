# Getting a sandbox with a SandboxClaim (extensions)

- **Trigger:** Message · HTTPS :443 · AI agent apps (programs using an agent-sandbox SDK) → Kubernetes API server (kube-apiserver)
- **Steps:** 5 · [Back to overview](../README.md)

An agent app creates a SandboxClaim on the API server with the SDK; the claim reconciler (extensions) gives it a warm Sandbox.
If none exists or the claim sets env vars or volumeClaimTemplates, it creates a Sandbox from the template, which must allow those (envVarsInjectionPolicy, volumeClaimTemplatesPolicy; Disallowed by default) or the claim is rejected.
The core reconciler has the Pod and PVCs created.
The example claim sets volumeClaimTemplates, so it gets a new one.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Getting a sandbox with a SandboxClaim (extensions)](diagrams/claim-sandbox.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | AI agent apps (programs using an agent-sandbox SDK) → Kubernetes API server (kube-apiserver) | Message trigger | 443 |
| 1 | Kubernetes API server (kube-apiserver) → `Deployment.agent-sandbox-controller` | Controller (the SandboxClaim reconciler's watch gets the claim) | 443 |
| 2 | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | Take over a warm Sandbox or create one (Sandbox write) | 443 |
| 3 | Kubernetes API server (kube-apiserver) → `Deployment.agent-sandbox-controller` | Controller (the Sandbox reconciler's watch gets the Sandbox) | 443 |
| 4 | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | Relabel the Pod on takeover, or create it when new | 443 |
| 5 | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | Create the PVCs (only for a new Sandbox) | 443 |

- **T.** The SDK creates a SandboxClaim (pointing to the pool with warmPoolRef) on the API server and waits until it is Ready: the Python SDK watches the claim's Ready condition, and the Go SDK reads the Sandbox name from the claim and waits for the Sandbox's Ready condition.
- **1.** The SandboxClaim reconciler (extensions, in the same Deployment as the core) receives the claim over the controller's watch on the API server (port 443). It prefers a Ready warm candidate (otherwise one that has a Pod IP but is not yet Ready). If the only candidates have no Pod IP yet, it waits up to 2 s after the claim is created, retrying every 100 ms.
- **2.** The controller asks the API server to update the chosen warm Sandbox: the pool's labels are removed and the claim becomes its owner (the name is kept). It also applies the template's persistentVolumeClaimRetentionPolicy (Retain if the template cannot be read). With no candidate, it creates a Sandbox from the template with the claim's name. It writes status.sandbox and the Ready condition on the claim.
- **3.** The claim reconciler only handles the Sandbox object. The core Sandbox reconciler in the same Deployment receives it over the controller's shared Sandbox watch on the API server. The Deployment's ServiceAccount agent-sandbox-controller is bound to both ClusterRoles; Pod, Service and PVC create/delete rights come from agent-sandbox-controller (agent-sandbox-controller-extensions has none).
- **4.** On takeover, the Sandbox reconciler asks the API server to patch the labels of the existing Pod (the pool label is removed, so sandbox-router's name index picks it up). When the sandbox is new, it creates the Pod.
- **5.** For a new sandbox the controller asks the API server to create the PVCs. Whether the claim may add volume claim templates depends on the template's volumeClaimTemplatesPolicy (default Disallowed; the example template uses Overrides, which replaces entries with the same name). On takeover the PVCs made for the warm sandbox are reused, so the controller skips this step.
