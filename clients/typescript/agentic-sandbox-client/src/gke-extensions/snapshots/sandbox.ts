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
import type { SandboxCommands } from "../../commands.js";
import {
  LifecycleBusyError,
  RestoreVerificationError,
  SandboxClosedError,
  SandboxError,
  SandboxTimeoutError,
  SnapshotNotFoundError,
  SnapshotNotSuspendedError,
} from "../../exceptions.js";
import type { SandboxFiles } from "../../files.js";
import { defaultLogger } from "../../logger.js";
import { raceWithTimeout, type Sandbox } from "../../sandbox.js";
import type {
  Logger,
  RuntimeCallOptions,
  SandboxHealth,
  SandboxMetadata,
  SandboxStatus,
} from "../../types.js";
import type { SandboxWatcher } from "../../watcher.js";
import { SnapshotEngine } from "./engine.js";
import { resolveNameHash, resolvePodName } from "./identity.js";
import {
  type RestoreResult,
  SNAPSHOT_CLEANUP_BUDGET_MS,
  type Snapshot,
  type SnapshotCallOptions,
  type SnapshotSuspendOptions,
} from "./types.js";
import {
  checkBudget,
  checkPodRestored,
  clearRestoreAnnotationIf,
  patchRestoreAnnotation,
  podRestoredFromAny,
  remainingMs,
  snapshotBudget,
  waitForRestoreAnnotation,
  waitForSnapshotReady,
} from "./wait.js";

/** @internal Construction bag for SandboxWithSnapshotSupport. */
export interface SnapshotSupportDeps {
  customObjectsApi: k8s.CustomObjectsApi;
  kubeConfig: k8s.KubeConfig;
  logger?: Logger;
  engine?: SnapshotEngine;
  onClosed?: () => void;
  /** Shared across wrappers of the same claim so pins cannot interleave. */
  lifecycleState?: { busy: boolean };
  /** Verified claim UID at attach time; guards the restore pin against replacement. */
  claimUID?: string;
}

/**
 * Adds GKE snapshot semantics to a core SDK sandbox handle. The core handle
 * keeps files/commands/watcher; suspend, resume, restore, and close gain
 * snapshot behavior.
 */
export class SandboxWithSnapshotSupport {
  /** The wrapped core SDK handle. */
  readonly core: Sandbox;

  private readonly api: k8s.CustomObjectsApi;
  private readonly coreV1: k8s.CoreV1Api;
  private readonly logger: Logger;
  private readonly engine: SnapshotEngine;
  private readonly onClosed?: () => void;
  // Rejects concurrent suspend/resume/restore: their annotation and snapshot
  // steps run outside the core SDK's lifecycle serialization. Wrappers of the
  // same claim share this state so their pins cannot interleave.
  private readonly lifecycle: { busy: boolean };
  private readonly attachedClaimUID?: string;
  private released = false;
  // Aborts wrapper-scoped work (snapshot submission) on release; the shared
  // engine stays open for an active reattachment.
  private readonly releaseController = new AbortController();

  constructor(core: Sandbox, deps: SnapshotSupportDeps) {
    this.core = core;
    this.api = deps.customObjectsApi;
    this.coreV1 = deps.kubeConfig.makeApiClient(k8s.CoreV1Api);
    this.logger = deps.logger ?? defaultLogger;
    this.lifecycle = deps.lifecycleState ?? { busy: false };
    this.attachedClaimUID = deps.claimUID;
    this.engine =
      deps.engine ??
      new SnapshotEngine({
        namespace: core.namespace,
        sandboxName: core.sandboxName,
        customObjectsApi: deps.customObjectsApi,
        kubeConfig: deps.kubeConfig,
        logger: this.logger,
      });
    this.onClosed = deps.onClosed;
  }

  /** Manual snapshot operations for this sandbox. */
  get snapshots(): SnapshotEngine {
    if (this.released) {
      throw new SandboxClosedError("Sandbox handle is closed.");
    }
    return this.engine;
  }

  get claimName(): string {
    return this.core.claimName;
  }

  get sandboxName(): string {
    return this.core.sandboxName;
  }

  get namespace(): string {
    return this.core.namespace;
  }

  get podName(): string {
    return this.core.podName;
  }

  get podIP(): string {
    return this.core.podIP;
  }

  get serviceFQDN(): string {
    return this.core.serviceFQDN;
  }

  get isActive(): boolean {
    return this.core.isActive;
  }

  get commands(): SandboxCommands {
    return this.core.commands;
  }

  get files(): SandboxFiles {
    return this.core.files;
  }

  get watcher(): SandboxWatcher {
    return this.core.watcher;
  }

