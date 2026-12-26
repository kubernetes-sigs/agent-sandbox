# TypeScript Client SDK for Agent Sandbox

This TypeScript client provides a high-level interface for creating and interacting with sandboxes managed by the Agent Sandbox controller, mirroring the [Go client](../../go/README.md) and [Python client](../../python/agentic-sandbox-client/README.md).

The surface covers the Kubernetes resource layer (provisioning a `SandboxClaim`, watching it to readiness, and tearing it down via `SandboxClient` / `Sandbox`) and the sandboxd runtime layer (`sandbox.commands.{run,start}()`, `sandbox.files.{read,write,readStream,writeStream,exists,list,stat,delete,mkdir,move,copy,extract}()`, `sandbox.watcher.watch()`, `sandbox.health()`, and `sandbox.metadata()`), plus `sandbox.status()` for the Sandbox's Kubernetes readiness and `sandbox.{suspend,resume,isSuspended}()` for its operating mode. `start()` covers long-running and interactive processes: streamed output, stdin, signals, and a PTY with resizing.

## Usage

```ts
import { SandboxClient } from "./dist/index.js";

const client = new SandboxClient({ namespace: "default" });
const sandbox = await client.createSandbox("my-warmpool");

try {
  // Connects to sandboxd lazily on first use; both facades share one
  // connection once established.
  const result = await sandbox.commands.run("echo", ["hello"]);
  console.log(result.stdout, result.exitCode);

  // No shell is involved; invoke one explicitly for pipes, redirects, etc.
  await sandbox.files.mkdir("work", { parents: true });
  await sandbox.commands.run("sh", ["-c", "ls | wc -l"], {
    env: { LC_ALL: "C" },
    cwd: "work",
  });

  await sandbox.files.write("greeting.txt", "hello from the SDK\n");
  const contents = await sandbox.files.read("greeting.txt");
  console.log(new TextDecoder().decode(contents));

  await sandbox.files.mkdir("backup", { parents: true });
  await sandbox.files.copy("greeting.txt", "backup/greeting.txt");

  const entry = await sandbox.files.stat("greeting.txt");
  console.log(entry.size, entry.mode, entry.modifiedAt);

  const listing = await sandbox.files.list(".");
  console.log(listing.entries.map((e) => e.name));
} finally {
  await sandbox.close();
}
```

### File metadata

Use `sandbox.files.stat(path, { timeoutMs, signal })` to retrieve metadata for one
file or directory. Use `"."` or `""` for the sandbox root. The response uses
`FileEntry`, with `modifiedAt` preserved as an RFC3339 string including sub-second
precision. Missing paths and access failures surface as `SandboxdApiError`.

This method requires sandboxd support for `GET /v1/files/{path}?stat=true`.
Older servers that return file contents or directory listings fail response
validation.

### Waiting for SandboxClaim deletion

`sandbox.close()` closes the local handle and returns when the API server
accepts deletion of the SandboxClaim. To request foreground deletion and wait
for the original SandboxClaim to disappear, set `waitForTermination` on the
client. It applies to every close of a handle the client creates or attaches,
including the closes done by `deleteSandbox()`, `deleteAll()`,
`enableAutoCleanup()` and `await using`. This mirrors the Go client's
`Options.WaitForTermination`.

```typescript
const client = new SandboxClient({
  waitForTermination: true,
  terminationTimeoutMs: 60_000,
});
```

The SDK checks the SandboxClaim's UID so it leaves a replacement with the
same name alone. Foreground deletion only waits for dependents that block
deletion and that the garbage collector has seen. The SDK confirms deletion
of the SandboxClaim, which does not guarantee the Pod has stopped. The wait
requires permission to get the SandboxClaim.

`terminationTimeoutMs` defaults to 180,000 ms and covers the Kubernetes
deletion and wait after local cleanup, so raise it above the Pod's termination
grace period. A timeout rejects with `SandboxTimeoutError`. If Kubernetes
already accepted deletion, it can continue after the timeout. Call `close()`
again to resume waiting without deleting again. The client keeps tracking a
handle until its claim is deleted, so `deleteSandbox()` and `deleteAll()` also
resume a close that failed or timed out. `deleteSandbox()` on a claim
the client does not track deletes it without waiting, and handles opened
directly with `getSandboxByName()` release local resources only.

### Automatic expiration

Set `shutdownAfterSeconds` when creating a sandbox to have the controller delete
its claim and sandbox after the requested lifetime, even if the client process
exits before cleaning up:

```typescript
import { SandboxClient } from "./dist/index.js";

const client = new SandboxClient();
const sandbox = await client.createSandbox("my-warm-pool", "default", {
  shutdownAfterSeconds: 300,
});
```

The lifetime starts at the `createSandbox` call and includes provisioning time.
The option sets an absolute `spec.lifecycle.shutdownTime` and
`spec.lifecycle.shutdownPolicy: "Delete"` on the claim, matching the Python SDK's
`shutdown_after_seconds`. It must be a positive integer that produces a valid
RFC3339 deadline; invalid values reject with `SandboxError` before provisioning.
Omitting it leaves expiration unset. Continue to call `sandbox.close()` when work
finishes; expiration provides a fallback if the client cannot clean up.

