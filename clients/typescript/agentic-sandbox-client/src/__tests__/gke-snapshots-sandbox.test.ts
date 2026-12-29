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
  mockGet,
  mockList,
  mockCreate,
  mockDelete,
  mockPatch,
  mockWatch,
  mockReadPod,
} = vi.hoisted(() => ({
  mockGet: vi.fn(),
  mockList: vi.fn(),
  mockCreate: vi.fn(),
  mockDelete: vi.fn(),
  mockPatch: vi.fn(),
  mockWatch: vi.fn(),
  mockReadPod: vi.fn(),
}));

vi.mock("@kubernetes/client-node", () => ({
  CustomObjectsApi: vi.fn(),
  // biome-ignore lint/complexity/useArrowFunction: constructor mock requires function keyword
  CoreV1Api: vi.fn().mockImplementation(function () {
    return { readNamespacedPod: mockReadPod };
  }),
  // biome-ignore lint/complexity/useArrowFunction: constructor mock requires function keyword
  Watch: vi.fn().mockImplementation(function () {
    return { watch: mockWatch };
  }),
}));

import type * as k8s from "@kubernetes/client-node";
import {
  LifecycleBusyError,
  RestoreVerificationError,
  SandboxClosedError,
  SandboxError,
  SandboxTimeoutError,
  SnapshotNotFoundError,
  SnapshotNotSuspendedError,
} from "../exceptions.js";
import { SandboxWithSnapshotSupport } from "../gke-extensions/snapshots/sandbox.js";
import { noopLogger } from "../logger.js";
import type { Sandbox } from "../sandbox.js";

const api = {
  getNamespacedCustomObject: mockGet,
  listNamespacedCustomObject: mockList,
  createNamespacedCustomObject: mockCreate,
  deleteNamespacedCustomObject: mockDelete,
  patchNamespacedCustomObject: mockPatch,
} as unknown as k8s.CustomObjectsApi;

const kubeConfig = {
  makeApiClient: vi.fn().mockImplementation(() => ({
    readNamespacedPod: mockReadPod,
  })),
} as unknown as k8s.KubeConfig;

function fakeCore(overrides: Record<string, unknown> = {}): Sandbox {
  return {
    claimName: "claim",
    sandboxName: "sb",
    namespace: "ns",
    podName: "sb-pod",
    podIP: "10.0.0.1",
    serviceFQDN: "",
    isActive: true,
    isSuspended: vi.fn().mockResolvedValue(false),
    suspend: vi.fn().mockResolvedValue(undefined),
    resume: vi.fn().mockResolvedValue(undefined),
    close: vi.fn().mockResolvedValue(undefined),
    closeLocal: vi.fn().mockResolvedValue(undefined),
    ...overrides,
  } as unknown as Sandbox;
}

function newWrapper(core: Sandbox = fakeCore(), onClosed?: () => void) {
  return new SandboxWithSnapshotSupport(core, {
    customObjectsApi: api,
    kubeConfig,
    logger: noopLogger,
    onClosed,
    claimUID: "claim-uid",
  });
}

function k8sError(code: number): Error {
  return Object.assign(new Error(`status ${code}`), { code });
}

function sandboxCR(pinned = ""): Record<string, unknown> {
  return {
    metadata: {
      name: "sb",
      annotations: { "agents.x-k8s.io/pod-name": "sb-pod" },
    },
    spec: {
      podTemplate: {
        metadata: {
          annotations: pinned ? { "podsnapshot.gke.io/ps-name": pinned } : {},
        },
      },
    },
    status: { selector: "agents.x-k8s.io/sandbox-name-hash=hash1" },
  };
}

function snapObj(
  name: string,
  created: string,
  ready = true,
): Record<string, unknown> {
  return {
    metadata: {
      name,
      creationTimestamp: created,
      labels: { "agents.x-k8s.io/sandbox-name-hash": "hash1" },
    },
    status: {
      conditions: [{ type: "Ready", status: ready ? "True" : "False" }],
    },
  };
}

const completeCond = {
  type: "Triggered",
  status: "True",
  reason: "Complete",
  lastTransitionTime: "2026-01-01T00:00:00Z",
};

