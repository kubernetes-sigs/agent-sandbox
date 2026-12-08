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

import { once } from "node:events";
import { createServer } from "node:http";
import * as k8s from "@kubernetes/client-node";
import { describe, expect, it, vi } from "vitest";
import {
  SandboxClosedError,
  SandboxError,
  SandboxNotFoundError,
  SandboxTimeoutError,
} from "../exceptions.js";
import { normalizeSandboxdOptions, Sandbox } from "../sandbox.js";
import { SandboxClient } from "../sandbox-client.js";
import {
  compareStorageQuantities,
  parseStorageQuantity,
} from "../volume-expansion.js";

function sandboxObject(uid = "sandbox-uid") {
  return {
    apiVersion: "agents.x-k8s.io/v1beta1",
    kind: "Sandbox",
    metadata: {
      uid,
      name: "test-sandbox",
      ownerReferences: [
        {
          apiVersion: "extensions.agents.x-k8s.io/v1beta1",
          kind: "SandboxClaim",
          name: "test-claim",
          uid: "claim-uid",
          controller: true,
        },
      ],
    },
    spec: { volumeClaimTemplates: [{ metadata: { name: "workspace" } }] },
  };
}

function claim(
  request = "10Gi",
  capacity: string | null = "10Gi",
  options: {
    uid?: string;
    rv?: string;
    owner?: Partial<k8s.V1OwnerReference>;
    status?: string;
    conditions?: k8s.V1PersistentVolumeClaimCondition[];
  } = {},
): k8s.V1PersistentVolumeClaim {
  return {
    apiVersion: "v1",
    kind: "PersistentVolumeClaim",
    metadata: {
      name: "workspace-test-sandbox",
      uid: options.uid ?? "pvc-uid",
      resourceVersion: options.rv ?? "1",
      ownerReferences: [
        {
          apiVersion: "agents.x-k8s.io/v1beta1",
          kind: "Sandbox",
          name: "test-sandbox",
          uid: "sandbox-uid",
          controller: true,
          ...options.owner,
        },
      ],
    },
    spec: { resources: { requests: { storage: request } } },
    status: {
      capacity: capacity === null ? undefined : { storage: capacity },
      allocatedResourceStatuses: options.status
        ? { storage: options.status }
        : undefined,
      conditions: options.conditions,
    },
  };
}

function fixture(
  sandboxUid: string | null = "sandbox-uid",
  claimUid: string | null = "claim-uid",
) {
  const kubeConfig = new k8s.KubeConfig();
  const getSandbox = vi.fn().mockResolvedValue(sandboxObject());
  const read = vi.fn().mockResolvedValue(claim());
  const patch = vi.fn().mockResolvedValue(claim("30Gi"));
  const makeApi = vi.spyOn(kubeConfig, "makeApiClient").mockReturnValue({
    readNamespacedPersistentVolumeClaim: read,
    patchNamespacedPersistentVolumeClaim: patch,
  } as unknown as k8s.CoreV1Api);
  const sandbox = new Sandbox({
    claimName: "test-claim",
    claimUid: claimUid ?? undefined,
    sandboxName: "test-sandbox",
    sandboxUid: sandboxUid ?? undefined,
    podName: "test-sandbox",
    namespace: "team",
    customObjectsApi: {
      getNamespacedCustomObject: getSandbox,
    } as unknown as k8s.CustomObjectsApi,
    kubeConfig,
    sandboxdOptions: normalizeSandboxdOptions(),
    traceServiceName: "test",
    tracingManager: null,
  });
  return { sandbox, read, patch, getSandbox, makeApi };
}