  health(opts?: RuntimeCallOptions): Promise<SandboxHealth> {
    return this.core.health(opts);
  }

  metadata(opts?: RuntimeCallOptions): Promise<SandboxMetadata> {
    return this.core.metadata(opts);
  }

  status(): Promise<SandboxStatus> {
    return this.core.status();
  }

  getPodIP(): Promise<string | undefined> {
    return this.core.getPodIP();
  }

  isSuspended(): Promise<boolean> {
    return this.core.isSuspended();
  }

  closeLocal(): Promise<void> {
    // The claim stays live, but this released wrapper must not submit new
    // triggers; a reattach returns a fresh wrapper over the same engine.
    this.released = true;
    this.releaseController.abort(
      new SandboxClosedError("Sandbox handle is closed."),
    );
    return this.core.closeLocal();
  }

  /**
   * Like {@link close}, but leaves a caller-named claim in the cluster, as
   * disposing the core handle does. Its triggers are still cleaned up.
   */
  async [Symbol.asyncDispose](): Promise<void> {
    await this.release(() => this.core[Symbol.asyncDispose]());
  }

  /**
   * Snapshots the sandbox (unless snapshotBeforeSuspend is false), then
   * suspends it through the core SDK. A snapshot failure aborts before
   * operatingMode changes. An already-suspended sandbox skips the snapshot.
   * An explicit timeoutMs bounds the whole operation; by default the snapshot
   * and the suspension each get their own budget, like Go and Python.
   */
  async suspend(opts?: SnapshotSuspendOptions): Promise<void> {
    if (this.released) {
      throw new SandboxClosedError("Sandbox handle is closed.");
    }
    // A suspend overlapping a restore could terminate the pod before its
    // verification completes, so it shares the lifecycle lock.
    if (this.lifecycle.busy) {
      throw new LifecycleBusyError(
        "Another suspend, resume, or restore is in progress.",
      );
    }
    const budget =
      opts?.timeoutMs !== undefined
        ? snapshotBudget(opts, `Suspend sandbox '${this.sandboxName}'`)
        : undefined;
    this.lifecycle.busy = true;
    const signal = AbortSignal.any([
      this.releaseController.signal,
      ...(budget ? [budget.signal] : opts?.signal ? [opts.signal] : []),
    ]);
    const callOpts = (): SnapshotCallOptions =>
      budget ? { timeoutMs: remainingMs(budget.deadline), signal } : { signal };
    try {
      // A retry after a timed-out suspend must not snapshot a pod that is
      // already gone; the core suspend completes an in-flight suspension.
      if (await this.core.isSuspended()) {
        await this.core.suspend(callOpts());
        return;
      }
      if (opts?.snapshotBeforeSuspend !== false) {
        // Resolve the hash before the pod goes away: grouping needs it.
        try {
          await resolveNameHash(this.api, this.namespace, this.sandboxName);
        } catch (err) {
          throw new SandboxError(
            `Cannot suspend sandbox '${this.sandboxName}': failed to resolve the name hash.`,
            { cause: err },
          );
        }
        // closeLocal() may have run during the hash read.
        if (this.released) {
          throw new SandboxClosedError("Sandbox handle is closed.");
        }
        try {
          await this.engine.create(`suspend-${this.sandboxName}`, callOpts());
        } catch (err) {
          if (err instanceof SandboxTimeoutError) throw err;
          throw new SandboxError("Snapshot before suspend failed.", {
            cause: err,
          });
        }
      }
      await this.core.suspend(callOpts());
    } finally {
      this.lifecycle.busy = false;
      budget?.dispose();
    }
  }