/** Routes GETs by plural; podsnapshots are Ready and the pin has propagated. */
function routeGets(pinned = ""): void {
  mockGet.mockImplementation(({ plural }: { plural: string }) => {
    if (plural === "sandboxes") return Promise.resolve(sandboxCR(pinned));
    if (plural === "sandboxclaims") {
      return Promise.resolve({
        metadata: { name: "claim", resourceVersion: "1", uid: "claim-uid" },
        spec: {},
      });
    }
    return Promise.resolve(snapObj("snap-1", "2026-01-01T00:00:00Z"));
  });
}

beforeEach(() => {
  vi.clearAllMocks();
  routeGets();
  mockList.mockResolvedValue({
    metadata: { resourceVersion: "11" },
    items: [],
  });
  mockCreate.mockResolvedValue({ metadata: { resourceVersion: "10" } });
  mockPatch.mockResolvedValue({});
  mockDelete.mockResolvedValue({});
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
  mockReadPod.mockResolvedValue({
    status: {
      conditions: [
        {
          type: "PodRestored",
          status: "True",
          message: "restored from snap-1",
        },
      ],
    },
  });
});

afterEach(() => {
  vi.useRealTimers();
});

describe("SandboxWithSnapshotSupport.suspend", () => {
  it("snapshots before suspending", async () => {
    mockList.mockImplementation(
      ({
        plural,
        fieldSelector,
      }: {
        plural: string;
        fieldSelector: string;
      }) => {
        if (plural === "podsnapshotmanualtriggers") {
          const name = fieldSelector.replace("metadata.name=", "");
          return Promise.resolve({
            metadata: { resourceVersion: "11" },
            items: [
              {
                metadata: { name },
                status: {
                  conditions: [completeCond],
                  snapshotCreated: { name: "snap-1" },
                },
              },
            ],
          });
        }
        return Promise.resolve({ items: [] });
      },
    );
    const core = fakeCore();
    await newWrapper(core).suspend();
    expect(mockCreate).toHaveBeenCalledTimes(1);
    expect(mockCreate.mock.calls[0][0].body.metadata.name).toMatch(
      /^suspend-sb-\d{8}-\d{6}-[0-9a-f]{8}$/,
    );
    expect(core.suspend).toHaveBeenCalledTimes(1);
  });

  it("skips the snapshot when already suspended", async () => {
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    await newWrapper(core).suspend();
    expect(mockCreate).not.toHaveBeenCalled();
    expect(core.suspend).toHaveBeenCalledTimes(1);
  });

  it("skips the snapshot with snapshotBeforeSuspend=false", async () => {
    const core = fakeCore();
    await newWrapper(core).suspend({ snapshotBeforeSuspend: false });
    expect(mockCreate).not.toHaveBeenCalled();
    expect(core.suspend).toHaveBeenCalledTimes(1);
  });

  it("aborts before suspending when the snapshot fails", async () => {
    mockList.mockImplementation(
      ({
        plural,
        fieldSelector,
      }: {
        plural: string;
        fieldSelector: string;
      }) => {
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
                      status: "False",
                      reason: "Failed",
                      message: "boom",
                    },
                  ],
                },
              },
            ],
          });
        }
        return Promise.resolve({ items: [] });
      },
    );
    const core = fakeCore();
    await expect(newWrapper(core).suspend()).rejects.toBeInstanceOf(
      SandboxError,
    );
    expect(core.suspend).not.toHaveBeenCalled();
  });

  it("gives each phase its own budget by default", async () => {
    mockList.mockImplementation(
      ({
        plural,
        fieldSelector,
      }: {
        plural: string;
        fieldSelector: string;
      }) => {
        if (plural === "podsnapshotmanualtriggers") {
          const name = fieldSelector.replace("metadata.name=", "");
          return Promise.resolve({
            metadata: { resourceVersion: "11" },
            items: [
              {
                metadata: { name },
                status: {
                  conditions: [completeCond],
                  snapshotCreated: { name: "snap-1" },
                },
              },
            ],
          });
        }
        return Promise.resolve({ items: [] });
      },
    );
    const core = fakeCore();
    await newWrapper(core).suspend();
    // No whole-operation deadline: the core suspend applies its own budget.
    const arg = (core.suspend as ReturnType<typeof vi.fn>).mock.calls[0][0];
    expect(arg.timeoutMs).toBeUndefined();
    expect(arg.signal).toBeInstanceOf(AbortSignal);
  });

  it("an explicit timeoutMs bounds the whole suspend", async () => {
    const core = fakeCore();
    await newWrapper(core).suspend({
      snapshotBeforeSuspend: false,
      timeoutMs: 5_000,
    });
    const arg = (core.suspend as ReturnType<typeof vi.fn>).mock.calls[0][0];
    expect(arg.timeoutMs).toBeGreaterThan(0);
    expect(arg.timeoutMs).toBeLessThanOrEqual(5_000);
  });

  it("fails when the name hash is missing", async () => {
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") {
        return Promise.resolve({ metadata: { name: "sb" }, status: {} });
      }
      return Promise.resolve({});
    });
    const core = fakeCore();
    await expect(newWrapper(core).suspend()).rejects.toBeInstanceOf(
      SandboxError,
    );
    expect(core.suspend).not.toHaveBeenCalled();
  });
});

