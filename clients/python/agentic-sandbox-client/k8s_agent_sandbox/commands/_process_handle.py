# Copyright 2026 The Kubernetes Authors.
#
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

"""Handles for the streaming sandboxd ProcessService.Start RPC.

Wraps a server-streaming call as an iterator of typed events
(``ProcessOutputEvent`` then a terminal ``ProcessExitEvent``) and exposes
``signal()``, ``write()``, ``close_stdin()`` and ``resize()`` for the other
ProcessService controls. The handle owns the ``process_id`` so callers never
handle the raw id, mirroring the Go SDK's ``ProcessHandle`` and the TypeScript
SDK's ``ProcessHandle``.
"""

import asyncio
import threading
import time
from contextlib import asynccontextmanager, contextmanager
from typing import Any, AsyncIterator, Iterator, cast

from k8s_agent_sandbox.exceptions import SandboxClosedError
from k8s_agent_sandbox.models import (
    ProcessEvent,
    ProcessExitEvent,
    ProcessOutputEvent,
    PtySize,
)

# sandboxd's Signal enum accepts only these three. Names match the Go SDK's
# ProcessSignal constants and the TypeScript SDK's ProcessSignal union; the
# int forms let callers pass Python's own signal.SIGINT and friends.
_SIGNAL_NAMES = {"SIGINT": 2, "SIGTERM": 15, "SIGKILL": 9}

_DEFAULT_SIGNAL_TIMEOUT_SECONDS = 5.0
_DEFAULT_WRITE_TIMEOUT_SECONDS = 60.0

# Matches the Go and TypeScript SDKs' cap on one WriteStdin request.
_STDIN_CHUNK_BYTES = 1 << 20


def _to_proto_signal(proto_module: Any, sig: int | str) -> int:
    """Map a signal name or number to the proto Signal enum.

    Accepts the cross-SDK spellings ("SIGINT") as well as an int or
    ``signal.Signals``, so Python callers can pass ``signal.SIGINT`` directly.
    """
    if isinstance(sig, str):
        if sig not in _SIGNAL_NAMES:
            raise ValueError(
                f"unsupported signal {sig!r}; sandboxd accepts "
                f"{', '.join(sorted(_SIGNAL_NAMES))}"
            )
        val = _SIGNAL_NAMES[sig]
    else:
        try:
            val = int(sig)
        except (TypeError, ValueError) as e:
            raise ValueError(
                f"signal must be a name, int or signal.Signals; got {sig!r}"
            ) from e
    if val == 2:
        return cast(int, proto_module.SIGNAL_SIGINT)
    if val == 9:
        return cast(int, proto_module.SIGNAL_SIGKILL)
    if val == 15:
        return cast(int, proto_module.SIGNAL_SIGTERM)
    raise ValueError(
        f"unsupported signal {sig!r}; sandboxd accepts SIGINT (2), SIGKILL (9), SIGTERM (15)"
    )


def _read_init(response: Any) -> int:
    """Validate the stream's first message and return its process id.

    sandboxd always sends Init first. Treating anything else as a protocol
    error here, rather than surfacing it as an event, is what lets
    ``process_id`` be set before ``start()`` returns.
    """
    if response.WhichOneof("event") != "init" or not response.init.process_id:
        raise RuntimeError(
            "sandboxd protocol error: expected an Init event with a nonzero "
            "process ID as the first message of ProcessService.Start"
        )
    return cast(int, response.init.process_id)


def _to_event(response: Any, exit_seen: bool) -> tuple[ProcessEvent, bool]:
    """Translate one StartResponse into a typed event.

    Rejects the protocol violations the Go SDK also rejects: anything after
    Exit (a duplicate Exit included), a second Init, and a frame with no
    recognized event. Returns the event and whether Exit has now been seen.

    Go additionally guards an Exit whose payload pointer is nil; that is not
    representable here, because an empty Exit submessage serializes
    identically to exit_code=0.
    """
    if exit_seen:
        raise RuntimeError("sandboxd protocol error: an event arrived after Exit")
    which = response.WhichOneof("event")
    if which == "stdout":
        return ProcessOutputEvent(type="stdout", data=response.stdout), False
    if which == "stderr":
        return ProcessOutputEvent(type="stderr", data=response.stderr), False
    if which == "exit":
        return ProcessExitEvent(exit_code=response.exit.exit_code), True
    if which == "init":
        # start() already consumed the one Init sandboxd sends.
        raise RuntimeError(
            "sandboxd protocol error: a second Init event arrived mid-stream")
    raise RuntimeError(
        "sandboxd protocol error: stream carried an unrecognized event")


