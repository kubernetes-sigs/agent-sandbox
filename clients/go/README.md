# Go Client SDK for Agent Sandbox

This Go client provides a simple, high-level interface for creating and interacting with
sandboxes managed by the Agent Sandbox controller. It handles the full SandboxClaim lifecycle
(creation, readiness, cleanup) so callers only need to think about running commands and
transferring files.

It supports three connectivity modes: **Gateway** (Kubernetes Gateway API), **Port-Forward**
(native SPDY tunnel), and **Direct URL** (in-cluster or custom domain).

## Architecture

The client operates in three connectivity modes:

1. **Gateway Mode:** Traffic flows from the Client -> Cloud Load Balancer (Gateway)
   -> Router Service -> Sandbox Pod. The client watches the Gateway resource for an external IP.
2. **Port-Forward Mode:** Traffic flows from the Client -> SPDY tunnel -> Router
   Service -> Sandbox Pod. Uses `client-go/tools/portforward` natively, no `kubectl` required (ideal for local development and CI).
3. **Direct URL Mode:** The client connects directly to a provided `APIURL`, bypassing
   discovery. Useful for in-cluster agents or custom domains.

## Prerequisites

- A running Kubernetes cluster with a valid kubeconfig (or in-cluster config). This is required even in Direct URL mode because the client creates Kubernetes clientsets for SandboxClaim lifecycle management.
- The [**Agent Sandbox Controller**](https://github.com/kubernetes-sigs/agent-sandbox?tab=readme-ov-file#installation) installed.
- The **Sandbox Router** deployed in the target namespace, or in another namespace named by `RouterNamespace` (see [sandbox-router](https://github.com/kubernetes-sigs/agent-sandbox/tree/main/sandbox-router/README.md) and its [deployment manifests](https://github.com/kubernetes-sigs/agent-sandbox/tree/main/sandbox-router/deploy)). *(Note: If you are using a specific tagged release, replace `main` in these URLs with your version tag.)*
- A `SandboxWarmPool` created in the target namespace.
- Go 1.26+.

## Installation

```bash
go get sigs.k8s.io/agent-sandbox/clients/go/sandbox
```

## Versioning and Releases

The Go SDK is currently published from the repository's root Go module.
That means repository tags such as `v0.1.0` are also the SDK versions for:

```bash
go get sigs.k8s.io/agent-sandbox/clients/go/sandbox@v0.1.0
```

To follow the most recent repository release, use:

```bash
go get sigs.k8s.io/agent-sandbox/clients/go/sandbox@latest
```

## Usage Examples

`NewClient` returns a `*Client` that manages multiple sandboxes.
`CreateSandbox` returns an open `*Sandbox` handle. Command, file, and lifecycle
operations (`Run`, `Open`, `Close`, and `Disconnect`) use that handle, named `sb`
in the examples below.

### 1. Gateway Mode

Use this when running against a cluster with a public Gateway IP. The client automatically
discovers the Gateway address.

```go
client, err := sandbox.NewClient(ctx, sandbox.Options{
    GatewayName:      "external-http-gateway",
    GatewayNamespace: "default",
})
if err != nil { log.Fatal(err) }
defer client.DeleteAll(ctx)

sb, err := client.CreateSandbox(ctx, "my-sandbox-pool", "default")
if err != nil { log.Fatal(err) }

result, err := sb.Run(ctx, "echo 'Hello from Cloud!'")
if err != nil { log.Fatal(err) }
fmt.Println(result.Stdout)
```

### 2. Port-Forward Mode

Use this for local development or CI. If you omit `GatewayName` and `APIURL`, the client
automatically establishes an SPDY port-forward tunnel to the Router Service.

```go
client, err := sandbox.NewClient(ctx, sandbox.Options{
    RouterNamespace: "agent-sandbox-system",
})
if err != nil { log.Fatal(err) }
defer client.DeleteAll(ctx)

sb, err := client.CreateSandbox(ctx, "my-sandbox-pool", "default")
if err != nil { log.Fatal(err) }

result, err := sb.Run(ctx, "echo 'Hello from Local!'")
if err != nil { log.Fatal(err) }
fmt.Println(result.Stdout)
```

### 3. Direct URL Mode

Use `APIURL` to bypass discovery entirely. Useful for:

- **Internal Agents:** Running inside the cluster (connect via K8s DNS).
- **Custom Domains:** Connecting via HTTPS (e.g., `https://sandbox.example.com`).

```go
client, err := sandbox.NewClient(ctx, sandbox.Options{
    APIURL: "http://sandbox-router-svc.agent-sandbox-system.svc.cluster.local:8080",
})
if err != nil { log.Fatal(err) }
defer client.DeleteAll(ctx)

sb, err := client.CreateSandbox(ctx, "my-sandbox-pool", "default")
if err != nil { log.Fatal(err) }

entries, err := sb.List(ctx, ".")
if err != nil { log.Fatal(err) }
fmt.Println(entries)
```

With `Runtime: sandbox.RuntimeSandboxd` in `sandbox.Options`, `sb.List(ctx, ".", sandbox.WithRecursive(), sandbox.WithMaxDepth(2))` also lists nested entries. The default legacy runtime returns `ErrUnsupportedByRuntime`.

### 4. Custom Ports

If your sandbox runtime listens on a port other than 8888, specify `ServerPort`.

```go
client, err := sandbox.NewClient(ctx, sandbox.Options{
    ServerPort:      3000,
    RouterNamespace: "agent-sandbox-system",
})
```

### File Operations

```go
// Write a file (must be a plain filename, no directory separators).
// Paths like "dir/script.py" are rejected with an error.
err := sb.Write(ctx, "script.py", []byte("print('hello')"))

// Stream a large file without buffering it in memory. Streaming uploads use
// one request attempt because an io.Reader cannot generally be replayed.
// Legacy runtime uploads use HTTP chunked transfer encoding, so the runtime
// and any proxy in front of it must accept requests without Content-Length.
// (The example requires imports for os and log.)
file, err := os.Open("model.bin")
if err != nil { log.Fatal(err) }
defer file.Close()
if err := sb.WriteReader(ctx, "model.bin", file); err != nil {
    log.Fatal(err)
}

// Read a file
data, err := sb.Read(ctx, "script.py")

// Stream a large download into a caller-owned destination. ReadTo never closes
// the destination and writes at most MaxDownloadSize bytes.
download, err := os.Create("model-copy.bin")
if err != nil { log.Fatal(err) }
defer download.Close()
written, err := sb.ReadTo(ctx, "model.bin", download)
if err != nil { log.Fatal(err) }
fmt.Printf("downloaded %d bytes\n", written)

// Check existence
exists, err := sb.Exists(ctx, "script.py")

// Get a file's type, size, mode, and modification time (sandboxd runtime only)
info, err := sb.Stat(ctx, "script.py")

// Create a directory, rename a file, and copy it (sandboxd runtime only)
err = sb.Mkdir(ctx, "out/logs", true) // parents
if err != nil { log.Fatal(err) }
err = sb.Move(ctx, "script.py", "out/script.py", false) // overwrite
if err != nil { log.Fatal(err) }
err = sb.Copy(ctx, "out/script.py", "backup.py", false)
if err != nil { log.Fatal(err) }

// Unpack a tar archive, optionally gzipped, into a directory (sandboxd runtime only)
archive, err := os.Open("repo.tar.gz")
if err != nil { log.Fatal(err) }
defer archive.Close()
err = sb.Extract(ctx, "repo", archive)
if err != nil { log.Fatal(err) }

// Add to the end of a file (sandboxd runtime only)
err = sb.Write(ctx, "app.log", []byte("more\n"), sandbox.WithAppend())
if err != nil { log.Fatal(err) }

// Create a file, or fail with a 412 HTTPError if it exists (sandboxd runtime only)
err = sb.Write(ctx, "new.txt", []byte("hi"), sandbox.WithCreateOnly())
```

`Move()` and `Copy()` do not retry unless you pass `WithMaxAttempts`, because a
repeat after a lost response fails. `Extract()` never retries, because it
streams the archive once, and the unpack is not atomic. `Write()` and `WriteReader()` with
`WithAppend()` or `WithCreateOnly()` behave the same way, and an append is not
atomic.

`Read()` and `ReadTo()` responses are capped by `MaxDownloadSize` (256 MB by
default). `Run()` responses are capped at 16 MB; `List()`/`Exists()`/`Stat()` at 8 MB.

### Runtime Health and Metadata

With `RuntimeSandboxd`, query the in-sandbox daemon. The legacy runtime returns
`ErrUnsupportedByRuntime`. Neither call retries unless you pass
`WithMaxAttempts`.

```go
health, err := sb.Health(ctx)   // health.Status, health.UptimeSeconds
meta, err := sb.Metadata(ctx)   // meta.Env (non-sensitive, SANDBOX_-prefixed by default)
```

### Streaming Commands (sandboxd)

`sb.Commands().Start` runs a command with the same shell-string semantics as
`Run` (`/bin/sh -c`), but lets you read output before the command exits. It needs
`RuntimeSandboxd` and a gRPC connection established through pod port-forward,
`ConnectivityRouterPortForward`, or in-cluster connectivity. The legacy runtime
and a REST-only `APIURL` return `ErrUnsupportedByRuntime`. This does not add a
Gateway+sandboxd connection mode.

The example assumes `sb` is already open with `RuntimeSandboxd`. Import
`context`, `io`, `os`, `time`, and the `sandbox` SDK package:

```go
func streamCommand(ctx context.Context, sb *sandbox.Sandbox) (int, error) {
    handle, err := sb.Commands().Start(ctx,
        "echo starting; sleep 1; echo done",
        sandbox.WithTimeout(10*time.Minute))
    if err != nil { return 0, err }
    defer handle.Close()

    exitCode := 0
    for {
        event, err := handle.Recv()
        if err == io.EOF { return exitCode, nil }
        if err != nil { return 0, err }
        switch event.Type {
        case sandbox.ProcessEventStdout:
            if _, err := os.Stdout.Write(event.Data); err != nil { return 0, err }
        case sandbox.ProcessEventStderr:
            if _, err := os.Stderr.Write(event.Data); err != nil { return 0, err }
        case sandbox.ProcessEventExit:
            exitCode = event.ExitCode
        }
    }
}
```

`Start` waits for the daemon's initial process ID, not the first output. A short
command may already have exited by then. `ProcessID()` is a daemon-local virtual
ID, not an OS PID or a durable identity across daemon restarts.

Output events contain raw byte chunks, not necessarily complete lines or valid
UTF-8. stdout and stderr remain separate and have no guaranteed global ordering;
the SDK does not accumulate output. A nonzero exit code is a command result,
not an SDK error. Continue reading **after the exit event to `io.EOF`** to check
the final RPC status. Missing required events are protocol errors, and wrapped
gRPC errors retain their status code.

The caller context and a positive `WithTimeout` bound the **whole stream**,
including startup. `Start` does not apply the default `RequestTimeout` and does
not have a separate startup-only timeout. Close the handle or cancel its context
when you stop reading; `Close` is idempotent and cancels only this session, not
the shared connection or SandboxClaim. A nil Close error is local cleanup, not
confirmation that the remote process has already been killed. This is not detach.

To request graceful shutdown from another goroutine, keep the Start context
alive and give the signal RPC its own bounded context:

```go
signalCtx, cancelSignal := context.WithTimeout(ctx, 5*time.Second)
defer cancelSignal()
err := handle.SendSignal(signalCtx, sandbox.SignalSIGTERM)
```

Only `SignalSIGINT`, `SignalSIGTERM`, and `SignalSIGKILL` are supported.
Signal success is not an exit acknowledgement; continue the original receive
loop through Exit + EOF. Signal failures, or cancelling only `signalCtx`, do not
cancel that loop. SIGINT/SIGTERM may be trapped or ignored: the original process
deadline or `Close` provides a final cancellation boundary. Do not cancel Start
before trying to send a graceful-stop signal. The handle uses its original
connection and process identity even if the Sandbox later reconnects.

Each handle permits one active `Recv`; a concurrent second call returns
`ErrConcurrentRecv` without ending the session. Signals and Close may run
concurrently with the receive loop. Explicit cancellation, timeout, handle Close,
and the parent Sandbox's Close/Disconnect release session resources even if
nobody calls Recv again. Parent Close still deletes the claim; Disconnect does
not. The SDK does not read, drain or discard output in the background, so a
caller that stops consuming without cancelling can retain resources and block
the process through backpressure. Unconsumed ordinary EOF or transport faults
are not guaranteed to be discovered automatically.

To feed the process input, call `handle.WriteStdin(ctx, data)`, then
`handle.CloseStdin(ctx)` to send EOF. Writes are sent in chunks of at most 1 MiB
and serialized per handle. They are not retried, so a failed write may have
delivered a prefix.

Pass `sandbox.WithPTY(cols, rows)` to `Start` to run the command on a
pseudo-terminal. Both dimensions must be in `[1, 65535]`, and `Start` rejects
anything else with `InvalidArgument`. On a PTY, the daemon merges stderr into the
stdout stream, and `CloseStdin` returns `FailedPrecondition` because the terminal
ends input with Ctrl-D instead. Call `handle.ResizeTTY(ctx, cols, rows)` to
update the window size while the process runs. `Run` rejects `WithPTY`; use
`Start` for interactive programs.

`Start` never retries non-idempotent process creation and rejects
`WithMaxAttempts(n)` when `n > 1`. Transport attempts before a request reaches
the service are not a guarantee of repeated command execution. Reattachment and
automatic process recreation are not provided by this API.

### 5. Custom TLS / Transport

If your Gateway uses HTTPS with a private CA, provide a custom transport:

```go
tlsConfig := &tls.Config{RootCAs: myCAPool}
client, err := sandbox.NewClient(ctx, sandbox.Options{
    GatewayName:   "external-https-gateway",
    GatewayScheme: "https",
    HTTPTransport: &http.Transport{TLSClientConfig: tlsConfig},
})
```

### Multi-Sandbox Management

```go
client, err := sandbox.NewClient(ctx, sandbox.Options{
    RouterNamespace: "agent-sandbox-system",
})
stop := client.EnableAutoCleanup() // cleanup on SIGINT/SIGTERM
defer stop()
defer client.DeleteAll(ctx)

sb1, _ := client.CreateSandbox(ctx, "python-pool", "default")
sb2, _ := client.CreateSandbox(ctx, "node-pool", "default")

// List tracked sandboxes
for _, key := range client.ListActiveSandboxes() {
    fmt.Printf("  %s/%s\n", key.Namespace, key.ClaimName)
}

// Re-attach to existing sandbox by claim name
sb, _ := client.GetSandbox(ctx, sb1.ClaimName(), "default")

// Label the claims a client creates (Options.Labels), then list by label
labeled, err := sandbox.NewClient(ctx, sandbox.Options{Labels: map[string]string{"app": "agent"}, RouterNamespace: "agent-sandbox-system"})
if err != nil { log.Fatal(err) }
defer labeled.DeleteAll(ctx)

sb3, err := labeled.CreateSandbox(ctx, "python-pool", "default")
if err != nil { log.Fatal(err) }

names, err := labeled.ListAllSandboxes(ctx, "default", sandbox.WithLabelSelector("app=agent"))
if err != nil { log.Fatal(err) }
fmt.Println(names) // includes sb3.ClaimName()

// Expire claims on their own (Options.ShutdownAfter)
ttl, err := sandbox.NewClient(ctx, sandbox.Options{ShutdownAfter: time.Hour, RouterNamespace: "agent-sandbox-system"})
if err != nil { log.Fatal(err) }
defer ttl.DeleteAll(ctx)

// Keep expired claims so callers can tell they expired
// (Options.ShutdownPolicy, or sandbox.WithShutdownPolicy per call)
// extv1beta1 is imported as:
//   extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
keep, err := sandbox.NewClient(ctx, sandbox.Options{
    ShutdownAfter:   time.Hour,
    ShutdownPolicy:  extv1beta1.ShutdownPolicyRetain,
    RouterNamespace: "agent-sandbox-system",
})
if err != nil { log.Fatal(err) }
defer keep.DeleteAll(ctx)
```

Passing an empty namespace uses the client's `Options.Namespace`.

## Configuration

All options are documented on the `Options` struct in
[options.go](sandbox/options.go). Key fields:

- `WarmPoolName`: passed per-sandbox to `CreateSandbox`.
- `Env`: environment variables to inject into the `SandboxClaim`. Setting this
  forces a cold start from the warm pool template instead of adopting a
  pre-warmed pod, which may increase startup latency. SandboxTemplate must
  set `envVarsInjectionPolicy: Allowed`, or `Overrides` to also replace
  variables the template sets.
- `Labels`: labels added to every `SandboxClaim` the client creates.
- `ShutdownAfter`: expire every claim this client creates after this long, so a
  crashed client does not leak sandboxes. Unset by default (no expiry).
- `ShutdownPolicy`: `Delete`, `DeleteForeground`, or `Retain` for expired
  claims. Defaults to `Delete` when `ShutdownAfter` or
  `TTLSecondsAfterFinished` is set.
- `TTLSecondsAfterFinished`: seconds to keep a claim after its workload
  finishes. Unset by default.
- `Connectivity`: `port-forward` (default), `router-port-forward`,
  `in-cluster-service`, or `in-cluster-pod-ip`. `router-port-forward`
  port-forwards the sandbox-router, which proxies sandboxd's REST and gRPC
  APIs. gRPC (`Run`, `Start`, and watchers) needs sandbox-router v1.0.9 or
  later. The router's `ProxyTimeout` caps each REST request. Current routers dial the stored pod IP only
  when it is a loopback address. With an older router, set
  `DisablePodIPRouting: true` to route by cache or DNS instead of a stored pod
  IP when the router has `--cache-enabled` or the Sandbox has a headless
  Service. Also set it with `--authz-mode=scoped-token`, which rejects requests
  that carry the header.
- `SandboxdAuthToken`: token for a sandboxd started with `--auth-token-sha256`
  or `--auth-token-file` (`RuntimeSandboxd` only). The SDK sends it as
  `Authorization: Bearer`, or as `X-Sandboxd-Token` with `router-port-forward`
  because the router strips `Authorization`. It is not encrypted on the wire.
- `RouterAuthToken`: the sandbox-router's own token, for a router started with
  `--authz-mode=tokenreview` or `scoped-token`. Requires `router-port-forward`.
  The SDK sends it as `Authorization: Bearer`, and the router strips it before
  forwarding. A [scoped token](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/sandbox-router/README.md#scoped-token-authorizer)
  binds one Sandbox, so use one `Client` per Sandbox and set
  `DisablePodIPRouting: true`.
- `RouterNamespace`: namespace of `sandbox-router-svc` for the port-forward
  modes that go through the router. Defaults to the claim namespace. Set it to
  `agent-sandbox-system` when using the shipped router manifests, which deploy
  the router there.
- `GatewayName`: set to enable Gateway mode.
- `APIURL`: set for Direct URL mode (takes precedence over `GatewayName`).
- `TracerProvider`: OpenTelemetry integration.
- `MeterProvider`: OpenTelemetry metrics integration. See
  [Metrics](#metrics).

## Metrics

The client records three latency histograms, in seconds:

- `sandbox.client.discovery.latency` measures how long connecting to a
  sandbox takes. It covers every connectivity mode and both the initial
  connect and reconnects. Each observation carries a `mode` attribute
  (`gateway`, `port_forward`, `sandboxd_pod_tunnel`, `in_cluster_pod_ip`,
  `in_cluster_service`, `direct`, or `unknown` for a caller-supplied
  strategy) and a `status` attribute (`success` or `failure`). The
  `gateway`, `port_forward`, and `sandboxd_pod_tunnel` values match the
  Python SDK's spellings; both router port-forward transports record
  `port_forward`, as in the Python SDK. The remaining values are Go-only:
  the Python SDK does not record those transports.
- `sandbox.client.suspend.latency` measures how long `Suspend` takes,
  including the wait for the sandbox to reach the Suspended condition. Each
  observation carries a `status` attribute (`success` or `failure`).
- `sandbox.client.resume.latency` measures how long `Resume` takes,
  including the readiness wait and the reconnect. Each observation carries
  a `status` attribute (`success` or `failure`).

A canceled operation records no sample: the client stops at an arbitrary
point, so its duration would skew the histogram. Timeouts run to their full
budget and are recorded as `status=failure`.

The OTel Prometheus exporter renders these histograms as
`sandbox_client_discovery_latency_seconds`,
`sandbox_client_suspend_latency_seconds`, and
`sandbox_client_resume_latency_seconds`. The Python SDK still exports
millisecond histograms named `sandbox_client_*_latency_ms`; the rename to
seconds is tracked in
[#2340](https://github.com/kubernetes-sigs/agent-sandbox/issues/2340),
so one dashboard query does not cover both SDKs yet. The
[`gkeextensions/snapshots`](gkeextensions/snapshots/) extension does not
record a restore latency metric yet, so the Python SDK's snapshot restore
metric has no Go counterpart.

Unless `MeterProvider` is set, the histograms are recorded through the
global OpenTelemetry meter provider (`otel.GetMeterProvider()`), which is a
noop until the application configures a real provider. Set `MeterProvider`
to record through a provider the client controls:

```go
client, err := sandbox.NewClient(ctx, sandbox.Options{
    WarmPoolName:  "my-pool",
    MeterProvider: sdkmetric.NewMeterProvider(/* readers, views */),
})
```

Operations accept `WithTimeout` for a total operation timeout. HTTP operations
override their default request timeout; sandboxd gRPC commands use the caller
context unless an explicit timeout is supplied. Retry options depend on the
operation: in particular, streaming `Start` rejects attempts greater than one.

```go
result, err := sb.Run(ctx, "make build", sandbox.WithTimeout(10*time.Minute))
```

`Run` and `Commands.Start` also take `WithEnv` and `WithWorkingDir`
(RuntimeSandboxd only; the legacy runtime returns `ErrUnsupportedByRuntime`).
`WithEnv` is merged over the sandbox's environment, and the directory is relative
to the sandbox root:

```go
result, err := sb.Run(ctx, "make build",
    sandbox.WithEnv(map[string]string{"CI": "1"}),
    sandbox.WithWorkingDir("project"))
```

## Retry Behavior

File operations (`Read`, `Write`, `List`, `Exists`) are automatically retried (up to
6 attempts) on 500/502/503/504 responses and connection errors with exponential backoff.
`WriteReader` streams from an `io.Reader` with a single request attempt because a
reader cannot generally be replayed safely after a partial upload. Passing
`WithMaxAttempts(n)` with `n > 1` returns an error rather than silently reducing
the operation to a single attempt.

`ReadTo` can retry before a successful response begins. Once response bytes have
been written to the destination, a body-read or destination-write failure is
returned without retrying because the destination cannot generally be rewound.
The caller owns the destination and should decide whether to keep or remove any
partially written data.

**Important:** `Run()` defaults to a single attempt (no retries) because command
execution is not idempotent. On the legacy runtime, use `WithMaxAttempts` to opt
in to retries for idempotent commands; sandboxd `Run` always sends one Execute
RPC. Streaming `Commands.Start` rejects attempts greater than one:

```go
result, err := sb.Run(ctx, "cat /etc/hostname", sandbox.WithMaxAttempts(6))
```

## Disconnect / Reconnect

`sb.Disconnect()` closes the transport connection **without deleting** the
SandboxClaim. The sandbox stays alive on the server. Call `sb.Open()` to
reconnect to the same sandbox:

```go
sb.Disconnect(ctx) // transport closed, claim preserved
// ... later ...
sb.Open(ctx)       // reconnects to the same sandbox
```

This is useful for suspending a session (e.g., between user requests in a
web service) while keeping the sandbox warm. `Close()` deletes the claim;
`Disconnect(ctx)` preserves it.

Set `Options.WaitForTermination` to make `Close()` return only after the claim
is gone. Foreground deletion holds the claim only for dependents the garbage
collector has already seen, so this does not promise the Pod has stopped.

## Suspend and Resume

`Suspend()` asks the controller to stop the sandbox: it sets the Sandbox's
`spec.operatingMode` to `Suspended`, closes the transport, and waits for the
`Suspended` condition, which turns True once the backing pod has terminated.
`Resume()` sets `operatingMode` back to `Running`, waits for the sandbox to
become Ready, and re-establishes connectivity, so the same handle keeps
working. Both are idempotent: `Suspend` on an already suspended sandbox
skips the patch and just completes the suspension (closing the transport and
waiting for the pod to terminate), and `Resume` on a running sandbox skips
the patch — it confirms the sandbox is Ready, keeps a connected transport
when the same pod still backs it, and reconnects when the handle lost its
transport or the pod was replaced underneath it.

```go
if err := sb.Suspend(ctx); err != nil { log.Fatal(err) }
// The pod is gone; the claim and sandbox identity are preserved.

if suspended, err := sb.IsSuspended(ctx); err != nil {
    log.Fatal(err)
} else if suspended {
    fmt.Println("sandbox is suspended")
}

if err := sb.Resume(ctx); err != nil { log.Fatal(err) }

result, err := sb.Run(ctx, "echo back online")
if err != nil { log.Fatal(err) }
fmt.Println(result.Stdout)
```

Another `Client` can re-attach to a suspended sandbox with `GetSandbox`. The
returned handle is not ready until `Resume` brings the sandbox back:

```go
sb, err := client.GetSandbox(ctx, claimName, namespace)
if err != nil { log.Fatal(err) }
if err := sb.Resume(ctx); err != nil { log.Fatal(err) }
```

Each wait defaults to `SandboxReadyTimeout` (180s); pass `WithTimeout` to
override it per call. A sandbox pod does not keep in-memory state across a
suspend unless the cluster restores it (for example, through GKE pod
snapshots). Data survives only on persistent storage such as a
PersistentVolumeClaim whose volume is retained; ephemeral storage, including
`emptyDir` volumes, is deleted together with the pod.

## Timeouts and Context

`Client.CreateSandbox()` opens the returned Sandbox before returning.
`Sandbox.Open()` executes several sequential phases (claim creation, sandbox
readiness, transport connection), each bounded by its own timeout
(`SandboxReadyTimeout`, `GatewayReadyTimeout`, `PortForwardReadyTimeout`).
**Pass a context with a deadline** to limit creation or a later `sb.Open()`
reconnect:

```go
ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
defer cancel()
sb, err := client.CreateSandbox(ctx, "my-sandbox-pool", "default")
if err != nil { log.Fatal(err) }
```

If creation fails after creating a claim, synchronous rollback can take up to
`CleanupTimeout` (30 seconds by default) beyond the caller's deadline before the
call returns.

| Option | Default | Governs |
|--------|---------|---------|
| `SandboxReadyTimeout` | 180 s | Waiting for the sandbox to become ready |
| `GatewayReadyTimeout` | 180 s | Waiting for the gateway IP |
| `PortForwardReadyTimeout` | 30 s | Establishing the SPDY tunnel |
| `CleanupTimeout` | 30 s | Claim deletion during rollback / Close |
| `RequestTimeout` | 180 s | Total timeout per SDK method call (Run, Read, …) |
| `PerAttemptTimeout` | 60 s | Time to receive response headers per attempt |
| `MaxUploadSize` | 256 MB | Maximum content size for `Write()` and `WriteReader()` |
| `MaxDownloadSize` | 256 MB | Maximum response body size for `Read()` and `ReadTo()` |

## Port-Forward Recovery

In port-forward mode, a background monitor detects tunnel death and clears the
sandbox handle's ready state. Subsequent operations fail immediately with `ErrNotReady`
(wrapping `ErrPortForwardDied`) instead of timing out.

To recover, call `sb.Open()` again. The handle will verify the claim and sandbox
still exist, then establish a new tunnel:

```go
result, err := sb.Run(ctx, "echo hi")
if errors.Is(err, sandbox.ErrNotReady) {
    // Port-forward died; reconnect.
    if reconnErr := sb.Open(ctx); reconnErr != nil {
        if errors.Is(reconnErr, sandbox.ErrSandboxDeleted) && sb.ClaimName() == "" {
            // The claim was deleted and the handle's identity was cleared; start fresh.
            reconnErr = sb.Open(ctx)
        }
        if reconnErr != nil {
            // Keep sb for investigation or an explicit cleanup retry.
            log.Printf("reconnect failed: %v", reconnErr)
            return
        }
    }
    result, err = sb.Run(ctx, "echo hi")
}
```

`ErrSandboxDeleted` also covers a changed sandbox UID. In that case the claim
name is preserved; inspect the replacement rather than retrying `Open()` with
the unchanged handle or deleting the claim automatically.

`ErrOrphanedClaim` can wrap temporary claim or sandbox verification errors.
Keep the handle and claim while investigating them. A temporary sandbox
verification failure preserves the sandbox identity so a later `Open()` can
retry verification.

A temporary claim verification failure instead retains the claim name but clears
the sandbox identity. Later `Open()` calls on that unchanged handle return
`ErrOrphanedClaim` without rechecking the claim. Keep the handle and claim for
investigation; do not call `Close()` merely to retry verification, because it
deletes the claim.

Only after confirming that a claim is orphaned and deciding to delete it,
check the cleanup error before opening a fresh sandbox:

```go
if err := sb.Close(ctx); err != nil {
    // The claim name is retained; keep sb and retry Close() later.
    log.Printf("claim cleanup failed: %v", err)
    return
}
if err := sb.Open(ctx); err != nil {
    log.Printf("opening a fresh sandbox failed: %v", err)
    return
}
```

Calling `sb.Open()` while the handle still has a claim but no sandbox identity
returns `ErrOrphanedClaim`; retry `sb.Close()` first if cleanup previously failed.

## Error Reference

| Error | Meaning |
|-------|---------|
| `ErrNotReady` | Sandbox handle is not open or transport died. Call `Open()`, or `Resume()` if the sandbox is suspended. |
| `ErrAlreadyOpen` | `Open()` called on an already-open Sandbox handle. Reuse the handle, or call `Disconnect()` before reconnecting if a new transport is needed. |
| `ErrOrphanedClaim` | A claim could not be cleaned up, or claim/sandbox verification failed during reconnect. Inspect the cause before deciding to delete the claim; see Port-Forward Recovery. |
| `ErrTimeout` | Sandbox or Gateway did not become ready within the configured timeout. |
| `ErrClaimFailed` | SandboxClaim creation was rejected by the API server, or the claim reported a failure the controller does not retry (for example `InvalidMetadata` or `ClaimExpired`). |
| `ErrWarmPoolNotFound` | The claim's SandboxWarmPool does not exist. |
| `ErrTemplateNotFound` | The SandboxTemplate behind the warm pool does not exist. |
| `ErrPortForwardDied` | The SPDY tunnel dropped. Call `Open()` to reconnect. |
| `ErrRetriesExhausted` | All HTTP retry attempts failed. |
| `ErrSandboxDeleted` | The Sandbox was deleted before becoming ready, or the claim disappeared or sandbox UID changed during reconnect. A retained claim requires inspection. |
| `ErrGatewayDeleted` | The Gateway was deleted during address discovery. |
| `ErrProcessProtocol` | A streaming command returned invalid events or ended without the required Init/Exit. Missing-event EOF also matches `io.ErrUnexpectedEOF`. |
| `ErrConcurrentRecv` | Another receive call is active on this process handle; the session remains open. |

Streaming RPC and signal failures preserve their gRPC status code through
wrapping; inspect them with `status.Code(err)` from `google.golang.org/grpc/status`.

Non-OK HTTP responses are wrapped in `*HTTPError`, which can be extracted
with `errors.As` to inspect the status code:

```go
var httpErr *sandbox.HTTPError
if errors.As(err, &httpErr) {
    fmt.Printf("status %d: %s\n", httpErr.StatusCode, httpErr.Body)
}
```

## Testing / Mocking

The package exports two interfaces:

- **`Handle`**: the core API (`Open`, `Close`, `Disconnect(ctx)`, `Run`, `Read`, `Write`,
  `List`, `Exists`, `IsReady`). Accept this in your APIs to enable testing with fakes. For
  sub-object access (`Commands()`, `Files()`), use the concrete `*Sandbox` type directly.
- **`Info`**: read-only identity accessors (`ClaimName`, `SandboxName`,
  `PodName`, `Annotations`). These are on the concrete `*Sandbox` (and the
  `Info` interface) rather than `Handle`, so adding new accessors is not
  a breaking change for mock implementors.

```go
// Accept the narrow Handle interface for testability.
func ProcessInSandbox(ctx context.Context, sb sandbox.Handle) error {
    if err := sb.Open(ctx); err != nil {
        return err
    }
    defer sb.Close(context.Background())
    result, err := sb.Run(ctx, "echo hello")
    // ...
}

// When you need identity metadata, accept the concrete type or Info.
func LogSandboxIdentity(info sandbox.Info) {
    log.Printf("claim=%s sandbox=%s pod=%s", info.ClaimName(), info.SandboxName(), info.PodName())
}
```

## Running Tests

### Unit Tests

```bash
go test ./clients/go/sandbox/ -v -count=1
```

### Integration Tests

Integration tests require a running cluster with the Agent Sandbox controller and a
`SandboxWarmPool` installed. They are behind the `integration` build tag.

```bash
# Dev mode (port-forward)
INTEGRATION_TEST=1 go test ./clients/go/sandbox/ -tags=integration -v -timeout=300s

# Gateway mode
go test ./clients/go/sandbox/ -tags=integration -v -timeout=300s \
    -args --gateway-name=external-http-gateway --gateway-namespace=default

# Direct URL mode
go test ./clients/go/sandbox/ -tags=integration -v -timeout=300s \
    -args --api-url=http://sandbox-router-svc.agent-sandbox-system.svc.cluster.local:8080
```

## GKE Pod Snapshots

The opt-in [`gkeextensions/snapshots`](gkeextensions/snapshots/) package adds
GKE Pod Snapshot support: snapshot a running sandbox, suspend with a
snapshot, resume from the latest snapshot, or restore a specific one. It
requires the GKE Pod Snapshot Controller; see the package README for setup.