describe("SandboxWithSnapshotSupport.resume", () => {
  it("restores from the latest snapshot and verifies the restore", async () => {
    routeGets("snap-new");
    mockList.mockResolvedValue({
      items: [
        snapObj("snap-old", "2026-01-01T00:00:00Z"),
        snapObj("snap-new", "2026-01-03T00:00:00Z"),
      ],
    });
    mockReadPod.mockResolvedValue({
      status: {
        conditions: [
          {
            type: "PodRestored",
            status: "True",
            message: "restored from snap-new",
          },
        ],
      },
    });
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    const result = await newWrapper(core).resume();
    expect(result).toEqual({
      restoredFromSnapshot: true,
      snapshotUID: "snap-new",
    });
    expect(core.resume).toHaveBeenCalledTimes(1);
    // Pins the latest UID, then clears it best-effort on the way out.
    const pinBody = mockPatch.mock.calls[0][0].body;
    expect(pinBody[2].value.annotations["podsnapshot.gke.io/ps-name"]).toBe(
      "snap-new",
    );
    const clearBody = mockPatch.mock.calls[1][0].body;
    expect(clearBody).toEqual([
      {
        op: "test",
        path: "/spec/additionalPodMetadata/annotations/podsnapshot.gke.io~1ps-name",
        value: "snap-new",
      },
      {
        op: "remove",
        path: "/spec/additionalPodMetadata/annotations/podsnapshot.gke.io~1ps-name",
      },
    ]);
  });

  it("starts fresh when there are no snapshots", async () => {
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    const result = await newWrapper(core).resume();
    expect(result).toEqual({ restoredFromSnapshot: false, snapshotUID: "" });
    // Clears any stale restore annotation before resuming.
    const body = mockPatch.mock.calls[0][0].body;
    expect(body[2].value.annotations).toEqual({});
    expect(mockReadPod).not.toHaveBeenCalled();
  });

  it("passes through when already running", async () => {
    const core = fakeCore();
    const result = await newWrapper(core).resume();
    expect(result).toEqual({ restoredFromSnapshot: false, snapshotUID: "" });
    expect(core.resume).toHaveBeenCalledTimes(1);
    expect(mockPatch).not.toHaveBeenCalled();
  });

  it("fails verification but still clears the pin", async () => {
    routeGets("snap-1");
    mockList.mockResolvedValue({
      items: [snapObj("snap-1", "2026-01-01T00:00:00Z")],
    });
    mockReadPod.mockResolvedValue({ status: { conditions: [] } });
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    const err = await newWrapper(core)
      .resume()
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(SandboxError);
    expect((err as SandboxError).cause).toBeInstanceOf(
      RestoreVerificationError,
    );
    expect(mockPatch).toHaveBeenCalledTimes(2);
    expect(mockPatch.mock.calls[1][0].body[0].op).toBe("test");
  });

  it("preserves SandboxTimeoutError from the snapshot list", async () => {
    mockList.mockImplementation(() => new Promise(() => {}));
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    vi.useFakeTimers();
    const pending = newWrapper(core).resume({ timeoutMs: 100 });
    const assertion =
      expect(pending).rejects.toBeInstanceOf(SandboxTimeoutError);
    await vi.advanceTimersByTimeAsync(200);
    await assertion;
  });

  it("rejects a concurrent resume", async () => {
    let releaseResume: (() => void) | undefined;
    const core = fakeCore({
      isSuspended: vi.fn().mockResolvedValue(true),
      resume: vi.fn().mockImplementation(
        () =>
          new Promise<void>((resolve) => {
            releaseResume = resolve;
          }),
      ),
    });
    const wrapper = newWrapper(core);
    const first = wrapper.resume();
    // Let the first call reach core.resume.
    await vi.waitFor(() => expect(core.resume).toHaveBeenCalled());
    await expect(wrapper.resume()).rejects.toThrow(/in progress/);
    releaseResume?.();
    await first;
  });

  it("rejects a concurrent lifecycle operation with LifecycleBusyError", async () => {
    let releaseResume: (() => void) | undefined;
    const core = fakeCore({
      isSuspended: vi.fn().mockResolvedValue(true),
      resume: vi.fn().mockImplementation(
        () =>
          new Promise<void>((resolve) => {
            releaseResume = resolve;
          }),
      ),
    });
    const wrapper = newWrapper(core);
    const first = wrapper.resume();
    await vi.waitFor(() => expect(core.resume).toHaveBeenCalled());
    await expect(wrapper.suspend()).rejects.toBeInstanceOf(LifecycleBusyError);
    await expect(wrapper.restore("snap-1")).rejects.toBeInstanceOf(
      LifecycleBusyError,
    );
    releaseResume?.();
    await first;
  });

  it("rejects a suspend that overlaps a restore", async () => {
    let releaseResume: (() => void) | undefined;
    const core = fakeCore({
      isSuspended: vi.fn().mockResolvedValue(true),
      resume: vi.fn().mockImplementation(
        () =>
          new Promise<void>((resolve) => {
            releaseResume = resolve;
          }),
      ),
    });
    const wrapper = newWrapper(core);
    const first = wrapper.resume();
    await vi.waitFor(() => expect(core.resume).toHaveBeenCalled());
    await expect(wrapper.suspend()).rejects.toThrow(/in progress/);
    expect(core.suspend).not.toHaveBeenCalled();
    releaseResume?.();
    await first;
  });

  it("shares the lifecycle lock between wrappers of the same claim", async () => {
    let releaseResume: (() => void) | undefined;
    const core = fakeCore({
      isSuspended: vi.fn().mockResolvedValue(true),
      resume: vi.fn().mockImplementation(
        () =>
          new Promise<void>((resolve) => {
            releaseResume = resolve;
          }),
      ),
    });
    const lifecycleState = { busy: false };
    const deps = {
      customObjectsApi: api,
      kubeConfig,
      logger: noopLogger,
      lifecycleState,
      claimUID: "claim-uid",
    };
    const w1 = new SandboxWithSnapshotSupport(core, deps);
    const w2 = new SandboxWithSnapshotSupport(fakeCore(), deps);
    const first = w1.resume();
    await vi.waitFor(() => expect(core.resume).toHaveBeenCalled());
    await expect(w2.restore("snap-1")).rejects.toThrow(/in progress/);
    releaseResume?.();
    await first;
  });

  it("does not leave the lifecycle lock set after an invalid timeoutMs", async () => {
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    const wrapper = newWrapper(core);
    await expect(wrapper.resume({ timeoutMs: -1 })).rejects.toBeInstanceOf(
      SandboxError,
    );
    await expect(wrapper.resume()).resolves.toEqual({
      restoredFromSnapshot: false,
      snapshotUID: "",
    });
  });
});