  /**
   * Brings a suspended sandbox back from its latest snapshot, pinning the
   * restore target so the controller cannot pick a newer one mid-resume.
   * With no Ready snapshots it clears the target and resumes fresh. A
   * claim-less handle cannot pin, so it reports the PodRestored condition.
   */
  async resume(opts?: SnapshotCallOptions): Promise<RestoreResult> {
    if (this.released) {
      throw new SandboxClosedError("Sandbox handle is closed.");
    }
    if (this.lifecycle.busy) {
      throw new LifecycleBusyError(
        "Another suspend, resume, or restore is in progress.",
      );
    }
    // Validate the budget before taking the lock so a bad timeoutMs cannot
    // leave the flag set.
    const budget = snapshotBudget(opts, `Resume sandbox '${this.sandboxName}'`);
    this.lifecycle.busy = true;
    const callOpts = (): SnapshotCallOptions => ({
      timeoutMs: remainingMs(budget.deadline),
      signal: budget.signal,
    });
    try {
      if (!(await this.core.isSuspended())) {
        await this.core.resume(callOpts());
        return { restoredFromSnapshot: false, snapshotUID: "" };
      }
      // A claim-less handle (getSandboxByName) cannot pin a target, but the
      // controller still restores from the latest snapshot. Read PodRestored
      // rather than assuming a fresh start.
      if (!this.claimName) {
        return await this.resumeAndObserve(budget.deadline, budget.signal);
      }
      let snaps: Snapshot[];
      try {
        snaps = await this.engine.list(undefined, callOpts());
      } catch (err) {
        if (err instanceof SandboxTimeoutError) throw err;
        throw new SandboxError("Failed to list snapshots before resume.", {
          cause: err,
        });
      }
      const latest = snaps[0]?.uid ?? "";
      if (!this.attachedClaimUID) {
        throw new SandboxError(
          "Cannot pin a restore target: the attached claim identity is unverified. Call getSandbox again to re-attach.",
        );
      }
      // closeLocal() may have run during the reads above.
      if (this.released) {
        throw new SandboxClosedError("Sandbox handle is closed.");
      }
      try {
        await patchRestoreAnnotation(
          this.api,
          this.namespace,
          this.claimName,
          latest,
          budget.signal,
          this.attachedClaimUID,
        );
      } catch (err) {
        // The PATCH outcome may be unknown; best-effort removal of our value
        // so a lost response cannot leave the pin on the claim.
        if (latest) await this.clearPin(latest);
        throw err;
      }
      try {
        await waitForRestoreAnnotation(
          this.api,
          this.namespace,
          this.sandboxName,
          latest,
          budget.signal,
        );
        return await this.resumeAndVerify(
          latest,
          budget.deadline,
          budget.signal,
        );
      } finally {
        // Drop the pin on every exit after pinning so a later external
        // resume cannot restore from it.
        if (latest) await this.clearPin(latest);
      }
    } finally {
      this.lifecycle.busy = false;
      budget.dispose();
    }
  }

  /**
   * Brings a suspended sandbox back from a specific snapshot. The snapshot
   * must belong to this sandbox; a running sandbox must be suspended first
   * (the controller only restores at pod creation).
   */
  async restore(
    snapshotUID: string,
    opts?: SnapshotCallOptions,
  ): Promise<RestoreResult> {
    if (this.released) {
      throw new SandboxClosedError("Sandbox handle is closed.");
    }
    if (this.lifecycle.busy) {
      throw new LifecycleBusyError(
        "Another suspend, resume, or restore is in progress.",
      );
    }
    const budget = snapshotBudget(
      opts,
      `Restore sandbox '${this.sandboxName}'`,
    );
    this.lifecycle.busy = true;
    const callOpts = (): SnapshotCallOptions => ({
      timeoutMs: remainingMs(budget.deadline),
      signal: budget.signal,
    });
    try {
      // List NotReady snapshots too so an unfinished one reports a readiness
      // timeout rather than "not found".
      let snaps: Snapshot[];
      try {
        snaps = await this.engine.list({ includeNotReady: true }, callOpts());
      } catch (err) {
        if (err instanceof SandboxTimeoutError) throw err;
        throw new SandboxError("Failed to list snapshots before restore.", {
          cause: err,
        });
      }
      if (!snaps.some((s) => s.uid === snapshotUID)) {
        throw new SnapshotNotFoundError(
          `Snapshot '${snapshotUID}' does not belong to Sandbox '${this.sandboxName}'.`,
        );
      }
      // Check the mode before polling readiness: a running sandbox fails fast.
      if (!(await this.core.isSuspended())) {
        throw new SnapshotNotSuspendedError(
          "Suspend the sandbox before restoring.",
        );
      }
      await waitForSnapshotReady(
        this.api,
        this.namespace,
        snapshotUID,
        budget.deadline,
        budget.signal,
      );
      if (!this.claimName) {
        throw new SandboxError("Cannot restore: claim name is not set.");
      }
      if (!this.attachedClaimUID) {
        throw new SandboxError(
          "Cannot pin a restore target: the attached claim identity is unverified. Call getSandbox again to re-attach.",
        );
      }
      // closeLocal() may have run during the reads above.
      if (this.released) {
        throw new SandboxClosedError("Sandbox handle is closed.");
      }
      try {
        await patchRestoreAnnotation(
          this.api,
          this.namespace,
          this.claimName,
          snapshotUID,
          budget.signal,
          this.attachedClaimUID,
        );
      } catch (err) {
        // The PATCH outcome may be unknown; best-effort removal of our value.
        await this.clearPin(snapshotUID);
        throw err;
      }
      try {
        await waitForRestoreAnnotation(
          this.api,
          this.namespace,
          this.sandboxName,
          snapshotUID,
          budget.signal,
        );
        return await this.resumeAndVerify(
          snapshotUID,
          budget.deadline,
          budget.signal,
        );
      } finally {
        await this.clearPin(snapshotUID);
      }
    } finally {
      this.lifecycle.busy = false;
      budget.dispose();
    }
  }

