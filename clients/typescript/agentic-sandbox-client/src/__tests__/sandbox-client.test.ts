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

import * as k8s from "@kubernetes/client-node";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// ---------- hoisted mock fns (accessible inside vi.mock factories) ----------

const {
  mockCreateNamespacedCustomObject,
  mockDeleteNamespacedCustomObject,
  mockGetNamespacedCustomObject,
  mockListNamespacedCustomObject,
  mockWatchFn,
  MockKubeConfig,
} = vi.hoisted(() => ({
  mockCreateNamespacedCustomObject: vi.fn(),
  mockDeleteNamespacedCustomObject: vi.fn(),
  mockGetNamespacedCustomObject: vi.fn(),
  mockListNamespacedCustomObject: vi.fn(),
  mockWatchFn: vi.fn(),
  MockKubeConfig: vi.fn(),
}));

// ---------- mock: @kubernetes/client-node ----------

vi.mock("@kubernetes/client-node", () => {
  // Set the default implementation on MockKubeConfig (exposed via hoisted for per-test override)
  // biome-ignore lint/complexity/useArrowFunction: constructor mock requires function keyword
  MockKubeConfig.mockImplementation(function () {
    return {
      loadFromDefault: vi.fn(),
      clusters: [{ name: "test-cluster" }],
      makeApiClient: vi.fn().mockReturnValue({
        createNamespacedCustomObject: mockCreateNamespacedCustomObject,
        deleteNamespacedCustomObject: mockDeleteNamespacedCustomObject,
        getNamespacedCustomObject: mockGetNamespacedCustomObject,
        listNamespacedCustomObject: mockListNamespacedCustomObject,
      }),
    };
  });

  const CustomObjectsApi = vi.fn();

  // biome-ignore lint/complexity/useArrowFunction: constructor mock requires function keyword
  const Watch = vi.fn().mockImplementation(function () {
    return { watch: mockWatchFn };
  });

  return { KubeConfig: MockKubeConfig, CustomObjectsApi, Watch };
});

// ---------- import SUT after mocks ----------

import {
  CLAIM_API_GROUP,
  CLAIM_API_VERSION,
  CLAIM_PLURAL_NAME,
  POD_NAME_ANNOTATION,
  SANDBOX_API_GROUP,
  SANDBOX_API_VERSION,
  SANDBOX_PLURAL_NAME,
} from "../constants.js";
import {
  SandboxClaimFailedError,
  SandboxError,
  SandboxMetadataError,
  SandboxNoServiceError,
  SandboxNotFoundError,
  SandboxTemplateNotFoundError,
  SandboxTimeoutError,
  SandboxWarmPoolNotFoundError,
} from "../exceptions.js";
import { Sandbox } from "../sandbox.js";
import { SandboxClient } from "../sandbox-client.js";

// ---------- helpers ----------

/** The private method that auto-cleanup runs for each client. */
type ExitCleanup = {
  releaseOnExit: () => Promise<void>;
  releaseBeforeExit: () => Promise<void>;
};

function k8sError(code: number): Error {
  return Object.assign(new Error(`HTTP ${code}`), { code });
}

/**
 * Sets up two sequential Watch calls:
 *   1. SandboxClaim watch → resolves sandbox name
 *   2. Sandbox watch → becomes ready with optional pod annotation
 */
function mockSandboxReadyFlow(
  sandboxName: string,
  podAnnotation?: string,
  extraStatus: Record<string, unknown> = {},
  claimMetadata?: Record<string, unknown>,
): void {
  // First watch: SandboxClaim resolves actual sandbox name
  mockWatchFn.mockImplementationOnce(
    (
      _path: string,
      _query: unknown,
      callback: (type: string, obj: Record<string, unknown>) => void,
      _done: (err: unknown) => void,
    ) => {
      callback("MODIFIED", {
        ...(claimMetadata ? { metadata: claimMetadata } : {}),
        status: { sandbox: { name: sandboxName } },
      });
      return Promise.resolve(new AbortController());
    },
  );

  // Second watch: Sandbox becomes Ready
  mockWatchFn.mockImplementationOnce(
    (
      _path: string,
      _query: unknown,
      callback: (type: string, obj: Record<string, unknown>) => void,
      _done: (err: unknown) => void,
    ) => {
      callback("MODIFIED", {
        metadata: {
          name: sandboxName,
          annotations:
            podAnnotation !== undefined
              ? { [POD_NAME_ANNOTATION]: podAnnotation }
              : {},
        },
        status: {
          conditions: [{ type: "Ready", status: "True" }],
          ...extraStatus,
        },
      });
      return Promise.resolve(new AbortController());
    },
  );
}

// ---------- tests ----------

