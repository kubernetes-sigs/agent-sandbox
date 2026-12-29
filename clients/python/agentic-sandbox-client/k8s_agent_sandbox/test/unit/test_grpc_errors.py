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

"""Unit tests for the sandboxd gRPC status -> exception mapping."""

import asyncio
import pickle
import unittest
from unittest.mock import AsyncMock, MagicMock

from k8s_agent_sandbox._grpc_errors import classify_rpc_error
from k8s_agent_sandbox.exceptions import (
    SandboxClosedError,
    SandboxConnectionError,
    SandboxdPermissionError,
    SandboxdProcessNotFoundError,
    SandboxdRpcError,
    SandboxTimeoutError,
)


def _require_grpc():
    """Report whether the optional grpc extra is installed."""
    try:
        import grpc  # noqa: F401
    except ImportError:
        return None
    return grpc


class TestClassifyRpcError(unittest.TestCase):
    """The shared gRPC status -> exception mapping.

    Asserted against the real grpc.StatusCode enum rather than a
    SimpleNamespace fake, so a reclassification regression cannot pass by
    agreeing with a stand-in.
    """

    def setUp(self):
        if _require_grpc() is None:
            self.skipTest(
                "grpc extra not installed; sandboxd gRPC path is opt-in")

    @staticmethod
    def _rpc_error(code, details="boom"):
        import grpc

        err = grpc.RpcError()
        err.code = lambda: code
        err.details = lambda: details
        return err

    def test_status_codes_map_to_their_classes(self):
        import grpc

        cases = (
            (grpc.StatusCode.DEADLINE_EXCEEDED, SandboxTimeoutError, None),
            (grpc.StatusCode.UNAVAILABLE, SandboxConnectionError, "unavailable"),
            (grpc.StatusCode.CANCELLED, SandboxConnectionError, "socket"),
            (grpc.StatusCode.PERMISSION_DENIED, SandboxdPermissionError,
             "permission_denied"),
            (grpc.StatusCode.NOT_FOUND, SandboxdRpcError, "not_found"),
            (grpc.StatusCode.RESOURCE_EXHAUSTED, SandboxdRpcError,
             "resource_exhausted"),
            (grpc.StatusCode.INVALID_ARGUMENT, SandboxdRpcError,
             "invalid_argument"),
            (grpc.StatusCode.UNAUTHENTICATED, SandboxdRpcError,
             "unauthenticated"),
            (grpc.StatusCode.FAILED_PRECONDITION, SandboxdRpcError,
             "failed_precondition"),
            (grpc.StatusCode.INTERNAL, SandboxdRpcError, "internal"),
            (grpc.StatusCode.UNIMPLEMENTED, SandboxdRpcError, "unimplemented"),
            # ABORTED stays in the generic bucket: unlike Connect-ES, grpcio
            # reports transport resets as UNAVAILABLE, so it carries no
            # transport meaning here.
            (grpc.StatusCode.ABORTED, SandboxdRpcError, "aborted"),
        )
        for code, expected, discriminant in cases:
            with self.subTest(code=code):
                err = classify_rpc_error(
                    self._rpc_error(code), operation="Execute")
                self.assertIsInstance(err, expected)
                if expected is SandboxConnectionError:
                    self.assertEqual(err.kind, discriminant)
                elif discriminant is not None:
                    self.assertEqual(err.code, discriminant)

    def test_not_found_names_the_process_only_when_one_is_given(self):
        import grpc

        err = classify_rpc_error(
            self._rpc_error(grpc.StatusCode.NOT_FOUND),
            operation="SendSignal",
            process_id=77,
        )
        self.assertIsInstance(err, SandboxdProcessNotFoundError)
        self.assertIn("process 77 not found", str(err))

        generic = classify_rpc_error(
            self._rpc_error(grpc.StatusCode.NOT_FOUND), operation="Execute")
        self.assertIsInstance(generic, SandboxdRpcError)
        self.assertNotIsInstance(generic, SandboxdProcessNotFoundError)

    def test_unrecognized_status_reports_unknown(self):
        err = classify_rpc_error(self._rpc_error(None), operation="Execute")
        self.assertIsInstance(err, SandboxdRpcError)
        self.assertEqual(err.code, "unknown")

    def test_server_text_reaches_detail_and_not_the_message(self):
        """The message is fixed; the server's text is opt-in via detail.

        A message travels into logs, tracebacks and span status, so the
        unbounded, server-controlled string stays off it.
        """
        import grpc

        err = classify_rpc_error(
            self._rpc_error(grpc.StatusCode.INTERNAL, "x" * 5000),
            operation="Execute",
        )
        self.assertIsNotNone(err.detail)
        self.assertTrue(err.detail.endswith("... [truncated]"))
        self.assertLess(len(err.detail), 5000)
        self.assertNotIn("xxx", str(err))
        self.assertEqual(
            str(err), f"sandboxd Execute failed ({grpc.StatusCode.INTERNAL})")

    def test_empty_details_leave_detail_unset(self):
        import grpc

        err = classify_rpc_error(
            self._rpc_error(grpc.StatusCode.INTERNAL, ""), operation="Execute")
        self.assertIsNone(err.detail)

    def test_a_non_grpc_error_is_handed_back_unchanged(self):
        """Only a gRPC failure gets a gRPC classification.

        Wrapping anything else would report a local error -- a bug in this
        SDK, say -- as a status sandboxd returned.
        """
        oops = AttributeError("'NoneType' object has no attribute 'Execute'")
        self.assertIs(classify_rpc_error(oops, operation="Execute"), oops)

    def test_typed_errors_stay_catchable_as_the_builtins_they_replace(self):
        # Backward compat: callers written against the previous behaviour
        # catch TimeoutError / PermissionError / LookupError.
        import grpc

        self.assertIsInstance(
            classify_rpc_error(
                self._rpc_error(grpc.StatusCode.DEADLINE_EXCEEDED),
                operation="Execute"),
            TimeoutError,
        )
        self.assertIsInstance(
            classify_rpc_error(
                self._rpc_error(grpc.StatusCode.PERMISSION_DENIED),
                operation="Execute"),
            PermissionError,
        )
        self.assertIsInstance(
            classify_rpc_error(
                self._rpc_error(grpc.StatusCode.NOT_FOUND),
                operation="SendSignal", process_id=1),
            LookupError,
        )
        # And every one of them is still a RuntimeError, as SandboxError was
        # before this taxonomy existed.
        self.assertIsInstance(
            classify_rpc_error(
                self._rpc_error(grpc.StatusCode.INTERNAL), operation="Execute"),
            RuntimeError,
        )


