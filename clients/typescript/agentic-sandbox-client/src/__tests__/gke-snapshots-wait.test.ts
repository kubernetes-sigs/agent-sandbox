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

const { mockGet, mockPatch, mockReadPod } = vi.hoisted(() => ({
  mockGet: vi.fn(),
  mockPatch: vi.fn(),
  mockReadPod: vi.fn(),
}));

vi.mock("@kubernetes/client-node", () => ({
  CustomObjectsApi: vi.fn(),
  CoreV1Api: vi.fn(),
  Watch: vi.fn(),
}));

import type * as k8s from "@kubernetes/client-node";
import {
  RestoreVerificationError,
  SandboxError,
  SandboxNotFoundError,
  SandboxTimeoutError,
} from "../exceptions.js";
import {
  resolveNameHash,
  resolvePodName,
} from "../gke-extensions/snapshots/identity.js";
import {
  checkPodRestored,
  clearRestoreAnnotationIf,
  patchRestoreAnnotation,
  waitForRestoreAnnotation,
} from "../gke-extensions/snapshots/wait.js";

const api = {
  getNamespacedCustomObject: mockGet,
  patchNamespacedCustomObject: mockPatch,
} as unknown as k8s.CustomObjectsApi;

const coreV1 = {
  readNamespacedPod: mockReadPod,
} as unknown as k8s.CoreV1Api;

function k8sError(code: number): Error {
  return Object.assign(new Error(`status ${code}`), { code });
}

beforeEach(() => {
  vi.clearAllMocks();
});

afterEach(() => {
  vi.useRealTimers();
});

describe("resolvePodName", () => {
  it("returns the pod-name annotation when set", async () => {
    mockGet.mockResolvedValue({
      metadata: {
        name: "sb",
        annotations: { "agents.x-k8s.io/pod-name": "sb-pod-abc" },
      },
    });
    await expect(resolvePodName(api, "ns", "sb")).resolves.toBe("sb-pod-abc");
    expect(mockGet).toHaveBeenCalledWith(
      expect.objectContaining({
        group: "agents.x-k8s.io",
        plural: "sandboxes",
        namespace: "ns",
        name: "sb",
      }),
    );
  });

  it("falls back to the sandbox name without the annotation", async () => {
    mockGet.mockResolvedValue({ metadata: { name: "sb" } });
    await expect(resolvePodName(api, "ns", "sb")).resolves.toBe("sb");
  });

  it("wraps read failures", async () => {
    mockGet.mockRejectedValue(k8sError(500));
    await expect(resolvePodName(api, "ns", "sb")).rejects.toBeInstanceOf(
      SandboxError,
    );
  });
});

describe("resolveNameHash", () => {
  it("parses the hash from status.selector", async () => {
    mockGet.mockResolvedValue({
      metadata: { name: "sb" },
      status: {
        selector:
          "agents.x-k8s.io/sandbox-name=other,agents.x-k8s.io/sandbox-name-hash=abc123",
      },
    });
    await expect(resolveNameHash(api, "ns", "sb")).resolves.toBe("abc123");
  });

  it("rejects when the selector lacks the hash label", async () => {
    mockGet.mockResolvedValue({
      metadata: { name: "sb" },
      status: { selector: "agents.x-k8s.io/sandbox-name=other" },
    });
    await expect(resolveNameHash(api, "ns", "sb")).rejects.toBeInstanceOf(
      SandboxError,
    );
  });

  it("wraps read failures", async () => {
    mockGet.mockRejectedValue(k8sError(404));
    await expect(resolveNameHash(api, "ns", "sb")).rejects.toBeInstanceOf(
      SandboxError,
    );
  });
});

