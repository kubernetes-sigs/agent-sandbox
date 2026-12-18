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

"""Unit tests for synchronous and asynchronous filesystem operations."""

import asyncio
import io
import unittest
import urllib.parse
from unittest.mock import AsyncMock, MagicMock, patch

import httpx
import requests

from k8s_agent_sandbox import AsyncSandboxClient, SandboxClient
from k8s_agent_sandbox.async_connector import AsyncSandboxConnector
from k8s_agent_sandbox.connector import SandboxConnector
from k8s_agent_sandbox.exceptions import SandboxRequestError, SandboxResponseTooLargeError
from k8s_agent_sandbox.files.async_filesystem import AsyncFilesystem
from k8s_agent_sandbox.files.filesystem import Filesystem, _sandboxd_files_endpoint
from k8s_agent_sandbox.models import (
    SandboxDirectConnectionConfig,
    SandboxFileConfig,
    SandboxdRouterTunnelConnectionConfig,
)


class PartialWriter:
    def __init__(self, max_write: int):
        self.max_write = max_write
        self.content = bytearray()
        self.closed = False

    def write(self, content: bytes) -> int:
        accepted = min(len(content), self.max_write)
        self.content.extend(content[:accepted])
        return accepted

    def close(self):
        self.closed = True


class FailingWriter:
    def write(self, content: bytes) -> int:
        raise OSError("destination failed")


class AsyncPartialWriter:
    def __init__(self, max_write: int):
        self.max_write = max_write
        self.content = bytearray()
        self.closed = False

    async def write(self, content: bytes) -> int:
        accepted = min(len(content), self.max_write)
        self.content.extend(content[:accepted])
        return accepted

    async def close(self):
        self.closed = True


class AsyncFailingWriter:
    async def write(self, content: bytes) -> int:
        raise OSError("destination failed")


def streaming_response(chunks: list[bytes], content_length: int | None = None):
    response = MagicMock()
    response.status_code = 200
    response.headers = {}
    if content_length is not None:
        response.headers["Content-Length"] = str(content_length)
    response.iter_content.return_value = iter(chunks)
    return response


def async_streaming_response(
    chunks: list[bytes], content_length: int | None = None
):
    response = MagicMock()
    response.status_code = 200
    response.headers = {}
    if content_length is not None:
        response.headers["Content-Length"] = str(content_length)

    async def iterate(*, chunk_size: int):
        del chunk_size
        for chunk in chunks:
            yield chunk

    response.aiter_bytes = iterate
    response.aclose = AsyncMock()
    return response


class BoundedReader(io.BytesIO):
    """A binary stream that rejects unbounded reads and records read sizes."""

    def __init__(self, content: bytes, max_return_size: int = 3):
        super().__init__(content)
        self.max_return_size = max_return_size
        self.read_sizes: list[int] = []

    def read(self, size: int | None = -1) -> bytes:
        if size is None or size < 0:
            raise AssertionError("streaming uploads must use bounded reads")
        self.read_sizes.append(size)
        return super().read(min(size, self.max_return_size))


class NonSeekableReader(BoundedReader):
    def seekable(self) -> bool:
        return False

    def seek(self, offset: int, whence: int = io.SEEK_SET) -> int:
        raise io.UnsupportedOperation("not seekable")

    def tell(self) -> int:
        raise io.UnsupportedOperation("not seekable")


def multipart_payload(body: bytes, content_type: str) -> tuple[bytes, bytes]:
    boundary = content_type.removeprefix("multipart/form-data; boundary=")
    headers, remainder = body.split(b"\r\n\r\n", 1)
    payload, trailer = remainder.rsplit(
        f"\r\n--{boundary}--\r\n".encode(), 1
    )
    if trailer:
        raise AssertionError(f"unexpected multipart trailer: {trailer!r}")
    return headers, payload


class TestFilesystemSafeUploadPath(unittest.TestCase):
    """SDK must sanitize multipart filenames so the runtime cannot be
    tricked into writing outside its base directory."""

    def test_basename_is_preserved(self):
        self.assertEqual(Filesystem._safe_upload_path("foo.txt"), "foo.txt")

    def test_relative_subpath_is_preserved(self):
        self.assertEqual(Filesystem._safe_upload_path("dir/foo.txt"), "dir/foo.txt")

    def test_filename_spaces_are_preserved(self) -> None:
        for path in (" leading.txt", "trailing.txt ", "dir/ both.txt "):
            with self.subTest(path=path):
                self.assertEqual(Filesystem._safe_upload_path(path), path)

    def test_leading_slash_is_stripped(self):
        # The legacy multipart filename is relative. sandboxd keeps the slash.
        self.assertEqual(Filesystem._safe_upload_path("/dir/foo.txt"), "dir/foo.txt")
        self.assertEqual(
            Filesystem._safe_upload_path("/workspace/a.txt", preserve_absolute=True),
            "/workspace/a.txt",
        )

    def test_double_slash_collapses(self):
        self.assertEqual(Filesystem._safe_upload_path("dir//foo.txt"), "dir/foo.txt")

    def test_parent_traversal_is_rejected(self):
        with self.assertRaisesRegex(ValueError, "escapes the sandbox root"):
            Filesystem._safe_upload_path("../etc/passwd")

    def test_embedded_parent_traversal_is_rejected(self):
        with self.assertRaisesRegex(ValueError, "escapes the sandbox root"):
            Filesystem._safe_upload_path("dir/../../etc/passwd")

    def test_non_escaping_parent_segment_is_rejected(self):
        # "dir/../a.txt" stays inside the root after normpath, but a ".."
        # segment is rejected before that rewrite.
        with self.assertRaisesRegex(ValueError, "escapes the sandbox root"):
            Filesystem._safe_upload_path("dir/../a.txt")

    def test_absolute_etc_is_not_allowed_to_escape(self):
        # /etc/passwd normalizes to "etc/passwd" relative to the runtime root.
        self.assertEqual(Filesystem._safe_upload_path("/etc/passwd"), "etc/passwd")

    def test_empty_path_is_rejected(self) -> None:
        for path in ("", " ", "   "):
            with self.subTest(path=path):
                with self.assertRaisesRegex(ValueError, "empty"):
                    Filesystem._safe_upload_path(path)

    def test_bare_dot_is_rejected(self):
        with self.assertRaisesRegex(ValueError, "does not name a file"):
            Filesystem._safe_upload_path(".")

    def test_embedded_nul_is_rejected(self):
        # os.path.normpath keeps embedded NULs intact, and the NUL byte
        # truncates at the runtime's C/syscall layer — without the
        # control-char check, "foo\x00../etc/passwd" would survive the
        # "..-in-parts" filter (no segment equals "..") and then silently
        # resolve to "foo" on the server.
        with self.assertRaisesRegex(ValueError, "control characters"):
            Filesystem._safe_upload_path("foo\x00../etc/passwd")

    def test_control_chars_are_rejected(self):
        # Newlines, tabs, form feeds etc. can split HTTP headers or
        # confuse multipart parsers downstream.
        for bad in ("foo\nbar.txt", "foo\tbar.txt", "foo\rbar.txt"):
            with self.assertRaisesRegex(ValueError, "control characters"):
                Filesystem._safe_upload_path(bad)

    def test_sandboxd_root_path_avoids_dot_segment_redirects(self):
        for path in ("", "."):
            with self.subTest(path=path):
                url = "http://sandbox/" + _sandboxd_files_endpoint(path)
                self.assertEqual(
                    requests.Request("GET", url).prepare().path_url,
                    "/v1/files/",
                )
                self.assertEqual(
                    httpx.Request("GET", url).url.raw_path,
                    b"/v1/files/",
                )

    def test_sandboxd_parent_escape_is_rejected(self):
        for path in ("..", "../etc/passwd", "dir/../../etc/passwd", "dir/../a.txt"):
            with self.subTest(path=path), self.assertRaisesRegex(
                ValueError, "escapes the sandbox root"
            ):
                _sandboxd_files_endpoint(path)

    def test_sandboxd_separators_stay_literal(self):
        # A leading slash stays encoded as %2F. Repeated slashes, "." and a
        # trailing slash collapse. Separators stay literal "/".
        cases = {
            "dir/script.py": "/v1/files/dir/script.py",
            "/dir/script.py": "/v1/files/%2Fdir/script.py",
            "dir//script.py": "/v1/files/dir/script.py",
            "dir/": "/v1/files/dir",
            "/": "/v1/files/",
            "//": "/v1/files/",
            "/dir": "/v1/files/%2Fdir",
            "//dir": "/v1/files/%2Fdir",
            "a b/c.txt": "/v1/files/a%20b/c.txt",
            "/workspace/a b.txt": "/v1/files/%2Fworkspace/a%20b.txt",
            "./a.txt": "/v1/files/a.txt",
        }
        for path, path_url in cases.items():
            with self.subTest(path=path):
                url = "http://sandbox/" + _sandboxd_files_endpoint(path)
                self.assertEqual(
                    requests.Request("GET", url).prepare().path_url, path_url
                )
                self.assertEqual(
                    httpx.Request("GET", url).url.raw_path, path_url.encode()
                )


