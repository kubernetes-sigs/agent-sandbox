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

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const { mockGet, mockList, mockCreate, mockDelete, mockWatch } = vi.hoisted(
  () => ({
    mockGet: vi.fn(),
    mockList: vi.fn(),
    mockCreate: vi.fn(),
    mockDelete: vi.fn(),
    mockWatch: vi.fn(),
  }),
);

vi.mock("@kubernetes/client-node", () => ({
  CustomObjectsApi: vi.fn(),
  CoreV1Api: vi.fn(),
  // biome-ignore lint/complexity/useArrowFunction: constructor mock requires function keyword
  Watch: vi.fn().mockImplementation(function () {
    return { watch: mockWatch };
  }),
}));

import type * as k8s from "@kubernetes/client-node";
import {
  SandboxError,
  SandboxTimeoutError,
  SnapshotFailedError,
  SnapshotNotFoundError,
  SnapshotPartialFailureError,
} from "../exceptions.js";
import {
  SnapshotEngine,
  sanitizeTriggerName,
} from "../gke-extensions/snapshots/engine.js";
import { noopLogger } from "../logger.js";

const api = {
  getNamespacedCustomObject: mockGet,
  listNamespacedCustomObject: mockList,
  createNamespacedCustomObject: mockCreate,
  deleteNamespacedCustomObject: mockDelete,
} as unknown as k8s.CustomObjectsApi;

function newEngine(): SnapshotEngine {
  return new SnapshotEngine({
    namespace: "ns",
    sandboxName: "sb",
    customObjectsApi: api,
    kubeConfig: {} as k8s.KubeConfig,
    logger: noopLogger,
  });
}

function k8sError(code: number): Error {
  return Object.assign(new Error(`status ${code}`), { code });
}

function sandboxCR(hash = "hash1"): Record<string, unknown> {
  return {
    metadata: {
      name: "sb",
      annotations: { "agents.x-k8s.io/pod-name": "sb-pod" },
    },
    status: { selector: `agents.x-k8s.io/sandbox-name-hash=${hash}` },
  };
}

function snapObj(
  name: string,
  opts: {
    ready?: boolean;
    created?: string;
    hash?: string;
    sourcePod?: string;
    uid?: string;
  } = {},
): Record<string, unknown> {
  return {
    metadata: {
      name,
      uid: opts.uid ?? "obj-uid",
      resourceVersion: "77",
      creationTimestamp: opts.created ?? "2026-01-01T00:00:00Z",
      labels: { "agents.x-k8s.io/sandbox-name-hash": opts.hash ?? "hash1" },
      annotations: opts.sourcePod
        ? { "podsnapshot.gke.io/origin-pod": opts.sourcePod }
        : {},
    },
    status: {
      conditions: [
        { type: "Ready", status: opts.ready === false ? "False" : "True" },
      ],
    },
  };
}

function triggerObj(
  name: string,
  cond: Record<string, string>,
  snapshotName?: string,
): Record<string, unknown> {
  return {
    metadata: { name, resourceVersion: "10" },
    status: {
      conditions: [cond],
      ...(snapshotName ? { snapshotCreated: { name: snapshotName } } : {}),
    },
  };
}

const completeCond = {
  type: "Triggered",
  status: "True",
  reason: "Complete",
  lastTransitionTime: "2026-01-01T00:00:00Z",
};

/** Watch that emits the given events then closes cleanly. */
function watchEmits(events: Array<[string, Record<string, unknown>]>) {
  mockWatch.mockImplementationOnce(
    (
      _path: string,
      _params: unknown,
      onEvent: (type: string, obj: Record<string, unknown>) => void,
      done: (err: unknown) => void,
    ) => {
      for (const [type, obj] of events) onEvent(type, obj);
      done(null);
      return Promise.resolve(new AbortController());
    },
  );
}

beforeEach(() => {
  vi.clearAllMocks();
  mockGet.mockImplementation(({ plural }: { plural: string }) => {
    if (plural === "sandboxes") return Promise.resolve(sandboxCR());
    return Promise.resolve(snapObj("snap-1"));
  });
  mockList.mockResolvedValue({
    metadata: { resourceVersion: "11" },
    items: [],
  });
  mockWatch.mockImplementation(
    (
      _path: string,
      _params: unknown,
      _onEvent: unknown,
      done: (err: unknown) => void,
    ) => {
      done(null);
      return Promise.resolve(new AbortController());
    },
  );
  mockDelete.mockResolvedValue({});
});