_EMPTY_STREAM = (
    "sandboxd protocol error: ProcessService.Start closed without sending an "
    "Init event"
)


def _cancel_quietly(stream_call: Any) -> None:
    """Cancel a stream no handle owns yet.

    start() has not returned, so the caller has nothing to close(); without
    this the RPC stays open until garbage collection. A failure cancelling
    must not mask the error that got us here.
    """
    try:
        stream_call.cancel()
    except Exception:
        pass


def _rpc_error(operation: str, exc: Any, code: Any, process_id: int) -> Exception:
    """Translate a ProcessService gRPC error into the SDK's exception taxonomy."""
    import grpc

    if code == grpc.StatusCode.DEADLINE_EXCEEDED:
        return TimeoutError(f"sandboxd {operation} timed out: {exc.details()}")
    if code == grpc.StatusCode.NOT_FOUND:
        return LookupError(f"process {process_id} not found: {exc.details()}")
    if code == grpc.StatusCode.PERMISSION_DENIED:
        return PermissionError(
            f"not permitted to call {operation} on process {process_id}: "
            f"{exc.details()}"
        )
    return RuntimeError(f"sandboxd {operation} failed ({code}): {exc.details()}")


def _stdin_requests(proto_module: Any, process_id: int,
                    data: str | bytes) -> Iterator[Any]:
    """Split ``data`` into WriteStdin requests of at most 1 MiB each."""
    payload = data.encode("utf-8") if isinstance(data, str) else bytes(data)
    for start in range(0, len(payload), _STDIN_CHUNK_BYTES):
        yield proto_module.WriteStdinRequest(
            process_id=process_id,
            input=payload[start:start + _STDIN_CHUNK_BYTES],
        )


def _eof_request(proto_module: Any, process_id: int) -> Any:
    request = proto_module.WriteStdinRequest(process_id=process_id)
    request.eof.SetInParent()
    return request


def _resize_request(proto_module: Any, process_id: int, size: PtySize) -> Any:
    return proto_module.ResizeTTYRequest(
        process_id=process_id, cols=size.cols, rows=size.rows)


def _check_open(closed: bool) -> None:
    if closed:
        raise SandboxClosedError("process handle is closed")


def _check_eof_allowed(pty: bool) -> None:
    if pty:
        raise ValueError(
            'close_stdin() is not supported for a PTY process; '
            'write("\\x04") instead')


def _remaining(deadline: float, now: float, operation: str) -> float:
    """Return the seconds left before ``deadline``, or raise TimeoutError."""
    left = deadline - now
    if left <= 0:
        raise TimeoutError(f"sandboxd {operation} timed out: deadline exceeded")
    return left


@contextmanager
def _locked(lock: threading.Lock, deadline: float,
            operation: str) -> Iterator[None]:
    """Hold ``lock``, waiting no longer than ``deadline``."""
    left = _remaining(deadline, time.monotonic(), operation)
    if not lock.acquire(timeout=left):
        raise TimeoutError(f"sandboxd {operation} timed out: deadline exceeded")
    try:
        yield
    finally:
        lock.release()


@asynccontextmanager
async def _alocked(lock: asyncio.Lock, deadline: float,
                   operation: str) -> AsyncIterator[None]:
    """Async mirror of :func:`_locked`."""
    left = _remaining(deadline, asyncio.get_running_loop().time(), operation)
    try:
        await asyncio.wait_for(lock.acquire(), left)
    except asyncio.TimeoutError as e:
        raise TimeoutError(
            f"sandboxd {operation} timed out: deadline exceeded") from e
    try:
        yield
    finally:
        lock.release()


