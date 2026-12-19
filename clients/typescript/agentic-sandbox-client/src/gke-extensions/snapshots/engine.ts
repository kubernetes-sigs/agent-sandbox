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

import * as crypto from "node:crypto";
import type * as k8s from "@kubernetes/client-node";
import { SANDBOX_NAME_HASH_LABEL } from "../../constants.js";
import {
  isK8s403,
  isK8s404,
  SandboxClosedError,
  SandboxError,
  SandboxTimeoutError,
  SnapshotNotFoundError,
  SnapshotPartialFailureError,
} from "../../exceptions.js";
import { findReadyCondition, raceWithTimeout } from "../../sandbox.js";
import type { Logger } from "../../types.js";
import { resolveNameHash, resolvePodName } from "./identity.js";
import {
  CLEANUP_RETRY_PAUSE_MS,
  CREATED_BY_ANNOTATION,
  CREATED_BY_VALUE,
  DEFAULT_SNAPSHOT_TIMEOUT_MS,
  ORIGIN_POD_ANNOTATION,
  PODSNAPSHOT_API_GROUP,
  PODSNAPSHOT_API_VERSION,
  PODSNAPSHOT_PLURAL,
  PODSNAPSHOTMANUALTRIGGER_API_KIND,
  PODSNAPSHOTMANUALTRIGGER_PLURAL,
  type Snapshot,
  type SnapshotCallOptions,
  type SnapshotFilter,
} from "./types.js";
import {
  checkBudget,
  remainingMs,
  sleepMs,
  snapshotBudget,
  waitForSnapshotDeletion,
  waitForSnapshotReady,
  waitForTrigger,
} from "./wait.js";

/** Rejects invalid date bounds before they silently widen a deletion. */
function validateFilterDates(filter?: SnapshotFilter): void {
  for (const [key, value] of [
    ["createdAfter", filter?.createdAfter],
    ["createdBefore", filter?.createdBefore],
  ] as const) {
    if (value !== undefined && !Number.isFinite(value.getTime())) {
      throw new SandboxError(`Invalid ${key}: not a valid Date.`);
    }
  }
}

/** True when the API server definitely rejected the request (4xx). */
function definiteRejection(err: unknown): boolean {
  if (typeof err === "object" && err !== null) {
    const c = err as { code?: number; statusCode?: number };
    const code = c.code ?? c.statusCode;
    return typeof code === "number" && code >= 400 && code < 500;
  }
  return false;
}

/** @internal Construction bag for SnapshotEngine. */
export interface SnapshotEngineDeps {
  namespace: string;
  sandboxName: string;
  customObjectsApi: k8s.CustomObjectsApi;
  kubeConfig: k8s.KubeConfig;
  logger: Logger;
}

/**
 * Keeps the trigger within the 63-character Kubernetes name limit: the
 * "-<timestamp>-<8 hex>" suffix takes 25 characters.
 */
export function sanitizeTriggerName(name: string, now: Date): string {
  let safe = name.toLowerCase().replaceAll("_", "-").slice(0, 38);
  // Truncation can leave a leading/trailing dot or hyphen; names must start
  // and end alphanumeric.
  safe = safe.replace(/^[-.]+/, "").replace(/[-.]+$/, "");
  if (!safe) safe = "snap";
  const pad = (n: number) => String(n).padStart(2, "0");
  const stamp =
    `${now.getUTCFullYear()}${pad(now.getUTCMonth() + 1)}${pad(now.getUTCDate())}` +
    `-${pad(now.getUTCHours())}${pad(now.getUTCMinutes())}${pad(now.getUTCSeconds())}`;
  const full = `${safe}-${stamp}-${crypto.randomBytes(4).toString("hex")}`;
  // Reject unsupported characters before the POST instead of letting the
  // API server reject the trigger name.
  if (
    full
      .split(".")
      .some((label) => !/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(label))
  ) {
    throw new SandboxError(
      `Invalid snapshot name '${name}': only alphanumerics, '-', '_', and '.' are supported.`,
    );
  }
  return full;
}

