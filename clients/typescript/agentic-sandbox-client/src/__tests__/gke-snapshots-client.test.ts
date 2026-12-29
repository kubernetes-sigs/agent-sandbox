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

const {
  mockCreate,
  mockDelete,
  mockGet,
  mockList,
  mockPatch,
  mockGetAPIResources,
  mockWatchFn,
  mockReadPod,
  MockKubeConfig,
} = vi.hoisted(() => ({
  mockCreate: vi.fn(),
  mockDelete: vi.fn(),
  mockGet: vi.fn(),
  mockList: vi.fn(),
  mockPatch: vi.fn(),
  mockGetAPIResources: vi.fn(),
  mockWatchFn: vi.fn(),
  mockReadPod: vi.fn(),
  MockKubeConfig: vi.fn(),
}));

vi.mock("@kubernetes/client-node", () => {
  // biome-ignore lint/complexity/useArrowFunction: constructor mock requires function keyword
  MockKubeConfig.mockImplementation(function () {
    return {
      loadFromDefault: vi.fn(),
      clusters: [{ name: "test-cluster" }],
      makeApiClient: vi.fn().mockReturnValue({
        createNamespacedCustomObject: mockCreate,
        deleteNamespacedCustomObject: mockDelete,
        getNamespacedCustomObject: mockGet,
        listNamespacedCustomObject: mockList,
        patchNamespacedCustomObject: mockPatch,
        getAPIResources: mockGetAPIResources,
        readNamespacedPod: mockReadPod,
      }),
    };
  });
  return {
    KubeConfig: MockKubeConfig,
    CustomObjectsApi: vi.fn(),
    CoreV1Api: vi.fn(),
    // biome-ignore lint/complexity/useArrowFunction: constructor mock requires function keyword
    Watch: vi.fn().mockImplementation(function () {
      return { watch: mockWatchFn };
    }),
  };
});

import {
  LifecycleBusyError,
  SandboxError,
  SnapshotCRDNotInstalledError,
} from "../exceptions.js";
import { PodSnapshotSandboxClient } from "../gke-extensions/snapshots/client.js";
import { SandboxWithSnapshotSupport } from "../gke-extensions/snapshots/sandbox.js";
import { SandboxClient } from "../sandbox-client.js";

function k8sError(code: number): Error {
  return Object.assign(new Error(`status ${code}`), { code });
}

/** Structural view of the private identity read, for forcing a transient failure. */
type ObjectUIDsReader = {
  objectUIDs: (
    core: unknown,
    ns: string,
  ) => Promise<{ claimUID: string; sandboxUID: string; readFailed?: boolean }>;
};

/** Routes GETs by plural; each claim resolves to its own Sandbox. */
function routeGets(): void {
  mockGet.mockImplementation(
    ({ plural, name }: { plural: string; name: string }) => {
      if (plural === "sandboxclaims") {
        return Promise.resolve({
          metadata: { name, uid: "claim-uid", resourceVersion: "1" },
          spec: {},
          status: {
            sandbox: { name: `sb-for-${name}` },
            conditions: [{ type: "Ready", status: "True" }],
          },
        });
      }
      if (plural === "sandboxes") {
        return Promise.resolve({
          metadata: {
            name,
            uid: "sb-uid",
            annotations: { "agents.x-k8s.io/pod-name": `${name}-pod` },
          },
          spec: {},
          status: {
            selector: "agents.x-k8s.io/sandbox-name-hash=hash1",
            conditions: [{ type: "Ready", status: "True" }],
          },
        });
      }
      if (plural === "podsnapshots") {
        return Promise.resolve({
          metadata: {
            name,
            creationTimestamp: "2026-01-01T00:00:00Z",
            labels: { "agents.x-k8s.io/sandbox-name-hash": "hash1" },
          },
          status: { conditions: [{ type: "Ready", status: "True" }] },
        });
      }
      return Promise.resolve({ metadata: { name }, status: {} });
    },
  );
}

/** Lets engine.create("x") complete through the trigger list path. */
function mockTriggerFlow(): void {
  mockList.mockImplementation(
    ({ plural, fieldSelector }: { plural: string; fieldSelector: string }) => {
      if (plural === "podsnapshotmanualtriggers") {
        const name = fieldSelector.replace("metadata.name=", "");
        return Promise.resolve({
          metadata: { resourceVersion: "11" },
          items: [
            {
              metadata: { name },
              status: {
                conditions: [
                  {
                    type: "Triggered",
                    status: "True",
                    reason: "Complete",
                    lastTransitionTime: "2026-01-01T00:00:00Z",
                  },
                ],
                snapshotCreated: { name: "snap-1" },
              },
            },
          ],
        });
      }
      return Promise.resolve({ items: [] });
    },
  );
}