class ProcessHandle:
    """Handle to an in-flight ProcessService.Start streaming call.

    Instances are produced by :meth:`CommandExecutor.start`. Iterate
    :meth:`events` to consume output; :attr:`process_id` is populated before
    the handle is returned, so :meth:`signal` works immediately without first
    consuming an event.

    Use as a context manager to guarantee the underlying stream is cancelled
    if the caller abandons iteration early.
    """

    def __init__(self, stub: Any, proto_module: Any, stream_call: Any,
                 process_id: int, iterator: Any = None,
                 pty: bool = False) -> None:
        self._stub = stub
        self._proto = proto_module
        self._stream = stream_call
        # One iterator for the life of the handle: events() must resume after
        # the Init message from_stream already consumed, not restart the
        # stream.
        self._iter = iter(stream_call) if iterator is None else iterator
        self.process_id = process_id
        self._pty = pty
        self._finished = False
        self._exit: ProcessExitEvent | None = None
        self._closed = False
        self._stdin_lock = threading.Lock()

    @classmethod
    def from_stream(cls, stub: Any, proto_module: Any, stream_call: Any,
                    pty: bool = False) -> "ProcessHandle":
        """Consume the stream's Init event and build the handle around it.

        gRPC errors propagate unwrapped: Start resolves them at the call site,
        where the connector is available to invalidate a dead transport.
        """
        iterator = iter(stream_call)
        try:
            first = next(iterator, None)
            if first is None:
                raise RuntimeError(_EMPTY_STREAM)
            process_id = _read_init(first)
        except BaseException:
            _cancel_quietly(stream_call)
            raise
        return cls(stub, proto_module, stream_call, process_id, iterator, pty)

    def __enter__(self) -> "ProcessHandle":
        return self

    def __exit__(self, exc_type: Any, exc_val: Any, exc_tb: Any) -> None:
        self.close()

    def events(self) -> Iterator[ProcessEvent]:
        """Yield typed events until the process exits or the stream is cancelled."""
        import grpc

        try:
            for response in self._iter:
                event, self._finished = _to_event(response, self._finished)
                if isinstance(event, ProcessExitEvent):
                    self._exit = event
                yield event
        except grpc.RpcError as e:
            rpc_error = cast("grpc.Call", e)
            raise RuntimeError(
                "sandboxd process stream failed "
                f"({rpc_error.code()}): {rpc_error.details()}"
            ) from e
        if not self._finished:
            raise RuntimeError(
                "sandboxd protocol error: the process stream ended without an "
                "Exit event")

    def signal(self, sig: int | str,
               timeout: float = _DEFAULT_SIGNAL_TIMEOUT_SECONDS) -> None:
        """Deliver ``sig`` (SIGINT/SIGTERM/SIGKILL) to the running process.

        ``timeout`` sets how many seconds to wait for the RPC response.
        It defaults to five. A timeout raises ``TimeoutError`` with the
        gRPC error as its cause. Timeout leaves Start open; the signal may
        already have been delivered.
        """
        import grpc

        _check_open(self._closed)
        request = self._proto.SendSignalRequest(
            process_id=self.process_id, signal=_to_proto_signal(self._proto, sig)
        )
        try:
            self._stub.SendSignal(request, timeout=timeout)
        except grpc.RpcError as e:
            rpc_error = cast("grpc.Call", e)
            raise _rpc_error(
                "SendSignal", rpc_error, rpc_error.code(), self.process_id) from e

    def write(self, data: str | bytes,
              timeout: float = _DEFAULT_WRITE_TIMEOUT_SECONDS) -> None:
        """Send ``data`` to the process's standard input.

        A ``str`` is encoded as UTF-8. Data goes out in chunks of at most
        1 MiB that share one ``timeout`` budget, and calls on one handle run
        one at a time. A failed write is not retried, so part of ``data`` may
        already have reached the process.
        """
        import grpc

        _check_open(self._closed)
        deadline = time.monotonic() + timeout
        with _locked(self._stdin_lock, deadline, "WriteStdin"):
            _check_open(self._closed)
            for request in _stdin_requests(self._proto, self.process_id, data):
                left = _remaining(deadline, time.monotonic(), "WriteStdin")
                try:
                    self._stub.WriteStdin(request, timeout=left)
                except grpc.RpcError as e:
                    rpc_error = cast("grpc.Call", e)
                    raise _rpc_error("WriteStdin", rpc_error,
                                     rpc_error.code(), self.process_id) from e

    def close_stdin(self,
                    timeout: float = _DEFAULT_SIGNAL_TIMEOUT_SECONDS) -> None:
        """Send EOF on the process's standard input.

        Raises ``ValueError`` for a PTY process. Write ``"\\x04"`` (Ctrl-D)
        to end input there instead.
        """
        import grpc

        _check_open(self._closed)
        _check_eof_allowed(self._pty)
        deadline = time.monotonic() + timeout
        with _locked(self._stdin_lock, deadline, "WriteStdin"):
            _check_open(self._closed)
            left = _remaining(deadline, time.monotonic(), "WriteStdin")
            try:
                self._stub.WriteStdin(
                    _eof_request(self._proto, self.process_id), timeout=left)
            except grpc.RpcError as e:
                rpc_error = cast("grpc.Call", e)
                raise _rpc_error("WriteStdin", rpc_error,
                                 rpc_error.code(), self.process_id) from e

    def resize(self, size: PtySize,
               timeout: float = _DEFAULT_SIGNAL_TIMEOUT_SECONDS) -> None:
        """Resize the process's pseudo-terminal. sandboxd rejects a non-PTY process."""
        import grpc

        _check_open(self._closed)
        try:
            self._stub.ResizeTTY(
                _resize_request(self._proto, self.process_id, size),
                timeout=timeout)
        except grpc.RpcError as e:
            rpc_error = cast("grpc.Call", e)
            raise _rpc_error("ResizeTTY", rpc_error,
                             rpc_error.code(), self.process_id) from e

    def wait(self) -> ProcessExitEvent:
        """Discard the remaining output and return the exit event."""
        _check_open(self._closed)
        if self._exit is None:
            for _ in self.events():
                pass
        assert self._exit is not None
        return self._exit

    def close(self) -> None:
        """Cancel the underlying stream if it is still open."""
        self._closed = True
        if self._finished:
            return
        try:
            self._stream.cancel()
        except Exception:
            pass