/**
 * Manages PodSnapshots for one sandbox. The SandboxWithSnapshotSupport wrapper
 * owns an engine; callers reach it through the `snapshots` property.
 */
export class SnapshotEngine {
  private readonly api: k8s.CustomObjectsApi;
  private readonly kubeConfig: k8s.KubeConfig;
  private readonly namespace: string;
  private readonly sandboxName: string;
  private readonly logger: Logger;

  private triggers: string[] = [];
  // Bumped on every record; shutdown cleanup skips engines already cleaned
  // at the current epoch, so failed batches do not retry on every idle event
  // while new records re-arm cleanup.
  private cleanupEpoch = 0;
  private cleanedEpoch = -1;
  // Submissions whose POST outcome is unknown; cleanup verifies ownership.
  private readonly ambiguous = new Set<string>();
  private closed = false;
  private teardownComplete = false;
  private readonly inflight = new Set<Promise<void>>();
  private closeController = new AbortController();

  constructor(deps: SnapshotEngineDeps) {
    this.api = deps.customObjectsApi;
    this.kubeConfig = deps.kubeConfig;
    this.namespace = deps.namespace;
    this.sandboxName = deps.sandboxName;
    this.logger = deps.logger;
  }

  /** @internal Rejects new creates and aborts in-flight ones. */
  beginClose(): void {
    this.closed = true;
    this.teardownComplete = false;
    this.closeController.abort(
      new SandboxClosedError("Snapshot engine is closing"),
    );
  }

  /** @internal True while the engine rejects new creates. */
  get isClosed(): boolean {
    return this.closed;
  }

  /** @internal True when records exist that no cleanup batch has covered. */
  hasCleanupWork(): boolean {
    return this.triggers.length > 0 && this.cleanupEpoch !== this.cleanedEpoch;
  }

  /** @internal Marks the teardown attempt settled, successfully or not. */
  completeTeardown(): void {
    this.teardownComplete = true;
  }

  /** @internal Reopen is safe only after a settled teardown, never during one. */
  canReopen(): boolean {
    return this.closed && this.teardownComplete;
  }

  /** @internal Reopens a closed engine whose claim survived a failed close. */
  reopen(): void {
    if (!this.canReopen()) return;
    this.closed = false;
    this.teardownComplete = false;
    this.closeController = new AbortController();
  }

  /**
   * @internal Resolves once in-flight creates settle, or false when the
   * bounded drain expires with creates still pending.
   */
  async drainInflight(timeoutMs?: number): Promise<boolean> {
    const all = Promise.allSettled([...this.inflight]).then(() => true);
    if (timeoutMs === undefined) return all;
    return raceWithTimeout(all, timeoutMs, () => false);
  }

  /**
   * Triggers a snapshot of the sandbox's current pod and waits for the GKE
   * controller to complete it. The returned uid names the PodSnapshot object.
   */
  async create(name: string, opts?: SnapshotCallOptions): Promise<Snapshot> {
    if (this.closed) {
      throw new SandboxClosedError("Snapshot engine is closed.");
    }
    const budget = snapshotBudget(opts, `Snapshot '${name}'`);
    const signal = AbortSignal.any([
      budget.signal,
      this.closeController.signal,
    ]);
    const run = this.doCreate(name, budget.deadline, signal).finally(
      budget.dispose,
    );
    const tracked = run.then(
      () => {},
      () => {},
    );
    this.inflight.add(tracked);
    void tracked.finally(() => this.inflight.delete(tracked));
    return run;
  }

