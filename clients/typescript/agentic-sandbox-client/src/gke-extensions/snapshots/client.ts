// Copyright 2026 The Kubernetes Authors.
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

import * as k8s from "@kubernetes/client-node";
import {
  CLAIM_API_GROUP,
  CLAIM_API_VERSION,
  CLAIM_PLURAL_NAME,
  SANDBOX_API_GROUP,
  SANDBOX_API_VERSION,
  SANDBOX_PLURAL_NAME,
} from "../../constants.js";
import {
  isK8s403,
  isK8s404,
  SandboxError,
  SnapshotCRDNotInstalledError,
} from "../../exceptions.js";
import { resolveLogger } from "../../logger.js";
import type { Sandbox } from "../../sandbox.js";
import { loadDefaultKubeConfig, SandboxClient } from "../../sandbox-client.js";
import type {
  CreateSandboxOptions,
  GetSandboxByNameOptions,
  GetSandboxOptions,
  Logger,
  SandboxClientOptions,
} from "../../types.js";
import { SnapshotEngine } from "./engine.js";
import { SandboxWithSnapshotSupport } from "./sandbox.js";
import {
  PODSNAPSHOT_API_GROUP,
  PODSNAPSHOT_API_KIND,
  PODSNAPSHOT_API_VERSION,
  SNAPSHOT_CLEANUP_BUDGET_MS,
} from "./types.js";

interface CachedEngine {
  engine: SnapshotEngine;
  core: Sandbox;
  claimUID: string;
  sandboxUID: string;
  /** Shared by all wrappers of this claim so their pins cannot interleave. */
  lifecycle: { busy: boolean };
}

/**
 * Creates sandboxes with GKE snapshot support. createSandbox and getSandbox
 * return snapshot-aware handles; deleteSandbox, deleteAll, and
 * enableAutoCleanup also clean up recorded manual triggers. Other methods
 * delegate to the core SDK client unchanged.
 */
export class PodSnapshotSandboxClient {
  /** The wrapped core SDK client. */
  readonly core: SandboxClient;

  private readonly api: k8s.CustomObjectsApi;
  private readonly kubeConfig: k8s.KubeConfig;
  private readonly logger: Logger;
  private readonly defaultNamespace: string;
  private readonly engines = new Map<string, CachedEngine>();
  private readonly wrapping = new Map<
    string,
    Promise<SandboxWithSnapshotSupport>
  >();
  // Engines whose bounded drain expired with creates still pending; later
  // cleanup paths retry them so late-recorded triggers are not lost.
  private readonly retired: SnapshotEngine[] = [];
  private readonly crdCheck: Promise<void>;
  private autoCleanupActive = false;

  constructor(options: SandboxClientOptions = {}) {
    this.core = new SandboxClient(options);
    this.kubeConfig = options.kubeConfig ?? loadDefaultKubeConfig();
    this.api = this.kubeConfig.makeApiClient(k8s.CustomObjectsApi);
    this.logger = resolveLogger(options.logger, options.quiet);
    this.defaultNamespace = options.namespace ?? "default";
    this.crdCheck = this.checkCRD();
    // The check is awaited by the entry points; swallow here so an unused
    // client never raises an unhandled rejection.
    this.crdCheck.catch(() => {});
  }

  /** Creates a sandbox through the core SDK and wraps it with snapshot support. */
  async createSandbox(
    warmpool: string,
    namespace?: string,
    opts?: CreateSandboxOptions,
  ): Promise<SandboxWithSnapshotSupport> {
    await this.crdCheck;
    const core = await this.core.createSandbox(warmpool, namespace, opts);
    return this.wrap(core, namespace);
  }

  /** Re-attaches to an existing sandbox by claim name with snapshot support. */
  async getSandbox(
    claimName: string,
    namespace?: string,
    opts?: GetSandboxOptions,
  ): Promise<SandboxWithSnapshotSupport> {
    await this.crdCheck;
    const core = await this.core.getSandbox(claimName, namespace, opts);
    return this.wrap(core, namespace);
  }

