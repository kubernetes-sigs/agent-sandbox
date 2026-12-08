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

import {
  CoreV1Api,
  type CustomObjectsApi,
  type KubeConfig,
  PatchStrategy,
  setHeaderOptions,
  type V1OwnerReference,
  Watch,
} from "@kubernetes/client-node";
import {
  ProcessHandle,
  type ProcessSession,
  SandboxCommands,
  validatePtySize,
  validateTimeoutMs,
} from "./commands.js";
import {
  createConnectionStrategy,
  type SandboxdConnectionStrategy,
  type SandboxdTransport,
  selectPodIP,
} from "./connection.js";
import {
  CLAIM_API_GROUP,
  CLAIM_API_VERSION,
  CLAIM_PLURAL_NAME,
  CLEANUP_TIMEOUT_MS,
  DEFAULT_LIFECYCLE_TIMEOUT_MS,
  DEFAULT_MAX_COMMAND_OUTPUT_SIZE,
  DEFAULT_MAX_DOWNLOAD_SIZE,
  DEFAULT_MAX_METADATA_RESPONSE_SIZE,
  DEFAULT_MAX_UPLOAD_SIZE,
  DEFAULT_PORT_FORWARD_READY_TIMEOUT_MS,
  DEFAULT_SANDBOXD_GRPC_PORT,
  DEFAULT_SANDBOXD_REST_PORT,
  LIFECYCLE_POLL_INTERVAL_MS,
  POD_NAME_ANNOTATION,
  SANDBOX_API_GROUP,
  SANDBOX_API_VERSION,
  SANDBOX_PLURAL_NAME,
} from "./constants.js";
import {
  isK8s404,
  isK8s409,
  SandboxClosedError,
  SandboxConnectionError,
  SandboxdApiError,
  SandboxError,
  SandboxMetadataError,
  SandboxNotFoundError,
  SandboxTimeoutError,
} from "./exceptions.js";
import { SandboxFiles } from "./files.js";
import { noopLogger } from "./logger.js";
import { MetricsManager, recordLatency } from "./metrics.js";
import {
  ProcessClient,
  type ProcessSpec,
  StreamLocalFailure,
} from "./process.js";
import {
  resolveSandboxPath,
  SandboxdRestClient,
  SourceFailure,
  validateMode,
  validateWriteOptions,
} from "./rest.js";
import type { Span, TracerManager } from "./trace-manager.js";
import { spanErrorStatusCode, withSpan } from "./trace-manager.js";
import type {
  DeleteOptions,
  DirectoryListing,
  ExecutionResult,
  ExpandVolumeOptions,
  FileCallOptions,
  FileEntry,
  FileEvent,
  ListOptions,
  Logger,
  MkdirOptions,
  MoveCopyOptions,
  ProcessCallOptions,
  ProcessOptions,
  RunOptions,
  RuntimeCallOptions,
  SandboxdConnectivity,
  SandboxdOptions,
  SandboxHealth,
  SandboxMetadata,
  SandboxStatus,
  StartOptions,
  SuspendResumeOptions,
  VolumeExpansionResult,
  WatchOptions,
  WriteOptions,
} from "./types.js";
import {
  compareStorageQuantities,
  parseStorageQuantity,
  validateExpansionClaim,
  volumeExpansionResult,
} from "./volume-expansion.js";
import { SandboxWatcher } from "./watcher.js";

/** @internal The SandboxClaim that controls this Sandbox, if any. */
export function sandboxClaimOwnerUid(
  obj: Record<string, unknown>,
): string | undefined {
  const metadata = obj.metadata as
    | { ownerReferences?: V1OwnerReference[] }
    | undefined;
  const owner = metadata?.ownerReferences?.find(
    (ref) => ref.controller === true,
  );
  if (
    owner?.kind === "SandboxClaim" &&
    owner.apiVersion?.startsWith(`${CLAIM_API_GROUP}/`)
  ) {
    return owner.uid || undefined;
  }
}

/**
 * `status.conditions` of a Kubernetes object, or [] when it has none.
 * @internal Not part of the public API.
 */
export function readConditions(
  obj: Record<string, unknown> | undefined,
): Array<Record<string, string>> {
  const status = (obj?.status as Record<string, unknown>) ?? {};
  return (status.conditions as Array<Record<string, string>>) ?? [];
}

/**
 * True when a Watch `done(err)` signals the stream ended without a real
 * failure, so the caller should re-GET and restart the watch from a fresh
 * resourceVersion rather than surface the error:
 *  - `done(null)`: the server closed the long-poll connection normally;
 *  - AbortError: our own AbortController firing (deadline or success);
 *  - TimeoutError: @kubernetes/client-node 2.x aborts every watch after its
 *    30s request timeout — far shorter than the public ready-wait budget;
 *  - 410 Gone: the supplied resourceVersion has been compacted away.
 * @internal Not part of the public API.
 */
export function isWatchCleanClose(err: unknown): boolean {
  if (!err) return true;
  if (
    err instanceof Error &&
    (err.name === "AbortError" || err.name === "TimeoutError")
  ) {
    return true;
  }
  const code =
    (err as { statusCode?: number; code?: number }).statusCode ??
    (err as { statusCode?: number; code?: number }).code;
  return code === 410;
}

/**
 * Runs one watch on the Sandbox named `sandboxName` and resolves with the
 * first result `onEvent` returns. Never rejects.
 * @internal Not part of the public API.
 */
export function watchSandboxOnce<R>(args: {
  kubeConfig: KubeConfig;
  namespace: string;
  sandboxName: string;
  /** The watch reports changes made after this version. */
  resourceVersion: string | undefined;
  remainingMs: number;
  /** Ends the watch with `closed` when it aborts. */
  signal?: AbortSignal;
  /** Returns the result that ends the watch, or undefined to keep watching. */
  onEvent: (type: string, obj: Record<string, unknown>) => R | undefined;
  /**
   * The result when the watch ends without a failure (see
   * {@link isWatchCleanClose}), or when `remainingMs` or `signal` ends it.
   */
  closed: R;
  /** The result when the watch fails. */
  failed: (err: Error) => R;
}): Promise<R> {
  const { signal } = args;
  return new Promise((resolve) => {
    let abortController: AbortController | undefined;
    let settled = false;
    const settle = (result: R) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      signal?.removeEventListener("abort", onAbort);
      abortController?.abort();
      resolve(result);
    };
    const onAbort = () => settle(args.closed);
    const timer = setTimeout(onAbort, args.remainingMs);
    signal?.addEventListener("abort", onAbort, { once: true });
    const fail = (err: unknown) =>
      settle(args.failed(err instanceof Error ? err : new Error(String(err))));

    new Watch(args.kubeConfig)
      .watch(
        `/apis/${SANDBOX_API_GROUP}/${SANDBOX_API_VERSION}/namespaces/${args.namespace}/${SANDBOX_PLURAL_NAME}`,
        {
          fieldSelector: `metadata.name=${args.sandboxName}`,
          resourceVersion: args.resourceVersion,
        },
        (type: string, obj: Record<string, unknown>) => {
          if (type === "ERROR") {
            // Usually 410 Gone: the resourceVersion was compacted away.
            settle(args.closed);
            return;
          }
          const result = args.onEvent(type, obj);
          if (result !== undefined) settle(result);
        },
        (err: unknown) => {
          if (isWatchCleanClose(err)) settle(args.closed);
          else fail(err);
        },
      )
      .then((ac) => {
        if (settled) ac.abort();
        else abortController = ac;
      }, fail);
  });
}

/**
 * The `Ready` condition of a Kubernetes object, if the controller has
 * reported one.
 * @internal Not part of the public API.
 */
export function findReadyCondition(
  obj: Record<string, unknown> | undefined,
): Record<string, string> | undefined {
  return readConditions(obj).find((c) => c.type === "Ready");
}

/**
 * Races an operation against a timeout and always releases the timeout timer.
 * The timeout callback may return the timeout value or throw a timeout error.
 * @internal — not part of the public API.
 */
export async function raceWithTimeout<T>(
  operation: Promise<T>,
  timeoutMs: number,
  onTimeout: () => T,
): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    return await Promise.race([
      operation,
      new Promise<T>((resolve, reject) => {
        timer = setTimeout(() => {
          try {
            resolve(onTimeout());
          } catch (err) {
            reject(err);
          }
        }, timeoutMs);
      }),
    ]);
  } finally {
    if (timer !== undefined) {
      clearTimeout(timer);
    }
  }
}

function operatingModeOf(obj: Record<string, unknown>): string | undefined {
  const spec = (obj.spec as Record<string, unknown>) ?? {};
  return typeof spec.operatingMode === "string"
    ? spec.operatingMode
    : undefined;
}

function generationOf(obj: Record<string, unknown>): number {
  const metadata = (obj.metadata as Record<string, unknown>) ?? {};
  return typeof metadata.generation === "number" ? metadata.generation : 0;
}

function podNameOf(obj: Record<string, unknown>): string | undefined {
  const metadata = (obj.metadata as Record<string, unknown>) ?? {};
  const annotations = (metadata.annotations as Record<string, string>) ?? {};
  return annotations[POD_NAME_ANNOTATION] || undefined;
}

function podIPOf(obj: Record<string, unknown>): string {
  const status = (obj.status as Record<string, unknown>) ?? {};
  return selectPodIP(Array.isArray(status.podIPs) ? status.podIPs : []);
}

/** True when the condition is `True` and was observed at `minGeneration` or later. */
function conditionObserved(
  obj: Record<string, unknown>,
  type: string,
  minGeneration: number,
): boolean {
  const cond = readConditions(obj).find((c) => c.type === type);
  return (
    cond?.status === "True" &&
    Number(cond.observedGeneration ?? 0) >= minGeneration
  );
}

function lifecycleBudget(opts: SuspendResumeOptions | undefined): {
  timeoutMs: number;
  deadline: number;
} {
  const timeoutMs =
    opts?.timeoutMs === undefined
      ? DEFAULT_LIFECYCLE_TIMEOUT_MS
      : validateTimeoutMs("timeoutMs", opts.timeoutMs);
  return { timeoutMs, deadline: Date.now() + timeoutMs };
}

/** @internal — fully validated/defaulted form of SandboxdOptions. */
export interface ResolvedSandboxdOptions {
  connectivity: SandboxdConnectivity;
  restPort: number;
  grpcPort: number;
  portForwardReadyTimeoutMs: number;
  maxDownloadSize: number;
  maxUploadSize: number;
  maxMetadataResponseSize: number;
  maxCommandOutputSize: number;
  /**
   * Bare sandboxd token: `Authorization: Bearer <token>`, or `X-Sandboxd-Token`
   * (bare) in router mode because the router strips Authorization.
   */
  authToken?: string;
  /**
   * Bare sandbox-router token, sent as `Authorization: Bearer <token>` in
   * router mode only; the router strips it before forwarding.
   */
  routerAuthToken?: string;
  /** Namespace where sandbox-router-svc lives; undefined means the claim namespace. */
  routerNamespace?: string;
  /** Suppress the X-Sandbox-Pod-IP routing header/metadata. */
  disablePodIPRouting: boolean;
}

// Printable ASCII without spaces, so the value is always a legal header value.
// An illegal one would make fetch() throw an error that quotes the token.
const AUTH_TOKEN_RE = /^[\x21-\x7e]+$/;