  private async doCreate(
    name: string,
    deadline: number,
    signal: AbortSignal,
  ): Promise<Snapshot> {
    if (signal.aborted) throw signal.reason;
    const podName = await resolvePodName(
      this.api,
      this.namespace,
      this.sandboxName,
    );
    const triggerName = sanitizeTriggerName(name, new Date());
    // The pod-name read may have outlived the budget or a beginClose; do not
    // submit a trigger the caller no longer waits for.
    checkBudget(deadline, signal, `Snapshot '${name}' timed out.`);
    // Track the submission before the POST: a lost response must not leak
    // a trigger the server may have created.
    this.triggers.push(triggerName);
    this.cleanupEpoch++;
    let created: Record<string, unknown>;
    try {
      created = (await this.api.createNamespacedCustomObject({
        group: PODSNAPSHOT_API_GROUP,
        version: PODSNAPSHOT_API_VERSION,
        namespace: this.namespace,
        plural: PODSNAPSHOTMANUALTRIGGER_PLURAL,
        body: {
          apiVersion: `${PODSNAPSHOT_API_GROUP}/${PODSNAPSHOT_API_VERSION}`,
          kind: PODSNAPSHOTMANUALTRIGGER_API_KIND,
          metadata: {
            name: triggerName,
            namespace: this.namespace,
            annotations: { [CREATED_BY_ANNOTATION]: CREATED_BY_VALUE },
          },
          spec: { targetPod: podName },
        },
      })) as Record<string, unknown>;
    } catch (err) {
      if (definiteRejection(err)) {
        // The server definitely rejected the POST; nothing was created.
        this.triggers = this.triggers.filter((n) => n !== triggerName);
      } else {
        this.ambiguous.add(triggerName);
      }
      if (isK8s403(err)) {
        throw new SandboxError(
          `Failed to create trigger '${triggerName}' (check RBAC for podsnapshotmanualtriggers).`,
          { cause: err },
        );
      }
      throw new SandboxError(`Failed to create trigger '${triggerName}'.`, {
        cause: err,
      });
    }
    this.logger.info(
      `Snapshot trigger '${triggerName}' created for pod '${podName}'`,
    );
    const metadata = (created.metadata as Record<string, unknown>) ?? {};
    const snap = await waitForTrigger({
      api: this.api,
      kubeConfig: this.kubeConfig,
      namespace: this.namespace,
      name: triggerName,
      resourceVersion:
        typeof metadata.resourceVersion === "string"
          ? metadata.resourceVersion
          : undefined,
      deadline,
      signal,
    });
    // Triggered=Complete only names the PodSnapshot; wait for its Ready
    // condition so create never reports an unfinished snapshot.
    await waitForSnapshotReady(
      this.api,
      this.namespace,
      snap.uid,
      deadline,
      signal,
    );
    return { ...snap, sourcePod: podName };
  }