  /** Returns an untracked snapshot-aware handle for a Sandbox found by name. */
  async getSandboxByName(
    sandboxName: string,
    namespace?: string,
    opts?: GetSandboxByNameOptions,
  ): Promise<SandboxWithSnapshotSupport> {
    await this.crdCheck;
    const core = await this.core.getSandboxByName(sandboxName, namespace, opts);
    return this.wrap(core, namespace);
  }

  listActiveSandboxes(): Array<{ namespace: string; claimName: string }> {
    return this.core.listActiveSandboxes();
  }

  listAllSandboxes(
    namespace?: string,
    labelSelector?: string,
  ): Promise<string[]> {
    return this.core.listAllSandboxes(namespace, labelSelector);
  }

  getSandboxClaimWarmpoolName(
    claimName: string,
    namespace?: string,
  ): Promise<string | undefined> {
    return this.core.getSandboxClaimWarmpoolName(claimName, namespace);
  }

  /** Cleans up cached manual triggers, then deletes the claim via the core SDK. */
  async deleteSandbox(claimName: string, namespace?: string): Promise<void> {
    const ns = namespace || this.defaultNamespace;
    const key = `${ns}/${claimName}`;
    const cached = this.engines.get(key);
    if (cached) await this.quiesceAndCleanup([cached.engine]);
    await this.core.deleteSandbox(claimName, ns);
    // A replacement cached meanwhile stays.
    if (this.engines.get(key) === cached) this.engines.delete(key);
  }

  /** Deletes all tracked claims, then cleans up the closed handles' triggers. */
  deleteAll(): Promise<void> {
    return this.releaseAll(() => this.core.deleteAll());
  }

  /** Runs the core cleanup, then cleans up the triggers of closed handles. */
  private async releaseAll(releaseCore: () => Promise<void>): Promise<void> {
    const covered = [...this.engines.entries()];
    await releaseCore();
    const closed: SnapshotEngine[] = [];
    for (const [key, cached] of covered) {
      // Evict only handles the core actually closed; failed closes keep
      // their engine and trigger records.
      if (this.engines.get(key) === cached && !cached.core.isActive) {
        this.engines.delete(key);
        closed.push(cached.engine);
      }
    }
    await this.quiesceAndCleanup(closed);
  }

  /**
   * Cleans up recorded manual triggers and deletes tracked sandboxes on
   * SIGINT/SIGTERM, keeping caller-owned named claims like the core client.
   * Trigger cleanup joins the core client's shared shutdown handler, which
   * awaits every participant before re-raising the signal once. Call the
   * returned function to unregister.
   */
  enableAutoCleanup(): () => void {
    if (this.autoCleanupActive) return () => {};
    this.autoCleanupActive = true;
    const unregister = SandboxClient.registerShutdownParticipant(() =>
      this.quiesceAndCleanup(
        [
          ...[...this.engines.values()].map((c) => c.engine),
          ...this.retired,
        ].filter((e) => e.hasCleanupWork()),
        false,
      ),
    );
    const coreStop = this.core.enableAutoCleanup();

    let stopped = false;
    return () => {
      // Guard against a stale stop function from a previous enable/stop
      // cycle unregistering a newer registration.
      if (stopped) return;
      stopped = true;
      this.autoCleanupActive = false;
      unregister();
      coreStop();
    };
  }

  /**
   * Like {@link deleteAll}, but leaves caller-named claims in the cluster, as
   * disposing the core client does. Their triggers are still cleaned up.
   */
  async [Symbol.asyncDispose](): Promise<void> {
    await this.releaseAll(() => this.core[Symbol.asyncDispose]());
  }

  /**
   * Single-flights wrapping per claim so concurrent attaches cannot race the
   * cache replacement and end up with uncoordinated engines and locks.
   */
  private wrap(
    core: Sandbox,
    namespace?: string,
  ): Promise<SandboxWithSnapshotSupport> {
    const ns = namespace || this.defaultNamespace;
    if (!core.claimName) return this.doWrap(core, ns);
    const key = `${ns}/${core.claimName}`;
    const inflight = this.wrapping.get(key);
    if (inflight) return inflight;
    const pending = this.doWrap(core, ns).finally(() => {
      this.wrapping.delete(key);
    });
    this.wrapping.set(key, pending);
    return pending;
  }

