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
- Default runtime/mode selection (tracked in [#2457](https://github.com/kubernetes-sigs/agent-sandbox/issues/2457)), TLS/auth, and Gateway API manifests.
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
2. **Validate locally only when required:**
   - When a valid wire request cannot be built (e.g., missing required routing/path parameters, or mutually exclusive SDK-only options like `EnablePodIPRouting` + `DisablePodIPRouting`).
   - To preserve existing `v1.x` compatibility restrictions (such as rejecting `append` + `createOnly`, which `sandboxd` itself accepts as `append: true` with `If-None-Match: "*"`).
3. **Never silently ignore unsupported inputs.** Return `client` / `unimplemented`.

**Commands:**
- All SDKs provide an **argument-list** method passing `ProcessConfig.command` directly to `sandboxd` (no shell).
- Go and Python keep their existing `/bin/sh -c` string methods. SDKs never implicitly wrap or split commands.

### 2. Error Classification

Every **data-plane** SDK error additively exposes:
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

**Notes:**
- Control-plane failures and Kubernetes API errors keep their existing SDK errors, leaving `origin` and `category` empty, until the follow-up KEP lands.
- `client` / `timeout` means a local wait expired before any request was sent; after sending, a missing response is `transport` / `deadline_exceeded`, and caller cancellation is `transport` / `cancelled`.
- A response that begins but is incomplete is a `transport` error: caller cancellation or a deadline after headers arrive takes precedence (`cancelled` / `deadline_exceeded`), otherwise a body stream reset is `socket`. A complete server error response keeps its sender's `origin`.
- Because `sandbox-router` REST errors currently return `http_<status>` (vs. gRPC status names), aggregate metrics by `(origin, protocol, category)` until REST bodies are normalized.

**Wire marker `x-sandbox-error-origin`:**
- **`sandbox-router`:** Sets `router` on its own errors, overwrites any value from the sandbox with `sandboxd` on HTTP 400+ or non-OK gRPC errors, and strips the marker on success. For gRPC-Web, it rewrites the trailer in the final body frame.
- **Router modes:** For `router-port-forward`, `gateway`, and `direct-router`, SDKs call `GET /_router/capabilities` on the router proxy port (`:8080`, or Gateway base URL in `gateway` mode) without routing headers (`X-Sandbox-ID`, etc.) and trust a `router` or `sandboxd` marker only when the response reports `error_origin_marker` (added in the `sandbox-router` release shipping this KEP). Older routers reject headerless proxy requests locally with `400` without forwarding to any sandbox; on any non-200 response or missing capability, SDKs report `unknown`.
- **Known limitation (router rollouts):** `router-port-forward` tunnels to a single router pod, so the capability check and data-plane requests hit the same replica. For `gateway` and `direct-router`, a rolling update mixes old and new replicas behind the Service, so a capability response from a new replica does not cover an error forwarded by an old replica until the rollout completes.
- **Direct modes:** For `port-forward`, `in-cluster-service`, and `in-cluster-pod-ip`, ignore the marker and report any error response as `sandboxd`.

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

Each SDK runs one shared YAML test suite in CI with `go test`, `pytest`, or `vitest`.

- **Scope:** Checks input forwarding against a seeded directory, matching behavior across connection modes, and error `origin` and `category` without checking `detail`.
- **Execution:** Runs via `dev/tools/test-e2e --suite conformance` inside a `Job` pod in the existing `test-e2e` kind cluster, so all 4 required modes run in one environment.
- **Rules:** All 4 required modes must pass; only reserved or optional modes may be skipped. Unimplemented operations must return `client` / `unimplemented` instead of silently succeeding. Shared `v1.x` restrictions stay in the suite, while SDK-specific `v1.x` local checks stay out.
- **Rollout:** Starts with `filesystem.*` and `runtime.*` across the 4 required modes, then adds `process.*` and `watch.*` as SDKs support them.

Each test case lists the operation, modes, arguments using `sandboxd` spec names, and expected result or error. For writes, `content` is the request body passed positionally to each SDK's write method:

```yaml
cases:
  - name: filesystem-read-missing-file                        # Error classification is identical across SDKs and modes
    operation: filesystem.read                                # Read a file that does not exist
    modes: [port-forward, router-port-forward]                # Direct and via router must give the same result
    args: { path: missing.txt }                               # Path absent from the seeded state
    expect:
      error: { origin: sandboxd, category: not_found }        # Router must not rewrap or misattribute the sandboxd error

  - name: filesystem-list-respects-max-depth                  # Input forwarding: max_depth reaches sandboxd unchanged
    operation: filesystem.list                                # List a seeded directory
    modes: [port-forward]                                     # Forwarding is mode-independent; one mode is enough
    args: { path: seeded-dir, recursive: true, max_depth: 2 } # seeded-dir/top.txt, nested/, nested/inner.txt, nested/deep/, nested/deep/third.txt
    expect:
      result:
        entries:                                              # Matched as a set on listed fields; size/modified_at ignored
          - { name: top.txt, type: file }                     # Level 1 file
          - { name: nested, type: directory }                 # Level 1 directory
          - { name: nested/inner.txt, type: file }            # Level 2 file reached at max_depth 2
          - { name: nested/deep, type: directory }            # Level 2 directory; nested/deep/third.txt (level 3) must not be listed

  - name: filesystem-write-append-createonly-conflict         # Shared v1.x SDK restriction (rule 2)
    operation: filesystem.write                               # Write with SDK-disallowed option combination
    modes: [port-forward]                                     # Rejected before any request, so mode does not matter
    args: { path: new.txt, content: hello, append: true, If-None-Match: "*" }  # content is the request body; create-only (Go WithCreateOnly, Python create_only, TS createOnly)
    expect:
      error: { origin: client, category: invalid_argument }   # SDK rejects locally instead of dropping the append intent
```

### API Changes

**Behavior and Deprecation Changes**

- **Stop sending `X-Sandbox-Pod-IP` by default** in Go and TypeScript, matching Python (`pod_ip_routing=False`).
  - **Flags:** Add `EnablePodIPRouting` (Go) and `enablePodIPRouting` (TypeScript), and deprecate `DisablePodIPRouting` / `disablePodIPRouting` in `v1.x`. Setting both returns `client` / `invalid_argument`.
  - **Router behavior:** `sandbox-router` `v1.0.14+` only dials `X-Sandbox-Pod-IP` for loopback addresses and otherwise routes by Sandbox name via Pod cache or DNS ([#2336](https://github.com/kubernetes-sigs/agent-sandbox/pull/2336)).
  - **Who is affected:** Only callers hitting a Service-less Sandbox (such as a warm pool) through a router older than `v1.0.14` with `--cache-enabled=false` (the binary default; shipped manifests and Helm enable it by default). When cache is enabled, older routers already resolve by name, and dropping the header avoids stale Pod IPs after rescheduling.
  - **Rollout:** Keep sending the header for one `v1.x` release and log a one-time deprecation warning when neither flag is set (pointing to upgrading to `v1.0.14+`, enabling `--cache-enabled=true`, or setting the new flag); switch the default to `false` in the next release.

**Additive Changes (Non-Breaking)**

- **Argument-list command execution:** Keep existing shell-string methods as-is and add argument-list methods where missing:
  - **Go:** Add `RunArgs(ctx, args []string, ...)` alongside `Run`.
  - **Python:** Add sync and async `run_args(args, ...)` alongside `run`.
  - **TypeScript:** `run(command, args, ...)` already takes an argument list.
- **Data-plane error fields:** Add `origin`, `category`, and `detail` to data-plane errors:
  - **Go:** Add an exported `*sandbox.Error` type with `Origin`, `Category`, and `Detail` fields, retrievable via `errors.As`. When a response was received, it wraps the existing `*HTTPError` (`Unwrap`), so current `errors.As(err, &httpErr)` callers keep working.
  - **Python:** Add `origin`, `category`, and `detail` attributes to the existing `SandboxError`.
  - **TypeScript:** Add `origin`, `category`, and `detail` properties to the existing `SandboxError`.
- **Router capabilities endpoint (`GET /_router/capabilities`):** Add a read-only `GET /_router/capabilities` handler on `sandbox-router`'s proxy listener (`:8080`, handled before proxying) returning supported capabilities (including `error_origin_marker`). SDKs call it without routing headers on the proxy port (`router-port-forward`, `direct-router`) or Gateway base URL (`gateway`), so older routers return `400` locally instead of forwarding to a sandbox.

## Scalability & Alternatives

- **Scalability:** Negligible overhead (one header/trailer on error paths only; bounded `category` enum keeps metric cardinality fixed).
- **Why not fold into KEP-539.2?** Keeps SDK contract work decoupled from server-side `sandboxd` changes.
- **Why not infer `origin` in the SDK?** Status codes like `unavailable` are ambiguous across transport, `sandbox-router`, and `sandboxd`, and spoofable without the router marker.