  /**
   * Returns the sandbox's snapshots newest first. The default filter lists
   * Ready snapshots only. The name-hash grouping survives pod recreations.
   */
  async list(
    filter?: SnapshotFilter,
    opts?: SnapshotCallOptions,
  ): Promise<Snapshot[]> {
    const budget = snapshotBudget(opts, "List snapshots");
    try {
      validateFilterDates(filter);
      // Capture the bounds now: a caller mutating its Date mid-call must not
      // widen the filter (or a bulk deletion) later.
      const afterMs = filter?.createdAfter?.getTime();
      const beforeMs = filter?.createdBefore?.getTime();
      const { deadline, signal } = budget;
      checkBudget(deadline, signal, "List snapshots timed out.");
      // Both reads share one timeout. Disposing the budget also aborts the
      // signal, so the listener never outlives this call.
      const aborted = new Promise<never>((_, reject) => {
        signal.addEventListener("abort", () => reject(signal.reason), {
          once: true,
        });
      });
      const hash = await Promise.race([
        resolveNameHash(this.api, this.namespace, this.sandboxName),
        aborted,
      ]);
      checkBudget(deadline, signal, "List snapshots timed out.");
      let items: Array<Record<string, unknown>>;
      try {
        const res = (await Promise.race([
          this.api.listNamespacedCustomObject({
            group: PODSNAPSHOT_API_GROUP,
            version: PODSNAPSHOT_API_VERSION,
            namespace: this.namespace,
            plural: PODSNAPSHOT_PLURAL,
            labelSelector: `${SANDBOX_NAME_HASH_LABEL}=${hash}`,
          }),
          aborted,
        ])) as Record<string, unknown>;
        items = (res.items as Array<Record<string, unknown>>) ?? [];
      } catch (err) {
        if (signal.aborted) throw signal.reason;
        if (err instanceof SandboxTimeoutError) throw err;
        throw new SandboxError("Failed to list PodSnapshots.", { cause: err });
      }
      checkBudget(deadline, signal, "List snapshots timed out.");
      const out: Snapshot[] = [];
      for (const obj of items) {
        const ready = findReadyCondition(obj)?.status === "True";
        if (!filter?.includeNotReady && !ready) continue;
        const metadata = (obj.metadata as Record<string, unknown>) ?? {};
        const ts = Date.parse(
          typeof metadata.creationTimestamp === "string"
            ? metadata.creationTimestamp
            : "",
        );
        const createdAt = new Date(Number.isNaN(ts) ? 0 : ts);
        if (afterMs !== undefined && createdAt.getTime() < afterMs) continue;
        if (beforeMs !== undefined && createdAt.getTime() > beforeMs) continue;
        const annotations =
          (metadata.annotations as Record<string, string>) ?? {};
        out.push({
          uid: typeof metadata.name === "string" ? metadata.name : "",
          sourcePod: annotations[ORIGIN_POD_ANNOTATION] || "Unknown",
          status: ready ? "Ready" : "NotReady",
          createdAt,
          kubernetesUID:
            typeof metadata.uid === "string" ? metadata.uid : undefined,
        });
      }
      // Stable sort keeps API-server order for equal timestamps; resume
      // picks the first element.
      out.sort((a, b) => b.createdAt.getTime() - a.createdAt.getTime());
      checkBudget(deadline, signal, "List snapshots timed out.");
      return out;
    } finally {
      budget.dispose();
    }
  }

  /**
   * Removes one of the sandbox's PodSnapshots and waits until the API server
   * confirms it is gone. An already-absent snapshot counts as deleted;
   * another sandbox's snapshot is rejected with SnapshotNotFoundError.
   */
  async delete(uid: string, opts?: SnapshotCallOptions): Promise<void> {
    const budget = snapshotBudget(opts, `Delete snapshot '${uid}'`);
    try {
      checkBudget(
        budget.deadline,
        budget.signal,
        `Delete snapshot '${uid}' timed out.`,
      );
      let obj: Record<string, unknown>;
      try {
        obj = (await this.api.getNamespacedCustomObject({
          group: PODSNAPSHOT_API_GROUP,
          version: PODSNAPSHOT_API_VERSION,
          namespace: this.namespace,
          plural: PODSNAPSHOT_PLURAL,
          name: uid,
        })) as Record<string, unknown>;
      } catch (err) {
        if (isK8s404(err)) {
          checkBudget(
            budget.deadline,
            budget.signal,
            `Delete snapshot '${uid}' timed out.`,
          );
          return;
        }
        throw new SandboxError(`Failed to read snapshot '${uid}'.`, {
          cause: err,
        });
      }
      const hash = await resolveNameHash(
        this.api,
        this.namespace,
        this.sandboxName,
      );
      const metadata = (obj.metadata as Record<string, unknown>) ?? {};
      const labels = (metadata.labels as Record<string, string>) ?? {};
      if (labels[SANDBOX_NAME_HASH_LABEL] !== hash) {
        throw new SnapshotNotFoundError(
          `Snapshot '${uid}' does not belong to Sandbox '${this.sandboxName}'.`,
        );
      }
      const objectUID =
        typeof metadata.uid === "string" ? metadata.uid : undefined;
      await this.deleteConfirmed(
        uid,
        objectUID,
        budget.deadline,
        budget.signal,
      );
    } finally {
      budget.dispose();
    }
  }

