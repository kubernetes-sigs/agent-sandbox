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

"""Tests for synchronous and asynchronous filesystem event streaming."""

import sys
import unittest
from unittest.mock import AsyncMock, MagicMock, patch

import pytest


@pytest.mark.asyncio
@pytest.mark.parametrize("asynchronous", (False, True))
@pytest.mark.parametrize("unavailable", (False, True))
async def test_watch_invalidates_unavailable_transport(asynchronous, unavailable):
    grpc = pytest.importorskip("grpc")
    from k8s_agent_sandbox.watcher.async_file_watcher import AsyncFileWatcher
    from k8s_agent_sandbox.watcher.file_watcher import FileWatcher

    code = grpc.StatusCode.UNAVAILABLE if unavailable else grpc.StatusCode.PERMISSION_DENIED

    class WatchError(grpc.RpcError):
        def code(self):
            return code

        def details(self):
            return "watch failed"

    connector = MagicMock()
    channel = MagicMock()
    if asynchronous:
        connector.connect = AsyncMock()
        connector.grpc_channel = AsyncMock(return_value=channel)
        connector.invalidate_sandboxd_transport = AsyncMock()
    else:
        connector.grpc_channel.return_value = channel
    watcher_type = AsyncFileWatcher if asynchronous else FileWatcher
    watcher = watcher_type(connector, MagicMock(), "test")
    stub = MagicMock()
    stream = stub.WatchDir.return_value
    stream.__iter__.side_effect = WatchError()
    stream.__aiter__.side_effect = WatchError()

    with patch(
        "k8s_agent_sandbox.watcher._watcher_stubs.watcher_pb2_grpc.FileWatcherServiceStub",
        return_value=stub,
    ):
        with pytest.raises(RuntimeError, match="watch failed"):
            if asynchronous:
                async for _ in watcher.watch("."):
                    pass
            else:
                list(watcher.watch("."))

    if unavailable:
        if asynchronous:
            connector.invalidate_sandboxd_transport.assert_awaited_once_with(channel)
        else:
            connector.invalidate_sandboxd_transport.assert_called_once_with(channel)
    else:
        connector.invalidate_sandboxd_transport.assert_not_called()


@pytest.mark.asyncio
async def test_async_watch_cancels_stream_when_consumer_stops():
    pytest.importorskip("grpc")
    from types import SimpleNamespace

    from k8s_agent_sandbox.watcher.async_file_watcher import AsyncFileWatcher

    connector = MagicMock()
    connector.connect = AsyncMock()
    connector.grpc_channel = AsyncMock()
    watcher = AsyncFileWatcher(connector, MagicMock(), "test")
    stub = MagicMock()
    stream = stub.WatchDir.return_value
    stream.__aiter__.return_value = [SimpleNamespace(type=1, path="done", error="")]

    with patch(
        "k8s_agent_sandbox.watcher._watcher_stubs.watcher_pb2_grpc.FileWatcherServiceStub",
        return_value=stub,
    ):
        events = watcher.watch(".")
        async for _ in events:
            break
        await events.aclose()

    stream.cancel.assert_called_once()


def test_sync_watch_cancels_stream_when_consumer_stops():
    pytest.importorskip("grpc")
    from types import SimpleNamespace

    from k8s_agent_sandbox.watcher.file_watcher import FileWatcher

    watcher = FileWatcher(MagicMock(), MagicMock(), "test")
    stub = MagicMock()
    stream = stub.WatchDir.return_value
    stream.__iter__.return_value = iter([SimpleNamespace(type=1, path="done", error="")])

    with patch(
        "k8s_agent_sandbox.watcher._watcher_stubs.watcher_pb2_grpc.FileWatcherServiceStub",
        return_value=stub,
    ):
        events = watcher.watch(".")
        for _ in events:
            break
        events.close()

    stream.cancel.assert_called_once()


