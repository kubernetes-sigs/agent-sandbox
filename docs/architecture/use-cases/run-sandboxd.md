# Using sandboxd for commands and files (through the router)

- **Trigger:** Message · HTTPS :443 · AI agent apps (programs using the Python or Go SDK) → Kubernetes API server (kube-apiserver)
- **Steps:** 3 · [Back to overview](../README.md)

The SDK reaches sandboxd (the upstream runtime daemon) in the Pod through a port-forward to a sandbox-router Pod, brokered by the API server.
Commands use gRPC (ProcessService, 9090); file reads and writes use REST (/v1/files, 8080).
Drawn: the router path (Python SandboxdRouterTunnel, Go ConnectivityRouterPortForward).
The SDK can also port-forward to the sandbox Pod directly (the Go SDK's default), which fails for gVisor or Kata Pods.
Commands run in sandboxd's container.
Counts are estimated.

**T** (Trigger) marks the call that starts this use case. The numbers 1, 2, … label the other calls; they are not necessarily the order in which the calls happen. The table below lists the same calls.

![Using sandboxd for commands and files (through the router)](diagrams/run-sandboxd.svg)

## Processing flow

| # | From → To | Title | Port |
|---|---|---|---|
| T | AI agent apps (programs using the Python or Go SDK) → Kubernetes API server (kube-apiserver) | Message trigger | 443 |
| 1 | Kubernetes API server (kube-apiserver) → `Deployment.sandbox-router`, `Service.sandbox-router-svc` | sandbox-router (port-forward, :8080) | 8080 |
| 2 | `Deployment.sandbox-router`, `Service.sandbox-router-svc` → Sandbox Pod (created by the controller) | sandboxd (:9090, gRPC ProcessService) | 9090 |
| 3 | `Deployment.sandbox-router`, `Service.sandbox-router-svc` → Sandbox Pod (created by the controller) | sandboxd (:8080, REST /v1/files) | 8080 |

- **T.** The SDK's router tunnel asks the API server for a port-forward to port 8080 of a sandbox-router Pod. Python runs kubectl port-forward svc/sandbox-router-svc; Go lists the EndpointSlices of sandbox-router-svc, picks a ready Pod, and opens a SPDY stream on its pods/portforward subresource. Commands and files then travel over this stream. Counts are estimated.
- **1.** The API server hands the stream to the kubelet on the router Pod's node, which connects it to port 8080 of that Pod. The SDK puts the Sandbox name and port in the gRPC metadata or the REST headers, and the router forwards gRPC over HTTP/2 (h2c) as is. The Python tunnel does not send X-Sandbox-Pod-IP by default, so the router finds the Pod from its cache (or DNS); the Go SDK sends it by default. ClusterRole sandbox-router lets the cache read Pods in all namespaces.
- **2.** It forwards Execute and ExecuteWithLimits (return the result at once), Start (streams output), and WriteStdin, SendSignal and ResizeTTY. gRPC requests are not retried, and --grpc-proxy-timeout defaults to 0 (no limit).
- **3.** It forwards file reads, writes, deletes, moves and copies. sandboxd's default root is /workspace. Because the router removes Authorization, the sandboxd token is sent in the X-Sandboxd-Token header.