class TestTypedErrorsSurviveAProcessBoundary(unittest.TestCase):
    """Every typed error can be pickled and rebuilt.

    ``ProcessPoolExecutor`` pickles a worker's exception to re-raise it in
    the parent. ``BaseException`` rebuilds from ``args``, which holds the
    message alone, so a class whose extra arguments are required has to say
    how to reconstruct itself.
    """

    def _round_trip(self, err):
        restored = pickle.loads(pickle.dumps(err))
        self.assertIs(type(restored), type(err))
        self.assertEqual(str(restored), str(err))
        return restored

    def test_a_connection_error_keeps_its_kind_and_detail(self):
        restored = self._round_trip(
            SandboxConnectionError(
                "sandboxd is unavailable", "unavailable", "no route to host"))
        self.assertEqual(restored.kind, "unavailable")
        self.assertEqual(restored.detail, "no route to host")

    def test_an_rpc_error_keeps_its_code_and_detail(self):
        # The subclasses inherit __reduce__ and must still rebuild as
        # themselves, which is why each one is round-tripped here.
        for cls in (
            SandboxdRpcError,
            SandboxdProcessNotFoundError,
            SandboxdPermissionError,
        ):
            with self.subTest(cls=cls.__name__):
                restored = self._round_trip(
                    cls("sandboxd Execute failed", "not_found", "no such path"))
                self.assertEqual(restored.code, "not_found")
                self.assertEqual(restored.detail, "no such path")

    def test_the_errors_carrying_only_a_message_round_trip_too(self):
        for err in (
            SandboxTimeoutError("sandboxd Execute exceeded its deadline"),
            SandboxClosedError("the sandbox connection is closed"),
        ):
            with self.subTest(cls=type(err).__name__):
                self._round_trip(err)


