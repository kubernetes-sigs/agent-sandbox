# Running a command through the Gateway and sandbox-router

- **Trigger:** Message · HTTP :80 · AI agent apps (programs using the Python or Go SDK) → `Gateway.external-http-gateway`
- **Steps:** 2 · [Back to overview](../README.md)

An app outside the cluster sends a command using the SDK's Gateway connection.
The Gateway forwards it to the sandbox-router Service by the rule of the HTTPRoute sandbox-router-route, and the router sends it to the Pod IP in X-Sandbox-Pod-IP or, without that header, finds the Pod through its cache or DNS.
The Pod's HTTP server (in the example, /execute on port 8888) runs the command and returns the result.
This path is for the HTTP runtime; sandboxd uses another.
Counts are estimated.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Running a command through the Gateway and sandbox-router](diagrams/run-via-gateway.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | AI agent apps (programs using the Python or Go SDK) → `Gateway.external-http-gateway` | Message trigger | 80 |
| 1 | `Gateway.external-http-gateway` → `Deployment.sandbox-router`, `Service.sandbox-router-svc` | sandbox-router (:8080) | 8080 |
| 2 | `Deployment.sandbox-router`, `Service.sandbox-router-svc` → Sandbox Pod (created by the controller) | Sandbox Pod (:8888, POST /execute) | 8888 |

- **T.** The SDK waits until the IP address of the Gateway (external-http-gateway) appears in its status, then sends POST execute over HTTP (port 80) to that address. It sends the X-Sandbox-ID, X-Sandbox-Namespace and X-Sandbox-Port (default 8888) headers, plus X-Sandbox-Pod-IP when it can read the Pod IP from the Sandbox status on the API server. The Go SDK omits it with DisablePodIPRouting. The gatewayClassName is a GKE example (it creates a GKE external load balancer). Counts are estimated.
- **1.** Per the HTTPRoute sandbox-router-route, requests under / go to sandbox-router-svc:8080 (ClusterIP); the GKE example also has a HealthCheckPolicy checking the router's /healthz. Two replicas; default --authz-mode=allow-all checks no caller. Its NetworkPolicy admits Pods in all namespaces; per the upstream note, L7 load balancers sending straight to Pod IPs, like a GKE Gateway (per GKE), need an ipBlock rule, health checks included. A PDB keeps one replica; Host and Authorization are stripped.
- **2.** With X-Sandbox-Pod-IP, the router dials that IP. Without it (e.g. curl, or the Go SDK with DisablePodIPRouting), it uses its cache (--cache-enabled=true), then DNS &lt;name&gt;.&lt;namespace&gt;.svc.&lt;cluster domain&gt;, which fails for a new Sandbox without spec.service: true (no example sets it). 3 retries; timeout 180 s. A Managed template's default NetworkPolicy admits ingress only from the router; a custom networkPolicy replaces it, and Unmanaged templates and Sandboxes without a template have none.