describe("SandboxWithSnapshotSupport.restore", () => {
  it("restores a specific snapshot", async () => {
    routeGets("snap-1");
    mockList.mockResolvedValue({
      items: [snapObj("snap-1", "2026-01-01T00:00:00Z")],
    });
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    const result = await newWrapper(core).restore("snap-1");
    expect(result).toEqual({
      restoredFromSnapshot: true,
      snapshotUID: "snap-1",
    });
    expect(mockList).toHaveBeenCalledWith(
      expect.objectContaining({ labelSelector: expect.any(String) }),
    );
  });

  it("rejects an unknown snapshot", async () => {
    mockList.mockResolvedValue({ items: [] });
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    await expect(newWrapper(core).restore("nope")).rejects.toBeInstanceOf(
      SnapshotNotFoundError,
    );
  });

  it("rejects a running sandbox", async () => {
    mockList.mockResolvedValue({
      items: [snapObj("snap-1", "2026-01-01T00:00:00Z")],
    });
    const core = fakeCore();
    await expect(newWrapper(core).restore("snap-1")).rejects.toBeInstanceOf(
      SnapshotNotSuspendedError,
    );
    expect(core.resume).not.toHaveBeenCalled();
  });

  it("waits for a NotReady snapshot to become Ready", async () => {
    mockList.mockResolvedValue({
      items: [snapObj("snap-1", "2026-01-01T00:00:00Z", false)],
    });
    let ready = false;
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxes") return Promise.resolve(sandboxCR("snap-1"));
      if (plural === "sandboxclaims") {
        return Promise.resolve({
          metadata: { name: "claim", uid: "claim-uid", resourceVersion: "1" },
          spec: {},
        });
      }
      return Promise.resolve(snapObj("snap-1", "2026-01-01T00:00:00Z", ready));
    });
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    vi.useFakeTimers();
    const pending = newWrapper(core).restore("snap-1");
    await vi.advanceTimersByTimeAsync(500);
    // The readiness gate must hold: no resume before the snapshot is Ready.
    expect(core.resume).not.toHaveBeenCalled();
    ready = true;
    await vi.advanceTimersByTimeAsync(500);
    await expect(pending).resolves.toEqual({
      restoredFromSnapshot: true,
      snapshotUID: "snap-1",
    });
  });
});