Use `shutdownPolicy` and `ttlSecondsAfterFinished` to control what happens when
the claim expires:

```typescript
const sandbox = await client.createSandbox("my-warm-pool", "default", {
  shutdownAfterSeconds: 3600,
  shutdownPolicy: "Retain",
  ttlSecondsAfterFinished: 60,
});
```

These populate `spec.lifecycle.shutdownPolicy` and
`spec.lifecycle.ttlSecondsAfterFinished`, matching the Python SDK's
`shutdown_policy` and `ttl_seconds_after_finished`. `"Delete"` deletes the claim
and its sandbox. `"DeleteForeground"` does the same, but the claim stays visible
until the sandbox and its Pod are gone. `"Retain"` deletes the sandbox and keeps
the expired claim. When a timer is set and no policy is given, the SDK sends
`"Delete"`; the API's own default for an omitted policy is `"Retain"`.

The `ttlSecondsAfterFinished` timer starts only when the Pod reaches `Succeeded`
or `Failed`. A Pod with `restartPolicy: Always` does not reach either phase when
its containers exit, although node-pressure eviction can still mark it `Failed`,
so pair it with `shutdownAfterSeconds`. With both timers, the earlier deadline
wins. Invalid values for either option reject with `SandboxError` before
provisioning.
`sandbox.close()` still deletes a `"Retain"` claim, and so does
`enableAutoCleanup()` for a claim with a generated name.

### Pod labels and annotations

`labels` land on the SandboxClaim. Use `podLabels` and `podAnnotations` to set
metadata on the sandbox Pod instead, where code inside the sandbox can read it
through the Downward API:

```typescript
const sandbox = await client.createSandbox("my-warm-pool", "default", {
  podLabels: { "sandbox.users.io/session": "abc123" },
  podAnnotations: { "sandbox.users.io/note": "demo" },
});
```

These populate `spec.additionalPodMetadata`, matching the Python SDK's
`pod_labels` and `pod_annotations`. Pod label syntax is checked before
provisioning; the controller's label-domain allowlist is enforced server-side.

### Persistent volumes

Use `volumeClaimTemplates` to attach PersistentVolumeClaims to the sandbox Pod:

```typescript
const sandbox = await client.createSandbox("my-warm-pool", "default", {
  volumeClaimTemplates: [
    {
      metadata: { name: "my-volume" },
      spec: {
        accessModes: ["ReadWriteOnce"],
        resources: { requests: { storage: "1Gi" } },
      },
    },
  ],
});
```

These populate `spec.volumeClaimTemplates`, matching the Python SDK's
`volume_claim_templates`. Warm pool Pods do not have these volumes, so setting
this forces a cold start. The controller validates the templates against the
SandboxTemplate's volume policy.

### Environment variables

Use `env` to inject environment variables into the sandbox's first container:

```typescript
const sandbox = await client.createSandbox("my-warm-pool", "default", {
  env: { API_KEY: "secret" },
});
```

These populate `spec.env`, matching the Python SDK's `env`. Warm pool Pods are
already running without them, so setting this forces a cold start. The
SandboxTemplate's `envVarsInjectionPolicy` decides whether the controller
accepts them.

### Named claims

Use `claimName` to pick the SandboxClaim name, and `adoptExisting` to attach to
the claim if it already exists, for example when a process restarts:

```typescript
const sandbox = await client.createSandbox("my-warm-pool", "default", {
  claimName: "my-agent",
  adoptExisting: true,
});
```

This matches the Python SDK's `claim_name` and `adopt_existing`. The name must be
a DNS-1123 subdomain. Without `adoptExisting`, a name conflict rejects. An
adopted claim must not be terminating and must use the same warm pool; other
options are not reapplied.

A named claim belongs to the caller: a failed `createSandbox()` never deletes
it, and `enableAutoCleanup()` and `await using` only close its handle.
`sandbox.close()`, `deleteSandbox()` and `deleteAll()` still delete it.

### Sandboxes without a claim

Use `getSandboxByName()` to get a handle for a core `Sandbox` that you created
yourself, without a SandboxClaim:

```typescript
const sandbox = await client.getSandboxByName("my-sandbox", "default");
await sandbox.commands.run("node", ["--version"]);
```

It waits for the Sandbox to become Ready unless you pass `waitForReady: false`,
and rejects with `SandboxNotFoundError` if the Sandbox does not exist. The
handle's `claimName` is empty. The client does not track the handle, so
`deleteAll()` and `enableAutoCleanup()` leave it alone, and `close()` only
releases its connections. Delete the Sandbox yourself when you are done.

### Listing sandboxes

With Kubernetes credentials configured and permission to list SandboxClaims, run
the following from this package directory after building locally:

```ts
import { SandboxClient } from "./dist/index.js";

const client = new SandboxClient({ namespace: "default" });

const allClaims = await client.listAllSandboxes("default");
const appClaims = await client.listAllSandboxes("default", "app=my-agent");
const devClaims = await client.listAllSandboxes(
  undefined,
  "env in (dev,test),!disabled",
);
```