class AsyncProcessHandle:
    """Async mirror of :class:`ProcessHandle` for ``grpc.aio`` streaming calls."""

    def __init__(self, stub: Any, proto_module: Any, stream_call: Any,
                 process_id: int, pty: bool = False) -> None:
        self._stub = stub
        self._proto = proto_module
        self._stream = stream_call
        self.process_id = process_id
        self._pty = pty
        self._finished = False
        self._exit: ProcessExitEvent | None = None
        self._closed = False
        self._stdin_lock = asyncio.Lock()

    @classmethod
    async def from_stream(
        cls, stub: Any, proto_module: Any, stream_call: Any,
        pty: bool = False
    ) -> "AsyncProcessHandle":
        """Consume the stream's Init event and build the handle around it.

        gRPC errors propagate unwrapped: Start resolves them at the call site,
        where the connector is available to invalidate a dead transport.
        """
        import grpc

        try:
            first = await stream_call.read()
            if first is grpc.aio.EOF:
                raise RuntimeError(_EMPTY_STREAM)
            process_id = _read_init(first)
        except BaseException:
            _cancel_quietly(stream_call)
            raise
        return cls(stub, proto_module, stream_call, process_id, pty)

    async def __aenter__(self) -> "AsyncProcessHandle":
        return self

    async def __aexit__(self, exc_type: Any, exc_val: Any,
                        exc_tb: Any) -> None:
        await self.close()

    async def events(self) -> AsyncIterator[ProcessEvent]:
        """Yield typed events until the process exits or the stream is cancelled."""
        import grpc

        # read() rather than `async for`: from_stream already consumed Init
        # with read(), and grpc.aio raises UsageError when the iterator and
        # read/write APIs are mixed on one RPC.
        try:
            while True:
                response = await self._stream.read()
                if response is grpc.aio.EOF:
                    break
                event, self._finished = _to_event(response, self._finished)
                if isinstance(event, ProcessExitEvent):
                    self._exit = event
                yield event
        except grpc.aio.AioRpcError as e:
            raise RuntimeError(
                f"sandboxd process stream failed ({e.code()}): {e.details()}"
            ) from e
        if not self._finished:
            raise RuntimeError(
                "sandboxd protocol error: the process stream ended without an "
                "Exit event")

    async def signal(self, sig: int | str,
                     timeout: float = _DEFAULT_SIGNAL_TIMEOUT_SECONDS) -> None:
        """Deliver ``sig`` (SIGINT/SIGTERM/SIGKILL) to the running process.

        ``timeout`` sets how many seconds to wait for the RPC response.
        It defaults to five. A timeout raises ``TimeoutError`` with the
        gRPC error as its cause. Timeout leaves Start open; the signal may
        already have been delivered.
        """
        import grpc

        _check_open(self._closed)
        request = self._proto.SendSignalRequest(
            process_id=self.process_id, signal=_to_proto_signal(self._proto, sig)
        )
        try:
            await self._stub.SendSignal(request, timeout=timeout)
        except grpc.aio.AioRpcError as e:
            raise _rpc_error("SendSignal", e, e.code(), self.process_id) from e

    async def write(self, data: str | bytes,
                    timeout: float = _DEFAULT_WRITE_TIMEOUT_SECONDS) -> None:
        """Async mirror of :meth:`ProcessHandle.write`."""
        import grpc

        _check_open(self._closed)
        loop = asyncio.get_running_loop()
        deadline = loop.time() + timeout
        async with _alocked(self._stdin_lock, deadline, "WriteStdin"):
            _check_open(self._closed)
            for request in _stdin_requests(self._proto, self.process_id, data):
                left = _remaining(deadline, loop.time(), "WriteStdin")
                try:
                    await self._stub.WriteStdin(request, timeout=left)
                except grpc.aio.AioRpcError as e:
                    raise _rpc_error(
                        "WriteStdin", e, e.code(), self.process_id) from e

    async def close_stdin(
            self, timeout: float = _DEFAULT_SIGNAL_TIMEOUT_SECONDS) -> None:
        """Async mirror of :meth:`ProcessHandle.close_stdin`."""
        import grpc

        _check_open(self._closed)
        _check_eof_allowed(self._pty)
        loop = asyncio.get_running_loop()
        deadline = loop.time() + timeout
        async with _alocked(self._stdin_lock, deadline, "WriteStdin"):
            _check_open(self._closed)
            left = _remaining(deadline, loop.time(), "WriteStdin")
            try:
                await self._stub.WriteStdin(
                    _eof_request(self._proto, self.process_id), timeout=left)
            except grpc.aio.AioRpcError as e:
                raise _rpc_error(
                    "WriteStdin", e, e.code(), self.process_id) from e

    async def resize(
            self, size: PtySize,
            timeout: float = _DEFAULT_SIGNAL_TIMEOUT_SECONDS) -> None:
        """Async mirror of :meth:`ProcessHandle.resize`."""
        import grpc

        _check_open(self._closed)
        try:
            await self._stub.ResizeTTY(
                _resize_request(self._proto, self.process_id, size),
                timeout=timeout)
        except grpc.aio.AioRpcError as e:
            raise _rpc_error("ResizeTTY", e, e.code(), self.process_id) from e

    async def wait(self) -> ProcessExitEvent:
        """Discard the remaining output and return the exit event."""
        _check_open(self._closed)
        if self._exit is None:
            async for _ in self.events():
                pass
        assert self._exit is not None
        return self._exit

    async def close(self) -> None:
        """Cancel the underlying stream if it is still open."""
        self._closed = True
        if self._finished:
            return
        try:
            self._stream.cancel()
        except Exception:
            pass
