// Copyright 2025 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import type * as k8s from "@kubernetes/client-node";

export interface SandboxClientOptions {
  /**
   * Kubernetes client configuration used for every API call, watch, and
   * port-forward. Defaults to `loadFromDefault()` (KUBECONFIG, then
   * ~/.kube/config, then in-cluster). An injected config is used as given:
   * leave its current context unchanged for this client, because
   * `expandVolume()` rejects context changes after construction. The
   * "no Kubernetes configuration found" check applies only to the default.
   * Mirrors the Python client's `api_client` and the Go client's
   * `Options.RestConfig`.
   */
  kubeConfig?: k8s.KubeConfig;
  namespace?: string;
  sandboxReadyTimeout?: number;
  enableTracing?: boolean;
  traceServiceName?: string;
  /**
   * Logger used for diagnostic output (lifecycle events, retries, warnings).
   * Defaults to a logger that writes to stderr. Mirrors the Go client's
   * Options.Logger.
   */
  logger?: Logger;
  /**
   * Suppresses the default stderr logger. Ignored when `logger` is set.
   * Mirrors the Go client's Options.Quiet.
   */
  quiet?: boolean;
  /**
   * Configures the connection to the sandboxd runtime (files/commands) that
   * every Sandbox handle created or attached by this client uses.
   */
  sandboxd?: SandboxdOptions;
}

/**
 * Configures the lazily-established connection each Sandbox handle uses to
 * reach sandboxd (REST files API + gRPC process API) inside its Pod.
 *
 * Every field defaults only when `undefined`; explicit 0, NaN,
 * Infinity, or a negative value is rejected at construction time. Ports must
 * be integers in [1, 65535]; size limits must be positive safe integers;
 * `*TimeoutMs` fields must be integers in [1, 2147483647].
 */
export interface SandboxdOptions {
  /**
   * How the SDK reaches sandboxd. Default: "port-forward". See
   * {@link SandboxdConnectivity}.
   */
  connectivity?: SandboxdConnectivity;
  /**
   * Namespace of the sandbox-router ("agent-sandbox-system" in shipped
   * manifests); defaults to the claim namespace. Router mode only.
   */
  routerNamespace?: string;
  /**
   * Omit X-Sandbox-Pod-IP. Also omitted when the Sandbox has a headless
   * Service. Set for a router cache, or for scoped-token authz (it rejects
   * a raw pod IP). Router mode only. Default: false.
   */
  disablePodIPRouting?: boolean;
  /** sandboxd's REST files/health port inside the Pod. Default: 8080. */
  restPort?: number;
  /** sandboxd's gRPC process port inside the Pod. Default: 9090. */
  grpcPort?: number;
  /**
   * Budget (ms) for one connect attempt through /v1/health, including
   * router EndpointSlice discovery. Reapplied on every reconnect.
   * Default: 30000.
   */
  portForwardReadyTimeoutMs?: number;
  /**
   * Maximum bytes accepted from files.read() / files.readStream().
   * Default: 256 MiB.
   */
  maxDownloadSize?: number;
  /**
   * Maximum bytes sent by files.write() / files.writeStream().
   * Default: 256 MiB.
   */
  maxUploadSize?: number;
  /**
   * Maximum bytes accepted for JSON response bodies (list, health, error
   * detail previews). Default: 8 MiB.
   */
  maxMetadataResponseSize?: number;
  /**
   * Maximum decoded size of a single ExecuteResponse — stdout + stderr +
   * protobuf overhead combined, not stdout alone. Must fit the gRPC
   * transport's receive limit (at most 0xffffffff). Default: 4 MiB.
   */
  maxCommandOutputSize?: number;
  /**
   * sandboxd token: `Authorization: Bearer <token>`, or bare `X-Sandboxd-Token`
   * in router mode (the router strips Authorization). Never logged.
   */
  authToken?: string;
  /**
   * The sandbox-router's own credential, sent as `Authorization: Bearer
   * <token>` in router mode only; the router strips it before forwarding.
   */
  routerAuthToken?: string;
}