  /**
   * Reuses the cached engine while the claim and sandbox UIDs are unchanged,
   * so recorded triggers survive getSandbox re-attaches. A changed identity
   * gets fresh cleanup state.
   */
  private async doWrap(
    core: Sandbox,
    ns: string,
  ): Promise<SandboxWithSnapshotSupport> {
    const key = `${ns}/${core.claimName}`;
    const { claimUID, sandboxUID, readFailed } = await this.objectUIDs(
      core,
      ns,
    );
    const prev = core.claimName ? this.engines.get(key) : undefined;
    const reuse =
      prev !== undefined &&
      claimUID !== "" &&
      prev.claimUID === claimUID &&
      prev.sandboxUID === sandboxUID;
    // Unconfirmed identity on either side keeps lifecycle exclusion so a new
    // wrapper cannot overlap the previous one's restore (Go #2607).
    const unconfirmed =
      prev !== undefined && (claimUID === "" || prev.claimUID === "");
    if (prev && !reuse && claimUID !== "" && prev.claimUID !== "") {
      // Confirmed replacement: retire the old engine's triggers before
      // dropping it. Failed identity reads stay fail-safe (fresh engine).
      await this.quiesceAndCleanup([prev.engine]);
    }
    let engine: SnapshotEngine;
    if (reuse && !prev.engine.isClosed) {
      engine = prev.engine;
    } else if (reuse && prev.engine.canReopen()) {
      // A settled failed close left the claim alive; reopen the engine and
      // take it out of retirement so unrelated cleanup cannot close it.
      prev.engine.reopen();
      const ri = this.retired.indexOf(prev.engine);
      if (ri >= 0) this.retired.splice(ri, 1);
      engine = prev.engine;
    } else {
      // Changed identity, or a teardown still in progress: fresh engine.
      engine = new SnapshotEngine({
        namespace: ns,
        sandboxName: core.sandboxName,
        customObjectsApi: this.api,
        kubeConfig: this.kubeConfig,
        logger: this.logger,
      });
    }
    const lifecycle =
      prev && (reuse || unconfirmed) ? prev.lifecycle : { busy: false };
    // Retain the verified identity only on a transient read failure; a
    // re-bound claim must not inherit it (the pin stays UID-guarded).
    const storedClaimUID =
      claimUID === "" && readFailed && prev ? prev.claimUID : claimUID;
    const storedSandboxUID =
      claimUID === "" && readFailed && prev ? prev.sandboxUID : sandboxUID;
    const onClosed = core.claimName
      ? () => {
          // Evict only this engine: a replacement stays.
          if (this.engines.get(key)?.engine === engine) {
            this.engines.delete(key);
          }
        }
      : undefined;
    if (core.claimName) {
      this.engines.set(key, {
        engine,
        core,
        claimUID: storedClaimUID,
        sandboxUID: storedSandboxUID,
        lifecycle,
      });
    }
    return new SandboxWithSnapshotSupport(core, {
      customObjectsApi: this.api,
      kubeConfig: this.kubeConfig,
      logger: this.logger,
      engine,
      onClosed,
      lifecycleState: lifecycle,
      claimUID: storedClaimUID || undefined,
    });
  }

