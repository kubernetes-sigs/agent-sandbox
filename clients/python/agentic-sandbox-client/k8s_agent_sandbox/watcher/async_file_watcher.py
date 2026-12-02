# Copyright 2026 The Kubernetes Authors.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Asynchronous filesystem event streaming for sandboxd runtimes."""

from __future__ import annotations

from typing import Any, AsyncIterator

from k8s_agent_sandbox.async_connector import AsyncSandboxConnector
from k8s_agent_sandbox.models import FileEvent
from k8s_agent_sandbox.trace_manager import trace as _otel_trace
from k8s_agent_sandbox.watcher.file_watcher import _event_type_name


class AsyncFileWatcher:
    """Async stream of filesystem events from a sandboxd-managed directory.

    Uses the ``watcher.v1.FileWatcherService`` gRPC API through
    ``grpc.aio``. Mirrors :class:`FileWatcher` but yields events via an
    async iterator. Requires the ``grpc`` extra.
    """

    def __init__(
        self,
        connector: AsyncSandboxConnector,
        tracer: Any,
        trace_service_name: str,
    ) -> None:
        self.connector = connector
        self.tracer = tracer
        self.trace_service_name = trace_service_name

    async def watch(
        self,
        path: str = ".",
        recursive: bool = False,
    ) -> AsyncIterator[FileEvent]:
        """Subscribe to filesystem events for *path*.

        Yields :class:`~k8s_agent_sandbox.models.FileEvent` instances
        asynchronously. The iterator terminates when the underlying gRPC
        stream ends (server closes, client disconnects, or the watched
        directory is removed). Leaving the loop stops iteration, but cleanup
        may be deferred. If you keep a reference to the generator or need
        deterministic cleanup, use ``await gen.aclose()``.

        Args:
            path: Sandbox-relative directory path to watch. Defaults to
                the sandbox root (``"."``).
            recursive: If ``True``, also watch subdirectories. New
                subdirectories created during the watch are automatically
                added; removed ones are dropped.

        Yields:
            FileEvent instances for each observed change.

        Raises:
            RuntimeError: If the connected runtime is not sandboxd, or if
                the gRPC stream fails.
            ImportError: If grpcio is not installed.
        """
        # See FileWatcher.watch for rationale on manual span management
        # around a generator. Fall back to the (no-op) global tracer when
        # tracing is disabled so start_span is always safe to call.
        tracer = self.tracer if self.tracer is not None else _otel_trace.get_tracer(
            self.trace_service_name or "sandbox-client"
        )
        span = tracer.start_span("watch")
        try:
            if span.is_recording():
                span.set_attribute("sandbox.path", path)
                span.set_attribute("sandbox.recursive", recursive)

            if not self.connector.is_sandboxd():
                raise RuntimeError(
                    "AsyncFileWatcher requires the sandboxd runtime; "
                    "the legacy python-runtime does not implement FileWatcherService."
                )

            try:
                import grpc

                from k8s_agent_sandbox.watcher._watcher_stubs import (
                    watcher_pb2,
                    watcher_pb2_grpc,
                )
            except ImportError as e:
                raise ImportError(
                    "AsyncFileWatcher requires gRPC support; install the "
                    "'grpc' extra: pip install k8s-agent-sandbox[grpc]"
                ) from e

            # Ensure the pod tunnel is established.
            await self.connector.connect()
            channel = await self.connector.grpc_channel()
            stub = watcher_pb2_grpc.FileWatcherServiceStub(channel)
            request = watcher_pb2.WatchDirRequest(path=path, recursive=recursive)

            # For server-streaming RPCs, stub.WatchDir() returns the stream
            # immediately; gRPC errors surface during iteration, not at the
            # call site. Wrap both to be safe.
            stream = None
            try:
                stream = stub.WatchDir(request)
                async for proto_event in stream:
                    yield FileEvent(
                        type=_event_type_name(proto_event.type),
                        path=proto_event.path,
                        error=proto_event.error,
                    )
            except grpc.RpcError as e:
                # grpcio's type stubs declare code()/details() on grpc.Call
                # but not consistently on RpcError across versions; the
                # rendezvous objects raised by streaming calls implement
                # both. Read them defensively to stay stub-version
                # independent.
                code = getattr(e, "code", lambda: "UNKNOWN")()
                details = getattr(e, "details", lambda: str(e))()
                if code == grpc.StatusCode.UNAVAILABLE:
                    await self.connector.invalidate_sandboxd_transport(channel)
                raise RuntimeError(
                    f"sandboxd file watcher service failed ({code}): {details}"
                ) from e
            finally:
                if stream is not None:
                    stream.cancel()
        except Exception:
            if span.is_recording():
                try:
                    from opentelemetry.trace import StatusCode

                    span.set_status(StatusCode.ERROR)
                except ImportError:
                    pass
            raise
        finally:
            span.end()