/**
 * Transport used to reach sandboxd. Same values as the Go client's
 * Connectivity.
 *
 * - `"port-forward"`: a WebSocket port-forward brokered by the apiserver.
 *   Works from anywhere a kubeconfig does, including a laptop or CI runner.
 *   Doesn't work on Kata or gVisor; use an in-cluster mode for those.
 * - `"in-cluster-service"`: dials the Sandbox's headless Service by its
 *   in-cluster DNS name (status.serviceFQDN), taking the apiserver off the
 *   data path. The Service only ever selects its own Sandbox's pod, and a
 *   deleted Sandbox takes its Service with it, so connections fail rather
 *   than land on another pod that inherited the IP (DNS caching still leaves
 *   a TTL-bounded window). Requires `spec.service: true` on the template;
 *   createSandbox()/getSandbox() throw SandboxNoServiceError when the Sandbox
 *   has no Service instead of falling back to the pod IP.
 * - `"in-cluster-pod-ip"`: dials status.podIPs (IPv4 preferred). Needs no
 *   Service, but nothing detects that the pod was rescheduled: requests can
 *   continue to a stale address Kubernetes may have reassigned to an
 *   unrelated pod.
 * - `"router-port-forward"`: port-forwards the sandbox-router, the laptop/CI
 *   path for Kata/gVisor sandboxes (gRPC needs sandbox-router v1.0.9+).
 *
 * Both in-cluster modes require this process to run inside the same cluster
 * as the sandbox pods, and send REST and gRPC in plaintext across the pod
 * network.
 */
export type SandboxdConnectivity =
  | "port-forward"
  | "router-port-forward"
  | "in-cluster-service"
  | "in-cluster-pod-ip";

/**
 * Options accepted by every call that reaches the sandbox runtime:
 * sandbox.files.*, sandbox.commands.run(), sandbox.health() and
 * sandbox.metadata().
 */
export interface RuntimeCallOptions {
  /**
   * Total budget (ms) for this call, from entry through response
   * processing — including any time spent waiting on the shared connect.
   * Default: 60000.
   */
  timeoutMs?: number;
  signal?: AbortSignal;
}

/** Options for sandbox.suspend() and sandbox.resume(). */
export interface SuspendResumeOptions {
  /** Total budget (ms) for the call. Default: 180000. */
  timeoutMs?: number;
  signal?: AbortSignal;
}

/** Options for sandbox.expandVolume(). */
export interface ExpandVolumeOptions {
  /** Total budget (ms) for submitting the request. Default: 180000. */
  timeoutMs?: number;
  signal?: AbortSignal;
}

/** The PVC state reported by Kubernetes when sandbox.expandVolume() returns. */
export interface VolumeExpansionResult {
  /** Effective storage request, as a Kubernetes quantity. */
  requestedCapacity: string;
  /** Capacity reported by Kubernetes, or undefined if it has not reported one. */
  observedCapacity?: string;
  /** Kubernetes resize status for storage, or undefined if absent. */
  resizeStatus?: string;
  /** PVC conditions, including resize progress and errors. */
  conditions: k8s.V1PersistentVolumeClaimCondition[];
  /** Whether the PVC has reached the request with no reported resize in progress or error. */
  isComplete: boolean;
}

/**
 * Options accepted by every sandbox.files.* method. Kept as an alias of
 * {@link RuntimeCallOptions} so existing callers keep compiling.
 */
export type FileCallOptions = RuntimeCallOptions;

/**
 * Process settings that map 1:1 onto sandboxd's ProcessConfig (besides the
 * argv itself).
 */
export interface ProcessOptions {
  /**
   * Environment variables merged over sandboxd's own environment (not a
   * replacement for it); a key given here overrides sandboxd's value. Note
   * that `PATH` set here does not affect how the executable itself is looked
   * up — sandboxd resolves it against its own `PATH`.
   */
  env?: Readonly<Record<string, string>>;
  /**
   * Working directory, relative to the sandbox root. Default: the sandbox
   * root. sandboxd rejects a directory that resolves outside the sandbox
   * root (PERMISSION_DENIED).
   */
  cwd?: string;
}

/** Options accepted by sandbox.commands.run(). */
export interface RunOptions extends ProcessOptions, RuntimeCallOptions {}