function validateToken(
  name: string,
  token: string | undefined,
): string | undefined {
  if (token === undefined) return undefined;
  // The message must not echo the token.
  if (typeof token !== "string" || !AUTH_TOKEN_RE.test(token)) {
    throw new SandboxError(
      `${name} must be a non-empty string of printable ASCII characters with no spaces`,
      { telemetryCode: "invalid_argument" },
    );
  }
  return token;
}

function validateBoundedInt(
  name: string,
  value: number | undefined,
  max: number,
): number | undefined {
  if (value === undefined) return undefined;
  if (!Number.isInteger(value) || value <= 0 || value > max) {
    throw new SandboxError(
      `${name} must be a positive integer <= ${max}, got: ${value}`,
      { telemetryCode: "invalid_argument" },
    );
  }
  return value;
}

/**
 * Validates and defaults a SandboxdOptions bag. Every numeric field defaults
 * only when `undefined` — an explicit 0, NaN, Infinity, or negative value is
 * rejected rather than silently treated as "unlimited".
 * @internal
 */
export function normalizeSandboxdOptions(
  opts?: SandboxdOptions,
): ResolvedSandboxdOptions {
  const authToken = validateToken("sandboxd.authToken", opts?.authToken);
  const routerAuthToken = validateToken(
    "sandboxd.routerAuthToken",
    opts?.routerAuthToken,
  );
  const resolved: ResolvedSandboxdOptions = {
    connectivity: validateConnectivity(opts?.connectivity),
    restPort:
      validateBoundedInt("sandboxd.restPort", opts?.restPort, 65535) ??
      DEFAULT_SANDBOXD_REST_PORT,
    grpcPort:
      validateBoundedInt("sandboxd.grpcPort", opts?.grpcPort, 65535) ??
      DEFAULT_SANDBOXD_GRPC_PORT,
    portForwardReadyTimeoutMs:
      validateBoundedInt(
        "sandboxd.portForwardReadyTimeoutMs",
        opts?.portForwardReadyTimeoutMs,
        2147483647,
      ) ?? DEFAULT_PORT_FORWARD_READY_TIMEOUT_MS,
    maxDownloadSize:
      validateBoundedInt(
        "sandboxd.maxDownloadSize",
        opts?.maxDownloadSize,
        Number.MAX_SAFE_INTEGER,
      ) ?? DEFAULT_MAX_DOWNLOAD_SIZE,
    maxUploadSize:
      validateBoundedInt(
        "sandboxd.maxUploadSize",
        opts?.maxUploadSize,
        Number.MAX_SAFE_INTEGER,
      ) ?? DEFAULT_MAX_UPLOAD_SIZE,
    maxMetadataResponseSize:
      validateBoundedInt(
        "sandboxd.maxMetadataResponseSize",
        opts?.maxMetadataResponseSize,
        Number.MAX_SAFE_INTEGER,
      ) ?? DEFAULT_MAX_METADATA_RESPONSE_SIZE,
    // Must fit the gRPC transport's own receive-limit ceiling (~4 GiB).
    maxCommandOutputSize:
      validateBoundedInt(
        "sandboxd.maxCommandOutputSize",
        opts?.maxCommandOutputSize,
        0xffffffff,
      ) ?? DEFAULT_MAX_COMMAND_OUTPUT_SIZE,
    authToken,
    routerAuthToken,
    routerNamespace: validateRouterNamespace(opts?.routerNamespace),
    disablePodIPRouting: validateDisablePodIPRouting(opts?.disablePodIPRouting),
  };
  // With in-cluster connectivity both would dial the same pod address, so
  // REST and gRPC must be on distinct ports; the Go client rejects this too.
  if (resolved.restPort === resolved.grpcPort) {
    throw new SandboxError(
      `sandboxd.restPort and sandboxd.grpcPort must differ (both ${resolved.restPort})`,
      { telemetryCode: "invalid_argument" },
    );
  }
  return resolved;
}

const CONNECTIVITY_VALUES: readonly SandboxdConnectivity[] = [
  "port-forward",
  "router-port-forward",
  "in-cluster-service",
  "in-cluster-pod-ip",
];

function validateConnectivity(
  value: SandboxdConnectivity | undefined,
): SandboxdConnectivity {
  if (value === undefined) return "port-forward";
  if (!CONNECTIVITY_VALUES.includes(value)) {
    throw new SandboxError(
      `sandboxd.connectivity must be one of ${CONNECTIVITY_VALUES.map((v) => `"${v}"`).join(", ")}, got: ${String(value)}`,
      { telemetryCode: "invalid_argument" },
    );
  }
  return value;
}

/**
 * The discovery metric's mode label. The tunnel modes use the Go and Python
 * SDKs' labels: the apiserver tunnel to sandboxd on the pod is
 * `sandboxd_pod_tunnel`, and the tunnel through the sandbox-router is
 * `port_forward`. The in-cluster values are the underscore form of the
 * connectivity names, as in the Go SDK.
 */
function discoveryMode(connectivity: SandboxdConnectivity): string {
  switch (connectivity) {
    case "port-forward":
      return "sandboxd_pod_tunnel";
    case "router-port-forward":
      return "port_forward";
    default:
      return connectivity.replace(/-/g, "_");
  }
}

function validateRouterNamespace(
  value: string | undefined,
): string | undefined {
  if (value === undefined) return undefined;
  // A Kubernetes namespace is a DNS-1123 label.
  if (
    typeof value !== "string" ||
    value.length === 0 ||
    value.length > 63 ||
    !/^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/.test(value)
  ) {
    throw new SandboxError(
      `sandboxd.routerNamespace must be a valid Kubernetes namespace (DNS label), got: ${String(value)}`,
      { telemetryCode: "invalid_argument" },
    );
  }
  return value;
}

function validateDisablePodIPRouting(value: boolean | undefined): boolean {
  if (value === undefined) return false;
  if (typeof value !== "boolean") {
    throw new SandboxError(
      `sandboxd.disablePodIPRouting must be a boolean, got: ${String(value)}`,
      { telemetryCode: "invalid_argument" },
    );
  }
  return value;
}

/**
 * Validates run()'s argv/env/cwd shape before any connection is made, so a
 * malformed call fails fast with invalid_argument instead of surfacing as a
 * sandboxd RPC error (or, for a non-string, being silently coerced by
 * protobuf-es). Path semantics of `cwd` are left to sandboxd, which confines
 * it to the sandbox root.
 */
function validateProcessSpec(
  command: string,
  args: readonly string[],
  opts: ProcessOptions | undefined,
): ProcessSpec {
  if (typeof command !== "string" || command === "") {
    throw invalidArgumentError("command must be a non-empty string");
  }
  if (!Array.isArray(args) || args.some((a) => typeof a !== "string")) {
    throw invalidArgumentError("args must be an array of strings");
  }
  const env = opts?.env;
  if (env !== undefined) {
    if (typeof env !== "object" || env === null) {
      throw invalidArgumentError("env must be an object of string values");
    }
    for (const [key, value] of Object.entries(env)) {
      if (key === "" || key.includes("=") || typeof value !== "string") {
        throw invalidArgumentError(
          "env keys must be non-empty and contain no '=', and values must be strings",
        );
      }
    }
  }
  const cwd = opts?.cwd;
  if (cwd !== undefined && typeof cwd !== "string") {
    throw invalidArgumentError("cwd must be a string");
  }
  return {
    command: [command, ...args],
    ...(env !== undefined && { env }),
    ...(cwd !== undefined && cwd !== "" && { cwd }),
  };
}

function invalidArgumentError(message: string): SandboxError {
  return new SandboxError(message, { telemetryCode: "invalid_argument" });
}

/**
 * The executable's base name only, so a span never carries a full path
 * (paths are kept out of telemetry, as for the files API).
 */
function executableName(command: string): string {
  return command.slice(command.lastIndexOf("/") + 1);
}

/**
 * Whether err cancels a measured call rather than failing it: the handle
 * closed, or an abort signal fired for a reason other than a deadline
 * expiring. A cancelled call stops at an arbitrary point, so its duration
 * says nothing about sandbox latency; the Go SDK skips context.Canceled
 * samples the same way. Timeouts stay recorded as failures, including a
 * caller deadline passed as AbortSignal.timeout(), whose TimeoutError
 * reason is the JS equivalent of context.DeadlineExceeded.
 */
function isCancellation(err: unknown, userSignal?: AbortSignal): boolean {
  if (err instanceof SandboxTimeoutError) return false;
  if (err instanceof SandboxClosedError) return true;
  // AbortSignal.timeout() expires with a DOMException named TimeoutError.
  if (err instanceof Error && err.name === "TimeoutError") return false;
  if (userSignal?.aborted && err === userSignal.reason) return true;
  // The default reason of a bare AbortController.abort().
  return err instanceof Error && err.name === "AbortError";
}

function classifyForTelemetry(
  err: unknown,
  userSignal: AbortSignal | undefined,
): { code: string; message: string } {
  // A user-cancelled operation can reject with the caller's own reason
  // (any shape, not necessarily a SandboxError) — classify it before
  // inspecting the error's own type.
  if (userSignal?.aborted && err === userSignal.reason) {
    return { code: "cancelled", message: "sandbox operation failed" };
  }
  if (err instanceof SandboxError) {
    return { code: err.telemetryCode, message: "sandbox operation failed" };
  }
  return { code: "unknown", message: "sandbox operation failed" };
}

/**
 * One lazily-established connection to sandboxd inside the Pod: the
 * transport (a port-forward tunnel, or a pod-network address) plus the REST
 * and gRPC clients scoped to it. REST and
 * gRPC always come from the same generation; a transport failure discards
 * the whole thing rather than one leg of it. Never exposed as a public
 * field/getter type — only used inside this module's private methods, and
 * threaded into files.ts/commands.ts facades through closures over plain
 * public types, so it never appears in Sandbox's declaration surface.
 */
interface ConnectionGeneration {
  id: number;
  transport: SandboxdTransport;
  rest: SandboxdRestClient;
  process: ProcessClient;
  /** Aborted to invalidate every in-flight operation sharing this generation. */
  abortController: AbortController;
}

/**
 * Internal initialisation bag passed from SandboxClient to Sandbox constructor.
 * Not part of the public API.
 */
export interface SandboxInit {
  claimName: string;
  claimUid?: string;
  sandboxName: string;
  sandboxUid?: string;
  podName: string;
  /** Pod IP chosen from status.podIPs; "" when unknown. */
  podIP?: string;
  /** status.serviceFQDN; "" when the Sandbox has no headless Service. */
  serviceFQDN?: string;
  namespace: string;
  customObjectsApi: CustomObjectsApi;
  kubeConfig: KubeConfig;
  kubeContext?: string;
  sandboxdOptions: ResolvedSandboxdOptions;
  tracingManager: TracerManager | null;
  traceServiceName: string;
  /** Latency histograms; defaults to a no-op manager when omitted. */
  metricsManager?: MetricsManager | null;
  logger?: Logger;
}

/**
 * A claimed Sandbox resource handle: stable identity (claim / sandbox / pod
 * names + namespace) plus lifecycle (`close()` / `closeLocal()`) and lazy
 * connectivity to the sandbox runtime via `.files` and `.commands`. Obtain
 * instances via SandboxClient.createSandbox() or getSandbox().
 *
 * The connection to sandboxd (REST files API + gRPC process API) is
 * established lazily on first use and is never retried automatically: a
 * failed operation is never replayed, and a transport failure discards the
 * whole connection generation so the next call reconnects from scratch. See
 * the SDK README for the full connectivity/trust model.
 */