beforeEach(() => {
  vi.clearAllMocks();
  mockGetAPIResources.mockResolvedValue({
    resources: [{ kind: "PodSnapshot" }, { kind: "PodSnapshotManualTrigger" }],
  });
  routeGets();
  mockCreate.mockResolvedValue({ metadata: { resourceVersion: "10" } });
  mockDelete.mockResolvedValue({});
  mockPatch.mockResolvedValue({});
  mockWatchFn.mockImplementation(
    (
      _path: string,
      _query: unknown,
      _cb: unknown,
      done: (err: unknown) => void,
    ) => {
      done(null);
      return Promise.resolve(new AbortController());
    },
  );
  mockList.mockResolvedValue({ items: [] });
});

afterEach(() => {
  vi.useRealTimers();
});

describe("PodSnapshotSandboxClient CRD validation", () => {
  it("accepts a cluster serving the PodSnapshot kind", async () => {
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");
    expect(sb).toBeInstanceOf(SandboxWithSnapshotSupport);
  });

  it.each([
    403, 404,
  ])("rejects with SnapshotCRDNotInstalledError on %i", async (code) => {
    mockGetAPIResources.mockRejectedValue(k8sError(code));
    const client = new PodSnapshotSandboxClient();
    await expect(client.createSandbox("tpl")).rejects.toBeInstanceOf(
      SnapshotCRDNotInstalledError,
    );
  });

  it("rejects when the group serves no PodSnapshot kind", async () => {
    mockGetAPIResources.mockResolvedValue({ resources: [{ kind: "Other" }] });
    const client = new PodSnapshotSandboxClient();
    await expect(client.createSandbox("tpl")).rejects.toBeInstanceOf(
      SnapshotCRDNotInstalledError,
    );
  });

  it("wraps other discovery failures", async () => {
    mockGetAPIResources.mockRejectedValue(k8sError(500));
    const client = new PodSnapshotSandboxClient();
    await expect(client.createSandbox("tpl")).rejects.toBeInstanceOf(
      SandboxError,
    );
  });
});

describe("PodSnapshotSandboxClient handles", () => {
  it("createSandbox returns a snapshot-aware handle", async () => {
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");
    expect(sb).toBeInstanceOf(SandboxWithSnapshotSupport);
    expect(sb.sandboxName).toBe(`sb-for-${sb.claimName}`);
    expect(sb.snapshots).toBeDefined();
  });

  it("getSandbox reuses the engine for the same identity", async () => {
    const client = new PodSnapshotSandboxClient();
    const created = await client.createSandbox("tpl");
    const fetched = await client.getSandbox(created.claimName);
    expect(fetched.snapshots).toBe(created.snapshots);
  });

  it("keeps the lifecycle lock when a re-attach identity read fails", async () => {
    const client = new PodSnapshotSandboxClient();
    const a = await client.createSandbox("tpl");
    const uids = vi
      .spyOn(client as unknown as ObjectUIDsReader, "objectUIDs")
      .mockResolvedValueOnce({
        claimUID: "",
        sandboxUID: "",
        readFailed: true,
      });
    const b = await client.getSandbox(a.claimName);
    uids.mockRestore();

    // Hold the lifecycle lock on the first wrapper.
    let release: ((v: boolean) => void) | undefined;
    const suspended = vi.spyOn(a.core, "isSuspended").mockImplementation(
      () =>
        new Promise<boolean>((resolve) => {
          release = resolve;
        }),
    );
    const resumed = vi.spyOn(a.core, "resume").mockResolvedValue(undefined);
    const holding = a.resume();
    await vi.waitFor(() => expect(a.core.isSuspended).toHaveBeenCalled());
    // The re-attached wrapper shares the lock, so it cannot overlap the
    // in-flight resume on the previous wrapper of the same claim.
    await expect(b.suspend()).rejects.toBeInstanceOf(LifecycleBusyError);
    release?.(true);
    await holding;
    suspended.mockRestore();
    resumed.mockRestore();
  });

  it("retains the verified identity when a re-attach identity read fails", async () => {
    const client = new PodSnapshotSandboxClient();
    const a = await client.createSandbox("tpl");
    const uids = vi
      .spyOn(client as unknown as ObjectUIDsReader, "objectUIDs")
      .mockResolvedValueOnce({
        claimUID: "",
        sandboxUID: "",
        readFailed: true,
      });
    const b = await client.getSandbox(a.claimName);
    uids.mockRestore();

    // b inherits a's verified claim UID, so resume pins instead of rejecting
    // with "unverified" (which a fresh, identity-less wrapper would do).
    const suspended = vi.spyOn(b.core, "isSuspended").mockResolvedValue(true);
    const resumed = vi.spyOn(b.core, "resume").mockResolvedValue(undefined);
    await expect(b.resume()).resolves.toEqual({
      restoredFromSnapshot: false,
      snapshotUID: "",
    });
    expect(mockPatch).toHaveBeenCalled();
    suspended.mockRestore();
    resumed.mockRestore();
  });

  it("uses the options namespace when the call passes none", async () => {
    const client = new PodSnapshotSandboxClient({ namespace: "prod" });
    const sb = await client.createSandbox("tpl");
    expect(sb.namespace).toBe("prod");
    expect(mockCreate.mock.calls[0][0].namespace).toBe("prod");
  });

  it("close evicts the cached engine", async () => {
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");
    const engine = sb.snapshots;
    await sb.close();
    const fetched = await client.getSandbox(sb.claimName);
    expect(fetched.snapshots).not.toBe(engine);
  });
});