afterEach(() => {
  vi.useRealTimers();
});

describe("sanitizeTriggerName", () => {
  const now = new Date("2026-01-02T03:04:05Z");

  it("lowercases, replaces underscores and appends the suffix", () => {
    const name = sanitizeTriggerName("My_Snapshot", now);
    expect(name).toMatch(/^my-snapshot-20260102-030405-[0-9a-f]{8}$/);
  });

  it("truncates to keep the 63-character limit", () => {
    const name = sanitizeTriggerName("a".repeat(80), now);
    expect(name.length).toBeLessThanOrEqual(63);
    expect(name).toMatch(/^a{38}-20260102-030405-[0-9a-f]{8}$/);
  });

  it("trims trailing separators left by truncation", () => {
    const name = sanitizeTriggerName(`${"b".repeat(37)}-_.x`, now);
    expect(name).toMatch(/^b{37}-20260102-030405-[0-9a-f]{8}$/);
  });

  it("falls back to snap for empty names", () => {
    expect(sanitizeTriggerName("---", now)).toMatch(
      /^snap-20260102-030405-[0-9a-f]{8}$/,
    );
  });

  it("trims a leading dot left by truncation", () => {
    const name = sanitizeTriggerName(`.${"c".repeat(40)}`, now);
    expect(name).toMatch(/^c{37}-20260102-030405-[0-9a-f]{8}$/);
  });
});