export class Sandbox {
  readonly claimName: string;
  private readonly claimUid?: string;
  readonly sandboxName: string;
  private readonly sandboxUid?: string;
  private _podName: string;
  private _podIP: string;
  /**
   * In-cluster DNS name of the Sandbox's headless Service, or "" when it has
   * none (spec.service unset or false).
   */
  readonly serviceFQDN: string;
  readonly namespace: string;

  protected readonly tracingManager: TracerManager | null;
  protected readonly customObjectsApi: CustomObjectsApi;
  protected readonly logger: Logger;

  private connectionStrategy: SandboxdConnectionStrategy;
  private readonly kubeConfig: KubeConfig;
  private readonly kubeContext?: string;
  private coreApi?: CoreV1Api;
  private readonly sandboxdOptions: ResolvedSandboxdOptions;
  private readonly traceServiceName: string;
  private readonly metrics: MetricsManager;

  private _isClosed = false;
  private _inflightCount = 0;
  private _drainResolvers: Array<() => void> = [];

  private readonly connectAbortController = new AbortController();
  private readonly lifecycleAbortController = new AbortController();
  private generationCounter = 0;
  private currentGeneration: ConnectionGeneration | null = null;
  private connectingPromise: Promise<ConnectionGeneration> | null = null;
  private connectionEpoch = 0;
  private invalidationPromise: Promise<void> | null = null;
  private releaseLocalPromise: Promise<void> | null = null;
  private deletionPromise: Promise<void> | null = null;
  private lifecycleTail: Promise<unknown> = Promise.resolve();
  private lastModePatch: Promise<unknown> = Promise.resolve();
  private lastVolumePatch: Promise<unknown> = Promise.resolve();
  private lifecycleUid?: string;

  private _files?: SandboxFiles;
  private _commands?: SandboxCommands;
  private _watcher?: SandboxWatcher;

  constructor(init: SandboxInit) {
    this.claimName = init.claimName;
    this.claimUid = init.claimUid;
    this.sandboxName = init.sandboxName;
    this.sandboxUid = init.sandboxUid;
    this._podName = init.podName;
    this._podIP = init.podIP ?? "";
    this.serviceFQDN = init.serviceFQDN ?? "";
    this.namespace = init.namespace;
    this.customObjectsApi = init.customObjectsApi;
    this.kubeConfig = init.kubeConfig;
    this.kubeContext =
      init.kubeContext ?? init.kubeConfig.getCurrentContext?.();
    this.sandboxdOptions = init.sandboxdOptions;
    this.tracingManager = init.tracingManager;
    this.traceServiceName = init.traceServiceName;
    this.metrics = init.metricsManager ?? MetricsManager.noop();
    this.logger = init.logger ?? noopLogger;
    this.connectionStrategy = this.createStrategy();
  }

  /** The Pod name. Refreshed by `resume()`. */
  get podName(): string {
    return this._podName;
  }

  /**
   * The pod IP (IPv4 preferred) observed when the handle was created, or ""
   * when unknown. Refreshed by `resume()`, but not if the pod is rescheduled
   * for any other reason.
   */
  get podIP(): string {
    return this._podIP;
  }

  private createStrategy(): SandboxdConnectionStrategy {
    return createConnectionStrategy(this.sandboxdOptions.connectivity, {
      kubeConfig: this.kubeConfig,
      namespace: this.namespace,
      podName: this._podName,
      podIP: this._podIP,
      serviceFQDN: this.serviceFQDN,
      restPort: this.sandboxdOptions.restPort,
      grpcPort: this.sandboxdOptions.grpcPort,
      routerNamespace: this.sandboxdOptions.routerNamespace ?? this.namespace,
      handshakeTimeoutMs: this.sandboxdOptions.portForwardReadyTimeoutMs,
      logger: this.logger,
    });
  }

  /**
   * Returns true if the handle has not been closed.
   */
  get isActive(): boolean {
    return !this._isClosed;
  }

  /** Runs commands inside the sandbox. Connects to sandboxd lazily. */
  get commands(): SandboxCommands {
    if (!this._commands) {
      this._commands = new SandboxCommands({
        run: (command, args, opts) => this.runCommandImpl(command, args, opts),
        start: (command, args, opts) =>
          this.startCommandImpl(command, args, opts),
      });
    }
    return this._commands;
  }

  /** Reads/writes files inside the sandbox. Connects to sandboxd lazily. */
  get files(): SandboxFiles {
    if (!this._files) {
      this._files = new SandboxFiles({
        read: (path, opts) => this.readFileImpl(path, opts),
        write: (path, content, opts) => this.writeFileImpl(path, content, opts),
        readStream: (path, opts) => this.readStreamImpl(path, opts),
        writeStream: (path, content, opts) =>
          this.writeStreamImpl(path, content, opts),
        stat: (path, opts) => this.statImpl(path, opts),
        exists: (path, opts) => this.existsImpl(path, opts),
        list: (path, opts) => this.listImpl(path, opts),
        delete: (path, opts) => this.deleteFileImpl(path, opts),
        mkdir: (path, opts) => this.mkdirImpl(path, opts),
        move: (source, destination, opts) =>
          this.transferImpl("move", source, destination, opts),
        copy: (source, destination, opts) =>
          this.transferImpl("copy", source, destination, opts),
        extract: (path, archive, opts) => this.extractImpl(path, archive, opts),
      });
    }
    return this._files;
  }

  /** Watches directories inside the sandbox. Connects to sandboxd lazily. */
  get watcher(): SandboxWatcher {
    if (!this._watcher) {
      this._watcher = new SandboxWatcher({
        watch: (path, opts) => this.watchImpl(path, opts),
      });
    }
    return this._watcher;
  }

  /**
   * Probes sandboxd's `/v1/health`. Resolves with sandboxd's report when it
   * is ready. Connects to sandboxd lazily, and that connect already waits
   * for sandboxd to become healthy: a first call against a not-yet-ready
   * sandboxd therefore fails with the connect's timeout or connection error,
   * not a 503. Only on an already-established connection does an unready
   * sandboxd (e.g. shutting down) reject with a `SandboxdApiError` (status
   * 503). The SDK never retries automatically.
   */
  health(opts?: RuntimeCallOptions): Promise<SandboxHealth> {
    return this.healthImpl(opts);
  }

  /**
   * Reads sandboxd's `/v1/metadata`: the non-sensitive, workload-scoped
   * environment the orchestrator injected. sandboxd serves only variables
   * matching its `--metadata-env-prefix` (default `SANDBOX_`) and withholds
   * credential-looking names, so this is never sandboxd's full environment.
   * Connects to sandboxd lazily. The SDK never retries automatically.
   */
  metadata(opts?: RuntimeCallOptions): Promise<SandboxMetadata> {
    return this.metadataImpl(opts);
  }

  /**
   * Reads the Sandbox's `Ready` condition from Kubernetes. Resolves with
   * `SandboxNotFound` when the Sandbox object is gone, including after
   * `close()`, and with `SandboxNotReady` when it has no `Ready` condition
   * yet. Any other failure to read it rejects with a {@link SandboxError}.
   * Unlike `health()`, this does not connect to sandboxd.
   */
  async status(): Promise<SandboxStatus> {
    const sandboxObj = await this.readSandboxObject();
    if (!sandboxObj) {
      return {
        status: "SandboxNotFound",
        message: "Sandbox object not found in Kubernetes.",
      };
    }

    const ready = findReadyCondition(sandboxObj);
    if (!ready) {
      return {
        status: "SandboxNotReady",
        message: "Ready condition not reported yet.",
      };
    }
    return {
      status: ready.status === "True" ? "SandboxReady" : "SandboxNotReady",
      message: ready.message ?? "",
    };
  }

  /**
   * Reads the Sandbox's current pod IP from `status.podIPs` (IPv4 preferred,
   * canonical form). Unlike the `podIP` snapshot taken when the handle became
   * ready, every call queries Kubernetes, because the pod IP changes when the
   * pod restarts (e.g. a Suspended Sandbox resumed). Resolves with `undefined`
   * when there is no usable IP yet or the Sandbox object is gone, including
   * after `close()`. Any other failure to read it rejects with a
   * {@link SandboxError}.
   */
  async getPodIP(): Promise<string | undefined> {
    const sandboxObj = await this.readSandboxObject();
    return (sandboxObj && podIPOf(sandboxObj)) || undefined;
  }

  /**
   * Whether the Sandbox asks the controller to stay suspended
   * (`spec.operatingMode` is `Suspended`). This is the desired state: the pod
   * may still be terminating, which `suspend()` waits for. Rejects with a
   * {@link SandboxNotFoundError} when the Sandbox object is gone.
   */
  async isSuspended(): Promise<boolean> {
    const obj = await this.readLiveSandbox();
    return operatingModeOf(obj) === "Suspended";
  }

  /**
   * Requests a storage increase for the existing PVC created from a named
   * volume claim template. Kubernetes and the storage driver apply the change
   * asynchronously. Calling again with an equal or smaller target reads the
   * current PVC state. A replacement Pod that mounts the same PVC keeps the
   * expanded capacity; if the PVC itself is deleted and recreated, the
   * controller uses the storage request in `Sandbox.spec.volumeClaimTemplates`.
   */
  async expandVolume(
    templateName: string,
    target: string,
    opts?: ExpandVolumeOptions,
  ): Promise<VolumeExpansionResult> {
    const targetCapacity = parseStorageQuantity(target);
    if (templateName.length === 0 || targetCapacity.coefficient === 0n) {
      throw new SandboxError(
        "Volume expansion requires a volume claim template name and a positive capacity.",
      );
    }
    const sandboxUid = this.sandboxUid;
    if (!sandboxUid) {
      throw new SandboxMetadataError(
        `Sandbox '${this.sandboxName}' has no UID from attachment.`,
      );
    }
    const claimUid = this.claimUid;
    if (!claimUid) {
      throw new SandboxMetadataError(
        `Sandbox '${this.sandboxName}' has no SandboxClaim UID from attachment.`,
      );
    }
    const budget = lifecycleBudget(opts);
    const { signal, dispose } = this.lifecycleSignal(
      opts,
      budget,
      "expand volume",
    );
    const name = `${templateName}-${this.sandboxName}`;
    const namespace = this.namespace;
    try {
      return await this.serializeLifecycle(signal, async () => {
        // An abandoned PATCH can still land after the caller stops waiting.
        await this.abortable(signal, this.lastVolumePatch);
        let pvcUid: string | undefined;
        const maxAttempts = 5;
        for (let attempt = 1; ; attempt++) {
          signal.throwIfAborted();
          this.assertExpansionContext();
          const obj = await this.abortable(
            signal,
            this.readLiveSandbox(sandboxUid),
          );
          if (sandboxClaimOwnerUid(obj) !== claimUid) {
            throw new SandboxNotFoundError(
              `Sandbox '${this.sandboxName}' is no longer controlled by SandboxClaim '${this.claimName}'.`,
            );
          }
          const spec = obj.spec as
            | { volumeClaimTemplates?: Array<{ metadata?: { name?: string } }> }
            | undefined;
          if (
            !spec?.volumeClaimTemplates?.some(
              (template) => template.metadata?.name === templateName,
            )
          ) {
            throw new SandboxError(
              `Sandbox '${this.sandboxName}' has no volume claim template '${templateName}'.`,
            );
          }
          signal.throwIfAborted();
          this.assertExpansionContext();
          this.coreApi ??= this.kubeConfig.makeApiClient(CoreV1Api);
          const core = this.coreApi;
          const pvc = await this.abortable(
            signal,
            core.readNamespacedPersistentVolumeClaim({ name, namespace }),
          );
          pvcUid = validateExpansionClaim(pvc, name, sandboxUid, pvcUid);
          const current = parseStorageQuantity(
            pvc.spec?.resources?.requests?.storage ?? "0",
          );
          if (compareStorageQuantities(targetCapacity, current) <= 0) {
            return volumeExpansionResult(pvc);
          }
          const resourceVersion = pvc.metadata?.resourceVersion;
          if (!resourceVersion) {
            throw new SandboxMetadataError(
              `PVC '${name}' has no resource version.`,
            );
          }
          // Reject a concurrent write before an older target can replace it.
          signal.throwIfAborted();
          if (Date.now() >= budget.deadline) {
            throw new SandboxTimeoutError(
              `Sandbox '${this.sandboxName}' did not expand volume within ${budget.timeoutMs}ms.`,
            );
          }
          this.assertExpansionContext();
          try {
            const patch = core.patchNamespacedPersistentVolumeClaim(
              {
                name,
                namespace,
                body: {
                  metadata: { uid: pvcUid, resourceVersion },
                  spec: { resources: { requests: { storage: target } } },
                },
              },
              setHeaderOptions("Content-Type", PatchStrategy.MergePatch),
            );
            this.lastVolumePatch = patch.catch(() => {});
            const updated = await this.abortable(signal, patch);
            return volumeExpansionResult(updated);
          } catch (err) {
            if (!isK8s409(err) || attempt === maxAttempts) throw err;
          }
        }
      });
    } catch (err) {
      signal.throwIfAborted();
      if (err instanceof SandboxError) throw err;
      throw new SandboxError(
        `Failed to expand PVC '${name}' in namespace '${namespace}'.`,
        { cause: err },
      );
    } finally {
      dispose();
    }
  }

