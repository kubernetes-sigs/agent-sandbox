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
import { validateTimeoutMs } from "../../commands.js";
import {
  CLAIM_API_GROUP,
  CLAIM_API_VERSION,
  CLAIM_PLURAL_NAME,
  SANDBOX_API_GROUP,
  SANDBOX_API_VERSION,
  SANDBOX_PLURAL_NAME,
} from "../../constants.js";
import {
  isK8s401,
  isK8s403,
  isK8s404,
  isK8s409,
  isK8s422,
  RestoreVerificationError,
  SandboxError,
  SandboxNotFoundError,
  SandboxTimeoutError,
  SnapshotFailedError,
} from "../../exceptions.js";
import {
  findReadyCondition,
  isWatchCleanClose,
  raceWithTimeout,
  readConditions,
} from "../../sandbox.js";
import {
  DEFAULT_SNAPSHOT_TIMEOUT_MS,
  PODSNAPSHOT_API_GROUP,
  PODSNAPSHOT_API_VERSION,
  PODSNAPSHOT_PLURAL,
  PODSNAPSHOTMANUALTRIGGER_PLURAL,
  PROPAGATION_TIMEOUT_MS,
  RESTORE_ANNOTATION,
  SNAPSHOT_POLL_INTERVAL_MS,
  type Snapshot,
  type SnapshotCallOptions,
} from "./types.js";