describe("SnapshotEngine.create", () => {
  it("creates the trigger and returns the completed snapshot", async () => {
    mockCreate.mockResolvedValue({ metadata: { resourceVersion: "10" } });
    mockList.mockResolvedValue({
      metadata: { resourceVersion: "11" },
      items: [triggerObj("ignored", completeCond, "snap-1")],
    });
    mockList.mockImplementation(
      ({ fieldSelector }: { fieldSelector: string }) => {
        const name = fieldSelector.replace("metadata.name=", "");
        return Promise.resolve({
          metadata: { resourceVersion: "11" },
          items: [triggerObj(name, completeCond, "snap-1")],
        });
      },
    );
    const engine = newEngine();
    const snap = await engine.create("My_Snapshot");
    expect(snap.uid).toBe("snap-1");
    expect(snap.sourcePod).toBe("sb-pod");
    expect(snap.status).toBe("Ready");
    expect(snap.createdAt).toEqual(new Date("2026-01-01T00:00:00Z"));
    const manifest = mockCreate.mock.calls[0][0].body;
    expect(manifest.apiVersion).toBe("podsnapshot.gke.io/v1");
    expect(manifest.kind).toBe("PodSnapshotManualTrigger");
    expect(manifest.spec).toEqual({ targetPod: "sb-pod" });
    expect(manifest.metadata.name).toMatch(
      /^my-snapshot-\d{8}-\d{6}-[0-9a-f]{8}$/,
    );
  });

  it("rejects when the trigger reports Failed", async () => {
    mockCreate.mockResolvedValue({ metadata: { resourceVersion: "10" } });
    mockList.mockImplementation(
      ({ fieldSelector }: { fieldSelector: string }) => {
        const name = fieldSelector.replace("metadata.name=", "");
        return Promise.resolve({
          metadata: { resourceVersion: "11" },
          items: [
            triggerObj(name, {
              type: "Triggered",
              status: "False",
              reason: "Failed",
              message: "disk full",
            }),
          ],
        });
      },
    );
    await expect(newEngine().create("x")).rejects.toBeInstanceOf(
      SnapshotFailedError,
    );
  });

  it("times out when the trigger is never processed", async () => {
    mockCreate.mockResolvedValue({ metadata: { resourceVersion: "10" } });
    vi.useFakeTimers();
    const pending = newEngine().create("x", { timeoutMs: 150 });
    const assertion =
      expect(pending).rejects.toBeInstanceOf(SandboxTimeoutError);
    await vi.advanceTimersByTimeAsync(1_000);
    await assertion;
  });

  it("rejects when the trigger is deleted before completion", async () => {
    mockCreate.mockResolvedValue({ metadata: { resourceVersion: "10" } });
    mockList.mockResolvedValue({
      metadata: { resourceVersion: "11" },
      items: [],
    });
    watchEmits([["DELETED", triggerObj("x", completeCond)]]);
    await expect(newEngine().create("x")).rejects.toBeInstanceOf(SandboxError);
  });

  it("waits for the PodSnapshot to become Ready", async () => {
    mockCreate.mockResolvedValue({ metadata: { resourceVersion: "10" } });
    mockList.mockImplementation(
      ({ fieldSelector }: { fieldSelector: string }) => {
        const name = fieldSelector.replace("metadata.name=", "");
        return Promise.resolve({
          metadata: { resourceVersion: "11" },
          items: [triggerObj(name, completeCond, "snap-1")],
        });
      },
    );
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      return Promise.resolve(snapObj("snap-1", { ready: false }));
    });
    vi.useFakeTimers();
    let settled = false;
    const pending = newEngine()
      .create("x")
      .then(
        (s) => {
          settled = true;
          return s;
        },
        (e) => {
          settled = true;
          throw e;
        },
      );
    await vi.advanceTimersByTimeAsync(500);
    // Creation must still be pending while the snapshot is NotReady.
    expect(settled).toBe(false);
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      return Promise.resolve(snapObj("snap-1"));
    });
    await vi.advanceTimersByTimeAsync(500);
    await expect(pending).resolves.toMatchObject({ uid: "snap-1" });
  });

  it("surfaces forbidden errors from the readiness poll", async () => {
    mockCreate.mockResolvedValue({ metadata: { resourceVersion: "10" } });
    mockList.mockImplementation(
      ({ fieldSelector }: { fieldSelector: string }) => {
        const name = fieldSelector.replace("metadata.name=", "");
        return Promise.resolve({
          metadata: { resourceVersion: "11" },
          items: [triggerObj(name, completeCond, "snap-1")],
        });
      },
    );
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      return Promise.reject(k8sError(403));
    });
    await expect(newEngine().create("x")).rejects.toBeInstanceOf(SandboxError);
  });

  it("surfaces forbidden errors from the trigger list", async () => {
    mockCreate.mockResolvedValue({ metadata: { resourceVersion: "10" } });
    mockList.mockRejectedValue(k8sError(403));
    await expect(newEngine().create("x")).rejects.toBeInstanceOf(SandboxError);
  });

  it("surfaces forbidden errors from the trigger watch", async () => {
    mockCreate.mockResolvedValue({ metadata: { resourceVersion: "10" } });
    mockList.mockResolvedValue({
      metadata: { resourceVersion: "11" },
      items: [],
    });
    mockWatch.mockImplementationOnce(() => Promise.reject(k8sError(403)));
    await expect(newEngine().create("x")).rejects.toBeInstanceOf(SandboxError);
  });
});