describe("patchRestoreAnnotation", () => {
  it("pins the snapshot UID with uid/resourceVersion-guarded JSON Patch", async () => {
    mockGet.mockResolvedValue({
      metadata: { name: "claim", uid: "claim-uid", resourceVersion: "42" },
      spec: {
        additionalPodMetadata: {
          labels: { app: "demo" },
          annotations: { "other/keep": "yes" },
        },
      },
    });
    mockPatch.mockResolvedValue({});
    await patchRestoreAnnotation(api, "ns", "claim", "snap-1");
    expect(mockPatch).toHaveBeenCalledWith(
      expect.objectContaining({
        group: "extensions.agents.x-k8s.io",
        plural: "sandboxclaims",
        name: "claim",
        body: [
          { op: "test", path: "/metadata/uid", value: "claim-uid" },
          { op: "test", path: "/metadata/resourceVersion", value: "42" },
          {
            op: "add",
            path: "/spec/additionalPodMetadata",
            value: {
              labels: { app: "demo" },
              annotations: {
                "other/keep": "yes",
                "podsnapshot.gke.io/ps-name": "snap-1",
              },
            },
          },
        ],
      }),
    );
  });

  it("removes the annotation when uid is empty", async () => {
    mockGet.mockResolvedValue({
      metadata: { name: "claim", uid: "claim-uid", resourceVersion: "7" },
      spec: {
        additionalPodMetadata: {
          annotations: { "podsnapshot.gke.io/ps-name": "stale" },
        },
      },
    });
    mockPatch.mockResolvedValue({});
    await patchRestoreAnnotation(api, "ns", "claim", "");
    const body = mockPatch.mock.calls[0][0].body as Array<{
      op: string;
      path?: string;
      value?: unknown;
    }>;
    expect(body[0]).toEqual({
      op: "test",
      path: "/metadata/uid",
      value: "claim-uid",
    });
    expect(body[1]).toEqual({
      op: "test",
      path: "/metadata/resourceVersion",
      value: "7",
    });
    expect(body[2].op).toBe("add");
    expect(
      (body[2].value as { annotations?: Record<string, string> }).annotations,
    ).toEqual({});
  });

  it("rejects when the claim was replaced before the first read", async () => {
    mockGet.mockResolvedValue({
      metadata: { name: "claim", uid: "replaced", resourceVersion: "1" },
      spec: {},
    });
    await expect(
      patchRestoreAnnotation(
        api,
        "ns",
        "claim",
        "snap-1",
        undefined,
        "original",
      ),
    ).rejects.toThrow(/replaced/);
    expect(mockPatch).not.toHaveBeenCalled();
  });

  it("retries on conflict and succeeds with a fresh resourceVersion", async () => {
    mockGet
      .mockResolvedValueOnce({
        metadata: { name: "claim", resourceVersion: "1" },
        spec: {},
      })
      .mockResolvedValueOnce({
        metadata: { name: "claim", resourceVersion: "2" },
        spec: {},
      });
    mockPatch.mockRejectedValueOnce(k8sError(409)).mockResolvedValueOnce({});
    await patchRestoreAnnotation(api, "ns", "claim", "snap-1");
    expect(mockPatch).toHaveBeenCalledTimes(2);
    expect(mockPatch.mock.calls[1][0].body[1].value).toBe("2");
  });

  it("retries a failed test op returned as 422", async () => {
    mockGet.mockResolvedValue({
      metadata: { name: "claim", uid: "u1", resourceVersion: "1" },
      spec: {},
    });
    mockPatch.mockRejectedValueOnce(k8sError(422)).mockResolvedValueOnce({});
    await patchRestoreAnnotation(api, "ns", "claim", "snap-1");
    expect(mockPatch).toHaveBeenCalledTimes(2);
  });

  it("keeps the original claim UID across retries", async () => {
    mockGet
      .mockResolvedValueOnce({
        metadata: { name: "claim", uid: "u1", resourceVersion: "1" },
        spec: {},
      })
      .mockResolvedValueOnce({
        metadata: { name: "claim", uid: "u2", resourceVersion: "2" },
        spec: {},
      })
      .mockResolvedValueOnce({
        metadata: { name: "claim", uid: "u2", resourceVersion: "3" },
        spec: {},
      });
    mockPatch.mockRejectedValue(k8sError(422));
    await expect(
      patchRestoreAnnotation(api, "ns", "claim", "snap-1"),
    ).rejects.toBeInstanceOf(SandboxError);
    expect(mockPatch).toHaveBeenCalledTimes(3);
    for (const call of mockPatch.mock.calls) {
      expect(call[0].body[0]).toEqual({
        op: "test",
        path: "/metadata/uid",
        value: "u1",
      });
    }
  });

  it("does not PATCH when cancelled during the claim read", async () => {
    const controller = new AbortController();
    let releaseGet: ((v: unknown) => void) | undefined;
    mockGet.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          releaseGet = resolve;
        }),
    );
    const pending = patchRestoreAnnotation(
      api,
      "ns",
      "claim",
      "snap-1",
      controller.signal,
    );
    const settled = pending.then(
      () => {},
      () => {},
    );
    await vi.waitFor(() => expect(mockGet).toHaveBeenCalled());
    controller.abort();
    releaseGet?.({
      metadata: { name: "claim", uid: "u1", resourceVersion: "1" },
      spec: {},
    });
    await settled;
    await expect(pending).rejects.toBeDefined();
    expect(mockPatch).not.toHaveBeenCalled();
  });

  it("wraps non-conflict patch failures", async () => {
    mockGet.mockResolvedValue({
      metadata: { name: "claim", resourceVersion: "1" },
      spec: {},
    });
    mockPatch.mockRejectedValue(k8sError(403));
    await expect(
      patchRestoreAnnotation(api, "ns", "claim", "snap-1"),
    ).rejects.toBeInstanceOf(SandboxError);
  });
});