  /**
   * Deletes the manual triggers this handle created, then deletes the claim
   * through the core SDK. Cleanup failures are logged, not thrown.
   */
  close(): Promise<void> {
    return this.release(() => this.core.close());
  }

  /** Cleans up this handle's triggers, then releases the core handle. */
  private async release(releaseCore: () => Promise<void>): Promise<void> {
    this.released = true;
    this.releaseController.abort(
      new SandboxClosedError("Sandbox handle is closed."),
    );
    // Cancel and drain in-flight creates so every recorded trigger is in the
    // list cleanupTriggers snapshots. The drain is bounded: a hung snapshot
    // POST must not block claim deletion.
    this.engine.beginClose();
    const drained = await this.engine.drainInflight(SNAPSHOT_CLEANUP_BUDGET_MS);
    let cleanupOk = true;
    try {
      await this.engine.cleanupTriggers({
        timeoutMs: SNAPSHOT_CLEANUP_BUDGET_MS,
      });
    } catch (err) {
      cleanupOk = false;
      this.logger.error(`Manual trigger cleanup failed before close: ${err}`);
    }
    try {
      await releaseCore();
    } finally {
      // Reattachment may reopen the engine only once the teardown settled.
      this.engine.completeTeardown();
    }
    // Evict only when creates drained and cleanup succeeded; otherwise the
    // engine keeps its records for a later client cleanup or reopen.
    if (drained && cleanupOk) this.onClosed?.();
  }

  /** Resumes through the core SDK and verifies the PodRestored condition. */
  private async resumeAndVerify(
    targetUID: string,
    deadline: number,
    signal: AbortSignal,
  ): Promise<RestoreResult> {
    await this.core.resume({ timeoutMs: remainingMs(deadline), signal });
    if (!targetUID) return { restoredFromSnapshot: false, snapshotUID: "" };
    const timeoutMessage = `Restore sandbox '${this.sandboxName}' timed out.`;
    checkBudget(deadline, signal, timeoutMessage);
    const podName = await resolvePodName(
      this.api,
      this.namespace,
      this.sandboxName,
    );
    checkBudget(deadline, signal, timeoutMessage);
    try {
      await checkPodRestored(this.coreV1, this.namespace, podName, targetUID);
    } catch (err) {
      if (err instanceof RestoreVerificationError) {
        throw new SandboxError(
          "Sandbox is running but restore verification failed.",
          { cause: err },
        );
      }
      // Pod-read failures keep their own classification.
      throw err;
    }
    // A response received after cancellation must not report success.
    checkBudget(deadline, signal, timeoutMessage);
    return { restoredFromSnapshot: true, snapshotUID: targetUID };
  }

  /**
   * Resumes through the core SDK and reports the PodRestored condition. With
   * no pinned target the restored snapshot UID is unknown, so it is empty.
   */
  private async resumeAndObserve(
    deadline: number,
    signal: AbortSignal,
  ): Promise<RestoreResult> {
    await this.core.resume({ timeoutMs: remainingMs(deadline), signal });
    const timeoutMessage = `Resume sandbox '${this.sandboxName}' timed out.`;
    checkBudget(deadline, signal, timeoutMessage);
    const podName = await resolvePodName(
      this.api,
      this.namespace,
      this.sandboxName,
    );
    checkBudget(deadline, signal, timeoutMessage);
    const restored = await podRestoredFromAny(
      this.coreV1,
      this.namespace,
      podName,
    );
    // A response received after cancellation must not report success.
    checkBudget(deadline, signal, timeoutMessage);
    return { restoredFromSnapshot: restored, snapshotUID: "" };
  }

  /**
   * Best-effort pin removal with a detached budget: the operation deadline
   * may be expired. The operation's outcome stands.
   */
  private async clearPin(uid: string): Promise<void> {
    try {
      await raceWithTimeout(
        clearRestoreAnnotationIf(this.api, this.namespace, this.claimName, uid),
        SNAPSHOT_CLEANUP_BUDGET_MS,
        () => {
          throw new SandboxError(
            `Restore annotation cleanup timed out after ${SNAPSHOT_CLEANUP_BUDGET_MS}ms`,
          );
        },
      );
    } catch (err) {
      this.logger.error(
        `Restore annotation cleanup failed for claim '${this.claimName}': ${err}`,
      );
    }
  }
}