describe("SnapshotEngine.list", () => {
  it("filters and sorts newest first", async () => {
    mockList.mockResolvedValue({
      items: [
        snapObj("old", { created: "2026-01-01T00:00:00Z", sourcePod: "p1" }),
        snapObj("new", { created: "2026-01-03T00:00:00Z" }),
        snapObj("pending", {
          created: "2026-01-02T00:00:00Z",
          ready: false,
        }),
      ],
    });
    const engine = newEngine();
    const ready = await engine.list();
    expect(ready.map((s) => s.uid)).toEqual(["new", "old"]);
    expect(ready[1].sourcePod).toBe("p1");
    expect(ready[0].sourcePod).toBe("Unknown");

    const all = await engine.list({ includeNotReady: true });
    expect(all.map((s) => s.uid)).toEqual(["new", "pending", "old"]);
    expect(all[1].status).toBe("NotReady");

    const ranged = await engine.list({
      includeNotReady: true,
      createdAfter: new Date("2026-01-01T12:00:00Z"),
      createdBefore: new Date("2026-01-02T12:00:00Z"),
    });
    expect(ranged.map((s) => s.uid)).toEqual(["pending"]);
    expect(mockList).toHaveBeenCalledWith(
      expect.objectContaining({
        plural: "podsnapshots",
        labelSelector: "agents.x-k8s.io/sandbox-name-hash=hash1",
      }),
    );
  });

  it("honors an already-aborted signal", async () => {
    const controller = new AbortController();
    controller.abort();
    await expect(
      newEngine().list(undefined, { signal: controller.signal }),
    ).rejects.toBeDefined();
    expect(mockList).not.toHaveBeenCalled();
  });

  it("times out while reading the Sandbox and ignores a late response", async () => {
    vi.useFakeTimers();
    const read = Promise.withResolvers<unknown>();
    mockGet.mockReturnValueOnce(read.promise);
    const rejected = vi.fn();
    newEngine().list(undefined, { timeoutMs: 150 }).catch(rejected);

    await vi.advanceTimersByTimeAsync(150);
    expect(rejected).toHaveBeenCalledWith(expect.any(SandboxTimeoutError));
    read.resolve(sandboxCR());
    await vi.advanceTimersByTimeAsync(0);
    expect(mockList).not.toHaveBeenCalled();
  });

  it("propagates cancellation while waiting for the PodSnapshot list", async () => {
    vi.useFakeTimers();
    const controller = new AbortController();
    mockList.mockReturnValueOnce(new Promise(() => {}));
    const rejected = vi.fn();
    newEngine().list(undefined, { signal: controller.signal }).catch(rejected);
    await vi.advanceTimersByTimeAsync(0);
    expect(mockList).toHaveBeenCalledOnce();

    controller.abort("stop");
    await vi.advanceTimersByTimeAsync(0);
    expect(rejected).toHaveBeenCalledWith("stop");
  });

  it("checks the deadline after filtering the snapshots", async () => {
    vi.useFakeTimers();
    const snapshot = snapObj("slow");
    mockList.mockResolvedValueOnce({
      items: [
        {
          ...snapshot,
          get metadata() {
            // Simulate slow filtering without running the timeout callback.
            vi.setSystemTime(Date.now() + 150);
            return snapshot.metadata;
          },
        },
      ],
    });
    await expect(
      newEngine().list(undefined, { timeoutMs: 150 }),
    ).rejects.toBeInstanceOf(SandboxTimeoutError);
  });

  it("rejects invalid date bounds before deleting", async () => {
    await expect(
      newEngine().list({ createdBefore: new Date("invalid") }),
    ).rejects.toBeInstanceOf(SandboxError);
    await expect(
      newEngine().deleteAll({ createdAfter: new Date("invalid") }),
    ).rejects.toBeInstanceOf(SandboxError);
    expect(mockDelete).not.toHaveBeenCalled();
  });

  it("snapshots date bounds before the first await", async () => {
    let releaseHash: ((v: unknown) => void) | undefined;
    mockGet.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          releaseHash = resolve;
        }),
    );
    mockList.mockResolvedValue({
      items: [
        snapObj("old", { created: "2026-01-01T00:00:00Z" }),
        snapObj("new", { created: "2026-01-03T00:00:00Z" }),
      ],
    });
    const bound = new Date("2026-01-02T00:00:00Z");
    const pending = newEngine().list({ createdBefore: bound });
    await vi.waitFor(() => expect(mockGet).toHaveBeenCalled());
    // Mutating the caller's Date mid-call must not widen the filter.
    bound.setTime(new Date("2026-02-01T00:00:00Z").getTime());
    releaseHash?.(sandboxCR());
    const snaps = await pending;
    expect(snaps.map((x) => x.uid)).toEqual(["old"]);
  });

  it("rejects when the sandbox has no name hash", async () => {
    mockGet.mockResolvedValue({ metadata: { name: "sb" }, status: {} });
    await expect(newEngine().list()).rejects.toBeInstanceOf(SandboxError);
  });
});

