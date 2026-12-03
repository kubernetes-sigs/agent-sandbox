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

import * as crypto from "node:crypto";
import * as k8s from "@kubernetes/client-node";
import { resolveInClusterHost, selectPodIP } from "./connection.js";
import {
  CLAIM_API_GROUP,
  CLAIM_API_VERSION,
  CLAIM_PLURAL_NAME,
  CLEANUP_TIMEOUT_MS,
  POD_NAME_ANNOTATION,
  SANDBOX_API_GROUP,
  SANDBOX_API_VERSION,
  SANDBOX_PLURAL_NAME,
  TERMINAL_CLAIM_READY_REASONS,
} from "./constants.js";
import {
  isK8s404,
  isK8s409,
  SandboxClaimFailedError,
  SandboxError,
  SandboxMetadataError,
  SandboxNotFoundError,
  SandboxTemplateNotFoundError,
  SandboxTimeoutError,
  SandboxWarmPoolNotFoundError,
} from "./exceptions.js";
import { resolveLogger } from "./logger.js";
import { MetricsManager } from "./metrics.js";
import type { ResolvedSandboxdOptions, SandboxInit } from "./sandbox.js";
import {
  findReadyCondition,
  normalizeSandboxdOptions,
  raceWithTimeout,
  readConditions,
  Sandbox,
  sandboxClaimOwnerUid,
} from "./sandbox.js";
import type { Tracer } from "./trace-manager.js";
import {
  getCurrentSpan,
  initializeTracer,
  TracerManager,
  withSpan,
} from "./trace-manager.js";
import type {
  CreateSandboxOptions,
  GetSandboxByNameOptions,
  GetSandboxOptions,
  Logger,
  PodMetadata,
  SandboxClientOptions,
  ShutdownPolicy,
  VolumeClaimTemplate,
} from "./types.js";

// Kubernetes label validation constraints
// https://kubernetes.io/docs/concepts/overview/working-with-objects/labels/#syntax-and-character-set
const LABEL_NAME_RE = /^[A-Za-z0-9][-A-Za-z0-9_.]*[A-Za-z0-9]$|^[A-Za-z0-9]$/;
const LABEL_PREFIX_RE = /^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$/;
const LABEL_NAME_MAX_LENGTH = 63;
const LABEL_PREFIX_MAX_LENGTH = 253;

// Kubernetes accepts these names for a container env var (same rule as the Python SDK).
const ENV_VAR_NAME_RE = /^[-._a-zA-Z][-._a-zA-Z0-9]*$/;

function validateLabelName(name: string, context: string): void {
  if (name.length > LABEL_NAME_MAX_LENGTH) {
    throw new SandboxError(
      `Label ${context} '${name}' exceeds max length of ${LABEL_NAME_MAX_LENGTH} characters.`,
    );
  }
  if (!LABEL_NAME_RE.test(name)) {
    throw new SandboxError(
      `Label ${context} '${name}' contains invalid characters. ` +
        `Must start and end with alphanumeric, and contain only [-A-Za-z0-9_.].`,
    );
  }
}

function validateLabels(labels: Record<string, string>): void {
  for (const [key, value] of Object.entries(labels)) {
    if (!key) {
      throw new SandboxError("Label key cannot be empty.");
    }

    if (key.includes("/")) {
      const slashIdx = key.indexOf("/");
      const prefix = key.slice(0, slashIdx);
      const name = key.slice(slashIdx + 1);

      if (!prefix || prefix.length > LABEL_PREFIX_MAX_LENGTH) {
        throw new SandboxError(
          `Label key prefix '${prefix}' is invalid or exceeds ${LABEL_PREFIX_MAX_LENGTH} characters.`,
        );
      }
      if (!LABEL_PREFIX_RE.test(prefix)) {
        throw new SandboxError(
          `Label key prefix '${prefix}' must be a valid DNS subdomain.`,
        );
      }
      if (prefix.includes("..")) {
        throw new SandboxError(
          `Label key prefix '${prefix}' must be a valid DNS subdomain.`,
        );
      }
      if (prefix.split(".").some((seg) => seg.length > 63)) {
        throw new SandboxError(
          `Label key prefix '${prefix}' has a DNS label segment exceeding 63 characters.`,
        );
      }
      if (!name) {
        throw new SandboxError(
          `Label key '${key}' has an empty name after prefix.`,
        );
      }
      validateLabelName(name, `key name in '${key}'`);
    } else {
      validateLabelName(key, `key '${key}'`);
    }

    // Values can be empty; non-empty values must follow the same name constraints
    if (value) {
      validateLabelName(value, `value '${value}' for key '${key}'`);
    }
  }
}

/**
 * Assembles `spec.additionalPodMetadata`, or undefined when neither section
 * has entries so the manifest carries no empty block.
 */
function buildPodMetadata(
  podLabels?: Record<string, string>,
  podAnnotations?: Record<string, string>,
): PodMetadata | undefined {
  const podMetadata: PodMetadata = {};
  if (podLabels && Object.keys(podLabels).length > 0) {
    validateLabels(podLabels);
    podMetadata.labels = podLabels;
  }
  if (podAnnotations && Object.keys(podAnnotations).length > 0) {
    podMetadata.annotations = podAnnotations;
  }
  return Object.keys(podMetadata).length > 0 ? podMetadata : undefined;
}

/**
 * Converts an env map to the claim's `spec.env` list, or undefined when it has
 * no entries so the manifest carries no empty list.
 */
function buildClaimEnv(
  env?: Record<string, string>,
): Array<{ name: string; value: string }> | undefined {
  const entries = Object.entries(env ?? {});
  if (entries.length === 0) {
    return undefined;
  }
  return entries.map(([name, value]) => {
    if (!ENV_VAR_NAME_RE.test(name) || name === "." || name.startsWith("..")) {
      throw new SandboxError(
        `Invalid environment variable name '${name}': must consist of alphabetic characters, digits, '_', '-', or '.', must not start with a digit, and must not be '.', '..', or start with '..'.`,
      );
    }
    if (typeof value !== "string") {
      throw new SandboxError(
        `Environment variable '${name}' must have a string value.`,
      );
    }
    return { name, value };
  });
}

/** The optional SandboxClaim `spec` fields a caller can request. */
interface ClaimSpecExtras {
  additionalPodMetadata?: PodMetadata;
  env?: Array<{ name: string; value: string }>;
  volumeClaimTemplates?: VolumeClaimTemplate[];
  lifecycle?: ClaimLifecycle;
}

/** The SandboxClaim `spec.lifecycle` block the SDK sends. */
interface ClaimLifecycle {
  shutdownTime?: string;
  shutdownPolicy: ShutdownPolicy;
  ttlSecondsAfterFinished?: number;
}

const SHUTDOWN_POLICY_VALUES: readonly ShutdownPolicy[] = [
  "Delete",
  "DeleteForeground",
  "Retain",
];

// The API stores ttlSecondsAfterFinished as an int32.
const MAX_TTL_SECONDS_AFTER_FINISHED = 2147483647;

/**
 * Builds `spec.lifecycle` from the optional timers and shutdown policy, or
 * returns undefined when the caller set none of them. A lifecycle block
 * without an explicit policy gets `"Delete"`, because the API's own default,
 * `"Retain"`, would leave every expired claim behind.
 */
function buildClaimLifecycle(
  opts: CreateSandboxOptions | undefined,
  shutdownTime: string | undefined,
): ClaimLifecycle | undefined {
  const policy = opts?.shutdownPolicy;
  if (policy !== undefined && !SHUTDOWN_POLICY_VALUES.includes(policy)) {
    throw new SandboxError(
      `shutdownPolicy must be one of ${SHUTDOWN_POLICY_VALUES.map((v) => `"${v}"`).join(", ")}, got: ${String(policy)}`,
    );
  }
  const ttl = opts?.ttlSecondsAfterFinished;
  if (
    ttl !== undefined &&
    !(
      Number.isInteger(ttl) &&
      ttl >= 0 &&
      ttl <= MAX_TTL_SECONDS_AFTER_FINISHED
    )
  ) {
    throw new SandboxError(
      `ttlSecondsAfterFinished must be a non-negative 32-bit integer, got: ${String(ttl)}`,
    );
  }
  if (policy === undefined && ttl === undefined && !shutdownTime) {
    return undefined;
  }
  return {
    ...(shutdownTime ? { shutdownTime } : {}),
    shutdownPolicy: policy ?? "Delete",
    ...(ttl !== undefined ? { ttlSecondsAfterFinished: ttl } : {}),
  };
}

/**
 * Collects the optional claim spec fields in one object so they travel through
 * provisioning as a unit. Fields with nothing to send are left out, so the
 * manifest carries no empty blocks.
 */
function buildClaimSpecExtras(
  opts: CreateSandboxOptions | undefined,
  shutdownTime: string | undefined,
): ClaimSpecExtras {
  const extras: ClaimSpecExtras = {};
  const podMetadata = buildPodMetadata(opts?.podLabels, opts?.podAnnotations);
  if (podMetadata) {
    extras.additionalPodMetadata = podMetadata;
  }
  const env = buildClaimEnv(opts?.env);
  if (env) {
    extras.env = env;
  }
  if (opts?.volumeClaimTemplates?.length) {
    extras.volumeClaimTemplates = opts.volumeClaimTemplates;
  }
  const lifecycle = buildClaimLifecycle(opts, shutdownTime);
  if (lifecycle) {
    extras.lifecycle = lifecycle;
  }
  return extras;
}

