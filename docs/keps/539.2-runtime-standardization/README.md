# KEP-539.2: Standardizing Sandbox Runtime Interfaces

**Authors:** @barney-s, @Oneimu, @Sean-790761

<!--
TOC is auto-generated via `make toc-update`.
-->

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [Why Standardize Runtime Interfaces?](#why-standardize-runtime-interfaces)
  - [The SDK Angle](#the-sdk-angle)
  - [Proposed Methods and Capabilities](#proposed-methods-and-capabilities)
    - [Core Execution](#core-execution)
    - [Filesystem Operations](#filesystem-operations)
    - [Stateful Code Interpretation (Jupyter)](#stateful-code-interpretation-jupyter)
  - [Choosing Between REST and gRPC](#choosing-between-rest-and-grpc)
    - [Option 1: OpenAPI / REST](#option-1-openapi--rest)
    - [Option 2: gRPC / Protobuf](#option-2-grpc--protobuf)
  - [Should We Support Both?](#should-we-support-both)
  - [Concrete Implementation: <code>sandboxd</code> Hybrid gRPC/REST Architecture](#concrete-implementation-sandboxd-hybrid-grpcrest-architecture)
    - [Process Service (<code>:9090</code> gRPC)](#process-service-9090-grpc)
    - [Filesystem Service (<code>:8080</code> REST/OpenAPI)](#filesystem-service-8080-restopenapi)
    - [Runtime Probes &amp; Metadata](#runtime-probes--metadata)
    - [Breaking Changes vs. Existing <code>python-runtime</code>](#breaking-changes-vs-existing-python-runtime)
      - [Endpoint Surface Changes](#endpoint-surface-changes)
      - [Wire Format Changes (<code>FileEntry</code>)](#wire-format-changes-fileentry)
    - [Default Runtime and Deprecation Plan](#default-runtime-and-deprecation-plan)
      - [Target Defaults](#target-defaults)
      - [Prerequisites](#prerequisites)
      - [Rollout and Removal](#rollout-and-removal)
      - [User Migration and Transport Compatibility](#user-migration-and-transport-compatibility)
    - [Security Considerations](#security-considerations)
- [Conformance](#conformance)
  - [1. Protocol Adherence](#1-protocol-adherence)
  - [2. Conformance Levels](#2-conformance-levels)
  - [3. Automated Conformance Testing](#3-automated-conformance-testing)
  - [4. Cross-SDK Client Contract](#4-cross-sdk-client-contract)
- [High-Level Design](#high-level-design)
- [Scalability](#scalability)
- [Extensions](#extensions)
  - [Reusable Sandboxes (Setup &amp; Cleanup)](#reusable-sandboxes-setup--cleanup)
    - [Implementation Considerations for Reusability](#implementation-considerations-for-reusability)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

This KEP proposes the standardization of the interaction interface between AI agent client SDKs and the isolated sandbox runtimes managed by `agent-sandbox`. We explore two primary paradigms for this interface: a RESTful API defined by OpenAPI (inspired by Alibaba's OpenSandbox) and a gRPC-based protocol defined by Protobuf (inspired by E2B's `envd`). We also propose a standard set of methods to support, including first-class support for Jupyter kernels. It also establishes `sandboxd` as the default runtime and defines the deprecation path for the legacy `python-runtime`.

## Motivation

Currently, `agent-sandbox` provides a flexible Kubernetes controller for managing sandbox lifecycles (Pods, PVCs, Warm Pools), but the interface *inside* the sandbox for executing commands and managing files is not standardized. Our current examples use a simple FastAPI HTTP server, while industry alternatives like E2B use highly optimized gRPC daemons (`envd`).

As the project evolves, standardizing this interface is critical for:
1. **SDK Compatibility:** Allowing a single SDK to talk to different sandbox runtimes seamlessly.
2. **Vendor Neutrality:** Ensuring users are not locked into a specific runtime implementation.
3. **Feature Completeness:** Defining a baseline of capabilities (like file watching and Jupyter integration) that all compliant runtimes should support.

### Goals
- Define a standard set of methods for sandbox interaction.
- Compare REST/OpenAPI and gRPC/Protobuf paradigms for this interface.
- Propose a path forward for standardization in `agent-sandbox`.
- Make `sandboxd` the default runtime across SDKs and reference templates, and define a deprecation path for `python-runtime`.

### Non-Goals
- Mandating a specific isolation technology (e.g., gVisor vs Firecracker).
- Implementing the full standardization in this KEP.
- Designing per-SDK TLS options or Gateway API deployment manifests (tracked separately).
- Defining the cross-SDK client contract and client conformance suite (tracked in [#1785](https://github.com/kubernetes-sigs/agent-sandbox/issues/1785)).

## Proposal

### Why Standardize Runtime Interfaces?

Standardizing the runtime interface decouples the AI agent's logic from the infrastructure. An agent should be able to say "run this code" or "read this file" without caring whether the sandbox is a local Docker container, a secure gVisor pod on GKE, or a Firecracker microVM. Standardization enables:
- **Interoperability:** Different vendors can build compliant runtimes.
- **Rich Ecosystem:** Community-contributed extensions can rely on a stable API contract.

### The SDK Angle

The SDK is the primary interface for agent developers. A standardized runtime interface allows us to build robust, feature-rich SDKs in multiple languages (Python, Go, JS) that remain consistent. It also allows us to mimic popular industry APIs (like E2B) to ease migration, while maintaining a distinct, open-source backend.

### Proposed Methods and Capabilities

We propose supporting the following core capabilities, divided into functional areas:

#### Core Execution
- `Run(command string) -> Result`: Execute a shell command.
- `Kill(sessionId string)`: Terminate a running process.
- `StreamOutput(sessionId string) -> Stream`: Real-time streaming of `stdout`/`stderr`.
- `StreamInput(sessionId string, data bytes)`: Sending input to a running process (`stdin`).

#### Filesystem Operations
- `Write(path string, content bytes)`: Upload/write a file.
- `Read(path string) -> bytes`: Download/read a file.
- `List(path string) -> []FileEntry`: List directory contents with metadata.
- `Stat(path string) -> FileMetadata`: Get file details.
- `Watch(path string) -> Stream[WatchEvent]`: Subscribe to real-time filesystem changes (crucial for workspace syncing).

#### Stateful Code Interpretation (Jupyter)
Unlike raw process execution, AI agents frequently need to execute Python snippets in a shared, stateful context. We propose first-class support for:
- `CreateContext() -> ContextId`: Initialize a stateful execution session (e.g., attaching to a Jupyter kernel).
- `ExecuteCode(ContextId, code string) -> ExecutionResult`: Run code within that context and return rich outputs (text, images, charts).




### Choosing Between REST and gRPC

#### Option 1: OpenAPI / REST
Inspired by Alibaba's OpenSandbox, this approach uses standard HTTP methods and JSON payloads.

* **Pros:**
    * **Simplicity:** Easy to understand, debug, and inspect. Requires no special gRPC toolchains, making it accessible to any developer familiar with HTTP.
    * **Universal Multi-Language Support:** Easy to generate clients in any programming language from the OpenAPI spec.
    * **Ecosystem Fit:** Fits naturally into standard web hooks and tool-calling patterns of LLMs and popular agent frameworks.
    * **Eliminating "Environment Drift":** A strict OpenAPI contract ensures that the runtime behavior is consistent across environments.
    * **Enterprise Security and Observability:** HTTP traffic is easy to inspect, log, and secure using standard enterprise tools (JWT, OIDC, standard reverse proxies).
* **Cons:**
    * **Performance:** Higher overhead for rapid, small payload executions.
    * **Streaming:** SSE or WebSockets are required for streaming, which can be less robust than native gRPC streams.

#### Option 2: gRPC / Protobuf
Inspired by E2B's `envd`, this approach uses a binary protocol over HTTP/2.

* **Pros:**
    * **High Performance:** Binary serialization and multiplexing offer ultra-low latency.
    * **Native Streaming:** Excellent support for bi-directional streaming (ideal for interactive terminals and file watching).
* **Cons:**
    * **Complexity:** Requires Protobuf toolchains and generated code, raising the barrier to entry for simple integrations.
    * **Inspectability:** Binary traffic is harder to inspect and debug without specialized tools.


### Should We Support Both?

**We propose a hybrid or pluggable approach rather than strictly choosing one.**

1. **Protocol-First Definition:** We should define the *capabilities* and *data models* abstractly.
2. **Pluggable Transports:** 
   * We can provide an **OpenAPI/REST** interface as the default, high-compatibility entry point for most users and languages.
   * We can support a **gRPC** interface for performance-critical workloads or when advanced streaming (like `Watch` or interactive PTY) is required.
3. **Sidecar Model:** By using a sidecar model in our Kubernetes Pods, users could choose to inject an `execd` (REST) sidecar or an `envd` (gRPC) sidecar depending on their SDK and performance needs, while keeping the underlying `agent-sandbox` CRD management identical.

### Concrete Implementation: `sandboxd` Hybrid gRPC/REST Architecture

To realize the hybrid model described above without forcing users to choose between two separate binaries (`execd` vs `envd`), we propose a unified portable daemon called **`sandboxd`** that serves both protocols from explicit, dedicated ports in whichever container hosts the daemon:

```text
sandboxd (runtime daemon)
├── gRPC  :9090  →  ProcessService & FileWatcherService (streaming process I/O & directory watch)
└── HTTP  :8080  →  FilesystemService                   (stateless file operations & runtime probes)
```

`sandboxd` can be the Sandbox's dedicated runtime container or can be injected into an existing application image. A separate sidecar is also possible, but commands run inside that sidecar and cannot use binaries from neighboring containers; containers share the pod network and mounted volumes, not their root filesystems.

Both ports bind to `0.0.0.0` by default, so clients with pod-network access can reach them through the Pod IP or a Service. Deployments must provide pod isolation and NetworkPolicy; use `--listen-host=127.0.0.1` when loopback-only access is required. The Go `sandbox-router` (v1.0.9+) proxies REST, native gRPC, and gRPC-Web to `sandboxd`. The legacy Python `sandbox-router` proxies HTTP/1.1 only and cannot carry gRPC.

Workload-local or custom clients may use environment variables such as the following to configure their own endpoint discovery:

```bash
SANDBOXD_GRPC_ADDR=localhost:9090
SANDBOXD_REST_ADDR=localhost:8080
```

These variables are a convention for application code, not an automatic SDK switch. Supported SDKs configure runtime and connectivity through client options instead.

#### Process Service (`:9090` gRPC)
Defined in `packages/sandboxd/spec/process/v1/process.proto`.

gRPC is selected for process management because `Start` is a long-lived server-streaming RPC — `stdout` and `stderr` flow continuously from the server until the process exits. Client input is handled separately via unary `WriteStdin`. HTTP/1.1 cannot model this cleanly.

| RPC | Type | Purpose |
|---|---|---|
| `Start` | Server stream | Run a command, stream `stdout`/`stderr` in real time until `ExitEvent` (optional PTY) |
| `Execute` | Unary | Run a command synchronously, return `stdout`/`stderr`/`exit_code` atomically on exit |
| `ExecuteWithLimits` | Unary | Run a command synchronously with time and output byte limits, returning explicit termination and truncation outcomes |
| `WriteStdin` | Unary | Send `stdin` bytes or `EOF` to a running process |
| `SendSignal` | Unary | Deliver a POSIX signal (`SIGINT`, `SIGTERM`, `SIGKILL`); errors returned via gRPC status |
| `ResizeTTY` | Unary | Resize the pseudo-terminal window (`cols`, `rows`) |

The same gRPC listener also serves the optional `FileWatcherService.WatchDir` server-streaming RPC (`packages/sandboxd/spec/watcher/v1/watcher.proto`) for real-time directory change events.

#### Filesystem Service (`:8080` REST/OpenAPI)
Defined in `packages/sandboxd/spec/filesystem/v1/filesystem.yaml`.

REST is selected for filesystem operations because every operation is a simple request/response with a file payload — standard HTTP semantics (`GET`, `PUT`, `DELETE`) map naturally, avoiding base64 protobuf serialization wrapper overhead on large binary transfers. Any standard HTTP client works without generated stubs.

| Method | Endpoint | Purpose |
|---|---|---|
| `GET` | `/v1/files/{path}` | Returns `application/octet-stream` for files or `application/json` (`DirectoryListing`) for directories (supports `stat=true`, `recursive=true`, `max_depth`, and `type`) |
| `HEAD` | `/v1/files/{path}` | Check existence and retrieve metadata without transferring the body; `200` if exists, `404` if absent |
| `PUT` | `/v1/files/{path}` | Write file (`octet-stream` or `multipart/form-data`), auto-creating parent dirs (supports `mode`, `append=true`, `type=directory`, `If-None-Match: *`, and `extract=tar`) |
| `DELETE` | `/v1/files/{path}` | Remove file or directory (supports `recursive=true` for `rm -rf` behavior) |
| `POST` | `/v1/files/{path}:move` | Move or rename a file or directory to `destination` |
| `POST` | `/v1/files/{path}:copy` | Copy a file or directory recursively to `destination` |
| `GET` | `/v1/health` | Liveness/readiness probe for Kubernetes (`200 OK` / `503 Service Unavailable`) |
| `GET` | `/v1/metadata` | Workload-scoped environment variables injected by the orchestrator (e.g. sandbox ID, workspace path) |

For full v1 semantics, flags, and error codes, see [`packages/sandboxd/USER_GUIDE.md`](../../../packages/sandboxd/USER_GUIDE.md) and [`packages/sandboxd/spec/`](../../../packages/sandboxd/spec/).

#### Runtime Probes & Metadata
- **`/v1/health`** is required for Kubernetes liveness and readiness probes. It returns `200 OK` (`{"status": "ok"}`) when ready to accept traffic and **`503 Service Unavailable`** when degraded or during shutdown. HTTP is chosen over gRPC probes for broader compatibility — while Kubernetes has supported native gRPC probes since v1.24, HTTP probes work across all supported Kubernetes versions and require no additional probe configuration.
- **`/v1/metadata`** exposes workload-scoped environment variables injected by the orchestrator at pod creation time (e.g., sandbox ID, workspace path). It must never carry orchestrator credentials or Kubernetes API tokens — those must be kept outside the sandbox network namespace entirely.

#### Breaking Changes vs. Existing `python-runtime`
The `sandboxd` wire protocol is incompatible with the unversioned `python-runtime` API (`POST /upload`, `GET /download/...`, `GET /list/...`). Supported SDKs hide these wire differences behind their client APIs, and the [Default Runtime and Deprecation Plan](#default-runtime-and-deprecation-plan) stages the default switch so existing clients can opt back into `python-runtime` during the transition window. Custom HTTP clients migrating directly to `sandboxd` must account for the endpoint and wire-format differences below.

##### Endpoint Surface Changes
| Existing (`python-runtime`) | New (`sandboxd`) | Notes |
|---|---|---|
| `POST /upload` | `PUT /v1/files/{path}` | Method changed to `PUT` (idempotent); full relative paths supported; accepts both `octet-stream` and `multipart/form-data`; supports `mode` parameter validated by `^0[0-7]{3}$`. |
| `GET /download/{path}` | `GET /v1/files/{path}` | Renamed and versioned (`/v1/`). Returns `application/octet-stream`. |
| `GET /list/{path}` | `GET /v1/files/{path}` | Merged into single endpoint; server returns `application/json` for directories and `application/octet-stream` for files. |
| `GET /exists/{path}` | `HEAD /v1/files/{path}` | No dedicated endpoint; `200` means exists, `404` means absent. `HEAD` avoids transferring the file body. |
| — | `DELETE /v1/files/{path}` | New — not available in existing `python-runtime` API. |

##### Wire Format Changes (`FileEntry`)
| Field | Existing (`python-runtime`) | New (`sandboxd`) | Impact |
|---|---|---|---|
| `mod_time` | `float64` (Unix epoch) | **Removed** | **Breaking** — existing decoders will silently receive zero values. |
| `modified_at` | — | `string` (RFC 3339) | New field — ISO 8601 formatted timestamp. |
| `mode` | — | `string` (octal, e.g. `"0644"`) | New optional field — octal permission bits. |
| `name` | `string` | `string` | Unchanged. |
| `type` | `"file"` \| `"directory"` | `"file"` \| `"directory"` | Unchanged. Note: Symlinks are resolved by `SanitizePath` (`EvalSymlinks`) before listing, so `"symlink"` is never returned on the wire. |
| `size` | `int64` | `int64` | Unchanged. |

#### Default Runtime and Deprecation Plan

This amendment makes `sandboxd` the default runtime across SDKs and reference templates, and defines a staged deprecation path for the legacy `python-runtime` and Python `sandbox-router` (tracked in [#2457](https://github.com/kubernetes-sigs/agent-sandbox/issues/2457)).

##### Target Defaults
- **Runtime:** The Go, Python, and TypeScript SDKs default to `sandboxd`.
- **Connectivity:** All three SDKs default to `router-port-forward` through the Go `sandbox-router` (`v1.0.9+`). This reaches standard, Kata, and gVisor pods out of the box and matches the legacy local-tunnel workflow.
- **Packaging:** Python (`grpcio`, `protobuf`) and TypeScript (`@bufbuild/protobuf`, `@connectrpc/*`) move their gRPC packages from optional dependencies to default dependencies so default installs can execute commands on `sandboxd`.
- **Reference images and execution limit:** The minimal `sandboxd` image remains available for non-Python workloads. For default reference templates, the project publishes a Python-ready `sandboxd` image rooted at `/workspace` that includes the Python and data-science packages from `python-runtime-sandbox`. The `sandboxd` CLI keeps `--execute-default-time-limit=0`, while official reference templates set `--execute-default-time-limit=300s` to match legacy `SANDBOX_EXEC_TIMEOUT_SECONDS=300`.

##### Prerequisites
The following work must land before the SDK defaults switch to `sandboxd`:
- **External router access:** Add `gateway` and `direct-router` support for `sandboxd` with TLS, mTLS, and router authentication across the Go, Python, and TypeScript SDKs.
- **SDK parity and diagnostics:** Add `ExecuteWithLimits` support to Go and TypeScript `Run` calls, and return actionable errors when a `sandboxd` client connects to a legacy `:8888` pod or vice versa.
- **Ecosystem migration:** Migrate official integrations (`clients/integrations/`), quickstarts, examples, default e2e suites, and router deployment docs to `sandboxd` and the Go `sandbox-router`.

##### Rollout and Removal
1. **Deprecation release (at least one minor release):** Deprecate `python-runtime` and the legacy Python `sandbox-router` in release notes, publish a migration guide, and emit deprecation warnings in the Go and Python SDKs. Existing defaults stay unchanged.
2. **Default switch (at least one minor release, after prerequisites land):** Switch the Go and Python SDK defaults to `sandboxd`, and align all three SDKs to `router-port-forward`. Keep explicit legacy opt-outs (`Options.Runtime = RuntimeLegacyPython` in Go; legacy connection configs such as `SandboxLocalTunnelConnectionConfig` in Python) emitting deprecation warnings throughout this transition window.
3. **Removal:** Remove `examples/python-runtime-sandbox`, its published container image, the legacy Python `sandbox-router`, legacy SDK HTTP paths and opt-outs, and legacy e2e suites.

##### User Migration and Transport Compatibility
Before migrating an existing deployment to `sandboxd`, update three things:
- **Router:** Upgrade to Go `sandbox-router` `v1.0.9+` before using `router-port-forward`. The legacy Python router cannot proxy gRPC.
- **Workspace path:** Move volume mounts, `workingDir`, and scripts from `/app` (`python-runtime-sandbox`) to `/workspace` (`sandboxd`).
- **Custom HTTP clients:** Map legacy HTTP endpoints using the [Endpoint Surface Changes](#endpoint-surface-changes) and [Wire Format Changes](#wire-format-changes-fileentry) tables above. SDK users do not need wire-level changes.

| Transport | `sandboxd` | Legacy `python-runtime` | Notes |
| --- | --- | --- | --- |
| `router-port-forward` (default) | Supported | N/A | Requires Go `sandbox-router` `v1.0.9+`. Legacy `port-forward` already tunnels through `sandbox-router`. |
| `port-forward` | Supported | Supported | Targets the sandbox pod for `sandboxd` (cannot reach Kata or gVisor); targets `sandbox-router` for legacy `python-runtime`. |
| `gateway` | Planned (prerequisite) | Supported | External `sandbox-router` via Gateway API (TLS, mTLS, router auth). |
| `direct-router` | Planned (prerequisite) | Supported | Direct `sandbox-router` URL (TLS, mTLS, router auth). |
| `in-cluster-service` | Supported | Supported | Dials the headless Service FQDN (`spec.service: true`). Requires NetworkPolicy ingress from the caller. |
| `in-cluster-pod-ip` | Supported | Supported | Dials the pod IP directly. Requires NetworkPolicy ingress from the caller. |

#### Security Considerations
- **Network Containment:** Both ports (`:8080`, `:9090`) bind to `0.0.0.0` by default and are reachable on the pod network. Deployments must restrict access with pod isolation and NetworkPolicy, or set `--listen-host=127.0.0.1` for loopback-only access. Never expose either port directly to an untrusted public network.
- **Transport Authentication:** `sandboxd` does not terminate TLS. Client authentication is optional and disabled by default; `--auth-token-sha256` or `--auth-token-file` enables bearer token validation on REST (except `/v1/health`) and gRPC (`Authorization: Bearer <token>`, or `X-Sandboxd-Token` when routing through `sandbox-router`, which strips `Authorization`). Pod port-forward access is authorized by the Kubernetes API server; pod-network and external access must still be protected by NetworkPolicy, TLS at a Gateway or router boundary, or a service mesh.
- **`/v1/metadata` & Untrusted Code:** The sandbox executes untrusted agent code which can query `/v1/metadata` via local loopback. Therefore, `/v1/metadata` must only expose non-sensitive workload configuration (sandbox ID, workspace path, resource limits). Orchestrator credentials, Kubernetes API tokens, and cloud provider keys must **never** be placed in `/v1/metadata`.
- **Path Traversal Protection:** All file paths received on `/v1/files/{path}` are processed through `SanitizePath`. For existing paths (reads, deletes, lists), `filepath.EvalSymlinks` resolves symlinks and verifies the canonical path resides under the sandbox root (`/workspace`). For new files (writes), `filepath.Clean` is applied lexically to the path and `filepath.EvalSymlinks` is applied to the parent directory to verify it does not escape the sandbox root. Traversal attempts (`../`) are rejected with `403 Forbidden`.

## Conformance

To ensure ecosystem interoperability, we propose a formal conformance definition for third-party runtimes. A runtime is considered "Agent Sandbox Compliant" if it meets the following criteria:

### 1. Protocol Adherence
- The runtime MUST implement all mandatory endpoints/methods defined in the official `agent-sandbox` OpenAPI or Protobuf specifications.
- Error codes and response formats MUST strictly match the spec.

### 2. Conformance Levels
To allow for lightweight or specialized runtimes, we propose tiered conformance:
- **Core Conformance:** Must support all methods in **Core Execution** and **Filesystem Operations** (except `Watch`). This is the minimum requirement.
- **Full Conformance:** Must support all Core methods PLUS **Jupyter Support** and filesystem **Watch** capabilities.

### 3. Automated Conformance Testing
- The project will provide a **Conformance Test Suite** (likely in Go or Python).
- This suite will run a battery of tests against a target sandbox endpoint to verify correct behavior of file creation, command execution, session management, and error handling.
- Vendors implementing custom runtimes can run this suite to validate their implementation.

### 4. Cross-SDK Client Contract
- Sections 1–3 above define **runtime conformance**, which verifies that an in-sandbox daemon implements the `sandboxd` v1 wire protocol.
- Cross-SDK client alignment across Go, Python, and TypeScript (shared client API semantics, error taxonomy, connectivity naming, and client conformance testing) is tracked separately in [#1785](https://github.com/kubernetes-sigs/agent-sandbox/issues/1785).

## High-Level Design

The architecture will involve:
1. **Spec Repository:** Defining the OpenAPI YAMLs and Protobuf `.proto` files.
2. **Reference Runtimes:** Providing container images with the daemons (`execd` or `envd` clones) pre-installed.
3. **SDK Updates:** Updating the Python and Go SDKs to support connecting to these standardized endpoints.

## Scalability

- **REST:** May introduce overhead at high frequency. Connection pooling and keep-alive will be critical.
- **gRPC:** Highly scalable for streaming, but requires managing persistent HTTP/2 connections which can be complex behind load balancers.

## Extensions

### Reusable Sandboxes (Setup & Cleanup)

For use cases where sandboxes are long-lived but need to be reset or reconfigured for different tasks dynamically (similar to tools like `envbuilder`), we propose supporting methods to re-initialize the environment without destroying the underlying Kubernetes Pod:
- `Setup(rootfs string | image string)`: Initializes or resets the filesystem using a specified rootfs tarball or container image. This allows applying a specific environment configuration to a warm, running sandbox quickly.
- `Clean()`: Wipes the sandbox filesystem clean (or reverts it to a base state), removing any state left by previous executions, making it ready for a new `Setup` or execution run.

#### Implementation Considerations for Reusability
To ensure a truly clean slate and prevent state leakage between tasks, the `Clean()` operation must handle more than just the filesystem:
- **Efficient Filesystem Reset:** Consider using technologies like **OverlayFS** for near-instantaneous cleanup by simply wiping the writable upper layer and preserving the read-only base layer.
- **Process Cleanup:** All background processes spawned by the agent must be terminated (e.g., via cgroups).
- **Memory & Kernel State:** Language kernels (like Jupyter) must be restarted to clear in-memory variables and imported modules.
- **Network State:** Ensuring all ports bound by the agent are released and listening sockets are closed.
- **Environment Variables:** Resetting the environment block to the default "golden" state.
- **Credentials:** `Clean()` runs inside the sandbox and does not own the issuer, so it cannot revoke tokens it did not mint. Revocation is an orchestrator obligation at `Clean()` time: revoke every token or credential issued for the run at the issuer, then reset the environment block. Removal from `env` alone does not invalidate a copy already read out of the sandbox.

## Alternatives

- **Status Quo:** Continue letting examples define their own ad-hoc HTTP servers. This leads to fragmentation and prevents building a robust, reusable client SDK.
- **Strictly gRPC:** Win on performance but lose on simplicity and ease of adoption.
- **Strictly REST:** Win on simplicity but limit advanced use cases requiring high-performance streaming.