describe("SnapshotEngine.delete", () => {
  it("deletes and confirms the snapshot is gone", async () => {
    let gets = 0;
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      gets++;
      if (gets === 1) return Promise.resolve(snapObj("snap-1"));
      return Promise.reject(k8sError(404));
    });
    await newEngine().delete("snap-1");
    expect(mockDelete).toHaveBeenCalledWith(
      expect.objectContaining({ plural: "podsnapshots", name: "snap-1" }),
    );
  });

  it("confirms a deletion that lands between the Get and the watch", async () => {
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      return Promise.resolve(snapObj("snap-1"));
    });
    let watchQuery: { resourceVersion?: string } | undefined;
    mockWatch.mockImplementationOnce(
      (
        _path: string,
        query: { resourceVersion?: string },
        onEvent: (type: string, obj: Record<string, unknown>) => void,
        done: (err: unknown) => void,
      ) => {
        watchQuery = query;
        onEvent("DELETED", snapObj("snap-1"));
        done(null);
        return Promise.resolve(new AbortController());
      },
    );
    await newEngine().delete("snap-1");
    expect(mockDelete).toHaveBeenCalledTimes(1);
    // The watch must start at the confirmation Get's resourceVersion.
    expect(watchQuery?.resourceVersion).toBe("77");
  });

  it("sends the object UID as a delete precondition", async () => {
    let gets = 0;
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      gets++;
      if (gets === 1) return Promise.resolve(snapObj("snap-1"));
      return Promise.reject(k8sError(404));
    });
    await newEngine().delete("snap-1");
    expect(mockDelete).toHaveBeenCalledWith(
      expect.objectContaining({
        name: "snap-1",
        body: { preconditions: { uid: "obj-uid" } },
      }),
    );
  });

  it("rejects invalid trigger names before the POST", async () => {
    await expect(newEngine().create("checkpoint 1")).rejects.toBeInstanceOf(
      SandboxError,
    );
    expect(mockCreate).not.toHaveBeenCalled();
  });

  it("does not POST when the budget expires during the pod-name read", async () => {
    const controller = new AbortController();
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") {
        controller.abort();
        return Promise.resolve(sandboxCR());
      }
      return Promise.resolve(snapObj("snap-1"));
    });
    await expect(
      newEngine().create("x", { signal: controller.signal }),
    ).rejects.toBeDefined();
    expect(mockCreate).not.toHaveBeenCalled();
  });

  it("confirms deletion when a same-name replacement has a different UID", async () => {
    let gets = 0;
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      gets++;
      if (gets === 1) return Promise.resolve(snapObj("snap-1"));
      // The checked object is gone; a replacement took its name.
      return Promise.resolve({
        ...snapObj("snap-1"),
        metadata: {
          ...(snapObj("snap-1").metadata as object),
          uid: "replacement",
        },
      });
    });
    await newEngine().delete("snap-1");
    expect(mockDelete).toHaveBeenCalledTimes(1);
    // No watch needed: the checked object is gone.
    expect(mockWatch).not.toHaveBeenCalled();
  });

  it("rejects an already-aborted delete before the GET", async () => {
    const controller = new AbortController();
    controller.abort();
    await expect(
      newEngine().delete("snap-1", { signal: controller.signal }),
    ).rejects.toBeDefined();
    expect(mockGet).not.toHaveBeenCalled();
  });

  it("treats an already-absent snapshot as deleted", async () => {
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      return Promise.reject(k8sError(404));
    });
    await newEngine().delete("snap-1");
    expect(mockDelete).not.toHaveBeenCalled();
  });

  it("rejects another sandbox's snapshot", async () => {
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      return Promise.resolve(snapObj("snap-1", { hash: "other" }));
    });
    await expect(newEngine().delete("snap-1")).rejects.toBeInstanceOf(
      SnapshotNotFoundError,
    );
    expect(mockDelete).not.toHaveBeenCalled();
  });

  it("times out when the object stays", async () => {
    vi.useFakeTimers();
    const pending = newEngine().delete("snap-1", { timeoutMs: 150 });
    const assertion =
      expect(pending).rejects.toBeInstanceOf(SandboxTimeoutError);
    await vi.advanceTimersByTimeAsync(1_000);
    await assertion;
  });
});