describe("storage quantities", () => {
  it.each([
    ["1Gi", "1024Mi"],
    [".5Gi", "512Mi"],
    ["1.5Gi", "1536Mi"],
    ["1000M", "1e9"],
    ["0.1n", "1n"],
    ["1.01n", "2n"],
    ["8Ei", "9223372036854775807"],
    ["1e1000000000", "10E999999999"],
  ])("treats %s and %s as the same size", (a, b) => {
    expect(
      compareStorageQuantities(
        parseStorageQuantity(a),
        parseStorageQuantity(b),
      ),
    ).toBe(0);
  });

  it.each([
    ["1G", "1Gi"],
    ["9007199254740992", "9007199254740993"],
    ["8Ei", "9223372036854775808"],
  ])("sorts %s below %s", (a, b) => {
    expect(
      compareStorageQuantities(
        parseStorageQuantity(a),
        parseStorageQuantity(b),
      ),
    ).toBe(-1);
  });

  it.each([
    "1K",
    "NaN",
    "Infinity",
    "1e",
    "1.2.3Gi",
    "1Gi\n",
    "1e2147483648",
  ])("rejects invalid storage quantity %j", (quantity) =>
    expect(() => parseStorageQuantity(quantity)).toThrow(SandboxError));
});

describe("Sandbox.expandVolume()", () => {
  it("returns accepted and observed capacity while the volume is growing", async () => {
    const { sandbox, makeApi, patch } = fixture();
    await expect(sandbox.expandVolume("workspace", "30Gi")).resolves.toEqual({
      requestedCapacity: "30Gi",
      observedCapacity: "10Gi",
      resizeStatus: undefined,
      conditions: [],
      isComplete: false,
    });
    expect(makeApi).toHaveBeenCalledWith(k8s.CoreV1Api);
    expect(patch).toHaveBeenCalledWith(
      {
        name: "workspace-test-sandbox",
        namespace: "team",
        body: {
          metadata: { uid: "pvc-uid", resourceVersion: "1" },
          spec: { resources: { requests: { storage: "30Gi" } } },
        },
      },
      expect.anything(),
    );
  });

  it("returns progress without writing for repeated, equivalent or smaller targets", async () => {
    const { sandbox, read, patch } = fixture();
    read.mockResolvedValue(claim("1Gi", "1G"));
    for (const target of ["1Gi", "1024Mi", "1G"]) {
      await expect(
        sandbox.expandVolume("workspace", target),
      ).resolves.toMatchObject({
        requestedCapacity: "1Gi",
        observedCapacity: "1G",
        isComplete: false,
      });
    }
    expect(patch).not.toHaveBeenCalled();
  });

  it("leaves a concurrent larger request in place and revalidates the Sandbox", async () => {
    const { sandbox, getSandbox, read, patch } = fixture();
    patch.mockRejectedValueOnce({ code: 409 });
    read
      .mockResolvedValueOnce(claim())
      .mockResolvedValueOnce(claim("40Gi", "10Gi", { rv: "2" }));
    await expect(
      sandbox.expandVolume("workspace", "30Gi"),
    ).resolves.toMatchObject({
      requestedCapacity: "40Gi",
      isComplete: false,
    });
    expect(patch).toHaveBeenCalledTimes(1);
    expect(getSandbox).toHaveBeenCalledTimes(2);
  });

  it("retries a conflict with a fresh resource version when the target is still larger", async () => {
    const { sandbox, read, patch } = fixture();
    patch.mockRejectedValueOnce({ statusCode: 409 });
    read
      .mockResolvedValueOnce(claim())
      .mockResolvedValueOnce(claim("20Gi", "10Gi", { rv: "2" }));
    await expect(
      sandbox.expandVolume("workspace", "30Gi"),
    ).resolves.toMatchObject({
      requestedCapacity: "30Gi",
    });
    expect(patch).toHaveBeenCalledTimes(2);
    expect(patch.mock.calls[1][0].body.metadata).toEqual({
      uid: "pvc-uid",
      resourceVersion: "2",
    });
  });

  it("checks the original Sandbox UID before its first expansion", async () => {
    const { sandbox, getSandbox, read, patch } = fixture();
    getSandbox.mockResolvedValue(sandboxObject("replacement"));
    await expect(
      sandbox.expandVolume("workspace", "30Gi"),
    ).rejects.toBeInstanceOf(SandboxNotFoundError);
    expect(read).not.toHaveBeenCalled();
    expect(patch).not.toHaveBeenCalled();
  });

  it("refuses to use a lazily learned lifecycle UID for expansion", async () => {
    const { sandbox, read, patch } = fixture(null);
    await expect(sandbox.isSuspended()).resolves.toBe(false);
    await expect(sandbox.expandVolume("workspace", "30Gi")).rejects.toThrow(
      "has no UID from attachment",
    );
    expect(read).not.toHaveBeenCalled();
    expect(patch).not.toHaveBeenCalled();
  });

  it("rejects a Sandbox that lost the bound Claim owner before expansion", async () => {
    const { sandbox, read, patch } = fixture("sandbox-uid", "old-claim-uid");
    await expect(sandbox.expandVolume("workspace", "30Gi")).rejects.toThrow(
      "is no longer controlled by SandboxClaim",
    );
    expect(read).not.toHaveBeenCalled();
    expect(patch).not.toHaveBeenCalled();
  });

  it("requires a SandboxClaim UID before reading or changing a PVC", async () => {
    const { sandbox, getSandbox, read, patch } = fixture("sandbox-uid", null);
    await expect(sandbox.expandVolume("workspace", "30Gi")).rejects.toThrow(
      "has no SandboxClaim UID",
    );
    expect(getSandbox).not.toHaveBeenCalled();
    expect(read).not.toHaveBeenCalled();
    expect(patch).not.toHaveBeenCalled();
  });

  it("detects an intervening PVC replacement, even when it has the same controller", async () => {
    const { sandbox, read, patch } = fixture();
    patch.mockRejectedValueOnce({ code: 409 });
    read
      .mockResolvedValueOnce(claim())
      .mockResolvedValueOnce(
        claim("10Gi", "10Gi", { uid: "replacement", rv: "2" }),
      );
    await expect(sandbox.expandVolume("workspace", "30Gi")).rejects.toThrow(
      "identity changed",
    );
    expect(patch).toHaveBeenCalledTimes(1);
  });

  it.each([
    { uid: "other-sandbox" },
    { apiVersion: "other.io/v1" },
    { kind: "Pod" },
    { controller: false },
  ])("rejects a PVC with a different controller identity %o", async (owner) => {
    const { sandbox, read, patch } = fixture();
    read.mockResolvedValue(claim("10Gi", "10Gi", { owner }));
    await expect(sandbox.expandVolume("workspace", "30Gi")).rejects.toThrow(
      "is not controlled",
    );
    expect(patch).not.toHaveBeenCalled();
  });

  it("requires a real template and a positive input before writing", async () => {
    const { sandbox, read, patch } = fixture();
    await expect(sandbox.expandVolume("other", "30Gi")).rejects.toThrow(
      "no volume claim template",
    );
    await expect(sandbox.expandVolume("workspace", "0")).rejects.toThrow(
      "positive capacity",
    );
    await expect(sandbox.expandVolume("workspace", "-30Gi")).rejects.toThrow(
      "Invalid Kubernetes storage quantity",
    );
    expect(read).not.toHaveBeenCalled();
    expect(patch).not.toHaveBeenCalled();
  });

  it.each([
    403, 422, 409,
  ])("preserves API error %s as the cause", async (code) => {
    const { sandbox, patch } = fixture();
    const cause = Object.assign(new Error("Kubernetes error"), { code });
    patch.mockRejectedValue(cause);
    await expect(
      sandbox.expandVolume("workspace", "30Gi"),
    ).rejects.toMatchObject({ cause });
    expect(patch).toHaveBeenCalledTimes(code === 409 ? 5 : 1);
  });

  it("treats missing capacity, active errors and unrecognized resize state as incomplete", async () => {
    const { sandbox, read } = fixture();
    read
      .mockResolvedValueOnce(claim("10Gi", null))
      .mockResolvedValueOnce(
        claim("10Gi", "10Gi", { status: "FutureResizeStatus" }),
      )
      .mockResolvedValueOnce(
        claim("10Gi", "10Gi", {
          conditions: [{ type: "NodeResizeError", status: "True" }],
        }),
      )
      .mockResolvedValueOnce(
        claim("10Gi", "10Gi", {
          conditions: [{ type: "FileSystemResizePending", status: "False" }],
        }),
      );
    await expect(
      sandbox.expandVolume("workspace", "10Gi"),
    ).resolves.toMatchObject({
      observedCapacity: undefined,
      isComplete: false,
    });
    await expect(
      sandbox.expandVolume("workspace", "10Gi"),
    ).resolves.toMatchObject({
      resizeStatus: "FutureResizeStatus",
      isComplete: false,
    });
    await expect(
      sandbox.expandVolume("workspace", "10Gi"),
    ).resolves.toMatchObject({
      conditions: [{ type: "NodeResizeError", status: "True" }],
      isComplete: false,
    });
    await expect(
      sandbox.expandVolume("workspace", "10Gi"),
    ).resolves.toMatchObject({
      isComplete: true,
    });
  });

  it("rejects on close without starting a patch after a pending read resolves", async () => {
    const { sandbox, read, patch } = fixture();
    const response = Promise.withResolvers<k8s.V1PersistentVolumeClaim>();
    const reading = Promise.withResolvers<void>();
    read.mockImplementationOnce(() => {
      reading.resolve();
      return response.promise;
    });
    const pending = sandbox.expandVolume("workspace", "30Gi");
    const rejected = expect(pending).rejects.toBeInstanceOf(SandboxClosedError);
    await reading.promise;
    await sandbox.closeLocal();
    await rejected;
    response.resolve(claim());
    await new Promise<void>((resolve) => setImmediate(resolve));
    expect(patch).not.toHaveBeenCalled();
  });

  it("checks the budget deadline immediately before sending the patch", async () => {
    const { sandbox, read, patch } = fixture();
    let now = 1_000;
    const nowSpy = vi.spyOn(Date, "now").mockImplementation(() => now);
    read.mockImplementationOnce(async () => {
      now = 2_000;
      return claim();
    });
    try {
      await expect(
        sandbox.expandVolume("workspace", "30Gi", { timeoutMs: 500 }),
      ).rejects.toBeInstanceOf(SandboxTimeoutError);
      expect(patch).not.toHaveBeenCalled();
    } finally {
      nowSpy.mockRestore();
    }
  });

  it("waits for an abandoned patch before reading progress on the same handle", async () => {
    const { sandbox, read, patch } = fixture();
    const sent = Promise.withResolvers<void>();
    const response = Promise.withResolvers<k8s.V1PersistentVolumeClaim>();
    patch.mockImplementationOnce(() => {
      sent.resolve();
      return response.promise;
    });
    const controller = new AbortController();
    const abandoned = sandbox.expandVolume("workspace", "40Gi", {
      signal: controller.signal,
    });
    const rejected = expect(abandoned).rejects.toThrow("Expanding cancelled");
    await sent.promise;
    controller.abort(new Error("Expanding cancelled"));
    await rejected;

    const following = sandbox.expandVolume("workspace", "30Gi");
    await new Promise<void>((resolve) => setImmediate(resolve));
    expect(read).toHaveBeenCalledTimes(1);

    const expanded = claim("40Gi", "10Gi", { rv: "2" });
    read.mockResolvedValueOnce(expanded);
    response.resolve(expanded);
    await expect(following).resolves.toMatchObject({
      requestedCapacity: "40Gi",
    });
    expect(patch).toHaveBeenCalledTimes(1);
  });

  it("accepts a frozen native KubeConfig and preserves its custom API factory", () => {
    const kubeConfig = new k8s.KubeConfig();
    kubeConfig.loadFromOptions({
      clusters: [{ name: "test", server: "https://kubernetes.example" }],
      users: [{ name: "test", token: "test-token" }],
      contexts: [{ name: "test", cluster: "test", user: "test" }],
      currentContext: "test",
    });
    const makeApiClient = vi.fn(kubeConfig.makeApiClient);
    Object.defineProperty(kubeConfig, "makeApiClient", {
      value: makeApiClient,
    });
    Object.freeze(kubeConfig);
    expect(() => new SandboxClient({ kubeConfig, quiet: true })).not.toThrow();
    expect(makeApiClient).toHaveBeenCalledWith(k8s.CustomObjectsApi);
    expect(kubeConfig.getCurrentContext()).toBe("test");
  });

  it("sends the merge patch only while the Kubernetes context matches the handle", async () => {
    const calls: Array<{
      method?: string;
      url?: string;
      contentType?: string;
      authorization?: string;
      body: string;
    }> = [];
    const server = createServer(async (req, res) => {
      let body = "";
      for await (const chunk of req) body += chunk;
      calls.push({
        method: req.method,
        url: req.url,
        contentType: req.headers["content-type"],
        authorization: req.headers.authorization,
        body,
      });
      res.setHeader("Content-Type", "application/json");
      const object = req.url?.startsWith("/apis/")
        ? sandboxObject()
        : req.method === "PATCH"
          ? claim("30Gi")
          : claim();
      res.end(JSON.stringify(object));
    });
    const otherRequests: string[] = [];
    const other = createServer((req, res) => {
      otherRequests.push(req.method ?? "");
      res.setHeader("Content-Type", "application/json");
      res.end(JSON.stringify(claim()));
    });
    server.listen(0, "127.0.0.1");
    other.listen(0, "127.0.0.1");
    await Promise.all([once(server, "listening"), once(other, "listening")]);
    try {
      const address = server.address();
      const otherAddress = other.address();
      if (
        !address ||
        typeof address === "string" ||
        !otherAddress ||
        typeof otherAddress === "string"
      )
        throw new Error("Expected TCP servers");
      const kubeConfig = new k8s.KubeConfig();
      kubeConfig.addAuthenticator({
        isAuthProvider: (user) => user.name === "test",
        applyAuthentication(_user, options) {
          options.headers = {
            ...options.headers,
            Authorization: "Bearer test-token",
          };
          return Promise.resolve();
        },
      });
      kubeConfig.loadFromOptions({
        clusters: [
          {
            name: "test",
            server: `http://127.0.0.1:${address.port}`,
            skipTLSVerify: true,
          },
          {
            name: "other",
            server: `http://127.0.0.1:${otherAddress.port}`,
            skipTLSVerify: true,
          },
        ],
        contexts: [
          { name: "test", cluster: "test", user: "test" },
          { name: "other", cluster: "other", user: "other" },
        ],
        currentContext: "test",
        users: [{ name: "test" }, { name: "other", token: "other-token" }],
      });
      const sandbox = new Sandbox({
        claimName: "test-claim",
        claimUid: "claim-uid",
        sandboxName: "test-sandbox",
        sandboxUid: "sandbox-uid",
        podName: "test-sandbox",
        namespace: "team",
        kubeConfig,
        customObjectsApi: kubeConfig.makeApiClient(k8s.CustomObjectsApi),
        sandboxdOptions: normalizeSandboxdOptions(),
        traceServiceName: "test",
        tracingManager: null,
      });
      await expect(
        sandbox.expandVolume("workspace", "30Gi"),
      ).resolves.toMatchObject({
        requestedCapacity: "30Gi",
      });
      kubeConfig.setCurrentContext("other");
      await expect(sandbox.expandVolume("workspace", "40Gi")).rejects.toThrow(
        "Kubernetes context changed",
      );
      expect(otherRequests).toEqual([]);
      expect(kubeConfig.getCurrentContext()).toBe("other");
      expect(calls.map((request) => request.authorization)).toEqual([
        "Bearer test-token",
        "Bearer test-token",
        "Bearer test-token",
      ]);
      const patchCall = calls.at(-1);
      expect(patchCall).toMatchObject({
        method: "PATCH",
        url: "/api/v1/namespaces/team/persistentvolumeclaims/workspace-test-sandbox",
        contentType: "application/merge-patch+json",
        authorization: "Bearer test-token",
      });
      expect(JSON.parse(patchCall?.body ?? "")).toEqual({
        metadata: { uid: "pvc-uid", resourceVersion: "1" },
        spec: { resources: { requests: { storage: "30Gi" } } },
      });
    } finally {
      await Promise.all([
        new Promise<void>((resolve) => server.close(() => resolve())),
        new Promise<void>((resolve) => other.close(() => resolve())),
      ]);
    }
  });
});