describe("PodSnapshotSandboxClient trigger cleanup", () => {
  it("deleteSandbox cleans up recorded triggers", async () => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");
    await sb.snapshots.create("x");
    mockDelete.mockClear();
    await client.deleteSandbox(sb.claimName);
    const plurals = mockDelete.mock.calls.map((c) => c[0].plural);
    expect(plurals).toContain("podsnapshotmanualtriggers");
    expect(plurals).toContain("sandboxclaims");
  });

  it("deleteAll cleans up recorded triggers", async () => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");
    await sb.snapshots.create("x");
    mockDelete.mockClear();
    await client.deleteAll();
    const plurals = mockDelete.mock.calls.map((c) => c[0].plural);
    expect(plurals).toContain("podsnapshotmanualtriggers");
    expect(plurals).toContain("sandboxclaims");
    expect(sb.isActive).toBe(false);
  });

  it.each([
    { target: "client", claimName: "my-claim", deletesClaim: false },
    { target: "handle", claimName: "my-claim", deletesClaim: false },
    { target: "client", claimName: undefined, deletesClaim: true },
    { target: "handle", claimName: undefined, deletesClaim: true },
  ])("disposing the $target cleans up triggers and deletes only a generated claim ($claimName)", async ({
    target,
    claimName,
    deletesClaim,
  }) => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl", undefined, { claimName });
    await sb.snapshots.create("x");
    mockDelete.mockClear();

    await (target === "client" ? client : sb)[Symbol.asyncDispose]();

    const plurals = mockDelete.mock.calls.map((c) => c[0].plural);
    expect(plurals).toContain("podsnapshotmanualtriggers");
    expect(plurals.includes("sandboxclaims")).toBe(deletesClaim);
    expect(sb.isActive).toBe(false);
  });

  it("enableAutoCleanup is idempotent and stoppable", () => {
    const client = new PodSnapshotSandboxClient();
    const before = process.listenerCount("SIGINT");
    const stop1 = client.enableAutoCleanup();
    try {
      const stop2 = client.enableAutoCleanup();
      expect(process.listenerCount("SIGINT")).toBe(before + 1);
      stop2(); // no-op while the registration is active
      expect(process.listenerCount("SIGINT")).toBe(before + 1);
      stop1();
      expect(process.listenerCount("SIGINT")).toBe(before);
      stop1(); // stale stop is a no-op
      expect(process.listenerCount("SIGINT")).toBe(before);
    } finally {
      stop1();
    }
  });

  it("shares one signal handler across clients and re-raises once", async () => {
    const killSpy = vi.spyOn(process, "kill").mockImplementation(() => true);
    let stop1: (() => void) | undefined;
    let stop2: (() => void) | undefined;
    try {
      mockTriggerFlow();
      const c1 = new PodSnapshotSandboxClient();
      const s1 = await c1.createSandbox("tpl");
      await s1.snapshots.create("x");
      const c2 = new PodSnapshotSandboxClient();
      const s2 = await c2.createSandbox("tpl");
      await s2.snapshots.create("y");

      const before = process.listenerCount("SIGINT");
      stop1 = c1.enableAutoCleanup();
      stop2 = c2.enableAutoCleanup();
      expect(process.listenerCount("SIGINT")).toBe(before + 1);

      expect(s2.sandboxName).toBe(`sb-for-${s2.claimName}`);
      expect(s2.sandboxName).not.toBe(s1.sandboxName);

      mockDelete.mockClear();
      process.emit("SIGINT", "SIGINT");
      await vi.waitFor(() => expect(killSpy).toHaveBeenCalled());
      const triggerDeletes = mockDelete.mock.calls.filter(
        (c) => c[0].plural === "podsnapshotmanualtriggers",
      );
      expect(triggerDeletes).toHaveLength(2);
      expect(killSpy).toHaveBeenCalledTimes(1);
      expect(killSpy).toHaveBeenCalledWith(process.pid, "SIGINT");
      expect(process.listenerCount("SIGINT")).toBe(before);
    } finally {
      // Let the captured shutdown run settle before restoring process.kill.
      await vi
        .waitFor(() => expect(killSpy).toHaveBeenCalled())
        .catch(() => {});
      stop1?.();
      stop2?.();
      killSpy.mockRestore();
    }
  });

  it("coordinates shutdown with a standalone core client", async () => {
    const killSpy = vi.spyOn(process, "kill").mockImplementation(() => true);
    let stopCore: (() => void) | undefined;
    let stopSnap: (() => void) | undefined;
    let releaseTrigger: ((v: unknown) => void) | undefined;
    try {
      const standalone = new SandboxClient();
      await standalone.createSandbox("tpl");
      mockTriggerFlow();
      const snapClient = new PodSnapshotSandboxClient();
      const snapSb = await snapClient.createSandbox("tpl");
      await snapSb.snapshots.create("x");

      const before = process.listenerCount("SIGINT");
      stopCore = standalone.enableAutoCleanup();
      stopSnap = snapClient.enableAutoCleanup();
      expect(process.listenerCount("SIGINT")).toBe(before + 1);

      mockDelete.mockClear();
      mockDelete.mockImplementation(({ plural }: { plural: string }) =>
        plural === "podsnapshotmanualtriggers"
          ? new Promise((resolve) => {
              releaseTrigger = resolve;
            })
          : Promise.resolve({}),
      );
      process.emit("SIGINT", "SIGINT");
      await vi.waitFor(() => expect(mockDelete).toHaveBeenCalled());
      // While the trigger DELETE is pending, no claim DELETE may start.
      expect(
        mockDelete.mock.calls.every(
          (c) => c[0].plural === "podsnapshotmanualtriggers",
        ),
      ).toBe(true);
      expect(killSpy).not.toHaveBeenCalled();
      releaseTrigger?.({});
      await vi.waitFor(() => expect(killSpy).toHaveBeenCalled());
      expect(killSpy).toHaveBeenCalledTimes(1);
      expect(killSpy).toHaveBeenCalledWith(process.pid, "SIGINT");
      const plurals = mockDelete.mock.calls.map((c) => c[0].plural);
      expect(plurals.filter((p) => p === "sandboxclaims")).toHaveLength(2);
      // Trigger cleanup finishes before core releases the handles.
      expect(plurals.lastIndexOf("podsnapshotmanualtriggers")).toBeLessThan(
        plurals.indexOf("sandboxclaims"),
      );
    } finally {
      releaseTrigger?.({});
      await vi
        .waitFor(() => expect(killSpy).toHaveBeenCalled())
        .catch(() => {});
      stopCore?.();
      stopSnap?.();
      killSpy.mockRestore();
    }
  });

  it("runs participant cleanup once across beforeExit events", async () => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");
    await sb.snapshots.create("x");
    const stop = client.enableAutoCleanup();
    try {
      mockDelete.mockImplementation(({ plural }: { plural: string }) =>
        plural === "podsnapshotmanualtriggers"
          ? Promise.reject(k8sError(500))
          : Promise.resolve({}),
      );
      vi.useFakeTimers();
      process.emit("beforeExit", 0);
      await vi.advanceTimersByTimeAsync(3_000);
      process.emit("beforeExit", 0);
      await vi.advanceTimersByTimeAsync(3_000);
      const attempts = mockDelete.mock.calls.filter(
        (c) => c[0].plural === "podsnapshotmanualtriggers",
      ).length;
      // One bounded batch (3 attempts), not one per beforeExit.
      expect(attempts).toBe(3);
    } finally {
      vi.useRealTimers();
      stop();
    }
  });

  it("does not reopen an engine while its teardown is in progress", async () => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");
    await sb.snapshots.create("x");
    const engine = sb.snapshots;

    let releaseDelete: ((v: unknown) => void) | undefined;
    mockDelete.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          releaseDelete = resolve;
        }),
    );
    const closing = sb.close();
    await vi.waitFor(() => expect(mockDelete).toHaveBeenCalled());
    // Teardown still in progress: reattach gets a fresh engine.
    const again = await client.getSandbox(sb.claimName);
    expect(again.snapshots).not.toBe(engine);
    releaseDelete?.({});
    await closing;
  });

  it("rejects pinning when the claim-to-sandbox binding changed", async () => {
    // The UID must match the GETs below, or getSandbox() sees a replaced claim.
    mockCreate.mockResolvedValueOnce({ metadata: { uid: "claim-uid" } });
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");
    let claimGets = 0;
    mockGet.mockImplementation(
      ({ plural, name }: { plural: string; name: string }) => {
        if (plural === "sandboxclaims") {
          claimGets++;
          return Promise.resolve({
            metadata: { name, uid: "claim-uid", resourceVersion: "1" },
            spec: {},
            status: {
              // The objectUIDs read sees a claim bound to a different Sandbox.
              sandbox: {
                name: claimGets >= 2 ? "other-sb" : `sb-for-${name}`,
              },
              conditions: [{ type: "Ready", status: "True" }],
            },
          });
        }
        if (plural === "sandboxes") {
          return Promise.resolve({
            metadata: {
              name,
              uid: "sb-uid",
              annotations: { "agents.x-k8s.io/pod-name": "sb-pod" },
            },
            spec: { operatingMode: "Suspended" },
            status: {
              selector: "agents.x-k8s.io/sandbox-name-hash=hash1",
              conditions: [{ type: "Ready", status: "True" }],
            },
          });
        }
        return Promise.resolve({ metadata: { name }, status: {} });
      },
    );
    const again = await client.getSandbox(sb.claimName);
    await expect(again.resume()).rejects.toThrow(/unverified/);
    expect(mockPatch).not.toHaveBeenCalled();
  });

  it("re-arms shutdown cleanup for newly recorded triggers", async () => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    // A caller-named claim survives beforeExit, so the reattach is legitimate.
    const sb = await client.createSandbox("tpl", undefined, {
      claimName: "rearm-claim",
    });
    await sb.snapshots.create("x");
    const stop = client.enableAutoCleanup();
    try {
      vi.useFakeTimers();
      process.emit("beforeExit", 0);
      await vi.advanceTimersByTimeAsync(1_000);
      const plurals = mockDelete.mock.calls.map((c) => c[0].plural);
      expect(plurals).toContain("podsnapshotmanualtriggers");
      expect(plurals).not.toContain("sandboxclaims");
      // Reattach reopens the engine; a new snapshot re-arms cleanup.
      const again = await client.getSandbox("rearm-claim");
      await again.snapshots.create("y");
      mockDelete.mockClear();
      process.emit("beforeExit", 0);
      await vi.advanceTimersByTimeAsync(1_000);
      expect(
        mockDelete.mock.calls.filter(
          (c) => c[0].plural === "podsnapshotmanualtriggers",
        ),
      ).toHaveLength(1);
    } finally {
      vi.useRealTimers();
      stop();
    }
  });

  it("awaits an in-flight participant when a signal arrives", async () => {
    const killSpy = vi.spyOn(process, "kill").mockImplementation(() => true);
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");
    await sb.snapshots.create("x");
    const stop = client.enableAutoCleanup();
    let releaseDelete: ((v: unknown) => void) | undefined;
    try {
      mockDelete.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            releaseDelete = resolve;
          }),
      );
      process.emit("beforeExit", 0);
      await vi.waitFor(() => expect(mockDelete).toHaveBeenCalled());
      process.emit("SIGINT", "SIGINT");
      await new Promise((resolve) => setTimeout(resolve, 20));
      // The signal waits for the in-flight cleanup instead of re-raising early.
      expect(killSpy).not.toHaveBeenCalled();
      releaseDelete?.({});
      await vi.waitFor(() => expect(killSpy).toHaveBeenCalled());
      expect(killSpy).toHaveBeenCalledTimes(1);
      expect(killSpy).toHaveBeenCalledWith(process.pid, "SIGINT");
      // The participant ran once, not once per shutdown event.
      expect(
        mockDelete.mock.calls.filter(
          (c) => c[0].plural === "podsnapshotmanualtriggers",
        ),
      ).toHaveLength(1);
    } finally {
      releaseDelete?.({});
      await vi
        .waitFor(() => expect(killSpy).toHaveBeenCalled())
        .catch(() => {});
      stop();
      killSpy.mockRestore();
    }
  });

  it("single-flights concurrent wraps of the same claim", async () => {
    const client = new PodSnapshotSandboxClient();
    const created = await client.createSandbox("tpl");
    const [a, b] = await Promise.all([
      client.getSandbox(created.claimName),
      client.getSandbox(created.claimName),
    ]);
    expect(a).toBe(b);
  });

  it("retirement survives failed cleanup and reopen removes it", async () => {
    const client = new PodSnapshotSandboxClient();
    const a = await client.createSandbox("tpl");
    const engineA = a.snapshots;

    let resolvePost: ((v: unknown) => void) | undefined;
    mockCreate.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePost = resolve;
        }),
    );
    const creating = a.snapshots.create("x");
    creating.catch(() => {});
    await vi.waitFor(() => expect(mockCreate).toHaveBeenCalledTimes(2));

    // Drain expires, trigger cleanup fails, and claim deletion fails: the
    // engine stays cached AND retired.
    mockDelete.mockRejectedValue(k8sError(500));
    vi.useFakeTimers();
    const deleting = client.deleteSandbox(a.claimName);
    const deleted = deleting.then(
      () => {},
      () => {},
    );
    await vi.advanceTimersByTimeAsync(40_000);
    await deleted;
    await expect(deleting).rejects.toBeInstanceOf(SandboxError);
    vi.useRealTimers();
    resolvePost?.({ metadata: { resourceVersion: "10" } });
    await creating.catch(() => {});

    // Reattach reopens the engine and takes it out of retirement.
    mockDelete.mockResolvedValue({});
    mockTriggerFlow();
    const again = await client.getSandbox(a.claimName);
    expect(again.snapshots).toBe(engineA);
    // Deleting a different cached claim runs cleanup; the reopened engine
    // must not be closed by it.
    const b = await client.createSandbox("tpl");
    await client.deleteSandbox(b.claimName);
    await expect(again.snapshots.create("z")).resolves.toMatchObject({
      uid: "snap-1",
    });
  });

  it("later cleanup retries engines whose drain expired", async () => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");

    let resolvePost: ((v: unknown) => void) | undefined;
    mockCreate.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePost = resolve;
        }),
    );
    const creating = sb.snapshots.create("x");
    creating.catch(() => {});
    await vi.waitFor(() => expect(mockCreate).toHaveBeenCalledTimes(2));

    // The trigger does not exist yet: DELETE 404s while the POST is pending.
    mockDelete.mockImplementation(({ plural }: { plural: string }) =>
      plural === "podsnapshotmanualtriggers"
        ? Promise.reject(k8sError(404))
        : Promise.resolve({}),
    );
    vi.useFakeTimers();
    const deleting = client.deleteSandbox(sb.claimName);
    await vi.advanceTimersByTimeAsync(40_000);
    await deleting;
    vi.useRealTimers();
    // The POST lands after the cleanup batch; its trigger must not be lost.
    resolvePost?.({ metadata: { resourceVersion: "10" } });
    await creating.catch(() => {});

    mockDelete.mockClear();
    mockDelete.mockResolvedValue({});
    await client.deleteAll();
    const plurals = mockDelete.mock.calls.map((c) => c[0].plural);
    expect(plurals).toContain("podsnapshotmanualtriggers");
  });

  it("cleans the previous engine's triggers on a confirmed identity change", async () => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const a = await client.createSandbox("tpl");
    await a.snapshots.create("x");

    // The claim and sandbox are replaced under the same names.
    mockGet.mockImplementation(
      ({ plural, name }: { plural: string; name: string }) => {
        if (plural === "sandboxclaims") {
          return Promise.resolve({
            metadata: { name, uid: "claim-uid-2", resourceVersion: "2" },
            spec: {},
            status: {
              sandbox: { name: "sb" },
              conditions: [{ type: "Ready", status: "True" }],
            },
          });
        }
        if (plural === "sandboxes") {
          return Promise.resolve({
            metadata: {
              name,
              uid: "sb-uid-2",
              annotations: { "agents.x-k8s.io/pod-name": "sb-pod" },
            },
            spec: {},
            status: {
              selector: "agents.x-k8s.io/sandbox-name-hash=hash1",
              conditions: [{ type: "Ready", status: "True" }],
            },
          });
        }
        return Promise.resolve({ metadata: { name }, status: {} });
      },
    );
    mockDelete.mockClear();
    const b = await client.getSandbox(a.claimName);
    expect(b.snapshots).not.toBe(a.snapshots);
    const plurals = mockDelete.mock.calls.map((c) => c[0].plural);
    expect(plurals).toContain("podsnapshotmanualtriggers");
  });

  it("deleteSandbox drains an in-flight create before cleanup", async () => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");

    let resolvePost: ((v: unknown) => void) | undefined;
    mockCreate.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePost = resolve;
        }),
    );
    const creating = sb.snapshots.create("x");
    creating.catch(() => {});
    // Call 1 was the claim POST; call 2 is the hanging trigger POST.
    await vi.waitFor(() => expect(mockCreate).toHaveBeenCalledTimes(2));

    mockDelete.mockClear();
    vi.useFakeTimers();
    const deleting = client.deleteSandbox(sb.claimName);
    await vi.advanceTimersByTimeAsync(1_000);
    // The drain is still pending: no DELETE may start.
    expect(mockDelete).not.toHaveBeenCalled();
    resolvePost?.({ metadata: { resourceVersion: "10" } });
    await vi.advanceTimersByTimeAsync(40_000);
    await deleting;
    vi.useRealTimers();
    await creating.catch(() => {});
    const plurals = mockDelete.mock.calls.map((c) => c[0].plural);
    expect(plurals).toContain("podsnapshotmanualtriggers");
    expect(plurals).toContain("sandboxclaims");
    expect(plurals.indexOf("podsnapshotmanualtriggers")).toBeLessThan(
      plurals.indexOf("sandboxclaims"),
    );
  });

  it("leaves clients registered during beforeExit cleanup to a later pass", async () => {
    mockTriggerFlow();
    const client1 = new PodSnapshotSandboxClient();
    const sb1 = await client1.createSandbox("tpl");
    await sb1.snapshots.create("x");
    const stop1 = client1.enableAutoCleanup();
    let stop2: (() => void) | undefined;
    let releaseDelete: ((v: unknown) => void) | undefined;
    try {
      mockDelete.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            releaseDelete = resolve;
          }),
      );
      process.emit("beforeExit", 0);
      await vi.waitFor(() => expect(mockDelete).toHaveBeenCalled());
      // A second client registers while the first pass is pending.
      const client2 = new PodSnapshotSandboxClient();
      const sb2 = await client2.createSandbox("tpl");
      stop2 = client2.enableAutoCleanup();
      releaseDelete?.({});
      await vi.waitFor(() => expect(sb1.isActive).toBe(false));
      // The late registrant's handles belong to a subsequent pass.
      expect(sb2.isActive).toBe(true);
      process.emit("beforeExit", 0);
      await vi.waitFor(() => expect(sb2.isActive).toBe(false));
    } finally {
      releaseDelete?.({});
      stop1();
      stop2?.();
    }
  });

  it("single-flights concurrent wraps of the same claim", async () => {
    const client = new PodSnapshotSandboxClient();
    const created = await client.createSandbox("tpl");
    const [a, b] = await Promise.all([
      client.getSandbox(created.claimName),
      client.getSandbox(created.claimName),
    ]);
    expect(a).toBe(b);
  });

  it("retirement survives failed cleanup and reopen removes it", async () => {
    const client = new PodSnapshotSandboxClient();
    const a = await client.createSandbox("tpl");
    const engineA = a.snapshots;

    let resolvePost: ((v: unknown) => void) | undefined;
    mockCreate.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePost = resolve;
        }),
    );
    const creating = a.snapshots.create("x");
    creating.catch(() => {});
    await vi.waitFor(() => expect(mockCreate).toHaveBeenCalledTimes(2));

    // Drain expires, trigger cleanup fails, and claim deletion fails: the
    // engine stays cached AND retired.
    mockDelete.mockRejectedValue(k8sError(500));
    vi.useFakeTimers();
    const deleting = client.deleteSandbox(a.claimName);
    const deleted = deleting.then(
      () => {},
      () => {},
    );
    await vi.advanceTimersByTimeAsync(40_000);
    await deleted;
    await expect(deleting).rejects.toBeInstanceOf(SandboxError);
    vi.useRealTimers();
    resolvePost?.({ metadata: { resourceVersion: "10" } });
    await creating.catch(() => {});

    // Reattach reopens the engine and takes it out of retirement.
    mockDelete.mockResolvedValue({});
    mockTriggerFlow();
    const again = await client.getSandbox(a.claimName);
    expect(again.snapshots).toBe(engineA);
    // Deleting a different cached claim runs cleanup; the reopened engine
    // must not be closed by it.
    const b = await client.createSandbox("tpl");
    await client.deleteSandbox(b.claimName);
    await expect(again.snapshots.create("z")).resolves.toMatchObject({
      uid: "snap-1",
    });
  });

  it("later cleanup retries engines whose drain expired", async () => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");

    let resolvePost: ((v: unknown) => void) | undefined;
    mockCreate.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePost = resolve;
        }),
    );
    const creating = sb.snapshots.create("x");
    creating.catch(() => {});
    await vi.waitFor(() => expect(mockCreate).toHaveBeenCalledTimes(2));

    // The trigger does not exist yet: DELETE 404s while the POST is pending.
    mockDelete.mockImplementation(({ plural }: { plural: string }) =>
      plural === "podsnapshotmanualtriggers"
        ? Promise.reject(k8sError(404))
        : Promise.resolve({}),
    );
    vi.useFakeTimers();
    const deleting = client.deleteSandbox(sb.claimName);
    await vi.advanceTimersByTimeAsync(40_000);
    await deleting;
    vi.useRealTimers();
    // The POST lands after the cleanup batch; its trigger must not be lost.
    resolvePost?.({ metadata: { resourceVersion: "10" } });
    await creating.catch(() => {});

    mockDelete.mockClear();
    mockDelete.mockResolvedValue({});
    await client.deleteAll();
    const plurals = mockDelete.mock.calls.map((c) => c[0].plural);
    expect(plurals).toContain("podsnapshotmanualtriggers");
  });

  it("cleans the previous engine's triggers on a confirmed identity change", async () => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const a = await client.createSandbox("tpl");
    await a.snapshots.create("x");

    // The claim and sandbox are replaced under the same names.
    mockGet.mockImplementation(
      ({ plural, name }: { plural: string; name: string }) => {
        if (plural === "sandboxclaims") {
          return Promise.resolve({
            metadata: { name, uid: "claim-uid-2", resourceVersion: "2" },
            spec: {},
            status: {
              sandbox: { name: "sb" },
              conditions: [{ type: "Ready", status: "True" }],
            },
          });
        }
        if (plural === "sandboxes") {
          return Promise.resolve({
            metadata: {
              name,
              uid: "sb-uid-2",
              annotations: { "agents.x-k8s.io/pod-name": "sb-pod" },
            },
            spec: {},
            status: {
              selector: "agents.x-k8s.io/sandbox-name-hash=hash1",
              conditions: [{ type: "Ready", status: "True" }],
            },
          });
        }
        return Promise.resolve({ metadata: { name }, status: {} });
      },
    );
    mockDelete.mockClear();
    const b = await client.getSandbox(a.claimName);
    expect(b.snapshots).not.toBe(a.snapshots);
    const plurals = mockDelete.mock.calls.map((c) => c[0].plural);
    expect(plurals).toContain("podsnapshotmanualtriggers");
  });

  it("deleteSandbox drains an in-flight create before cleanup", async () => {
    mockTriggerFlow();
    const client = new PodSnapshotSandboxClient();
    const sb = await client.createSandbox("tpl");

    let resolvePost: ((v: unknown) => void) | undefined;
    mockCreate.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePost = resolve;
        }),
    );
    const creating = sb.snapshots.create("x");
    creating.catch(() => {});
    // Call 1 was the claim POST; call 2 is the hanging trigger POST.
    await vi.waitFor(() => expect(mockCreate).toHaveBeenCalledTimes(2));

    mockDelete.mockClear();
    const deleting = client.deleteSandbox(sb.claimName);
    // The POST lands after deleteSandbox started; the drain must wait for it.
    resolvePost?.({ metadata: { resourceVersion: "10" } });
    await deleting;
    const plurals = mockDelete.mock.calls.map((c) => c[0].plural);
    expect(plurals).toContain("podsnapshotmanualtriggers");
    expect(plurals).toContain("sandboxclaims");
  });
});