/** POSIX signals sandboxd's SendSignal accepts. */
export type ProcessSignal = "SIGINT" | "SIGTERM" | "SIGKILL";

/** Terminal dimensions; each value must be an integer in [1, 65535]. */
export interface PtySize {
  cols: number;
  rows: number;
}

/**
 * One event of a process started with sandbox.commands.start(). Output is
 * raw bytes rather than text because a multi-byte character can be split
 * across two chunks; decode with one `TextDecoder` and `{ stream: true }`.
 */
export type ProcessEvent =
  | { type: "stdout"; data: Uint8Array }
  /** Never sent for a PTY process: the terminal merges stderr into stdout. */
  | { type: "stderr"; data: Uint8Array }
  /**
   * Final event. `exitCode` is -1 when the process was killed by a signal
   * (sandboxd reports Go's ExitCode(), not the shell's 128+N convention).
   */
  | { type: "exit"; exitCode: number };

/** Options accepted by sandbox.commands.start(). */
export interface StartOptions extends ProcessOptions {
  /** Allocates a pseudo-terminal of this size; stderr is then merged into stdout. */
  pty?: PtySize;
  /**
   * Budget (ms) from the call until sandboxd reports the process started
   * (including any time spent waiting on the shared connect). It does NOT
   * bound the process's lifetime. Default: 60000.
   */
  timeoutMs?: number;
  /**
   * Aborting this signal, before or after the process started, tears the
   * stream down, which makes sandboxd SIGKILL the process group.
   */
  signal?: AbortSignal;
  /**
   * Receive output as it arrives, instead of iterating `handle.events`. If
   * a callback throws, the process is killed and `wait()` rejects with that
   * error.
   */
  onStdout?(chunk: Uint8Array): void;
  onStderr?(chunk: Uint8Array): void;
}

/** Options accepted by ProcessHandle's write/signal/resize calls. */
export interface ProcessCallOptions {
  /** Total budget (ms) for this one call. Default: 60000. */
  timeoutMs?: number;
  signal?: AbortSignal;
}

export interface WriteOptions extends RuntimeCallOptions {
  /** POSIX file mode, e.g. "0644". Must match `^0[0-7]{3}$`. */
  mode?: string;
  /**
   * Add to the end of the file instead of replacing it. Not atomic. Default:
   * false. Cannot be combined with `createOnly`. A sandboxd that predates this
   * option ignores it and replaces the file.
   */
  append?: boolean;
  /**
   * Fail with `FAILED_PRECONDITION` if `path` already exists. Default: false.
   * Cannot be combined with `append`. A sandboxd that predates this option
   * ignores it and replaces the file.
   */
  createOnly?: boolean;
}

/** Options for sandbox.files.list(). */
export interface ListOptions extends RuntimeCallOptions {
  /** Include entries in subdirectories. Default: false. */
  recursive?: boolean;
  /**
   * Maximum depth when recursive is true. Must be a positive safe integer;
   * 1 lists immediate entries only. Omit for unlimited depth. Has no effect
   * when recursive is false or omitted.
   */
  maxDepth?: number;
}

export interface DeleteOptions extends RuntimeCallOptions {
  /** Delete non-empty directories recursively. Default: false. */
  recursive?: boolean;
}

export interface MkdirOptions extends RuntimeCallOptions {
  /** Also create missing parent directories. Default: false. */
  parents?: boolean;
  /** POSIX mode for a new directory, e.g. "0755". Must match `^0[0-7]{3}$`. */
  mode?: string;
}

/** Options for sandbox.files.move() and sandbox.files.copy(). */
export interface MoveCopyOptions extends RuntimeCallOptions {
  /** Replace an existing destination file. Never replaces a directory. Default: false. */
  overwrite?: boolean;
}

/** Result of sandbox.commands.run(). A non-zero exitCode is not an error. */
export interface ExecutionResult {
  stdout: string;
  stderr: string;
  exitCode: number;
}

/** Metadata returned by sandbox.files.stat() or an entry in files.list(). */
export interface FileEntry {
  /** Basename for stat ("/" for the root), or path relative to the listed directory. */
  name: string;
  size: number;
  type: "file" | "directory";
  /** Validated RFC3339 timestamp string, not converted to a Date. */
  modifiedAt: string;
  /** Octal POSIX mode, e.g. "0644", when the server reports one. */
  mode?: string;
}

