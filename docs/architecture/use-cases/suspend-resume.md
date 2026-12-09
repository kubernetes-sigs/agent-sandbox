# Suspending and resuming (operatingMode)

- **Trigger:** Message · HTTPS :443 · AI agent apps (programs using the Python or Go SDK) → Kubernetes API server (kube-apiserver)
- **Steps:** 2 · [Back to overview](../README.md)

The SDK's suspend and resume set the Sandbox's operatingMode to Suspended or Running through the API server; the change reaches the controller over its watch.
On Suspended the controller has the API server delete the Pod and keeps the PVCs and the Sandbox.
On Running it has the Pod recreated from the current podTemplate, reattaching the PVCs.
On GKE Standard with gVisor Pods and a Pod Snapshot policy, the recreated Pod can be restored from the latest snapshot.
Counts are estimated.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Suspending and resuming (operatingMode)](diagrams/suspend-resume.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | AI agent apps (programs using the Python or Go SDK) → Kubernetes API server (kube-apiserver) | Message trigger | 443 |
| 1 | Kubernetes API server (kube-apiserver) → `Deployment.agent-sandbox-controller` | Controller (the Sandbox reconciler's watch gets the change) | 443 |
| 2 | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | Delete the Pod on suspend, create it again on resume | 443 |

- **T.** The base Python and Go SDKs patch the Sandbox's spec.operatingMode on the API server (with the UID as a precondition) and wait for the Suspended or Ready condition; the Python SandboxWithSnapshotSupport overrides this, patching without the UID check and waiting on the Pod instead. kubectl patch can set the same field, but it does not check the UID or wait; use kubectl wait --for=condition=Suspended (or Ready) to confirm it. With the SDK the target is a Sandbox obtained through a claim.
- **1.** The Sandbox reconciler receives the change over the controller's watch on the API server (port 443). The Deployment's ServiceAccount agent-sandbox-controller is bound to both ClusterRoles; Pod, Service and PVC create/delete rights come from agent-sandbox-controller (agent-sandbox-controller-extensions has none). While suspended, Ready is False (reason SandboxSuspended) and the Suspended condition is set.
- **2.** When Suspended the controller asks the API server to delete the Pod it owns, and when Running to create it again from the current podTemplate. One suspend and resume makes two requests on the Pod. The PVCs are not deleted.