  /**
   * Reads the claim and sandbox UIDs. readFailed marks a transient read
   * failure; a bound mismatch also yields empty UIDs but not readFailed.
   */
  private async objectUIDs(
    core: Sandbox,
    ns: string,
  ): Promise<{ claimUID: string; sandboxUID: string; readFailed: boolean }> {
    if (!core.claimName) {
      return { claimUID: "", sandboxUID: "", readFailed: false };
    }
    try {
      const claim = (await this.api.getNamespacedCustomObject({
        group: CLAIM_API_GROUP,
        version: CLAIM_API_VERSION,
        namespace: ns,
        plural: CLAIM_PLURAL_NAME,
        name: core.claimName,
      })) as Record<string, unknown>;
      const sb = (await this.api.getNamespacedCustomObject({
        group: SANDBOX_API_GROUP,
        version: SANDBOX_API_VERSION,
        namespace: ns,
        plural: SANDBOX_PLURAL_NAME,
        name: core.sandboxName,
      })) as Record<string, unknown>;
      const claimMeta = (claim.metadata as Record<string, unknown>) ?? {};
      const sbMeta = (sb.metadata as Record<string, unknown>) ?? {};
      // Bind the claim to the attached Sandbox: a replacement claim pointing
      // at a different Sandbox must not become the verified identity.
      const claimStatus = (claim.status as Record<string, unknown>) ?? {};
      const bound = (claimStatus.sandbox as Record<string, unknown>) ?? {};
      if (bound.name !== core.sandboxName) {
        return { claimUID: "", sandboxUID: "", readFailed: false };
      }
      return {
        claimUID: typeof claimMeta.uid === "string" ? claimMeta.uid : "",
        sandboxUID: typeof sbMeta.uid === "string" ? sbMeta.uid : "",
        readFailed: false,
      };
    } catch {
      return { claimUID: "", sandboxUID: "", readFailed: true };
    }
  }

  /**
   * Stops new creates, drains in-flight ones so every recorded trigger is in
   * the cleanup batch, then deletes the triggers with a detached budget.
   */
  private async quiesceAndCleanup(
    engines: SnapshotEngine[],
    includeRetired = true,
  ): Promise<void> {
    // Explicit sweeps retry all retired engines; the shutdown participant
    // passes only engines with new records so a failed batch does not retry
    // on every idle event.
    const all = includeRetired
      ? [...this.retired.splice(0, this.retired.length), ...engines]
      : engines;
    if (all.length === 0) return;
    for (const engine of all) engine.beginClose();
    const drained = await Promise.all(
      all.map((engine) => engine.drainInflight(SNAPSHOT_CLEANUP_BUDGET_MS)),
    );
    const failed = await this.cleanupTriggers(all);
    all.forEach((engine, i) => {
      engine.completeTeardown();
      // Retain engines with pending creates or unfinished cleanup so a
      // later explicit sweep can retry their records.
      if (
        (!drained[i] || failed.includes(engine)) &&
        !this.retired.includes(engine)
      ) {
        this.retired.push(engine);
      }
    });
  }

  /** Deletes triggers with a detached budget; returns engines that failed. */
  private async cleanupTriggers(
    engines: SnapshotEngine[],
  ): Promise<SnapshotEngine[]> {
    const failed: SnapshotEngine[] = [];
    await Promise.all(
      engines.map(async (engine) => {
        try {
          await engine.cleanupTriggers({
            timeoutMs: SNAPSHOT_CLEANUP_BUDGET_MS,
          });
        } catch (err) {
          failed.push(engine);
          this.logger.error(`Manual trigger cleanup failed: ${err}`);
        }
      }),
    );
    return failed;
  }

  /** Fails unless the cluster serves the PodSnapshot kind. */
  private async checkCRD(): Promise<void> {
    let resources: k8s.V1APIResourceList;
    try {
      resources = await this.api.getAPIResources({
        group: PODSNAPSHOT_API_GROUP,
        version: PODSNAPSHOT_API_VERSION,
      });
    } catch (err) {
      // A missing or forbidden group means the controller is not installed.
      if (isK8s404(err) || isK8s403(err)) {
        throw new SnapshotCRDNotInstalledError(
          "PodSnapshot CRD is not installed. Ensure the GKE Pod Snapshot Controller is running.",
          { cause: err },
        );
      }
      throw new SandboxError("Failed to discover podsnapshot resources.", {
        cause: err,
      });
    }
    if (!resources.resources?.some((r) => r.kind === PODSNAPSHOT_API_KIND)) {
      throw new SnapshotCRDNotInstalledError(
        `${PODSNAPSHOT_API_GROUP}/${PODSNAPSHOT_API_VERSION} serves no PodSnapshot kind.`,
      );
    }
  }
}
