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

import type { Mock } from "vitest";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Span, Tracer } from "../trace-manager.js";
import { NoOpSpan, TracerManager, withSpan } from "../trace-manager.js";
import type { Logger } from "../types.js";

// ---------- helpers ----------

function makeMockLogger(): Logger & {
  debug: Mock;
  info: Mock;
  warn: Mock;
  error: Mock;
} {
  return {
    debug: vi.fn(),
    info: vi.fn(),
    warn: vi.fn(),
    error: vi.fn(),
  };
}

interface FakeSpan extends Span {
  end: Mock;
  setAttribute: Mock;
  recordException: Mock;
  setStatus: Mock;
}

function makeFakeTracer(): {
  tracer: Tracer;
  startActiveSpan: Mock;
  startSpan: Mock;
  spans: Array<{ name: string; span: FakeSpan }>;
} {
  const spans: Array<{ name: string; span: FakeSpan }> = [];
  const startSpan = vi.fn((name: string) => {
    const span: FakeSpan = {
      isRecording: () => true,
      setAttribute: vi.fn(),
      recordException: vi.fn(),
      setStatus: vi.fn(),
      end: vi.fn(),
    };
    spans.push({ name, span });
    return span;
  });
  const startActiveSpan = vi.fn((name: string, fn: (span: Span) => unknown) => {
    const span: FakeSpan = {
      isRecording: () => true,
      setAttribute: vi.fn(),
      recordException: vi.fn(),
      setStatus: vi.fn(),
      end: vi.fn(),
    };
    spans.push({ name, span });
    return fn(span);
  });
  const tracer = { startSpan, startActiveSpan } as unknown as Tracer;
  return { tracer, startSpan, startActiveSpan, spans };
}

// ---------- tests ----------

describe("withSpan", () => {
  // ===== real tracer path =====

  describe("with a fake tracer", () => {
    it("calls tracer.startActiveSpan with the composed span name", async () => {
      const { tracer, startActiveSpan } = makeFakeTracer();

      await withSpan(tracer, "my-service", "do-work", (span) => {
        span.setAttribute("key", "value");
      });

      expect(startActiveSpan).toHaveBeenCalledWith(
        "my-service.do-work",
        expect.any(Function),
      );
    });

    it("calls span.end() after the callback completes", async () => {
      const { tracer, spans } = makeFakeTracer();

      await withSpan(tracer, "svc", "op", () => "done");

      expect(spans[0].span.end).toHaveBeenCalled();
    });

    it("calls span.end() even when the callback throws", async () => {
      const { tracer, spans } = makeFakeTracer();

      await withSpan(tracer, "svc", "op", () => {
        throw new Error("intentional");
      }).catch(() => {});

      expect(spans[0].span.end).toHaveBeenCalled();
    });

    it("records exception on span when callback throws", async () => {
      const { tracer, spans } = makeFakeTracer();
      const err = new Error("boom");

      await withSpan(tracer, "svc", "op", () => {
        throw err;
      }).catch(() => {});

      expect(spans[0].span.recordException).toHaveBeenCalledWith(err);
    });

    it("sets error status on span when callback throws", async () => {
      const { tracer, spans } = makeFakeTracer();

      await withSpan(tracer, "svc", "op", () => {
        throw new Error("boom");
      }).catch(() => {});

      expect(spans[0].span.setStatus).toHaveBeenCalledWith(
        expect.objectContaining({ message: "boom" }),
      );
    });

    it("rethrows the original error after recording", async () => {
      const { tracer } = makeFakeTracer();

      await expect(
        withSpan(tracer, "svc", "op", () => {
          throw new Error("boom");
        }),
      ).rejects.toThrow("boom");
    });

    it("records non-Error thrown values using String()", async () => {
      const { tracer, spans } = makeFakeTracer();

      await withSpan(tracer, "svc", "op", () => {
        throw "oops";
      }).catch(() => {});

      expect(spans[0].span.setStatus).toHaveBeenCalledWith(
        expect.objectContaining({ message: "oops" }),
      );
    });

    it("returns the value from the callback", async () => {
      const { tracer } = makeFakeTracer();

      const result = await withSpan(tracer, "svc", "op", () => 42);

      expect(result).toBe(42);
    });
  });

  // ===== no-op tracer path (Go: TestTracingNoopWithoutProvider equivalent) =====

  describe("with null tracer (no-op path)", () => {
    it("calls the callback with a NoOpSpan that is not recording", async () => {
      let capturedSpan: Span | null = null;

      await withSpan(null, "svc", "op", (span) => {
        capturedSpan = span;
      });

      expect(capturedSpan).toBeInstanceOf(NoOpSpan);
      // biome-ignore lint/style/noNonNullAssertion: capturedSpan is set by the withSpan callback above
      expect(capturedSpan!.isRecording()).toBe(false);
    });

    it("returns the callback value without throwing", async () => {
      const result = await withSpan(null, "svc", "op", () => "result");

      expect(result).toBe("result");
    });
  });
});