class TestAsyncFilesystemSafeUploadPath(unittest.TestCase):
    """The async twin must apply the same sanitizer as the sync one —
    otherwise the NUL-truncation / '..' escape vector is only half-fixed.
    """

    def _make_fs(self) -> AsyncFilesystem:
        connector = MagicMock()
        tracer = MagicMock()
        return AsyncFilesystem(connector, tracer, trace_service_name="test")

    def test_async_write_rejects_embedded_nul(self):
        fs = self._make_fs()
        with self.assertRaisesRegex(ValueError, "control characters"):
            asyncio.run(fs.write("foo\x00../etc/passwd", b"payload"))

    def test_async_write_rejects_parent_traversal(self):
        fs = self._make_fs()
        with self.assertRaisesRegex(ValueError, "escapes the sandbox root"):
            asyncio.run(fs.write("../etc/passwd", b"payload"))


class TestFilesystemSafePaths(unittest.TestCase):
    def setUp(self):
        self._connector = MagicMock()
        # These cases assert the legacy python-runtime wire shape
        # (multipart upload / download path); pin the runtime to legacy.
        self._connector.is_sandboxd.return_value = False
        tracer = MagicMock()
        self._fs = Filesystem(self._connector, tracer, trace_service_name="test")

    def _make_async_fs(self) -> AsyncFilesystem:
        self._connector = MagicMock()
        self._connector.send_request = AsyncMock()
        tracer = AsyncMock()
        return AsyncFilesystem(self._connector, tracer, trace_service_name="test")

    def _get_path_from_last_connector_upload_request(self):
        return self._connector.send_request.call_args.kwargs["files"]["file"][0]

    def _get_path_from_last_connector_download_request(self):
        quoted_request_path = self._connector.send_request.call_args.args[1]
        _, quoted_file_path = quoted_request_path.split("/")
        return urllib.parse.unquote(quoted_file_path)

    def _do_write(self, **kwargs):
        self._fs.write("/dir/foo.txt", "some content", **kwargs)

    def _do_read(self, **kwargs):
        self._fs.read("/dir/foo.txt", **kwargs)

    def test_write_file_paths(self):
        self._do_write()
        assert self._get_path_from_last_connector_upload_request() == "dir/foo.txt"

    def test_write_file_unsafe_paths(self):
        self._do_write(allow_unsafe_paths=True)
        assert self._get_path_from_last_connector_upload_request() == "/dir/foo.txt"

    def test_read_file_paths(self):
        self._do_read()
        assert self._get_path_from_last_connector_download_request() == "dir/foo.txt"

    def test_read_file_unsafe_paths(self):
        self._do_read(allow_unsafe_paths=True)
        assert self._get_path_from_last_connector_download_request() == "/dir/foo.txt"


class TestAsyncFilesystemSafePaths(TestFilesystemSafePaths):
    def setUp(self):
        self._connector = MagicMock()
        self._connector.send_request = AsyncMock()
        self._connector.is_sandboxd.return_value = False
        tracer = MagicMock()
        self._fs = AsyncFilesystem(self._connector, tracer, trace_service_name="test")

    def _do_write(self, **kwargs):
        asyncio.run(self._fs.write("/dir/foo.txt", "some content", **kwargs))

    def _do_read(self, **kwargs):
        asyncio.run(self._fs.read("/dir/foo.txt", **kwargs))