class TestFileWatcher(unittest.TestCase):
    """Tests for the sync FileWatcher."""

    def test_watch_raises_on_legacy_runtime(self):
        """FileWatcher.watch should reject the legacy runtime."""
        from k8s_agent_sandbox.watcher.file_watcher import FileWatcher

        connector = MagicMock()
        connector.is_sandboxd.return_value = False

        # tracer is a MagicMock so start_span() returns a mock span
        # automatically (is_recording/set_attribute/end are no-ops).
        watcher = FileWatcher(connector, MagicMock(), "test")
        with self.assertRaises(RuntimeError) as ctx:
            list(watcher.watch("."))
        self.assertIn("sandboxd runtime", str(ctx.exception))

    def test_watch_yields_sdk_events(self):
        """FileWatcher.watch should translate proto events to SDK FileEvent."""
        from k8s_agent_sandbox.watcher.file_watcher import FileWatcher
        from types import SimpleNamespace

        # Reset the event-type cache so it is rebuilt with our mock values.
        import k8s_agent_sandbox.watcher.file_watcher as _fw
        _fw._EVENT_TYPE_NAMES = None

        # Mock proto module: enum constants must be integers so the type
        # mapping produces real SDK strings.
        mock_pb2 = SimpleNamespace(
            FILE_EVENT_TYPE_CREATE=1,
            FILE_EVENT_TYPE_WRITE=2,
            FILE_EVENT_TYPE_REMOVE=3,
            FILE_EVENT_TYPE_RENAME=4,
            FILE_EVENT_TYPE_CHMOD=5,
            FILE_EVENT_TYPE_ERROR=6,
            WatchDirRequest=MagicMock(),
        )

        # Proto events.
        proto_event = MagicMock()
        proto_event.type = 1  # FILE_EVENT_TYPE_CREATE
        proto_event.path = "hello.txt"
        proto_event.error = ""

        # Mock stub.
        mock_stub_instance = MagicMock()
        mock_stub_instance.WatchDir.return_value.__iter__.return_value = iter([proto_event])
        mock_grpc = SimpleNamespace(
            FileWatcherServiceStub=MagicMock(return_value=mock_stub_instance)
        )

        # Mock connector.
        connector = MagicMock()
        connector.is_sandboxd.return_value = True
        connector.grpc_channel.return_value = MagicMock()

        watcher = FileWatcher(connector, MagicMock(), "test")

        # Patch the entire _watcher_stubs module in sys.modules
        with patch.dict(sys.modules, {
            "k8s_agent_sandbox.watcher._watcher_stubs": SimpleNamespace(
                watcher_pb2=mock_pb2,
                watcher_pb2_grpc=mock_grpc,
            ),
            "grpc": SimpleNamespace(RpcError=Exception),
        }):
            events = list(watcher.watch("."))

        self.assertEqual(len(events), 1)
        self.assertEqual(events[0].type, "create")
        self.assertEqual(events[0].path, "hello.txt")
        connector.connect.assert_called_once()

    def test_watch_passes_recursive_flag(self):
        """FileWatcher.watch should forward the recursive flag to the proto request."""
        from k8s_agent_sandbox.watcher.file_watcher import FileWatcher
        from types import SimpleNamespace

        # Reset event-type cache to avoid cross-test contamination.
        import k8s_agent_sandbox.watcher.file_watcher as _fw
        _fw._EVENT_TYPE_NAMES = None

        mock_pb2 = SimpleNamespace(
            FILE_EVENT_TYPE_CREATE=1,
            FILE_EVENT_TYPE_WRITE=2,
            FILE_EVENT_TYPE_REMOVE=3,
            FILE_EVENT_TYPE_RENAME=4,
            FILE_EVENT_TYPE_CHMOD=5,
            FILE_EVENT_TYPE_ERROR=6,
            WatchDirRequest=MagicMock(),
        )

        mock_stub_instance = MagicMock()
        mock_stub_instance.WatchDir.return_value.__iter__.return_value = iter([])
        mock_grpc = SimpleNamespace(
            FileWatcherServiceStub=MagicMock(return_value=mock_stub_instance)
        )

        connector = MagicMock()
        connector.is_sandboxd.return_value = True
        connector.grpc_channel.return_value = MagicMock()

        watcher = FileWatcher(connector, MagicMock(), "test")

        # Patch the entire _watcher_stubs module in sys.modules
        with patch.dict(sys.modules, {
            "k8s_agent_sandbox.watcher._watcher_stubs": SimpleNamespace(
                watcher_pb2=mock_pb2,
                watcher_pb2_grpc=mock_grpc,
            ),
            "grpc": SimpleNamespace(RpcError=Exception),
        }):
            list(watcher.watch("src", recursive=True))

        # Verify the request had recursive=True.
        mock_pb2.WatchDirRequest.assert_called_once()
        call_kwargs = mock_pb2.WatchDirRequest.call_args.kwargs
        self.assertTrue(call_kwargs.get("recursive", False))


