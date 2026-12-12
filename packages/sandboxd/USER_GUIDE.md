# sandboxd User Guide

`sandboxd` is the portable sandbox runtime daemon defined by
[KEP-539.2](../../docs/keps/539.2-runtime-standardization/README.md). It runs
inside a sandbox pod and exposes the hybrid runtime API:

```text
sandboxd (runtime daemon)
├── gRPC  :9090  →  ProcessService    (streaming process I/O)
└── HTTP  :8080  →  FilesystemService (stateless file operations & runtime probes)
```

- **Process execution** is served over **gRPC** because `Start` is a
  long-lived server-streaming RPC: `stdout`/`stderr` flow continuously until
  the process exits.
- **Filesystem transfers** are served over **REST** so file bytes move as raw
  `application/octet-stream` payloads with no protobuf wrapping, and any
  plain HTTP client works without generated stubs.

Both listeners bind to `--listen-host` (default `0.0.0.0`), so the daemon is
reachable through the Pod IP, a Kubernetes Service, an SDK pod port-forward, or
the `sandbox-router`, which proxies both the REST API and native gRPC (see
[Native gRPC](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/sandbox-router/README.md#native-grpc)).
The router strips `Authorization` before forwarding, so a client behind the
router sends the token in `X-Sandboxd-Token` instead (see
[Client authentication](#client-authentication)).
Containment is provided by pod isolation and NetworkPolicy, not loopback
binding; pass `--listen-host=127.0.0.1` to restrict to loopback (e.g. local
development).

**Where commands execute:** `ProcessService` runs commands inside whichever
container hosts the `sandboxd` process, using that container's root
filesystem. A shared volume (`/workspace`) shares *files* between containers —
it does **not** share binaries. This is the single most important fact for
choosing a [deployment topology](#deployment-topologies).

The specifications live in [`spec/`](spec/):

| Surface | Spec |
|---|---|
| `ProcessService` (gRPC) | [`spec/process/v1/process.proto`](spec/process/v1/process.proto) |
| `FileWatcherService` (gRPC) | [`spec/watcher/v1/watcher.proto`](spec/watcher/v1/watcher.proto) |
| Filesystem & Runtime REST API | [`spec/filesystem/v1/filesystem.yaml`](spec/filesystem/v1/filesystem.yaml) |

## Implementing a compatible runtime

`sandboxd` is the reference implementation, but SDKs depend on the wire
contracts above rather than on the `sandboxd` binary itself. An alternative
runtime is compatible when it provides both versioned surfaces against the
same workspace and execution environment:

- Serve `process.v1.ProcessService` without changing protobuf field numbers
  or RPC names. For a successfully started process, `Start` emits one
  `InitEvent` before process output, zero or more `stdout`/`stderr` events,
  and one final `ExitEvent`. The process ID from `InitEvent` is the handle
  used by `WriteStdin`, `SendSignal`, and `ResizeTTY`.
- Optionally serve `watcher.v1.FileWatcherService`. The SDKs reject the call
  upfront with `ErrUnsupportedByRuntime` (Go) / `RuntimeError` (Python) only
  when the configured runtime is the legacy python-runtime. Against a runtime
  that does not serve the service, the `Unimplemented` gRPC status surfaces
  from the stream instead: the Go SDK delivers it as a terminal `error`
  FileEvent, and the Python SDK raises `RuntimeError` during iteration. The
  TypeScript SDK supports only sandboxd-compatible runtimes, and its iteration
  rejects with a `SandboxdRpcError` whose code is `unimplemented`. A
  compatible runtime that wants watcher support must implement `WatchDir` with
  the same path-confinement and terminal-ERROR semantics as the reference
  server.
- Serve the `/v1/files`, `/v1/health`, and `/v1/metadata` REST resources with
  the status codes and JSON shapes in the OpenAPI document. File payloads are
  raw bytes rather than base64; `PUT` accepts both an octet-stream body and a
  multipart `file` part.
- Resolve filesystem paths and process working directories beneath one
  sandbox root, including symlink-aware traversal protection. A file written
  through REST must be visible to a process launched through gRPC.
- Preserve the documented readiness, metadata filtering, error, and
  concurrency semantics. Use standard gRPC status codes for RPC failures and
  the OpenAPI `Error` shape for REST failures.
- Treat `process.v1` and `/v1` as protocol versions. Backward-incompatible
  wire changes require a new version instead of silently changing the v1
  contract.

The runtime protocol is independent of the transport used to reach a sandbox.
A compatible proxy or router needs to route the REST and gRPC connections to
the same sandbox, preserve HTTP/2 and gRPC trailers, and stream file bodies and
`Start` responses without buffering them to completion. The Go SDK uses a
direct pod port-forward by default and also supports in-cluster Pod IP or
headless Service connectivity. The synchronous Python SDK uses a direct pod
port-forward.

A useful smoke test is to run the SDK filesystem and command operations against
the alternative implementation, followed by the reference integration scenario
in [`examples/sandboxd-sandbox/`](../../examples/sandboxd-sandbox/). This does
not replace a formal conformance suite; implementations should also verify every
RPC and REST operation and the documented error and concurrency semantics.

## Endpoint addressing

Workload-local applications and custom clients may use environment variables
such as the following to locate a co-located `sandboxd` instance:

```bash
SANDBOXD_GRPC_ADDR=localhost:9090
SANDBOXD_REST_ADDR=localhost:8080
```

These names are an application convention: `sandboxd` does not require them,
and the supported SDKs do not inspect them or automatically switch between
`sandboxd` and the legacy `python-runtime`. Select the runtime and connectivity
explicitly as shown in [Agent Sandbox SDK access](#agent-sandbox-sdk-access).

## API summary

### ProcessService (gRPC, `:9090`)

| RPC | Type | Purpose |
|---|---|---|
| `Start` | Server stream | Run a command, stream `stdout`/`stderr` in real time until `ExitEvent`. Optional PTY. |
| `Execute` | Unary | Run a command synchronously, return `stdout`/`stderr`/`exit_code` atomically. |
| `ExecuteWithLimits` | Unary | Run a command with time and output limits, returning explicit execution outcomes. |
| `WriteStdin` | Unary | Send `stdin` bytes or `EOF` to a running process. `EOF` on a PTY process fails with `FAILED_PRECONDITION`: the terminal decides what ends input. In canonical mode, write `0x04` (Ctrl-D) at the start of a line (send `\n` first if a partial line is pending). A program in raw mode does not treat `0x04` as EOF; use its own quit input or `SendSignal`. |
| `SendSignal` | Unary | Deliver `SIGINT`/`SIGTERM`/`SIGKILL` to the process group. |
| `ResizeTTY` | Unary | Resize the pseudo-terminal window (`cols`, `rows`). |

Errors surface as standard gRPC status codes (`NOT_FOUND` for unknown
process IDs, `PERMISSION_DENIED` for a `cwd` escaping the sandbox root or a
`user` the deployment does not allow, `FAILED_PRECONDITION` for `ResizeTTY` on
a process without a PTY).

`Start`, `Execute` and `ExecuteWithLimits` run the command as the daemon's own
user. A deployment can instead let a request name the user in
`ProcessConfig.user`; no command then runs as the daemon's own user. See
[Running a command as another user](#running-a-command-as-another-user).

`exit_code` is the process's exit status, or `128+n` when signal `n` killed
it (e.g. `137` for `SIGKILL`), as a shell reports it.

`ExecuteWithLimits` accepts optional positive `stdout_limit_bytes` and
`stderr_limit_bytes`. Each stream keeps its prefix within its own byte budget.
Additional output is drained and discarded without terminating the program.
The response reports each stream's truncation flag and elapsed duration.
Unspecified limits preserve unlimited capture until deployment policy is set.
Older runtimes reject the new RPC with `UNIMPLEMENTED` before running a command;
clients must not retry it through `Execute` without the requested limits.

The optional positive `time_limit` is a protobuf Duration independent of the RPC
deadline. It covers launch and output collection. At expiry the daemon attempts
to kill the process group and descendants, then waits up to 10 seconds for
termination and cleanup. If cleanup completes while the RPC remains active,
the response reports `EXECUTE_TERMINATION_REASON_TIME_LIMIT_EXCEEDED`, the actual
exit code, and retained output. `elapsed_duration` includes cleanup, so it can
exceed `time_limit`. Incomplete cleanup returns `INTERNAL`. An earlier RPC
cancellation or deadline still returns its gRPC error without a result.
Check `termination_reason` alongside `exit_code`: descendant output collection
can reach the time limit after the direct child has exited successfully.

If output draining times out, the daemon attempts bounded termination of the
remaining process group before reporting the failure.

Both unary RPCs resolve each limit independently: request value, deployment
default, deployment maximum, then unlimited if none is configured. A request
above its deployment maximum returns `INVALID_ARGUMENT` before starting the
program. Explicit request limits must be positive; omitting a field inherits
policy. Deployment flags use zero to leave a setting unconfigured. Invalid
configuration, including a default above its maximum, prevents startup.

`Execute` also enforces deployment policy. It returns `RESOURCE_EXHAUSTED` when
execution times out or output is truncated, because its response cannot express
partial results. On output truncation it still waits for the program to finish.
Use `ExecuteWithLimits` to receive retained output and structured outcomes;
an error from `Execute` does not mean the command had no side effects.
Without deployment policy, existing calls retain their behavior.

Capture budgets count raw bytes, so a retained prefix can end within a UTF-8
character. They do not bound the program's memory or total memory across
concurrent executions. gRPC message-size limits apply separately to the final
response. These policies do not apply to `Start` or PTY sessions.

### FileWatcherService (gRPC, `:9090`)

| RPC | Type | Purpose |
|---|---|---|
| `WatchDir` | Server stream | Stream filesystem events (create, write, remove, rename, chmod) for a directory. Optional recursive mode. |

Events are batched in ~250ms windows and flushed in order; individual
events are not merged. For renames, `path` carries the old (source) name;
when the new name lands inside the watched tree it arrives as a separate
`create` event — clients reconstruct renames by pairing the two. Each
event path is re-validated against the sandbox root on delivery to prevent
symlink-swap escapes. Terminal
conditions (watched directory removed, unrecoverable watcher error) are
surfaced as a final `FileEvent` with type `ERROR` before the stream
closes, rather than as a gRPC status code, so clients can distinguish
transport failures from intentional termination. Non-fatal problems
(event overflow, subdirectories that could not be watched in recursive
mode) also arrive as `ERROR` events, but the stream continues.

Errors that prevent the watch from starting surface as standard gRPC
status codes (`NOT_FOUND` for a non-existent path, `PERMISSION_DENIED`
for a path escaping the sandbox root, `INVALID_ARGUMENT` for a
non-directory path).

`FileWatcherService` is optional for compatible runtimes. The SDKs reject
the call with `ErrUnsupportedByRuntime` (Go) / `RuntimeError` (Python) when
the configured runtime is the legacy python-runtime; against a runtime that
does not serve the service, the `Unimplemented` gRPC status surfaces from the
stream as a terminal `error` FileEvent (Go), a `RuntimeError` raised during
iteration (Python), or a `SandboxdRpcError` with code `unimplemented` rejected
during iteration (TypeScript).

### Filesystem & Runtime REST API (`:8080`)

| Method | Endpoint | Purpose |
|---|---|---|
| `GET` | `/v1/files/{path}` | File → raw bytes (`application/octet-stream`); directory → JSON `DirectoryListing`. Optional `type` query (`file` or `directory`, also on `HEAD`): `409` if the path is the other kind. `recursive=true` lists nested directories too, and `max_depth=N` limits how deep (entry names become paths relative to the listed directory). A recursive listing over 10000 entries fails with `400`. |
| `GET` | `/v1/files/{path}?stat=true` | Metadata for one file or directory as a JSON `FileEntry`. |
| `HEAD` | `/v1/files/{path}` | Existence/metadata probe without transferring the body. |
| `PUT` | `/v1/files/{path}` | Atomic write (temp file + rename), auto-creates parents. Optional `mode` query (`^0[0-7]{3}$`, default `0644` for a new file, an existing file keeps its permission bits). `append=true` adds to the end of the file instead (not atomic). `type=directory` creates a directory instead (body ignored, `parents=true` also creates missing parents, default mode `0755`). `If-None-Match: *` creates the file only if the path does not exist, else `412`. `extract=tar` unpacks a tar body, optionally gzipped, into the directory at the path (not atomic). Accepts raw bytes or `multipart/form-data` (`file` part). |
| `DELETE` | `/v1/files/{path}` | Remove a file or directory; `recursive=true` for `rm -rf` behavior; `409` on a non-empty directory otherwise. A symlink as the last path component is removed itself, not followed. |
| `POST` | `/v1/files/{path}:move` | Rename or move to the required `destination` query path, auto-creating parents. `409` if the destination exists, except that `overwrite=true` replaces a file with a file. Directories are never replaced. A symlink as the last path component is moved or replaced itself, not followed. |
| `POST` | `/v1/files/{path}:copy` | Same as `:move`, but copies. Directories are copied recursively, files keep their mode, and symlinks inside a directory are copied as links. |
| `GET` | `/v1/health` | Readiness probe: `200 {"status":"ok"}` or `503` during shutdown. |
| `GET` | `/v1/metadata` | Orchestrator-injected, non-sensitive environment variables (allowlisted by prefix, default `SANDBOX_`). |

All `{path}` values are resolved against the sandbox root (`/workspace` by
default) via symlink-aware sanitization; traversal attempts return
`403 {"code":"PERMISSION_DENIED"}`.
A write that finds the sandbox filesystem full (or its quota exhausted)
returns `507 {"code":"RESOURCE_EXHAUSTED"}`, and a path or path component
longer than the filesystem allows returns `400 {"code":"INVALID_ARGUMENT"}`; other
unexpected filesystem errors return `500 {"code":"INTERNAL"}`.

For example, `GET /v1/files/notes.txt?stat=true` returns:

```json
{"name":"notes.txt","size":11,"type":"file","modified_at":"2026-10-26T10:00:00.123456789Z","mode":"0644"}
```

Stat follows symlinks within the sandbox root and uses the requested basename
(`/` for the root). It returns the filesystem-reported size and permission bits
without reading the file or walking a directory, even with `recursive=true`.
The optional `type` check still applies. Both stat and directory listings
preserve sub-second modification times in UTC.

### Concurrency semantics

Requests are handled in parallel, with no server-side serialization. The
atomic-write strategy prevents partial file contents for replacement writes (not
appends, see below), but it does not impose an ordering across requests:

- **Write vs. read** — a successful read sees either the complete previous
  file or the complete new one, never partial content. A read racing with a
  rename or delete may instead fail.
- **Write vs. delete** — either operation may fail depending on ordering. For
  example, a recursive delete can remove a writer's temporary file or parent
  directory before the final rename.
- **Delete vs. read** — a download that has already opened the file can
  complete after the path is deleted; a read that has not opened it may fail.
- **Concurrent writes to one path** — each successful rename is atomic; the
  last successful rename determines the final contents.
- **Create-only writes (`If-None-Match: *`)** - when several race to create one
  path, exactly one succeeds and the rest get `412`. It needs hard link support,
  so it fails on volumes without it, such as GCS FUSE.
- **Appends (`append=true`)** are written in place, not atomically: a read can
  see a partial append, and concurrent appends to one path can interleave. A
  retried append adds the body again.
- **Move and copy** use one `rename` per move and publish each copied file or
  directory atomically. A move across filesystems copies and then removes the
  source, so both paths are briefly absent. The check for an existing
  destination is not atomic with them, so a concurrent writer can win the race.
- **Archive extraction (`extract=tar`)** writes each file atomically but the
  archive as a whole is not: an error leaves the entries written so far. An
  archive over 100000 entries or 1 GiB of file data fails with `413`. Symlink
  targets are written as given, so a link can point outside the extraction
  directory. Only later requests through the API are confined to the sandbox
  root.

There is no cross-request transaction or compare-and-swap; agents that need
ordering or coordination on shared paths must layer it themselves.

## Deployment topologies

The SDK and API are identical regardless of how `sandboxd` is deployed — but
**which container runs the `sandboxd` process decides where your commands
execute and which binaries they can see.** Pick the topology from that:

| | A — dedicated runtime container | B — inject into an existing image |
|---|---|---|
| Commands run in | sandboxd's own container rootfs | your app image's rootfs |
| Tools available | what's baked into the runtime image | everything already in your image |
| Needs image rebuild | yes (to add tools) | no (initContainer injects the binary) |
| Isolation | stronger (dedicated, minimal runtime) | weaker (daemon runs in your full image) |
| Use when | you can build the execution image | you cannot rebuild your image |

**A (default):** `sandboxd` runs as the pod's runtime container. Commands
execute in that container, so tools must be baked into its image (the base
image is minimal — a shell + coreutils; build `FROM sandboxd` to add `npm`,
`python3`, …). Strongest isolation: untrusted agent code runs in a
controlled runtime image.

**B (no-rebuild alternative):** an initContainer copies the statically-linked
`sandboxd` binary into a shared `emptyDir`, and your existing, unmodified
tool-rich image runs it as its command. Commands now execute inside *your*
image, so e.g. `npm install` finds `npm` — no rebuild required.

Complete, runnable manifests for both (plus an end-to-end SDK client) live in
[`examples/sandboxd-sandbox/`](../../examples/sandboxd-sandbox/).

> **A common pitfall:** running `sandboxd` as a *sidecar* — a separate
> container next to an (unmodified) workload container, sharing `/workspace`.
> This looks like topology B but behaves like topology A: the shared volume
> shares files, **not** the workload's binaries, so commands exec'd through
> `ProcessService` still run in the sandboxd container and cannot see the
> workload image's tools. A co-located workload container is useful only as a
> *client* of the sandboxd API (reaching it over pod-local networking), not
> as a source of tools.

## Flags

| Flag | Default | Description |
|---|---|---|
| `--listen-host` | `0.0.0.0` | Interface for both listeners. Default is reachable on the pod network; set `127.0.0.1` to restrict to loopback. |
| `--grpc-port` | `9090` | Port for the gRPC ProcessService. |
| `--rest-port` | `8080` | Port for the REST API. |
| `--root-dir` | `/workspace` | Sandbox root confining all file operations and working directories. Created if missing. |
| `--metadata-env-prefix` | `SANDBOX_` | Env var prefix exposed on `/v1/metadata`. |
| `--shutdown-timeout` | `10s` | Maximum time for graceful shutdown. Child processes, including in-flight `Execute` commands, get SIGTERM at shutdown and SIGKILL after 2s or this timeout, whichever is shorter. |
| `--http-idle-timeout` | `60s` | Close idle HTTP keep-alive connections after this duration. |
| `--stream-chunk-size` | `4096` | Buffer size in bytes for streaming process stdout/stderr chunks. |
| `--execute-default-time-limit` | `0` | Default unary execution time limit, as a Go duration such as `2s`. Zero leaves it unset. |
| `--execute-max-time-limit` | `0` | Maximum unary execution time limit. Also used when no request or default limit is set. |
| `--execute-default-stdout-limit-bytes` | `0` | Default stdout capture limit per unary execution. |
| `--execute-max-stdout-limit-bytes` | `0` | Maximum stdout capture limit per unary execution. |
| `--execute-default-stderr-limit-bytes` | `0` | Default stderr capture limit per unary execution. |
| `--execute-max-stderr-limit-bytes` | `0` | Maximum stderr capture limit per unary execution. |
| `--auth-token-sha256` | (none) | Hex SHA-256 digest of the bearer token clients must send. See [Client authentication](#client-authentication). |
| `--auth-token-file` | (none) | File holding the bearer token (e.g. a mounted Secret). Alternative to `--auth-token-sha256`; set at most one. Neither leaves the API unauthenticated. Refused together with the run-as flags. |
| `--run-as-uid-range` | (none) | Inclusive range of user IDs, as `<min>-<max>`, that a request may run its command as. Set it together with `--run-as-gid-range`, `--run-as-default-user` and `--auth-token-sha256`. See [Running a command as another user](#running-a-command-as-another-user). |
| `--run-as-gid-range` | (none) | Inclusive range of group IDs, as `<min>-<max>`, that a request may give its command. |
| `--run-as-default-user` | (none) | User and group, as `<uid>:<gid>`, of a command whose request names no user. Both must be inside the ranges. Without the three flags, every request that names a user is refused. |
| `--version` | | Print version info and exit. |

For example, start a local daemon with optional execution policy:

```bash
sandboxd --listen-host=127.0.0.1 --root-dir=/tmp/sandboxd-demo \
  --execute-default-time-limit=2s --execute-max-time-limit=10s \
  --execute-default-stdout-limit-bytes=1024 --execute-max-stdout-limit-bytes=1048576 \
  --execute-default-stderr-limit-bytes=1024 --execute-max-stderr-limit-bytes=1048576
```

## Talking to sandboxd

### curl (REST filesystem)

```bash
# Write a file (atomic, parents auto-created)
curl -sf -X PUT -H "Content-Type: application/octet-stream" \
  --data-binary @local.py "localhost:8080/v1/files/src/main.py?mode=0644"

# Create only if missing (412 if it exists)
curl -sf -X PUT -H "If-None-Match: *" --data-binary "x" localhost:8080/v1/files/src/new.py

# Read it back
curl -sf localhost:8080/v1/files/src/main.py

# List a directory (JSON)
curl -sf localhost:8080/v1/files/src

# List it with nested directories, two levels deep
curl -sf "localhost:8080/v1/files/src?recursive=true&max_depth=2"

# Existence probe
curl -sf -I localhost:8080/v1/files/src/main.py

# Append
curl -sf -X PUT --data-binary "more" "localhost:8080/v1/files/src/main.py?append=true"

# Create a directory (with missing parents)
curl -sf -X PUT "localhost:8080/v1/files/src/pkg?type=directory&parents=true"

# Extract a tarball (plain or gzipped) into a directory
curl -sf -X PUT --data-binary @repo.tar.gz "localhost:8080/v1/files/src?extract=tar"

# Delete recursively
curl -sf -X DELETE "localhost:8080/v1/files/src?recursive=true"

# Move or copy (missing parents of the destination are created)
curl -sf -X POST "localhost:8080/v1/files/src/main.py:move?destination=lib/main.py"
curl -sf -X POST "localhost:8080/v1/files/src:copy?destination=backup/src"

# Probes
curl -sf localhost:8080/v1/health
curl -sf localhost:8080/v1/metadata
```

### grpcurl (ProcessService)

```bash
# Synchronous execution
grpcurl -plaintext -d '{"config":{"command":["echo","hello"]}}' \
  localhost:9090 process.v1.ProcessService/Execute

# Allow the RPC 10 seconds, but stop the program after 0.2 seconds.
# The response includes retained output and TIME_LIMIT_EXCEEDED.
grpcurl -plaintext -max-time 10 \
  -d '{"config":{"command":["sh","-c","printf started; exec sleep 30"]},"timeLimit":"0.2s","stdoutLimitBytes":"1024","stderrLimitBytes":"1024"}' \
  localhost:9090 process.v1.ProcessService/ExecuteWithLimits

# Streaming execution: watch InitEvent → stdout chunks → ExitEvent
grpcurl -plaintext -d '{"config":{"command":["sh","-c","for i in 1 2 3; do echo $i; sleep 1; done"]}}' \
  localhost:9090 process.v1.ProcessService/Start

# PTY execution: stty and tty only succeed with a real terminal attached,
# so this verifies genuine PTY allocation (expect "24 80" and /dev/pts/N)
grpcurl -plaintext \
  -d '{"config":{"command":["sh","-c","stty size && tty"]},"pty":{"cols":80,"rows":24}}' \
  localhost:9090 process.v1.ProcessService/Start
```

### Python (REST)

```python
import os
from pathlib import Path

import requests

REST = f"http://{os.environ['SANDBOXD_REST_ADDR']}/v1"

# Upload code over REST
requests.put(
    f"{REST}/files/main.py",
    data=Path("main.py").read_bytes(),
    headers={"Content-Type": "application/octet-stream"},
).raise_for_status()
```

Use `grpcurl` above for direct ProcessService calls, or use the supported
[Python SDK](#agent-sandbox-sdk-access), which bundles the generated gRPC
stubs and manages connectivity and sandbox lifecycle.

### Go

```go
conn, _ := grpc.NewClient(os.Getenv("SANDBOXD_GRPC_ADDR"),
	grpc.WithTransportCredentials(insecure.NewCredentials()))
client := processv1.NewProcessServiceClient(conn)
resp, _ := client.Execute(ctx, &processv1.ExecuteRequest{
	Config: &processv1.ProcessConfig{Command: []string{"python3", "main.py"}},
})
fmt.Println(resp.GetExitCode(), string(resp.GetStdout()))
```

## Agent Sandbox SDK access

`sandboxd` binds the pod network (`0.0.0.0` by default), but the SDKs do not
auto-detect it. They select the runtime and transport explicitly. The Go SDK
and both Python client variants (synchronous and asynchronous) can use a direct
**pod port-forward** for `:8080` and `:9090`. From inside the cluster, both
SDKs can instead dial the Pod IP or the Sandbox's headless Service directly.
Filesystem calls use REST and `Run` uses gRPC. These SDK modes connect to the
pod without the `sandbox-router`. The router can proxy both protocols, so a
plain gRPC client can also reach `sandboxd` through it by sending `x-sandbox-id`
and `x-sandbox-port: 9090` on every RPC (see
[Native gRPC](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/sandbox-router/README.md#native-grpc)).

> **Where commands run:** `ProcessService` executes commands inside the
> container that hosts `sandboxd` (see
> [Deployment topologies](#deployment-topologies)). With topology A the base
> `sandboxd` image is minimal (a shell + coreutils), so `Run` can use `sh`,
> `cat`, `ls`, etc. out of the box; for a language runtime, either build a
> sandboxd image that includes it (A) or inject sandboxd into an image that
> already has it (B). Files written over REST land in the `/workspace`
> volume.

**Go** — select the runtime via `Options`:

```go
sb, _ := sandbox.New(ctx, sandbox.Options{
    WarmPoolName: "my-pool",
    Runtime:      sandbox.RuntimeSandboxd, // pod port-forward; REST + gRPC
})
_ = sb.Open(ctx)
_ = sb.Write(ctx, "src/notes.txt", data)       // PUT /v1/files/...
res, _ := sb.Run(ctx, "cat src/notes.txt")     // gRPC ProcessService.Execute
_ = sb.Delete(ctx, "src", true)                // sandboxd-only
```

For an in-cluster caller, set `Connectivity` explicitly. Service connectivity
requires `spec.service: true` on the Sandbox template; Pod IP connectivity
does not, but it carries the risk of addressing a recycled Pod IP. Both modes
must also be allowed by the template's network policy. The default `Managed`
policy allows ingress only from `sandbox-router`, so direct clients require a
custom `spec.networkPolicy.ingress` rule that admits the caller (normally on
TCP ports `8080` and `9090`). Supplying `spec.networkPolicy` replaces all
secure defaults, so preserve every required ingress and egress rule. Use
`networkPolicyManagement: Unmanaged` only when another policy system provides
equivalent isolation.

```go
sb, _ := sandbox.New(ctx, sandbox.Options{
    WarmPoolName: "my-pool",
    Runtime:      sandbox.RuntimeSandboxd,
    Connectivity: sandbox.ConnectivityInClusterService,
})
```

**Python** — select the runtime via the connection config:

```python
from k8s_agent_sandbox import SandboxClient
from k8s_agent_sandbox.models import SandboxdPodTunnelConnectionConfig

client = SandboxClient(connection_config=SandboxdPodTunnelConnectionConfig())
sandbox = client.create_sandbox(warmpool="my-pool")
try:
    sandbox.files.write("src/notes.txt", b"hello\n")  # PUT /v1/files/...
    result = sandbox.commands.run("cat src/notes.txt")  # gRPC Execute
    sandbox.files.delete("src", recursive=True)        # sandboxd-only
finally:
    sandbox.terminate()
```

An in-cluster Python client can use the reported Service FQDN or Pod IP
directly, with no port-forward. The same REST and gRPC calls above work with
either explicit mode:

```python
from k8s_agent_sandbox.models import SandboxdInClusterConnectionConfig

client = SandboxClient(
    connection_config=SandboxdInClusterConnectionConfig(mode="in-cluster-service")
)
# Use mode="in-cluster-pod-ip" to select status.podIPs instead; neither mode falls back.
```

The client ServiceAccount needs `get` permission on the namespaced Sandbox,
and the Sandbox NetworkPolicy must admit the client on both sandboxd ports.
See the Python SDK README for the full synchronous and asynchronous examples.

The Python gRPC path requires the `grpc` extra: `pip install "k8s-agent-sandbox[grpc]"`.

## Security model

- **Network containment:** both ports bind `0.0.0.0` by default so the daemon
  is reachable on the pod network through the Pod IP or a Service.
  Containment is provided by **pod isolation and NetworkPolicy**, not
  loopback binding; pass `--listen-host=127.0.0.1` to restrict to loopback
  for local development.
- **Transport authentication:** `sandboxd` does not terminate TLS. By default
  it does not authenticate clients either; `--auth-token-sha256` (or
  `--auth-token-file`) adds a bearer token check (see [Client authentication](#client-authentication)). Pod
  port-forward access is authorized by the Kubernetes API server. Protect
  direct pod-network access with NetworkPolicy, a service mesh or mTLS proxy,
  or another trusted transport boundary, with or without the token.
- **Path confinement:** every file path (and process `cwd`) is resolved with
  symlink evaluation and rejected unless it stays under `--root-dir`.
- **Metadata hygiene:** `/v1/metadata` only serves env vars matching
  `--metadata-env-prefix`, and names containing credential markers
  (`TOKEN`, `SECRET`, `PASSWORD`, `PASSWD`, `CRED`, `KEY`, `AUTH`,
  `BEARER`, `PRIVATE`, `CERT`) are always withheld.
  Never inject orchestrator credentials, Kubernetes API tokens, or cloud IAM
  keys into the sandbox environment.
- **Process hygiene:** children run in their own process groups; daemon
  shutdown SIGTERMs them, waits a grace period, then SIGKILLs stragglers.
- **Process user:** every command runs as the daemon's own user unless the
  deployment opts in twice: it gives the daemon the privilege to change user,
  and it sets `--run-as-uid-range`, `--run-as-gid-range` and
  `--run-as-default-user`. The caller is then trusted to name the user, as it
  is already trusted to name the command, so whoever can call the API can run
  a command as any user in the range. Code inside the sandbox must not be able
  to make that call, so `sandboxd` starts with these flags only when it has
  `--auth-token-sha256`, which keeps the token out of the sandbox. The file
  API still runs as the daemon's user, root, and a named user can redirect it
  with a symbolic link. See
  [Running a command as another user](#running-a-command-as-another-user).

## Client authentication

With `--auth-token-sha256=<hex>` sandboxd requires a bearer token whose SHA-256
digest is `<hex>` on:

- every gRPC call, as the `authorization` metadata value `Bearer <token>`.
  Calls without it fail with `UNAUTHENTICATED`. This covers every service on
  the gRPC port, server reflection included;
- every REST request except `GET /v1/health`, `/v1/metadata` included, as the
  header `Authorization: Bearer <token>`. Requests without it get `401` with
  `{"code":"UNAUTHENTICATED"}` and `WWW-Authenticate: Bearer`.

Either transport also accepts the bare token in `X-Sandboxd-Token: <token>`
(`x-sandboxd-token` in gRPC metadata). Use it through the `sandbox-router`,
which drops `Authorization` before it forwards a request. A router enforcing
TokenReview or scoped-token auth does not read this header, so also send its
own credential in `Authorization`:

```bash
curl -sf -H "Authorization: Bearer $ROUTER_TOKEN" \
  -H "X-Sandboxd-Token: $TOKEN" \
  -H "X-Sandbox-ID: my-sandbox" -H "X-Sandbox-Port: 8080" \
  "$ROUTER_URL/v1/files/src"
```

The Go, Python, and TypeScript SDKs send the sandboxd token in
`X-Sandboxd-Token` through the router.

`/v1/health` stays open so a kubelet `httpGet` readiness probe works without
the token. Comparison is constant time.

Pass the digest, not the token. Whatever is in a pod's command line or
environment is copied: into the pod spec, into objects other controllers
derive from it (e.g. a Kueue `Workload`), and into the environment of every
process sandboxd starts, where code in the sandbox can print it. A digest in
those places reveals nothing. The orchestrator mints a token per sandbox,
keeps it in memory, and puts only its digest in the pod:

```yaml
containers:
- name: runtime
  args: ["--auth-token-sha256=9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"]
```

```bash
TOKEN=$(head -c 32 /dev/urandom | base64)
DIGEST=$(printf %s "$TOKEN" | sha256sum | cut -d' ' -f1)
```

Where a token must reach the daemon itself, mount it from a Secret and pass
`--auth-token-file=<path>` instead; whitespace around the token is ignored,
and a missing or empty file is a startup error. Set at most one of the two
flags. `sandboxd` refuses `--auth-token-file` together with the run-as flags
(see [Running a command as another user](#running-a-command-as-another-user)).

The token authenticates the client that drives the sandbox. It is defense in
depth beside NetworkPolicy, not a replacement for it: it covers traffic a
policy does not see or no longer matches. Code running inside the sandbox
already has the API's reach, so the token is not meant to stop it; give each
sandbox its own token so one sandbox's token opens no other.

```bash
curl -sf -H "Authorization: Bearer $TOKEN" localhost:8080/v1/files/src/main.py
grpcurl -plaintext -H "authorization: Bearer $TOKEN" \
  -d '{"config":{"command":["echo","hello"]}}' localhost:9090 process.v1.ProcessService/Execute
```

## Running a command as another user

By default every command runs as the user `sandboxd` itself runs as. In a
sandbox that several people share, each person's commands can instead run as
that person's own Linux user. Ordinary file modes then keep one person's files
and running sessions away from another person's commands. A request names the
user in `ProcessConfig.user`:

```bash
grpcurl -plaintext -H "authorization: Bearer $TOKEN" \
  -d '{"config":{"command":["id"],"user":{"uid":1001,"gid":1001,"supplementaryGids":[2000]}}}' \
  localhost:9090 process.v1.ProcessService/Execute
```

`Start` (with or without a PTY), `Execute` and `ExecuteWithLimits` accept the
field. `WriteStdin`, `SendSignal`, `ResizeTTY`, a cancelled stream and daemon
shutdown treat the process like any other.

The feature is off until the deployment does all of the following. With the
flags set, `sandboxd` checks the rest at startup and exits with an error that
says what is missing.

- Pass `--run-as-uid-range=<min>-<max>`, `--run-as-gid-range=<min>-<max>` and
  `--run-as-default-user=<uid>:<gid>`. Both ranges are inclusive. Set all three
  flags or none.
- Pass `--auth-token-sha256` (see
  [Client authentication](#client-authentication)). The caller names the user,
  so without a token any command in the sandbox could call the API on
  localhost and run as every other user. `sandboxd` refuses
  `--auth-token-file` with these flags: a mounted token file is often readable
  by every user in the sandbox, and a Kubernetes Secret volume is mode `0644`
  unless you set `defaultMode`. Every user can read the digest in the daemon's
  command line, so use a long random token, as in the example in that section.
- Run `sandboxd` as root, with the capabilities `CAP_SETUID`, `CAP_SETGID`,
  `CAP_KILL` and `CAP_CHOWN`. `CAP_SETUID` and `CAP_SETGID` change the user and
  groups, `CAP_KILL` lets the daemon signal the command afterwards, and
  `CAP_CHOWN` lets it give the command its pipes or terminal. The published
  image runs as user `1000`, so set the user in the security context.

Drop every other capability:

```yaml
containers:
- name: runtime
  securityContext:
    runAsUser: 0
    capabilities:
      drop: ["ALL"]
      add: ["SETUID", "SETGID", "KILL", "CHOWN"]
```

`sandboxd` does not run commands as another user when it is not root itself. A
daemon that is not root would need file capabilities on its binary. Its child
would keep them across the change of user, and a request whose command is the
`sandboxd` binary would start a second daemon that has them.

`sandboxd` applies these rules to every request:

- A request that names no user runs its command as `--run-as-default-user`.
  No command runs as the daemon's own user, so leaving the user out is not a
  way around the ranges.
- The `uid`, the `gid` and every entry of `supplementary_gids` must be inside
  the matching range. `0` is never accepted, whatever the range says, so a
  caller cannot ask for root. A request that breaks this rule fails with
  `PERMISSION_DENIED` and nothing runs. Without the flags, every request that
  names a user fails that way.
- The command gets exactly the named groups. It does not keep the daemon's
  supplementary groups, and an empty `supplementary_gids` leaves it with none.
- The command holds no capabilities and cannot gain any. `sandboxd` sets
  `no_new_privs` on every command, so a setuid program such as `sudo`, or a
  file with capabilities, gives the command and its children nothing.
  `sandboxd` also refuses to start with the flags set while it holds ambient
  capabilities, because every command would inherit them.
- `sandboxd` does not look the IDs up in `/etc/passwd`, so they need no entry
  there. The environment is the same as without a user: the daemon's own
  environment plus `env_vars`, with `PWD` set to the working directory. Set
  `HOME`, `USER` and similar variables in `env_vars`, and keep out of the
  daemon's environment anything that a user must not read.
- `cwd` is confined to `--root-dir` as before. `sandboxd` resolves and enters
  it as the command's user, so that user must be able to enter the working
  directory, which is `--root-dir` when `cwd` is unset. Otherwise the command
  fails to start with `PERMISSION_DENIED`.
- The named user owns the command's pipes or terminal, so the command can open
  `/dev/stdout`, `/dev/stderr` and its terminal by path.

A process that leaves its process group, for example with `setsid`, outlives
its request, as it does without a user. To end everything that a user still
runs, run `kill -9 -1` as that user.

The REST file API does not take a user. It reads and writes as the daemon's
own user, which is root with these flags, and it follows symbolic links that
stay inside `--root-dir`. A named user can create such a link wherever it may
write, so a file API call on a path that a named user can write to is not
safe:

- Root owns the files and directories that the file API creates, and any
  others that the image or the daemon placed under `--root-dir`. With only
  the four capabilities, root still passes the owner check on them. A named
  user can point a symbolic link at a root-owned file or directory, and a
  file API call on the link reads that file, even one with mode `0600`,
  replaces it, or creates a file in that directory, although the user itself
  could do none of these.
- With `CAP_DAC_OVERRIDE`, which a container holds unless it drops it, the
  file API also ignores the modes of other users' files. A link then lets a
  named user read or replace any file under `--root-dir`.
- With only the four capabilities, the file API cannot read a file that only
  another non-root user may read, and cannot write into a directory that only
  another non-root user may write to.

Until the file API takes a user, do not call it on a path that passes through
a directory a named user can write to. Read and write a user's files with a
command that runs as that user, for example `cat` or `tee`. Keep a file that a
named user must not read or change outside `--root-dir`, or give it an owner
other than root and a mode that keeps the named users out.

A runtime that predates `ProcessConfig.user` ignores the field and runs the
command as its own user. Before relying on the field, confirm that the runtime
supports it, for example by running `id -u` as a named user.

Anything that can call the API can run a command as any user in the range. See
the process user entry in the [Security model](#security-model).

## Local development

```bash
# Build
make build-sandboxd

# Run against a scratch workspace
mkdir -p /tmp/ws
bin/sandboxd --root-dir=/tmp/ws

# Test
go test ./packages/sandboxd/... -race
```