describe("SnapshotEngine.deleteAll", () => {
  it("deletes matching snapshots including NotReady ones", async () => {
    mockList.mockResolvedValue({
      items: [
        snapObj("s1", { uid: "uid-1" }),
        snapObj("s2", { ready: false, uid: "uid-2" }),
      ],
    });
    let gets = 0;
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      gets++;
      if (gets <= 2) return Promise.resolve(snapObj("x"));
      return Promise.reject(k8sError(404));
    });
    const deleted = await newEngine().deleteAll();
    expect(deleted).toEqual(["s1", "s2"]);
    expect(mockDelete).toHaveBeenCalledTimes(2);
    expect(mockDelete.mock.calls[0][0]).toMatchObject({
      name: "s1",
      body: { preconditions: { uid: "uid-1" } },
    });
    expect(mockDelete.mock.calls[1][0]).toMatchObject({
      name: "s2",
      body: { preconditions: { uid: "uid-2" } },
    });
  });

  it("reports partial failure with the deleted UIDs", async () => {
    mockList.mockResolvedValue({ items: [snapObj("s1"), snapObj("s2")] });
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      return Promise.reject(k8sError(404));
    });
    mockDelete.mockImplementation(({ name }: { name: string }) => {
      if (name === "s2") return Promise.reject(k8sError(500));
      return Promise.resolve({});
    });
    const err = await newEngine()
      .deleteAll()
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(SnapshotPartialFailureError);
    expect((err as SnapshotPartialFailureError).deleted).toEqual(["s1"]);
  });

  it("stops the bulk loop when the budget expires", async () => {
    mockList.mockResolvedValue({
      items: [snapObj("s1"), snapObj("s2")],
    });
    // The deletion confirmation never sees the object gone, burning the budget.
    vi.useFakeTimers();
    const pending = newEngine().deleteAll(undefined, { timeoutMs: 150 });
    const assertion = expect(pending).rejects.toBeInstanceOf(
      SnapshotPartialFailureError,
    );
    await vi.advanceTimersByTimeAsync(1_000);
    await assertion;
    expect(mockDelete).toHaveBeenCalledTimes(1);
  });

  it("honors the time filter", async () => {
    mockList.mockResolvedValue({
      items: [
        snapObj("old", { created: "2026-01-01T00:00:00Z" }),
        snapObj("new", { created: "2026-01-03T00:00:00Z" }),
      ],
    });
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR());
      return Promise.reject(k8sError(404));
    });
    const deleted = await newEngine().deleteAll({
      createdAfter: new Date("2026-01-02T00:00:00Z"),
    });
    expect(deleted).toEqual(["new"]);
  });
});