  /**
   * Deletes a snapshot already known to belong to the sandbox. The UID
   * precondition prevents deleting a same-name replacement created after
   * the membership check.
   */
  private async deleteConfirmed(
    uid: string,
    objectUID: string | undefined,
    deadline: number,
    signal: AbortSignal,
  ): Promise<void> {
    checkBudget(deadline, signal, `Delete snapshot '${uid}' timed out.`);
    try {
      await this.api.deleteNamespacedCustomObject({
        group: PODSNAPSHOT_API_GROUP,
        version: PODSNAPSHOT_API_VERSION,
        namespace: this.namespace,
        plural: PODSNAPSHOT_PLURAL,
        name: uid,
        body: objectUID ? { preconditions: { uid: objectUID } } : undefined,
      });
    } catch (err) {
      if (!isK8s404(err)) {
        throw new SandboxError(`Failed to delete snapshot '${uid}'.`, {
          cause: err,
        });
      }
    }
    await waitForSnapshotDeletion({
      api: this.api,
      kubeConfig: this.kubeConfig,
      namespace: this.namespace,
      uid,
      objectUID,
      deadline,
      signal,
    });
  }

  /**
   * Deletes the sandbox's snapshots matching the filter, including NotReady
   * ones, and returns the deleted UIDs. Per-snapshot failures are joined into
   * a SnapshotPartialFailureError so one bad object does not hide the rest.
   */
  async deleteAll(
    filter?: SnapshotFilter,
    opts?: SnapshotCallOptions,
  ): Promise<string[]> {
    // One budget covers the list and every delete.
    const budget = snapshotBudget(opts, "Delete all snapshots");
    try {
      const snaps = await this.list(
        { ...filter, includeNotReady: true },
        {
          timeoutMs: remainingMs(budget.deadline),
          signal: budget.signal,
        },
      );
      const deleted: string[] = [];
      const errors: Error[] = [];
      for (const snap of snaps) {
        try {
          // List already established membership; skip delete's re-check.
          await this.deleteConfirmed(
            snap.uid,
            snap.kubernetesUID,
            budget.deadline,
            budget.signal,
          );
          deleted.push(snap.uid);
        } catch (err) {
          errors.push(err instanceof Error ? err : new Error(String(err)));
          // Cancellation or an expired budget ends the bulk loop; the
          // remaining deletes would fail the same way.
          if (budget.signal.aborted || Date.now() >= budget.deadline) break;
        }
      }
      if (errors.length > 0) {
        throw new SnapshotPartialFailureError(
          `Partial failure: deleted ${deleted.length}/${snaps.length} snapshots. ` +
            errors.map((e) => e.message).join("; "),
          deleted,
        );
      }
      return deleted;
    } finally {
      budget.dispose();
    }
  }

  /** Removes a record and its ambiguity state together. */
  private dropRecord(name: string): void {
    this.triggers = this.triggers.filter((n) => n !== name);
    this.ambiguous.delete(name);
  }

  /** DELETE bounded by the budget and the caller's cancellation. */
  private async deleteWithBudget(
    name: string,
    deadline: number,
    signal: AbortSignal,
  ): Promise<void> {
    checkBudget(
      deadline,
      signal,
      `Trigger cleanup timed out deleting '${name}'.`,
    );
    const del = raceWithTimeout(
      this.api.deleteNamespacedCustomObject({
        group: PODSNAPSHOT_API_GROUP,
        version: PODSNAPSHOT_API_VERSION,
        namespace: this.namespace,
        plural: PODSNAPSHOTMANUALTRIGGER_PLURAL,
        name,
      }),
      remainingMs(deadline),
      () => {
        throw new SandboxTimeoutError(
          `Trigger cleanup timed out deleting '${name}'.`,
        );
      },
    );
    await new Promise<void>((resolve, reject) => {
      const onAbort = () => reject(signal.reason);
      signal.addEventListener("abort", onAbort, { once: true });
      if (signal.aborted) onAbort();
      del
        .then(resolve, reject)
        .finally(() => signal.removeEventListener("abort", onAbort));
    });
  }

