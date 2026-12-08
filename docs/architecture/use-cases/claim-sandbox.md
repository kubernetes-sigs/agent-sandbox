# Getting a sandbox with a SandboxClaim (extensions)

- **Trigger:** Message · HTTPS :443 · AI agent apps (programs using the Python or Go SDK) → `SandboxClaim.my-secure-sandbox`
- **Steps:** 4 · [Back to overview](../README.md)

An agent app creates a SandboxClaim with the SDK; the extensions controller gives it a warm Sandbox.
If there is none, or the claim sets env vars or volumeClaimTemplates, it creates a new Sandbox from the template, which must allow those (envVarsInjectionPolicy, volumeClaimTemplatesPolicy; Disallowed by default) or the claim is rejected.
The core controller creates the Pod and PVCs.
The example claim sets volumeClaimTemplates, so it gets a new Sandbox.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Getting a sandbox with a SandboxClaim (extensions)](diagrams/claim-sandbox.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | AI agent apps (programs using the Python or Go SDK) → `SandboxClaim.my-secure-sandbox` | Message trigger | 443 |
| 1 | `SandboxClaim.my-secure-sandbox` → `ClusterRole.agent-sandbox-controller-extensions` | Extensions controller (takes over or creates a Sandbox) | 443 |
| 2 | `ClusterRole.agent-sandbox-controller-extensions` → `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` | Core controller (receives the new Sandbox) | 443 |
| 3 | `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` → Sandbox Pod (created by the controller) | Pod (relabeled on takeover, created when new) | 443 |
| 4 | `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` → Sandbox PVCs (created by the controller) | PVCs (only when created new) | 443 |

- **T.** The SDK creates a SandboxClaim (pointing to the pool with warmPoolRef) on the API server and waits until it is Ready: the Python SDK watches the claim's Ready condition, and the Go SDK reads the Sandbox name from the claim and waits for the Sandbox's Ready condition.
- **1.** It prefers a Ready warm candidate (otherwise one that has a Pod IP but is not yet Ready), removes the pool's labels and makes the claim its owner (the name is kept). If the only candidates have no Pod IP yet, it waits up to 2 seconds, retrying every 100 ms; otherwise it creates a Sandbox from the template with the claim's name. It writes status.sandbox and the Ready condition. It uses the ClusterRole agent-sandbox-controller-extensions.
- **2.** The claim controller only handles the Sandbox object (it creates one, or rewrites the labels and owner of the warm Sandbox it takes over). The core controller receives it from its watch; for a new one it creates the Pod and PVCs, and on takeover it relabels the existing Pod, using the core ClusterRole agent-sandbox-controller (the extensions ClusterRole cannot create or delete Pods and has no PVC permissions). Both run in the same Deployment.
- **3.** On takeover, the Sandbox reconciler rewrites the labels of the existing Pod (the pool label is removed, so sandbox-router's name index picks it up). When the sandbox is new, it creates the Pod. Objects are created and deleted through the Kubernetes API server.
- **4.** PVCs are created only for a new sandbox. Whether the claim may add volume claim templates depends on the template's volumeClaimTemplatesPolicy (default Disallowed; the example template uses Overrides, which replaces entries with the same name). On takeover the PVCs made for the warm sandbox are reused, so the minimum ratio is 0. Objects are created and deleted through the Kubernetes API server.
