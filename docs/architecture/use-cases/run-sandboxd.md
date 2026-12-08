# Using sandboxd for commands and files (through the router)

- **Trigger:** Message · GRPC :8080 · AI agent apps (programs using the Python or Go SDK) → `Deployment.sandbox-router`, `Service.sandbox-router-svc`, `NetworkPolicy.sandbox-router`, `ClusterRole.sandbox-router`
- **Steps:** 2 · [Back to overview](../README.md)

The SDK connects through the router to sandboxd (the upstream runtime daemon) in the Pod.
Commands go over gRPC (ProcessService on port 9090), and file reads and writes over REST (/v1/files on port 8080).
The diagram shows the router path (Python SandboxdRouterTunnel, Go ConnectivityRouterPortForward).
The SDK can also reach the Pod directly (the Go SDK's default is a port-forward to the Pod), which fails for gVisor or Kata Pods.
Commands run in sandboxd's container.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Using sandboxd for commands and files (through the router)](diagrams/run-sandboxd.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | AI agent apps (programs using the Python or Go SDK) → `Deployment.sandbox-router`, `Service.sandbox-router-svc`, `NetworkPolicy.sandbox-router`, `ClusterRole.sandbox-router` | Message trigger | 8080 |
| 1 | `Deployment.sandbox-router`, `Service.sandbox-router-svc`, `NetworkPolicy.sandbox-router`, `ClusterRole.sandbox-router` → Sandbox Pod (created by the controller) | sandboxd (:9090, gRPC ProcessService) | 9090 |
| 2 | `Deployment.sandbox-router`, `Service.sandbox-router-svc`, `NetworkPolicy.sandbox-router`, `ClusterRole.sandbox-router` → Sandbox Pod (created by the controller) | sandboxd (:8080, REST /v1/files) | 8080 |

- **T.** The SDK's router tunnel (kubectl port-forward in Python, a SPDY port-forward in Go). It connects to port 8080 of sandbox-router-svc and puts the Sandbox name and port in the gRPC metadata or the REST headers. The router forwards gRPC over HTTP/2 (h2c) as is. The Python tunnel does not send X-Sandbox-Pod-IP by default, so the router finds the Pod from its cache (or DNS); the Go SDK sends it by default.
- **1.** It forwards Execute and ExecuteWithLimits (return the result at once), Start (streams output), and WriteStdin, SendSignal and ResizeTTY. gRPC requests are not retried, and --grpc-proxy-timeout defaults to 0 (no limit).
- **2.** It forwards file reads, writes, deletes, moves and copies. sandboxd's default root is /workspace. Because the router removes Authorization, the sandboxd token is sent in the X-Sandboxd-Token header.