/** Result of sandbox.files.list(). */
export interface DirectoryListing {
  path: string;
  entries: FileEntry[];
}

/**
 * Kind of change a {@link FileEvent} reports. The names match the Go and
 * Python SDKs. A sandboxd newer than this SDK can send a kind that has no
 * name here; it arrives as `unknown(<number>)`, so handle the kinds you need
 * and ignore the rest.
 */
export type FileEventType =
  | "create"
  | "write"
  | "remove"
  | "rename"
  | "chmod"
  | "error"
  | `unknown(${number})`;

/** One filesystem change reported by sandbox.watcher.watch(). */
export interface FileEvent {
  type: FileEventType;
  /**
   * Sandbox-root-relative path of the file or directory that changed. A
   * `rename` event carries the old path. When the new name is inside the
   * watched tree, it arrives as a separate `create` event.
   */
  path: string;
  /** Message of an `error` event, and "" for every other type. */
  error: string;
}

/** Options accepted by sandbox.watcher.watch(). */
export interface WatchOptions {
  /**
   * Also watch subdirectories, including ones created during the watch.
   * Default: false.
   */
  recursive?: boolean;
  /**
   * Budget (ms) for connecting to sandboxd before the watch starts. It does
   * NOT bound the wait for the first event or how long the watch runs. Use
   * `signal` to bound those. Default: 60000.
   */
  timeoutMs?: number;
  /** Aborting this signal, before or during the watch, ends the watch. */
  signal?: AbortSignal;
}

/**
 * Result of sandbox.status(): the Sandbox's `Ready` condition. Values match
 * the Python SDK's `Sandbox.status()`.
 */
export interface SandboxStatus {
  status: "SandboxReady" | "SandboxNotReady" | "SandboxNotFound";
  /** The condition's message; a fixed note when there is no condition. */
  message: string;
}

/** Result of sandbox.health(). */
export interface SandboxHealth {
  status: "ok";
  /** Seconds sandboxd has been running. */
  uptimeSeconds: number;
}

/**
 * Result of sandbox.metadata(): the non-sensitive, workload-scoped
 * configuration sandboxd exposes.
 */
export interface SandboxMetadata {
  /**
   * Environment variables the orchestrator injected into sandboxd. sandboxd
   * exposes only names matching its `--metadata-env-prefix` (default
   * `SANDBOX_`) and withholds any name that looks like a credential, so this
   * is not sandboxd's full environment. Empty when none apply.
   */
  env: Readonly<Record<string, string>>;
}

/**
 * Diagnostic logger injectable via SandboxClientOptions.logger.
 * Mirrors the Go client's logr.Logger usage (Options.Logger).
 */
export interface Logger {
  debug(message: string): void;
  info(message: string): void;
  warn(message: string): void;
  error(message: string): void;
}

/** The `additionalPodMetadata` block of a SandboxClaim spec. */
export interface PodMetadata {
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
}

/** One entry of a SandboxClaim's `spec.volumeClaimTemplates`. */
export interface VolumeClaimTemplate {
  metadata?: {
    name?: string;
    labels?: Record<string, string>;
    annotations?: Record<string, string>;
  };
  spec: k8s.V1PersistentVolumeClaimSpec;
}

/** Values the SandboxClaim `spec.lifecycle.shutdownPolicy` field accepts. */
export type ShutdownPolicy = "Delete" | "DeleteForeground" | "Retain";