// ===== TracerManager in no-op mode (Go: TestTracingNoopWithoutProvider equivalent) =====
//
// otelApi is null at module-load time (initializeTracer() has not been called),
// so TracerManager always constructs with NoOpTracer in these tests.

describe("TracerManager (no-op mode — otelApi === null)", () => {
  it("constructs without throwing", () => {
    expect(() => new TracerManager("test-service")).not.toThrow();
  });

  it("startLifecycleSpan / endLifecycleSpan / withSpan complete without throwing", async () => {
    const mgr = new TracerManager("test-service");

    mgr.startLifecycleSpan();

    await withSpan(mgr.tracer, "test-service", "read", (span) => {
      span.setAttribute("sandbox.file.path", "test.txt");
    });

    mgr.endLifecycleSpan();
  });

  it("getTraceContextJson returns empty string when otelApi is null", () => {
    const mgr = new TracerManager("test-service");
    mgr.startLifecycleSpan();

    expect(mgr.getTraceContextJson()).toBe("");
  });

  it("endLifecycleSpan clears parentContext", () => {
    const mgr = new TracerManager("test-service");
    mgr.startLifecycleSpan();
    mgr.endLifecycleSpan();

    // After end, parentContext is null → getTraceContextJson returns ""
    expect(mgr.getTraceContextJson()).toBe("");
  });
});

// ===== initializeTracer — parallel call safety =====
//
// Verifies that concurrent loadOtel() calls share a single in-flight Promise,
// so the second caller never receives null while the first import is pending.

describe("initializeTracer — parallel call safety", () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.resetModules();
  });

  it("concurrent calls share the in-flight loadOtel promise and do not race on otelApi", async () => {
    const mockLogger = makeMockLogger();

    vi.doMock("@opentelemetry/api", () => ({
      SpanStatusCode: { ERROR: 2 },
      trace: {
        getTracer: vi.fn(),
        setSpan: vi.fn((ctx: unknown, _s: unknown) => ctx),
        getSpan: vi.fn(),
      },
      context: {
        active: vi.fn(() => ({})),
        with: vi.fn((_: unknown, fn: () => unknown) => fn()),
        bind: vi.fn(),
      },
    }));

    // Fresh import after doMock so module-level state (otelLoadPromise) is clean.
    const { initializeTracer } = await import("../trace-manager.js");

    // Fire in parallel. With the race bug, the second call sees otelLoaded=true
    // with otelApi still null and emits logger.error("OpenTelemetry not installed").
    await Promise.all([
      initializeTracer("my-service", mockLogger),
      initializeTracer("my-service", mockLogger),
    ]);

    expect(mockLogger.error).not.toHaveBeenCalledWith(
      expect.stringContaining("OpenTelemetry not installed"),
    );
  });

  it("provider.register() is called exactly once when initializeTracer runs in parallel with full SDK mocked", async () => {
    const registerMock = vi.fn();
    const constructorOpts: Array<{ spanProcessors?: unknown[] }> = [];

    vi.doMock("@opentelemetry/api", () => ({
      SpanStatusCode: { ERROR: 2 },
      trace: {
        getTracer: vi.fn(),
        setSpan: vi.fn((ctx: unknown, _s: unknown) => ctx),
        getSpan: vi.fn(),
      },
      context: {
        active: vi.fn(() => ({})),
        with: vi.fn((_: unknown, fn: () => unknown) => fn()),
        bind: vi.fn(),
      },
    }));
    vi.doMock("@opentelemetry/sdk-trace-node", () => ({
      // SDK 2.0: no addSpanProcessor(); span processors arrive via the
      // constructor. Omitting the old method here means a regression to the
      // pre-2.0 call path surfaces as a TypeError instead of passing silently.
      NodeTracerProvider: class {
        constructor(opts: { spanProcessors?: unknown[] }) {
          constructorOpts.push(opts);
        }
        register = registerMock;
        async shutdown() {}
      },
    }));
    vi.doMock("@opentelemetry/resources", () => ({
      resourceFromAttributes: vi.fn(() => ({})),
    }));
    vi.doMock("@opentelemetry/sdk-trace-base", () => ({
      BatchSpanProcessor: class {},
    }));
    vi.doMock("@opentelemetry/exporter-trace-otlp-grpc", () => ({
      OTLPTraceExporter: class {},
    }));

    // Fresh import after doMock so module-level state (tracerInitPromise) is clean.
    const { initializeTracer } = await import("../trace-manager.js");

    await Promise.all([
      initializeTracer("my-service"),
      initializeTracer("my-service"),
    ]);

    // Without the tracerInitPromise cache, both concurrent calls would each
    // create a NodeTracerProvider and call register(), resulting in 2 invocations.
    expect(registerMock).toHaveBeenCalledTimes(1);

    // The BatchSpanProcessor must be wired through the constructor (SDK 2.0),
    // not a post-construction addSpanProcessor() call.
    expect(constructorOpts).toHaveLength(1);
    expect(constructorOpts[0].spanProcessors).toHaveLength(1);
  });
});