  private assertExpansionContext(): void {
    if (this.kubeConfig.getCurrentContext?.() !== this.kubeContext) {
      throw new SandboxMetadataError(
        "Kubernetes context changed after attachment. Create a new SandboxClient for this context.",
      );
    }
  }

  /**
   * Sets `spec.operatingMode` to `Suspended`, closes the sandboxd connection,
   * and waits for the `Suspended` condition. Idempotent. Persistent volumes
   * survive; processes, memory and `emptyDir` data do not.
   */
  async suspend(opts?: SuspendResumeOptions): Promise<void> {
    const start = performance.now();
    // null means the call was cancelled and records no sample at all.
    let status: "success" | "failure" | null = "success";
    // Setup stays inside the measured boundary so a validation failure also
    // records a sample; disposeSignal is set only after lifecycleSignal.
    let disposeSignal: (() => void) | undefined;
    try {
      const budget = lifecycleBudget(opts);
      const { signal, dispose } = this.lifecycleSignal(opts, budget, "suspend");
      disposeSignal = dispose;
      await this.serializeLifecycle(signal, async () => {
        const { uid, generation } = await this.setOperatingMode(
          "Suspended",
          signal,
        );
        // Close first so a timed-out wait does not leave a connection to a dying pod.
        await this.abortable(
          signal,
          this.dropConnection("Sandbox is suspending"),
        );
        await this.waitForSandbox(
          "suspend",
          uid,
          budget,
          signal,
          (obj) =>
            operatingModeOf(obj) === "Suspended" &&
            conditionObserved(obj, "Suspended", generation),
        );
        this.logger.info(`Sandbox '${this.sandboxName}' suspended`);
      });
    } catch (err) {
      status = isCancellation(err, opts?.signal) ? null : "failure";
      throw err;
    } finally {
      disposeSignal?.();
      if (status !== null) {
        recordLatency(this.metrics.suspendLatency, start, status);
      }
    }
  }

  /**
   * Sets `spec.operatingMode` to `Running` and waits for the `Ready`
   * condition. Idempotent. The next `files` or `commands` call connects to
   * the new pod.
   */
  async resume(opts?: SuspendResumeOptions): Promise<void> {
    const start = performance.now();
    // null means the call was cancelled and records no sample at all.
    let status: "success" | "failure" | null = "success";
    // Setup stays inside the measured boundary so a validation failure also
    // records a sample; disposeSignal is set only after lifecycleSignal.
    let disposeSignal: (() => void) | undefined;
    try {
      const budget = lifecycleBudget(opts);
      const { signal, dispose } = this.lifecycleSignal(
        opts,
        budget,
        "become ready",
      );
      disposeSignal = dispose;
      await this.serializeLifecycle(signal, async () => {
        const { uid, generation, changed } = await this.setOperatingMode(
          "Running",
          signal,
        );
        if (changed) {
          await this.abortable(
            signal,
            this.dropConnection("Sandbox is resuming"),
          );
        }
        const obj = await this.waitForSandbox(
          "become ready",
          uid,
          budget,
          signal,
          (o) =>
            operatingModeOf(o) === "Running" &&
            conditionObserved(o, "Ready", generation),
        );
        const podIP = podIPOf(obj);
        const podName = podNameOf(obj) ?? this.sandboxName;
        if (
          changed ||
          (podIP && podIP !== this._podIP) ||
          podName !== this._podName
        ) {
          this._podIP = podIP;
          this._podName = podName;
          this.connectionStrategy = this.createStrategy();
          await this.abortable(
            signal,
            this.dropConnection("Sandbox pod changed"),
          );
        }
        this.logger.info(`Sandbox '${this.sandboxName}' resumed`);
      });
    } catch (err) {
      status = isCancellation(err, opts?.signal) ? null : "failure";
      throw err;
    } finally {
      disposeSignal?.();
      if (status !== null) {
        recordLatency(this.metrics.resumeLatency, start, status);
      }
    }
  }

  /**
   * Reads the Sandbox object. Resolves with `undefined` when it is gone.
   * Any other failure rejects with a {@link SandboxError}.
   */
  private async readSandboxObject(): Promise<
    Record<string, unknown> | undefined
  > {
    try {
      return (await this.customObjectsApi.getNamespacedCustomObject({
        group: SANDBOX_API_GROUP,
        version: SANDBOX_API_VERSION,
        namespace: this.namespace,
        plural: SANDBOX_PLURAL_NAME,
        name: this.sandboxName,
      })) as Record<string, unknown>;
    } catch (err: unknown) {
      if (isK8s404(err)) return undefined;
      throw new SandboxError(
        `Failed to read Sandbox '${this.sandboxName}' in namespace '${this.namespace}'.`,
        { cause: err },
      );
    }
  }

  /**
   * Like readSandboxObject(), but rejects with a SandboxNotFoundError when the
   * Sandbox is gone, terminating, or replaced. The first successful read pins
   * the `uid` on the handle, so a same-name Sandbox created later is rejected.
   */
  private async readLiveSandbox(
    uid?: string,
  ): Promise<Record<string, unknown>> {
    const obj = await this.readSandboxObject();
    const metadata = (obj?.metadata as Record<string, unknown>) ?? {};
    if (!obj) {
      throw new SandboxNotFoundError(
        `Sandbox '${this.sandboxName}' not found in namespace '${this.namespace}'.`,
      );
    }
    if (metadata.deletionTimestamp) {
      throw new SandboxNotFoundError(
        `Sandbox '${this.sandboxName}' is terminating.`,
      );
    }
    const expectedUid = uid ?? this.lifecycleUid;
    if (expectedUid !== undefined && metadata.uid !== expectedUid) {
      throw new SandboxNotFoundError(
        `Sandbox '${this.sandboxName}' was replaced.`,
      );
    }
    if (
      this.lifecycleUid === undefined &&
      typeof metadata.uid === "string" &&
      metadata.uid !== ""
    ) {
      this.lifecycleUid = metadata.uid;
    }
    return obj;
  }

  /**
   * Sets `spec.operatingMode` unless already set. Resolves with the UID and
   * the generation the controller must observe.
   */
  private async setOperatingMode(
    mode: "Running" | "Suspended",
    signal: AbortSignal,
  ): Promise<{ uid: string; generation: number; changed: boolean }> {
    if (!this.isActive) {
      throw new SandboxClosedError("Sandbox handle is closed");
    }
    if (signal.aborted) throw signal.reason;
    // A patch abandoned by a timed-out call can still land. Read after it does.
    await this.abortable(signal, this.lastModePatch);
    if (signal.aborted) throw signal.reason;
    const obj = await this.abortable(signal, this.readLiveSandbox());
    // A cancelled or expired call must not change the operating mode.
    if (signal.aborted) throw signal.reason;
    const metadata = obj.metadata as Record<string, unknown>;
    const uid = metadata.uid;
    if (typeof uid !== "string" || uid === "") {
      throw new SandboxMetadataError(
        `Sandbox '${this.sandboxName}' has no metadata.uid.`,
      );
    }
    if (operatingModeOf(obj) === mode) {
      return { uid, generation: generationOf(obj), changed: false };
    }
    let patched: Record<string, unknown>;
    try {
      // The test op rejects the patch if the Sandbox was replaced after the read.
      const patch = this.customObjectsApi.patchNamespacedCustomObject({
        group: SANDBOX_API_GROUP,
        version: SANDBOX_API_VERSION,
        namespace: this.namespace,
        plural: SANDBOX_PLURAL_NAME,
        name: this.sandboxName,
        body: [
          { op: "test", path: "/metadata/uid", value: uid },
          { op: "add", path: "/spec/operatingMode", value: mode },
        ],
      });
      this.lastModePatch = patch.catch(() => {});
      patched = (await this.abortable(signal, patch)) as Record<
        string,
        unknown
      >;
    } catch (err: unknown) {
      if (isK8s404(err)) {
        throw new SandboxNotFoundError(
          `Sandbox '${this.sandboxName}' not found in namespace '${this.namespace}'.`,
          { cause: err },
        );
      }
      throw new SandboxError(
        `Failed to set operatingMode ${mode} on Sandbox '${this.sandboxName}' in namespace '${this.namespace}'.`,
        { cause: err },
      );
    }
    return { uid, generation: generationOf(patched), changed: true };
  }

  /**
   * Waits until `done` accepts the Sandbox. Rejects with a
   * SandboxTimeoutError once the budget runs out.
   *
   * A GET reports a deleted, terminating, or replaced Sandbox. Between GETs
   * a watch reports changes as they happen, as in the Go and Python clients.
   * Rejects with a SandboxError when the watch fails, for example because
   * the credentials lack the `watch` verb.
   */
  private async waitForSandbox(
    description: string,
    uid: string,
    budget: { timeoutMs: number; deadline: number },
    signal: AbortSignal,
    done: (obj: Record<string, unknown>) => boolean,
  ): Promise<Record<string, unknown>> {
    while (true) {
      if (signal.aborted) throw signal.reason;
      const obj = await this.abortable(signal, this.readLiveSandbox(uid));
      if (signal.aborted) throw signal.reason;
      if (done(obj)) return obj;
      const remaining = budget.deadline - Date.now();
      if (remaining <= 0) {
        throw new SandboxTimeoutError(
          `Sandbox '${this.sandboxName}' did not ${description} within ${budget.timeoutMs}ms.`,
        );
      }
      const metadata = obj.metadata as Record<string, unknown>;
      const result = await watchSandboxOnce<
        | { obj: Record<string, unknown> }
        | { error: Error }
        | "recheck"
        | "closed"
      >({
        kubeConfig: this.kubeConfig,
        namespace: this.namespace,
        sandboxName: this.sandboxName,
        resourceVersion: metadata.resourceVersion as string | undefined,
        remainingMs: remaining,
        signal,
        closed: "closed",
        failed: (error) => ({ error }),
        onEvent: (type, event) => {
          if (type !== "ADDED" && type !== "MODIFIED" && type !== "DELETED") {
            return undefined;
          }
          const eventMetadata =
            (event.metadata as Record<string, unknown>) ?? {};
          // The next GET reports a deleted, replaced, or terminating Sandbox.
          if (
            type === "DELETED" ||
            eventMetadata.uid !== uid ||
            eventMetadata.deletionTimestamp
          ) {
            return "recheck";
          }
          return done(event) ? { obj: event } : undefined;
        },
      });
      if (result === "recheck") continue;
      if (result !== "closed") {
        if ("obj" in result) return result.obj;
        throw new SandboxError(
          `Failed to watch Sandbox '${this.sandboxName}' in namespace '${this.namespace}'.`,
          { cause: result.error },
        );
      }
      // Spaces out the GETs when the API server keeps closing the watch.
      await this.sleep(
        Math.min(LIFECYCLE_POLL_INTERVAL_MS, budget.deadline - Date.now()),
        signal,
      );
    }
  }