The optional second argument is a Kubernetes label selector for
`SandboxClaim.metadata.labels` (set through `createSandbox`'s `labels` option),
not Pod labels. Omitting the selector or passing an empty string lists all claims
in the namespace. Omitting the namespace or passing `undefined` or an empty string
uses the client's configured default namespace.

### Kubernetes credentials

By default the client loads `KUBECONFIG`, then `~/.kube/config`, then the in-cluster
service account. Pass `kubeConfig` to target a specific cluster or user instead:

```typescript
import { KubeConfig } from "@kubernetes/client-node";

const kubeConfig = new KubeConfig();
kubeConfig.loadFromFile("/path/to/other-cluster.yaml");

const client = new SandboxClient({ kubeConfig });
```

The same config is used for every API call, watch, and port-forward. It is used
as given, so the "no Kubernetes configuration found" error applies only to the
default.

### Timeouts

- `sandboxReadyTimeout` (constructor / `createSandbox()` options) is in **seconds** and bounds waiting for the `SandboxClaim`/`Sandbox` to become `Ready`. Default: 180.
- `sandboxd.portForwardReadyTimeoutMs` (constructor option, under `sandboxd`) is in **milliseconds** and bounds each shared connect attempt, from the start of that attempt through a successful health check. For `router-port-forward` that includes EndpointSlice discovery. It applies in full to every (re)connect, including reconnects after a transport failure. Default: 30000.
- Every `sandbox.files.*` / `sandbox.commands.run()` / `sandbox.health()` / `sandbox.metadata()` call takes a per-call `timeoutMs` (default 60000). This is a total budget for the call, including any time spent waiting on the shared connection above — a cold first call can spend most of its budget just connecting. For `sandbox.commands.start()` it covers only the time until the process has started (see [Interactive processes](#interactive-processes)); the calls on the returned handle each take their own `timeoutMs`. For `sandbox.watcher.watch()` it covers only connecting to sandboxd (see [Watching files](#watching-files)).
- `sandboxd.maxCommandOutputSize` bounds the fully-decoded `ExecuteResponse` (stdout + stderr + protobuf framing combined, not stdout alone) that `sandbox.commands.run()` will accept.

### Connectivity

`sandboxd.connectivity` selects how the SDK reaches sandboxd. The values are the same as the Go client's `Connectivity`:

| Value | Path | Requirements |
| --- | --- | --- |
| `"port-forward"` (default) | WebSocket port-forward brokered by the apiserver | A kubeconfig that allows `pods/portforward`. Works from anywhere, including a laptop or CI runner. |
| `"router-port-forward"` | Port-forwards the sandbox-router, which proxies sandboxd's REST API to `restPort` and its gRPC API to `grpcPort` over one shared local port | A kubeconfig that allows `pods/portforward` and `list` on `endpointslices` in `routerNamespace`, plus a deployed sandbox-router (v1.0.9+ for gRPC). The laptop/CI path for Kata and gVisor sandboxes. |
| `"in-cluster-service"` | Dials the Sandbox's headless Service by DNS name (`status.serviceFQDN`) | The process runs inside the cluster, and the template sets `spec.service: true`. |
| `"in-cluster-pod-ip"` | Dials the pod IP (`status.podIPs`, IPv4 preferred) | The process runs inside the cluster. |

`"port-forward"` doesn't work on Kata or gVisor: their workload runs in a separate
kernel, so the pod's host-side network namespace has nothing for the port-forward to
reach — use `"router-port-forward"` or an in-cluster mode (the Sandbox NetworkPolicy
must admit the client).

```ts
const client = new SandboxClient({
  sandboxd: { connectivity: "in-cluster-service" },
});
```

`"router-port-forward"` resolves a ready `sandbox-router` pod through its
EndpointSlices and port-forwards the router's own port instead of sandboxd's ports
on the sandbox pod, so it works for Kata and gVisor sandboxes that pod
port-forward cannot reach. REST and gRPC share a single local port-forward; the
router selects the sandbox and its REST or gRPC port from the routing headers and
metadata the SDK sends (`X-Sandbox-ID`, `X-Sandbox-Namespace`, `X-Sandbox-Port`,
and `X-Sandbox-Pod-IP` when the Sandbox has no headless Service and
`disablePodIPRouting` is not set). gRPC needs sandbox-router v1.0.9 or later.

- `sandboxd.routerNamespace` names the namespace where the router runs (shipped
  manifests use `"agent-sandbox-system"`). It defaults to the claim's namespace.
- When the Sandbox has a headless Service (`status.serviceFQDN`), the SDK omits
  `X-Sandbox-Pod-IP`. The router then resolves the live pod from its cache or
  DNS. With an older router, the IP captured when the handle was created would
  override that lookup, and after a reschedule it can belong to a different pod.
- When the Sandbox has no Service, the SDK sends that captured IP so an older
  router without a cache can still reach the sandbox. Current routers ignore it.
  `sandboxd.disablePodIPRouting: true` omits the header in that case too, and
  the router resolves the live pod from its cache or DNS. Set it when an older
  router runs with `--cache-enabled`.
  Scoped-token authorization rejects `X-Sandbox-Pod-IP` (v2 rejects a raw pod
  IP as well, and resolves through the cache), so set
  `disablePodIPRouting: true` when the router uses `--authz-mode=scoped-token`.

The in-cluster modes take the apiserver off the data path. Each uses exactly one address, and neither falls back to the other or to port-forwarding:

- With `"in-cluster-service"`, `createSandbox()` / `getSandbox()` throw `SandboxNoServiceError` when the Sandbox has no Service, instead of falling back to the pod IP. Prefer this mode when sandboxes cross a trust boundary: the Service only selects its own Sandbox's pod, and deleting the Sandbox deletes the Service, so connections fail instead of reaching another pod that inherited the IP. DNS caching still leaves a TTL-bounded window.
- With `"in-cluster-pod-ip"`, `createSandbox()` / `getSandbox()` throw `SandboxMetadataError` when the Sandbox reports no pod IP. This mode needs no template change, but nothing detects that the pod was rescheduled: a handle keeps dialing the address it saw when it was created, which Kubernetes may since have reassigned to an unrelated pod.
- `getSandbox(claimName, namespace, { waitForReady: false })` skips both checks, because a Sandbox that is not Ready may not have its Service or pod IP yet. The error then surfaces on the first `files` / `commands` call; call `getSandbox()` again once the Sandbox is Ready.

The addresses are available on the handle as `sandbox.podIP` and `sandbox.serviceFQDN`. They are `""` when unknown.

### Authentication

If sandboxd runs with `--auth-token-sha256` or `--auth-token-file`, pass the token as `sandboxd.authToken`:

```ts
const client = new SandboxClient({
  sandboxd: { authToken: process.env.SANDBOXD_TOKEN },
});
```

With `port-forward` and the in-cluster modes, the SDK sends `authToken` as `Authorization: Bearer <token>` on every REST request and gRPC call. With `router-port-forward`, `Authorization` is the router's own credential (`sandboxd.routerAuthToken`). The SDK sends `authToken` as the bare `X-Sandboxd-Token` header on REST and as `x-sandboxd-token` metadata on gRPC. The router strips `Authorization` and forwards `X-Sandboxd-Token`, which sandboxd reads as its bearer token. The SDK never logs either token or puts one in a trace or error. `authToken` must be non-empty printable ASCII with no spaces. A missing or wrong token fails the call with `SandboxdApiError` (`code: "UNAUTHENTICATED"`) for files and metadata, and `SandboxdRpcError` (`code: "unauthenticated"`) for commands. `GET /v1/health` needs no token, so the connect health check passes even with a wrong one and the first real call reports it.

With `port-forward` the token rides the TLS connection to the apiserver. sandboxd has no TLS, so with the in-cluster modes it is sent in plaintext, and `in-cluster-pod-ip` can send it to an unrelated pod if the IP was reassigned. Prefer `in-cluster-service` or `port-forward`. See [Trust boundary](#trust-boundary).

With `"router-port-forward"`, `X-Sandboxd-Token` still travels in plaintext from the router to the sandbox pod. A NetworkPolicy that admits only the router keeps it off the shared pod network.

If the router itself requires authentication (e.g. `--authz-mode=tokenreview` or
`scoped-token`), pass its credential as `sandboxd.routerAuthToken`. The SDK sends
it as `Authorization: Bearer <token>` on every REST request and gRPC call in
router mode only; the router consumes and strips it before forwarding, so it
never reaches sandboxd. `authToken` and `routerAuthToken` are two independent
credentials and can be set together.

```ts
const client = new SandboxClient({
  sandboxd: {
    connectivity: "router-port-forward",
    authToken: process.env.SANDBOXD_TOKEN,
    routerAuthToken: process.env.ROUTER_TOKEN,
  },
});
```

### Streaming

`sandbox.files.readStream()` / `writeStream()` transfer a file without buffering the whole payload in memory, unlike `read()`/`write()`:

```ts
import { createReadStream, createWriteStream } from "node:fs";
import { Readable, Writable } from "node:stream";

// Upload a large local file without buffering it.
await sandbox.files.writeStream(
  "data/input.bin",
  Readable.toWeb(createReadStream("./input.bin")) as ReadableStream<Uint8Array>,
  { timeoutMs: 10 * 60_000 },
);

// Download and stream straight to disk.
const stream = await sandbox.files.readStream("data/output.bin", {
  timeoutMs: 10 * 60_000,
});
await stream.pipeTo(Writable.toWeb(createWriteStream("./output.bin")));
```

A few things differ from the buffered methods:

- **Ownership**: `readStream()` resolves once the response headers are validated, before the file is fully downloaded — you must read the returned `ReadableStream` to completion or cancel it (e.g. `reader.cancel()`). An abandoned, unread stream keeps its operation in flight until `opts.timeoutMs` elapses or the sandbox is closed. `writeStream()` consumes its input stream at most once; the SDK cancels it on any termination after consumption starts (timeout, abort, an oversized upload, a non-204 response), but a validation failure that happens *before* the stream is touched (an invalid mode, or content that's already locked by another reader) leaves the stream with you.
- **Timeouts**: `opts.timeoutMs` (same option as the buffered methods, default 60000) is a total budget from the call through full consumption. For `readStream()` it keeps running even while you're not reading; for `writeStream()` it includes time spent waiting on your input stream. A timeout errors the stream/promise and releases the operation without waiting for another read or write.
- **Size limits**: `sandboxd.maxDownloadSize` / `sandboxd.maxUploadSize` are enforced incrementally as bytes arrive or are sent, not against a `Content-Length` header — an oversized transfer is aborted mid-stream rather than buffered in full and then rejected. On an oversized upload, sandboxd may already have received a prefix within the limit before the abort; its atomic rename (see "No automatic retry" below) still keeps that prefix from ever becoming the target file's visible content. With `append`, the prefix can stay in the target, so check the file before retrying.
- **`close()`**: an unconsumed `readStream()` or an in-flight `writeStream()` counts toward `close()`'s in-flight drain, bounded by the same cleanup timeout as every other operation.

### Health and metadata

`sandbox.health()` and `sandbox.metadata()` take the same per-call options as the other runtime calls (`RuntimeCallOptions`: `timeoutMs` and `signal`). `FileCallOptions` is kept as an alias of it.

```ts
const { status, uptimeSeconds } = await sandbox.health();
const { env } = await sandbox.metadata();
console.log(env.SANDBOX_ID);
```

- `health()` probes sandboxd's `/v1/health` and resolves with `{ status: "ok", uptimeSeconds }`. The lazy connect already waits for sandboxd to become healthy, so a first call against a not-yet-ready sandboxd fails with the connect's timeout or connection error, not a 503; only on an already-established connection does an unready sandboxd (for example during shutdown) reject with a `SandboxdApiError` (status 503). A resolved `health()` means "reachable and ready now", not "just came up".
- `metadata()` reads sandboxd's `/v1/metadata` and resolves with `{ env }`: the orchestrator-injected variables sandboxd chooses to expose. sandboxd serves only names starting with its `--metadata-env-prefix` (default `SANDBOX_`) and withholds any name that looks like a credential (containing `TOKEN`, `SECRET`, `KEY`, and similar). `env` is therefore not sandboxd's full environment, and is empty when nothing matches. Templates that need a value visible here must set it on the sandboxd container under the configured prefix; nothing in the controller injects one for you.
- Neither call is retried automatically, and neither records any value in tracing spans (`metadata()` records only the number of variables).

### Sandbox status

`sandbox.status()` reads the Sandbox's `Ready` condition from Kubernetes, without connecting to sandboxd:

```ts
const { status, message } = await sandbox.status();
// status: "SandboxReady" | "SandboxNotReady" | "SandboxNotFound"
```

It resolves with `SandboxNotFound` when the Sandbox object is gone (also after `close()`) and rejects with a `SandboxError` on any other read failure. The values match the Python client's `status()`.

### Suspend and resume

`suspend()` sets the Sandbox operating mode to `Suspended`, closes the sandboxd connection, and waits for the controller to report it. `resume()` sets the mode to `Running` and waits for the Sandbox to become ready. The next `files` or `commands` call reconnects.

```ts
await sandbox.suspend();
console.log(await sandbox.isSuspended()); // true
await sandbox.resume({ timeoutMs: 60_000 });
console.log((await sandbox.commands.run("cat", ["/workspace/note.txt"])).stdout);
```

Data on a persistent volume survives. Processes, memory, and `emptyDir` volumes do not. Both methods reject on failure and take `timeoutMs` (180000 by default) and `signal`. A call that times out or is aborted stops waiting at once, but a Kubernetes request already sent is not cancelled, so a late `patch` can still take effect. The next call waits for that `patch` to settle before it reads the Sandbox. `suspend()` and `resume()` watch the Sandbox and need `get`, `patch`, and `watch` on `sandboxes`.

### GKE Pod Snapshots

The opt-in [`gke-extensions/snapshots`](src/gke-extensions/snapshots/) module adds GKE Pod Snapshot support: snapshot a running sandbox, suspend with a snapshot, resume from the latest snapshot, or restore a specific one. It requires the GKE Pod Snapshot Controller; see the module README for setup.

```ts
import { PodSnapshotSandboxClient } from "agentic-sandbox-client";

const client = new PodSnapshotSandboxClient({ namespace: "sandbox-test" });
const sandbox = await client.createSandbox("python-counter-pool");
try {
  const snap = await sandbox.snapshots.create("my-first-snapshot");
  await sandbox.suspend(); // snapshots first, then suspends
  const result = await sandbox.resume(); // restores from the latest snapshot
  console.log(result.restoredFromSnapshot, result.snapshotUID);
} finally {
  await sandbox.close(); // cleans up manual triggers, then deletes the claim
}
```

### Metrics

The client records three OpenTelemetry histograms, in seconds:

- `sandbox.client.discovery.latency` — one sample per connect attempt, with `mode` (`sandboxd_pod_tunnel`, `port_forward`, `in_cluster_service`, or `in_cluster_pod_ip`) and `status` (`success` or `failure`). The tunnel connectivities record the Go and Python clients' labels: `port-forward` records `sandboxd_pod_tunnel`, and `router-port-forward` records `port_forward`. The in-cluster values are the underscore form of the `sandboxd.connectivity` values, as in the Go client.
- `sandbox.client.suspend.latency` and `sandbox.client.resume.latency` — one sample per call, covering the wait for the Sandbox to reach its target state, with a `status` attribute.

A cancelled call records no sample: an aborted `signal` or a `close()` during the wait stops the call at an arbitrary point, so its duration says nothing about sandbox latency. Timeouts still record `status="failure"`, including a caller deadline passed as `AbortSignal.timeout()`. This matches the Go client, which skips `context.Canceled` the same way and records `context.DeadlineExceeded` as a failure.

Recording goes through the global meter provider of the optional `@opentelemetry/api` peer dependency; without the package or a registered provider the histograms are no-ops. The Prometheus exporter renders them as `sandbox_client_discovery_latency_seconds`, `sandbox_client_suspend_latency_seconds`, and `sandbox_client_resume_latency_seconds`, with the same names and bucket boundaries as the Go client. The Python client still exports millisecond histograms named `sandbox_client_*_latency_ms`; the rename is tracked in [#2340](https://github.com/kubernetes-sigs/agent-sandbox/issues/2340), so one dashboard query does not cover every SDK yet.

### Interactive processes

`sandbox.commands.start(command, args?, options?)` starts a process and resolves, once sandboxd reports it running, with a `ProcessHandle`. Like `run()`, `[command, ...args]` is the argv (no shell), and `env`/`cwd` behave the same.

```ts
// Stream output as it arrives.
const proc = await sandbox.commands.start("sh", ["-c", "for i in 1 2 3; do echo $i; sleep 1; done"]);
const decoder = new TextDecoder();
for await (const event of proc.events) {
  if (event.type === "stdout") process.stdout.write(decoder.decode(event.data, { stream: true }));
  if (event.type === "exit") console.log("exit code", event.exitCode);
}

// Feed stdin, and read output through callbacks instead.
const cat = await sandbox.commands.start("cat", {
  onStdout: (chunk) => process.stdout.write(chunk),
});
await cat.write("hello\n");
await cat.closeStdin();
await cat.wait();

// A terminal: stderr is merged into stdout, and the size can change.
const shell = await sandbox.commands.start("sh", { pty: { cols: 80, rows: 24 } });
await shell.resize({ cols: 120, rows: 40 });
await shell.write("stty size\nexit\n");
```

- **Consuming output**: pass `onStdout`/`onStderr`, iterate `handle.events`, or call `handle.wait()` (which discards the output). These are mutually exclusive — `events` throws once callbacks or `wait()` are in use — except that `wait()` takes over from an `events` loop you have left. Nothing is buffered on the SDK side: until one of them is in use the stream is not read, and the process blocks once its pipe fills. Output arrives as `Uint8Array`, since a multi-byte character can straddle two chunks. If a callback throws, the process is killed and `wait()` rejects with that error.
- **Events**: `events` yields `stdout`, `stderr` (never for a PTY), and finally one `exit` event. `wait()` resolves with the same exit code. A process killed by a signal reports `-1`, not the shell's `128+N`. Breaking out of a `for await` early neither kills the process nor discards output; iterating `events` again continues from where you left off. Calling `wait()` after leaving the loop (break, return, or throw) instead discards the rest of the output until the exit, and `events` is unavailable from then on. If you drive the iterator by hand with `next()`, call its `return()` before `wait()`, or nothing reads the stream and `wait()` does not settle until the process is ended some other way. Events this SDK version does not know (from a newer sandboxd) are skipped.
- **Control calls**: `write(data)` (strings are UTF-8; large payloads are sent in sequential chunks), `closeStdin()` (EOF), `signal("SIGINT" | "SIGTERM" | "SIGKILL")` and `kill()` (delivered to the whole process group), and `resize({ cols, rows })`. Each takes its own `timeoutMs`/`signal`. After the process has exited they fail with a `SandboxdRpcError`: `not_found` once sandboxd has forgotten the process, but a call made shortly after the exit (even after `wait()` has resolved) can first fail with another code, such as `internal`; `resize()` on a process without a PTY fails with `failed_precondition`. For a PTY process `closeStdin()` is rejected: it would close the terminal itself, so send `"\x04"` (Ctrl-D) with `write()` instead.
- **Lifetime**: the process lives exactly as long as its stream. `handle.close()`, aborting `options.signal`, `sandbox.close()`/`closeLocal()`, or a lost connection ends the stream, and sandboxd then **SIGKILLs the process's whole process group**. There is no way to detach and leave a process running, and a process is not restarted if the connection is re-established. `options.timeoutMs` bounds only the time until the process has started, never its lifetime. Closing one handle does not affect other calls sharing the connection, and a long-running process does not delay `sandbox.close()`.
- **Connection**: `handle.pid` is sandboxd's own numbering and only meaningful on the connection that started the process. If that connection is replaced after a transport failure, the handle's stream fails and its control calls throw `SandboxConnectionError`; they never reconnect and act on a different connection.

### Watching files

`sandbox.watcher.watch(path, options?)` streams the filesystem changes under a directory as an async iterable of events.

```ts
for await (const event of sandbox.watcher.watch("src", { recursive: true })) {
  if (event.type === "error") console.warn("watch problem:", event.error);
  else console.log(event.type, event.path);
  if (event.path === "src/done.txt") break; // Leaving the loop ends the watch.
}
```

- **Events**: each event has a `type` (`"create"`, `"write"`, `"remove"`, `"rename"`, `"chmod"`, or `"error"`), a sandbox-root-relative `path`, and an `error` message that is empty except on `"error"` events. The names match the Go and Python clients. A `"rename"` event carries the old path; when the new name is inside the watched tree, it arrives as a separate `"create"` event. sandboxd batches events in windows of about 250ms. A type this SDK version does not know (from a newer sandboxd) arrives as `unknown(<number>)`.
- **Options**: `recursive` also watches subdirectories, including ones created during the watch. `signal` ends the watch when aborted. `timeoutMs` bounds only connecting to sandboxd before the watch starts, never the wait for the first event or how long the watch runs. Use `signal` to bound those.
- **Errors**: sandboxd reports a problem with a running watch as an `"error"` event, not a thrown error. If the problem ends the watch (for example, the watched directory was removed), that event is the last one and the loop then ends normally. Other `"error"` events, such as an event overflow, do not end the watch. A watch that cannot start rejects on the first iteration with a `SandboxdRpcError`: `not_found` for a path that does not exist, `invalid_argument` for a path that is not a directory, `permission_denied` for a path that leaves the sandbox root through a symlink, `resource_exhausted` when sandboxd already runs its maximum number of watches, and `unimplemented` for a runtime that does not serve the watcher service. An invalid path, `recursive`, or `timeoutMs` throws a `SandboxError` from `watch()` itself, before anything is sent.
- **Lifetime**: the watch opens when iteration starts, not when `watch()` is called. Leaving the `for await` loop (break, return, or throw), aborting `options.signal`, `sandbox.close()`/`closeLocal()`, or a lost connection ends it, and sandboxd then releases the watch. If you drive the iterator by hand with `next()`, call its `return()` when you are done. A running watch does not delay `sandbox.close()`, and a failed watch is never restarted.
- **Missed changes**: sandboxd does not confirm that a watch is in place, so a change made immediately after iteration starts can be missed.

`watch()` requires the same optional dependencies as `sandbox.commands`.

### Execution target and path rules

`sandbox.commands.run(command, args?, options?)` (or `run(command, options?)`) passes `[command, ...args]` to sandboxd as the process's argv, exactly like `ProcessConfig.command` — it is never wrapped in a shell, so there is no word splitting, globbing, or variable expansion. Use `run("sh", ["-c", "..."])` when you need shell syntax. Because there is no shell in between, an executable that cannot be found is reported by sandboxd as a `SandboxdRpcError` with code `not_found`, not as a result with exit code 127.

- `options.env` is merged over sandboxd's own environment (it does not replace it). `PATH` set here does not change how `command` itself is looked up — sandboxd resolves it against its own `PATH` — so pass an absolute path if you need a specific executable.
- `options.cwd` is resolved relative to the sandbox root (default: the sandbox root) by sandboxd, with the same symlink-aware confinement as the files API; a directory outside the sandbox root is rejected with a `SandboxdRpcError` (code `permission_denied`).

`run()` executes inside the container running sandboxd. If your Pod spec's sandboxd container has a different root filesystem than a "workload" sidecar container, `run()` only ever executes in the sandboxd container — a shared volume does not make binaries from another container available to it.

All file paths are sandbox-root-relative POSIX paths and are validated **before any network request**, without being decoded or normalized first:

- `""` and `"."` (and equivalent all-dot/empty-segment forms) refer to the sandbox root. `list()`, `exists()`, `extract()`, and `watcher.watch()` accept it; `read()` passes validation but then rejects because the root is a directory; `write()`, `delete()`, `mkdir()`, `move()`, and `copy()` reject it up front, and `write()`/`delete()` also reject a trailing `/`.
- An absolute path (leading `/`) is always rejected.
- Any `..` path segment is always rejected, including for `exists()` (which never silently reports `false` for a rejected path — it throws).

This path confinement covers the files API and the working directory sandboxd runs commands from; it does not by itself isolate the command's process tree, filesystem, or network access — that is the responsibility of the Pod's `runtimeClassName`, `securityContext`, volumes, `NetworkPolicy`, and RBAC.

### No automatic retry

A failed `files.*`, `commands.run()`, `watcher.watch()`, `health()` or `metadata()` call is never retried automatically by the SDK. If the underlying connection was invalidated by a transport failure, the *next* call you make reconnects from scratch; other calls already in flight on the same connection fail together with it.

What "retrying" safely means differs per method:

| Method | Automatic retry | Retrying from scratch | Constraints |
| --- | --- | --- | --- |
| `run()` | No | Re-run the command | A failed call may or may not have executed to completion server-side before the failure was observed — retrying blindly could re-run a command that already had side effects. |
| `health()` / `metadata()` | No | Call it again | Read-only; the result reflects sandboxd at the time of the call. |
| `start()` and its handle's `write()`/`signal()`/`resize()` | No | Start the process again | A failed `start()` may have launched the process; a failed `write()` may have delivered a prefix of its data. A process interrupted by a lost connection is killed, not resumed. |
| `read()` | No | Call it again | The file may have changed between attempts. |
| `write()` | No | Resend the same `content` | sandboxd replaces the target atomically via a temporary file and rename, so a failed call never leaves the target partially written. But if the acknowledgement was lost, the write may already have committed server-side, and a retry can overwrite a concurrent update from someone else. |
| `write()` with `append` | No | Check the file first | The append is not atomic, and a retry adds the content again. `append` and `createOnly` cannot be combined; a call with both is rejected before any request. |
| `write()` with `createOnly` | No | Call it again | If the acknowledgement was lost, the retry fails with `FAILED_PRECONDITION` because the file exists. Cannot be combined with `append`. A sandboxd that predates `append` and `createOnly` ignores them and replaces the file, so use them only with a matching sandboxd. |
| `mkdir()` | No | Call it again | Idempotent: it succeeds when the directory already exists. |
| `move()` / `copy()` | No | Check the source and destination first | If the acknowledgement was lost, the operation may already have happened. A repeated `move()` then fails with `NOT_FOUND` because the source is gone. A repeated `copy()` fails with `CONFLICT` because the destination exists, unless `overwrite` replaces a destination file. |
| `extract()` | No | Provide a fresh stream producing the same archive | The unpack is not atomic, so a failed call leaves the entries written so far. Same streaming caveats as `writeStream()`. |
| `readStream()` | No | Call it again from the beginning | Discard any partial output and reset your destination first — a partial download is never resumed. The file may have changed between attempts. |
| `writeStream()` | No | Provide a fresh stream producing the same content | The input stream is consumed at most once, so retrying needs a new stream instance, not the same one rewound. Same atomicity/acknowledgement/concurrent-update caveats as `write()`. With `append`, an oversized or interrupted stream can leave a prefix in the target, and a retry adds it again. |
| `watcher.watch()` | No | Call it again to start a new watch | A watch does not resume. Changes made between the end of one watch and the start of the next are not reported, so list the directory again if you need its current state. |

Replacement writes never briefly show partial content at the target path (`append` does not). That guarantee is independent of whether *you* can tell a given call actually completed server-side, and of whether a retry might overwrite someone else's concurrent write.

### Trust boundary

With `port-forward` connectivity, the local TCP listeners the SDK opens for its port-forward tunnel (`127.0.0.1`, random ports) have no authentication of their own. Unless sandboxd requires a token, any other process in the same network namespace can reach the sandbox's files/run API through them for as long as the connection is open. Treat other local processes as trusted, the same way you would for any other unauthenticated `localhost` service.

With the in-cluster modes, REST and gRPC travel in plaintext across the pod network. Unless sandboxd requires a token, anything that can reach the sandbox pod on those ports can use its files/run API, and with a token the token itself is sent in plaintext. Restrict that access with a NetworkPolicy or a service mesh.

### Differences from the Go and Python clients

- `run()` takes an argv (`command`, `args`) mirroring sandboxd's `ProcessConfig`, plus `env` and `cwd`; the Go/Python clients take a single shell string that they wrap in `/bin/sh -c`.
- `getSandboxByName()` attaches to a Sandbox without a SandboxClaim. The Go and Python clients only attach through a claim.
- File paths are never recorded in tracing spans or logs (only counts/sizes/booleans are), and absolute paths / `..` segments are rejected by the client itself before any request is sent.
- RuntimeClass (gVisor/Kata) is not observed or branched on anywhere in this layer; conformance on non-default runtimes is tracked separately and is not implied by this SDK's tests passing on a standard cluster.

### Not supported

- The legacy python-runtime. The SDK only talks to sandboxd.
- The Gateway and Direct connection modes. Use one of the `sandboxd.connectivity` values above.

## Publishing status

This package is **not currently distributed** in any form — there is no npm package and no git-based distribution channel today.
`"private": true` in [package.json](package.json) is set intentionally, as a safeguard against accidentally publishing an unfinished package to the npm registry (e.g. via a stray `npm publish` or an automated release step).
It is still under active development and its public API may change without notice.

## Development / local usage

Until this package is published, use it by checking out this repository and building it locally
from this directory:

```bash
git clone https://github.com/kubernetes-sigs/agent-sandbox.git
cd agent-sandbox/clients/typescript/agentic-sandbox-client
npm install
npm run build
```

`sandbox.commands.run()`, `sandbox.commands.start()`, and `sandbox.watcher.watch()` additionally require the optional `@bufbuild/protobuf`, `@connectrpc/connect`, and `@connectrpc/connect-node` peer dependencies (declared as optional peers in [package.json](package.json)). They are loaded lazily on first use, so `sandbox.files.*` and everything else in the package works without them installed; calling `run()` or `start()`, or iterating a `watch()`, without them throws a clear error naming the packages to install.

See [src/index.ts](src/index.ts) for the full set of exports.