class TestAsyncFileWatcher(unittest.TestCase):
    """Tests for the async AsyncFileWatcher."""

    def test_async_watch_raises_on_legacy_runtime(self):
        """AsyncFileWatcher.watch should reject the legacy runtime."""
        import asyncio
        from k8s_agent_sandbox.watcher.async_file_watcher import AsyncFileWatcher

        connector = MagicMock()
        connector.is_sandboxd.return_value = False

        watcher = AsyncFileWatcher(connector, MagicMock(), "test")

        async def _run():
            events = []
            async for ev in watcher.watch("."):
                events.append(ev)
            return events

        with self.assertRaises(RuntimeError) as ctx:
            asyncio.run(_run())
        self.assertIn("sandboxd runtime", str(ctx.exception))


class TestEventTypeMapping(unittest.TestCase):
    """Tests for the proto→SDK event type mapping."""

    def test_all_known_event_types_mapped(self):
        """Every proto FileEventType should map to a lowercase SDK string."""
        from k8s_agent_sandbox.watcher.file_watcher import _event_type_name

        # Use the actual proto constants via the shim.
        try:
            from k8s_agent_sandbox.watcher._watcher_stubs import watcher_pb2
        except ImportError:
            self.skipTest("grpcio not installed")

        self.assertEqual(_event_type_name(watcher_pb2.FILE_EVENT_TYPE_CREATE), "create")
        self.assertEqual(_event_type_name(watcher_pb2.FILE_EVENT_TYPE_WRITE), "write")
        self.assertEqual(_event_type_name(watcher_pb2.FILE_EVENT_TYPE_REMOVE), "remove")
        self.assertEqual(_event_type_name(watcher_pb2.FILE_EVENT_TYPE_RENAME), "rename")
        self.assertEqual(_event_type_name(watcher_pb2.FILE_EVENT_TYPE_CHMOD), "chmod")
        self.assertEqual(_event_type_name(watcher_pb2.FILE_EVENT_TYPE_ERROR), "error")

    def test_unknown_event_type(self):
        """An unknown enum value should produce a fallback string."""
        from k8s_agent_sandbox.watcher.file_watcher import _event_type_name

        # Skip if grpcio/protobuf not installed (required for _event_type_name initialization)
        try:
            from k8s_agent_sandbox.watcher._watcher_stubs import watcher_pb2  # noqa: F401
        except ImportError:
            self.skipTest("grpcio not installed")

        result = _event_type_name(999)
        self.assertIn("unknown", result)
        self.assertIn("999", result)


class TestFileEventModel(unittest.TestCase):
    """Tests for the FileEvent pydantic model."""

    def test_create_file_event(self):
        from k8s_agent_sandbox.models import FileEvent

        ev = FileEvent(type="create", path="hello.txt")
        self.assertEqual(ev.type, "create")
        self.assertEqual(ev.path, "hello.txt")
        self.assertEqual(ev.error, "")

    def test_rename_event_path_is_old_name(self):
        from k8s_agent_sandbox.models import FileEvent

        # RENAME carries the OLD (source) path; the new name arrives as a
        # separate CREATE event when it lands inside the watched tree.
        ev = FileEvent(type="rename", path="old.txt")
        self.assertEqual(ev.type, "rename")
        self.assertEqual(ev.path, "old.txt")

    def test_error_event(self):
        from k8s_agent_sandbox.models import FileEvent

        ev = FileEvent(type="error", error="watch limit reached")
        self.assertEqual(ev.type, "error")
        self.assertEqual(ev.error, "watch limit reached")


if __name__ == "__main__":
    unittest.main()