  /**
   * Aborts when the caller cancels, the handle closes, or the budget runs out.
   * The budget starts at the call, so it also covers time spent queued.
   */
  private lifecycleSignal(
    opts: SuspendResumeOptions | undefined,
    budget: { timeoutMs: number },
    description: string,
  ): { signal: AbortSignal; dispose: () => void } {
    const timeout = new AbortController();
    const timer = setTimeout(() => {
      timeout.abort(
        new SandboxTimeoutError(
          `Sandbox '${this.sandboxName}' did not ${description} within ${budget.timeoutMs}ms.`,
        ),
      );
    }, budget.timeoutMs);
    const signals = [this.connectAbortController.signal, timeout.signal];
    if (opts?.signal) signals.push(opts.signal);
    return {
      signal: AbortSignal.any(signals),
      dispose: () => {
        clearTimeout(timer);
        // Settles the composite signal so its wait listeners are released.
        timeout.abort();
      },
    };
  }

  /**
   * Runs suspend() and resume() calls one at a time. A call that is aborted or
   * expires while queued rejects at once and never starts.
   */
  private serializeLifecycle<T>(
    signal: AbortSignal,
    fn: () => Promise<T>,
  ): Promise<T> {
    const start = async () => {
      if (signal.aborted) throw signal.reason;
      return fn();
    };
    const run = this.lifecycleTail.then(start, start);
    this.lifecycleTail = run.catch(() => {});
    return this.abortable(signal, run);
  }

  /**
   * Settles with `promise`, or rejects as soon as `signal` aborts. The
   * underlying work keeps running, so an expired call never blocks the calls
   * queued behind it.
   */
  private abortable<T>(signal: AbortSignal, promise: Promise<T>): Promise<T> {
    return new Promise<T>((resolve, reject) => {
      if (signal.aborted) {
        promise.catch(() => {});
        reject(signal.reason);
        return;
      }
      const onAbort = () => reject(signal.reason);
      signal.addEventListener("abort", onAbort, { once: true });
      promise.then(
        (v) => {
          signal.removeEventListener("abort", onAbort);
          resolve(v);
        },
        (e) => {
          signal.removeEventListener("abort", onAbort);
          reject(e);
        },
      );
    });
  }

  /** Discards the current sandboxd connection; the next call reconnects. */
  private async dropConnection(reason: string): Promise<void> {
    // Connect attempts that started before the drop must not install a generation.
    this.connectionEpoch++;
    this.connectingPromise = null;
    const gen = this.currentGeneration;
    if (gen) {
      this.invalidateGeneration(
        gen,
        new SandboxConnectionError(reason, "unavailable"),
      );
    }
    await this.invalidationPromise;
  }

  /**
   * Marks the handle closed and ends its tracing lifecycle span (if any).
   * Does NOT delete the SandboxClaim from Kubernetes.
   * Use this to release local resources without destroying the live claim —
   * e.g. SandboxClient.getSandbox() evicting a stale cached handle whose claim
   * may no longer be owned by it.
   */
  async closeLocal(): Promise<void> {
    this._isClosed = true;
    this.connectAbortController.abort(
      new SandboxClosedError("Sandbox handle is closing"),
    );
    await this.releaseLocal();
  }

  /**
   * Closes the handle and deletes the SandboxClaim.
   *
   * A missing claim (404) is treated as success. Any other failure — including
   * the cleanup timeout — is re-thrown as a {@link SandboxError} so callers can
   * retry; the handle is still marked closed and the claim may be re-deleted
   * via {@link SandboxClient.deleteSandbox}.
   */
  async close(): Promise<void> {
    // Prevent new work immediately so the in-flight count stabilises.
    this._isClosed = true;
    this.connectAbortController.abort(
      new SandboxClosedError("Sandbox handle is closing"),
    );

    // Drain connected in-flight work; give up after CLEANUP_TIMEOUT_MS, or as
    // soon as a concurrent closeLocal() fires the lifecycle abort, so close()
    // is always bounded.
    await raceWithTimeout(
      Promise.race([
        this.drainInflight(),
        this.rejectOnAbort(this.lifecycleAbortController.signal).catch(
          () => undefined,
        ),
      ]),
      CLEANUP_TIMEOUT_MS,
      () => undefined,
    );

    await this.releaseLocal();

    if (this.claimName) {
      if (!this.deletionPromise) {
        this.deletionPromise = this.deleteClaim();
      }
      await this.deletionPromise;
    }
  }

  private async deleteClaim(): Promise<void> {
    this.logger.info(`Deleting SandboxClaim: ${this.claimName}`);
    try {
      await raceWithTimeout(
        this.customObjectsApi.deleteNamespacedCustomObject({
          group: CLAIM_API_GROUP,
          version: CLAIM_API_VERSION,
          namespace: this.namespace,
          plural: CLAIM_PLURAL_NAME,
          name: this.claimName,
        }),
        CLEANUP_TIMEOUT_MS,
        () => {
          throw new SandboxError(
            `SandboxClaim cleanup timed out after ${CLEANUP_TIMEOUT_MS}ms`,
          );
        },
      );
    } catch (err: unknown) {
      // Allow a later close() call to retry deletion only.
      this.deletionPromise = null;
      if (isK8s404(err)) {
        return;
      }
      this.logger.error(`Error deleting sandbox claim: ${err}`);
      throw new SandboxError(
        `Failed to delete SandboxClaim '${this.claimName}' in namespace '${this.namespace}'.`,
        { cause: err },
      );
    }
  }

  async [Symbol.asyncDispose](): Promise<void> {
    await this.close();
  }

  /**
   * Resolves once no work is in flight. Only work that has passed the shared
   * connect stage (see runOperation()) counts as in-flight — see
   * runOperation()'s "connected in-flight" accounting.
   */
  private drainInflight(): Promise<void> {
    if (this._inflightCount === 0) return Promise.resolve();
    return new Promise<void>((resolve) => {
      this._drainResolvers.push(resolve);
    });
  }

  private releaseLocal(): Promise<void> {
    if (!this.releaseLocalPromise) {
      this.releaseLocalPromise = (async () => {
        this.lifecycleAbortController.abort(
          new SandboxClosedError("Sandbox handle is closed"),
        );

        const gen = this.currentGeneration;
        this.currentGeneration = null;
        const pendingConnect = this.connectingPromise;
        const pendingInvalidation = this.invalidationPromise;

        await Promise.allSettled([
          gen ? this.teardownGeneration(gen) : Promise.resolve(),
          pendingConnect
            ? pendingConnect
                .then((g) => this.teardownGeneration(g))
                .catch(() => {})
            : Promise.resolve(),
          pendingInvalidation ?? Promise.resolve(),
        ]);

        if (this.tracingManager) {
          try {
            this.tracingManager.endLifecycleSpan();
          } catch (err) {
            this.logger.error(`Failed to end tracing span: ${err}`);
          }
        }
      })();
    }
    return this.releaseLocalPromise;
  }

  private async teardownGeneration(gen: ConnectionGeneration): Promise<void> {
    gen.abortController.abort(
      new SandboxClosedError("Sandbox handle is closed"),
    );
    gen.process.abort();
    await gen.transport.close().catch(() => {});
  }

  private rejectOnAbort(signal: AbortSignal): Promise<never> {
    return new Promise((_resolve, reject) => {
      if (signal.aborted) {
        reject(signal.reason);
        return;
      }
      signal.addEventListener("abort", () => reject(signal.reason), {
        once: true,
      });
    });
  }

  private invalidateGeneration(
    gen: ConnectionGeneration,
    reason: unknown,
  ): void {
    if (this.currentGeneration !== gen) return;
    this.currentGeneration = null;
    gen.abortController.abort(reason);
    const promise = this.teardownGeneration(gen).catch(() => {});
    this.invalidationPromise = promise;
    promise.finally(() => {
      if (this.invalidationPromise === promise) this.invalidationPromise = null;
    });
  }

  /**
   * Returns the current connection generation, establishing one if none
   * exists. Concurrent callers share a single in-flight connect (single
   * flight): a caller's own timeout/abort only stops IT from waiting — the
   * shared connect keeps running (bounded only by connectAbortController and
   * its own deadline) so other waiters, or a later call, can still use it.
   */
  private async ensureConnected(
    callerSignal: AbortSignal,
  ): Promise<ConnectionGeneration> {
    if (!this.isActive) {
      throw new SandboxClosedError("Sandbox handle is closed");
    }

    if (this.invalidationPromise) {
      await Promise.race([
        this.invalidationPromise,
        this.rejectOnAbort(callerSignal),
      ]).catch((err) => {
        if (callerSignal.aborted) throw err;
      });
    }

    if (this.currentGeneration) {
      return this.currentGeneration;
    }
    if (!this.isActive) {
      throw new SandboxClosedError("Sandbox handle is closed");
    }

    if (!this.connectingPromise) {
      const epoch = this.connectionEpoch;
      const attempt = this.doConnect()
        .then(async (gen) => {
          // connectAbortController fires synchronously at the start of
          // close()/closeLocal(); releaseLocal() may have already nulled
          // currentGeneration and torn down by the time this resolves. Never
          // resurrect a generation for a handle that is closing.
          if (this.connectAbortController.signal.aborted) {
            await this.teardownGeneration(gen);
            throw new SandboxClosedError("Sandbox handle is closed");
          }
          if (this.connectionEpoch !== epoch) {
            await this.teardownGeneration(gen);
            throw new SandboxConnectionError(
              "Connection was reset while connecting",
              "unavailable",
            );
          }
          this.currentGeneration = gen;
          return gen;
        })
        .finally(() => {
          if (this.connectingPromise === attempt) this.connectingPromise = null;
        });
      attempt.catch(() => {});
      this.connectingPromise = attempt;
    }
    const shared = this.connectingPromise;
    return Promise.race([shared, this.rejectOnAbort(callerSignal)]);
  }