class TestAsyncStreamCancellation(unittest.IsolatedAsyncioTestCase):
    """Async readers must tell the SDK's own cancellation from the caller's.

    These tests use a real ``grpc.aio`` server because the behavior under test
    is how ``grpc.aio`` reports a locally cancelled call.
    """

    async def asyncSetUp(self):
        grpc = _require_grpc()
        if grpc is None:
            self.skipTest(
                "grpc extra not installed; sandboxd gRPC path is opt-in")
        from k8s_agent_sandbox.commands._process_stubs import (
            process_pb2,
            process_pb2_grpc,
        )
        from k8s_agent_sandbox.watcher._watcher_stubs import (
            watcher_pb2,
            watcher_pb2_grpc,
        )

        class ProcessService(process_pb2_grpc.ProcessServiceServicer):
            async def Start(self, request, context):
                response = process_pb2.StartResponse()
                response.init.process_id = 7
                yield response
                await asyncio.Event().wait()

        self.watching = asyncio.Event()
        watching = self.watching

        class FileWatcherService(watcher_pb2_grpc.FileWatcherServiceServicer):
            async def WatchDir(self, request, context):
                watching.set()
                await asyncio.Event().wait()
                yield

        server = grpc.aio.server()
        process_pb2_grpc.add_ProcessServiceServicer_to_server(
            ProcessService(), server)
        watcher_pb2_grpc.add_FileWatcherServiceServicer_to_server(
            FileWatcherService(), server)
        port = server.add_insecure_port("127.0.0.1:0")
        await server.start()
        self.addAsyncCleanup(server.stop, None)
        self.channel = grpc.aio.insecure_channel(f"127.0.0.1:{port}")
        self.addAsyncCleanup(self.channel.close)
        self.pb2 = process_pb2
        self.stub = process_pb2_grpc.ProcessServiceStub(self.channel)

    async def _read_in_task(self, events):
        async def drain():
            async for _ in events:
                pass

        task = asyncio.create_task(drain())
        # Let the reader block on the stream before the test cancels it.
        await asyncio.sleep(0.1)
        self.assertFalse(task.done())
        return task

    async def _blocked_process_reader(self):
        from k8s_agent_sandbox.commands._process_handle import AsyncProcessHandle

        handle = await AsyncProcessHandle.from_stream(
            self.stub, self.pb2, self.stub.Start(self.pb2.StartRequest()))
        return handle, await self._read_in_task(handle.events())

    async def _blocked_watch_reader(self):
        from k8s_agent_sandbox.watcher.async_file_watcher import AsyncFileWatcher

        connector = MagicMock()
        connector.connect = AsyncMock()
        connector.grpc_channel = AsyncMock(return_value=self.channel)
        watcher = AsyncFileWatcher(connector, None, "sandbox-client")
        task = await self._read_in_task(watcher.watch("."))
        await asyncio.wait_for(self.watching.wait(), 5)
        return task

    async def test_closing_the_handle_reports_closed(self):
        handle, task = await self._blocked_process_reader()
        await handle.close()
        with self.assertRaises(SandboxClosedError):
            await asyncio.wait_for(task, 5)

    async def test_cancelling_the_process_reader_propagates(self):
        _, task = await self._blocked_process_reader()
        task.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await asyncio.wait_for(task, 5)

    async def test_closing_the_channel_disconnects_the_process_reader(self):
        _, task = await self._blocked_process_reader()
        await self.channel.close()
        with self.assertRaises(SandboxConnectionError) as caught:
            await asyncio.wait_for(task, 5)
        self.assertEqual(caught.exception.kind, "socket")

    async def test_closing_the_channel_disconnects_the_watch_reader(self):
        task = await self._blocked_watch_reader()
        await self.channel.close()
        with self.assertRaises(SandboxConnectionError) as caught:
            await asyncio.wait_for(task, 5)
        self.assertEqual(caught.exception.kind, "socket")


if __name__ == "__main__":
    unittest.main()