describe("clearRestoreAnnotationIf", () => {
  const escapedPath =
    "/spec/additionalPodMetadata/annotations/podsnapshot.gke.io~1ps-name";

  it("issues an atomic test+remove patch", async () => {
    mockPatch.mockResolvedValue({});
    await clearRestoreAnnotationIf(api, "ns", "claim", "snap-1");
    expect(mockPatch).toHaveBeenCalledWith(
      expect.objectContaining({
        name: "claim",
        body: [
          { op: "test", path: escapedPath, value: "snap-1" },
          { op: "remove", path: escapedPath },
        ],
      }),
    );
  });

  it.each([404, 409, 422])("tolerates status %i", async (code) => {
    mockPatch.mockRejectedValue(k8sError(code));
    await expect(
      clearRestoreAnnotationIf(api, "ns", "claim", "snap-1"),
    ).resolves.toBeUndefined();
  });

  it("throws on other failures", async () => {
    mockPatch.mockRejectedValue(k8sError(500));
    await expect(
      clearRestoreAnnotationIf(api, "ns", "claim", "snap-1"),
    ).rejects.toBeInstanceOf(SandboxError);
  });
});

describe("waitForRestoreAnnotation", () => {
  function sandboxWithAnnotation(value: string | undefined) {
    return {
      metadata: { name: "sb" },
      spec: {
        podTemplate: {
          metadata: {
            annotations:
              value === undefined
                ? {}
                : { "podsnapshot.gke.io/ps-name": value },
          },
        },
      },
    };
  }

  it("resolves once the annotation propagates", async () => {
    mockGet
      .mockResolvedValueOnce(sandboxWithAnnotation(undefined))
      .mockResolvedValueOnce(sandboxWithAnnotation("snap-1"));
    vi.useFakeTimers();
    const pending = waitForRestoreAnnotation(api, "ns", "sb", "snap-1");
    await vi.advanceTimersByTimeAsync(500);
    await expect(pending).resolves.toBeUndefined();
  });

  it("accepts removal when want is empty", async () => {
    mockGet.mockResolvedValue(sandboxWithAnnotation(undefined));
    await expect(
      waitForRestoreAnnotation(api, "ns", "sb", ""),
    ).resolves.toBeUndefined();
  });

  it("times out when the annotation never propagates", async () => {
    mockGet.mockResolvedValue(sandboxWithAnnotation("other"));
    vi.useFakeTimers();
    const pending = waitForRestoreAnnotation(api, "ns", "sb", "snap-1");
    const assertion =
      expect(pending).rejects.toBeInstanceOf(SandboxTimeoutError);
    await vi.advanceTimersByTimeAsync(31_000);
    await assertion;
  });

  it("rejects a matching response received after the propagation cap", async () => {
    let releaseGet: ((v: unknown) => void) | undefined;
    mockGet.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          releaseGet = resolve;
        }),
    );
    vi.useFakeTimers();
    const pending = waitForRestoreAnnotation(api, "ns", "sb", "snap-1");
    const assertion =
      expect(pending).rejects.toBeInstanceOf(SandboxTimeoutError);
    await vi.advanceTimersByTimeAsync(31_000);
    releaseGet?.(sandboxWithAnnotation("snap-1"));
    await assertion;
  });

  it("rejects with SandboxNotFoundError when the sandbox is gone", async () => {
    mockGet.mockRejectedValue(k8sError(404));
    await expect(
      waitForRestoreAnnotation(api, "ns", "sb", "snap-1"),
    ).rejects.toBeInstanceOf(SandboxNotFoundError);
  });
});

describe("checkPodRestored", () => {
  it("passes when PodRestored=True names the snapshot", async () => {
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
    await expect(
      checkPodRestored(coreV1, "ns", "pod", "snap-1"),
    ).resolves.toBeUndefined();
  });

  it("rejects when the message names a different snapshot", async () => {
    mockReadPod.mockResolvedValue({
      status: {
        conditions: [
          {
            type: "PodRestored",
            status: "True",
            message: "restored from snap-2",
          },
        ],
      },
    });
    await expect(
      checkPodRestored(coreV1, "ns", "pod", "snap-1"),
    ).rejects.toBeInstanceOf(RestoreVerificationError);
  });

  it("rejects when PodRestored is not True", async () => {
    mockReadPod.mockResolvedValue({
      status: {
        conditions: [
          { type: "PodRestored", status: "False", reason: "Failed" },
        ],
      },
    });
    await expect(
      checkPodRestored(coreV1, "ns", "pod", "snap-1"),
    ).rejects.toBeInstanceOf(RestoreVerificationError);
  });

  it("rejects a fresh pod without the condition", async () => {
    mockReadPod.mockResolvedValue({
      status: { conditions: [{ type: "Ready", status: "True" }] },
    });
    await expect(
      checkPodRestored(coreV1, "ns", "pod", "snap-1"),
    ).rejects.toBeInstanceOf(RestoreVerificationError);
  });

  it("wraps pod read failures", async () => {
    mockReadPod.mockRejectedValue(k8sError(500));
    await expect(
      checkPodRestored(coreV1, "ns", "pod", "snap-1"),
    ).rejects.toBeInstanceOf(SandboxError);
  });
});