  private async doConnect(): Promise<ConnectionGeneration> {
    const id = ++this.generationCounter;
    // Mirrors the Go/Python SDKs' discovery latency metric: one sample per
    // connect attempt, covering the transport open and the health wait. An
    // attempt cancelled by close() stops at an arbitrary point and records
    // no sample, matching the Go SDK.
    const start = performance.now();
    // null means the attempt was cancelled and records no sample at all.
    let status: "success" | "failure" | null = "success";
    const deadlineMs = this.sandboxdOptions.portForwardReadyTimeoutMs;
    const deadlineController = new AbortController();
    const timer = setTimeout(() => {
      deadlineController.abort(
        new SandboxTimeoutError(
          `sandboxd connection did not become ready within ${deadlineMs}ms`,
        ),
      );
    }, deadlineMs);
    const signal = AbortSignal.any([
      this.connectAbortController.signal,
      deadlineController.signal,
    ]);

    let transport: SandboxdTransport | undefined;
    try {
      transport = await this.connectionStrategy.open(signal);
      this.logger.debug(
        `sandboxd transport opened (connectivity: ${this.connectionStrategy.connectivity})`,
      );

      // In router mode Authorization is the router's own credential; the
      // sandboxd token rides X-Sandboxd-Token instead (see routerRouting()).
      const isRouter =
        this.sandboxdOptions.connectivity === "router-port-forward";
      const token = isRouter
        ? this.sandboxdOptions.routerAuthToken
        : this.sandboxdOptions.authToken;
      const authorization = token === undefined ? undefined : `Bearer ${token}`;
      const routing = this.routerRouting();

      const rest = new SandboxdRestClient({
        baseUrl: transport.restBaseUrl,
        maxDownloadSize: this.sandboxdOptions.maxDownloadSize,
        maxUploadSize: this.sandboxdOptions.maxUploadSize,
        maxMetadataResponseSize: this.sandboxdOptions.maxMetadataResponseSize,
        authorization,
        routingHeaders: routing?.restHeaders,
      });
      await this.waitForHealthy(rest, transport, signal);

      const process = new ProcessClient({
        grpcBaseUrl: transport.grpcBaseUrl,
        maxCommandOutputSize: this.sandboxdOptions.maxCommandOutputSize,
        authorization,
        routingMetadata: routing?.grpcMetadata,
      });

      return {
        id,
        transport,
        rest,
        process,
        abortController: new AbortController(),
      };
    } catch (err) {
      // A close() during the attempt cancels it; whatever error the aborted
      // transport surfaces, the attempt records no sample.
      status =
        isCancellation(err) || this.connectAbortController.signal.aborted
          ? null
          : "failure";
      await transport?.close().catch(() => {});
      throw err;
    } finally {
      clearTimeout(timer);
      if (status !== null) {
        recordLatency(this.metrics.discoveryLatency, start, status, {
          mode: discoveryMode(this.connectionStrategy.connectivity),
        });
      }
    }
  }

  /**
   * Lowercase routing headers/metadata the router consumes; REST and gRPC
   * share one map and differ only in x-sandbox-port.
   */
  private routerRouting():
    | {
        restHeaders: Record<string, string>;
        grpcMetadata: Record<string, string>;
      }
    | undefined {
    if (this.sandboxdOptions.connectivity !== "router-port-forward") {
      return undefined;
    }
    const common: Record<string, string> = {
      "x-sandbox-id": this.sandboxName,
      "x-sandbox-namespace": this.namespace,
    };
    // A captured pod IP overrides the router's cache and DNS.
    if (
      this.podIP !== "" &&
      this.serviceFQDN === "" &&
      !this.sandboxdOptions.disablePodIPRouting
    ) {
      common["x-sandbox-pod-ip"] = this.podIP;
    }
    // The router strips Authorization but forwards X-Sandboxd-Token, which
    // sandboxd reads as its bearer token (#2164). Send the bare token there.
    if (this.sandboxdOptions.authToken !== undefined) {
      common["x-sandboxd-token"] = this.sandboxdOptions.authToken;
    }
    return {
      restHeaders: {
        ...common,
        "x-sandbox-port": String(this.sandboxdOptions.restPort),
      },
      grpcMetadata: {
        ...common,
        "x-sandbox-port": String(this.sandboxdOptions.grpcPort),
      },
    };
  }

  private async waitForHealthy(
    rest: SandboxdRestClient,
    transport: SandboxdTransport,
    signal: AbortSignal,
  ): Promise<void> {
    while (true) {
      if (signal.aborted) throw signal.reason;
      try {
        await rest.health(signal);
        return;
      } catch (err) {
        const retryable =
          (err instanceof SandboxdApiError && err.status === 503) ||
          err instanceof SandboxConnectionError;
        if (!retryable) throw err;
        const terminal = transport.terminalError();
        if (terminal) throw terminal;
        await this.sleep(200, signal);
      }
    }
  }

  private sleep(ms: number, signal: AbortSignal): Promise<void> {
    return new Promise((resolve, reject) => {
      if (signal.aborted) {
        reject(signal.reason);
        return;
      }
      const onAbort = () => {
        clearTimeout(timer);
        reject(signal.reason);
      };
      const timer = setTimeout(() => {
        signal.removeEventListener("abort", onAbort);
        resolve();
      }, ms);
      signal.addEventListener("abort", onAbort, { once: true });
    });
  }

  /**
   * Runs one operation's full lifecycle: deadline setup, shared-connect wait,
   * connected in-flight accounting, and failure classification. Only work
   * inside `fn` (after the connect wait) counts toward drainInflight()/close().
   */
  private async runOperation<T>(
    timeoutMs: number,
    userSignal: AbortSignal | undefined,
    fn: (gen: ConnectionGeneration, signal: AbortSignal) => Promise<T>,
    pinned?: ConnectionGeneration,
  ): Promise<T> {
    if (!this.isActive) {
      throw new SandboxClosedError("Sandbox handle is closed");
    }
    if (userSignal?.aborted) {
      throw userSignal.reason;
    }

    const timeoutController = new AbortController();
    const timer = setTimeout(() => {
      timeoutController.abort(
        new SandboxTimeoutError(`operation timed out after ${timeoutMs}ms`),
      );
    }, timeoutMs);

    const signals: AbortSignal[] = [
      timeoutController.signal,
      this.lifecycleAbortController.signal,
    ];
    if (userSignal) signals.push(userSignal);
    const totalSignal = AbortSignal.any(signals);

    try {
      // A pinned operation belongs to one specific connection generation
      // (e.g. a process id is only meaningful on the connection that started
      // it) and must never reconnect and land on a different one.
      const gen = pinned ?? (await this.ensureConnected(totalSignal));
      // No await between here and the in-flight increment: close()'s drain
      // must not observe a gap where this operation is neither "waiting to
      // connect" nor "counted in-flight".
      if (!this.isActive) {
        throw new SandboxClosedError("Sandbox handle is closed");
      }
      if (this.currentGeneration !== gen) {
        throw pinned
          ? new SandboxConnectionError(
              "sandboxd connection for this process is no longer current",
              "protocol",
            )
          : new SandboxClosedError("Sandbox handle is closed");
      }
      this._inflightCount++;
      try {
        const requestSignal = AbortSignal.any([
          totalSignal,
          gen.abortController.signal,
        ]);
        try {
          return await fn(gen, requestSignal);
        } catch (err) {
          throw this.classifyOperationFailure(
            err,
            gen,
            timeoutController,
            userSignal,
          );
        }
      } finally {
        this._inflightCount--;
        if (this._inflightCount === 0) {
          const resolvers = this._drainResolvers;
          this._drainResolvers = [];
          for (const resolve of resolvers) resolve();
        }
      }
    } finally {
      clearTimeout(timer);
    }
  }

  /**
   * Classifies by the composite signal's own first reason before ever
   * inspecting the raw error shape, so an ambiguous "aborted" error from the
   * transport is never mistaken for a connection failure once the real cause
   * is our own timeout/close/user-cancel. Only once none of those apply does
   * an actual SandboxConnectionError invalidate the generation.
   */
  private classifyOperationFailure(
    err: unknown,
    gen: ConnectionGeneration,
    timeoutController: AbortController | undefined,
    userSignal: AbortSignal | undefined,
    processHandleSignal?: AbortSignal,
  ): unknown {
    if (timeoutController?.signal.aborted) {
      return timeoutController.signal.reason;
    }
    if (this.lifecycleAbortController.signal.aborted) {
      return new SandboxClosedError("Sandbox handle is closed");
    }
    if (userSignal?.aborted) {
      return userSignal.reason;
    }
    // Closing one process handle only ends that process's stream. Keep it
    // out of generation invalidation, or it would fail every other
    // operation sharing the connection.
    if (processHandleSignal?.aborted) {
      return new SandboxClosedError("Process handle is closed");
    }
    if (gen.abortController.signal.aborted) {
      return new SandboxConnectionError(
        "sandboxd connection was invalidated by a concurrent failure",
        "protocol",
        { cause: err },
      );
    }
    // A writeStream() source failure is never a sandboxd connection problem
    // — keep it out of generation invalidation even if its wrapped value
    // happens to be a SandboxConnectionError, and let it pass through
    // untouched for writeStreamImpl() to unwrap.
    if (err instanceof SourceFailure) {
      return err;
    }
    // A protocol violation on one Start stream ends only that stream.
    if (err instanceof StreamLocalFailure) {
      return err.error;
    }
    if (err instanceof SandboxConnectionError) {
      this.invalidateGeneration(gen, err);
    }
    return err;
  }

  /**
   * Wraps runOperation() in a tracing span: only a fixed `sandbox.error.code`
   * and safe status message are recorded on failure — never the raw
   * exception, a path, or a command string.
   */
  private async operate<T>(
    spanSuffix: string,
    timeoutMs: number,
    userSignal: AbortSignal | undefined,
    setAttrs: (span: Span) => void,
    onSuccess: ((span: Span, result: T) => void) | undefined,
    fn: (gen: ConnectionGeneration, signal: AbortSignal) => Promise<T>,
  ): Promise<T> {
    return withSpan(
      this.tracingManager?.tracer ?? null,
      this.traceServiceName,
      spanSuffix,
      async (span) => {
        setAttrs(span);
        const result = await this.runOperation(timeoutMs, userSignal, fn);
        onSuccess?.(span, result);
        return result;
      },
      this.tracingManager?.parentContext,
      (span, err) => {
        const { code, message } = classifyForTelemetry(err, userSignal);
        if (span.isRecording()) {
          span.setAttribute("sandbox.error.code", code);
        }
        span.setStatus({ code: spanErrorStatusCode(), message });
      },
    );
  }

  private async runCommandImpl(
    command: string,
    args: readonly string[],
    opts?: RunOptions,
  ): Promise<ExecutionResult> {
    const spec = validateProcessSpec(command, args, opts);
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    const startedAt = Date.now();
    return this.operate<ExecutionResult>(
      "command.run",
      timeoutMs,
      opts?.signal,
      (span) => {
        if (span.isRecording()) {
          span.setAttribute(
            "sandbox.command.executable",
            executableName(command),
          );
        }
      },
      (span, result) => {
        if (span.isRecording()) {
          span.setAttribute("sandbox.exit_code", result.exitCode);
        }
      },
      (gen, signal) => {
        // `fn` runs only after the shared connect has resolved, so the
        // remaining budget (not the original total) is what the gRPC
        // deadline should reflect — the connect wait may have consumed a
        // large fraction of it on a cold connection.
        const remainingMs = Math.max(1, timeoutMs - (Date.now() - startedAt));
        return gen.process.run(spec, remainingMs, signal);
      },
    );
  }

  private async healthImpl(opts?: RuntimeCallOptions): Promise<SandboxHealth> {
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    return this.operate<SandboxHealth>(
      "runtime.health",
      timeoutMs,
      opts?.signal,
      () => {},
      undefined,
      (gen, signal) => gen.rest.health(signal),
    );
  }

