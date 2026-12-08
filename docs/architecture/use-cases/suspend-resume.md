# Suspending and resuming (operatingMode)

- **Trigger:** Message · HTTPS :443 · AI agent apps (programs using the Python or Go SDK) → `Sandbox.hello-world`
- **Steps:** 2 · [Back to overview](../README.md)

The SDK's suspend and resume set the Sandbox's operatingMode to Suspended and Running.
When it is Suspended, the controller deletes the Pod and keeps the PVCs and the Sandbox.
When it is set back to Running, the controller recreates the Pod from the current podTemplate and reattaches the PVCs.
On a GKE Standard cluster with gVisor Pods and a Pod Snapshot policy, the recreated Pod can be restored from the latest snapshot.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Suspending and resuming (operatingMode)](diagrams/suspend-resume.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | AI agent apps (programs using the Python or Go SDK) → `Sandbox.hello-world` | Message trigger | 443 |
| 1 | `Sandbox.hello-world` → `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` | Controller (receives the operatingMode) | 443 |
| 2 | `Deployment.agent-sandbox-controller`, `ClusterRole.agent-sandbox-controller` → Sandbox Pod (created by the controller) | Pod (deleted on suspend, recreated on resume) | 443 |

- **T.** The SDK patches the Sandbox's spec.operatingMode (with the UID as a precondition) and waits for the Suspended or Ready condition. kubectl patch can set the same field, but it does not check the UID or wait; use kubectl wait --for=condition=Suspended (or Ready) to see the change finish. With the SDK the target is a Sandbox obtained through a claim; the diagram uses the hello-world example as the destination.
- **1.** It receives the Sandbox change from its watch. While suspended, Ready is False (reason SandboxSuspended) and the Suspended condition is set.
- **2.** When Suspended it deletes the Pod it owns, and when Running it recreates it. One suspend and resume makes two requests on the Pod. The PVCs are not deleted. Objects are created and deleted through the Kubernetes API server.
