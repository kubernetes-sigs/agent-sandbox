# Stopping a sandbox at its scheduled time (shutdownTime)

- **Trigger:** State change · HTTPS :443 · `Deployment.agent-sandbox-controller` → Sandbox Pod (created by the controller)
- **Steps:** 0 · [Back to overview](../README.md)

When a Sandbox or SandboxClaim has a shutdownTime, the controller deletes the Pod and the Service once that time has passed.
Deletion happens on a later pass, so it can come a few seconds after the deadline.
With shutdownPolicy Delete it deletes the Sandbox (or claim) itself; with the default, Retain, it keeps the definition and marks it expired.
PVCs are garbage-collected when the Sandbox is deleted.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Stopping a sandbox at its scheduled time (shutdownTime)](diagrams/expire.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | `Deployment.agent-sandbox-controller` → Sandbox Pod (created by the controller) | State change trigger | 443 |

- **T.** The core controller schedules its next pass after the remaining time (at least 2 seconds). When the time comes, it sets Ready to False (SandboxExpired), then deletes the Pod and Service it owns. A claim's deadline is watched by the extensions controller: with Delete or DeleteForeground it deletes the claim, and with Retain it deletes only the Sandbox the claim owns. The example claim sets shutdownPolicy: Delete and has shutdownTime commented out. The deletes go through the API server (port 443).

No steps after the trigger.