/** Resolves after ms, or early when the signal aborts. */
export function sleepMs(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal?.aborted) {
      resolve();
      return;
    }
    const onAbort = () => {
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

/**
 * Builds the wait budget for one operation: a deadline, a composite signal
 * that aborts at the deadline, and a dispose that releases the timer.
 * @internal Not part of the public API.
 */
export function snapshotBudget(
  opts: SnapshotCallOptions | undefined,
  description: string,
  defaultMs: number = DEFAULT_SNAPSHOT_TIMEOUT_MS,
): { deadline: number; signal: AbortSignal; dispose: () => void } {
  const timeoutMs =
    opts?.timeoutMs === undefined
      ? defaultMs
      : validateTimeoutMs("timeoutMs", opts.timeoutMs);
  const deadline = Date.now() + timeoutMs;
  const timeout = new AbortController();
  const timer = setTimeout(() => {
    timeout.abort(
      new SandboxTimeoutError(`${description} timed out after ${timeoutMs}ms.`),
    );
  }, timeoutMs);
  const signals = [timeout.signal];
  if (opts?.signal) signals.push(opts.signal);
  return {
    deadline,
    signal: AbortSignal.any(signals),
    dispose: () => {
      clearTimeout(timer);
      timeout.abort();
    },
  };
}

/**
 * Throws the abort reason, or a timeout error once the deadline passes.
 * @internal Not part of the public API.
 */
export function checkBudget(
  deadline: number,
  signal: AbortSignal | undefined,
  timeoutMessage: string,
): void {
  if (signal?.aborted) throw signal.reason;
  if (Date.now() >= deadline) throw new SandboxTimeoutError(timeoutMessage);
}

/** Milliseconds left in the budget, at least 1 so waits stay live. */
export function remainingMs(deadline: number): number {
  return Math.max(1, deadline - Date.now());
}

/** Reports errors waiting cannot fix, so polls surface them immediately. */
function isPermanentAPIError(err: unknown): boolean {
  return isK8s403(err) || isK8s401(err);
}

/**
 * Runs one watch on a single custom resource and resolves with the first
 * result onEvent returns. Never rejects. Mirrors watchSandboxOnce.
 */
function watchResourceOnce<R>(args: {
  kubeConfig: k8s.KubeConfig;
  group: string;
  version: string;
  namespace: string;
  plural: string;
  name: string;
  resourceVersion: string | undefined;
  remainingMs: number;
  signal?: AbortSignal;
  onEvent: (type: string, obj: Record<string, unknown>) => R | undefined;
  closed: R;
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

    new k8s.Watch(args.kubeConfig)
      .watch(
        `/apis/${args.group}/${args.version}/namespaces/${args.namespace}/${args.plural}`,
        {
          fieldSelector: `metadata.name=${args.name}`,
          resourceVersion: args.resourceVersion,
        },
        (type: string, obj: Record<string, unknown>) => {
          if (type === "ERROR") {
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
 * Inspects the Triggered condition: Complete yields the snapshot, Failed or
 * Error yields SnapshotFailedError, anything else is pending (undefined).
 */
function triggerOutcome(
  obj: Record<string, unknown>,
): { snap?: Snapshot; err?: Error } | undefined {
  for (const cond of readConditions(obj)) {
    if (cond.type !== "Triggered") continue;
    if (cond.status === "True" && cond.reason === "Complete") {
      const status = (obj.status as Record<string, unknown>) ?? {};
      const created = (status.snapshotCreated as Record<string, unknown>) ?? {};
      const uid = typeof created.name === "string" ? created.name : "";
      if (!uid) {
        return {
          err: new SnapshotFailedError(
            "Snapshot trigger completed without a snapshot name.",
          ),
        };
      }
      const ts = Date.parse(cond.lastTransitionTime ?? "");
      return {
        snap: {
          uid,
          sourcePod: "",
          status: "Ready",
          createdAt: new Date(Number.isNaN(ts) ? 0 : ts),
        },
      };
    }
    if (
      cond.status === "False" &&
      (cond.reason === "Failed" || cond.reason === "Error")
    ) {
      return {
        err: new SnapshotFailedError(
          `Snapshot trigger failed: ${cond.message ?? ""}`,
        ),
      };
    }
  }
  return undefined;
}

type TriggerWatchResult =
  | { kind: "done"; snap: Snapshot }
  | { kind: "failed"; err: Error }
  | { kind: "deleted" }
  | { kind: "closed" };

/**
 * Lists and watches the trigger until its Triggered condition reports
 * completion or failure, with the core SDK's 100ms→5s relist backoff.
 */
export async function waitForTrigger(args: {
  api: k8s.CustomObjectsApi;
  kubeConfig: k8s.KubeConfig;
  namespace: string;
  name: string;
  resourceVersion: string | undefined;
  deadline: number;
  signal?: AbortSignal;
}): Promise<Snapshot> {
  const { api, kubeConfig, namespace, name, deadline, signal } = args;
  let resourceVersion = args.resourceVersion;
  let backoff = 100;
  const timeoutMessage = `Snapshot trigger '${name}' was not processed in time.`;

  for (;;) {
    checkBudget(deadline, signal, timeoutMessage);
    try {
      const list = (await api.listNamespacedCustomObject({
        group: PODSNAPSHOT_API_GROUP,
        version: PODSNAPSHOT_API_VERSION,
        namespace,
        plural: PODSNAPSHOTMANUALTRIGGER_PLURAL,
        fieldSelector: `metadata.name=${name}`,
        resourceVersion,
      })) as Record<string, unknown>;
      const items = (list.items as Array<Record<string, unknown>>) ?? [];
      for (const obj of items) {
        const metadata = (obj.metadata as Record<string, unknown>) ?? {};
        if (metadata.name !== name) continue;
        const outcome = triggerOutcome(obj);
        if (outcome?.err) throw outcome.err;
        if (outcome?.snap) return outcome.snap;
      }
      const listMeta = (list.metadata as Record<string, unknown>) ?? {};
      resourceVersion =
        typeof listMeta.resourceVersion === "string"
          ? listMeta.resourceVersion
          : undefined;
    } catch (err) {
      if (err instanceof SnapshotFailedError) throw err;
      if (isPermanentAPIError(err)) {
        throw new SandboxError(`Failed to list triggers for '${name}'.`, {
          cause: err,
        });
      }
      // Transient list failure: fall through to the watch.
    }

    const result = await watchResourceOnce<TriggerWatchResult>({
      kubeConfig,
      group: PODSNAPSHOT_API_GROUP,
      version: PODSNAPSHOT_API_VERSION,
      namespace,
      plural: PODSNAPSHOTMANUALTRIGGER_PLURAL,
      name,
      resourceVersion,
      remainingMs: remainingMs(deadline),
      signal,
      onEvent: (type, obj) => {
        if (type === "DELETED") return { kind: "deleted" };
        if (type !== "ADDED" && type !== "MODIFIED") return undefined;
        const outcome = triggerOutcome(obj);
        if (outcome?.err) return { kind: "failed", err: outcome.err };
        if (outcome?.snap) return { kind: "done", snap: outcome.snap };
        return undefined;
      },
      closed: { kind: "closed" },
      failed: (err) => ({ kind: "failed", err }),
    });
    if (result.kind === "done") return result.snap;
    if (result.kind === "deleted") {
      throw new SandboxError(
        `Snapshot trigger '${name}' was deleted before completion.`,
      );
    }
    if (result.kind === "failed") {
      if (result.err instanceof SnapshotFailedError) throw result.err;
      if (isPermanentAPIError(result.err)) {
        throw new SandboxError(`Failed to watch trigger '${name}'.`, {
          cause: result.err,
        });
      }
      // Transient watch error: relist with backoff.
    }
    resourceVersion = undefined;
    await sleepMs(backoff, signal);
    backoff = Math.min(backoff * 2, 5_000);
  }
}

/**
 * Polls until the PodSnapshot reports Ready, so callers never act on a
 * snapshot the controller has not finished storing.
 */
export async function waitForSnapshotReady(
  api: k8s.CustomObjectsApi,
  namespace: string,
  uid: string,
  deadline: number,
  signal?: AbortSignal,
): Promise<void> {
  for (;;) {
    checkBudget(
      deadline,
      signal,
      `Snapshot '${uid}' did not become ready in time.`,
    );
    try {
      const obj = (await api.getNamespacedCustomObject({
        group: PODSNAPSHOT_API_GROUP,
        version: PODSNAPSHOT_API_VERSION,
        namespace,
        plural: PODSNAPSHOT_PLURAL,
        name: uid,
      })) as Record<string, unknown>;
      if (findReadyCondition(obj)?.status === "True") return;
    } catch (err) {
      if (isPermanentAPIError(err)) {
        throw new SandboxError(`Failed to read snapshot '${uid}'.`, {
          cause: err,
        });
      }
      // Not visible yet or transient: keep polling.
    }
    await sleepMs(SNAPSHOT_POLL_INTERVAL_MS, signal);
  }
}

/**
 * Polls and watches until the PodSnapshot is gone. Each watch starts from
 * the preceding Get's resourceVersion so a deletion is never missed.
 */
export async function waitForSnapshotDeletion(args: {
  api: k8s.CustomObjectsApi;
  kubeConfig: k8s.KubeConfig;
  namespace: string;
  uid: string;
  /** Checked object UID: a same-name replacement also confirms the deletion. */
  objectUID?: string;
  deadline: number;
  signal?: AbortSignal;
}): Promise<void> {
  const { api, kubeConfig, namespace, uid, objectUID, deadline, signal } = args;
  let backoff = 100;
  const timeoutMessage = `Snapshot '${uid}' deletion was not confirmed in time.`;

  for (;;) {
    checkBudget(deadline, signal, timeoutMessage);
    let resourceVersion: string | undefined;
    try {
      const obj = (await api.getNamespacedCustomObject({
        group: PODSNAPSHOT_API_GROUP,
        version: PODSNAPSHOT_API_VERSION,
        namespace,
        plural: PODSNAPSHOT_PLURAL,
        name: uid,
      })) as Record<string, unknown>;
      const metadata = (obj.metadata as Record<string, unknown>) ?? {};
      if (objectUID !== undefined && metadata.uid !== objectUID) return;
      resourceVersion =
        typeof metadata.resourceVersion === "string"
          ? metadata.resourceVersion
          : undefined;
    } catch (err) {
      if (isK8s404(err)) return;
      if (isPermanentAPIError(err)) {
        throw new SandboxError(`Failed to get snapshot '${uid}'.`, {
          cause: err,
        });
      }
      // Retry a transient Get with backoff instead of watching unanchored.
      await sleepMs(backoff, signal);
      backoff = Math.min(backoff * 2, 5_000);
      continue;
    }

    const result = await watchResourceOnce<"gone" | "closed" | Error>({
      kubeConfig,
      group: PODSNAPSHOT_API_GROUP,
      version: PODSNAPSHOT_API_VERSION,
      namespace,
      plural: PODSNAPSHOT_PLURAL,
      name: uid,
      resourceVersion,
      remainingMs: remainingMs(deadline),
      signal,
      onEvent: (type) => {
        if (type === "DELETED") return "gone";
        return undefined;
      },
      closed: "closed",
      failed: (err) => err,
    });
    if (result === "gone") return;
    if (result instanceof Error && isPermanentAPIError(result)) {
      throw new SandboxError(`Failed to watch snapshot '${uid}'.`, {
        cause: result,
      });
    }
    await sleepMs(backoff, signal);
    backoff = Math.min(backoff * 2, 5_000);
  }
}

/**
 * Sets (or, with uid "", removes) the restore-target annotation on the claim.
 * UID and resourceVersion test ops guard the read-modify-write against a
 * replaced claim or a concurrent write; conflicts retry with a fresh read.
 */
export async function patchRestoreAnnotation(
  api: k8s.CustomObjectsApi,
  namespace: string,
  claimName: string,
  uid: string,
  signal?: AbortSignal,
  expectedClaimUID?: string,
): Promise<void> {
  let expectedUID: unknown = expectedClaimUID;
  for (let attempt = 0; attempt < 3; attempt++) {
    if (signal?.aborted) throw signal.reason;
    let claim: Record<string, unknown>;
    try {
      claim = (await api.getNamespacedCustomObject({
        group: CLAIM_API_GROUP,
        version: CLAIM_API_VERSION,
        namespace,
        plural: CLAIM_PLURAL_NAME,
        name: claimName,
      })) as Record<string, unknown>;
    } catch (err) {
      throw new SandboxError(`Failed to read SandboxClaim '${claimName}'.`, {
        cause: err,
      });
    }
    const metadata = (claim.metadata as Record<string, unknown>) ?? {};
    if (expectedClaimUID !== undefined && metadata.uid !== expectedClaimUID) {
      throw new SandboxError(
        `SandboxClaim '${claimName}' was replaced; not pinning a restore target on the replacement.`,
      );
    }
    // Keep the verified (or first read's) UID across retries so a
    // replacement claim is never pinned.
    if (attempt === 0 && expectedUID === undefined) expectedUID = metadata.uid;
    const spec = (claim.spec as Record<string, unknown>) ?? {};
    const podMetadata =
      (spec.additionalPodMetadata as Record<string, unknown>) ?? {};
    const annotations = {
      ...((podMetadata.annotations as Record<string, string>) ?? {}),
    };
    if (uid) annotations[RESTORE_ANNOTATION] = uid;
    else delete annotations[RESTORE_ANNOTATION];
    // The claim read may have outlived the caller's budget.
    if (signal?.aborted) throw signal.reason;
    try {
      await api.patchNamespacedCustomObject({
        group: CLAIM_API_GROUP,
        version: CLAIM_API_VERSION,
        namespace,
        plural: CLAIM_PLURAL_NAME,
        name: claimName,
        body: [
          { op: "test", path: "/metadata/uid", value: expectedUID },
          {
            op: "test",
            path: "/metadata/resourceVersion",
            value: metadata.resourceVersion,
          },
          {
            op: "add",
            path: "/spec/additionalPodMetadata",
            value: { ...podMetadata, annotations },
          },
        ],
      });
      return;
    } catch (err) {
      // A failed test op returns 422 (Invalid); a conflict returns 409.
      // Retry with a fresh resourceVersion but the original UID.
      if ((isK8s409(err) || isK8s422(err)) && attempt < 2) continue;
      throw new SandboxError(
        `Failed to patch restore annotation on SandboxClaim '${claimName}'.`,
        { cause: err },
      );
    }
  }
}

/**
 * Removes the restore annotation only when it still equals uid. The JSON
 * Patch test op makes the check atomic, so a newer target survives.
 */
export async function clearRestoreAnnotationIf(
  api: k8s.CustomObjectsApi,
  namespace: string,
  claimName: string,
  uid: string,
): Promise<void> {
  const path = `/spec/additionalPodMetadata/annotations/${RESTORE_ANNOTATION.replaceAll("/", "~1")}`;
  try {
    await api.patchNamespacedCustomObject({
      group: CLAIM_API_GROUP,
      version: CLAIM_API_VERSION,
      namespace,
      plural: CLAIM_PLURAL_NAME,
      name: claimName,
      body: [
        { op: "test", path, value: uid },
        { op: "remove", path },
      ],
    });
  } catch (err) {
    // Test failed or claim gone: a newer target (or none) stands.
    if (isK8s409(err) || isK8s422(err) || isK8s404(err)) return;
    throw new SandboxError(
      `Failed to clear restore annotation on SandboxClaim '${claimName}'.`,
      { cause: err },
    );
  }
}

/**
 * Waits until the Sandbox podTemplate reflects the claim's restore annotation
 * (or its removal, when want is ""). Resuming earlier lets the controller
 * build the pod from stale metadata.
 */
export async function waitForRestoreAnnotation(
  api: k8s.CustomObjectsApi,
  namespace: string,
  sandboxName: string,
  want: string,
  signal?: AbortSignal,
): Promise<void> {
  const deadline = Date.now() + PROPAGATION_TIMEOUT_MS;
  for (;;) {
    if (signal?.aborted) throw signal.reason;
    if (Date.now() >= deadline) {
      throw new SandboxTimeoutError(
        `Restore annotation did not propagate to Sandbox '${sandboxName}' in time.`,
      );
    }
    try {
      const sb = (await raceWithTimeout(
        api.getNamespacedCustomObject({
          group: SANDBOX_API_GROUP,
          version: SANDBOX_API_VERSION,
          namespace,
          plural: SANDBOX_PLURAL_NAME,
          name: sandboxName,
        }),
        remainingMs(deadline),
        () => {
          throw new SandboxTimeoutError(
            `Restore annotation did not propagate to Sandbox '${sandboxName}' in time.`,
          );
        },
      )) as Record<string, unknown>;
      // A matching response received after the cap must not succeed.
      if (Date.now() >= deadline) {
        throw new SandboxTimeoutError(
          `Restore annotation did not propagate to Sandbox '${sandboxName}' in time.`,
        );
      }
      const spec = (sb.spec as Record<string, unknown>) ?? {};
      const podTemplate = (spec.podTemplate as Record<string, unknown>) ?? {};
      const templateMeta =
        (podTemplate.metadata as Record<string, unknown>) ?? {};
      const annotations =
        (templateMeta.annotations as Record<string, string>) ?? {};
      if ((annotations[RESTORE_ANNOTATION] ?? "") === want) return;
    } catch (err) {
      if (err instanceof SandboxTimeoutError) throw err;
      if (isK8s404(err)) {
        throw new SandboxNotFoundError(
          `Sandbox '${sandboxName}' not found in namespace '${namespace}'.`,
          { cause: err },
        );
      }
      if (isPermanentAPIError(err)) {
        throw new SandboxError(`Failed to read Sandbox '${sandboxName}'.`, {
          cause: err,
        });
      }
      // Transient: keep polling.
    }
    await sleepMs(SNAPSHOT_POLL_INTERVAL_MS, signal);
  }
}

/**
 * Verifies the GKE controller restored the pod from the expected snapshot:
 * PodRestored must be True and name the snapshot UID in its message.
 */
export async function checkPodRestored(
  coreV1: k8s.CoreV1Api,
  namespace: string,
  podName: string,
  uid: string,
): Promise<void> {
  let pod: k8s.V1Pod;
  try {
    pod = await coreV1.readNamespacedPod({ name: podName, namespace });
  } catch (err) {
    throw new SandboxError(`Failed to read pod '${podName}'.`, { cause: err });
  }
  for (const cond of pod.status?.conditions ?? []) {
    if (cond.type !== "PodRestored") continue;
    if (cond.status === "True" && (cond.message ?? "").includes(uid)) return;
    throw new RestoreVerificationError(
      `PodRestored=${cond.status} reason=${cond.reason ?? ""} message=${JSON.stringify(cond.message ?? "")}`,
    );
  }
  throw new RestoreVerificationError(
    `Pod '${podName}' started as a fresh instance (no PodRestored condition).`,
  );
}

/**
 * Reports whether the pod carries PodRestored=True, regardless of which
 * snapshot. Claim-less resume uses it because it cannot pin a target.
 */
export async function podRestoredFromAny(
  coreV1: k8s.CoreV1Api,
  namespace: string,
  podName: string,
): Promise<boolean> {
  let pod: k8s.V1Pod;
  try {
    pod = await coreV1.readNamespacedPod({ name: podName, namespace });
  } catch (err) {
    throw new SandboxError(`Failed to read pod '${podName}'.`, { cause: err });
  }
  return (pod.status?.conditions ?? []).some(
    (cond) => cond.type === "PodRestored" && cond.status === "True",
  );
}