describe("SnapshotEngine.cleanupTriggers", () => {
  async function engineWithTrigger(): Promise<SnapshotEngine> {
    mockCreate.mockResolvedValue({ metadata: { resourceVersion: "10" } });
    mockList.mockImplementation(
      ({ fieldSelector }: { fieldSelector: string }) => {
        const name = fieldSelector.replace("metadata.name=", "");
        return Promise.resolve({
          metadata: { resourceVersion: "11" },
          items: [triggerObj(name, completeCond, "snap-1")],
        });
      },
    );
    const engine = newEngine();
    await engine.create("x");
    mockDelete.mockClear();
    return engine;
  }

  it("deletes recorded triggers", async () => {
    const engine = await engineWithTrigger();
    await engine.cleanupTriggers();
    expect(mockDelete).toHaveBeenCalledTimes(1);
    expect(mockDelete.mock.calls[0][0].plural).toBe(
      "podsnapshotmanualtriggers",
    );
  });

  it("tolerates NotFound", async () => {
    const engine = await engineWithTrigger();
    mockDelete.mockRejectedValue(k8sError(404));
    await expect(engine.cleanupTriggers()).resolves.toBeUndefined();
  });

  it("tracks an ambiguous POST and verifies ownership before deleting", async () => {
    const engine = newEngine();
    // The POST fails with a network error: the server may have created it.
    mockCreate.mockRejectedValueOnce(new Error("socket hang up"));
    await expect(engine.create("x")).rejects.toBeInstanceOf(SandboxError);
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "podsnapshotmanualtriggers") {
        return Promise.resolve({
          metadata: {
            name: "x",
            annotations: {
              "agents.x-k8s.io/created-by": "agent-sandbox-ts-sdk",
            },
          },
        });
      }
      return Promise.resolve(sandboxCR());
    });
    await engine.cleanupTriggers();
    expect(mockDelete).toHaveBeenCalledWith(
      expect.objectContaining({ plural: "podsnapshotmanualtriggers" }),
    );
  });

  it("does not adopt a definite name conflict", async () => {
    const engine = newEngine();
    mockCreate.mockRejectedValueOnce(k8sError(409));
    await expect(engine.create("x")).rejects.toBeInstanceOf(SandboxError);
    mockDelete.mockClear();
    mockGet.mockClear();
    await engine.cleanupTriggers();
    expect(mockDelete).not.toHaveBeenCalled();
  });

  it("does not delete an ambiguous name owned by someone else", async () => {
    const engine = newEngine();
    mockCreate.mockRejectedValueOnce(new Error("socket hang up"));
    await expect(engine.create("x")).rejects.toBeInstanceOf(SandboxError);
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "podsnapshotmanualtriggers") {
        return Promise.resolve({ metadata: { name: "x", annotations: {} } });
      }
      return Promise.resolve(sandboxCR());
    });
    mockDelete.mockClear();
    await engine.cleanupTriggers();
    expect(mockDelete).not.toHaveBeenCalled();
    // The record was dropped atomically; a later cleanup stays a no-op.
    await engine.cleanupTriggers();
    expect(mockDelete).not.toHaveBeenCalled();
  });

  it("honors caller cancellation during cleanup and keeps the record", async () => {
    const engine = await engineWithTrigger();
    const controller = new AbortController();
    let releaseDelete: (() => void) | undefined;
    mockDelete.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          releaseDelete = () => resolve({});
        }),
    );
    const pending = engine.cleanupTriggers({ signal: controller.signal });
    const settled = pending.then(
      () => {},
      () => {},
    );
    await vi.waitFor(() => expect(mockDelete).toHaveBeenCalled());
    controller.abort();
    await settled;
    await expect(pending).rejects.toBeDefined();
    releaseDelete?.();
    // The record survives for a later cleanup.
    mockDelete.mockResolvedValue({});
    await engine.cleanupTriggers();
    expect(mockDelete).toHaveBeenCalledTimes(2);
  });

  it("does not DELETE when cancelled during the ownership GET", async () => {
    const engine = newEngine();
    mockCreate.mockRejectedValueOnce(new Error("socket hang up"));
    await expect(engine.create("x")).rejects.toBeInstanceOf(SandboxError);
    const controller = new AbortController();
    let releaseGet: ((v: unknown) => void) | undefined;
    mockGet.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          releaseGet = resolve;
        }),
    );
    const pending = engine.cleanupTriggers({ signal: controller.signal });
    const settled = pending.then(
      () => {},
      () => {},
    );
    await vi.waitFor(() => expect(mockGet).toHaveBeenCalled());
    controller.abort();
    releaseGet?.({
      metadata: {
        annotations: { "agents.x-k8s.io/created-by": "agent-sandbox-ts-sdk" },
      },
    });
    await settled;
    await expect(pending).rejects.toBeDefined();
    expect(mockDelete).not.toHaveBeenCalled();
  });

  it("bounds the ownership GET by the cleanup budget", async () => {
    const engine = newEngine();
    mockCreate.mockRejectedValueOnce(new Error("socket hang up"));
    await expect(engine.create("x")).rejects.toBeInstanceOf(SandboxError);
    mockGet.mockImplementationOnce(() => new Promise(() => {}));
    vi.useFakeTimers();
    const pending = engine.cleanupTriggers({ timeoutMs: 100 });
    const assertion =
      expect(pending).rejects.toBeInstanceOf(SandboxTimeoutError);
    await vi.advanceTimersByTimeAsync(500);
    await assertion;
    expect(mockDelete).not.toHaveBeenCalled();
  });

  it("does not mark an already-cancelled cleanup as attempted", async () => {
    const engine = await engineWithTrigger();
    await expect(
      engine.cleanupTriggers({ signal: AbortSignal.abort() }),
    ).rejects.toBeDefined();
    expect(engine.hasCleanupWork()).toBe(true);
    mockDelete.mockResolvedValue({});
    await engine.cleanupTriggers();
    expect(mockDelete).toHaveBeenCalledTimes(1);
  });

  it("reports leaks after retries", async () => {
    const engine = await engineWithTrigger();
    mockDelete.mockRejectedValue(k8sError(500));
    vi.useFakeTimers();
    const pending = engine.cleanupTriggers();
    const assertion = expect(pending).rejects.toBeInstanceOf(SandboxError);
    await vi.advanceTimersByTimeAsync(3_000);
    await assertion;
    expect(mockDelete).toHaveBeenCalledTimes(3);
  });
});
