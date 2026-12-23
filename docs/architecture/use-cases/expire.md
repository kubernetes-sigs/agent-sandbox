# Stopping a sandbox at its scheduled time (shutdownTime)

- **Trigger:** State change · HTTPS :443 · `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver)
- **Steps:** 0 · [Back to overview](../README.md)

After a Sandbox's shutdownTime, the controller has the API server delete its Pod and Service.
Deletion is requested in a later pass, so it comes after the deadline with no fixed upper bound.
shutdownPolicy Delete also deletes the Sandbox; the default, Retain, keeps it, marked expired.
For a SandboxClaim, Retain deletes only its Sandbox and Delete deletes the claim.
By default, PVCs made from volumeClaimTemplates are deleted with the Sandbox; with persistentVolumeClaimRetentionPolicy.whenDeleted set to Retain they stay.
A PVC that already existed also stays unless the Sandbox has adopted it.
Under Delete, the controller adopts an unowned PVC named &lt;template name&gt;-&lt;Sandbox name&gt; if it carries the label agents.x-k8s.io/adoptable: "true" or this Sandbox's sandbox-name-hash label, and that PVC is then deleted with the Sandbox.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Stopping a sandbox at its scheduled time (shutdownTime)](diagrams/expire.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | `Deployment.agent-sandbox-controller` → Kubernetes API server (kube-apiserver) | State change trigger | 443 |

- **T.** The core controller schedules its next pass for the deadline (at least 2 s ahead). The first pass after it sets Ready to False (SandboxExpired); the next asks the API server to delete the Pod and Service it owns, and with shutdownPolicy Delete the Sandbox too. A claim's deadline is handled by the claim reconciler (extensions): Delete or DeleteForeground deletes the claim; Retain deletes only the Sandbox the claim owns. The example claim has shutdownPolicy: Delete and shutdownTime commented out.

No steps after the trigger.