// ===== initializeTracer — beforeExit shutdown error handling =====
//
// Verifies that a provider.shutdown() rejection is caught and logged rather than
// propagating as an unhandled rejection from the beforeExit handler.

describe("initializeTracer — beforeExit shutdown error handling", () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.resetModules();
  });

  it("shutdown failure is caught and logged, not thrown as unhandled rejection", async () => {
    const mockLogger = makeMockLogger();

    // Use an object so TypeScript does not narrow the property type to null via
    // control-flow analysis (local let variables assigned inside callbacks are
    // narrowed to their initialiser type at subsequent reads).
    const captured: { beforeExit: (() => void) | null } = { beforeExit: null };
    vi.spyOn(process, "once").mockImplementation(
      (event: string | symbol, handler: (...args: unknown[]) => void) => {
        if (event === "beforeExit") {
          captured.beforeExit = handler as () => void;
        }
        return process;
      },
    );

    const shutdownMock = vi
      .fn()
      .mockRejectedValue(new Error("shutdown failed"));

    vi.doMock("@opentelemetry/api", () => ({
      SpanStatusCode: { ERROR: 2 },
      trace: {
        getTracer: vi.fn(),
        setSpan: vi.fn((ctx: unknown, _s: unknown) => ctx),
        getSpan: vi.fn(),
      },
      context: {
        active: vi.fn(() => ({})),
        with: vi.fn((_: unknown, fn: () => unknown) => fn()),
        bind: vi.fn(),
      },
    }));
    vi.doMock("@opentelemetry/sdk-trace-node", () => ({
      NodeTracerProvider: class {
        register() {}
        shutdown = shutdownMock;
      },
    }));
    vi.doMock("@opentelemetry/resources", () => ({
      resourceFromAttributes: vi.fn(() => ({})),
    }));
    vi.doMock("@opentelemetry/sdk-trace-base", () => ({
      BatchSpanProcessor: class {},
    }));
    vi.doMock("@opentelemetry/exporter-trace-otlp-grpc", () => ({
      OTLPTraceExporter: class {},
    }));

    const { initializeTracer } = await import("../trace-manager.js");
    await initializeTracer("my-service", mockLogger);

    expect(captured.beforeExit).not.toBeNull();

    // Trigger the handler manually and flush microtasks.
    captured.beforeExit?.();
    await new Promise<void>((resolve) => setTimeout(resolve, 0));

    expect(mockLogger.error).toHaveBeenCalledWith(
      expect.stringContaining("shutdown failed"),
    );
  });
});

describe("TracerManager with the real @opentelemetry/api", () => {
  const traceId = "4bf92f3577b34da6a3ce929d0e0e4736";
  const spanId = "00f067aa0ba902b7";

  async function load() {
    for (const mod of [
      "@opentelemetry/api",
      "@opentelemetry/sdk-trace-node",
      "@opentelemetry/resources",
      "@opentelemetry/sdk-trace-base",
      "@opentelemetry/exporter-trace-otlp-grpc",
    ]) {
      vi.doUnmock(mod);
    }
    const api = await import("@opentelemetry/api");
    const { initializeTracer, TracerManager } = await import(
      "../trace-manager.js"
    );
    await initializeTracer("my-service", makeMockLogger());
    return { api, TracerManager };
  }

  function useFixedSpanProvider(api: typeof import("@opentelemetry/api")) {
    const span = api.trace.wrapSpanContext({
      traceId,
      spanId,
      traceFlags: api.TraceFlags.SAMPLED,
      traceState: api.createTraceState("vendor=value"),
    });
    api.trace.setGlobalTracerProvider({
      getTracer: () =>
        ({
          startSpan: () => span,
        }) as unknown as import("@opentelemetry/api").Tracer,
    });
  }

  afterEach(async () => {
    const api = await import("@opentelemetry/api");
    api.trace.disable();
    api.propagation.disable();
    vi.resetModules();
  });

  it("writes only traceparent and tracestate from the lifecycle span", async () => {
    const { api, TracerManager } = await load();
    useFixedSpanProvider(api);
    api.propagation.setGlobalPropagator({
      inject: (_ctx, carrier, setter) => setter.set(carrier, "x-extra", "1"),
      extract: (ctx) => ctx,
      fields: () => ["x-extra"],
    });

    const mgr = new TracerManager("my-service");
    mgr.startLifecycleSpan();

    expect(JSON.parse(mgr.getTraceContextJson())).toEqual({
      traceparent: `00-${traceId}-${spanId}-01`,
      tracestate: "vendor=value",
    });
  });

  it("returns an empty string for an invalid span context", async () => {
    const { TracerManager } = await load();
    const mgr = new TracerManager("my-service");
    mgr.startLifecycleSpan();
    expect(mgr.getTraceContextJson()).toBe("");
  });
});