  private async metadataImpl(
    opts?: RuntimeCallOptions,
  ): Promise<SandboxMetadata> {
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    return this.operate<SandboxMetadata>(
      "runtime.metadata",
      timeoutMs,
      opts?.signal,
      () => {},
      (span, result) => {
        // Only the count: names and values are server-controlled data and
        // stay out of telemetry.
        if (span.isRecording())
          span.setAttribute(
            "sandbox.metadata.env_count",
            Object.keys(result.env).length,
          );
      },
      (gen, signal) => gen.rest.metadata(signal),
    );
  }

  /**
   * Starts a process and returns its handle once sandboxd reports it
   * running. Only that startup phase is an in-flight operation with a
   * deadline (runOperation()); after that the process's lifetime is bound to
   * the stream, so it is not counted in-flight — a long-lived process must
   * not hold up close() — and close()/closeLocal() end it through the
   * lifecycle abort and generation teardown instead.
   */
  private async startCommandImpl(
    command: string,
    args: readonly string[],
    opts?: StartOptions,
  ): Promise<ProcessHandle> {
    const spec = validateProcessSpec(command, args, opts);
    const pty =
      opts?.pty === undefined ? undefined : validatePtySize(opts.pty, "pty");
    for (const name of ["onStdout", "onStderr"] as const) {
      if (opts?.[name] !== undefined && typeof opts[name] !== "function") {
        throw invalidArgumentError(`${name} must be a function`);
      }
    }
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    const userSignal = opts?.signal;
    return this.operate<ProcessHandle>(
      "command.start",
      timeoutMs,
      userSignal,
      (span) => {
        if (span.isRecording()) {
          span.setAttribute(
            "sandbox.command.executable",
            executableName(command),
          );
          span.setAttribute("sandbox.command.pty", pty !== undefined);
        }
      },
      undefined,
      async (gen, startupSignal) => {
        const handleAbort = new AbortController();
        // `startupSignal` includes the startup deadline, whose timer
        // runOperation() clears as soon as this returns, so from then on
        // only the caller's signal, close, and a connection failure can
        // end the stream.
        const streamSignal = AbortSignal.any([
          startupSignal,
          handleAbort.signal,
        ]);
        const started = await gen.process.start(spec, pty, streamSignal);
        const classify = (err: unknown): unknown =>
          this.classifyOperationFailure(
            err,
            gen,
            undefined,
            userSignal,
            handleAbort.signal,
          );
        const session: ProcessSession = {
          pid: started.pid,
          pty: pty !== undefined,
          next: async () => {
            try {
              return await started.events.next();
            } catch (err) {
              throw classify(err);
            }
          },
          writeStdin: (data, callOpts) =>
            this.processCall(gen, callOpts, (ms, signal) =>
              gen.process.writeStdin(started.pid, data, ms, signal),
            ),
          signal: (sig, callOpts) =>
            this.processCall(gen, callOpts, (ms, signal) =>
              gen.process.sendSignal(started.pid, sig, ms, signal),
            ),
          resize: (size, callOpts) =>
            this.processCall(gen, callOpts, (ms, signal) =>
              gen.process.resizeTty(started.pid, size, ms, signal),
            ),
          cancel: () =>
            handleAbort.abort(
              new SandboxClosedError("Process handle is closed"),
            ),
          onAbort: (cb) => {
            const fire = (): void => cb(classify(streamSignal.reason));
            if (streamSignal.aborted) {
              fire();
              return () => {};
            }
            streamSignal.addEventListener("abort", fire, { once: true });
            return () => streamSignal.removeEventListener("abort", fire);
          },
        };
        return new ProcessHandle(session, {
          onStdout: opts?.onStdout,
          onStderr: opts?.onStderr,
        });
      },
    );
  }

  /** One unary RPC against the process's own connection generation. */
  private processCall(
    gen: ConnectionGeneration,
    opts: ProcessCallOptions | undefined,
    fn: (timeoutMs: number, signal: AbortSignal) => Promise<void>,
  ): Promise<void> {
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    return this.runOperation(
      timeoutMs,
      opts?.signal,
      (_gen, signal) => fn(timeoutMs, signal),
      gen,
    );
  }

  /**
   * Returns the iterator behind sandbox.watcher.watch(). Arguments are
   * validated here, and the stream opens on the first `next()`. Only that
   * opening is an in-flight operation with a deadline (runOperation()). Like
   * a started process, a running watch is not counted in-flight, so it never
   * holds up close(). The lifecycle abort and generation teardown end it.
   *
   * The tracing span stays open until the watch ends, as in
   * readStreamImpl(). sandboxd reports a watch it cannot start on the first
   * read, after the stream is open, so a span that ended at the opening
   * would never record that failure.
   */
  private watchImpl(
    path: string,
    opts?: WatchOptions,
  ): AsyncIterableIterator<FileEvent> {
    resolveSandboxPath(path, "watch");
    const recursive = opts?.recursive ?? false;
    if (typeof recursive !== "boolean") {
      throw invalidArgumentError("recursive must be a boolean");
    }
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    const userSignal = opts?.signal;

    type OpenWatch = { next(): Promise<IteratorResult<FileEvent, undefined>> };
    const watchAbort = new AbortController();
    const done = { done: true, value: undefined } as const;
    let opening: Promise<OpenWatch> | undefined;
    let ended = false;

    // Settles when the watch ends, which is what ends the span.
    let finish!: () => void;
    let fail!: (err: unknown) => void;
    const finished = new Promise<void>((resolve, reject) => {
      finish = resolve;
      fail = reject;
    });
    // The caller already receives a failure from next(). The span is the
    // only other reader, and it is absent when the opening itself failed.
    finished.catch(() => {});

    // Lets return() end a read that still waits for the shared connection,
    // without cancelling that connection for other callers.
    const openingSignal = userSignal
      ? AbortSignal.any([userSignal, watchAbort.signal])
      : watchAbort.signal;

    const openStream = (): Promise<OpenWatch> =>
      this.runOperation<OpenWatch>(
        timeoutMs,
        openingSignal,
        async (gen, openSignal) => {
          // As in startCommandImpl(), the deadline inside `openSignal` stops
          // applying once this returns.
          const streamSignal = AbortSignal.any([openSignal, watchAbort.signal]);
          const events = await gen.process.watchDir(
            path,
            recursive,
            streamSignal,
          );
          // The caller's signal or closeLocal() can stop the stream while no
          // read is pending. The span must end then, not at a later read
          // that may never come.
          streamSignal.addEventListener(
            "abort",
            () => {
              if (ended) return;
              fail(
                this.classifyOperationFailure(
                  streamSignal.reason,
                  gen,
                  undefined,
                  userSignal,
                ),
              );
            },
            { once: true },
          );
          return {
            next: async () => {
              try {
                return await events.next();
              } catch (err) {
                throw this.classifyOperationFailure(
                  err,
                  gen,
                  undefined,
                  userSignal,
                );
              }
            },
          };
        },
      );

    const open = (): Promise<OpenWatch> => {
      let opened!: (watch: OpenWatch) => void;
      let openFailed!: (err: unknown) => void;
      const ready = new Promise<OpenWatch>((resolve, reject) => {
        opened = resolve;
        openFailed = reject;
      });
      const tracingPromise = withSpan(
        this.tracingManager?.tracer ?? null,
        this.traceServiceName,
        "watcher.watch",
        async (span) => {
          if (span.isRecording()) {
            span.setAttribute("sandbox.recursive", recursive);
          }
          let watch: OpenWatch;
          try {
            watch = await openStream();
          } catch (err) {
            openFailed(err);
            // return() interrupted the opening, which is not a failure.
            if (ended) return;
            throw err;
          }
          opened(watch);
          await finished;
        },
        this.tracingManager?.parentContext,
        (span, err) => {
          const { code, message } = classifyForTelemetry(err, userSignal);
          if (span.isRecording()) {
            span.setAttribute("sandbox.error.code", code);
          }
          span.setStatus({ code: spanErrorStatusCode(), message });
        },
      );
      // The caller receives every failure through `ready` or next(). This
      // promise exists only to keep the span open.
      tracingPromise.catch(() => {});
      return ready;
    };

    const iterator: AsyncIterableIterator<FileEvent> = {
      [Symbol.asyncIterator]: () => iterator,
      next: async () => {
        if (ended) return done;
        try {
          opening ??= open();
          const step = await (await opening).next();
          if (step.done) {
            ended = true;
            // Detaches the stream's signal from the caller's signal and the
            // Sandbox handle's, which both outlive this watch.
            watchAbort.abort();
            finish();
          }
          return step;
        } catch (err) {
          // return() interrupted this read, so it ends like the iteration.
          if (ended) return done;
          ended = true;
          watchAbort.abort();
          fail(err);
          throw err;
        }
      },
      // Called when a `for await` loop is left. Aborting the stream is what
      // makes sandboxd release the watch.
      return: async () => {
        ended = true;
        watchAbort.abort();
        finish();
        return done;
      },
    };
    return iterator;
  }

  private async readFileImpl(
    path: string,
    opts?: FileCallOptions,
  ): Promise<Uint8Array> {
    resolveSandboxPath(path, "read");
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    return this.operate<Uint8Array>(
      "files.read",
      timeoutMs,
      opts?.signal,
      (span) => {
        if (span.isRecording())
          span.setAttribute("sandbox.file.operation", "read");
      },
      (span, result) => {
        if (span.isRecording())
          span.setAttribute("sandbox.file.size", result.byteLength);
      },
      (gen, signal) => gen.rest.read(path, signal),
    );
  }

  private async writeFileImpl(
    path: string,
    content: string | Uint8Array,
    opts?: WriteOptions,
  ): Promise<void> {
    resolveSandboxPath(path, "write");
    validateWriteOptions(opts ?? {});
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    const bytes =
      typeof content === "string" ? new TextEncoder().encode(content) : content;
    if (bytes.byteLength > this.sandboxdOptions.maxUploadSize) {
      throw new SandboxError(
        `content of ${bytes.byteLength} bytes exceeds the configured upload limit of ${this.sandboxdOptions.maxUploadSize} bytes`,
        { telemetryCode: "invalid_argument" },
      );
    }
    return this.operate<void>(
      "files.write",
      timeoutMs,
      opts?.signal,
      (span) => {
        if (span.isRecording()) {
          span.setAttribute("sandbox.file.operation", "write");
          span.setAttribute("sandbox.file.size", bytes.byteLength);
        }
      },
      undefined,
      (gen, signal) => gen.rest.write(path, bytes, opts ?? {}, signal),
    );
  }