/**
 * Inspects SandboxClaim status conditions and throws a typed error when the
 * controller has signalled a failure it will not recover from on its own
 * (TemplateNotFound, WarmPoolNotFound, or any TERMINAL_CLAIM_READY_REASONS
 * reason). Waiting out the timeout on any of these cannot succeed.
 */
function inspectClaimConditions(
  conditions: Array<Record<string, string>>,
): void {
  for (const cond of conditions) {
    if (cond.type !== "Ready" || cond.status !== "False") {
      continue;
    }
    if (cond.reason === "TemplateNotFound") {
      throw new SandboxTemplateNotFoundError(
        `SandboxTemplate requested does not exist: ${cond.message ?? "Template not found"}`,
      );
    }
    if (cond.reason === "WarmPoolNotFound") {
      throw new SandboxWarmPoolNotFoundError(
        `SandboxWarmPool requested does not exist: ${cond.message ?? "WarmPool not found"}`,
      );
    }
    if (cond.reason && TERMINAL_CLAIM_READY_REASONS.has(cond.reason)) {
      throw new SandboxClaimFailedError(
        `SandboxClaim failed with terminal reason ${cond.reason}: ${cond.message ?? ""}`,
      );
    }
  }
}

function isValidDNSLabel(s: string): boolean {
  if (s.length === 0 || s.length > 63) return false;
  return /^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/.test(s);
}

const DNS_SUBDOMAIN_MAX_LENGTH = 253;
const DNS_SUBDOMAIN_RE =
  /^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$/;

function isValidDNSSubdomain(s: string): boolean {
  return s.length <= DNS_SUBDOMAIN_MAX_LENGTH && DNS_SUBDOMAIN_RE.test(s);
}

/**
 * Rejects a non-positive or non-finite ready timeout. A NaN or Infinity would
 * slip through `??` and defeat every deadline check in the ready-wait loop
 * (`NaN <= 0` is false), hanging the caller.
 */
function validateSandboxReadyTimeout(seconds: number | undefined): void {
  if (seconds !== undefined && (!Number.isFinite(seconds) || seconds <= 0)) {
    throw new SandboxError(
      `sandboxReadyTimeout must be a positive number, got: ${seconds}`,
    );
  }
}

/** Fails when the claim under this name is no longer the one being waited on. */
function assertClaimUid(
  claim: Record<string, unknown> | undefined,
  claimName: string,
  expectedUid: string | undefined,
): void {
  const uid = readUid(claim);
  if (expectedUid && uid !== expectedUid) {
    throw new SandboxNotFoundError(
      `SandboxClaim '${claimName}' was replaced while waiting for it to be resolved.`,
    );
  }
}

function readUid(obj: Record<string, unknown> | undefined): string | undefined {
  const uid = (obj?.metadata as Record<string, unknown> | undefined)?.uid;
  return typeof uid === "string" && uid ? uid : undefined;
}

/**
 * Checks that an existing claim can be adopted by a createSandbox() call and
 * returns its UID, which pins the wait to this exact claim.
 */
function assertAdoptable(
  claim: Record<string, unknown>,
  claimName: string,
  warmpool: string,
): string {
  const metadata = (claim.metadata as Record<string, unknown>) ?? {};
  if (metadata.deletionTimestamp) {
    throw new SandboxError(`SandboxClaim '${claimName}' is terminating.`);
  }
  const spec = (claim.spec as Record<string, unknown>) ?? {};
  const warmPoolRef = (spec.warmPoolRef as Record<string, unknown>) ?? {};
  if (warmPoolRef.name !== warmpool) {
    throw new SandboxError(
      `SandboxClaim '${claimName}' references warm pool '${warmPoolRef.name}', not '${warmpool}'.`,
    );
  }
  // Without a UID the replacement guard in assertClaimUid is silently off.
  if (typeof metadata.uid !== "string" || metadata.uid === "") {
    throw new SandboxError(`SandboxClaim '${claimName}' has no metadata.uid.`);
  }
  return metadata.uid;
}

/**
 * Result of a single watch pass.
 * "closed" means the watch stream ended cleanly (done(null)) — caller should re-list.
 */
type WatchPassResult<V> =
  | { type: "resolved"; value: V }
  | { type: "error"; error: Error }
  | { type: "closed" };

/** What a Ready Sandbox object tells us about how to reach it. */
interface ReadySandbox {
  sandboxName: string;
  sandboxUid?: string;
  claimOwnerUid?: string;
  podName: string;
  /** True when podName came from the pod-name annotation. */
  podNameFromAnnotation: boolean;
  /** Chosen from status.podIPs via selectPodIP(); "" when absent. */
  podIP: string;
  /** status.serviceFQDN; "" when the Sandbox has no headless Service. */
  serviceFQDN: string;
  annotations: Record<string, string>;
}

interface ResolvedClaimSandbox {
  sandboxName: string;
  claimUid?: string;
}

/**
 * Reads a Sandbox object: undefined when it is not Ready yet, "unnamed" when
 * it is Ready but has no metadata.name, otherwise its connection details.
 */
function readReadySandbox(
  obj: Record<string, unknown> | undefined,
): ReadySandbox | "unnamed" | undefined {
  if (findReadyCondition(obj)?.status !== "True") return undefined;
  return readSandbox(obj);
}

