# KEP-1785: Cross-SDK Client Contract

**Authors:** @Sean-790761

<!--
TOC is auto-generated via `make toc-update`.
-->

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
  - [Future Work](#future-work)
- [Proposal](#proposal)
  - [1. Follow the <code>sandboxd</code> Specs](#1-follow-the-sandboxd-specs)
  - [2. Error Classification](#2-error-classification)
  - [3. Connectivity Modes](#3-connectivity-modes)
  - [4. Conformance Tests](#4-conformance-tests)
  - [API Changes](#api-changes)
- [Scalability &amp; Alternatives](#scalability--alternatives)
<!-- /toc -->

## Summary

This KEP defines a shared **data-plane** contract for how the Go, Python, and TypeScript SDKs talk to `sandboxd` and `sandbox-router` ([#1785](https://github.com/kubernetes-sigs/agent-sandbox/issues/1785)):

1. **Operations:** Thin pass-through to `sandboxd` specs; `sandboxd` owns validation.
2. **Errors:** Uniform `origin` and `category` across SDKs using an `x-sandbox-error-origin` wire marker from `sandbox-router`.
3. **Connectivity modes:** Canonical mode names, 4 required `sandboxd` modes, and `X-Sandbox-Pod-IP` off by default.
4. **Conformance:** One shared YAML test suite run by each SDK's native test runner in CI.

All changes are additive and `v1.x`-compatible, except Go and TypeScript stop sending `X-Sandbox-Pod-IP` by default (matching Python).

## Motivation

[KEP-539.2](../539.2-runtime-standardization/README.md) standardized `sandboxd`, but the Go, Python, and TypeScript SDKs have drifted in error models, origin visibility, mode names, default headers, and command execution semantics (`/bin/sh -c` vs. argument lists).

### Goals

- Keep SDKs as thin pass-throughs over `sandboxd` OpenAPI/Protobuf specs.
- Support direct argument-list command execution in all SDKs (while keeping existing string methods).
- Expose uniform error `origin` and `category` across SDKs.
- Standardize canonical connectivity mode names and the required `sandboxd` mode set.
- Enforce parity in CI with one shared YAML conformance suite.

### Non-Goals

- Legacy `python-runtime` (port `8888`) and legacy Python `sandbox-router`.
- Default runtime/mode selection, TLS/auth, and Gateway API manifests (owned by KEP-539.2 / [#2457](https://github.com/kubernetes-sigs/agent-sandbox/issues/2457)).
- `SandboxClaim` / control-plane lifecycle (see [Future Work](#future-work)), default timeout tables, packaging, or release versioning.

### Future Work

A follow-up KEP, tracked under [#1785](https://github.com/kubernetes-sigs/agent-sandbox/issues/1785), will define the control-plane lifecycle contract:

- **Create:** Shared `SandboxClaim` options (claim and pod labels/annotations, TTL, volume claim templates, deterministic name and adoption).
- **Ready & fail-fast:** Uniform readiness wait and immediate failure on terminal conditions (e.g., missing warm pool or template).
- **Attach, list, delete:** Same semantics, per-call timeouts, and error surfacing in every SDK.
- **Errors:** Extend `origin` / `category` to control-plane failures, which keep their existing SDK errors until then.

## Proposal

Each SDK keeps its native idioms (naming, options, error types) as long as operations, defaults, canonical mode names, and error `origin`/`category`/`detail` match.

### 1. Follow the `sandboxd` Specs

SDKs wrap the `sandboxd` specs directly:
- **Filesystem & Runtime (`health`, `metadata`):** `packages/sandboxd/spec/filesystem/v1/filesystem.yaml`
- **Process:** `packages/sandboxd/spec/process/v1/process.proto`
- **Watch:** `packages/sandboxd/spec/watcher/v1/watcher.proto`

**Rules:**
1. **Forward inputs as-is.** Let `sandboxd` validate parameters.
2. **Validate locally only when required** (e.g., request cannot be built, or conflicting options like `append` + `createOnly`). Existing `v1.x` local checks remain for compatibility.
3. **Never silently ignore unsupported inputs.** Return `client` / `unimplemented`.

**Commands:**
- All SDKs provide an **argument-list** method passing `ProcessConfig.command` directly to `sandboxd` (no shell).
- Go and Python keep their existing `/bin/sh -c` string methods. SDKs never implicitly wrap or split commands.

### 2. Error Classification

Every SDK error additively exposes:
- `origin`: Component that produced the error.
- `category`: Bounded `snake_case` code safe for metrics/traces.
- `detail`: Human-readable message truncated to 512 bytes (never a metric label).

| `origin` | Meaning | Allowed `category` values |
| --- | --- | --- |
| `client` | Local SDK rejection or pre-request failure | `invalid_argument`, `unimplemented`, `no_service`, `timeout`, `closed`, `missing_dependency` |
| `transport` | No complete response arrived (dial, drop, timeout, cancel, body stream reset) | `handshake`, `port_forward`, `protocol`, `socket`, `listener`, `unavailable`, `deadline_exceeded`, `cancelled` |
| `router` | Returned by `sandbox-router` | **gRPC:** lowercase `snake_case` status code (else `unknown`).<br>**REST:** lowercase JSON `code` if gRPC status or `conflict`; else `http_<status>`. |
| `sandboxd` | Returned by `sandboxd` | Same as `router`. |
| `unknown` | Response arrived, sender unidentifiable | Same as `router`. |

*Notes:*
- `client` / `timeout` means a local wait expired before any request was sent; after sending, a missing response is `transport` / `deadline_exceeded`, and caller cancellation is `transport` / `cancelled`.
- A response that begins but is incomplete is a `transport` error: caller cancellation or a deadline after headers arrive takes precedence (`cancelled` / `deadline_exceeded`), otherwise a body stream reset is `socket`. A complete server error response keeps its sender's `origin`.
- Because `sandbox-router` REST errors currently return `http_<status>` (vs. gRPC status names), aggregate metrics by `(origin, protocol, category)` until REST bodies are normalized.

**Wire marker (`x-sandbox-error-origin`):**
- `sandbox-router` sets `x-sandbox-error-origin: router` on router errors, overwrites any upstream value with `sandboxd` on `sandboxd` errors (HTTP >= 400 or non-OK gRPC) to prevent spoofing, and strips it on success. (For gRPC-Web, trailers are rewritten in the final body frame.)
- **Router modes** (`router-port-forward`, `gateway`, `direct-router`): Trust the marker (`router` / `sandboxd`; missing -> `unknown`).
- **Direct modes** (`port-forward`, `in-cluster-service`, `in-cluster-pod-ip`): Ignore the marker; any received error response is `sandboxd`.

### 3. Connectivity Modes

Existing public types stay unchanged; SDKs document and log these canonical names (`sandboxd` ports: `8080` REST, `9090` gRPC):

| Mode | Required | Go | Python | TypeScript |
| --- | --- | --- | --- | --- |
| `port-forward` | Yes | `ConnectivityPortForward` | `SandboxdPodTunnelConnectionConfig` | `"port-forward"` |
| `router-port-forward` | Yes | `ConnectivityRouterPortForward` | `SandboxdRouterTunnelConnectionConfig` | `"router-port-forward"` |
| `in-cluster-service` | Yes | `ConnectivityInClusterService` | `SandboxdInClusterConnectionConfig(mode="in-cluster-service")` | `"in-cluster-service"` |
| `in-cluster-pod-ip` | Yes | `ConnectivityInClusterPodIP` | `SandboxdInClusterConnectionConfig(mode="in-cluster-pod-ip")` | `"in-cluster-pod-ip"` |
| `gateway` / `direct-router` | Reserved | Legacy / `APIURL` | Legacy | N/A |

- Isolated runtimes (Kata, gVisor) should document `router-port-forward`.

### 4. Conformance Tests

Each SDK's native runner (`go test`, `pytest`, `npm test`) executes one shared YAML suite against a real `sandboxd` and `sandbox-router` in CI.

- **Scope:** Verifies input forwarding against a seeded directory, error `origin` + `category` (never `detail`), and mode parity.
- **Skip & unimplemented rules:** The 4 required modes must all pass conformance; omitting one fails the suite. Only reserved (`gateway` / `direct-router`) or explicitly optional modes may be skipped per SDK. Unimplemented operations must return `client` / `unimplemented`; silent no-ops fail. Legacy `v1.x` local-check differences stay out of the suite, while agreed local conflicts (e.g., `append` + `createOnly`) are included.
- **Rollout:** Starts with `filesystem.*` and `runtime.*` across the 4 required modes; `process.*` and `watch.*` follow as SDKs add them.

Each case names the operation, the modes it runs in, the arguments (using `sandboxd` spec parameter names), and the expected result or error. The `content` argument is the request body, passed positionally to each SDK's write method:

```yaml
cases:
  - name: filesystem-read-missing-file                     # Error classification is identical across SDKs and modes
    operation: filesystem.read                             # Read a file that does not exist
    modes: [port-forward, router-port-forward]             # Direct and via router must give the same result
    args: { path: missing.txt }                            # Path absent from the seeded state
    expect:
      error: { origin: sandboxd, category: not_found }     # Router must not rewrap or misattribute the sandboxd error

  - name: filesystem-list-respects-max-depth               # Input forwarding: max_depth reaches sandboxd unchanged
    operation: filesystem.list                             # List a seeded directory
    modes: [port-forward]                                  # Forwarding is mode-independent; one mode is enough
    args: { path: seeded-dir, recursive: true, max_depth: 2 }  # seeded-dir/top.txt, nested/, nested/inner.txt, nested/deep/, nested/deep/third.txt
    expect:
      result:
        entries:                                           # Matched as a set on listed fields; size/modified_at ignored
          - { name: top.txt, type: file }                  # Level 1 file
          - { name: nested, type: directory }              # Level 1 directory
          - { name: nested/inner.txt, type: file }         # Level 2 file reached at max_depth 2
          - { name: nested/deep, type: directory }         # Level 2 directory; nested/deep/third.txt (level 3) must not be listed

  - name: filesystem-write-append-createonly-conflict      # Agreed local conflict (rule 2)
    operation: filesystem.write                            # Write with conflicting options
    modes: [port-forward]                                  # Rejected before any request, so mode does not matter
    args: { path: new.txt, content: hello, append: true, If-None-Match: "*" }  # content is the request body; create-only (Go WithCreateOnly, Python create_only, TS createOnly)
    expect:
      error: { origin: client, category: invalid_argument }   # SDK rejects locally instead of dropping the append intent
```

### API Changes

- **`X-Sandbox-Pod-IP` defaults off (Go, TypeScript):** Matches Python (`pod_ip_routing=False`). Go adds `EnablePodIPRouting` and TypeScript adds `enablePodIPRouting` (default `false`). Existing `DisablePodIPRouting` / `disablePodIPRouting` are deprecated in `v1.x`; setting both returns `client` / `invalid_argument`.

## Scalability & Alternatives

- **Scalability:** Negligible overhead (one header/trailer on error paths only; bounded `category` enum keeps metric cardinality fixed).
- **Why not fold into KEP-539.2?** Keeps SDK contract work decoupled from server-side `sandboxd` changes.
- **Why not infer `origin` in the SDK?** Status codes like `unavailable` are ambiguous across transport/router/sandboxd and spoofable without the router marker.
