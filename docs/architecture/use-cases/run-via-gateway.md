# Running a command through the Gateway and sandbox-router

- **Trigger:** Message · HTTP :80 · AI agent apps (programs using the Python or Go SDK) → `Gateway.external-http-gateway`
- **Steps:** 3 · [Back to overview](../README.md)

An app outside the cluster sends a command using the SDK's Gateway connection.
The request travels from the Gateway (in the example, a GKE external load balancer) through the HTTPRoute to the sandbox-router Service, and the router forwards it to the Pod IP given in the headers.
The Pod's HTTP server (in the example, /execute on port 8888) runs the command and returns the result.
This path is for the HTTP runtime; sandboxd uses another.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Running a command through the Gateway and sandbox-router](diagrams/run-via-gateway.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | AI agent apps (programs using the Python or Go SDK) → `Gateway.external-http-gateway` | Message trigger | 80 |
| 1 | `Gateway.external-http-gateway` → `HTTPRoute.sandbox-router-route` | HTTPRoute (/ to sandbox-router-svc) | 8080 |
| 2 | `HTTPRoute.sandbox-router-route` → `Deployment.sandbox-router`, `Service.sandbox-router-svc`, `NetworkPolicy.sandbox-router`, `ClusterRole.sandbox-router` | sandbox-router (:8080) | 8080 |
| 3 | `Deployment.sandbox-router`, `Service.sandbox-router-svc`, `NetworkPolicy.sandbox-router`, `ClusterRole.sandbox-router` → Sandbox Pod (created by the controller) | Sandbox Pod (:8888, POST /execute) | 8888 |

- **T.** The SDK waits until the IP address of the Gateway (external-http-gateway) appears in its status, then sends POST execute over HTTP (port 80) to that address. It sends the X-Sandbox-ID, X-Sandbox-Namespace and X-Sandbox-Port (default 8888) headers, plus X-Sandbox-Pod-IP when it can read the Pod IP from the Sandbox status on the API server. The gatewayClassName is a GKE example (it creates a GKE external load balancer).
- **1.** The Gateway routes by the rules of the HTTPRoute sandbox-router-route. It has one rule, which sends every request under / to port 8080 of the Service sandbox-router-svc. The GKE example also has a HealthCheckPolicy that checks the router's /healthz.
- **2.** Received on 8080 of sandbox-router-svc (ClusterIP). Two replicas; default --authz-mode=allow-all checks no caller. The NetworkPolicy admits Pods from all namespaces, but per the upstream note, L7 load balancers that send straight to Pod IPs match no namespaceSelector and need an ipBlock rule. A GKE Gateway does this (per GKE): add its ranges, health checks included. For its cache, ClusterRole sandbox-router reads Pods cluster-wide. A PDB keeps one replica; Host and Authorization are stripped.
- **3.** When the SDK can read the Pod IP from the Sandbox status, it sends X-Sandbox-Pod-IP and the router dials that IP directly. Without it (e.g. curl), it uses its cache (--cache-enabled=true, Pods labeled sandbox-name-hash), then DNS &lt;name&gt;.&lt;namespace&gt;.svc.cluster.local. A Sandbox without spec.service: true has no Service, so DNS fails (none of the examples set it). Dials are retried 3 times; timeout 180 s. The template's NetworkPolicy admits ingress only from the router.