class TestSandboxdAbsolutePath(unittest.TestCase):
    def test_write_and_exists_keep_the_leading_slash(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = True
        connector.send_request.return_value = MagicMock(status_code=200)
        fs = Filesystem(connector, MagicMock(), trace_service_name="test")

        fs.write("/workspace/a.txt", b"x")
        self.assertTrue(fs.exists("/workspace/a.txt"))

        calls = [c.args[:2] for c in connector.send_request.call_args_list]
        self.assertEqual(calls, [
            ("PUT", "v1/files/%2Fworkspace/a.txt"),
            ("HEAD", "v1/files/%2Fworkspace/a.txt"),
        ])

    def test_read_rejects_sandbox_root_before_request(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = True
        fs = Filesystem(connector, MagicMock(), trace_service_name="test")
        destination = io.BytesIO()

        for path, kwargs in (
            (".", {}),
            (".", {"allow_unsafe_paths": True}),
            ("", {"allow_unsafe_paths": True}),
            ("/", {"allow_unsafe_paths": True}),
            ("./", {"allow_unsafe_paths": True}),
            ("//", {"allow_unsafe_paths": True}),
        ):
            with self.subTest(path=path, **kwargs):
                with self.assertRaisesRegex(ValueError, "sandbox root|does not name a file|empty"):
                    fs.read(path, **kwargs)
                with self.assertRaisesRegex(ValueError, "sandbox root|does not name a file|empty"):
                    fs.read_to(path, destination, **kwargs)

        connector.send_request.assert_not_called()


class TestAsyncSandboxdFilesystem(unittest.IsolatedAsyncioTestCase):
    """Verify sandboxd endpoints, response validation, and tracing."""

    def setUp(self):
        self.connector = MagicMock()
        self.connector.send_request = AsyncMock()
        self.connector.is_sandboxd.return_value = True
        self.fs = AsyncFilesystem(self.connector, MagicMock(), trace_service_name="test")

    async def test_write_uses_sandboxd_put(self):
        await self.fs.write("dir/script.py", b"print(1)")
        args, kwargs = self.connector.send_request.call_args
        self.assertEqual(args[:2], ("PUT", "v1/files/dir/script.py"))
        self.assertEqual(kwargs["content"], b"print(1)")
        self.assertNotIn("data", kwargs)

    async def test_absolute_write_and_exists_share_one_path(self):
        response = MagicMock(status_code=200)
        self.connector.send_request.return_value = response

        await self.fs.write("/workspace/a.txt", b"x")
        self.assertTrue(await self.fs.exists("/workspace/a.txt"))

        calls = [c.args[:2] for c in self.connector.send_request.call_args_list]
        self.assertEqual(calls, [
            ("PUT", "v1/files/%2Fworkspace/a.txt"),
            ("HEAD", "v1/files/%2Fworkspace/a.txt"),
        ])

    async def test_read_rejects_sandbox_root_before_request(self):
        for path, kwargs in (
            (".", {}),
            (".", {"allow_unsafe_paths": True}),
            ("", {"allow_unsafe_paths": True}),
            ("/", {"allow_unsafe_paths": True}),
        ):
            with self.subTest(path=path, **kwargs):
                with self.assertRaisesRegex(ValueError, "sandbox root|does not name a file|empty"):
                    await self.fs.read(path, **kwargs)
        self.connector.send_request.assert_not_awaited()

    async def test_write_append_and_create_only_are_not_retried(self):
        await self.fs.write("log.txt", b"x", append=True)
        args, kwargs = self.connector.send_request.call_args
        self.assertEqual(args[:2], ("PUT", "v1/files/log.txt?append=true"))
        self.assertTrue(kwargs["_disable_retries"])

        await self.fs.write("new.txt", b"x", create_only=True)
        args, kwargs = self.connector.send_request.call_args
        self.assertEqual(kwargs["headers"]["If-None-Match"], "*")
        self.assertTrue(kwargs["_disable_retries"])

    async def test_write_rejects_append_with_create_only(self):
        with self.assertRaises(ValueError):
            await self.fs.write("a", b"x", append=True, create_only=True)
        self.connector.send_request.assert_not_awaited()

    async def test_write_options_rejected_on_legacy_runtime(self):
        self.connector.is_sandboxd.return_value = False
        with self.assertRaises(NotImplementedError):
            await self.fs.write("a", b"x", append=True)
        self.connector.send_request.assert_not_awaited()

    async def test_stream_write_disables_retries(self):
        await self.fs.write("dir/data.bin", BoundedReader(b"payload"))
        args, kwargs = self.connector.send_request.call_args

        self.assertEqual(args[:2], ("PUT", "v1/files/dir/data.bin"))
        self.assertTrue(kwargs["_disable_retries"])
        self.assertEqual(
            b"".join([chunk async for chunk in kwargs["content"]]), b"payload"
        )

    async def test_read_uses_sandboxd_get(self):
        response = MagicMock(content=b"hello")
        self.connector.send_request.return_value = response

        self.assertEqual(await self.fs.read("notes/hello.txt"), b"hello")
        args, _ = self.connector.send_request.call_args
        self.assertEqual(args[:2], ("GET", "v1/files/notes/hello.txt?type=file"))

    async def test_list_unwraps_sandboxd_directory_listing(self):
        response = MagicMock()
        response.json.return_value = {
            "path": "/notes",
            "entries": [
                {
                    "name": "a.txt",
                    "size": 5,
                    "type": "file",
                    "modified_at": "2026-08-06T10:00:00Z",
                    "mode": "0644",
                }
            ],
        }
        self.connector.send_request.return_value = response

        entries = await self.fs.list("notes")

        self.assertEqual(len(entries), 1)
        self.assertEqual(entries[0].name, "a.txt")
        self.assertEqual(entries[0].mode, "0644")

    async def test_list_recursive_sends_query(self):
        response = MagicMock()
        response.json.return_value = {"path": "/notes", "entries": []}
        self.connector.send_request.return_value = response

        await self.fs.list("notes", recursive=True, max_depth=2)

        args, _ = self.connector.send_request.call_args
        self.assertEqual(
            args[:2],
            ("GET", "v1/files/notes?type=directory&recursive=true&max_depth=2"),
        )

    async def test_list_on_a_file_raises_409_without_its_contents(self):
        # Like sandboxd, return the file for a plain GET and 409 for
        # type=directory.
        async def send_request(method, endpoint, **kwargs):
            if "type=directory" in endpoint:
                raise SandboxRequestError("path is a file", status_code=409)
            response = MagicMock()
            response.text = "API_KEY=secret"
            response.json.side_effect = ValueError
            return response
        self.connector.send_request.side_effect = send_request

        with self.assertRaises(SandboxRequestError) as ctx:
            await self.fs.list("notes.txt")
        self.assertEqual(ctx.exception.status_code, 409)
        self.assertNotIn("API_KEY", str(ctx.exception))

    async def test_list_exclude_sends_query(self):
        response = MagicMock()
        response.json.return_value = {"path": "/notes", "entries": []}
        self.connector.send_request.return_value = response

        await self.fs.list("notes", recursive=True, exclude=[".*", "node_modules"])

        args, _ = self.connector.send_request.call_args
        self.assertEqual(
            args[:2],
            ("GET", "v1/files/notes?type=directory&recursive=true"
                    "&exclude=.%2A&exclude=node_modules"),
        )

    async def test_list_rejects_string_exclude(self):
        with self.assertRaisesRegex(ValueError, "exclude"):
            await self.fs.list("notes", exclude=".*")
        self.connector.send_request.assert_not_called()

    async def test_list_rejects_invalid_max_depth(self):
        with self.assertRaisesRegex(ValueError, "max_depth"):
            await self.fs.list("notes", recursive=True, max_depth=0)
        self.connector.send_request.assert_not_called()

    async def test_list_recursive_raises_on_legacy(self):
        self.connector.is_sandboxd.return_value = False

        with self.assertRaises(NotImplementedError):
            await self.fs.list("notes", recursive=True)
        self.connector.send_request.assert_not_called()

    async def test_list_exclude_raises_on_legacy(self):
        self.connector.is_sandboxd.return_value = False

        with self.assertRaises(NotImplementedError):
            await self.fs.list("notes", exclude=[".*"])
        self.connector.send_request.assert_not_called()

    async def test_list_rejects_non_list_entries(self):
        response = MagicMock()
        response.json.return_value = {"path": "/notes", "entries": {}}
        self.connector.send_request.return_value = response

        with self.assertRaisesRegex(RuntimeError, "invalid directory listing"):
            await self.fs.list("notes")

    async def test_list_rejects_non_object_entry(self):
        response = MagicMock()
        response.json.return_value = {"path": "/notes", "entries": ["a.txt"]}
        self.connector.send_request.return_value = response

        with self.assertRaisesRegex(RuntimeError, "invalid directory listing"):
            await self.fs.list("notes")

    async def test_list_treats_null_entries_as_empty(self):
        response = MagicMock()
        response.json.return_value = {"path": "/notes", "entries": None}
        self.connector.send_request.return_value = response

        self.assertEqual(await self.fs.list("notes"), [])

    async def test_exists_allows_sandboxd_404(self):
        response = MagicMock(status_code=404)
        self.connector.send_request.return_value = response

        self.assertFalse(await self.fs.exists("missing.txt"))
        _, kwargs = self.connector.send_request.call_args
        self.assertEqual(kwargs["allowed_statuses"], {404})

    async def test_exists_rejects_non_success_status(self):
        response = MagicMock(status_code=304)
        self.connector.send_request.return_value = response

        with self.assertRaises(SandboxRequestError):
            await self.fs.exists("maybe.txt")

    async def test_delete_uses_sandboxd_endpoint(self):
        await self.fs.delete("dir", recursive=True)
        args, _ = self.connector.send_request.call_args
        self.assertEqual(args[:2], ("DELETE", "v1/files/dir?recursive=true"))

    async def test_delete_rejects_empty_path(self):
        with self.assertRaisesRegex(ValueError, "path must not be empty"):
            await self.fs.delete("")

        self.connector.send_request.assert_not_awaited()

    async def test_delete_rejects_sandbox_root(self):
        for path in (".", "foo/..", "//"):
            with self.subTest(path=path), self.assertRaisesRegex(ValueError, "sandbox root"):
                await self.fs.delete(path, recursive=True)

        self.connector.send_request.assert_not_awaited()

    async def test_mkdir_move_copy_use_sandboxd_endpoints(self):
        await self.fs.mkdir("a/b", parents=True)
        await self.fs.move("a", "b", overwrite=True)
        await self.fs.copy("a", "b")

        calls = [c.args[:2] for c in self.connector.send_request.call_args_list]
        self.assertEqual(calls, [
            ("PUT", "v1/files/a/b?type=directory&parents=true"),
            ("POST", "v1/files/a:move?destination=b&overwrite=true"),
            ("POST", "v1/files/a:copy?destination=b"),
        ])

    async def test_mkdir_move_copy_reject_empty_arguments(self):
        for call in (
            lambda: self.fs.mkdir(""),
            lambda: self.fs.move("", "b"),
            lambda: self.fs.copy("a", ""),
        ):
            with self.subTest(), self.assertRaisesRegex(ValueError, "must not be empty"):
                await call()

        self.connector.send_request.assert_not_awaited()

    async def test_extract_sends_bytes_and_streams_file_objects(self):
        await self.fs.extract("src", b"tar-bytes")
        args, kwargs = self.connector.send_request.call_args
        self.assertEqual(args[:2], ("PUT", "v1/files/src?extract=tar"))
        self.assertEqual(kwargs["content"], b"tar-bytes")
        self.assertFalse(kwargs["_disable_retries"])

        await self.fs.extract("src", io.BytesIO(b"tar-bytes"))
        _, kwargs = self.connector.send_request.call_args
        self.assertEqual(
            b"".join([chunk async for chunk in kwargs["content"]]), b"tar-bytes")
        self.assertTrue(kwargs["_disable_retries"])

    async def test_extract_accepts_the_sandbox_root(self):
        await self.fs.extract("/", b"tar-bytes")
        args, _ = self.connector.send_request.call_args
        self.assertEqual(args[:2], ("PUT", "v1/files/?extract=tar"))

    async def test_stat_returns_the_entry(self):
        response = MagicMock(aread=AsyncMock(), aclose=AsyncMock())
        response.headers = {"Content-Type": "application/json"}
        response.json.return_value = {
            "name": "/", "size": 4096, "type": "directory",
            "modified_at": "2026-10-26T10:00:00.5Z", "mode": "0755",
        }
        self.connector.send_request.return_value = response

        entry = await self.fs.stat("/")

        args, kwargs = self.connector.send_request.call_args
        self.assertEqual(args[:2], ("GET", "v1/files/?stat=true"))
        self.assertTrue(kwargs["stream"])
        response.aclose.assert_awaited_once_with()
        self.assertEqual(
            (entry.name, entry.type, entry.size, entry.mode),
            ("/", "directory", 4096, "0755"),
        )
        self.assertEqual(entry.modified.microsecond, 500000)

    async def test_stat_rejects_a_file_served_instead_of_its_entry(self):
        response = MagicMock(aread=AsyncMock(), aclose=AsyncMock())
        response.headers = {"Content-Type": "application/octet-stream"}
        self.connector.send_request.return_value = response

        with self.assertRaisesRegex(RuntimeError, "may not support stat"):
            await self.fs.stat("notes.txt")
        # The body is the whole file, so stat must close the response unread.
        response.aread.assert_not_awaited()
        response.aclose.assert_awaited_once_with()

    async def test_stat_invalidates_the_transport_when_the_body_read_fails(self):
        response = MagicMock(aclose=AsyncMock())
        response.headers = {"Content-Type": "application/json"}
        response.extensions = {"sandboxd_transport_token": (token := object())}
        response.aread = AsyncMock(side_effect=httpx.ReadError("lost"))
        self.connector.send_request.return_value = response
        self.connector.invalidate_sandboxd_transport = AsyncMock()

        with self.assertRaises(httpx.ReadError):
            await self.fs.stat("notes.txt")
        self.connector.invalidate_sandboxd_transport.assert_awaited_once_with(
            None, transport_token=token)
        response.aclose.assert_awaited_once_with()

    @patch("k8s_agent_sandbox.files.async_filesystem.trace")
    async def test_delete_records_path_in_trace(self, mock_trace):
        span = MagicMock()
        span.is_recording.return_value = True
        mock_trace.get_current_span.return_value = span

        await self.fs.delete("dir")

        span.set_attribute.assert_called_once_with("sandbox.file.path", "dir")
class TestFilesystemStreamingWrite(unittest.TestCase):
    def setUp(self):
        self.connector = MagicMock()
        self.connector.is_sandboxd.return_value = False
        self.filesystem = Filesystem(
            self.connector, MagicMock(), trace_service_name="test"
        )

    def test_legacy_streams_from_current_position_with_bounded_reads(self):
        source = BoundedReader(b"skip-streamed-payload")
        source.seek(5)

        self.filesystem.write("data/file.bin", source)

        kwargs = self.connector.send_request.call_args.kwargs
        self.assertNotIn("files", kwargs)
        self.assertTrue(kwargs["_disable_retries"])

        prepared = requests.Request(
            "POST",
            "http://sandbox/upload",
            data=kwargs["data"],
            headers=kwargs["headers"],
        ).prepare()
        self.assertEqual(source.read_sizes, [])
        self.assertEqual(prepared.headers["Transfer-Encoding"], "chunked")
        wire_body = b"".join(prepared.body)
        headers, payload = multipart_payload(
            wire_body, kwargs["headers"]["Content-Type"]
        )

        self.assertIn(b'name="file"', headers)
        self.assertIn(b'filename="data/file.bin"', headers)
        self.assertEqual(payload, b"streamed-payload")
        self.assertTrue(source.read_sizes)
        self.assertTrue(all(0 < size <= 64 * 1024 for size in source.read_sizes))
        self.assertFalse(source.closed)

    def test_legacy_accepts_non_seekable_stream(self):
        source = NonSeekableReader(b"streamed-payload")

        self.filesystem.write("file.bin", source)

        kwargs = self.connector.send_request.call_args.kwargs
        body = b"".join(kwargs["data"])
        _, payload = multipart_payload(body, kwargs["headers"]["Content-Type"])
        self.assertEqual(payload, b"streamed-payload")

    def test_legacy_streams_empty_file(self):
        source = BoundedReader(b"")

        self.filesystem.write("empty.bin", source)

        kwargs = self.connector.send_request.call_args.kwargs
        body = b"".join(kwargs["data"])
        _, payload = multipart_payload(body, kwargs["headers"]["Content-Type"])
        self.assertEqual(payload, b"")
        self.assertFalse(source.closed)

    def test_invalid_path_is_rejected_before_reading_stream(self):
        source = BoundedReader(b"payload")

        with self.assertRaisesRegex(ValueError, "escapes the sandbox root"):
            self.filesystem.write("../escape", source)

        self.assertEqual(source.read_sizes, [])
        self.connector.send_request.assert_not_called()

    def test_text_stream_is_rejected(self):
        with self.assertRaisesRegex(TypeError, "binary mode"):
            self.filesystem.write("file.txt", io.StringIO("content"))

        self.connector.send_request.assert_not_called()

    @patch("k8s_agent_sandbox.files.filesystem.trace.get_current_span")
    def test_stream_tracing_omits_unknown_size(self, get_current_span):
        span = get_current_span.return_value
        span.is_recording.return_value = True
        source = io.BytesIO(b"payload")

        self.filesystem.write("file.bin", source)

        span.set_attribute.assert_any_call("sandbox.file.path", "file.bin")
        size_calls = [
            call
            for call in span.set_attribute.call_args_list
            if call.args[0] == "sandbox.file.size"
        ]
        self.assertEqual(size_calls, [])
        self.assertEqual(source.tell(), 0)

    @patch("k8s_agent_sandbox.files.filesystem.trace.get_current_span")
    def test_string_tracing_uses_utf8_byte_size(self, get_current_span):
        span = get_current_span.return_value
        span.is_recording.return_value = True

        self.filesystem.write("unicode.txt", "你好")

        span.set_attribute.assert_any_call("sandbox.file.size", 6)


class TestAsyncFilesystemStreamingWrite(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.connector = MagicMock()
        self.connector.send_request = AsyncMock()
        self.connector.is_sandboxd.return_value = False
        self.filesystem = AsyncFilesystem(
            self.connector, MagicMock(), trace_service_name="test"
        )

    async def test_legacy_streams_from_current_position_with_bounded_reads(self):
        source = BoundedReader(b"skip-async-payload")
        source.seek(5)

        await self.filesystem.write("data/file.bin", source)

        kwargs = self.connector.send_request.call_args.kwargs
        self.assertNotIn("files", kwargs)
        self.assertTrue(kwargs["_disable_retries"])
        wire_body = b"".join([chunk async for chunk in kwargs["content"]])
        headers, payload = multipart_payload(
            wire_body, kwargs["headers"]["Content-Type"]
        )

        self.assertIn(b'filename="data/file.bin"', headers)
        self.assertEqual(payload, b"async-payload")
        self.assertTrue(source.read_sizes)
        self.assertTrue(all(0 < size <= 64 * 1024 for size in source.read_sizes))
        self.assertFalse(source.closed)

    async def test_text_stream_is_rejected(self):
        with self.assertRaisesRegex(TypeError, "binary mode"):
            await self.filesystem.write("file.txt", io.StringIO("content"))

        self.connector.send_request.assert_not_awaited()

    @patch("k8s_agent_sandbox.files.async_filesystem.trace.get_current_span")
    async def test_stream_tracing_omits_unknown_size(self, get_current_span):
        span = get_current_span.return_value
        span.is_recording.return_value = True
        source = io.BytesIO(b"payload")

        await self.filesystem.write("file.bin", source)

        span.set_attribute.assert_any_call("sandbox.file.path", "file.bin")
        size_calls = [
            call
            for call in span.set_attribute.call_args_list
            if call.args[0] == "sandbox.file.size"
        ]
        self.assertEqual(size_calls, [])
        self.assertEqual(source.tell(), 0)

    @patch("k8s_agent_sandbox.files.async_filesystem.trace.get_current_span")
    async def test_string_tracing_uses_utf8_byte_size(self, get_current_span):
        span = get_current_span.return_value
        span.is_recording.return_value = True

        await self.filesystem.write("unicode.txt", "你好")

        span.set_attribute.assert_any_call("sandbox.file.size", 6)

class TestFilesystemStreamingRead(unittest.TestCase):
    def setUp(self):
        self.connector = MagicMock()
        self.connector.is_sandboxd.return_value = False
        self.filesystem = Filesystem(
            self.connector, MagicMock(), trace_service_name="test"
        )

    def test_read_enforces_configured_limit(self):
        filesystem = Filesystem(
            self.connector, MagicMock(), "test",
            file_config=SandboxFileConfig(max_download_size=4),
        )
        self.connector.is_sandboxd.return_value = True
        for content, declared_size, encoding in (
            (b"", None, "identity"), (b"abcd", None, "identity"),
            (b"abcde", None, "identity"), (b"abcde", 5, "identity"),
            (b"abcde", 1, "identity"), (b"abcd", 24, "gzip"), (b"abcde", 25, "gzip"),
        ):
            with self.subTest(content=content, declared_size=declared_size, encoding=encoding):
                response = streaming_response([content[:2], content[2:]], declared_size)
                response.headers["Content-Encoding"] = encoding
                self.connector.send_request.return_value = response
                if len(content) > 4:
                    with self.assertRaises(SandboxResponseTooLargeError):
                        filesystem.read("file.bin")
                else:
                    self.assertEqual(filesystem.read("file.bin"), content)
                self.assertTrue(self.connector.send_request.call_args.kwargs["stream"])
                response.close.assert_called_once_with()

    def test_read_to_uses_stricter_limit_and_stops_consuming(self):
        filesystem = Filesystem(
            self.connector, MagicMock(), "test",
            file_config=SandboxFileConfig(max_download_size=4),
        )
        for max_bytes, expected in ((None, b"abcd"), (6, b"abcd"), (2, b"ab"), (0, b"")):
            with self.subTest(max_bytes=max_bytes):
                response = streaming_response([b"abcdef", b"not consumed"])
                self.connector.send_request.return_value = response
                destination = io.BytesIO()
                with self.assertRaises(SandboxResponseTooLargeError):
                    filesystem.read_to("file.bin", destination, max_bytes=max_bytes)
                self.assertEqual(destination.getvalue(), expected)
                self.assertFalse(destination.closed)
                self.assertEqual(next(response.iter_content.return_value), b"not consumed")
                response.close.assert_called_once_with()

    def test_file_config_rejects_invalid_limits(self):
        self.assertIsNone(SandboxFileConfig().max_download_size)
        for value in (0, -1, True, 1.5, "10"):
            with self.subTest(value=value), self.assertRaises(ValueError):
                SandboxFileConfig(max_download_size=value)

    @patch("k8s_agent_sandbox.sandbox_client.K8sHelper")
    def test_client_limit_survives_reattach(self, helper_class):
        helper = helper_class.return_value
        helper.resolve_sandbox_name.return_value = "sandbox"
        helper.get_sandbox.return_value = {"metadata": {}}
        client = SandboxClient(file_config=SandboxFileConfig(max_download_size=4))
        with patch.object(client, "_create_claim", return_value={}), \
             patch.object(client, "_wait_for_claim_ready", return_value="sandbox"):
            sandbox = client.create_sandbox("pool")
        claim_name = sandbox.claim_name
        for attempt in range(2):
            if attempt:
                sandbox = client.get_sandbox(claim_name)
            response = streaming_response([b"oversized"])
            try:
                with patch.object(sandbox.connector, "send_request", return_value=response):
                    with self.assertRaises(SandboxResponseTooLargeError):
                        sandbox.files.read("file.bin")
                response.close.assert_called_once_with()
            finally:
                sandbox.close_connection()

    def test_read_to_streams_chunks_and_handles_partial_writes(self):
        chunks = [b"a" * (64 * 1024), b"b" * (64 * 1024)]
        response = streaming_response(chunks)
        self.connector.send_request.return_value = response
        destination = PartialWriter(max_write=8192)

        written = self.filesystem.read_to("dir/file.bin", destination)

        self.assertEqual(written, 128 * 1024)
        self.assertEqual(destination.content, b"".join(chunks))
        self.assertFalse(destination.closed)
        response.close.assert_called_once_with()
        self.connector.send_request.assert_called_once_with(
            "GET", "download/dir%2Ffile.bin", timeout=60, stream=True
        )

    def test_read_to_supports_sandboxd(self):
        self.connector.is_sandboxd.return_value = True
        response = streaming_response([b"sandboxd"])
        self.connector.send_request.return_value = response
        destination = io.BytesIO()

        written = self.filesystem.read_to("dir/file.bin", destination)

        self.assertEqual(written, 8)
        self.assertEqual(destination.getvalue(), b"sandboxd")
        self.connector.send_request.assert_called_once_with(
            "GET", "v1/files/dir/file.bin?type=file", timeout=60, stream=True
        )

    def test_read_to_invalidates_sandboxd_after_stream_transport_failure(self):
        self.connector.is_sandboxd.return_value = True
        response = streaming_response([])
        transport_token = object()
        response._sandboxd_transport_token = transport_token

        def broken_stream():
            yield b"partial"
            raise requests.exceptions.ChunkedEncodingError("connection lost")

        response.iter_content.return_value = broken_stream()
        self.connector.send_request.return_value = response
        destination = io.BytesIO()

        with self.assertRaises(requests.exceptions.ChunkedEncodingError):
            self.filesystem.read_to("file.bin", destination)

        self.assertEqual(destination.getvalue(), b"partial")
        self.connector.invalidate_sandboxd_transport.assert_called_once_with(
            None, transport_token=transport_token
        )
        response.close.assert_called_once_with()

    def test_router_refreshes_pod_ip_after_stream_transport_failure(self):
        get_pod_ip = MagicMock(side_effect=["10.0.0.8", "10.0.0.9"])
        connector = SandboxConnector(
            "sandbox", "default", SandboxdRouterTunnelConnectionConfig(pod_ip_routing=True),
            MagicMock(), get_pod_ip=get_pod_ip,
        )
        connector.connect = MagicMock(return_value="http://router:8080")
        connector.strategy.verify_connection = MagicMock()
        response = requests.Response()
        response.status_code = 200

        def broken_stream(*, chunk_size):
            yield b"partial"
            raise requests.exceptions.ChunkedEncodingError("connection lost")

        response.iter_content = broken_stream
        response.close = MagicMock()
        connector.session.request = MagicMock(return_value=response)
        filesystem = Filesystem(connector, None, "test")
        try:
            with self.assertRaises(requests.exceptions.ChunkedEncodingError):
                filesystem.read_to("file.bin", io.BytesIO())

            connector.send_request("GET", "v1/health")

            headers = connector.session.request.call_args.kwargs["headers"]
            self.assertEqual(headers["X-Sandbox-Pod-IP"], "10.0.0.9")
            self.assertEqual(get_pod_ip.call_count, 2)
            response.close.assert_called_once_with()
        finally:
            connector.close()

    def test_read_to_rejects_non_success_status(self):
        response = streaming_response([b"error"])
        response.status_code = 300
        self.connector.send_request.return_value = response
        destination = io.BytesIO()

        with self.assertRaises(SandboxRequestError) as ctx:
            self.filesystem.read_to("file.bin", destination)

        self.assertEqual(ctx.exception.status_code, 300)
        self.assertEqual(destination.getvalue(), b"")
        response.close.assert_called_once_with()

    def test_read_to_enforces_unknown_length_limit_while_streaming(self):
        response = streaming_response([b"abc", b"def"])
        self.connector.send_request.return_value = response
        destination = io.BytesIO()

        with self.assertRaisesRegex(RuntimeError, "exceeds limit"):
            self.filesystem.read_to("file.bin", destination, max_bytes=4)

        self.assertEqual(destination.getvalue(), b"abcd")
        response.close.assert_called_once_with()

    def test_read_to_rejects_declared_oversize_before_writing(self):
        response = streaming_response([b"ignored"], content_length=7)
        self.connector.send_request.return_value = response
        destination = io.BytesIO()

        with self.assertRaisesRegex(RuntimeError, "exceeds limit"):
            self.filesystem.read_to("file.bin", destination, max_bytes=6)

        self.assertEqual(destination.getvalue(), b"")
        response.close.assert_called_once_with()

    def test_read_to_closes_response_after_destination_error(self):
        response = streaming_response([b"content"])
        self.connector.send_request.return_value = response

        with self.assertRaisesRegex(OSError, "destination failed"):
            self.filesystem.read_to("file.bin", FailingWriter())

        response.close.assert_called_once_with()

    def test_read_to_rejects_invalid_destination_and_limit(self):
        with self.assertRaisesRegex(TypeError, "write"):
            self.filesystem.read_to("file.bin", None)
        with self.assertRaisesRegex(ValueError, "max_bytes"):
            self.filesystem.read_to("file.bin", io.BytesIO(), max_bytes=-1)
        for invalid_limit in (1.5, True, "10"):
            with self.subTest(max_bytes=invalid_limit):
                with self.assertRaisesRegex(ValueError, "integer"):
                    self.filesystem.read_to(
                        "file.bin", io.BytesIO(), max_bytes=invalid_limit
                    )
        self.connector.send_request.assert_not_called()


class TestAsyncFilesystemStreamingRead(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.connector = MagicMock()
        self.connector.send_request = AsyncMock()
        self.connector.invalidate_sandboxd_transport = AsyncMock()
        self.connector.is_sandboxd.return_value = False
        self.filesystem = AsyncFilesystem(
            self.connector, MagicMock(), trace_service_name="test"
        )

    async def test_read_enforces_configured_limit(self):
        filesystem = AsyncFilesystem(
            self.connector, MagicMock(), "test",
            file_config=SandboxFileConfig(max_download_size=4),
        )
        self.connector.is_sandboxd.return_value = True
        for content, declared_size, encoding in (
            (b"", None, "identity"), (b"abcd", None, "identity"),
            (b"abcde", None, "identity"), (b"abcde", 5, "identity"),
            (b"abcde", 1, "identity"), (b"abcd", 24, "gzip"), (b"abcde", 25, "gzip"),
        ):
            with self.subTest(content=content, declared_size=declared_size, encoding=encoding):
                response = async_streaming_response([content[:2], content[2:]], declared_size)
                response.headers["Content-Encoding"] = encoding
                self.connector.send_request.return_value = response
                if len(content) > 4:
                    with self.assertRaises(SandboxResponseTooLargeError):
                        await filesystem.read("file.bin")
                else:
                    self.assertEqual(await filesystem.read("file.bin"), content)
                self.assertTrue(self.connector.send_request.call_args.kwargs["stream"])
                response.aclose.assert_awaited_once_with()

    async def test_read_to_uses_stricter_limit_and_stops_consuming(self):
        filesystem = AsyncFilesystem(
            self.connector, MagicMock(), "test",
            file_config=SandboxFileConfig(max_download_size=4),
        )
        for max_bytes, expected in ((None, b"abcd"), (6, b"abcd"), (2, b"ab"), (0, b"")):
            with self.subTest(max_bytes=max_bytes):
                chunks = iter([b"abcdef", b"not consumed"])
                response = async_streaming_response(chunks)
                self.connector.send_request.return_value = response
                destination = AsyncPartialWriter(max_write=2)
                with self.assertRaises(SandboxResponseTooLargeError):
                    await filesystem.read_to("file.bin", destination, max_bytes=max_bytes)
                self.assertEqual(destination.content, expected)
                self.assertFalse(destination.closed)
                self.assertEqual(next(chunks), b"not consumed")
                response.aclose.assert_awaited_once_with()

    async def test_bounded_read_closes_response_when_cancelled(self):
        filesystem = AsyncFilesystem(
            self.connector, MagicMock(), "test",
            file_config=SandboxFileConfig(max_download_size=4),
        )
        response = async_streaming_response([])

        async def cancelled_stream(*, chunk_size):
            yield b"ab"
            raise asyncio.CancelledError

        response.aiter_bytes = cancelled_stream
        self.connector.send_request.return_value = response
        with self.assertRaises(asyncio.CancelledError):
            await filesystem.read("file.bin")
        response.aclose.assert_awaited_once_with()

    @patch("k8s_agent_sandbox.async_sandbox_client.AsyncK8sHelper")
    async def test_client_limit_survives_reattach(self, helper_class):
        helper = helper_class.return_value = AsyncMock()
        helper.resolve_sandbox_name.return_value = "sandbox"
        helper.get_sandbox.return_value = {"metadata": {}}
        client = AsyncSandboxClient(
            connection_config=SandboxDirectConnectionConfig(api_url="http://unused"),
            file_config=SandboxFileConfig(max_download_size=4), cleanup=False,
        )
        try:
            with patch.object(client, "_create_claim", new=AsyncMock(return_value={})), \
                 patch.object(client, "_wait_for_claim_ready", new=AsyncMock(return_value="sandbox")):
                sandbox = await client.create_sandbox("pool")
            claim_name = sandbox.claim_name
            for attempt in range(2):
                if attempt:
                    sandbox = await client.get_sandbox(claim_name)
                response = async_streaming_response([b"oversized"])
                with patch.object(sandbox.connector, "send_request", new=AsyncMock(return_value=response)):
                    with self.assertRaises(SandboxResponseTooLargeError):
                        await sandbox.files.read("file.bin")
                response.aclose.assert_awaited_once_with()
                await sandbox.close_connection()
        finally:
            await client.close()

    async def test_read_to_streams_chunks_and_handles_partial_writes(self):
        chunks = [b"a" * (64 * 1024), b"b" * (64 * 1024)]
        response = async_streaming_response(chunks)
        self.connector.send_request.return_value = response
        destination = AsyncPartialWriter(max_write=8192)

        written = await self.filesystem.read_to("dir/file.bin", destination)

        self.assertEqual(written, 128 * 1024)
        self.assertEqual(destination.content, b"".join(chunks))
        self.assertFalse(destination.closed)
        response.aclose.assert_awaited_once_with()
        self.connector.send_request.assert_awaited_once_with(
            "GET", "download/dir%2Ffile.bin", timeout=60, stream=True
        )

    async def test_read_to_supports_sandboxd(self):
        self.connector.is_sandboxd.return_value = True
        response = async_streaming_response([b"sandboxd"])
        self.connector.send_request.return_value = response
        destination = AsyncPartialWriter(max_write=10)

        written = await self.filesystem.read_to("dir/file.bin", destination)

        self.assertEqual(written, 8)
        self.assertEqual(destination.content, b"sandboxd")
        self.connector.send_request.assert_awaited_once_with(
            "GET", "v1/files/dir/file.bin?type=file", timeout=60, stream=True
        )

    async def test_read_to_rejects_non_success_status(self):
        response = async_streaming_response([b"error"])
        response.status_code = 300
        self.connector.send_request.return_value = response
        destination = AsyncPartialWriter(max_write=10)
        with self.assertRaises(SandboxRequestError) as ctx:
            await self.filesystem.read_to("file.bin", destination)
        self.assertEqual(ctx.exception.status_code, 300)
        self.assertEqual(destination.content, b"")
        response.aclose.assert_awaited_once_with()

    async def test_read_to_invalidates_sandboxd_after_stream_transport_failure(self):
        self.connector.is_sandboxd.return_value = True
        response = async_streaming_response([])
        transport_token = object()
        response.extensions = {"sandboxd_transport_token": transport_token}

        async def broken_stream(*, chunk_size: int):
            del chunk_size
            yield b"partial"
            raise httpx.ReadError("connection lost")

        response.aiter_bytes = broken_stream
        self.connector.send_request.return_value = response
        destination = AsyncPartialWriter(max_write=10)

        with self.assertRaises(httpx.ReadError):
            await self.filesystem.read_to("file.bin", destination)

        self.assertEqual(destination.content, b"partial")
        self.connector.invalidate_sandboxd_transport.assert_awaited_once_with(
            None, transport_token=transport_token
        )
        response.aclose.assert_awaited_once_with()

    async def test_router_refreshes_pod_ip_after_stream_transport_failure(self):
        get_pod_ip = AsyncMock(side_effect=["10.0.0.8", "10.0.0.9"])
        connector = AsyncSandboxConnector(
            "sandbox", "default", SandboxdRouterTunnelConnectionConfig(pod_ip_routing=True),
            MagicMock(), get_pod_ip=get_pod_ip,
        )
        connector._resolve_base_url = AsyncMock(return_value="http://router:8080")
        response = async_streaming_response([])
        response.is_redirect = False
        response.extensions = {}

        async def broken_stream(*, chunk_size):
            yield b"partial"
            raise httpx.ReadError("connection lost")

        response.aiter_bytes = broken_stream
        connector.client.send = AsyncMock(return_value=response)
        connector.client.request = AsyncMock(return_value=response)
        filesystem = AsyncFilesystem(connector, None, "test")
        try:
            with self.assertRaises(httpx.ReadError):
                await filesystem.read_to("file.bin", AsyncPartialWriter(max_write=10))

            await connector.send_request("GET", "v1/health")

            headers = connector.client.request.call_args.kwargs["headers"]
            self.assertEqual(headers["X-Sandbox-Pod-IP"], "10.0.0.9")
            self.assertEqual(get_pod_ip.await_count, 2)
            response.aclose.assert_awaited_once_with()
        finally:
            await connector.close()

    async def test_read_to_enforces_unknown_length_limit_while_streaming(self):
        response = async_streaming_response([b"abc", b"def"])
        self.connector.send_request.return_value = response
        destination = AsyncPartialWriter(max_write=10)

        with self.assertRaisesRegex(RuntimeError, "exceeds limit"):
            await self.filesystem.read_to("file.bin", destination, max_bytes=4)

        self.assertEqual(destination.content, b"abcd")
        response.aclose.assert_awaited_once_with()

    async def test_read_to_closes_response_when_cancelled(self):
        response = async_streaming_response([b"content"])
        self.connector.send_request.return_value = response
        destination = MagicMock()
        destination.write = AsyncMock(side_effect=asyncio.CancelledError)

        with self.assertRaises(asyncio.CancelledError):
            await self.filesystem.read_to("file.bin", destination)

        response.aclose.assert_awaited_once_with()

    async def test_read_to_closes_response_after_destination_error(self):
        response = async_streaming_response([b"content"])
        self.connector.send_request.return_value = response

        with self.assertRaisesRegex(OSError, "destination failed"):
            await self.filesystem.read_to("file.bin", AsyncFailingWriter())

        response.aclose.assert_awaited_once_with()

    async def test_read_to_rejects_declared_oversize_before_writing(self):
        response = async_streaming_response([b"ignored"], content_length=7)
        self.connector.send_request.return_value = response
        destination = AsyncPartialWriter(max_write=10)

        with self.assertRaisesRegex(RuntimeError, "exceeds limit"):
            await self.filesystem.read_to("file.bin", destination, max_bytes=6)

        self.assertEqual(destination.content, b"")
        response.aclose.assert_awaited_once_with()

    async def test_read_to_rejects_invalid_destination_and_limit(self):
        with self.assertRaisesRegex(TypeError, "write"):
            await self.filesystem.read_to("file.bin", None)
        with self.assertRaisesRegex(ValueError, "max_bytes"):
            await self.filesystem.read_to(
                "file.bin", AsyncPartialWriter(max_write=10), max_bytes=-1
            )
        for invalid_limit in (1.5, True, "10"):
            with self.subTest(max_bytes=invalid_limit):
                with self.assertRaisesRegex(ValueError, "integer"):
                    await self.filesystem.read_to(
                        "file.bin",
                        AsyncPartialWriter(max_write=10),
                        max_bytes=invalid_limit,
                    )
        self.connector.send_request.assert_not_awaited()

if __name__ == '__main__':
    unittest.main()