export interface CreateSandboxOptions {
  sandboxReadyTimeout?: number;
  labels?: Record<string, string>;
  /**
   * Expire the claim after this many seconds, measured from the createSandbox
   * call (including provisioning time). Sets the claim's
   * `spec.lifecycle.shutdownTime` to that absolute deadline and its
   * `spec.lifecycle.shutdownPolicy` to `"Delete"` unless `shutdownPolicy` is
   * given. Must be a positive integer that produces a valid RFC3339 deadline.
   * Omit to leave expiration unset.
   */
  shutdownAfterSeconds?: number;
  /**
   * Value for the claim's `spec.lifecycle.shutdownPolicy`. `"Delete"` deletes
   * the claim and its sandbox. `"DeleteForeground"` does the same but keeps
   * the claim visible until the sandbox and its Pod are gone. `"Retain"`
   * deletes the sandbox and keeps the expired claim. When a timer is set and
   * no policy is given, the SDK sends `"Delete"`; the API's own default for an
   * omitted policy is `"Retain"`.
   */
  shutdownPolicy?: ShutdownPolicy;
  /**
   * Seconds, zero or more, for the claim's
   * `spec.lifecycle.ttlSecondsAfterFinished`. The timer starts only when the
   * Pod reaches Succeeded or Failed. A Pod with `restartPolicy: Always` does
   * not reach either phase when its containers exit, although node-pressure
   * eviction can still mark it Failed, so pair this with
   * `shutdownAfterSeconds`. With both timers, the earlier deadline wins.
   */
  ttlSecondsAfterFinished?: number;
  /**
   * Labels stamped onto the running Sandbox Pod through the claim's
   * `spec.additionalPodMetadata.labels`. Unlike `labels`, which land on the
   * SandboxClaim object, these are readable from inside the sandbox through
   * the Downward API. Only label syntax is checked client-side; the
   * controller's label-domain allowlist is enforced server-side.
   */
  podLabels?: Record<string, string>;
  /**
   * Annotations stamped onto the running Sandbox Pod through the claim's
   * `spec.additionalPodMetadata.annotations`.
   */
  podAnnotations?: Record<string, string>;
  /**
   * PersistentVolumeClaims to create for the sandbox, sent as the claim's
   * `spec.volumeClaimTemplates`. Setting this forces a cold start, because
   * warm pool Pods do not have these volumes. The controller validates the
   * templates against the SandboxTemplate's volume policy.
   */
  volumeClaimTemplates?: VolumeClaimTemplate[];
  /**
   * Environment variables to inject into the sandbox's first container, sent
   * as the claim's `spec.env`. Setting this forces a cold start, because warm
   * pool Pods are already running without them. The SandboxTemplate's
   * `envVarsInjectionPolicy` decides whether the controller accepts them.
   */
  env?: Record<string, string>;
  /**
   * Name for the SandboxClaim (a DNS-1123 subdomain) instead of a generated
   * one. A named claim is caller-owned: a failed create never deletes it and
   * `enableAutoCleanup()` only releases its handle. `deleteSandbox()` and
   * `deleteAll()` still delete it.
   */
  claimName?: string;
  /**
   * When the named claim already exists, attach to it instead of failing with
   * a 409. The claim must not be terminating and must reference the same warm
   * pool. Other creation options are not reapplied. Requires `claimName`.
   */
  adoptExisting?: boolean;
}

export interface GetSandboxOptions {
  /**
   * Seconds to wait for the claim to report its Sandbox name. An existing
   * claim is normally resolved already, so a short value fails fast on a claim
   * that never binds instead of spending the full ready budget. Defaults to,
   * and is capped at, the client's `sandboxReadyTimeout`.
   */
  resolveTimeout?: number;
  /**
   * Wait for the Sandbox to become Ready before returning (default `true`).
   * With `false`, getSandbox() only resolves the claim and checks that the
   * Sandbox exists, matching the Python SDK. The handle's `podIP` and
   * `serviceFQDN` are then taken from the Sandbox as it is at attach time and
   * may still be empty, in which case in-cluster connectivity fails on first
   * use; call getSandbox() again once the Sandbox is Ready.
   */
  waitForReady?: boolean;
}

export interface GetSandboxByNameOptions {
  /**
   * Wait for the Sandbox to become Ready before returning (default `true`).
   * With `false`, getSandboxByName() only checks that the Sandbox exists. The
   * handle's `podIP` and `serviceFQDN` are then taken from the Sandbox as it is
   * at that moment and may still be empty, in which case in-cluster
   * connectivity fails on first use.
   */
  waitForReady?: boolean;
  /**
   * Seconds to wait for the Sandbox to become Ready. Must be a positive
   * number. Defaults to the client's `sandboxReadyTimeout`.
   */
  sandboxReadyTimeout?: number;
}