  /**
   * Drives one readStream() call: unlike runOperation()/operate(), the
   * public promise (readStreamImpl's return value) resolves once headers are
   * validated — well before the operation itself is done. This method keeps
   * the operation (in-flight accounting, timeout, generation classification,
   * tracing span) alive until the returned stream reaches a terminal state,
   * by calling `onReady`/`onReadyFailed` as soon as that's known and
   * resolving/rejecting its own returned promise only once the stream
   * finishes — see readStreamImpl()'s use of withSpan() for how the two are
   * stitched together.
   */
  private async runReadStreamOperation(
    timeoutMs: number,
    userSignal: AbortSignal | undefined,
    path: string,
    onReady: (stream: ReadableStream<Uint8Array>) => void,
    onReadyFailed: (err: unknown) => void,
  ): Promise<
    { outcome: "completed"; totalBytes: number } | { outcome: "cancelled" }
  > {
    if (!this.isActive) {
      const err = new SandboxClosedError("Sandbox handle is closed");
      onReadyFailed(err);
      throw err;
    }
    if (userSignal?.aborted) {
      onReadyFailed(userSignal.reason);
      throw userSignal.reason;
    }

    const timeoutController = new AbortController();
    const timer = setTimeout(() => {
      timeoutController.abort(
        new SandboxTimeoutError(`operation timed out after ${timeoutMs}ms`),
      );
    }, timeoutMs);
    const signals: AbortSignal[] = [
      timeoutController.signal,
      this.lifecycleAbortController.signal,
    ];
    if (userSignal) signals.push(userSignal);
    const totalSignal = AbortSignal.any(signals);

    let gen: ConnectionGeneration;
    try {
      gen = await this.ensureConnected(totalSignal);
    } catch (err) {
      clearTimeout(timer);
      onReadyFailed(err);
      throw err;
    }
    // Mirrors runOperation()'s re-check: no await between here and the
    // in-flight increment below.
    if (!this.isActive || this.currentGeneration !== gen) {
      clearTimeout(timer);
      const err = new SandboxClosedError("Sandbox handle is closed");
      onReadyFailed(err);
      throw err;
    }

    this._inflightCount++;
    const requestSignal = AbortSignal.any([
      totalSignal,
      gen.abortController.signal,
    ]);
    const classify = (err: unknown): unknown =>
      this.classifyOperationFailure(err, gen, timeoutController, userSignal);

    let finished = false;
    const finishDrain = (): void => {
      if (finished) return;
      finished = true;
      this._inflightCount--;
      if (this._inflightCount === 0) {
        const resolvers = this._drainResolvers;
        this._drainResolvers = [];
        for (const resolve of resolvers) resolve();
      }
      clearTimeout(timer);
    };

    let restStream: ReadableStream<Uint8Array>;
    try {
      restStream = await gen.rest.readStream(path, requestSignal);
    } catch (err) {
      const classified = classify(err);
      finishDrain();
      onReadyFailed(classified);
      throw classified;
    }

    // The REST-layer stream (wrapDownloadStream() in rest.ts) already errors
    // itself the instant `requestSignal` aborts — via its own listener, and
    // via `reader.closed` rejecting even while its single-slot queue is full
    // and no read() is pending — so re-reading from it here via
    // `restReader.read()`/`restReader.closed` is enough to observe every
    // termination without this method needing its own abort listener.
    return new Promise<
      { outcome: "completed"; totalBytes: number } | { outcome: "cancelled" }
    >((resolveCompletion, rejectCompletion) => {
      let terminal = false;
      const restReader = restStream.getReader();
      let totalBytes = 0;

      const terminate = (
        result:
          | { outcome: "completed"; totalBytes: number }
          | { outcome: "cancelled" }
          | { outcome: "failed"; error: unknown },
      ): void => {
        if (terminal) return;
        terminal = true;
        finishDrain();
        if (result.outcome === "failed") {
          rejectCompletion(result.error);
        } else {
          resolveCompletion(result);
        }
      };

      const publicStream = new ReadableStream<Uint8Array>(
        {
          start: (controller) => {
            restReader.closed.catch((err: unknown) => {
              if (terminal) return;
              const classified = classify(err);
              terminate({ outcome: "failed", error: classified });
              controller.error(classified);
            });
          },
          pull: async (controller) => {
            if (terminal) return;
            let result: ReadableStreamReadResult<Uint8Array>;
            try {
              result = await restReader.read();
            } catch (err) {
              if (terminal) return;
              const classified = classify(err);
              terminate({ outcome: "failed", error: classified });
              controller.error(classified);
              return;
            }
            if (terminal) return;
            if (result.done) {
              const finalBytes = totalBytes;
              terminate({ outcome: "completed", totalBytes: finalBytes });
              controller.close();
              return;
            }
            totalBytes += result.value.byteLength;
            controller.enqueue(result.value);
          },
          cancel: (reason) => {
            // A consumer-initiated cancel is a normal termination, never an
            // error — see the state-machine invariant in wrapDownloadStream().
            terminate({ outcome: "cancelled" });
            restReader.cancel(reason).catch(() => {});
          },
        },
        { highWaterMark: 1 },
      );

      onReady(publicStream);
    });
  }

  private async readStreamImpl(
    path: string,
    opts?: FileCallOptions,
  ): Promise<ReadableStream<Uint8Array>> {
    resolveSandboxPath(path, "read");
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    const userSignal = opts?.signal;

    let readyResolve!: (stream: ReadableStream<Uint8Array>) => void;
    let readyReject!: (err: unknown) => void;
    const ready = new Promise<ReadableStream<Uint8Array>>((resolve, reject) => {
      readyResolve = resolve;
      readyReject = reject;
    });

    const tracingPromise = withSpan(
      this.tracingManager?.tracer ?? null,
      this.traceServiceName,
      "files.read_stream",
      async (span) => {
        if (span.isRecording()) {
          span.setAttribute("sandbox.file.operation", "read_stream");
        }
        const result = await this.runReadStreamOperation(
          timeoutMs,
          userSignal,
          path,
          readyResolve,
          readyReject,
        );
        if (result.outcome === "completed" && span.isRecording()) {
          span.setAttribute("sandbox.file.size", result.totalBytes);
        }
      },
      this.tracingManager?.parentContext,
      (span, err) => {
        const { code, message } = classifyForTelemetry(err, userSignal);
        if (span.isRecording()) {
          span.setAttribute("sandbox.error.code", code);
        }
        span.setStatus({ code: spanErrorStatusCode(), message });
      },
    );
    // Failures already reach the caller via `ready` (pre-header failures) or
    // the returned stream's error (post-ready failures) — this promise's
    // rejection is purely for span lifetime/telemetry and must not also
    // surface as an unhandled rejection.
    tracingPromise.catch(() => {});

    return ready;
  }

  private async writeStreamImpl(
    path: string,
    content: ReadableStream<Uint8Array>,
    opts?: WriteOptions,
  ): Promise<void> {
    resolveSandboxPath(path, "write");
    validateWriteOptions(opts ?? {});
    return this.streamUpload(
      "write_stream",
      "writeStream content",
      content,
      opts,
      (gen, signal) => gen.rest.writeStream(path, content, opts ?? {}, signal),
    );
  }

  private async extractImpl(
    path: string,
    archive: ReadableStream<Uint8Array>,
    opts?: FileCallOptions,
  ): Promise<void> {
    resolveSandboxPath(path, "extract");
    return this.streamUpload(
      "extract",
      "extract archive",
      archive,
      opts,
      (gen, signal) => gen.rest.extract(path, archive, signal),
    );
  }

  /**
   * Runs a streaming upload. A failure of the caller's source stream is
   * never a sandboxd connection problem, so it is unwrapped for the caller.
   * `operation` names the span, `what` names the stream in error messages.
   */
  private async streamUpload(
    operation: string,
    what: string,
    content: ReadableStream<Uint8Array>,
    opts: RuntimeCallOptions | undefined,
    send: (gen: ConnectionGeneration, signal: AbortSignal) => Promise<number>,
  ): Promise<void> {
    if (content.locked) {
      throw new SandboxError(`${what} is already locked by another reader`, {
        telemetryCode: "invalid_argument",
      });
    }
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    try {
      await this.operate<number>(
        `files.${operation}`,
        timeoutMs,
        opts?.signal,
        (span) => {
          if (span.isRecording()) {
            span.setAttribute("sandbox.file.operation", operation);
          }
        },
        (span, bytesSent) => {
          if (span.isRecording()) {
            span.setAttribute("sandbox.file.size", bytesSent);
          }
        },
        send,
      );
    } catch (err) {
      if (err instanceof SourceFailure) {
        throw err.value;
      }
      throw err;
    }
  }

  private async statImpl(
    path: string,
    opts?: FileCallOptions,
  ): Promise<FileEntry> {
    resolveSandboxPath(path, "stat");
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    return this.operate<FileEntry>(
      "files.stat",
      timeoutMs,
      opts?.signal,
      (span) => {
        if (span.isRecording())
          span.setAttribute("sandbox.file.operation", "stat");
      },
      (span, result) => {
        if (span.isRecording())
          span.setAttribute("sandbox.file.size", result.size);
      },
      (gen, signal) => gen.rest.stat(path, signal),
    );
  }

  private async existsImpl(
    path: string,
    opts?: FileCallOptions,
  ): Promise<boolean> {
    resolveSandboxPath(path, "exists");
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    return this.operate<boolean>(
      "files.exists",
      timeoutMs,
      opts?.signal,
      (span) => {
        if (span.isRecording())
          span.setAttribute("sandbox.file.operation", "exists");
      },
      (span, result) => {
        if (span.isRecording())
          span.setAttribute("sandbox.file.exists", result);
      },
      (gen, signal) => gen.rest.exists(path, signal),
    );
  }

  private async listImpl(
    path: string,
    opts?: ListOptions,
  ): Promise<DirectoryListing> {
    resolveSandboxPath(path, "list");
    const recursive = opts?.recursive;
    if (recursive !== undefined && typeof recursive !== "boolean") {
      throw invalidArgumentError("recursive must be a boolean");
    }
    const maxDepth = validateBoundedInt(
      "maxDepth",
      opts?.maxDepth,
      Number.MAX_SAFE_INTEGER,
    );
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    return this.operate<DirectoryListing>(
      "files.list",
      timeoutMs,
      opts?.signal,
      (span) => {
        if (span.isRecording())
          span.setAttribute("sandbox.file.operation", "list");
      },
      (span, result) => {
        if (span.isRecording())
          span.setAttribute("sandbox.file.count", result.entries.length);
      },
      (gen, signal) => gen.rest.list(path, { recursive, maxDepth }, signal),
    );
  }

  private async deleteFileImpl(
    path: string,
    opts?: DeleteOptions,
  ): Promise<void> {
    resolveSandboxPath(path, "delete");
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    return this.operate<void>(
      "files.delete",
      timeoutMs,
      opts?.signal,
      (span) => {
        if (span.isRecording())
          span.setAttribute("sandbox.file.operation", "delete");
      },
      undefined,
      (gen, signal) =>
        gen.rest.delete(path, { recursive: opts?.recursive }, signal),
    );
  }

  private async mkdirImpl(path: string, opts?: MkdirOptions): Promise<void> {
    resolveSandboxPath(path, "mkdir");
    validateMode(opts?.mode);
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    return this.operate<void>(
      "files.mkdir",
      timeoutMs,
      opts?.signal,
      (span) => {
        if (span.isRecording())
          span.setAttribute("sandbox.file.operation", "mkdir");
      },
      undefined,
      (gen, signal) =>
        gen.rest.mkdir(
          path,
          { parents: opts?.parents, mode: opts?.mode },
          signal,
        ),
    );
  }

  private async transferImpl(
    action: "move" | "copy",
    source: string,
    destination: string,
    opts?: MoveCopyOptions,
  ): Promise<void> {
    resolveSandboxPath(source, action);
    resolveSandboxPath(destination, action);
    const timeoutMs = validateTimeoutMs("timeoutMs", opts?.timeoutMs);
    return this.operate<void>(
      `files.${action}`,
      timeoutMs,
      opts?.signal,
      (span) => {
        if (span.isRecording())
          span.setAttribute("sandbox.file.operation", action);
      },
      undefined,
      (gen, signal) =>
        gen.rest[action](
          source,
          destination,
          { overwrite: opts?.overwrite },
          signal,
        ),
    );
  }
}