/** Like readReadySandbox, but reads the connection details whether or not the Sandbox is Ready. */
function readSandbox(
  obj: Record<string, unknown> | undefined,
): ReadySandbox | "unnamed" {
  const status = (obj?.status as Record<string, unknown>) ?? {};
  const metadata = (obj?.metadata as Record<string, unknown>) ?? {};
  const sandboxName = metadata.name as string | undefined;
  if (!sandboxName) return "unnamed";

  const annotations = (metadata.annotations as Record<string, string>) ?? {};
  const podNameAnnotation = annotations[POD_NAME_ANNOTATION];
  const podIPs = Array.isArray(status.podIPs) ? status.podIPs : [];
  return {
    sandboxName,
    sandboxUid: readUid(obj),
    claimOwnerUid: obj && sandboxClaimOwnerUid(obj),
    podName: podNameAnnotation || sandboxName,
    podNameFromAnnotation: Boolean(podNameAnnotation),
    podIP: selectPodIP(podIPs),
    serviceFQDN:
      typeof status.serviceFQDN === "string" ? status.serviceFQDN : "",
    annotations,
  };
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
 */
function isWatchCleanClose(err: unknown): boolean {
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
 * Loads the ambient Kubernetes configuration, failing fast when there is none:
 * loadFromDefault() otherwise falls back to http://localhost:8080 and every
 * later call would fail with a connection error instead of a clear message.
 */
function loadDefaultKubeConfig(): k8s.KubeConfig {
  const kubeConfig = new k8s.KubeConfig();
  kubeConfig.loadFromDefault();

  const clusters = kubeConfig.clusters ?? [];
  const isOnlyFallback =
    clusters.length === 0 ||
    clusters.every((c) => c.server === "http://localhost:8080");
  if (isOnlyFallback) {
    throw new SandboxError(
      "No Kubernetes configuration found. " +
        "Set KUBECONFIG, provide ~/.kube/config, or run inside a cluster.",
    );
  }
  return kubeConfig;
}

interface GeneratedApiConfiguration {
  authMethods: k8s.Configuration["authMethods"];
  httpApi: k8s.Configuration["httpApi"];
}

const generatedApiBindings = new WeakMap<
  GeneratedApiConfiguration,
  k8s.KubeConfig
>();
const delegatedAuthBindings = new WeakMap<k8s.KubeConfig, () => void>();

function bindKubeConfig(kubeConfig: k8s.KubeConfig): {
  config: k8s.KubeConfig;
  checkContext?: () => void;
} {
  if (typeof kubeConfig.getCurrentContext !== "function") {
    return { config: kubeConfig };
  }

  // A fresh native config owns its authentication and connection caches.
  // Keep the existing user records so the pinned user's token can rotate.
  const config = new k8s.KubeConfig();
  const currentContext = kubeConfig.getCurrentContext();
  config.loadFromOptions({
    contexts: kubeConfig.getContexts().map((context) => ({ ...context })),
    clusters: kubeConfig.getClusters().map((cluster) => ({ ...cluster })),
    users: [...kubeConfig.getUsers()],
    currentContext,
  });
  // client-node exposes addAuthenticator but no getter for these registrations.
  const registrations: unknown = Reflect.get(
    kubeConfig,
    "custom_authenticators",
  );
  if (Array.isArray(registrations)) {
    for (const authenticator of registrations)
      config.addAuthenticator(authenticator);
  }

  const customMethods = (
    [
      "getContextObject",
      "getCluster",
      "getUser",
      "getCurrentCluster",
      "getCurrentUser",
      "makeApiClient",
      "applySecurityAuthentication",
      "applyToHTTPSOptions",
      "createDispatcherOptions",
    ] as const
  ).filter((name) => kubeConfig[name] !== k8s.KubeConfig.prototype[name]);
  if (customMethods.length === 0) return { config };

  const server = kubeConfig.getCurrentCluster()?.server;
  const user = kubeConfig.getCurrentUser()?.name;
  const checkContext = () => {
    if (
      kubeConfig.getCurrentContext() !== currentContext ||
      kubeConfig.getCurrentCluster()?.server !== server ||
      kubeConfig.getCurrentUser()?.name !== user
    ) {
      throw new SandboxError(
        "The Kubernetes context for an injected transport changed. Construct a new SandboxClient to use it.",
      );
    }
  };
  const hasDelegatedHooks = customMethods.some(
    (name) => name !== "makeApiClient",
  );
  let checkTransportContext = hasDelegatedHooks;
  for (const name of customMethods) {
    if (
      name === "makeApiClient" ||
      name === "applySecurityAuthentication" ||
      name === "applyToHTTPSOptions"
    )
      continue;
    const method = kubeConfig[name];
    Object.defineProperty(config, name, {
      value: (...args: unknown[]) => {
        checkContext();
        return Reflect.apply(method, kubeConfig, args);
      },
    });
  }
  if (hasDelegatedHooks) {
    for (const name of [
      "applySecurityAuthentication",
      "applyToHTTPSOptions",
    ] as const) {
      const delegated = customMethods.includes(name);
      const receiver = delegated ? kubeConfig : config;
      const method = receiver[name];
      Object.defineProperty(config, name, {
        value: async (...args: unknown[]) => {
          checkContext();
          if (delegated) {
            const originalBinding = delegatedAuthBindings.get(kubeConfig);
            if (originalBinding) originalBinding();
            else delegatedAuthBindings.set(kubeConfig, checkContext);
          }
          await Reflect.apply(method, receiver, args);
          checkContext();
        },
      });
    }
  }
  if (customMethods.includes("makeApiClient")) {
    const makeApiClient = kubeConfig.makeApiClient;
    config.makeApiClient = <T extends k8s.ApiType>(
      apiType: k8s.ApiConstructor<T>,
    ): T => {
      checkContext();
      // Subclasses may use private fields or compare the supplied constructor.
      const api: T = Reflect.apply(makeApiClient, kubeConfig, [apiType]);
      checkContext();
      if (!(api instanceof apiType)) {
        checkTransportContext = true;
        return api;
      }
      const configuration = (
        api as unknown as {
          api?: { configuration?: GeneratedApiConfiguration };
        }
      ).api?.configuration;
      if (
        !configuration?.authMethods ||
        typeof configuration.httpApi?.send !== "function"
      ) {
        throw new SandboxError(
          "Cannot bind the generated Kubernetes API client to the selected context.",
        );
      }
      const previousBinding = generatedApiBindings.get(configuration);
      if (previousBinding) {
        if (previousBinding !== config) {
          throw new SandboxError(
            "An injected Kubernetes API client cannot be shared across SandboxClient bindings.",
          );
        }
        return api;
      }

      try {
        // A forwarding override passes the original KubeConfig to client-node.
        // Isolate its native authentication caches without replacing custom auth.
        const { authMethods, httpApi } = configuration;
        const usesSourceAuth = authMethods.default === kubeConfig;
        if (usesSourceAuth) {
          configuration.authMethods = { ...authMethods, default: config };
        }
        if (hasDelegatedHooks || !usesSourceAuth) {
          checkTransportContext = true;
          configuration.httpApi = {
            send(request) {
              checkContext();
              return httpApi.send(request);
            },
          };
        }
      } catch (cause) {
        throw new SandboxError(
          "Cannot bind the generated Kubernetes API client to the selected context.",
          { cause },
        );
      }
      generatedApiBindings.set(configuration, config);
      return api;
    };
  }
  return {
    config,
    checkContext: () => {
      if (checkTransportContext) checkContext();
    },
  };
}

/**
 * Registry-based client for managing multiple Sandbox handles.
 * Tracks all created sandboxes and supports creating, retrieving,
 * listing, and deleting them.
 */
export class SandboxClient {
  private readonly defaultNamespace: string;
  private readonly defaultSandboxReadyTimeout: number;
  private readonly enableTracing: boolean;
  private readonly traceServiceName: string;
  private readonly logger: Logger;
  private readonly sandboxdOptions: ResolvedSandboxdOptions;

  private tracerInitialized = false;
  private autoCleanupActive = false;
  private metricsManagerPromise: Promise<MetricsManager> | null = null;

  protected readonly kubeConfig: k8s.KubeConfig;
  private readonly checkKubeConfigContext?: () => void;
  protected readonly customObjectsApi: k8s.CustomObjectsApi;

  private readonly registry: Map<string, Sandbox> = new Map();

  /**
   * In-flight handle constructions, keyed like the registry: both
   * getSandbox() attaches and createSandbox() provisions publish here so the
   * two can never build competing handles for the same claim.
   */
  private readonly attaching: Map<string, Promise<Sandbox>> = new Map();

  /**
   * Registry keys of createSandbox() calls that have not registered a handle
   * yet. These own a claim that either exists in the cluster or is about to,
   * with nothing in {@link registry} pointing at it, so deleteAll() has to
   * sweep them explicitly or the claim outlives the process. Attaches from
   * getSandbox() are deliberately excluded: their claim predates this client.
   */
  private readonly provisioning: Set<string> = new Set();

  /**
   * Provisions that deleteAll() has swept. provisionSandbox() checks this the
   * moment its claim exists, so a sweep that raced the create POST (its delete
   * 404s, then the POST lands) still tears the claim back down.
   */
  private readonly cancelledProvisions: Set<string> = new Set();

  /**
   * Registry keys of caller-named claims. Auto-cleanup releases their handles
   * but leaves the claims in the cluster.
   */
  private readonly namedClaims: Set<string> = new Set();

  constructor(options: SandboxClientOptions = {}) {
    validateSandboxReadyTimeout(options.sandboxReadyTimeout);
    if (options.namespace !== undefined && options.namespace.length === 0) {
      throw new SandboxError("namespace must be a non-empty string");
    }
    if (
      options.namespace !== undefined &&
      options.namespace.length > 0 &&
      !isValidDNSLabel(options.namespace)
    ) {
      throw new SandboxError(
        "namespace must be a valid Kubernetes namespace (DNS label): " +
          `lowercase alphanumeric or hyphens, max 63 characters, got: ${options.namespace}`,
      );
    }

    this.defaultNamespace = options.namespace ?? "default";
    this.defaultSandboxReadyTimeout = options.sandboxReadyTimeout ?? 180;
    this.enableTracing = options.enableTracing ?? false;
    this.traceServiceName = options.traceServiceName ?? "sandbox-client";
    this.logger = resolveLogger(options.logger, options.quiet);
    this.sandboxdOptions = normalizeSandboxdOptions(options.sandboxd);

    if (options.kubeConfig) {
      const binding = bindKubeConfig(options.kubeConfig);
      this.kubeConfig = binding.config;
      this.checkKubeConfigContext = binding.checkContext;
    } else {
      this.kubeConfig = loadDefaultKubeConfig();
    }
    this.customObjectsApi = this.kubeConfig.makeApiClient(k8s.CustomObjectsApi);
  }

  /**
   * Provisions a new Sandbox and returns a managed handle.
   * On failure, any orphaned SandboxClaim is cleaned up automatically.
   */
  async createSandbox(
    warmpool: string,
    namespace?: string,
    opts?: CreateSandboxOptions,
  ): Promise<Sandbox> {
    if (!warmpool) {
      throw new SandboxError("Warmpool name cannot be empty.");
    }

    validateSandboxReadyTimeout(opts?.sandboxReadyTimeout);

    let shutdownTime: string | undefined;
    if (opts?.shutdownAfterSeconds !== undefined) {
      const seconds = opts.shutdownAfterSeconds;
      if (!Number.isInteger(seconds) || seconds <= 0) {
        throw new SandboxError(
          `shutdownAfterSeconds must be a positive integer, got: ${seconds}`,
        );
      }
      // Fix the deadline before any asynchronous provisioning work. JavaScript
      // permits dates beyond RFC3339's four-digit year range.
      const deadline = new Date(Date.now() + seconds * 1000);
      if (
        Number.isNaN(deadline.getTime()) ||
        deadline.getUTCFullYear() > 9999
      ) {
        throw new SandboxError(`shutdownAfterSeconds is too large: ${seconds}`);
      }
      shutdownTime = deadline.toISOString();
    }

    // Like the deadline above, checked before any provisioning work starts.
    const specExtras = buildClaimSpecExtras(opts, shutdownTime);

    if (opts?.claimName === undefined && opts?.adoptExisting) {
      throw new SandboxError("adoptExisting requires an explicit claimName.");
    }
    if (opts?.claimName !== undefined && !isValidDNSSubdomain(opts.claimName)) {
      throw new SandboxError(
        `claimName must be a valid DNS-1123 subdomain (lowercase alphanumerics, '-' and '.', ` +
          `max ${DNS_SUBDOMAIN_MAX_LENGTH} characters), got: '${opts.claimName}'`,
      );
    }

    // Empty string normalizes to defaultNamespace (matches Go client behaviour).
    const ns = namespace || this.defaultNamespace;
    const claimName =
      opts?.claimName ??
      `sandbox-claim-${crypto.randomBytes(4).toString("hex")}`;
    const key = `${ns}/${claimName}`;

    // Generated names cannot collide, but a named claim can be requested twice.
    if (this.attaching.has(key)) {
      throw new SandboxError(
        `SandboxClaim '${claimName}' is already being created or attached by this client.`,
      );
    }
    if (opts?.claimName !== undefined) {
      this.namedClaims.add(key);
    }

    // Publish the provision under its registry key *before* the claim exists in
    // the cluster, so a concurrent getSandbox() that discovers the claim by
    // listing joins this promise instead of attaching a second handle to it.
    // The registry holds one handle per key, so the loser of that race would
    // otherwise stay active but untracked: deleteAll() would never close it and
    // its lifecycle span would never end. A joined caller shares this call's
    // outcome, including its options and any failure.
    const provision = this.provisionSandbox(
      claimName,
      warmpool,
      ns,
      opts,
      specExtras,
    ).finally(() => {
      this.attaching.delete(key);
      this.provisioning.delete(key);
      this.cancelledProvisions.delete(key);
    });
    this.attaching.set(key, provision);
    this.provisioning.add(key);
    return provision;
  }

  /**
   * Creates the SandboxClaim, waits for readiness, and registers the handle.
   * The caller owns the {@link attaching} entry for this claim.
   */
  private async provisionSandbox(
    claimName: string,
    warmpool: string,
    ns: string,
    opts?: CreateSandboxOptions,
    specExtras: ClaimSpecExtras = {},
  ): Promise<Sandbox> {
    const sandboxReadyTimeout =
      opts?.sandboxReadyTimeout ?? this.defaultSandboxReadyTimeout;

    // Create the per-sandbox tracer manager BEFORE createClaim so that
    // createClaim and waitForSandboxReady run as children of the lifecycle span.
    const { sandboxTracingManager, sandboxTracer } =
      await this.beginSandboxTracing();

    let ready: ReadySandbox;
    const named = opts?.claimName !== undefined;
    let swept = false;
    let expectedUid: string | undefined;

    try {
      const traceContextStr =
        sandboxTracingManager?.getTraceContextJson() ?? "";
      try {
        const created = await this.createClaim(
          claimName,
          warmpool,
          ns,
          opts?.labels,
          traceContextStr,
          sandboxTracer,
          sandboxTracingManager?.parentContext,
          specExtras,
        );
        expectedUid = readUid(created);
      } catch (err) {
        if (!(opts?.adoptExisting && isK8s409(err))) {
          throw err;
        }
        expectedUid = assertAdoptable(
          await this.getClaim(claimName, ns),
          claimName,
          warmpool,
        );
      }
      // deleteAll() may have swept this key while the claim was being created;
      // it could not delete a claim the apiserver had not accepted yet, so fail
      // here and let the rollback below remove it.
      if (this.cancelledProvisions.delete(`${ns}/${claimName}`)) {
        swept = true;
        throw new SandboxError(
          `SandboxClaim '${claimName}' was cleaned up while it was being created.`,
        );
      }
      ready = await this.waitForSandboxReady(
        claimName,
        ns,
        sandboxReadyTimeout * 1000,
        sandboxTracer,
        sandboxTracingManager?.parentContext,
        undefined,
        true,
        expectedUid,
      );
    } catch (err) {
      sandboxTracingManager?.endLifecycleSpan();
      // Clean up orphaned claim before re-throwing. A 409 means the name is
      // already taken by a claim we never created, and a named claim belongs
      // to the caller, so deleting either would take out someone else's
      // Sandbox. Only a deleteAll() sweep deletes a named claim.
      if (isK8s409(err) || (named && !swept)) {
        throw err;
      }
      try {
        await raceWithTimeout(
          this.customObjectsApi.deleteNamespacedCustomObject({
            group: CLAIM_API_GROUP,
            version: CLAIM_API_VERSION,
            namespace: ns,
            plural: CLAIM_PLURAL_NAME,
            name: claimName,
            ...(expectedUid
              ? { body: { preconditions: { uid: expectedUid } } }
              : {}),
          }),
          CLEANUP_TIMEOUT_MS,
          () => {
            throw new SandboxError("Rollback cleanup timed out");
          },
        );
      } catch (cleanupErr) {
        // A 404 means the claim is already gone — deleteAll() swept it, or it
        // never reached the apiserver. Nothing to roll back, and nothing worth
        // reporting.
        if (!isK8s404(cleanupErr)) {
          this.logger.error(
            `Failed to delete orphaned SandboxClaim '${claimName}': ${cleanupErr}`,
          );
        }
        // best-effort cleanup; always re-raise the original error
      }
      throw err;
    }

    const init = this.sandboxInit(
      claimName,
      ns,
      ready,
      sandboxTracingManager,
      await this.ensureMetrics(),
    );

    // A repeated create of a named claim finds its handle already registered.
    // Keep it, so its connections survive, unless the claim now has a new Sandbox.
    const key = `${ns}/${claimName}`;
    const prior = this.registry.get(key);
    if (
      prior?.isActive &&
      prior.sandboxName === ready.sandboxName &&
      prior.matchesIdentity(ready.sandboxUid, ready.claimOwnerUid)
    ) {
      sandboxTracingManager?.endLifecycleSpan();
      return prior;
    }

    const sandbox = new Sandbox(init);

    this.registry.set(key, sandbox);
    await prior?.closeLocal().catch(() => {});
    return sandbox;
  }

  /**
   * Retrieves an existing sandbox handle by claim name.
   * Returns the cached handle if still active, otherwise re-attaches.
   * `opts` applies only to a re-attach. A cached handle is returned while
   * it still refers to the same Sandbox and has a usable connection target.
   * Port-forward and router-port-forward keep a handle with no pod IP.
   * A concurrent call for the same claim joins the attach already in flight.
   */
  async getSandbox(
    claimName: string,
    namespace?: string,
    opts?: GetSandboxOptions,
  ): Promise<Sandbox> {
    // Same rule as sandboxReadyTimeout: NaN or Infinity would defeat the
    // deadline checks in the resolve loop and hang the caller.
    if (
      opts?.resolveTimeout !== undefined &&
      (!Number.isFinite(opts.resolveTimeout) || opts.resolveTimeout <= 0)
    ) {
      throw new SandboxError(
        `resolveTimeout must be a positive number, got: ${opts.resolveTimeout}`,
      );
    }

    // normalize empty string to defaultNamespace (matches Go behaviour)
    const ns = namespace || this.defaultNamespace;
    const key = `${ns}/${claimName}`;

    // Concurrent callers must share a single attach. Every branch below awaits
    // the API server, so without this two calls for the same claim would both
    // build a handle and the later registry.set() would drop the first one:
    // that handle stays live but untracked, so deleteAll() never closes it and
    // its lifecycle span is never ended. createSandbox() publishes its
    // provision in the same map, so a get for a claim that is still being
    // created joins it instead of attaching a competing handle.
    const inFlight = this.attaching.get(key);
    if (inFlight) {
      return inFlight;
    }
    const attach = this.attachSandbox(claimName, ns, key, opts).finally(() => {
      this.attaching.delete(key);
    });
    this.attaching.set(key, attach);
    return attach;
  }

  private async attachSandbox(
    claimName: string,
    ns: string,
    key: string,
    opts?: GetSandboxOptions,
  ): Promise<Sandbox> {
    const existing = this.registry.get(key);
    if (existing?.isActive) {
      // Verify the claim still exists and check if the sandbox name has changed.
      let claimObj: Record<string, unknown>;
      try {
        claimObj = (await this.customObjectsApi.getNamespacedCustomObject({
          group: CLAIM_API_GROUP,
          version: CLAIM_API_VERSION,
          namespace: ns,
          plural: CLAIM_PLURAL_NAME,
          name: claimName,
        })) as Record<string, unknown>;
      } catch (err) {
        // Only a confirmed 404 proves the handle is stale, so only then is it
        // closed and evicted. Any other error (network, auth, 5xx) says nothing
        // about whether the sandbox still exists: closing on those would make a
        // live handle the caller is using permanently inactive because of a
        // transient blip, so leave it registered and let the caller retry.
        if (isK8s404(err)) {
          await existing.closeLocal().catch(() => {});
          this.registry.delete(key);
          throw new SandboxNotFoundError(
            `SandboxClaim '${claimName}' not found in namespace '${ns}'.`,
            { cause: err },
          );
        }
        throw new SandboxError(
          `Failed to verify SandboxClaim '${claimName}' in namespace '${ns}'.`,
          { cause: err },
        );
      }

      // Detect sandboxRef name change since the handle was cached.
      const claimStatus = (claimObj?.status as Record<string, unknown>) ?? {};
      const sandboxStatus =
        (claimStatus.sandbox as Record<string, unknown>) ?? {};
      const currentSandboxName = sandboxStatus.name as string | undefined;

      if (!currentSandboxName || currentSandboxName === existing.sandboxName) {
        // Name unchanged (or not yet set) — additionally verify that the
        // underlying Sandbox object still exists. The claim and the sandbox
        // can drift if the Sandbox CR is externally deleted while the claim
        // status has not yet been reconciled.
        let sandboxObj: Record<string, unknown>;
        try {
          sandboxObj = (await this.customObjectsApi.getNamespacedCustomObject({
            group: SANDBOX_API_GROUP,
            version: SANDBOX_API_VERSION,
            namespace: ns,
            plural: SANDBOX_PLURAL_NAME,
            name: existing.sandboxName,
          })) as Record<string, unknown>;
        } catch (err) {
          // As above: evict only on a confirmed 404, keep the handle otherwise.
          if (isK8s404(err)) {
            await existing.closeLocal().catch(() => {});
            this.registry.delete(key);
            throw new SandboxNotFoundError(
              `Underlying Sandbox '${existing.sandboxName}' for claim '${claimName}' ` +
                `not found in namespace '${ns}'.`,
              { cause: err },
            );
          }
          throw new SandboxError(
            `Failed to verify Sandbox '${existing.sandboxName}' for claim ` +
              `'${claimName}' in namespace '${ns}'.`,
            { cause: err },
          );
        }
        const claimUid = readUid(claimObj);
        if (
          existing.matchesIdentity(readUid(sandboxObj), claimUid) &&
          (claimUid === undefined ||
            sandboxClaimOwnerUid(sandboxObj) === claimUid) &&
          this.hasConnectionAddress(existing)
        ) {
          return existing;
        }
        this.logger.info(
          `Sandbox '${existing.sandboxName}' identity or connection target changed; re-attaching.`,
        );
      } else {
        // The sandbox name has changed; evict and fall through to re-attach below.
        this.logger.info(
          `SandboxClaim '${claimName}' sandboxRef changed ` +
            `from '${existing.sandboxName}' to '${currentSandboxName}'; re-attaching.`,
        );
      }
      await existing.closeLocal().catch(() => {});
      this.registry.delete(key);
    }

    // Evict stale handle
    if (existing) {
      this.registry.delete(key);
    }

    // Verify the claim exists in Kubernetes
    let claimUid: string | undefined;
    try {
      const claim = (await this.customObjectsApi.getNamespacedCustomObject({
        group: CLAIM_API_GROUP,
        version: CLAIM_API_VERSION,
        namespace: ns,
        plural: CLAIM_PLURAL_NAME,
        name: claimName,
      })) as Record<string, unknown>;
      claimUid = readUid(claim);
    } catch (err) {
      // Distinguish 404 (not found) from other K8s errors.
      if (isK8s404(err)) {
        throw new SandboxNotFoundError(
          `SandboxClaim '${claimName}' not found in namespace '${ns}'.`,
          { cause: err },
        );
      }
      throw new SandboxError(
        `Failed to verify SandboxClaim '${claimName}' in namespace '${ns}'.`,
        { cause: err },
      );
    }

    const { sandboxTracingManager, sandboxTracer } =
      await this.beginSandboxTracing();

    // Resolve the sandbox identity and wait for readiness
    let ready: ReadySandbox;
    try {
      ready = await this.waitForSandboxReady(
        claimName,
        ns,
        this.defaultSandboxReadyTimeout * 1000,
        sandboxTracer,
        sandboxTracingManager?.parentContext,
        opts?.resolveTimeout !== undefined
          ? opts.resolveTimeout * 1000
          : undefined,
        opts?.waitForReady ?? true,
        claimUid,
      );
    } catch (err) {
      sandboxTracingManager?.endLifecycleSpan();
      throw err;
    }

    const sandbox = new Sandbox(
      this.sandboxInit(
        claimName,
        ns,
        ready,
        sandboxTracingManager,
        await this.ensureMetrics(),
      ),
    );

    this.registry.set(key, sandbox);
    return sandbox;
  }

  /**
   * Returns a handle for an existing Sandbox, found by its own name rather than
   * through a SandboxClaim. Use it for core Sandbox resources that you create
   * yourself. The handle's `claimName` is "".
   *
   * With the default `waitForReady: true`, this waits for the Sandbox to become
   * Ready. Either way it rejects with {@link SandboxNotFoundError} straight away
   * if the Sandbox does not exist.
   *
   * The client does not track the returned handle, so `deleteAll()`,
   * `deleteSandbox()`, `listActiveSandboxes()` and `enableAutoCleanup()` ignore
   * it. There is no claim to delete, so `close()` only releases the handle's
   * connections and leaves the Sandbox running. Delete the Sandbox yourself when
   * you no longer need it.
   */
  async getSandboxByName(
    sandboxName: string,
    namespace?: string,
    opts?: GetSandboxByNameOptions,
  ): Promise<Sandbox> {
    // The name goes into a watch field selector, so reject anything that is not
    // a valid object name before it reaches the API server.
    if (!sandboxName || !isValidDNSSubdomain(sandboxName)) {
      throw new SandboxError(
        `sandboxName must be a valid DNS-1123 subdomain (lowercase alphanumerics, '-' and '.', ` +
          `max ${DNS_SUBDOMAIN_MAX_LENGTH} characters), got: '${sandboxName}'`,
      );
    }
    validateSandboxReadyTimeout(opts?.sandboxReadyTimeout);

    const ns = namespace || this.defaultNamespace;
    const timeoutMs =
      (opts?.sandboxReadyTimeout ?? this.defaultSandboxReadyTimeout) * 1000;

    const { sandboxTracingManager, sandboxTracer } =
      await this.beginSandboxTracing();

    let ready: ReadySandbox;
    try {
      ready = await withSpan(
        sandboxTracer,
        this.traceServiceName,
        "wait_for_sandbox_ready",
        async () => {
          // The ready watch below treats a failed GET as "not there yet" and
          // would wait out the whole timeout for a Sandbox that never existed.
          const snapshot = await this.getSandboxSnapshot(sandboxName, ns);
          if (opts?.waitForReady === false) return snapshot;
          const ready = await this.awaitReadySandbox(
            sandboxName,
            ns,
            timeoutMs,
          );
          if (snapshot.sandboxUid && ready.sandboxUid !== snapshot.sandboxUid) {
            throw new SandboxNotFoundError(
              `Sandbox '${sandboxName}' was replaced while attaching.`,
            );
          }
          return ready;
        },
        sandboxTracingManager?.parentContext,
      );
    } catch (err) {
      sandboxTracingManager?.endLifecycleSpan();
      throw err;
    }

    return new Sandbox(
      this.sandboxInit(
        "",
        ns,
        ready,
        sandboxTracingManager,
        await this.ensureMetrics(),
      ),
    );
  }

  /**
   * Returns keys of sandboxes currently tracked and still active.
   * Prunes inactive handles from the registry.
   */
  listActiveSandboxes(): Array<{ namespace: string; claimName: string }> {
    const active: Array<{ namespace: string; claimName: string }> = [];
    for (const [key, sandbox] of this.registry) {
      if (!sandbox.isActive) {
        this.registry.delete(key);
        continue;
      }
      const slashIdx = key.indexOf("/");
      active.push({
        namespace: key.slice(0, slashIdx),
        claimName: key.slice(slashIdx + 1),
      });
    }
    return active;
  }

  /**
   * Lists SandboxClaim names, optionally filtered by a Kubernetes label selector.
   * The selector matches SandboxClaim metadata.labels.
   * Uses the client's default namespace when namespace is omitted or empty.
   */
  async listAllSandboxes(
    namespace?: string,
    labelSelector?: string,
  ): Promise<string[]> {
    const ns = namespace || this.defaultNamespace;
    const response = await this.customObjectsApi.listNamespacedCustomObject({
      group: CLAIM_API_GROUP,
      version: CLAIM_API_VERSION,
      namespace: ns,
      plural: CLAIM_PLURAL_NAME,
      ...(labelSelector !== undefined ? { labelSelector } : {}),
    });
    const list = response as {
      items?: Array<{ metadata?: { name?: string } }>;
    };
    return (list.items ?? [])
      .map((item) => item.metadata?.name ?? "")
      .filter(Boolean);
  }

  /**
   * Returns the WarmPool name referenced by a SandboxClaim, or `undefined` when
   * the claim is not warm-pool-backed (`spec.warmPoolRef` is absent).
   * Throws SandboxNotFoundError if the claim does not exist.
   */
  async getSandboxClaimWarmpoolName(
    claimName: string,
    namespace?: string,
  ): Promise<string | undefined> {
    const claimObj = await this.getClaim(
      claimName,
      namespace || this.defaultNamespace,
    );
    const spec = (claimObj?.spec as Record<string, unknown>) ?? {};
    const warmPoolRef = (spec.warmPoolRef as Record<string, unknown>) ?? {};
    return warmPoolRef.name as string | undefined;
  }

  /** Reads a SandboxClaim, mapping a 404 to SandboxNotFoundError. */
  private async getClaim(
    claimName: string,
    namespace: string,
  ): Promise<Record<string, unknown>> {
    try {
      return (await this.customObjectsApi.getNamespacedCustomObject({
        group: CLAIM_API_GROUP,
        version: CLAIM_API_VERSION,
        namespace,
        plural: CLAIM_PLURAL_NAME,
        name: claimName,
      })) as Record<string, unknown>;
    } catch (err) {
      if (isK8s404(err)) {
        throw new SandboxNotFoundError(
          `SandboxClaim '${claimName}' not found in namespace '${namespace}'.`,
          { cause: err },
        );
      }
      throw new SandboxError(
        `Failed to get SandboxClaim '${claimName}' in namespace '${namespace}'.`,
        { cause: err },
      );
    }
  }

  /**
   * Closes the sandbox handle (if tracked) and deletes the Kubernetes resources.
   */
  async deleteSandbox(claimName: string, namespace?: string): Promise<void> {
    // An empty or "." name would DELETE the collection URL and remove every
    // claim in the namespace. Handles from getSandboxByName() have claimName "".
    if (!claimName || !isValidDNSSubdomain(claimName)) {
      return;
    }
    const ns = namespace || this.defaultNamespace;
    const key = `${ns}/${claimName}`;

    const sandbox = this.registry.get(key);
    this.registry.delete(key);
    this.namedClaims.delete(key);

    if (sandbox) {
      await sandbox.close();
    } else {
      // Not tracked locally; delete the claim directly
      try {
        await this.customObjectsApi.deleteNamespacedCustomObject({
          group: CLAIM_API_GROUP,
          version: CLAIM_API_VERSION,
          namespace: ns,
          plural: CLAIM_PLURAL_NAME,
          name: claimName,
        });
      } catch (err: unknown) {
        if (!isK8s404(err)) {
          throw err;
        }
      }
    }
  }

  /**
   * Closes and deletes all tracked sandboxes, including the ones still being
   * created and caller-named ones. Best-effort.
   */
  async deleteAll(): Promise<void> {
    await this.sweep(false);
  }

  /**
   * What auto-cleanup runs: like {@link deleteAll}, but a caller-named claim is
   * only released locally and stays in the cluster.
   */
  private async releaseOnExit(): Promise<void> {
    await this.sweep(true);
  }

  private async sweep(keepNamed: boolean): Promise<void> {
    const isKept = (key: string) => keepNamed && this.namedClaims.has(key);
    const snapshot = new Map(this.registry);
    this.registry.clear();

    // Sweep in-flight createSandbox() calls too: their claim is not in the
    // registry yet, so closing handles alone would leave a Sandbox running
    // for a claim nobody holds. Deleting the claim also unblocks the pending
    // create, which fails once its watch observes the deletion.
    // The in-flight promise is captured here, not after the deletions below: a
    // create that finishes mid-sweep drops its own {@link attaching} entry, and
    // looking it up later would miss exactly the handle that needs discarding.
    const pending = [...this.provisioning]
      .filter((key) => !isKept(key))
      .map((key) => ({ key, inFlight: this.attaching.get(key) }));
    for (const { key } of pending) {
      this.cancelledProvisions.add(key);
    }

    const results = await Promise.allSettled([
      ...[...snapshot].map(([key, sandbox]) =>
        isKept(key) ? sandbox.closeLocal() : sandbox.close(),
      ),
      ...pending.map(({ key }) => this.deleteProvisioningClaim(key)),
    ]);
    for (const key of [...snapshot.keys(), ...pending.map((p) => p.key)]) {
      if (!isKept(key)) {
        this.namedClaims.delete(key);
      }
    }

    for (const result of results) {
      if (result.status === "rejected") {
        this.logger.error(`Cleanup failed: ${result.reason}`);
      }
    }

    // Wait for the swept creates to unwind so callers (and the signal handler)
    // do not return while a handle is still being built. A create that resolves
    // anyway raced the sweep: its claim is gone, so drop the handle it
    // registered and end its lifecycle span locally.
    await raceWithTimeout(
      Promise.allSettled(
        pending.map(async ({ key, inFlight }) => {
          const sandbox = await inFlight;
          if (sandbox) {
            this.registry.delete(key);
            await sandbox.closeLocal();
          }
        }),
      ).then(() => undefined),
      CLEANUP_TIMEOUT_MS,
      () => undefined,
    );
  }

  /**
   * Deletes the SandboxClaim of an in-flight createSandbox() directly: no
   * handle exists yet, so there is nothing to close.
   */
  private async deleteProvisioningClaim(key: string): Promise<void> {
    const slashIdx = key.indexOf("/");
    const namespace = key.slice(0, slashIdx);
    const name = key.slice(slashIdx + 1);
    try {
      await raceWithTimeout(
        this.customObjectsApi.deleteNamespacedCustomObject({
          group: CLAIM_API_GROUP,
          version: CLAIM_API_VERSION,
          namespace,
          plural: CLAIM_PLURAL_NAME,
          name,
        }),
        CLEANUP_TIMEOUT_MS,
        () => {
          throw new SandboxError(
            `SandboxClaim cleanup timed out after ${CLEANUP_TIMEOUT_MS}ms`,
          );
        },
      );
    } catch (err) {
      // The claim may not have reached the apiserver yet; provisionSandbox()
      // deletes it on the cancellation it observes after the create returns.
      if (!isK8s404(err)) {
        throw err;
      }
    }
  }

  /**
   * Registers SIGINT, SIGTERM, and beforeExit handlers to call deleteAll().
   * Returns a function that unregisters the handlers.
   * Idempotent: subsequent calls return a no-op until the returned stop function is called.
   *
   * Signal handling is process-wide, so every client with auto-cleanup enabled
   * shares one set of handlers (see {@link autoCleanupClients}).
   */
  enableAutoCleanup(): () => void {
    if (this.autoCleanupActive) {
      return () => {};
    }
    this.autoCleanupActive = true;
    SandboxClient.autoCleanupClients.add(this);
    SandboxClient.installAutoCleanupHandlers();

    let stopped = false;
    return () => {
      // Guard against a stale stop function from a previous enable/stop cycle
      // unregistering the client all over again.
      if (stopped) {
        return;
      }
      stopped = true;
      this.autoCleanupActive = false;
      SandboxClient.autoCleanupClients.delete(this);
      if (SandboxClient.autoCleanupClients.size === 0) {
        SandboxClient.removeAutoCleanupHandlers();
      }
    };
  }

  /**
   * Clients with auto-cleanup enabled in this process. The handlers below run
   * deleteAll() for all of them and re-raise the signal exactly once, because a
   * per-client handler that re-raised after its own cleanup would terminate the
   * process while another client was still deleting its sandboxes.
   */
  private static readonly autoCleanupClients: Set<SandboxClient> = new Set();

  private static autoCleanupHandlers: {
    beforeExit: () => void;
    signal: (signal: NodeJS.Signals) => void;
  } | null = null;

  private static installAutoCleanupHandlers(): void {
    if (SandboxClient.autoCleanupHandlers) {
      return;
    }

    const beforeExit = () => {
      void SandboxClient.cleanupAllClients();
    };

    const signal = (sig: NodeJS.Signals) => {
      SandboxClient.removeAutoCleanupHandlers();
      const clients = [...SandboxClient.autoCleanupClients];
      SandboxClient.autoCleanupClients.clear();
      for (const client of clients) {
        client.autoCleanupActive = false;
      }
      void Promise.allSettled(
        clients.map((client) => client.releaseOnExit()),
      ).finally(() => {
        // Re-raise so the default handler terminates the process, now that
        // every client is done deleting.
        process.kill(process.pid, sig);
      });
    };

    SandboxClient.autoCleanupHandlers = { beforeExit, signal };
    process.on("beforeExit", beforeExit);
    process.on("SIGINT", signal);
    process.on("SIGTERM", signal);
  }

  private static removeAutoCleanupHandlers(): void {
    const handlers = SandboxClient.autoCleanupHandlers;
    if (!handlers) {
      return;
    }
    process.off("beforeExit", handlers.beforeExit);
    process.off("SIGINT", handlers.signal);
    process.off("SIGTERM", handlers.signal);
    SandboxClient.autoCleanupHandlers = null;
  }

  private static async cleanupAllClients(): Promise<void> {
    await Promise.allSettled(
      [...SandboxClient.autoCleanupClients].map((client) =>
        client.releaseOnExit(),
      ),
    );
  }

  async [Symbol.asyncDispose](): Promise<void> {
    await this.deleteAll();
  }

  // -------------------------------------------------------------------------
  // Private: Kubernetes provisioning helpers
  // -------------------------------------------------------------------------

  private async ensureTracer(): Promise<void> {
    if (this.tracerInitialized || !this.enableTracing) return;
    await initializeTracer(this.traceServiceName, this.logger);
    this.tracerInitialized = true;
  }

  /**
   * Returns the client-wide MetricsManager, loading the global OpenTelemetry
   * metrics API once. Unlike tracing, metrics need no opt-in: without
   * `@opentelemetry/api` or a registered MeterProvider the histograms are
   * no-ops.
   */
  private ensureMetrics(): Promise<MetricsManager> {
    if (!this.metricsManagerPromise) {
      this.metricsManagerPromise = MetricsManager.create(
        this.traceServiceName,
        this.logger,
      );
    }
    return this.metricsManagerPromise;
  }

  /**
   * Starts a per-sandbox lifecycle span when tracing is enabled. The handle
   * ends the span when it closes, so a caller that fails before building one
   * must end it itself.
   */
  private async beginSandboxTracing(): Promise<{
    sandboxTracingManager: TracerManager | null;
    sandboxTracer: Tracer | null;
  }> {
    await this.ensureTracer();
    if (!this.enableTracing) {
      return { sandboxTracingManager: null, sandboxTracer: null };
    }
    const sandboxTracingManager = new TracerManager(this.traceServiceName);
    sandboxTracingManager.startLifecycleSpan();
    return {
      sandboxTracingManager,
      sandboxTracer: sandboxTracingManager.tracer,
    };
  }

  private sandboxInit(
    claimName: string,
    namespace: string,
    ready: ReadySandbox,
    tracingManager: TracerManager | null,
    metricsManager: MetricsManager,
  ): SandboxInit {
    return {
      claimName,
      claimUid: claimName ? ready.claimOwnerUid : undefined,
      sandboxName: ready.sandboxName,
      sandboxUid: ready.sandboxUid,
      podName: ready.podName,
      podIP: ready.podIP,
      serviceFQDN: ready.serviceFQDN,
      namespace,
      customObjectsApi: this.customObjectsApi,
      kubeConfig: this.kubeConfig,
      checkKubeConfigContext: this.checkKubeConfigContext,
      sandboxdOptions: this.sandboxdOptions,
      tracingManager,
      traceServiceName: this.traceServiceName,
      metricsManager,
      logger: this.logger,
    };
  }

  /**
   * Waits for the Sandbox to become Ready. Fails here rather than on the first
   * files/commands call when the connectivity mode needs an in-cluster address
   * the Sandbox lacks, the same point at which the Go client's Open() fails.
   */
  private async awaitReadySandbox(
    sandboxName: string,
    namespace: string,
    timeoutMs: number,
  ): Promise<ReadySandbox> {
    const ready = await this.watchForSandboxReady(
      sandboxName,
      namespace,
      timeoutMs,
    );
    const connectivity = this.sandboxdOptions.connectivity;
    if (
      connectivity === "in-cluster-service" ||
      connectivity === "in-cluster-pod-ip"
    ) {
      resolveInClusterHost(connectivity, ready.podIP, ready.serviceFQDN);
    }
    return ready;
  }

  private async createClaim(
    claimName: string,
    warmpool: string,
    namespace: string,
    labels?: Record<string, string>,
    traceContextStr: string = "",
    tracer: Tracer | null = null,
    parentContext?: unknown,
    specExtras: ClaimSpecExtras = {},
  ): Promise<Record<string, unknown> | undefined> {
    if (labels) {
      validateLabels(labels);
    }

    const fn = async () => {
      const span = getCurrentSpan();
      if (span.isRecording()) {
        span.setAttribute("sandbox.claim.name", claimName);
      }

      const annotations: Record<string, string> = {};
      if (traceContextStr) {
        annotations["opentelemetry.io/trace-context"] = traceContextStr;
      }

      const manifest: Record<string, unknown> = {
        apiVersion: `${CLAIM_API_GROUP}/${CLAIM_API_VERSION}`,
        kind: "SandboxClaim",
        metadata: {
          name: claimName,
          namespace,
          annotations,
          ...(labels ? { labels } : {}),
        },
        spec: {
          warmPoolRef: { name: warmpool },
          ...specExtras,
        },
      };

      this.logger.info(
        `Creating SandboxClaim '${claimName}' ` +
          `in namespace '${namespace}' ` +
          `using warm pool '${warmpool}'...`,
      );

      return (await this.customObjectsApi.createNamespacedCustomObject({
        group: CLAIM_API_GROUP,
        version: CLAIM_API_VERSION,
        namespace,
        plural: CLAIM_PLURAL_NAME,
        body: manifest,
      })) as Record<string, unknown> | undefined;
    };

    return withSpan(
      tracer,
      this.traceServiceName,
      "create_claim",
      fn,
      parentContext,
    );
  }

  /**
   * Runs a single watch pass for a SandboxClaim.
   * Returns a WatchPassResult — never rejects (errors are wrapped in the result).
   * A "closed" result means done(null): the caller should re-list and re-watch.
   */
  private watchClaimOnce(
    claimName: string,
    namespace: string,
    remainingMs: number,
    resourceVersion?: string,
    expectedUid?: string,
  ): Promise<WatchPassResult<ResolvedClaimSandbox>> {
    return new Promise<WatchPassResult<ResolvedClaimSandbox>>((resolve) => {
      const watcher = new k8s.Watch(this.kubeConfig);
      let abortController: AbortController | undefined;
      let settled = false;

      // When the remaining budget expires, treat it as a clean close so the
      // outer loop can re-check the deadline and throw SandboxTimeoutError.
      const timer = setTimeout(() => {
        if (!settled) {
          settled = true;
          try {
            abortController?.abort();
          } catch {
            // ignore
          }
          resolve({ type: "closed" });
        }
      }, remainingMs);

      const settle = (result: WatchPassResult<ResolvedClaimSandbox>) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        try {
          abortController?.abort();
        } catch {
          // ignore
        }
        resolve(result);
      };

      watcher
        .watch(
          `/apis/${CLAIM_API_GROUP}/${CLAIM_API_VERSION}/namespaces/${namespace}/${CLAIM_PLURAL_NAME}`,
          // Start from the resourceVersion the preceding GET observed so no
          // update between that GET and the watch being established is missed.
          { fieldSelector: `metadata.name=${claimName}`, resourceVersion },
          (type: string, obj: Record<string, unknown>) => {
            if (type === "ERROR") {
              // The apiserver reports a stale/compacted resourceVersion as an
              // ERROR event (typically 410 Gone). Treat it as a clean close so
              // the caller re-GETs and restarts from a fresh version.
              settle({ type: "closed" });
              return;
            }
            if (type === "ADDED" || type === "MODIFIED") {
              const status = (obj.status as Record<string, unknown>) ?? {};
              try {
                assertClaimUid(obj, claimName, expectedUid);
                inspectClaimConditions(readConditions(obj));
              } catch (err) {
                settle({
                  type: "error",
                  error: err instanceof Error ? err : new Error(String(err)),
                });
                return;
              }
              const sandboxStatus =
                (status.sandbox as Record<string, unknown>) ?? {};
              const name = sandboxStatus.name as string | undefined;
              if (name) {
                this.logger.info(
                  `Resolved sandbox name '${name}' from claim status.`,
                );
                settle({
                  type: "resolved",
                  value: { sandboxName: name, claimUid: readUid(obj) },
                });
              }
            } else if (type === "DELETED") {
              settle({
                type: "error",
                error: new SandboxMetadataError(
                  `SandboxClaim '${claimName}' was deleted while waiting for it to be resolved.`,
                ),
              });
            }
          },
          (err) => {
            if (isWatchCleanClose(err)) {
              // Clean close (done(null) / AbortError / 30s TimeoutError / 410
              // Gone): the outer loop re-GETs and re-watches until the deadline.
              settle({ type: "closed" });
            } else {
              settle({
                type: "error",
                error: err instanceof Error ? err : new Error(String(err)),
              });
            }
          },
        )
        .then((ac) => {
          if (settled) {
            ac.abort();
          } else {
            abortController = ac;
          }
        })
        .catch((err: unknown) => {
          settle({
            type: "error",
            error: err instanceof Error ? err : new Error(String(err)),
          });
        });
    });
  }

  /**
   * Resolves the actual Sandbox name from a SandboxClaim's status.
   * Uses an initial GET followed by repeated watch passes with re-list on clean close,
   * mirroring the Go client's loop pattern.
   */
  private async resolveSandboxName(
    claimName: string,
    namespace: string,
    timeoutMs: number,
    expectedUid?: string,
  ): Promise<ResolvedClaimSandbox> {
    this.logger.info(`Resolving sandbox name from claim '${claimName}'...`);

    const deadline = Date.now() + timeoutMs;
    let backoffMs = 100;
    const MAX_BACKOFF_MS = 5_000;

    while (true) {
      // Re-list: check if claim is already resolved (initial GET or re-list after clean close).
      let fetchedClaim: unknown;
      try {
        fetchedClaim = await this.customObjectsApi.getNamespacedCustomObject({
          group: CLAIM_API_GROUP,
          version: CLAIM_API_VERSION,
          namespace,
          plural: CLAIM_PLURAL_NAME,
          name: claimName,
        });
      } catch (err) {
        // 404 means the claim is gone — fail immediately, do not fall through to watch.
        if (isK8s404(err)) {
          throw new SandboxNotFoundError(
            `SandboxClaim '${claimName}' not found in namespace '${namespace}'.`,
            { cause: err },
          );
        }
        // Non-404 (transient network error, etc.) — fall through to watch.
      }

      // resourceVersion from the GET (if any) so the watch resumes exactly
      // where the GET left off and no interim update is dropped.
      let resourceVersion: string | undefined;
      if (fetchedClaim !== undefined) {
        const claimObj = fetchedClaim as Record<string, unknown>;
        assertClaimUid(claimObj, claimName, expectedUid);
        const metadata = (claimObj?.metadata as Record<string, unknown>) ?? {};
        resourceVersion = metadata.resourceVersion as string | undefined;
        const status = (claimObj?.status as Record<string, unknown>) ?? {};
        inspectClaimConditions(readConditions(claimObj)); // throws SandboxTemplateNotFoundError / SandboxWarmPoolNotFoundError / SandboxClaimFailedError
        const sandboxStatus = (status.sandbox as Record<string, unknown>) ?? {};
        const name = sandboxStatus.name as string | undefined;
        if (name) {
          this.logger.info(
            `Resolved sandbox name '${name}' from claim status (GET).`,
          );
          return { sandboxName: name, claimUid: readUid(claimObj) };
        }
      }

      const remaining = deadline - Date.now();
      if (remaining <= 0) {
        throw new SandboxTimeoutError(
          `Sandbox claim '${claimName}' did not resolve within ${Math.floor(timeoutMs / 1000)} seconds.`,
        );
      }

      // Single watch pass.
      const result = await this.watchClaimOnce(
        claimName,
        namespace,
        remaining,
        resourceVersion,
        expectedUid,
      );
      if (result.type === "resolved") {
        return result.value;
      }
      if (result.type === "error") {
        throw result.error;
      }

      // result.type === "closed": done(null) — re-list.
      const remainingAfterWatch = deadline - Date.now();
      if (remainingAfterWatch <= 0) {
        throw new SandboxTimeoutError(
          `Sandbox claim '${claimName}' did not resolve within ${Math.floor(timeoutMs / 1000)} seconds.`,
        );
      }
      this.logger.info(
        `Claim watch closed cleanly; re-listing after backoff (${backoffMs}ms)...`,
      );
      await new Promise<void>((r) =>
        setTimeout(r, Math.min(backoffMs, remainingAfterWatch)),
      );
      backoffMs = Math.min(backoffMs * 2, MAX_BACKOFF_MS);
    }
  }

  private logPodNameSource(ready: ReadySandbox): void {
    if (ready.podNameFromAnnotation) {
      this.logger.info(`Found pod name from annotation: ${ready.podName}`);
    }
  }

  /**
   * Runs a single watch pass for a Sandbox resource.
   * Returns a WatchPassResult — never rejects (errors are wrapped in the result).
   * A "closed" result means done(null): the caller should re-list and re-watch.
   */
  private watchSandboxOnce(
    sandboxName: string,
    namespace: string,
    remainingMs: number,
    resourceVersion?: string,
  ): Promise<WatchPassResult<ReadySandbox>> {
    return new Promise((resolve) => {
      const watcher = new k8s.Watch(this.kubeConfig);
      let abortController: AbortController | undefined;
      let settled = false;

      const timer = setTimeout(() => {
        if (!settled) {
          settled = true;
          try {
            abortController?.abort();
          } catch {
            // ignore
          }
          resolve({ type: "closed" });
        }
      }, remainingMs);

      const settle = (result: WatchPassResult<ReadySandbox>) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        try {
          abortController?.abort();
        } catch {
          // ignore
        }
        resolve(result);
      };

      watcher
        .watch(
          `/apis/${SANDBOX_API_GROUP}/${SANDBOX_API_VERSION}/namespaces/${namespace}/${SANDBOX_PLURAL_NAME}`,
          // Start from the resourceVersion the preceding GET observed so a
          // readiness transition between that GET and the watch is not missed.
          { fieldSelector: `metadata.name=${sandboxName}`, resourceVersion },
          (type: string, obj: Record<string, unknown>) => {
            if (type === "ERROR") {
              // Stale/compacted resourceVersion (typically 410 Gone) → clean
              // close so the caller re-GETs and restarts from a fresh version.
              settle({ type: "closed" });
              return;
            }
            if (type === "ADDED" || type === "MODIFIED") {
              const ready = readReadySandbox(obj);
              if (ready === "unnamed") {
                settle({
                  type: "error",
                  error: new SandboxMetadataError(
                    "Could not determine sandbox name from sandbox object.",
                  ),
                });
                return;
              }
              if (ready) {
                this.logger.info(`Sandbox ${ready.sandboxName} is ready.`);
                this.logPodNameSource(ready);
                settle({ type: "resolved", value: ready });
              }
            } else if (type === "DELETED") {
              settle({
                type: "error",
                error: new SandboxNotFoundError(
                  `Sandbox '${sandboxName}' was deleted while waiting for it to become ready.`,
                ),
              });
            }
          },
          (err) => {
            if (isWatchCleanClose(err)) {
              // Clean close (done(null) / AbortError / 30s TimeoutError / 410
              // Gone): the outer loop re-GETs and re-watches until the deadline.
              settle({ type: "closed" });
            } else {
              settle({
                type: "error",
                error: err instanceof Error ? err : new Error(String(err)),
              });
            }
          },
        )
        .then((ac) => {
          if (settled) {
            ac.abort();
          } else {
            abortController = ac;
          }
        })
        .catch((err: unknown) => {
          settle({
            type: "error",
            error: err instanceof Error ? err : new Error(String(err)),
          });
        });
    });
  }

  /** False when an in-cluster mode has no address to dial for this handle. */
  private hasConnectionAddress(sandbox: Sandbox): boolean {
    const { connectivity } = this.sandboxdOptions;
    if (
      connectivity === "port-forward" ||
      connectivity === "router-port-forward"
    ) {
      return true;
    }
    try {
      resolveInClusterHost(connectivity, sandbox.podIP, sandbox.serviceFQDN);
      return true;
    } catch {
      return false;
    }
  }

  /**
   * Reads a Sandbox's current connection details without waiting for Ready,
   * so getSandbox() can confirm the Sandbox exists the way Python does.
   */
  private async getSandboxSnapshot(
    sandboxName: string,
    namespace: string,
  ): Promise<ReadySandbox> {
    let obj: unknown;
    try {
      obj = await this.customObjectsApi.getNamespacedCustomObject({
        group: SANDBOX_API_GROUP,
        version: SANDBOX_API_VERSION,
        namespace,
        plural: SANDBOX_PLURAL_NAME,
        name: sandboxName,
      });
    } catch (err) {
      if (isK8s404(err)) {
        throw new SandboxNotFoundError(
          `Sandbox '${sandboxName}' not found in namespace '${namespace}'.`,
          { cause: err },
        );
      }
      throw new SandboxError(
        `Failed to get Sandbox '${sandboxName}' in namespace '${namespace}'.`,
        { cause: err },
      );
    }
    const snapshot = readSandbox(obj as Record<string, unknown>);
    if (snapshot === "unnamed") {
      throw new SandboxMetadataError(
        "Could not determine sandbox name from sandbox object.",
      );
    }
    return snapshot;
  }

  /**
   * Watches a Sandbox resource until it becomes Ready.
   * Uses an initial GET followed by repeated watch passes with re-list on clean close,
   * mirroring the Go client's loop pattern.
   */
  private async watchForSandboxReady(
    sandboxName: string,
    namespace: string,
    timeoutMs: number,
  ): Promise<ReadySandbox> {
    this.logger.info("Watching for Sandbox to become ready...");

    const deadline = Date.now() + timeoutMs;
    let backoffMs = 100;
    const MAX_BACKOFF_MS = 5_000;

    let resourceVersion: string | undefined;
    while (true) {
      // Re-list: check if sandbox is already Ready (initial GET or re-list after clean close).
      try {
        const existing = await this.customObjectsApi.getNamespacedCustomObject({
          group: SANDBOX_API_GROUP,
          version: SANDBOX_API_VERSION,
          namespace,
          plural: SANDBOX_PLURAL_NAME,
          name: sandboxName,
        });
        const obj = existing as Record<string, unknown>;
        const objMetadata = (obj?.metadata as Record<string, unknown>) ?? {};
        resourceVersion = objMetadata.resourceVersion as string | undefined;
        const ready = readReadySandbox(obj);
        if (ready && ready !== "unnamed") {
          this.logger.info(
            `Sandbox ${ready.sandboxName} is already ready (GET).`,
          );
          this.logPodNameSource(ready);
          return ready;
        }
      } catch {
        // Sandbox may not exist yet or transient error — fall through to watch.
      }

      const remaining = deadline - Date.now();
      if (remaining <= 0) {
        throw new SandboxTimeoutError(
          `Sandbox '${sandboxName}' did not become ready within ${Math.floor(timeoutMs / 1000)} seconds.`,
        );
      }

      // Single watch pass.
      const result = await this.watchSandboxOnce(
        sandboxName,
        namespace,
        remaining,
        resourceVersion,
      );
      if (result.type === "resolved") {
        return result.value;
      }
      if (result.type === "error") {
        throw result.error;
      }

      // result.type === "closed": done(null) — re-list.
      const remainingAfterWatch = deadline - Date.now();
      if (remainingAfterWatch <= 0) {
        throw new SandboxTimeoutError(
          `Sandbox '${sandboxName}' did not become ready within ${Math.floor(timeoutMs / 1000)} seconds.`,
        );
      }
      this.logger.info(
        `Sandbox watch closed cleanly; re-listing after backoff (${backoffMs}ms)...`,
      );
      await new Promise<void>((r) =>
        setTimeout(r, Math.min(backoffMs, remainingAfterWatch)),
      );
      backoffMs = Math.min(backoffMs * 2, MAX_BACKOFF_MS);
    }
  }

  private async waitForSandboxReady(
    claimName: string,
    namespace: string,
    totalTimeoutMs: number,
    tracer: Tracer | null = null,
    parentContext?: unknown,
    resolveTimeoutMs = totalTimeoutMs,
    waitForReady = true,
    expectedUid?: string,
  ): Promise<ReadySandbox> {
    const fn = async () => {
      const startTime = Date.now();

      // Step 1: Resolve actual sandbox name from claim status
      const { sandboxName, claimUid } = await this.resolveSandboxName(
        claimName,
        namespace,
        Math.min(resolveTimeoutMs, totalTimeoutMs),
        expectedUid,
      );

      let ready: ReadySandbox;
      if (!waitForReady) {
        // The in-cluster address check below is skipped too: a Sandbox that is
        // not Ready may not have its pod IP or Service yet.
        ready = await this.getSandboxSnapshot(sandboxName, namespace);
      } else {
        const remainingMs = totalTimeoutMs - (Date.now() - startTime);
        if (remainingMs <= 0) {
          throw new SandboxTimeoutError(
            `Sandbox name resolution for claim '${claimName}' consumed the entire timeout budget.`,
          );
        }
        ready = await this.awaitReadySandbox(
          sandboxName,
          namespace,
          remainingMs,
        );
      }
      if (claimUid && ready.claimOwnerUid !== claimUid) {
        throw new SandboxNotFoundError(
          `Sandbox '${sandboxName}' is not controlled by SandboxClaim '${claimName}'.`,
        );
      }
      return { ...ready, sandboxName, claimOwnerUid: claimUid };
    };

    return withSpan(
      tracer,
      this.traceServiceName,
      "wait_for_sandbox_ready",
      fn,
      parentContext,
    );
  }
}