describe("SandboxWithSnapshotSupport.close", () => {
  it("cleans up recorded triggers before deleting the claim", async () => {
    mockList.mockImplementation(
      ({
        plural,
        fieldSelector,
      }: {
        plural: string;
        fieldSelector: string;
      }) => {
        if (plural === "podsnapshotmanualtriggers") {
          const name = fieldSelector.replace("metadata.name=", "");
          return Promise.resolve({
            metadata: { resourceVersion: "11" },
            items: [
              {
                metadata: { name },
                status: {
                  conditions: [completeCond],
                  snapshotCreated: { name: "snap-1" },
                },
              },
            ],
          });
        }
        return Promise.resolve({ items: [] });
      },
    );
    const onClosed = vi.fn();
    const core = fakeCore();
    const wrapper = newWrapper(core, onClosed);
    await wrapper.snapshots.create("x");
    mockDelete.mockClear();
    await wrapper.close();
    expect(mockDelete).toHaveBeenCalledTimes(1);
    expect(mockDelete.mock.calls[0][0].plural).toBe(
      "podsnapshotmanualtriggers",
    );
    expect(core.close).toHaveBeenCalledTimes(1);
    expect(onClosed).toHaveBeenCalledTimes(1);
  });

  it("still deletes the claim when trigger cleanup fails", async () => {
    mockList.mockImplementation(
      ({
        plural,
        fieldSelector,
      }: {
        plural: string;
        fieldSelector: string;
      }) => {
        if (plural === "podsnapshotmanualtriggers") {
          const name = fieldSelector.replace("metadata.name=", "");
          return Promise.resolve({
            metadata: { resourceVersion: "11" },
            items: [
              {
                metadata: { name },
                status: {
                  conditions: [completeCond],
                  snapshotCreated: { name: "snap-1" },
                },
              },
            ],
          });
        }
        return Promise.resolve({ items: [] });
      },
    );
    const core = fakeCore();
    const wrapper = newWrapper(core);
    await wrapper.snapshots.create("x");
    mockDelete.mockRejectedValue(k8sError(500));
    vi.useFakeTimers();
    const pending = wrapper.close();
    await vi.advanceTimersByTimeAsync(3_000);
    await pending;
    expect(core.close).toHaveBeenCalledTimes(1);
  });

  it("proceeds to core.close when a snapshot POST hangs, keeping the cache entry", async () => {
    let resolvePost: ((v: unknown) => void) | undefined;
    mockCreate.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePost = resolve;
        }),
    );
    const core = fakeCore();
    const onClosed = vi.fn();
    const wrapper = newWrapper(core, onClosed);
    // Fake timers from the start so the create's budget timer is fake too.
    vi.useFakeTimers();
    const creating = wrapper.snapshots.create("x");
    const settled = creating.then(
      () => {},
      () => {},
    );
    await vi.advanceTimersByTimeAsync(1);
    expect(mockCreate).toHaveBeenCalled();
    const pending = wrapper.close();
    await vi.advanceTimersByTimeAsync(31_000);
    await pending;
    expect(core.close).toHaveBeenCalledTimes(1);
    expect(onClosed).not.toHaveBeenCalled();
    // Settle the hung POST so no real timer or pending operation leaks.
    resolvePost?.({ metadata: { resourceVersion: "10" } });
    await vi.advanceTimersByTimeAsync(1);
    await settled;
  });

  it("does not submit a snapshot when released during the hash read", async () => {
    let releaseHash: ((v: unknown) => void) | undefined;
    mockGet.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          releaseHash = resolve;
        }),
    );
    const core = fakeCore();
    const wrapper = newWrapper(core);
    const pending = wrapper.suspend();
    const settled = pending.then(
      () => {},
      () => {},
    );
    await vi.waitFor(() => expect(mockGet).toHaveBeenCalled());
    await wrapper.closeLocal();
    releaseHash?.(sandboxCR());
    await settled;
    await expect(pending).rejects.toBeInstanceOf(SandboxClosedError);
    expect(mockCreate).not.toHaveBeenCalled();
  });

  it("blocks snapshot admission after closeLocal", async () => {
    const core = fakeCore();
    const wrapper = newWrapper(core);
    await wrapper.closeLocal();
    expect(() => wrapper.snapshots).toThrow(SandboxClosedError);
    expect(core.closeLocal).toHaveBeenCalledTimes(1);
  });

  it("rejects resume and restore from a released handle before any pin", async () => {
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    const wrapper = newWrapper(core);
    await wrapper.closeLocal();
    await expect(wrapper.resume()).rejects.toBeInstanceOf(SandboxClosedError);
    await expect(wrapper.restore("snap-1")).rejects.toBeInstanceOf(
      SandboxClosedError,
    );
    expect(mockPatch).not.toHaveBeenCalled();
  });

  it("rejects pinning when the attached claim identity is unverified", async () => {
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    const wrapper = new SandboxWithSnapshotSupport(core, {
      customObjectsApi: api,
      kubeConfig,
      logger: noopLogger,
    });
    await expect(wrapper.resume()).rejects.toThrow(/unverified/);
    await expect(wrapper.resume()).rejects.toThrow(/getSandbox/);
    expect(mockPatch).not.toHaveBeenCalled();
  });

  it("reads PodRestored on claim-less resume instead of assuming fresh", async () => {
    const core = fakeCore({
      claimName: "",
      isSuspended: vi.fn().mockResolvedValue(true),
    });
    const result = await newWrapper(core).resume();
    // Without a pin the controller restores from the latest snapshot, so the
    // PodRestored condition (default mock: True) decides the result.
    expect(result).toEqual({ restoredFromSnapshot: true, snapshotUID: "" });
    expect(core.resume).toHaveBeenCalledTimes(1);
    expect(mockReadPod).toHaveBeenCalledTimes(1);
    expect(mockPatch).not.toHaveBeenCalled();
    expect(mockList).not.toHaveBeenCalled();
  });

  it("reports a fresh start on claim-less resume when PodRestored is absent", async () => {
    mockReadPod.mockResolvedValue({ status: { conditions: [] } });
    const core = fakeCore({
      claimName: "",
      isSuspended: vi.fn().mockResolvedValue(true),
    });
    const result = await newWrapper(core).resume();
    expect(result).toEqual({ restoredFromSnapshot: false, snapshotUID: "" });
    expect(mockPatch).not.toHaveBeenCalled();
  });

  it("cleans up an ambiguous pin failure and rethrows the original error", async () => {
    routeGets("snap-1");
    mockList.mockResolvedValue({
      items: [snapObj("snap-1", "2026-01-01T00:00:00Z")],
    });
    const networkError = new Error("socket hang up");
    mockPatch.mockRejectedValueOnce(networkError).mockResolvedValue({});
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    const err = await newWrapper(core)
      .resume()
      .catch((e: unknown) => e);
    expect((err as SandboxError).cause).toBe(networkError);
    // The best-effort removal ran after the ambiguous failure.
    expect(mockPatch).toHaveBeenCalledTimes(2);
    expect(mockPatch.mock.calls[1][0].body[0].op).toBe("test");
  });

  it("keeps the cache entry when trigger cleanup fails even if drained", async () => {
    mockList.mockImplementation(
      ({
        plural,
        fieldSelector,
      }: {
        plural: string;
        fieldSelector: string;
      }) => {
        if (plural === "podsnapshotmanualtriggers") {
          const name = fieldSelector.replace("metadata.name=", "");
          return Promise.resolve({
            metadata: { resourceVersion: "11" },
            items: [
              {
                metadata: { name },
                status: {
                  conditions: [completeCond],
                  snapshotCreated: { name: "snap-1" },
                },
              },
            ],
          });
        }
        return Promise.resolve({ items: [] });
      },
    );
    const core = fakeCore();
    const onClosed = vi.fn();
    const wrapper = newWrapper(core, onClosed);
    await wrapper.snapshots.create("x");
    mockDelete.mockRejectedValue(k8sError(500));
    vi.useFakeTimers();
    const pending = wrapper.close();
    await vi.advanceTimersByTimeAsync(5_000);
    await pending;
    expect(core.close).toHaveBeenCalledTimes(1);
    expect(onClosed).not.toHaveBeenCalled();
  });

  it("does not pin when the attached claim was replaced", async () => {
    mockGet.mockImplementation(({ plural }: { plural: string }) => {
      if (plural === "sandboxclaims") {
        return Promise.resolve({
          metadata: { name: "claim", uid: "replaced", resourceVersion: "1" },
          spec: {},
        });
      }
      if (plural === "sandboxes") return Promise.resolve(sandboxCR("snap-1"));
      return Promise.resolve(snapObj("snap-1", "2026-01-01T00:00:00Z"));
    });
    mockList.mockResolvedValue({
      items: [snapObj("snap-1", "2026-01-01T00:00:00Z")],
    });
    const core = fakeCore({ isSuspended: vi.fn().mockResolvedValue(true) });
    const wrapper = new SandboxWithSnapshotSupport(core, {
      customObjectsApi: api,
      kubeConfig,
      logger: noopLogger,
      claimUID: "claim-uid",
    });
    await expect(wrapper.resume()).rejects.toThrow(/replaced/);
    // No pin was written; only the best-effort value-tested removal ran.
    expect(mockPatch).toHaveBeenCalledTimes(1);
    expect(mockPatch.mock.calls[0][0].body[0].op).toBe("test");
    expect(mockPatch.mock.calls[0][0].body[1].op).toBe("remove");
  });

  it("delegates identity and closeLocal to the core handle", () => {
    const core = fakeCore();
    const wrapper = newWrapper(core);
    expect(wrapper.claimName).toBe("claim");
    expect(wrapper.sandboxName).toBe("sb");
    expect(wrapper.namespace).toBe("ns");
    expect(wrapper.isActive).toBe(true);
    void wrapper.closeLocal();
    expect(core.closeLocal).toHaveBeenCalledTimes(1);
  });

  it("forwards every public core member (compile-time guard)", () => {
    // Fails typecheck when the core Sandbox gains a public member the
    // wrapper does not forward. The excluded members are @internal checks that
    // only the core client calls.
    type Internal = "matchesClaimUid" | "matchesSandboxUid";
    type NoMissing =
      Exclude<
        keyof Sandbox,
        keyof SandboxWithSnapshotSupport | Internal
      > extends never
        ? true
        : false;
    const guard: NoMissing = true;
    expect(guard).toBe(true);
  });
});