  /**
   * Deletes the manual triggers this engine created, retrying transient
   * failures and reporting leftovers. Triggers recorded by a concurrent
   * create survive. The sandbox wrapper calls it before close.
   */
  async cleanupTriggers(opts?: SnapshotCallOptions): Promise<void> {
    const budget = snapshotBudget(
      opts,
      "Trigger cleanup",
      DEFAULT_SNAPSHOT_TIMEOUT_MS,
    );
    try {
      checkBudget(budget.deadline, budget.signal, "Trigger cleanup timed out.");
      const batch = [...this.triggers];
      this.cleanedEpoch = this.cleanupEpoch;
      const inBatch = new Set(batch);
      let remaining = batch;
      for (let attempt = 0; attempt < 3 && remaining.length > 0; attempt++) {
        const failed: string[] = [];
        for (const name of remaining) {
          // Another cleanup may have dropped this record meanwhile.
          if (!this.triggers.includes(name)) continue;
          // An expired budget throws out with the trigger list untouched,
          // so every recorded name stays available for a later cleanup.
          checkBudget(
            budget.deadline,
            budget.signal,
            "Trigger cleanup timed out.",
          );
          try {
            if (this.ambiguous.has(name)) {
              // Verify ownership before deleting an ambiguously created object.
              let obj: Record<string, unknown>;
              try {
                obj = (await raceWithTimeout(
                  this.api.getNamespacedCustomObject({
                    group: PODSNAPSHOT_API_GROUP,
                    version: PODSNAPSHOT_API_VERSION,
                    namespace: this.namespace,
                    plural: PODSNAPSHOTMANUALTRIGGER_PLURAL,
                    name,
                  }),
                  remainingMs(budget.deadline),
                  () => {
                    throw new SandboxTimeoutError(
                      `Trigger cleanup timed out verifying '${name}'.`,
                    );
                  },
                )) as Record<string, unknown>;
              } catch (err) {
                if (isK8s404(err)) {
                  if (this.inflight.size > 0) {
                    // A create may still land this trigger; keep it.
                    failed.push(name);
                  } else {
                    this.dropRecord(name);
                  }
                  continue;
                }
                throw err;
              }
              const meta = (obj.metadata as Record<string, unknown>) ?? {};
              const annotations =
                (meta.annotations as Record<string, string>) ?? {};
              if (annotations[CREATED_BY_ANNOTATION] !== CREATED_BY_VALUE) {
                // A definite name conflict: never adopt or delete it. Drop
                // the record and its ambiguity together so a cancelled
                // cleanup cannot retry it as an owned trigger.
                this.dropRecord(name);
                continue;
              }
            }
            await this.deleteWithBudget(name, budget.deadline, budget.signal);
            this.dropRecord(name);
          } catch (err) {
            if (isK8s404(err) && this.inflight.size === 0) {
              this.dropRecord(name);
            } else {
              if (!isK8s404(err)) {
                this.logger.error(
                  `Trigger cleanup failed for '${name}' (attempt ${attempt + 1}): ${err}`,
                );
              }
              // A 404 while a create is in flight may precede its POST
              // landing; keep the name for a later retry.
              failed.push(name);
            }
          }
        }
        remaining = failed;
        if (remaining.length > 0 && attempt < 2) {
          await sleepMs(CLEANUP_RETRY_PAUSE_MS, budget.signal);
        }
      }
      // Observe cancellation even when the last DELETE succeeded; the
      // trigger list stays untouched for a later cleanup.
      checkBudget(budget.deadline, budget.signal, "Trigger cleanup timed out.");
      // Keep failed names plus anything a concurrent create recorded after
      // the snapshot, so cleanup never drops live tracking entries.
      // Write back only records still tracked: a concurrent cleanup may
      // have dropped a name (with its ownership requirement) meanwhile.
      this.triggers = [
        ...remaining.filter((n) => this.triggers.includes(n)),
        ...this.triggers.filter((n) => !inBatch.has(n)),
      ];
      if (remaining.length > 0) {
        throw new SandboxError(
          `${remaining.length} manual triggers leaked, clean up manually: ${remaining.join(", ")}`,
        );
      }
    } finally {
      budget.dispose();
    }
  }
}