describe("SandboxClient (registry)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    // Reset GET and Watch mocks completely so that persistent implementations
    // (mockResolvedValue / mockImplementation) set in one test don't leak into
    // subsequent tests via the initial-GET or watch paths.
    mockGetNamespacedCustomObject.mockReset();
    mockWatchFn.mockReset();
    vi.stubGlobal("fetch", vi.fn());
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  // ===== constructor =====

  describe("constructor", () => {
    it("accepts empty options with sane defaults", () => {
      const client = new SandboxClient();
      expect(client).toBeInstanceOf(SandboxClient);
    });

    it("accepts all options without throwing", () => {
      const client = new SandboxClient({
        namespace: "prod",
        sandboxReadyTimeout: 60,
        enableTracing: false,
        traceServiceName: "my-service",
      });
      expect(client).toBeInstanceOf(SandboxClient);
    });
  });

  // ===== constructor validation =====

  describe("constructor validation", () => {
    it("throws SandboxError for sandboxReadyTimeout 0", () => {
      expect(() => new SandboxClient({ sandboxReadyTimeout: 0 })).toThrow(
        SandboxError,
      );
    });

    it("throws SandboxError for sandboxReadyTimeout negative", () => {
      expect(() => new SandboxClient({ sandboxReadyTimeout: -1 })).toThrow(
        SandboxError,
      );
    });

    it("accepts positive fractional timeout", () => {
      expect(
        () => new SandboxClient({ sandboxReadyTimeout: 0.1 }),
      ).not.toThrow();
    });

    it("throws SandboxError for empty namespace", () => {
      expect(() => new SandboxClient({ namespace: "" })).toThrow(SandboxError);
    });

    it("accepts a fully-specified sandboxd options bag", () => {
      expect(
        () =>
          new SandboxClient({
            sandboxd: {
              restPort: 8080,
              grpcPort: 9090,
              portForwardReadyTimeoutMs: 10_000,
              maxDownloadSize: 1024,
              maxUploadSize: 1024,
              maxMetadataResponseSize: 1024,
              maxCommandOutputSize: 1024,
              authToken: "abc.DEF-123_~+/=",
            },
          }),
      ).not.toThrow();
    });

    it("throws SandboxError for an unknown sandboxd.connectivity", () => {
      expect(
        () =>
          new SandboxClient({
            sandboxd: {
              connectivity: "direct" as unknown as "port-forward",
            },
          }),
      ).toThrow(/sandboxd\.connectivity must be one of/);
    });

    it.each([
      ["restPort", 0],
      ["restPort", 65536],
      ["restPort", 1.5],
      ["grpcPort", -1],
      ["portForwardReadyTimeoutMs", 0],
      ["portForwardReadyTimeoutMs", Number.NaN],
      ["portForwardReadyTimeoutMs", Number.POSITIVE_INFINITY],
      ["maxDownloadSize", 0],
      ["maxUploadSize", -5],
      ["maxMetadataResponseSize", 0],
      ["maxCommandOutputSize", 0xffffffff + 1],
      ["grpcPort", 8080], // equal to the default restPort
    ] as const)("throws SandboxError for sandboxd.%s = %p", (key, value) => {
      expect(() => new SandboxClient({ sandboxd: { [key]: value } })).toThrow(
        SandboxError,
      );
    });

    it.each([
      "",
      "has space",
      "tab\there",
      "new\nline",
      "t\u00f6ken",
      42 as unknown as string,
    ])("throws SandboxError for sandboxd.authToken = %p without echoing it", (authToken) => {
      const err = (() => {
        try {
          new SandboxClient({ sandboxd: { authToken } });
        } catch (e) {
          return e;
        }
      })();
      expect(err).toBeInstanceOf(SandboxError);
      expect((err as SandboxError).message).toMatch(/sandboxd\.authToken/);
      if (typeof authToken === "string" && authToken !== "") {
        expect((err as SandboxError).message).not.toContain(authToken);
      }
    });

    it.each([
      "",
      "has space",
      "tab\there",
      "new\nline",
      "t\u00f6ken",
      42 as unknown as string,
    ])("throws SandboxError for sandboxd.routerAuthToken = %p without echoing it", (routerAuthToken) => {
      const err = (() => {
        try {
          new SandboxClient({ sandboxd: { routerAuthToken } });
        } catch (e) {
          return e;
        }
      })();
      expect(err).toBeInstanceOf(SandboxError);
      expect((err as SandboxError).message).toMatch(
        /sandboxd\.routerAuthToken/,
      );
      if (typeof routerAuthToken === "string" && routerAuthToken !== "") {
        expect((err as SandboxError).message).not.toContain(routerAuthToken);
      }
    });

    it("accepts a router-port-forward sandboxd configuration", () => {
      expect(
        () =>
          new SandboxClient({
            sandboxd: {
              connectivity: "router-port-forward",
              routerNamespace: "agent-sandbox-system",
              disablePodIPRouting: true,
            },
          }),
      ).not.toThrow();
    });

    it.each([
      "",
      "Bad_NS",
      "UPPER",
      "-leading",
      "trailing-",
      "a".repeat(64),
      42 as unknown as string,
    ])("throws SandboxError for sandboxd.routerNamespace = %p", (routerNamespace) => {
      expect(
        () => new SandboxClient({ sandboxd: { routerNamespace } }),
      ).toThrow(/sandboxd\.routerNamespace/);
    });

    it.each([
      "yes",
      1,
      null,
    ])("throws SandboxError for sandboxd.disablePodIPRouting = %p", (disablePodIPRouting) => {
      expect(
        () =>
          new SandboxClient({
            sandboxd: {
              disablePodIPRouting: disablePodIPRouting as unknown as boolean,
            },
          }),
      ).toThrow(/sandboxd\.disablePodIPRouting/);
    });
  });

  // ===== in-cluster connectivity =====

  describe("in-cluster connectivity", () => {
    it("exposes podIP (IPv4 preferred) and serviceFQDN from the watched status", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sb-addr", undefined, {
        podIPs: ["fd00::5", " 10.0.0.5 "],
        serviceFQDN: "sb-addr.default.svc.cluster.local",
      });

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl");

      expect(sandbox.podIP).toBe("10.0.0.5");
      expect(sandbox.serviceFQDN).toBe("sb-addr.default.svc.cluster.local");
    });

    it("exposes podIP and serviceFQDN from the readiness GET", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue({
        metadata: { name: "sb-get", annotations: {} },
        status: {
          sandbox: { name: "sb-get" },
          conditions: [{ type: "Ready", status: "True" }],
          podIPs: ["fd00::7"],
          serviceFQDN: "sb-get.default.svc.cluster.local",
        },
      });

      const client = new SandboxClient();
      const sandbox = await client.getSandbox("claim-get");

      expect(sandbox.podIP).toBe("fd00::7");
      expect(sandbox.serviceFQDN).toBe("sb-get.default.svc.cluster.local");
    });

    it("defaults podIP and serviceFQDN to empty strings when status has neither", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sb-none");

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl");

      expect(sandbox.podIP).toBe("");
      expect(sandbox.serviceFQDN).toBe("");
    });

    it("createSandbox fails with SandboxNoServiceError and deletes the claim when the Sandbox has no Service", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockDeleteNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sb-nosvc", undefined, { podIPs: ["10.0.0.9"] });

      const client = new SandboxClient({
        sandboxd: { connectivity: "in-cluster-service" },
      });
      const err = await client.createSandbox("tpl").catch((e) => e);

      expect(err).toBeInstanceOf(SandboxNoServiceError);
      expect(err.telemetryCode).toBe("no_service");
      expect(err.message).toMatch(/spec\.service: true/);
      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledOnce();
      expect(client.listActiveSandboxes()).toHaveLength(0);
    });

    it("createSandbox fails with SandboxMetadataError (not NoService) when in-cluster-pod-ip has no pod IP", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockDeleteNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sb-noip", undefined, {
        serviceFQDN: "sb-noip.default.svc.cluster.local",
      });

      const client = new SandboxClient({
        sandboxd: { connectivity: "in-cluster-pod-ip" },
      });
      const err = await client.createSandbox("tpl").catch((e) => e);

      expect(err).toBeInstanceOf(SandboxMetadataError);
      expect(err).not.toBeInstanceOf(SandboxNoServiceError);
      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledOnce();
    });

    it("getSandbox fails with SandboxNoServiceError without deleting the claim", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue({
        metadata: { name: "sb-get-nosvc", annotations: {} },
        status: {
          sandbox: { name: "sb-get-nosvc" },
          conditions: [{ type: "Ready", status: "True" }],
          podIPs: ["10.0.0.3"],
        },
      });

      const client = new SandboxClient({
        sandboxd: { connectivity: "in-cluster-service" },
      });

      await expect(client.getSandbox("claim-nosvc")).rejects.toBeInstanceOf(
        SandboxNoServiceError,
      );
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("port-forward connectivity does not require a pod IP or Service", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sb-pf");

      const client = new SandboxClient({
        sandboxd: { connectivity: "port-forward" },
      });

      await expect(client.createSandbox("tpl")).resolves.toBeInstanceOf(
        Sandbox,
      );
    });
  });

  // ===== createSandbox =====

  describe("createSandbox()", () => {
    it("full flow: creates claim, watches, constructs Sandbox, registers", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("my-sandbox", "my-pod-0");

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("test-template", "default");

      expect(sandbox).toBeInstanceOf(Sandbox);
      expect(sandbox.isActive).toBe(true);
      expect(sandbox.claimName).toMatch(/^sandbox-claim-/);
      expect(sandbox.sandboxName).toBe("my-sandbox");
      expect(sandbox.podName).toBe("my-pod-0");
      expect(sandbox.namespace).toBe("default");

      // Verify claim was created
      expect(mockCreateNamespacedCustomObject).toHaveBeenCalledOnce();
      const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
      expect(createArgs.group).toBe(CLAIM_API_GROUP);
      expect(createArgs.version).toBe(CLAIM_API_VERSION);
      expect(createArgs.plural).toBe(CLAIM_PLURAL_NAME);
      expect(createArgs.namespace).toBe("default");
      expect(createArgs.body.spec.warmPoolRef.name).toBe("test-template");
      expect(createArgs.body.spec).not.toHaveProperty("lifecycle");

      // Verify two watches were used
      expect(mockWatchFn).toHaveBeenCalledTimes(2);
    });

    it("uses default namespace from client options", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-ns");

      const client = new SandboxClient({
        namespace: "prod",
      });
      const sandbox = await client.createSandbox("tpl");

      expect(sandbox.namespace).toBe("prod");
      const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
      expect(createArgs.namespace).toBe("prod");
    });

    it("overrides namespace per-call", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-staging");

      const client = new SandboxClient({
        namespace: "prod",
      });
      const sandbox = await client.createSandbox("tpl", "staging");

      expect(sandbox.namespace).toBe("staging");
    });

    it("passes labels to the claim manifest", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-labeled");

      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", {
        labels: { env: "test", team: "infra" },
      });

      const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
      expect(createArgs.body.metadata.labels).toEqual({
        env: "test",
        team: "infra",
      });
    });

    it("passes pod labels and annotations as additionalPodMetadata, apart from claim labels", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-pod-metadata");

      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", {
        labels: { team: "infra" },
        podLabels: { "sandbox.users.io/session": "abc" },
        podAnnotations: { note: "hello" },
      });

      const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
      expect(createArgs.body.metadata.labels).toEqual({ team: "infra" });
      expect(createArgs.body.spec).toEqual({
        warmPoolRef: { name: "tpl" },
        additionalPodMetadata: {
          labels: { "sandbox.users.io/session": "abc" },
          annotations: { note: "hello" },
        },
      });
    });

    it.each([
      ["labels only", { podLabels: { app: "x" } }, { labels: { app: "x" } }],
      [
        "annotations only",
        { podAnnotations: { note: "hi" } },
        { annotations: { note: "hi" } },
      ],
      [
        "empty labels beside annotations",
        { podLabels: {}, podAnnotations: { note: "hi" } },
        { annotations: { note: "hi" } },
      ],
    ])("sends only the pod metadata that was set (%s)", async (_label, opts, expected) => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-partial-pod-metadata");

      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", opts);

      const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
      expect(createArgs.body.spec.additionalPodMetadata).toEqual(expected);
    });

    it("omits additionalPodMetadata when the pod maps are empty", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-empty-pod-metadata");

      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", {
        podLabels: {},
        podAnnotations: {},
      });

      const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
      expect(createArgs.body.spec).toEqual({ warmPoolRef: { name: "tpl" } });
    });

    it("rejects invalid pod labels before provisioning", async () => {
      mockSandboxReadyFlow("sandbox-invalid-pod-label");

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", {
          podLabels: { "bad key!": "v" },
        }),
      ).rejects.toThrow("invalid characters");
      expect(mockCreateNamespacedCustomObject).not.toHaveBeenCalled();
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
      expect(mockWatchFn).not.toHaveBeenCalled();
    });

    it("passes volumeClaimTemplates as spec.volumeClaimTemplates", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-with-volume");

      const volumeClaimTemplates = [
        {
          metadata: { name: "my-volume" },
          spec: {
            accessModes: ["ReadWriteOnce"],
            resources: { requests: { storage: "1Gi" } },
          },
        },
      ];
      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", { volumeClaimTemplates });

      const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
      expect(createArgs.body.spec).toEqual({
        warmPoolRef: { name: "tpl" },
        volumeClaimTemplates,
      });
    });

    it("sends volumeClaimTemplates beside pod metadata and a deadline", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-combined-spec");

      const volumeClaimTemplates = [
        {
          metadata: { name: "data" },
          spec: { accessModes: ["ReadWriteOnce"] },
        },
      ];
      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", {
        podLabels: { app: "x" },
        shutdownAfterSeconds: 60,
        volumeClaimTemplates,
      });

      const spec = mockCreateNamespacedCustomObject.mock.calls[0][0].body.spec;
      expect(spec.volumeClaimTemplates).toEqual(volumeClaimTemplates);
      expect(spec.additionalPodMetadata).toEqual({ labels: { app: "x" } });
      expect(spec.lifecycle.shutdownPolicy).toBe("Delete");
    });

    it("omits volumeClaimTemplates when the list is empty", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-empty-volumes");

      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", {
        volumeClaimTemplates: [],
      });

      const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
      expect(createArgs.body.spec).toEqual({ warmPoolRef: { name: "tpl" } });
    });

    it("passes env as the spec.env name/value list", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-with-env");

      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", {
        env: { API_KEY: "secret", "my.var-1": "" },
      });

      const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
      expect(createArgs.body.spec).toEqual({
        warmPoolRef: { name: "tpl" },
        env: [
          { name: "API_KEY", value: "secret" },
          { name: "my.var-1", value: "" },
        ],
      });
    });

    it("omits env when the map is empty", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-empty-env");

      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", { env: {} });

      const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
      expect(createArgs.body.spec).toEqual({ warmPoolRef: { name: "tpl" } });
    });

    it.each([
      ["a leading digit", "1BAD"],
      ["an empty name", ""],
      ["an equals sign", "A=B"],
      ["a dot-dot prefix", "..hidden"],
      ["a lone dot", "."],
    ])("rejects an env name with %s before provisioning", async (_why, name) => {
      mockSandboxReadyFlow("sandbox-invalid-env");

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", { env: { [name]: "v" } }),
      ).rejects.toThrow("Invalid environment variable name");
      expect(mockCreateNamespacedCustomObject).not.toHaveBeenCalled();
      expect(mockWatchFn).not.toHaveBeenCalled();
    });

    it("rejects a non-string env value before provisioning", async () => {
      mockSandboxReadyFlow("sandbox-bad-env-value");

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", {
          env: { PORT: 8080 as unknown as string },
        }),
      ).rejects.toThrow("must have a string value");
      expect(mockCreateNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("sets a deletion deadline from the create call, preserving namespace and labels", async () => {
      vi.useFakeTimers();
      try {
        vi.setSystemTime(new Date("2026-09-10T12:00:00.000Z"));
        mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
        mockSandboxReadyFlow("sandbox-expiring");

        const client = new SandboxClient();
        const pending = client.createSandbox("tpl", "prod", {
          shutdownAfterSeconds: 60,
          labels: { team: "infra" },
        });
        // Time spent provisioning must not extend the requested lifetime.
        vi.setSystemTime(new Date("2026-09-10T12:00:30.000Z"));
        await pending;

        const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
        expect(createArgs.namespace).toBe("prod");
        expect(createArgs.body.metadata.labels).toEqual({ team: "infra" });
        expect(createArgs.body.spec).toEqual({
          warmPoolRef: { name: "tpl" },
          lifecycle: {
            shutdownTime: "2026-09-10T12:01:00.000Z",
            shutdownPolicy: "Delete",
          },
        });
      } finally {
        vi.useRealTimers();
      }
    });

    it.each([
      ["zero", 0],
      ["negative", -1],
      ["fractional", 0.5],
      ["NaN", Number.NaN],
      ["Infinity", Number.POSITIVE_INFINITY],
      ["-Infinity", Number.NEGATIVE_INFINITY],
      ["outside the Date range", Number.MAX_VALUE],
      ["beyond RFC3339's four-digit year", 253402300800],
      ["string", "60"],
      ["null", null],
    ])("rejects invalid shutdownAfterSeconds (%s) before provisioning", async (_label, seconds) => {
      mockSandboxReadyFlow("sandbox-invalid-ttl");

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", {
          // JavaScript callers do not have TypeScript's input checks.
          shutdownAfterSeconds: seconds as number,
        }),
      ).rejects.toThrow(SandboxError);
      expect(mockCreateNamespacedCustomObject).not.toHaveBeenCalled();
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
      expect(mockWatchFn).not.toHaveBeenCalled();
    });

    it("sends a shutdownPolicy given without a timer", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-policy-only");

      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", {
        shutdownPolicy: "Retain",
      });

      const spec = mockCreateNamespacedCustomObject.mock.calls[0][0].body.spec;
      expect(spec.lifecycle).toEqual({ shutdownPolicy: "Retain" });
    });

    it.each([
      ["zero", 0],
      ["the int32 maximum", 2147483647],
    ])("sends ttlSecondsAfterFinished (%s) and defaults the policy to Delete", async (_label, ttl) => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-ttl");

      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", {
        ttlSecondsAfterFinished: ttl,
      });

      const spec = mockCreateNamespacedCustomObject.mock.calls[0][0].body.spec;
      expect(spec.lifecycle).toEqual({
        shutdownPolicy: "Delete",
        ttlSecondsAfterFinished: ttl,
      });
    });

    it("sends both timers and an explicit policy together", async () => {
      vi.useFakeTimers();
      try {
        vi.setSystemTime(new Date("2026-09-10T12:00:00.000Z"));
        mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
        mockSandboxReadyFlow("sandbox-both-timers");

        const client = new SandboxClient();
        await client.createSandbox("tpl", "default", {
          shutdownAfterSeconds: 60,
          shutdownPolicy: "DeleteForeground",
          ttlSecondsAfterFinished: 10,
        });

        const spec =
          mockCreateNamespacedCustomObject.mock.calls[0][0].body.spec;
        expect(spec.lifecycle).toEqual({
          shutdownTime: "2026-09-10T12:01:00.000Z",
          shutdownPolicy: "DeleteForeground",
          ttlSecondsAfterFinished: 10,
        });
      } finally {
        vi.useRealTimers();
      }
    });

    it.each([
      ["wrong case", "delete"],
      ["null", null],
    ])("rejects invalid shutdownPolicy (%s) before provisioning", async (_label, policy) => {
      mockSandboxReadyFlow("sandbox-invalid-policy");

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", {
          shutdownAfterSeconds: 60,
          // JavaScript callers do not have TypeScript's input checks.
          shutdownPolicy: policy as "Delete",
        }),
      ).rejects.toThrow(SandboxError);
      expect(mockCreateNamespacedCustomObject).not.toHaveBeenCalled();
      expect(mockWatchFn).not.toHaveBeenCalled();
    });

    it.each([
      ["negative", -1],
      ["fractional", 0.5],
      ["beyond int32", 2147483648],
      ["string", "60"],
    ])("rejects invalid ttlSecondsAfterFinished (%s) before provisioning", async (_label, ttl) => {
      mockSandboxReadyFlow("sandbox-invalid-finished-ttl");

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", {
          // JavaScript callers do not have TypeScript's input checks.
          ttlSecondsAfterFinished: ttl as number,
        }),
      ).rejects.toThrow(SandboxError);
      expect(mockCreateNamespacedCustomObject).not.toHaveBeenCalled();
      expect(mockWatchFn).not.toHaveBeenCalled();
    });

    it("throws SandboxError when warmpool is empty", async () => {
      const client = new SandboxClient();
      const pending = client.createSandbox("");
      await expect(pending).rejects.toThrow("Warmpool name cannot be empty.");
      await expect(pending).rejects.toBeInstanceOf(SandboxError);
    });

    it("throws SandboxError for an invalid label, not a plain Error", async () => {
      mockSandboxReadyFlow("sandbox-bad-label");

      const client = new SandboxClient();
      const pending = client.createSandbox("tpl", "default", {
        labels: { "": "value" },
      });
      await expect(pending).rejects.toThrow("Label key cannot be empty.");
      await expect(pending).rejects.toBeInstanceOf(SandboxError);
      expect(mockCreateNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it.each([
      ["NaN", Number.NaN],
      ["zero", 0],
      ["negative", -1],
      ["Infinity", Number.POSITIVE_INFINITY],
    ])("rejects a non-positive per-call sandboxReadyTimeout (%s) before creating a claim", async (_label, timeout) => {
      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", {
          sandboxReadyTimeout: timeout,
        }),
      ).rejects.toThrow(SandboxError);
      expect(mockCreateNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("cleans up orphaned claim when sandbox watch fails", async () => {
      vi.useFakeTimers();
      try {
        mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
        mockDeleteNamespacedCustomObject.mockResolvedValueOnce({});

        // First watch: claim resolves
        mockWatchFn.mockImplementationOnce(
          (
            _path: string,
            _query: unknown,
            callback: (type: string, obj: Record<string, unknown>) => void,
          ) => {
            callback("MODIFIED", { status: { sandbox: { name: "s1" } } });
            return Promise.resolve(new AbortController());
          },
        );

        // Second watch: error
        mockWatchFn.mockImplementationOnce(
          (
            _path: string,
            _query: unknown,
            _callback: unknown,
            done: (err: unknown) => void,
          ) => {
            done(new Error("watch failed"));
            return Promise.resolve(new AbortController());
          },
        );

        const client = new SandboxClient();
        await expect(client.createSandbox("tpl")).rejects.toThrow(
          "watch failed",
        );

        // Orphaned claim should be deleted
        expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledOnce();
        expect(vi.getTimerCount()).toBe(0);
      } finally {
        vi.useRealTimers();
      }
    });

    it.each([
      undefined,
      "",
    ])("falls back to sandboxName when pod annotation is %j", async (podAnnotation) => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-xyz", podAnnotation);

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl");

      expect(sandbox.podName).toBe("sandbox-xyz");
      expect(sandbox.sandboxName).toBe("sandbox-xyz");
    });

    it("registers sandbox in the registry", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-reg");

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl");

      const active = client.listActiveSandboxes();
      expect(active).toHaveLength(1);
      expect(active[0].claimName).toBe(sandbox.claimName);
    });

    it("re-raises original error even when rollback deletion fails", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});

      // First watch: claim resolves sandbox name
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", { status: { sandbox: { name: "s-rb" } } });
          return Promise.resolve(new AbortController());
        },
      );

      // Second watch: error — triggers rollback
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          _callback: unknown,
          done: (err: unknown) => void,
        ) => {
          done(new Error("watch failed"));
          return Promise.resolve(new AbortController());
        },
      );

      // Rollback deletion also fails
      mockDeleteNamespacedCustomObject.mockRejectedValueOnce(
        new Error("K8s API unavailable"),
      );

      const client = new SandboxClient();
      // Original error is re-raised; cleanup error is logged but not surfaced
      await expect(client.createSandbox("tpl")).rejects.toThrow("watch failed");
      // Cleanup was still attempted
      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledOnce();
    });

    it("does not delete the claim when creation fails with 409 AlreadyExists", async () => {
      mockCreateNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("AlreadyExists"), { code: 409 }),
      );

      const client = new SandboxClient();
      await expect(client.createSandbox("tpl")).rejects.toThrow(
        "AlreadyExists",
      );

      // The colliding claim belongs to someone else — must not be deleted.
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    // empty namespace string should be normalized to defaultNamespace
    it("normalizes empty namespace string to default namespace", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-ns-norm");

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl", "");

      expect(sandbox.namespace).toBe("default");
      const createArgs = mockCreateNamespacedCustomObject.mock.calls[0][0];
      expect(createArgs.namespace).toBe("default");
    });
  });

  // ===== createSandbox() with claimName =====

  describe("createSandbox() with claimName", () => {
    const claim = (extra: Record<string, unknown> = {}) => ({
      metadata: { uid: "uid-1", resourceVersion: "1", ...extra },
      spec: { warmPoolRef: { name: "tpl" } },
    });
    const conflict = () =>
      Object.assign(new Error("AlreadyExists"), { code: 409 });
    const named = { claimName: "my-claim", adoptExisting: true };

    it("creates the claim under the given name", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sb");

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl", "default", {
        claimName: "my.claim-1",
      });

      expect(sandbox.claimName).toBe("my.claim-1");
      const body = mockCreateNamespacedCustomObject.mock.calls[0][0].body;
      expect(body.metadata.name).toBe("my.claim-1");
    });

    it.each([
      "",
      "Upper",
      "-lead",
      "trail-",
      "a_b",
      "a..b",
      "x".repeat(254),
    ])("rejects the invalid claimName %j before provisioning", async (claimName) => {
      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", { claimName }),
      ).rejects.toThrow(SandboxError);
      expect(mockCreateNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("rejects adoptExisting without claimName", async () => {
      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", { adoptExisting: true }),
      ).rejects.toThrow("adoptExisting requires an explicit claimName");
      expect(mockCreateNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("keeps the claim when waiting for it fails", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          _callback: unknown,
          done: (err: unknown) => void,
        ) => {
          done(new Error("watch failed"));
          return Promise.resolve(new AbortController());
        },
      );

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", { claimName: "my-claim" }),
      ).rejects.toThrow("watch failed");
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("fails on a name conflict without adoptExisting", async () => {
      mockCreateNamespacedCustomObject.mockRejectedValueOnce(conflict());

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", { claimName: "my-claim" }),
      ).rejects.toThrow("AlreadyExists");
      expect(mockGetNamespacedCustomObject).not.toHaveBeenCalled();
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("adopts the existing claim on a name conflict", async () => {
      mockCreateNamespacedCustomObject.mockRejectedValueOnce(conflict());
      mockGetNamespacedCustomObject.mockResolvedValueOnce(claim());
      mockSandboxReadyFlow("sb", undefined, {}, { uid: "uid-1" });

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl", "default", named);

      expect(sandbox.claimName).toBe("my-claim");
      expect(sandbox.sandboxName).toBe("sb");
      expect(mockCreateNamespacedCustomObject).toHaveBeenCalledOnce();
      expect(mockGetNamespacedCustomObject.mock.calls[0][0].name).toBe(
        "my-claim",
      );
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it.each([
      [
        "terminating",
        claim({ deletionTimestamp: "2026-01-01T00:00:00Z" }),
        "terminating",
      ],
      [
        "using another warm pool",
        { ...claim(), spec: { warmPoolRef: { name: "other" } } },
        "references warm pool 'other', not 'tpl'",
      ],
      [
        "missing a UID",
        { ...claim(), metadata: { resourceVersion: "1" } },
        "has no metadata.uid",
      ],
    ])("refuses to adopt a claim that is %s", async (_label, existing, message) => {
      mockCreateNamespacedCustomObject.mockRejectedValueOnce(conflict());
      mockGetNamespacedCustomObject.mockResolvedValueOnce(existing);

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", named),
      ).rejects.toThrow(message);
      expect(mockWatchFn).not.toHaveBeenCalled();
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("fails when the conflicting claim is gone by the time it is read", async () => {
      mockCreateNamespacedCustomObject.mockRejectedValueOnce(conflict());
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", named),
      ).rejects.toBeInstanceOf(SandboxNotFoundError);
    });

    it("fails when the claim is replaced while waiting for it", async () => {
      mockCreateNamespacedCustomObject.mockRejectedValueOnce(conflict());
      mockGetNamespacedCustomObject
        .mockResolvedValueOnce(claim())
        .mockResolvedValueOnce(claim({ uid: "uid-2" }));

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", named),
      ).rejects.toBeInstanceOf(SandboxNotFoundError);
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("fails when a watch event is for a replacement claim", async () => {
      mockCreateNamespacedCustomObject.mockRejectedValueOnce(conflict());
      mockGetNamespacedCustomObject.mockResolvedValueOnce(claim());
      mockSandboxReadyFlow("sb", undefined, {}, { uid: "uid-2" });

      const client = new SandboxClient();
      await expect(
        client.createSandbox("tpl", "default", named),
      ).rejects.toBeInstanceOf(SandboxNotFoundError);
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("returns the registered handle when the same claim is created again", async () => {
      mockCreateNamespacedCustomObject
        .mockResolvedValueOnce(claim())
        .mockRejectedValueOnce(conflict());
      mockSandboxReadyFlow("sb", undefined, {}, { uid: "uid-1" });
      mockSandboxReadyFlow("sb", undefined, {}, { uid: "uid-1" });

      const client = new SandboxClient();
      const first = await client.createSandbox("tpl", "default", named);
      mockGetNamespacedCustomObject.mockResolvedValueOnce(claim());
      const second = await client.createSandbox("tpl", "default", named);

      expect(second).toBe(first);
      expect(first.isActive).toBe(true);
      expect(client.listActiveSandboxes()).toHaveLength(1);
    });

    it("rejects a second create of the same claim while one is in flight", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValue({});
      let claimWatchCallback:
        | ((type: string, obj: Record<string, unknown>) => void)
        | undefined;
      mockWatchFn.mockImplementation(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          claimWatchCallback = callback;
          return Promise.resolve(new AbortController());
        },
      );
      mockDeleteNamespacedCustomObject.mockImplementation(() => {
        claimWatchCallback?.("DELETED", {});
        return Promise.resolve({});
      });

      const client = new SandboxClient();
      const first = client.createSandbox("tpl", "default", named);
      await vi.waitFor(() => expect(claimWatchCallback).toBeDefined());

      await expect(
        client.createSandbox("tpl", "default", named),
      ).rejects.toThrow("already being created or attached");

      await client.deleteAll();
      await expect(first).rejects.toBeInstanceOf(SandboxError);
    });

    it("deleteAll() deletes a named claim", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockDeleteNamespacedCustomObject.mockResolvedValue({});
      mockSandboxReadyFlow("sb");

      const client = new SandboxClient();
      await client.createSandbox("tpl", "default", { claimName: "my-claim" });
      await client.deleteAll();

      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledOnce();
      expect(mockDeleteNamespacedCustomObject.mock.calls[0][0].name).toBe(
        "my-claim",
      );
    });

    it("auto-cleanup releases a named claim but deletes a generated one", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValue({});
      mockDeleteNamespacedCustomObject.mockResolvedValue({});
      mockSandboxReadyFlow("sb-named");
      mockSandboxReadyFlow("sb-generated");

      const client = new SandboxClient();
      const kept = await client.createSandbox("tpl", "default", {
        claimName: "my-claim",
      });
      const dropped = await client.createSandbox("tpl", "default");

      await (client as unknown as ExitCleanup).releaseOnExit();

      expect(kept.isActive).toBe(false);
      expect(dropped.isActive).toBe(false);
      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledOnce();
      expect(mockDeleteNamespacedCustomObject.mock.calls[0][0].name).toBe(
        dropped.claimName,
      );
    });
  });

  // ===== getSandbox =====

  describe("waitForTermination client option", () => {
    it.each([
      "deleteSandbox",
      "deleteAll",
    ])("%s deletes in the foreground and waits for the claim", async (method) => {
      let deleted = false;
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { uid: "claim-uid" },
      });
      mockDeleteNamespacedCustomObject.mockImplementation(async () => {
        deleted = true;
        return {};
      });
      mockGetNamespacedCustomObject.mockImplementation(async ({ plural }) => {
        if (plural !== CLAIM_PLURAL_NAME) {
          return {
            metadata: { name: "sb", uid: "sandbox-uid" },
            status: { conditions: [{ type: "Ready", status: "True" }] },
          };
        }
        if (deleted) {
          throw Object.assign(new Error("Not Found"), { code: 404 });
        }
        return {
          metadata: { uid: "claim-uid" },
          status: { sandbox: { name: "sb" } },
        };
      });

      const client = new SandboxClient({ waitForTermination: true });
      const sandbox = await client.createSandbox("tpl", "default", {
        claimName: "my-claim",
      });
      mockGetNamespacedCustomObject.mockClear();

      if (method === "deleteSandbox") {
        await client.deleteSandbox("my-claim");
      } else {
        await client.deleteAll();
      }

      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledExactlyOnceWith(
        expect.objectContaining({
          name: "my-claim",
          body: {
            propagationPolicy: "Foreground",
            preconditions: { uid: "claim-uid" },
          },
        }),
      );
      // The claim was read back after the delete to confirm it is gone.
      expect(mockGetNamespacedCustomObject).toHaveBeenCalledWith(
        expect.objectContaining({
          plural: CLAIM_PLURAL_NAME,
          name: "my-claim",
        }),
      );
      expect(sandbox.isActive).toBe(false);
    });

    it("resumes the UID-pinned close when deleteSandbox is retried after a timeout", async () => {
      let claimGone = false;
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { uid: "claim-uid" },
      });
      mockDeleteNamespacedCustomObject.mockResolvedValue({});
      mockGetNamespacedCustomObject.mockImplementation(async ({ plural }) => {
        if (plural !== CLAIM_PLURAL_NAME) {
          return {
            metadata: { name: "sb", uid: "sandbox-uid" },
            status: { conditions: [{ type: "Ready", status: "True" }] },
          };
        }
        if (claimGone) {
          throw Object.assign(new Error("Not Found"), { code: 404 });
        }
        return {
          metadata: { uid: "claim-uid" },
          status: { sandbox: { name: "sb" } },
        };
      });

      const client = new SandboxClient({
        waitForTermination: true,
        terminationTimeoutMs: 50,
      });
      await client.createSandbox("tpl", "default", { claimName: "my-claim" });
      await expect(client.deleteSandbox("my-claim")).rejects.toBeInstanceOf(
        SandboxTimeoutError,
      );

      claimGone = true;
      await client.deleteSandbox("my-claim");
      // The retry waited on the original close instead of deleting by name.
      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledOnce();
    });

    it("rejects an invalid terminationTimeoutMs", () => {
      for (const terminationTimeoutMs of [0, -1, 1.5, Number.NaN]) {
        expect(() => new SandboxClient({ terminationTimeoutMs })).toThrow(
          SandboxError,
        );
      }
    });
  });

  describe("cached resource identity", () => {
    it.each([
      ["createSandbox", "claim"],
      ["createSandbox", "sandbox"],
      ["getSandbox", "claim"],
      ["getSandbox", "sandbox"],
    ])("%s refreshes an active handle when the %s UID changes", async (method, resource) => {
      let claimUid = "claim-original";
      let sandboxUid = "sandbox-original";
      const claim = () => ({
        metadata: { uid: claimUid },
        spec: { warmPoolRef: { name: "tpl" } },
        status: { sandbox: { name: "sb" } },
      });
      mockCreateNamespacedCustomObject
        .mockImplementationOnce(async () => claim())
        .mockRejectedValue(
          Object.assign(new Error("AlreadyExists"), { code: 409 }),
        );
      mockGetNamespacedCustomObject.mockImplementation(async ({ plural }) =>
        plural === CLAIM_PLURAL_NAME
          ? claim()
          : {
              metadata: { name: "sb", uid: sandboxUid },
              status: { conditions: [{ type: "Ready", status: "True" }] },
            },
      );

      const client = new SandboxClient();
      const options = { claimName: "my-claim", adoptExisting: true };
      const original = await client.createSandbox("tpl", "default", options);
      const attach = () =>
        method === "createSandbox"
          ? client.createSandbox("tpl", "default", options)
          : client.getSandbox(options.claimName);
      expect(await attach()).toBe(original);
      if (resource === "claim") claimUid = "claim-replacement";
      else sandboxUid = "sandbox-replacement";
      const replacement = await attach();

      expect(replacement).not.toBe(original);
      expect(replacement.isActive).toBe(true);
      expect(original.isActive).toBe(false);
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });
  });

  describe("getSandbox()", () => {
    it("returns cached handle when still active", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-cache");

      const client = new SandboxClient();
      const sandbox1 = await client.createSandbox("tpl");

      // createSandbox() makes 2 initial GET calls (resolveSandboxName + watchForSandboxReady).
      // Clear the count so the assertion only covers the getSandbox() call below.
      mockGetNamespacedCustomObject.mockClear();

      // Cache-hit validation: 1) claim re-GET, 2) underlying Sandbox CR re-GET
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: sandbox1.claimName },
        status: { sandbox: { name: sandbox1.sandboxName } },
      });
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: sandbox1.sandboxName },
      });

      const sandbox2 = await client.getSandbox(sandbox1.claimName);

      expect(sandbox2).toBe(sandbox1);
      expect(mockGetNamespacedCustomObject).toHaveBeenCalledTimes(2);
    });

    it("re-attaches when cached handle is inactive (closed)", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockDeleteNamespacedCustomObject.mockResolvedValue({});
      mockSandboxReadyFlow("sandbox-reattach");

      const client = new SandboxClient();
      const sandbox1 = await client.createSandbox("tpl");
      const claimName = sandbox1.claimName;

      await sandbox1.close(); // marks as inactive

      // Mock claim verification and watch for re-attach
      mockGetNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-reattach");

      const sandbox2 = await client.getSandbox(claimName);
      expect(sandbox2).not.toBe(sandbox1);
      expect(sandbox2.isActive).toBe(true);
      expect(sandbox2.claimName).toBe(claimName);
    });

    it("throws when claim not found in Kubernetes", async () => {
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );

      const client = new SandboxClient();
      await expect(client.getSandbox("nonexistent-claim")).rejects.toThrow(
        "SandboxClaim 'nonexistent-claim' not found",
      );
    });

    it("shares one attach between concurrent calls for the same claim", async () => {
      // Claim GET, sandbox-name resolution and readiness are all satisfied by
      // the initial GETs, so the attach needs no watch.
      mockGetNamespacedCustomObject.mockResolvedValue({
        metadata: { name: "shared-sandbox", annotations: {} },
        status: {
          sandbox: { name: "shared-sandbox" },
          conditions: [{ type: "Ready", status: "True" }],
        },
      });

      const client = new SandboxClient();
      const [first, second] = await Promise.all([
        client.getSandbox("shared-claim"),
        client.getSandbox("shared-claim"),
      ]);

      expect(second).toBe(first);
      // A single attach: claim verification + resolveSandboxName + readiness.
      expect(mockGetNamespacedCustomObject).toHaveBeenCalledTimes(3);
      // The registered handle is the one both callers hold.
      expect(client.listActiveSandboxes()).toEqual([
        { namespace: "default", claimName: "shared-claim" },
      ]);
    });

    it("joins an in-flight createSandbox() instead of attaching a second handle", async () => {
      // A caller that discovers the claim (e.g. via listAllSandboxes()) while
      // createSandbox() is still waiting for readiness must get the handle that
      // create registers — not a competing one that create's registry.set()
      // would then drop, leaving it active but untracked.
      let claimName = "";
      mockCreateNamespacedCustomObject.mockImplementationOnce(
        (args: { body: { metadata: { name: string } } }) => {
          claimName = args.body.metadata.name;
          return Promise.resolve({});
        },
      );

      // Initial GET of resolveSandboxName: claim not resolved yet, so the
      // provision parks on the watch until the test releases it.
      mockGetNamespacedCustomObject.mockResolvedValueOnce({ status: {} });
      let releaseWatch: (() => void) | undefined;
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          releaseWatch = () =>
            callback("MODIFIED", {
              status: { sandbox: { name: "sandbox-joined" } },
            });
          return Promise.resolve(new AbortController());
        },
      );
      // Readiness is satisfied by the GET in watchForSandboxReady.
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: "sandbox-joined", annotations: {} },
        status: { conditions: [{ type: "Ready", status: "True" }] },
      });

      const client = new SandboxClient();
      const creating = client.createSandbox("tpl");
      await vi.waitFor(() => expect(releaseWatch).toBeDefined());

      const joining = client.getSandbox(claimName);
      releaseWatch?.();

      const [created, joined] = await Promise.all([creating, joining]);
      expect(joined).toBe(created);
      // No second attach ran: only the provision's own two GETs were issued.
      expect(mockGetNamespacedCustomObject).toHaveBeenCalledTimes(2);
      expect(client.listActiveSandboxes()).toEqual([
        { namespace: "default", claimName },
      ]);
    });

    it("allows a new attach after an in-flight attach fails", async () => {
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );

      const client = new SandboxClient();
      await expect(client.getSandbox("retry-claim")).rejects.toThrow(
        SandboxNotFoundError,
      );

      mockGetNamespacedCustomObject.mockResolvedValue({
        metadata: { name: "retry-sandbox", annotations: {} },
        status: {
          sandbox: { name: "retry-sandbox" },
          conditions: [{ type: "Ready", status: "True" }],
        },
      });

      const sandbox = await client.getSandbox("retry-claim");
      expect(sandbox.isActive).toBe(true);
    });

    it.each([
      ["pod-pending", "pod-pending"],
      ["", "sandbox-pending"],
    ])("with waitForReady false, resolves pod annotation %j to %j before Ready", async (podAnnotation, expectedPodName) => {
      // 1) claim verification, 2) resolveSandboxName, 3) Sandbox existence.
      mockGetNamespacedCustomObject.mockResolvedValueOnce({});
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        status: { sandbox: { name: "sandbox-pending" } },
      });
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: {
          name: "sandbox-pending",
          annotations: { [POD_NAME_ANNOTATION]: podAnnotation },
        },
        status: {
          conditions: [{ type: "Ready", status: "False" }],
          podIPs: ["10.0.0.7"],
        },
      });

      const client = new SandboxClient();
      const sandbox = await client.getSandbox("claim-pending", undefined, {
        waitForReady: false,
      });

      expect(sandbox.sandboxName).toBe("sandbox-pending");
      expect(sandbox.podName).toBe(expectedPodName);
      expect(sandbox.podIP).toBe("10.0.0.7");
      expect(mockWatchFn).not.toHaveBeenCalled();
    });

    it("with waitForReady false, throws SandboxNotFoundError when the Sandbox is gone", async () => {
      mockGetNamespacedCustomObject.mockResolvedValueOnce({});
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        status: { sandbox: { name: "sandbox-gone" } },
      });
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );

      const client = new SandboxClient();
      await expect(
        client.getSandbox("claim-gone", undefined, { waitForReady: false }),
      ).rejects.toBeInstanceOf(SandboxNotFoundError);
      expect(client.listActiveSandboxes()).toEqual([]);
    });

    it("replaces a handle attached before its in-cluster address existed", async () => {
      const pending = {
        metadata: { name: "sb-early", annotations: {} },
        status: { conditions: [{ type: "Ready", status: "False" }] },
      };
      const resolved = { status: { sandbox: { name: "sb-early" } } };
      // waitForReady: false attach: claim, resolve, Sandbox (no pod IP yet).
      mockGetNamespacedCustomObject
        .mockResolvedValueOnce({})
        .mockResolvedValueOnce(resolved)
        .mockResolvedValueOnce(pending);

      const client = new SandboxClient({
        sandboxd: { connectivity: "in-cluster-pod-ip" },
      });
      const early = await client.getSandbox("claim-early", undefined, {
        waitForReady: false,
      });
      expect(early.podIP).toBe("");

      // Cache-hit checks (claim, Sandbox), then a full re-attach that now
      // sees the Ready Sandbox with its pod IP.
      mockGetNamespacedCustomObject
        .mockResolvedValueOnce(resolved)
        .mockResolvedValueOnce(pending)
        .mockResolvedValueOnce({})
        .mockResolvedValueOnce(resolved)
        .mockResolvedValueOnce({
          metadata: { name: "sb-early", annotations: {} },
          status: {
            conditions: [{ type: "Ready", status: "True" }],
            podIPs: ["10.0.0.9"],
          },
        });

      const ready = await client.getSandbox("claim-early");
      expect(ready).not.toBe(early);
      expect(ready.podIP).toBe("10.0.0.9");
      expect(early.isActive).toBe(false);
    });

    it("reuses a router-port-forward handle that has no pod IP", async () => {
      const pending = {
        metadata: { name: "sb-router", annotations: {} },
        status: { conditions: [{ type: "Ready", status: "False" }] },
      };
      const resolved = { status: { sandbox: { name: "sb-router" } } };
      mockGetNamespacedCustomObject
        .mockResolvedValueOnce({})
        .mockResolvedValueOnce(resolved)
        .mockResolvedValueOnce(pending);

      const client = new SandboxClient({
        sandboxd: { connectivity: "router-port-forward" },
      });
      const early = await client.getSandbox("claim-router", undefined, {
        waitForReady: false,
      });
      expect(early.podIP).toBe("");

      mockGetNamespacedCustomObject
        .mockResolvedValueOnce(resolved)
        .mockResolvedValueOnce(pending);

      const again = await client.getSandbox("claim-router", undefined, {
        waitForReady: false,
      });
      expect(again).toBe(early);
      expect(early.isActive).toBe(true);
    });

    it("bounds claim resolution by resolveTimeout instead of the ready timeout", async () => {
      // The claim exists but never reports a Sandbox name.
      mockGetNamespacedCustomObject.mockResolvedValue({ status: {} });
      mockWatchFn.mockImplementation(() =>
        Promise.resolve(new AbortController()),
      );

      const client = new SandboxClient({ sandboxReadyTimeout: 180 });
      const start = Date.now();
      await expect(
        client.getSandbox("claim-unbound", undefined, { resolveTimeout: 0.2 }),
      ).rejects.toThrow("did not resolve within");
      expect(Date.now() - start).toBeLessThan(5_000);
    });

    it("rejects a non-positive or non-finite resolveTimeout", async () => {
      const client = new SandboxClient();
      for (const resolveTimeout of [
        0,
        -1,
        Number.NaN,
        Number.POSITIVE_INFINITY,
      ]) {
        await expect(
          client.getSandbox("claim", undefined, { resolveTimeout }),
        ).rejects.toBeInstanceOf(SandboxError);
      }
      expect(mockGetNamespacedCustomObject).not.toHaveBeenCalled();
    });

    // empty namespace string should be normalized to defaultNamespace
    it("normalizes empty namespace string to default namespace", async () => {
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        new Error("HTTP 404"),
      );

      const client = new SandboxClient();
      await expect(client.getSandbox("some-claim", "")).rejects.toThrow();

      const callArgs = mockGetNamespacedCustomObject.mock.calls[0][0];
      expect(callArgs.namespace).toBe("default");
    });
  });

  // ===== getSandboxByName =====

  describe("getSandboxByName()", () => {
    const sandboxObj = (
      name: string,
      ready: boolean,
      extra: { annotations?: Record<string, string> } & Record<
        string,
        unknown
      > = {},
    ) => {
      const { annotations = {}, ...status } = extra;
      return {
        metadata: { name, annotations },
        status: {
          conditions: [{ type: "Ready", status: ready ? "True" : "False" }],
          ...status,
        },
      };
    };

    const notFound = () => Object.assign(new Error("Not Found"), { code: 404 });

    it("returns an untracked handle without touching claims", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue(
        sandboxObj("sb-direct", true, {
          podIPs: ["10.0.0.4"],
          serviceFQDN: "sb-direct.team.svc.cluster.local",
        }),
      );

      const client = new SandboxClient();
      const sandbox = await client.getSandboxByName("sb-direct", "team");

      expect(sandbox).toBeInstanceOf(Sandbox);
      expect(sandbox.claimName).toBe("");
      expect(sandbox.sandboxName).toBe("sb-direct");
      expect(sandbox.podName).toBe("sb-direct");
      expect(sandbox.namespace).toBe("team");
      expect(sandbox.podIP).toBe("10.0.0.4");
      expect(sandbox.serviceFQDN).toBe("sb-direct.team.svc.cluster.local");
      for (const [args] of mockGetNamespacedCustomObject.mock.calls) {
        expect(args).toMatchObject({
          group: SANDBOX_API_GROUP,
          version: SANDBOX_API_VERSION,
          plural: SANDBOX_PLURAL_NAME,
          namespace: "team",
          name: "sb-direct",
        });
      }
      expect(mockCreateNamespacedCustomObject).not.toHaveBeenCalled();
      expect(mockWatchFn).not.toHaveBeenCalled();
      expect(client.listActiveSandboxes()).toEqual([]);
    });

    it("uses the pod-name annotation for the pod", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue(
        sandboxObj("sb-adopted", true, {
          annotations: { [POD_NAME_ANNOTATION]: "pool-pod-1" },
        }),
      );

      const sandbox = await new SandboxClient().getSandboxByName("sb-adopted");

      expect(sandbox.sandboxName).toBe("sb-adopted");
      expect(sandbox.podName).toBe("pool-pod-1");
    });

    it("waits for a Sandbox that is not Ready yet", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue(
        sandboxObj("sb-wait", false),
      );
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback(
            "MODIFIED",
            sandboxObj("sb-wait", true, { podIPs: ["10.0.0.6"] }),
          );
          return Promise.resolve(new AbortController());
        },
      );

      const sandbox = await new SandboxClient().getSandboxByName("sb-wait");

      expect(sandbox.podIP).toBe("10.0.0.6");
      expect(mockWatchFn.mock.calls[0][1]).toMatchObject({
        fieldSelector: "metadata.name=sb-wait",
      });
    });

    it("with waitForReady false, returns without waiting for Ready", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue(
        sandboxObj("sb-pending", false),
      );

      const sandbox = await new SandboxClient().getSandboxByName(
        "sb-pending",
        undefined,
        { waitForReady: false },
      );

      expect(sandbox.sandboxName).toBe("sb-pending");
      expect(sandbox.podIP).toBe("");
      expect(mockWatchFn).not.toHaveBeenCalled();
    });

    it("throws SandboxNotFoundError at once when the Sandbox does not exist", async () => {
      mockGetNamespacedCustomObject.mockRejectedValue(notFound());

      const client = new SandboxClient();
      for (const opts of [undefined, { waitForReady: false }]) {
        await expect(
          client.getSandboxByName("sb-gone", undefined, opts),
        ).rejects.toBeInstanceOf(SandboxNotFoundError);
      }
      expect(mockWatchFn).not.toHaveBeenCalled();
    });

    it("throws SandboxError, not SandboxNotFoundError, on other API errors", async () => {
      mockGetNamespacedCustomObject.mockRejectedValue(
        Object.assign(new Error("boom"), { code: 500 }),
      );

      const err = await new SandboxClient()
        .getSandboxByName("sb-err")
        .catch((e) => e);

      expect(err).toBeInstanceOf(SandboxError);
      expect(err).not.toBeInstanceOf(SandboxNotFoundError);
    });

    it("throws SandboxTimeoutError when the Sandbox does not become Ready", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue(
        sandboxObj("sb-slow", false),
      );
      mockWatchFn.mockImplementation(() =>
        Promise.resolve(new AbortController()),
      );

      await expect(
        new SandboxClient().getSandboxByName("sb-slow", undefined, {
          sandboxReadyTimeout: 0.2,
        }),
      ).rejects.toBeInstanceOf(SandboxTimeoutError);
    });

    it("fails on a missing in-cluster address only when it waits for Ready", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue(
        sandboxObj("sb-nosvc", true, { podIPs: ["10.0.0.3"] }),
      );
      const client = new SandboxClient({
        sandboxd: { connectivity: "in-cluster-service" },
      });

      await expect(client.getSandboxByName("sb-nosvc")).rejects.toBeInstanceOf(
        SandboxNoServiceError,
      );
      await expect(
        client.getSandboxByName("sb-nosvc", undefined, { waitForReady: false }),
      ).resolves.toBeInstanceOf(Sandbox);
    });

    it("close() releases the handle but deletes nothing", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue(
        sandboxObj("sb-keep", true),
      );

      const sandbox = await new SandboxClient().getSandboxByName("sb-keep");
      await sandbox.close();

      expect(sandbox.isActive).toBe(false);
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("leaves the handle open when the client deletes everything it tracks", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue(
        sandboxObj("sb-own", true),
      );

      const client = new SandboxClient();
      const sandbox = await client.getSandboxByName("sb-own");
      await client.deleteAll();

      expect(sandbox.isActive).toBe(true);
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("builds a separate handle for each call", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue(
        sandboxObj("sb-twice", true),
      );

      const client = new SandboxClient();
      const first = await client.getSandboxByName("sb-twice");
      const second = await client.getSandboxByName("sb-twice");

      expect(second).not.toBe(first);
    });

    it("uses the default namespace for an empty or omitted namespace", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue(
        sandboxObj("sb-ns", true),
      );

      const client = new SandboxClient({ namespace: "team-a" });
      for (const ns of [undefined, ""]) {
        const sandbox = await client.getSandboxByName("sb-ns", ns);
        expect(sandbox.namespace).toBe("team-a");
      }
    });

    it.each([
      "",
      "Has-Upper",
      "has space",
      "a=b,metadata.name=c",
      "-leading-hyphen",
      "x".repeat(254),
    ])("rejects the invalid name %p before calling the API", async (name) => {
      await expect(
        new SandboxClient().getSandboxByName(name),
      ).rejects.toBeInstanceOf(SandboxError);
      expect(mockGetNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("rejects a non-positive or non-finite sandboxReadyTimeout", async () => {
      const client = new SandboxClient();
      for (const sandboxReadyTimeout of [
        0,
        -1,
        Number.NaN,
        Number.POSITIVE_INFINITY,
      ]) {
        await expect(
          client.getSandboxByName("sb-timeout", undefined, {
            sandboxReadyTimeout,
          }),
        ).rejects.toThrow(/sandboxReadyTimeout must be a positive number/);
      }
      expect(mockGetNamespacedCustomObject).not.toHaveBeenCalled();
    });
  });

  // ===== listActiveSandboxes =====

  describe("listActiveSandboxes()", () => {
    it("returns active sandboxes and omits closed ones", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValue({});
      mockDeleteNamespacedCustomObject.mockResolvedValue({});

      mockSandboxReadyFlow("sandbox-a");
      mockSandboxReadyFlow("sandbox-b");

      const client = new SandboxClient();
      const sb1 = await client.createSandbox("tpl");
      const sb2 = await client.createSandbox("tpl");

      expect(client.listActiveSandboxes()).toHaveLength(2);

      await sb1.close();
      const active = client.listActiveSandboxes();
      expect(active).toHaveLength(1);
      expect(active[0].claimName).toBe(sb2.claimName);
    });

    it("returns empty list when no sandboxes", () => {
      const client = new SandboxClient();
      expect(client.listActiveSandboxes()).toEqual([]);
    });
  });

  // ===== listAllSandboxes =====

  describe("listAllSandboxes()", () => {
    it("returns claim names from Kubernetes", async () => {
      mockListNamespacedCustomObject.mockResolvedValueOnce({
        items: [
          { metadata: { name: "sandbox-claim-aaa" } },
          { metadata: { name: "sandbox-claim-bbb" } },
        ],
      });

      const client = new SandboxClient();
      const names = await client.listAllSandboxes("default");

      expect(names).toEqual(["sandbox-claim-aaa", "sandbox-claim-bbb"]);
      expect(mockListNamespacedCustomObject.mock.calls[0][0]).toStrictEqual({
        group: CLAIM_API_GROUP,
        version: CLAIM_API_VERSION,
        namespace: "default",
        plural: CLAIM_PLURAL_NAME,
      });
    });

    it("returns empty array when no claims exist", async () => {
      mockListNamespacedCustomObject.mockResolvedValueOnce({ items: [] });
      const client = new SandboxClient();
      expect(await client.listAllSandboxes()).toEqual([]);
      expect(mockListNamespacedCustomObject.mock.calls[0][0]).toStrictEqual({
        group: CLAIM_API_GROUP,
        version: CLAIM_API_VERSION,
        namespace: "default",
        plural: CLAIM_PLURAL_NAME,
      });
    });

    it.each([
      "app=my-agent",
      "env in (dev,test),!disabled",
      "team",
      "",
    ])("passes label selector %j to Kubernetes unchanged", async (labelSelector) => {
      mockListNamespacedCustomObject.mockResolvedValueOnce({
        items: [{ metadata: { name: "sandbox-claim-aaa" } }],
      });
      const client = new SandboxClient({ namespace: "team-a" });

      expect(await client.listAllSandboxes("team-b", labelSelector)).toEqual([
        "sandbox-claim-aaa",
      ]);
      expect(mockListNamespacedCustomObject).toHaveBeenCalledOnce();
      expect(mockListNamespacedCustomObject.mock.calls[0][0]).toStrictEqual({
        group: CLAIM_API_GROUP,
        version: CLAIM_API_VERSION,
        namespace: "team-b",
        plural: CLAIM_PLURAL_NAME,
        labelSelector,
      });
    });

    it("omits an undefined label selector", async () => {
      mockListNamespacedCustomObject.mockResolvedValueOnce({ items: [] });
      const client = new SandboxClient();

      await client.listAllSandboxes("team-a", undefined);

      expect(mockListNamespacedCustomObject.mock.calls[0][0]).toStrictEqual({
        group: CLAIM_API_GROUP,
        version: CLAIM_API_VERSION,
        namespace: "team-a",
        plural: CLAIM_PLURAL_NAME,
      });
    });

    it.each([
      undefined,
      "",
    ])("uses the configured default namespace when namespace is %j", async (namespace) => {
      mockListNamespacedCustomObject.mockResolvedValueOnce({ items: [] });
      const client = new SandboxClient({ namespace: "team-a" });

      await client.listAllSandboxes(namespace, "app=my-agent");

      expect(mockListNamespacedCustomObject).toHaveBeenCalledOnce();
      expect(mockListNamespacedCustomObject.mock.calls[0][0]).toStrictEqual({
        group: CLAIM_API_GROUP,
        version: CLAIM_API_VERSION,
        namespace: "team-a",
        plural: CLAIM_PLURAL_NAME,
        labelSelector: "app=my-agent",
      });
    });

    it.each([
      { response: { items: [] }, expected: [] },
      { response: {}, expected: [] },
      {
        response: {
          items: [
            { metadata: { name: "sandbox-claim-bbb" } },
            {},
            { metadata: {} },
            { metadata: { name: "" } },
            { metadata: { name: "sandbox-claim-aaa" } },
          ],
        },
        expected: ["sandbox-claim-bbb", "sandbox-claim-aaa"],
      },
    ])("extracts claim names from $response with a selector", async ({
      response,
      expected,
    }) => {
      mockListNamespacedCustomObject.mockResolvedValueOnce(response);
      const client = new SandboxClient();

      expect(await client.listAllSandboxes("default", "app=my-agent")).toEqual(
        expected,
      );
      expect(mockListNamespacedCustomObject.mock.calls[0][0]).toHaveProperty(
        "labelSelector",
        "app=my-agent",
      );
    });

    it("propagates the original Kubernetes error with a selector", async () => {
      const error = new Error("Forbidden");
      mockListNamespacedCustomObject.mockRejectedValueOnce(error);
      const client = new SandboxClient();

      await expect(
        client.listAllSandboxes("default", "app=my-agent"),
      ).rejects.toBe(error);
      expect(mockListNamespacedCustomObject).toHaveBeenCalledOnce();
    });
  });

  // ===== deleteSandbox =====

  describe("deleteSandbox()", () => {
    it("closes tracked sandbox and removes from registry", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockDeleteNamespacedCustomObject.mockResolvedValue({});
      mockSandboxReadyFlow("sandbox-del");

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl");
      const claimName = sandbox.claimName;

      expect(client.listActiveSandboxes()).toHaveLength(1);

      await client.deleteSandbox(claimName);

      expect(sandbox.isActive).toBe(false);
      expect(client.listActiveSandboxes()).toHaveLength(0);
    });

    it("deletes claim directly when sandbox is not tracked", async () => {
      mockDeleteNamespacedCustomObject.mockResolvedValueOnce({});

      const client = new SandboxClient();
      await client.deleteSandbox("untracked-claim", "default");

      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledOnce();
      const args = mockDeleteNamespacedCustomObject.mock.calls[0][0];
      expect(args.name).toBe("untracked-claim");
    });

    it.each([
      "",
      ".",
      "..",
    ])("never sends a DELETE for claim name %j", async (name) => {
      const client = new SandboxClient();
      await client.deleteSandbox(name, "default");
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("does not throw when claim is already 404", async () => {
      mockDeleteNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );

      const client = new SandboxClient();
      await expect(
        client.deleteSandbox("missing-claim"),
      ).resolves.toBeUndefined();
    });

    it("surfaces a non-404 delete failure so the caller can retry", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-del-retry");

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl");

      // First delete fails transiently...
      mockDeleteNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Service Unavailable"), { code: 503 }),
      );
      await expect(
        client.deleteSandbox(sandbox.claimName),
      ).rejects.toBeInstanceOf(SandboxError);

      // ...the client still tracks the handle, so a retry closes it again.
      mockDeleteNamespacedCustomObject.mockResolvedValueOnce({});
      await expect(
        client.deleteSandbox(sandbox.claimName),
      ).resolves.toBeUndefined();
      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledTimes(2);
    });
  });

  // ===== deleteAll =====

  describe("deleteAll()", () => {
    it("closes all tracked sandboxes", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValue({});
      mockDeleteNamespacedCustomObject.mockResolvedValue({});

      mockSandboxReadyFlow("sandbox-all-a");
      mockSandboxReadyFlow("sandbox-all-b");

      const client = new SandboxClient();
      const sb1 = await client.createSandbox("tpl");
      const sb2 = await client.createSandbox("tpl");

      expect(client.listActiveSandboxes()).toHaveLength(2);

      await client.deleteAll();

      expect(sb1.isActive).toBe(false);
      expect(sb2.isActive).toBe(false);
      expect(client.listActiveSandboxes()).toHaveLength(0);
    });

    it("is idempotent when no sandboxes exist", async () => {
      const client = new SandboxClient();
      await expect(client.deleteAll()).resolves.toBeUndefined();
    });

    it("deletes the claim of a createSandbox() that is still in flight", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValue({});
      // Claim exists but has not resolved a sandbox name yet.
      mockGetNamespacedCustomObject.mockResolvedValue({
        metadata: { resourceVersion: "1" },
        status: {},
      });

      let claimWatchCallback:
        | ((type: string, obj: Record<string, unknown>) => void)
        | undefined;
      mockWatchFn.mockImplementation(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          claimWatchCallback = callback;
          return Promise.resolve(new AbortController());
        },
      );
      mockDeleteNamespacedCustomObject.mockImplementation(() => {
        // The deletion reaches the pending watch, as it would in a cluster.
        claimWatchCallback?.("DELETED", {});
        return Promise.resolve({});
      });

      const client = new SandboxClient();
      const pending = client.createSandbox("tpl");
      await vi.waitFor(() => expect(claimWatchCallback).toBeDefined());

      await client.deleteAll();

      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledWith(
        expect.objectContaining({ plural: CLAIM_PLURAL_NAME }),
      );
      await expect(pending).rejects.toBeInstanceOf(SandboxError);
    });

    it("tears down a claim whose create landed after the sweep", async () => {
      let releaseCreate: (() => void) | undefined;
      const createLanded = new Promise<void>((resolve) => {
        releaseCreate = resolve;
      });
      mockCreateNamespacedCustomObject.mockImplementation(async () => {
        await createLanded;
        return {};
      });
      // The sweep runs before the apiserver has the claim...
      mockDeleteNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );
      // ...so the rollback inside createSandbox() has to remove it instead.
      mockDeleteNamespacedCustomObject.mockResolvedValue({});

      const client = new SandboxClient();
      const pending = client.createSandbox("tpl");
      await vi.waitFor(() =>
        expect(mockCreateNamespacedCustomObject).toHaveBeenCalled(),
      );

      const sweep = client.deleteAll();
      await vi.waitFor(() =>
        expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledTimes(1),
      );
      releaseCreate?.();

      await expect(pending).rejects.toBeInstanceOf(SandboxError);
      await sweep;
      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledTimes(2);
    });

    it("discards a handle whose create resolved during the sweep", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValue({});
      mockGetNamespacedCustomObject.mockResolvedValue({
        metadata: { resourceVersion: "1" },
        status: {},
      });

      // The claim resolves a sandbox name right away; the Sandbox watch is held
      // open so readiness can be delivered while the sweep is in flight.
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            status: { sandbox: { name: "sandbox-race" } },
          });
          return Promise.resolve(new AbortController());
        },
      );
      let sandboxWatchCallback:
        | ((type: string, obj: Record<string, unknown>) => void)
        | undefined;
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          sandboxWatchCallback = callback;
          return Promise.resolve(new AbortController());
        },
      );

      let releaseDelete: (() => void) | undefined;
      const deleteLanded = new Promise<void>((resolve) => {
        releaseDelete = resolve;
      });
      mockDeleteNamespacedCustomObject.mockImplementation(async () => {
        await deleteLanded;
        return {};
      });

      const client = new SandboxClient();
      const pending = client.createSandbox("tpl");
      await vi.waitFor(() => expect(sandboxWatchCallback).toBeDefined());

      const sweep = client.deleteAll();
      await vi.waitFor(() =>
        expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledTimes(1),
      );

      // The sandbox turns ready before the claim deletion completes, so the
      // create registers a handle for a claim that is already being removed.
      sandboxWatchCallback?.("MODIFIED", {
        metadata: { name: "sandbox-race", annotations: {} },
        status: { conditions: [{ type: "Ready", status: "True" }] },
      });
      const sandbox = await pending;
      releaseDelete?.();
      await sweep;

      expect(sandbox.isActive).toBe(false);
      expect(client.listActiveSandboxes()).toHaveLength(0);
    });
  });

  // ===== tracking until the claim is deleted =====

  describe("tracking a claim until it is deleted", () => {
    const deletedNames = () =>
      mockDeleteNamespacedCustomObject.mock.calls.map(([arg]) => arg.name);

    it.each([
      "close",
      "deleteSandbox",
      "deleteAll",
    ])("deleteAll() retries a claim that %s failed to delete", async (method) => {
      mockCreateNamespacedCustomObject.mockResolvedValue({});
      mockSandboxReadyFlow("sb");
      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl");

      mockDeleteNamespacedCustomObject.mockRejectedValueOnce(k8sError(503));
      if (method === "close") {
        await expect(sandbox.close()).rejects.toBeInstanceOf(SandboxError);
      } else if (method === "deleteSandbox") {
        await expect(
          client.deleteSandbox(sandbox.claimName),
        ).rejects.toBeInstanceOf(SandboxError);
      } else {
        await client.deleteAll();
      }
      // Listing must not make the client forget the closed handle.
      expect(client.listActiveSandboxes()).toEqual([]);

      mockDeleteNamespacedCustomObject.mockResolvedValue({});
      await client.deleteAll();
      expect(deletedNames()).toEqual([sandbox.claimName, sandbox.claimName]);
    });

    it("deleteAll() retries a claim that createSandbox() could not roll back", async () => {
      mockCreateNamespacedCustomObject.mockRejectedValueOnce(k8sError(500));
      mockDeleteNamespacedCustomObject.mockRejectedValueOnce(k8sError(503));
      const client = new SandboxClient();
      await expect(client.createSandbox("tpl")).rejects.toThrow();

      mockDeleteNamespacedCustomObject.mockResolvedValue({});
      await client.deleteAll();
      await client.deleteAll();
      const names = deletedNames();
      expect(names).toHaveLength(2);
      expect(names[1]).toBe(names[0]);
    });

    it.each([
      { name: "keeps the handle when the claim read fails", uid: undefined },
      { name: "keeps the handle when the claim is unchanged", uid: "uid-1" },
      { name: "drops the handle when the claim was replaced", uid: "uid-2" },
    ])("a failed re-attach $name", async ({ uid }) => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { uid: "uid-1" },
      });
      mockSandboxReadyFlow("sb");
      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl");
      await sandbox.closeLocal();

      mockGetNamespacedCustomObject.mockReset();
      if (uid === undefined) {
        mockGetNamespacedCustomObject.mockRejectedValue(k8sError(500));
      } else {
        mockGetNamespacedCustomObject.mockResolvedValue({ metadata: { uid } });
      }
      mockWatchFn.mockReset();
      mockWatchFn.mockImplementation((_path, _query, callback) => {
        callback("DELETED", { metadata: { uid } });
        return Promise.resolve(new AbortController());
      });
      await expect(client.getSandbox(sandbox.claimName)).rejects.toThrow();

      mockDeleteNamespacedCustomObject.mockResolvedValue({});
      await client.deleteAll();
      expect(deletedNames()).toEqual(
        uid === "uid-2" ? [] : [sandbox.claimName],
      );
    });

    it("beforeExit cleanup tries a failing delete only once", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValue({});
      mockSandboxReadyFlow("sb");
      const client = new SandboxClient();
      await client.createSandbox("tpl");
      mockDeleteNamespacedCustomObject.mockRejectedValue(k8sError(503));

      const cleanup = client as unknown as ExitCleanup;
      await cleanup.releaseBeforeExit();
      await cleanup.releaseBeforeExit();
      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledOnce();
    });
  });

  // ===== [Symbol.asyncDispose] =====

  describe("[Symbol.asyncDispose]()", () => {
    it.each([
      "client",
      "handle",
    ])("disposing the %s keeps a named claim", async (target) => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockDeleteNamespacedCustomObject.mockResolvedValue({});
      mockSandboxReadyFlow("sb");
      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl", "default", {
        claimName: "my-claim",
      });

      await (target === "client" ? client : sandbox)[Symbol.asyncDispose]();

      expect(sandbox.isActive).toBe(false);
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });

    it("deletes a generated claim", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockDeleteNamespacedCustomObject.mockResolvedValue({});
      mockSandboxReadyFlow("sandbox-dispose");

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("tpl");

      await client[Symbol.asyncDispose]();

      expect(sandbox.isActive).toBe(false);
      expect(mockDeleteNamespacedCustomObject).toHaveBeenCalledOnce();
    });
  });

  // ===== getSandbox() re-attach preserves the SandboxClaim =====

  describe("getSandbox() preserves SandboxClaim on re-attach", () => {
    it("does not delete the SandboxClaim when re-attaching a stale handle", async () => {
      mockGetNamespacedCustomObject.mockResolvedValue({
        metadata: { name: "test-claim", annotations: {} },
        status: {
          sandbox: { name: "test-sandbox" },
          sandboxRef: { name: "test-sandbox", namespace: "default" },
          conditions: [{ type: "Ready", status: "True" }],
        },
      });

      mockSandboxReadyFlow("test-sandbox");

      const client = new SandboxClient();

      // First createSandbox so we have something in the registry.
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      const sandbox = await client.createSandbox("tpl");
      const claimName = sandbox.claimName;
      const sandboxName = sandbox.sandboxName;

      // Close locally to mark it inactive (simulates a stale handle).
      await sandbox.closeLocal();
      expect(sandbox.isActive).toBe(false);

      // getSandbox should re-attach; set up watch mocks for the re-attach flow.
      mockSandboxReadyFlow(sandboxName);
      mockGetNamespacedCustomObject.mockResolvedValue({
        metadata: { name: claimName, annotations: {} },
        status: {
          sandbox: { name: sandboxName },
          sandboxRef: { name: sandboxName, namespace: "default" },
          conditions: [{ type: "Ready", status: "True" }],
        },
      });

      const reattached = await client.getSandbox(claimName);
      expect(reattached).toBeInstanceOf(Sandbox);
      expect(reattached.isActive).toBe(true);

      // The claim must NOT have been deleted during re-attachment.
      expect(mockDeleteNamespacedCustomObject).not.toHaveBeenCalled();
    });
  });

  // ===== watch miss on already-ready claim =====

  describe("watch miss on already-ready claim", () => {
    it("createSandbox resolves when claim is already ready (initial GET needed)", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});

      // watch fires no events — simulates a resource that was ready before watch started
      mockWatchFn.mockImplementation(
        (_path: string, _query: unknown, _cb: unknown, _done: unknown) =>
          Promise.resolve(new AbortController()),
      );

      // GET returns an object whose status satisfies both:
      //   - resolveSandboxName:  status.sandbox.name is set
      //   - watchForSandboxReady: status.conditions includes Ready=True
      // Use Once×2 (not persistent mockResolvedValue) to avoid polluting later tests.
      const readyObject = {
        metadata: { name: "already-ready-sandbox", annotations: {} },
        status: {
          sandbox: { name: "already-ready-sandbox" },
          conditions: [{ type: "Ready", status: "True" }],
        },
      };
      mockGetNamespacedCustomObject.mockResolvedValueOnce(readyObject);
      mockGetNamespacedCustomObject.mockResolvedValueOnce(readyObject);

      const client = new SandboxClient({
        sandboxReadyTimeout: 1, // 1s timeout — watch-only code would time out
      });

      await expect(client.createSandbox("tpl")).resolves.toBeInstanceOf(
        Sandbox,
      );
    }, 5_000);
  });

  // ===== watch resumes from the GET resourceVersion =====

  describe("watch starts from the preceding GET's resourceVersion", () => {
    // A Sandbox watch pass that immediately reports the resource Ready.
    const sandboxReadyWatch =
      (name: string) =>
      (
        _path: string,
        _query: unknown,
        callback: (type: string, obj: Record<string, unknown>) => void,
      ) => {
        callback("MODIFIED", {
          metadata: { name, annotations: {} },
          status: { conditions: [{ type: "Ready", status: "True" }] },
        });
        return Promise.resolve(new AbortController());
      };

    it("claim watch passes the claim's metadata.resourceVersion", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      // GET claim: exists, has a resourceVersion, but no sandbox name yet.
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { resourceVersion: "claim-rv-123" },
        status: {},
      });
      // Claim watch resolves the sandbox name...
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", { status: { sandbox: { name: "sb-rv" } } });
          return Promise.resolve(new AbortController());
        },
      );
      // ...then the sandbox watch reports Ready.
      mockWatchFn.mockImplementationOnce(sandboxReadyWatch("sb-rv"));

      const client = new SandboxClient();
      await client.createSandbox("tpl");

      const claimWatchQuery = mockWatchFn.mock.calls[0][1] as {
        resourceVersion?: string;
      };
      expect(claimWatchQuery.resourceVersion).toBe("claim-rv-123");
    });

    it("sandbox watch passes the Sandbox's metadata.resourceVersion", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      // GET claim: already resolved to a sandbox name (no claim watch happens).
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { resourceVersion: "claim-rv" },
        status: { sandbox: { name: "sb-ready" } },
      });
      // GET sandbox: exists with a resourceVersion, not Ready yet.
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: "sb-ready", resourceVersion: "sandbox-rv-456" },
        status: {},
      });
      mockWatchFn.mockImplementationOnce(sandboxReadyWatch("sb-ready"));

      const client = new SandboxClient();
      await client.createSandbox("tpl");

      // Only one watch was needed (the claim resolved via GET): the sandbox watch.
      const sandboxWatchQuery = mockWatchFn.mock.calls[0][1] as {
        resourceVersion?: string;
      };
      expect(sandboxWatchQuery.resourceVersion).toBe("sandbox-rv-456");
    });

    it("treats an ERROR watch event (stale resourceVersion) as a clean close and re-GETs", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      // First GET: claim not resolved yet.
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { resourceVersion: "stale" },
        status: {},
      });
      // First claim watch: apiserver rejects the resourceVersion with an ERROR event.
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("ERROR", { code: 410, message: "too old resource version" });
          return Promise.resolve(new AbortController());
        },
      );
      // Re-GET after the clean close: claim is now resolved.
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { resourceVersion: "fresh" },
        status: { sandbox: { name: "sb-after-410" } },
      });
      mockWatchFn.mockImplementationOnce(sandboxReadyWatch("sb-after-410"));

      const client = new SandboxClient({ sandboxReadyTimeout: 2 });
      const sandbox = await client.createSandbox("tpl");
      expect(sandbox.sandboxName).toBe("sb-after-410");
    }, 5_000);
  });

  // ===== watch done(null) triggers re-list (not immediate hang) =====
  // done(null) now causes re-list + re-watch in a loop.
  // The loop terminates via SandboxTimeoutError when the budget is exhausted.

  describe("watch stream clean close triggers re-list, not hang", () => {
    it("resolveSandboxName times out (not hangs) when done(null) fires and re-list stays unresolved", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});

      // watch immediately calls done(null) — clean close with no events
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          _cb: unknown,
          done: (err: unknown) => void,
        ) => {
          Promise.resolve().then(() => done(null));
          return Promise.resolve(new AbortController());
        },
      );
      // Subsequent watch passes never fire events → internal timer fires "closed"
      mockWatchFn.mockImplementation(
        (_p: string, _q: unknown, _cb: unknown, _done: unknown) =>
          Promise.resolve(new AbortController()),
      );

      const { SandboxTimeoutError } = await import("../exceptions.js");
      const client = new SandboxClient({
        sandboxReadyTimeout: 0.05, // 50 ms — exhausted after re-list + backoff
      });

      await expect(client.createSandbox("tpl")).rejects.toBeInstanceOf(
        SandboxTimeoutError,
      );
    }, 3_000);

    it("watchForSandboxReady times out (not hangs) when done(null) fires and sandbox stays not ready", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});

      // First watch: claim resolves sandbox name normally
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            status: { sandbox: { name: "test-sandbox" } },
          });
          return Promise.resolve(new AbortController());
        },
      );

      // Second watch (watchForSandboxReady): done(null) — clean close, no ready event
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          _cb: unknown,
          done: (err: unknown) => void,
        ) => {
          Promise.resolve().then(() => done(null));
          return Promise.resolve(new AbortController());
        },
      );
      // Subsequent watch passes never fire events → internal timer fires "closed"
      mockWatchFn.mockImplementation(
        (_p: string, _q: unknown, _cb: unknown, _done: unknown) =>
          Promise.resolve(new AbortController()),
      );

      const { SandboxTimeoutError } = await import("../exceptions.js");
      const client = new SandboxClient({
        sandboxReadyTimeout: 0.05, // 50 ms
      });

      await expect(client.createSandbox("tpl")).rejects.toBeInstanceOf(
        SandboxTimeoutError,
      );
    }, 3_000);

    it("treats the client library's 30s TimeoutError as a clean close and re-GETs", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      // GET claim: not resolved yet.
      mockGetNamespacedCustomObject.mockResolvedValueOnce({ status: {} });
      // Claim watch: @kubernetes/client-node 2.x aborts the request after 30s
      // and reports it as a DOMException named "TimeoutError".
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          _cb: unknown,
          done: (err: unknown) => void,
        ) => {
          Promise.resolve().then(() =>
            done(
              new DOMException(
                "The operation was aborted due to timeout",
                "TimeoutError",
              ),
            ),
          );
          return Promise.resolve(new AbortController());
        },
      );
      // Re-GET after the clean close: claim is now resolved.
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        status: { sandbox: { name: "sb-after-timeout" } },
      });
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            metadata: { name: "sb-after-timeout", annotations: {} },
            status: { conditions: [{ type: "Ready", status: "True" }] },
          });
          return Promise.resolve(new AbortController());
        },
      );

      const client = new SandboxClient({ sandboxReadyTimeout: 2 });
      const sandbox = await client.createSandbox("tpl");
      expect(sandbox.sandboxName).toBe("sb-after-timeout");
    }, 5_000);
  });

  // ===== SandboxTimeoutError on timeout =====

  describe("timeout throws SandboxTimeoutError", () => {
    it("resolveSandboxName timeout throws SandboxTimeoutError (not SandboxNotFoundError)", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      // watch never fires any event → timeout
      mockWatchFn.mockImplementation(
        (_p: string, _q: unknown, _cb: unknown, _done: unknown) =>
          Promise.resolve(new AbortController()),
      );

      const client = new SandboxClient({
        sandboxReadyTimeout: 0.05, // 50 ms
      });

      const { SandboxTimeoutError } = await import("../exceptions.js");
      await expect(client.createSandbox("tpl")).rejects.toBeInstanceOf(
        SandboxTimeoutError,
      );
    }, 3_000);

    it("watchForSandboxReady timeout throws SandboxTimeoutError", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});

      // First watch: claim resolves immediately
      mockWatchFn.mockImplementationOnce(
        (
          _p: string,
          _q: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            status: { sandbox: { name: "sb-timeout" } },
          });
          return Promise.resolve(new AbortController());
        },
      );
      // Second watch (watchForSandboxReady): never fires → timeout
      mockWatchFn.mockImplementation(
        (_p: string, _q: unknown, _cb: unknown, _done: unknown) =>
          Promise.resolve(new AbortController()),
      );

      const client = new SandboxClient({
        sandboxReadyTimeout: 0.05,
      });

      const { SandboxTimeoutError } = await import("../exceptions.js");
      await expect(client.createSandbox("tpl")).rejects.toBeInstanceOf(
        SandboxTimeoutError,
      );
    }, 3_000);
  });

  // ===== watch startup failure =====

  describe("watch startup failure propagates", () => {
    it("resolveSandboxName rejects immediately when watcher.watch() rejects", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      // watch() Promise itself rejects (startup failure)
      mockWatchFn.mockImplementationOnce(
        (_p: string, _q: unknown, _cb: unknown, _done: unknown) =>
          Promise.reject(new Error("ECONNREFUSED")),
      );

      const client = new SandboxClient();
      await expect(client.createSandbox("tpl")).rejects.toThrow("ECONNREFUSED");
    });

    it("watchForSandboxReady rejects immediately when watcher.watch() rejects", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});

      // First watch succeeds (resolve sandbox name)
      mockWatchFn.mockImplementationOnce(
        (
          _p: string,
          _q: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            status: { sandbox: { name: "sb-19" } },
          });
          return Promise.resolve(new AbortController());
        },
      );
      // Second watch (watchForSandboxReady) fails at startup
      mockWatchFn.mockImplementationOnce(
        (_p: string, _q: unknown, _cb: unknown, _done: unknown) =>
          Promise.reject(new Error("watch startup failed")),
      );

      const client = new SandboxClient();
      await expect(client.createSandbox("tpl")).rejects.toThrow(
        "watch startup failed",
      );
    });
  });

  // ===== KubeConfig fail-fast =====

  describe("KubeConfig validation", () => {
    it("throws SandboxError when clusters array is empty", () => {
      // biome-ignore lint/complexity/useArrowFunction: constructor mock requires function keyword
      MockKubeConfig.mockImplementationOnce(function () {
        return {
          loadFromDefault: vi.fn(),
          clusters: [], // empty → no kubeconfig configured
          makeApiClient: vi.fn(),
        };
      });
      expect(() => new SandboxClient()).toThrow(SandboxError);
    });

    it("throws SandboxError when clusters is undefined", () => {
      // biome-ignore lint/complexity/useArrowFunction: constructor mock requires function keyword
      MockKubeConfig.mockImplementationOnce(function () {
        return {
          loadFromDefault: vi.fn(),
          clusters: undefined, // undefined → no kubeconfig configured
          makeApiClient: vi.fn(),
        };
      });
      expect(() => new SandboxClient()).toThrow(SandboxError);
    });

    it("throws SandboxError when only cluster is localhost:8080 (loadFromDefault fallback)", () => {
      // biome-ignore lint/complexity/useArrowFunction: constructor mock requires function keyword
      MockKubeConfig.mockImplementationOnce(function () {
        return {
          loadFromDefault: vi.fn(),
          clusters: [{ name: "in-cluster", server: "http://localhost:8080" }],
          makeApiClient: vi.fn(),
        };
      });
      expect(() => new SandboxClient()).toThrow(SandboxError);
    });
  });

  describe("injected kubeConfig", () => {
    // Deliberately has no clusters: an injected config is used as given, so
    // the ambient-config check must not reject it.
    function injectedKubeConfig() {
      return {
        clusters: [],
        makeApiClient: vi.fn().mockReturnValue({
          createNamespacedCustomObject: mockCreateNamespacedCustomObject,
          deleteNamespacedCustomObject: mockDeleteNamespacedCustomObject,
          getNamespacedCustomObject: mockGetNamespacedCustomObject,
          listNamespacedCustomObject: mockListNamespacedCustomObject,
        }),
      } as unknown as k8s.KubeConfig;
    }

    it("is used instead of loading the default configuration", () => {
      const kubeConfig = injectedKubeConfig();

      expect(() => new SandboxClient({ kubeConfig })).not.toThrow();

      expect(MockKubeConfig).not.toHaveBeenCalled();
      expect(kubeConfig.makeApiClient).toHaveBeenCalledWith(
        k8s.CustomObjectsApi,
      );
    });

    it("authenticates watches with the injected config", async () => {
      const kubeConfig = injectedKubeConfig();
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("injected-sandbox");

      const client = new SandboxClient({ kubeConfig });
      await client.createSandbox("tpl", "default");

      expect(k8s.Watch).toHaveBeenCalledWith(kubeConfig);
      expect(MockKubeConfig).not.toHaveBeenCalled();
    });
  });

  // ===== option validation =====

  describe("namespace DNS label validation", () => {
    it("throws SandboxError for namespace with uppercase letters", () => {
      expect(() => new SandboxClient({ namespace: "MyNamespace" })).toThrow(
        SandboxError,
      );
    });

    it("throws SandboxError for namespace exceeding 63 characters", () => {
      expect(() => new SandboxClient({ namespace: "a".repeat(64) })).toThrow(
        SandboxError,
      );
    });

    it("throws SandboxError for namespace starting with a hyphen", () => {
      expect(() => new SandboxClient({ namespace: "-bad-ns" })).toThrow(
        SandboxError,
      );
    });

    it("accepts valid lowercase namespace", () => {
      expect(
        () => new SandboxClient({ namespace: "my-namespace" }),
      ).not.toThrow();
    });
  });

  // ===== enableAutoCleanup idempotency =====

  describe("enableAutoCleanup()", () => {
    it("is idempotent: second call returns no-op and does not register duplicate handlers", () => {
      const client = new SandboxClient();
      const listenerCountBefore = process.listenerCount("SIGINT");

      const stop1 = client.enableAutoCleanup();
      const stop2 = client.enableAutoCleanup(); // should be no-op

      expect(process.listenerCount("SIGINT")).toBe(listenerCountBefore + 1);

      stop1(); // removes the real handler
      expect(process.listenerCount("SIGINT")).toBe(listenerCountBefore);

      // stop2 is no-op — calling it should not throw
      expect(() => stop2()).not.toThrow();
    });

    it("allows re-registration after stop()", () => {
      const client = new SandboxClient();
      const baseLine = process.listenerCount("SIGINT");

      const stop = client.enableAutoCleanup();
      expect(process.listenerCount("SIGINT")).toBe(baseLine + 1);
      stop();
      expect(process.listenerCount("SIGINT")).toBe(baseLine);

      // After stop(), a new call should register again
      const stop2 = client.enableAutoCleanup();
      expect(process.listenerCount("SIGINT")).toBe(baseLine + 1);
      stop2();
    });

    it("re-raises the signal only after every client finished cleaning up", async () => {
      const clientA = new SandboxClient();
      const clientB = new SandboxClient();

      // Hold clientA's cleanup open so clientB finishes first: the signal must
      // not be re-raised (terminating the process) until A is done too.
      let releaseA: (() => void) | undefined;
      const cleanupA = new Promise<void>((resolve) => {
        releaseA = resolve;
      });
      const exitA = vi
        .spyOn(clientA as unknown as ExitCleanup, "releaseOnExit")
        .mockImplementation(() => cleanupA);
      const exitB = vi
        .spyOn(clientB as unknown as ExitCleanup, "releaseOnExit")
        .mockResolvedValue(undefined);

      const killSpy = vi
        .spyOn(process, "kill")
        .mockImplementation(() => true as never);
      const baseLine = process.listenerCount("SIGINT");
      const stopA = clientA.enableAutoCleanup();
      const stopB = clientB.enableAutoCleanup();

      try {
        // Both clients share one handler, so the process is torn down once.
        expect(process.listenerCount("SIGINT")).toBe(baseLine + 1);

        process.emit("SIGINT", "SIGINT");

        await vi.waitFor(() => expect(exitB).toHaveBeenCalledTimes(1));
        expect(exitA).toHaveBeenCalledTimes(1);
        expect(killSpy).not.toHaveBeenCalled();

        releaseA?.();
        await vi.waitFor(() => expect(killSpy).toHaveBeenCalledTimes(1));
        expect(killSpy).toHaveBeenCalledWith(process.pid, "SIGINT");
      } finally {
        killSpy.mockRestore();
        exitA.mockRestore();
        exitB.mockRestore();
        stopA();
        stopB();
      }
    });
  });

  // ===== getSandbox() K8s re-validation on cache hit =====

  describe("getSandbox() K8s re-validation on cache hit", () => {
    it("evicts cached handle and throws when claim returns 404 on cache hit", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-evict");

      const client = new SandboxClient();
      const sandbox1 = await client.createSandbox("tpl");

      // K8s GET returns 404 during cache-hit validation
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );

      await expect(client.getSandbox(sandbox1.claimName)).rejects.toThrow(
        "SandboxClaim",
      );
      // Registry evicted — no active sandboxes remain
      expect(client.listActiveSandboxes()).toHaveLength(0);
    });

    it("evicts cached handle and throws SandboxNotFoundError when underlying Sandbox returns 404 on cache hit", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-underlying");

      const client = new SandboxClient();
      const sandbox1 = await client.createSandbox("tpl");

      // 1st GET: claim verify succeeds with matching sandbox name
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: sandbox1.claimName },
        status: { sandbox: { name: sandbox1.sandboxName } },
      });
      // 2nd GET: Sandbox CR returns 404
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );

      await expect(client.getSandbox(sandbox1.claimName)).rejects.toThrow(
        SandboxNotFoundError,
      );
      expect(client.listActiveSandboxes()).toHaveLength(0);
    });

    it("keeps cached handle and throws SandboxError on non-404 Sandbox GET error", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-non404");

      const client = new SandboxClient();
      const sandbox1 = await client.createSandbox("tpl");

      // 1st GET: claim verify succeeds with matching sandbox name
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: sandbox1.claimName },
        status: { sandbox: { name: sandbox1.sandboxName } },
      });
      // 2nd GET: Sandbox CR returns 500 (transient API server error)
      const apiErr = Object.assign(
        new Error("HTTP 500 internal server error"),
        {
          code: 500,
        },
      );
      mockGetNamespacedCustomObject.mockRejectedValueOnce(apiErr);

      let caught: unknown;
      try {
        await client.getSandbox(sandbox1.claimName);
      } catch (e) {
        caught = e;
      }
      expect(caught).toBeInstanceOf(SandboxError);
      expect(caught).not.toBeInstanceOf(SandboxNotFoundError);

      // A transient failure proves nothing about the Sandbox, so the handle
      // stays active and usable: a retry that succeeds returns the same one.
      expect(sandbox1.isActive).toBe(true);
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: sandbox1.claimName },
        status: { sandbox: { name: sandbox1.sandboxName } },
      });
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: sandbox1.sandboxName },
      });
      await expect(client.getSandbox(sandbox1.claimName)).resolves.toBe(
        sandbox1,
      );
    });

    it("evicts cached handle when sandboxRef name has changed since creation", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-original");

      const client = new SandboxClient();
      const sandbox1 = await client.createSandbox("tpl");

      // Cache-hit validation returns claim with a *different* sandbox name
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: sandbox1.claimName },
        status: {
          sandbox: { name: "sandbox-changed" },
          sandboxRef: { name: "sandbox-changed", namespace: "default" },
        },
      });

      // Set up re-attach watch flow for the new sandbox name
      mockSandboxReadyFlow("sandbox-changed");

      const sandbox2 = await client.getSandbox(sandbox1.claimName);
      expect(sandbox2.sandboxName).toBe("sandbox-changed");
    });
  });

  // ===== watch done(null) triggers re-list and re-watch =====

  describe("watch done(null) triggers re-list and re-watch", () => {
    it("createSandbox succeeds after done(null) if re-list finds resolved sandbox", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});

      // Initial GET for resolveSandboxName: not yet resolved
      mockGetNamespacedCustomObject.mockResolvedValueOnce({ status: {} });

      // First watch: done(null) immediately — clean close with no events
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          _cb: unknown,
          done: (err: unknown) => void,
        ) => {
          Promise.resolve().then(() => done(null));
          return Promise.resolve(new AbortController());
        },
      );

      // Re-list GET after done(null): claim is now resolved
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: "sandbox-relisted", annotations: {} },
        status: {
          sandbox: { name: "sandbox-relisted" },
          conditions: [{ type: "Ready", status: "True" }],
        },
      });

      // Second watch pass (watchForSandboxReady): sandbox already ready via GET
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: "sandbox-relisted", annotations: {} },
        status: {
          sandbox: { name: "sandbox-relisted" },
          conditions: [{ type: "Ready", status: "True" }],
        },
      });

      const client = new SandboxClient({
        sandboxReadyTimeout: 2,
      });

      // createSandbox eventually succeeds by re-listing after done(null).
      const sandbox = await client.createSandbox("tpl");
      expect(sandbox.sandboxName).toBe("sandbox-relisted");
    }, 5_000);
  });

  // ===== initial GET 404 → immediate SandboxNotFoundError, no watch =====

  describe("resolveSandboxName() 404 on initial GET", () => {
    it("throws SandboxNotFoundError immediately and never calls watch on 404", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      // Initial GET for claim returns 404
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );

      const { SandboxNotFoundError } = await import("../exceptions.js");
      const client = new SandboxClient();
      await expect(client.createSandbox("tpl")).rejects.toBeInstanceOf(
        SandboxNotFoundError,
      );
      // Watch must NEVER be called — 404 must fail immediately
      expect(mockWatchFn).not.toHaveBeenCalled();
    }, 3_000);
  });

  // ===== non-404 K8s errors are not collapsed into SandboxNotFoundError =====

  describe("getSandbox() non-404 error discrimination", () => {
    it("throws SandboxError (not SandboxNotFoundError) on non-404 error during cache miss", async () => {
      const k8sErr = Object.assign(new Error("Service Unavailable"), {
        code: 503,
      });
      mockGetNamespacedCustomObject.mockRejectedValueOnce(k8sErr);

      const { SandboxError, SandboxNotFoundError } = await import(
        "../exceptions.js"
      );
      const client = new SandboxClient();
      const err = await client
        .getSandbox("some-claim")
        .catch((e: unknown) => e);
      expect(err).toBeInstanceOf(SandboxError);
      expect(err).not.toBeInstanceOf(SandboxNotFoundError);
      // Original error preserved as cause
      expect((err as SandboxError).cause).toBe(k8sErr);
    });

    it("throws SandboxError (not SandboxNotFoundError) on non-404 error during cache hit", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-non404");

      const client = new SandboxClient();
      const sandbox1 = await client.createSandbox("tpl");

      // Cache-hit validation returns non-404 error
      const k8sErr = Object.assign(new Error("Internal Server Error"), {
        code: 500,
      });
      mockGetNamespacedCustomObject.mockRejectedValueOnce(k8sErr);

      const { SandboxError, SandboxNotFoundError } = await import(
        "../exceptions.js"
      );
      const err = await client
        .getSandbox(sandbox1.claimName)
        .catch((e: unknown) => e);
      expect(err).toBeInstanceOf(SandboxError);
      expect(err).not.toBeInstanceOf(SandboxNotFoundError);
      expect((err as SandboxError).cause).toBe(k8sErr);
      // Handle kept in the registry: the error says nothing about the sandbox.
      expect(client.listActiveSandboxes()).toEqual([
        { namespace: "default", claimName: sandbox1.claimName },
      ]);
    });
  });

  // ===== SandboxWarmPoolNotFoundError / SandboxTemplateNotFoundError =====

  describe("claim condition error detection", () => {
    it("watch path: throws SandboxWarmPoolNotFoundError on WarmPoolNotFound condition", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      // Initial GET returns no sandbox name yet
      mockGetNamespacedCustomObject.mockResolvedValueOnce({ status: {} });

      // Watch fires a MODIFIED event with WarmPoolNotFound condition
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            status: {
              conditions: [
                {
                  type: "Ready",
                  status: "False",
                  reason: "WarmPoolNotFound",
                  message: "pool not found",
                },
              ],
            },
          });
          return Promise.resolve(new AbortController());
        },
      );

      const client = new SandboxClient();
      await expect(client.createSandbox("missing-pool")).rejects.toBeInstanceOf(
        SandboxWarmPoolNotFoundError,
      );
    });

    it("GET path: throws SandboxWarmPoolNotFoundError on WarmPoolNotFound condition", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      // Initial GET returns WarmPoolNotFound condition
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        status: {
          conditions: [
            {
              type: "Ready",
              status: "False",
              reason: "WarmPoolNotFound",
              message: "pool not found",
            },
          ],
        },
      });

      const client = new SandboxClient();
      await expect(client.createSandbox("missing-pool")).rejects.toBeInstanceOf(
        SandboxWarmPoolNotFoundError,
      );
      // Watch must NOT have been called — error propagates from GET path
      expect(mockWatchFn).not.toHaveBeenCalled();
    });

    it("watch path: throws SandboxTemplateNotFoundError on Ready=False/TemplateNotFound condition", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockGetNamespacedCustomObject.mockResolvedValueOnce({ status: {} });

      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            status: {
              conditions: [
                {
                  type: "Ready",
                  status: "False",
                  reason: "TemplateNotFound",
                  message: "template missing",
                },
              ],
            },
          });
          return Promise.resolve(new AbortController());
        },
      );

      const client = new SandboxClient();
      await expect(
        client.createSandbox("warmpool-with-bad-tpl"),
      ).rejects.toBeInstanceOf(SandboxTemplateNotFoundError);
    });

    it("GET path: throws SandboxTemplateNotFoundError on Ready=False/TemplateNotFound condition", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        status: {
          conditions: [
            {
              type: "Ready",
              status: "False",
              reason: "TemplateNotFound",
              message: "template missing",
            },
          ],
        },
      });

      const client = new SandboxClient();
      await expect(
        client.createSandbox("warmpool-with-bad-tpl"),
      ).rejects.toBeInstanceOf(SandboxTemplateNotFoundError);
      expect(mockWatchFn).not.toHaveBeenCalled();
    });

    it("does NOT throw for Ready=True/TemplateNotFound (condition status mismatch)", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockGetNamespacedCustomObject.mockResolvedValueOnce({ status: {} });

      // Watch fires Ready=True with reason TemplateNotFound — should NOT error, just continue
      // Then immediately give the sandbox name
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            status: {
              conditions: [
                { type: "Ready", status: "True", reason: "TemplateNotFound" },
              ],
              sandbox: { name: "sandbox-ok" },
            },
          });
          return Promise.resolve(new AbortController());
        },
      );
      // Second watch: sandbox becomes ready
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            metadata: { name: "sandbox-ok", annotations: {} },
            status: { conditions: [{ type: "Ready", status: "True" }] },
          });
          return Promise.resolve(new AbortController());
        },
      );

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("warmpool-ok");
      expect(sandbox.sandboxName).toBe("sandbox-ok");
    });

    it("does NOT throw for Ready=True/WarmPoolNotFound (condition status mismatch)", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockGetNamespacedCustomObject.mockResolvedValueOnce({ status: {} });

      // Watch fires Ready=True with reason WarmPoolNotFound — should NOT error, just continue
      // Then immediately give the sandbox name
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            status: {
              conditions: [
                { type: "Ready", status: "True", reason: "WarmPoolNotFound" },
              ],
              sandbox: { name: "sandbox-ok" },
            },
          });
          return Promise.resolve(new AbortController());
        },
      );
      // Second watch: sandbox becomes ready
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            metadata: { name: "sandbox-ok", annotations: {} },
            status: { conditions: [{ type: "Ready", status: "True" }] },
          });
          return Promise.resolve(new AbortController());
        },
      );

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("warmpool-ok");
      expect(sandbox.sandboxName).toBe("sandbox-ok");
    });

    it("does NOT throw for Synced=False/WarmPoolNotFound (condition type mismatch)", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockGetNamespacedCustomObject.mockResolvedValueOnce({ status: {} });

      // Watch fires a condition of a different type (Synced) with reason WarmPoolNotFound —
      // should NOT error, just continue. Then immediately give the sandbox name.
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            status: {
              conditions: [
                {
                  type: "Synced",
                  status: "False",
                  reason: "WarmPoolNotFound",
                },
              ],
              sandbox: { name: "sandbox-ok" },
            },
          });
          return Promise.resolve(new AbortController());
        },
      );
      // Second watch: sandbox becomes ready
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            metadata: { name: "sandbox-ok", annotations: {} },
            status: { conditions: [{ type: "Ready", status: "True" }] },
          });
          return Promise.resolve(new AbortController());
        },
      );

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("warmpool-ok");
      expect(sandbox.sandboxName).toBe("sandbox-ok");
    });

    it.each([
      ["VolumeClaimTemplatesError", "bad PVC template"],
      [
        "InvalidConfiguration",
        "Service 'warmpool-bad' is invalid: must be no more than 63 characters",
      ],
      ["PodFailed", "Pod failed"],
      ["PodSucceeded", "Pod completed successfully"],
    ])("GET path: throws SandboxClaimFailedError on terminal reason %s", async (reason, message) => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        status: {
          conditions: [
            {
              type: "Ready",
              status: "False",
              reason,
              message,
            },
          ],
        },
      });

      const client = new SandboxClient();
      await expect(client.createSandbox("warmpool-bad")).rejects.toBeInstanceOf(
        SandboxClaimFailedError,
      );
      expect(mockWatchFn).not.toHaveBeenCalled();
    });

    it("watch path: throws SandboxClaimFailedError on a terminal Ready=False reason", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockGetNamespacedCustomObject.mockResolvedValueOnce({ status: {} });

      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            status: {
              conditions: [
                {
                  type: "Ready",
                  status: "False",
                  reason: "ClaimExpired",
                  message: "claim TTL elapsed",
                },
              ],
            },
          });
          return Promise.resolve(new AbortController());
        },
      );

      const client = new SandboxClient();
      await expect(
        client.createSandbox("warmpool-expired"),
      ).rejects.toBeInstanceOf(SandboxClaimFailedError);
    });

    it("does NOT throw for a transient Ready=False reason the controller retries", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockGetNamespacedCustomObject.mockResolvedValueOnce({ status: {} });

      // First claim watch: transient reason, then the sandbox name.
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            status: {
              conditions: [
                { type: "Ready", status: "False", reason: "SandboxNotReady" },
              ],
              sandbox: { name: "sandbox-transient" },
            },
          });
          return Promise.resolve(new AbortController());
        },
      );
      // Sandbox watch: becomes ready.
      mockWatchFn.mockImplementationOnce(
        (
          _path: string,
          _query: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          callback("MODIFIED", {
            metadata: { name: "sandbox-transient", annotations: {} },
            status: { conditions: [{ type: "Ready", status: "True" }] },
          });
          return Promise.resolve(new AbortController());
        },
      );

      const client = new SandboxClient();
      const sandbox = await client.createSandbox("warmpool-ok");
      expect(sandbox.sandboxName).toBe("sandbox-transient");
    });
  });

  // ===== getSandbox() closes active handle before evicting from registry =====

  describe("getSandbox() closes active handle on eviction (resource leak fix)", () => {
    it("calls closeLocal() on active handle when claim GET returns 404", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-leak-404");

      const client = new SandboxClient();
      const sandbox1 = await client.createSandbox("tpl");
      expect(sandbox1.isActive).toBe(true);

      // Claim GET returns 404 on cache-hit validation
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );

      await expect(client.getSandbox(sandbox1.claimName)).rejects.toThrow(
        SandboxNotFoundError,
      );

      // Active handle must be closed to release kubectl process / tracing span
      expect(sandbox1.isActive).toBe(false);
    });

    it("keeps active handle when claim GET returns non-404 error", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-leak-500");

      const client = new SandboxClient();
      const sandbox1 = await client.createSandbox("tpl");
      expect(sandbox1.isActive).toBe(true);

      // Claim GET returns 500 on cache-hit validation
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Internal Server Error"), { code: 500 }),
      );

      await expect(client.getSandbox(sandbox1.claimName)).rejects.toThrow(
        SandboxError,
      );

      // The API server failed, not the sandbox: closing the handle here would
      // strand a caller that is still using it.
      expect(sandbox1.isActive).toBe(true);
      expect(client.listActiveSandboxes()).toEqual([
        { namespace: "default", claimName: sandbox1.claimName },
      ]);
    });

    it("calls closeLocal() on active handle when underlying Sandbox CR returns 404", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-leak-cr-404");

      const client = new SandboxClient();
      const sandbox1 = await client.createSandbox("tpl");
      expect(sandbox1.isActive).toBe(true);

      // 1st GET: claim verify succeeds with matching sandbox name
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: sandbox1.claimName },
        status: { sandbox: { name: sandbox1.sandboxName } },
      });
      // 2nd GET: Sandbox CR returns 404
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );

      await expect(client.getSandbox(sandbox1.claimName)).rejects.toThrow(
        SandboxNotFoundError,
      );

      expect(sandbox1.isActive).toBe(false);
    });

    it("calls closeLocal() on active handle when sandboxRef name has changed", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      mockSandboxReadyFlow("sandbox-original-handle");

      const client = new SandboxClient();
      const sandbox1 = await client.createSandbox("tpl");
      expect(sandbox1.isActive).toBe(true);

      // Cache-hit validation returns a *different* sandbox name (sandboxRef changed)
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        metadata: { name: sandbox1.claimName },
        status: { sandbox: { name: "sandbox-new-name" } },
      });

      // Set up re-attach flow for the new sandbox
      mockSandboxReadyFlow("sandbox-new-name");

      const sandbox2 = await client.getSandbox(sandbox1.claimName);

      // Old handle must be closed; new handle must be active
      expect(sandbox1.isActive).toBe(false);
      expect(sandbox2.isActive).toBe(true);
      expect(sandbox2.sandboxName).toBe("sandbox-new-name");
    });
  });

  // ===== getSandboxClaimWarmpoolName =====

  describe("getSandboxClaimWarmpoolName()", () => {
    it("returns warmpool name from claim spec", async () => {
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        spec: { warmPoolRef: { name: "my-warmpool" } },
      });

      const client = new SandboxClient();
      const name = await client.getSandboxClaimWarmpoolName("my-claim");
      expect(name).toBe("my-warmpool");

      const callArgs = mockGetNamespacedCustomObject.mock.calls[0][0];
      expect(callArgs.group).toBe(CLAIM_API_GROUP);
      expect(callArgs.version).toBe(CLAIM_API_VERSION);
      expect(callArgs.plural).toBe(CLAIM_PLURAL_NAME);
      expect(callArgs.name).toBe("my-claim");
    });

    it("returns undefined for a claim without a warmPoolRef", async () => {
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        spec: { sandboxTemplateRef: { name: "my-template" } },
      });

      const client = new SandboxClient();
      const name = await client.getSandboxClaimWarmpoolName("cold-claim");
      expect(name).toBeUndefined();
    });

    it("uses provided namespace", async () => {
      mockGetNamespacedCustomObject.mockResolvedValueOnce({
        spec: { warmPoolRef: { name: "pool-in-ns" } },
      });

      const client = new SandboxClient();
      await client.getSandboxClaimWarmpoolName("my-claim", "custom-ns");

      const callArgs = mockGetNamespacedCustomObject.mock.calls[0][0];
      expect(callArgs.namespace).toBe("custom-ns");
    });

    it("throws SandboxNotFoundError when claim returns 404", async () => {
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Not Found"), { code: 404 }),
      );

      const client = new SandboxClient();
      await expect(
        client.getSandboxClaimWarmpoolName("missing-claim"),
      ).rejects.toBeInstanceOf(SandboxNotFoundError);
    });

    it("throws SandboxError on non-404 Kubernetes error", async () => {
      mockGetNamespacedCustomObject.mockRejectedValueOnce(
        Object.assign(new Error("Service Unavailable"), { code: 503 }),
      );

      const client = new SandboxClient();
      const err = await client
        .getSandboxClaimWarmpoolName("my-claim")
        .catch((e: unknown) => e);
      expect(err).toBeInstanceOf(SandboxError);
      expect(err).not.toBeInstanceOf(SandboxNotFoundError);
    });
  });

  // ===== resolveSandboxName budget exhaustion =====

  describe("waitForSandboxReady() budget exhaustion", () => {
    it("throws SandboxTimeoutError when resolveSandboxName consumes entire budget", async () => {
      mockCreateNamespacedCustomObject.mockResolvedValueOnce({});
      // Initial GET: claim not yet resolved
      mockGetNamespacedCustomObject.mockResolvedValueOnce({ status: {} });
      // Watch: delays longer than the entire sandboxReadyTimeout before resolving
      mockWatchFn.mockImplementationOnce(
        (
          _p: string,
          _q: unknown,
          callback: (type: string, obj: Record<string, unknown>) => void,
        ) => {
          setTimeout(
            () =>
              callback("MODIFIED", {
                status: { sandbox: { name: "sb-late" } },
              }),
            200, // longer than sandboxReadyTimeout of 50 ms
          );
          return Promise.resolve(new AbortController());
        },
      );

      const { SandboxTimeoutError } = await import("../exceptions.js");
      const client = new SandboxClient({
        sandboxReadyTimeout: 0.05, // 50 ms
      });

      await expect(client.createSandbox("tpl")).rejects.toBeInstanceOf(
        SandboxTimeoutError,
      );
    }, 3_000);
  });
});
