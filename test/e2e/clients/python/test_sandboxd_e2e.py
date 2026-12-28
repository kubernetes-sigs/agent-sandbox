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

"""E2E tests for the Python SDK against a real sandboxd runtime.

What needs a cluster here is the Pod tunnel that
SandboxdPodTunnelConnectionConfig opens: whether REST and gRPC calls reach the
same running Pod, whether a long-lived stream and a multi-megabyte body survive
the port-forward, and whether a fresh client can find a live Pod and tunnel to
it again.

Each client gets one journey, because AsyncSandboxClient is a separate
implementation rather than a wrapper around the sync one. The async journey runs
on a zero-replica pool so that its readiness wait is covered as well. The sync
readiness wait needs no cold pool here, because test_e2e_python_sdk.py already
drives it against one.
"""

import asyncio
import hashlib
import io
import os
import signal as sig

from k8s_agent_sandbox import AsyncSandboxClient, SandboxClient
from k8s_agent_sandbox.models import (
    ProcessExitEvent,
    ProcessOutputEvent,
    SandboxdPodTunnelConnectionConfig,
)


def sandboxd_client():
    return SandboxClient(connection_config=SandboxdPodTunnelConnectionConfig())


def assert_round_trip(sandbox, path, size):
    """Stream `size` random bytes to `path` and back, then compare."""
    data = os.urandom(size)
    # A file object switches the SDK to a chunked upload.
    sandbox.files.write(path, io.BytesIO(data), timeout=120)

    buffer = io.BytesIO()
    sandbox.files.read_to(path, buffer, timeout=120)
    assert hashlib.sha256(buffer.getvalue()).hexdigest() == (
        hashlib.sha256(data).hexdigest()
    )


def assert_streaming_exec_ends_on_a_signal(sandbox):
    """Read a process's output as it streams, then stop it with a signal.

    Unary calls cannot show that the tunnel holds a server stream open, or that
    a signal sent over the same channel reaches the process on the other end.
    """
    with sandbox.commands.start("printf ready; sleep 30") as handle:
        events = handle.events()

        first = next(events)
        assert isinstance(first, ProcessOutputEvent)
        assert first.type == "stdout"
        assert first.data == b"ready"

        handle.signal(sig.SIGTERM)
        remaining = list(events)
        assert [type(event) for event in remaining] == [ProcessExitEvent]
        # sandboxd reports 128+n when signal n kills a process, so this exit
        # code is what separates a signal that arrived from a sleep that merely
        # ran out.
        assert remaining[0].exit_code == 128 + sig.SIGTERM


def assert_reattach(sandbox, namespace):
    """Re-attach with a fresh client and read back what the journey wrote."""
    # close_connection() drops only the local tunnel. The SandboxClaim and its
    # Pod keep running, as when an agent process restarts while its sandbox
    # stays up.
    sandbox.close_connection()

    with sandboxd_client() as fresh_client:
        reattached = fresh_client.get_sandbox(sandbox.claim_name, namespace=namespace)
        assert reattached.files.read("via-rest.txt") == b"written via REST\n"
        assert reattached.commands.run("echo 'reattached ok'").exit_code == 0


def test_sandboxd_journey(temp_namespace, sandboxd_warmpool):
    """One pass through everything the Pod tunnel has to carry."""
    with sandboxd_client() as client:
        sandbox = client.create_sandbox(
            warmpool=sandboxd_warmpool, namespace=temp_namespace
        )

        # REST and gRPC are different ports on the same Pod, so write through
        # one and read back through the other.
        sandbox.files.write("via-rest.txt", "written via REST\n")
        cat = sandbox.commands.run("cat via-rest.txt")
        assert cat.exit_code == 0
        assert cat.stdout == "written via REST\n"

        assert_streaming_exec_ends_on_a_signal(sandbox)
        assert_round_trip(sandbox, "stream-roundtrip.bin", 4 * 1024 * 1024)
        assert_reattach(sandbox, temp_namespace)


class _AsyncBuffer:
    """Collect bytes from the async read_to(), which awaits each write."""

    def __init__(self):
        self.buffer = io.BytesIO()

    async def write(self, content):
        return self.buffer.write(content)


def async_sandboxd_client():
    return AsyncSandboxClient(connection_config=SandboxdPodTunnelConnectionConfig())


async def assert_async_round_trip(sandbox, path, size):
    """Async counterpart of assert_round_trip."""
    data = os.urandom(size)
    await sandbox.files.write(path, io.BytesIO(data), timeout=120)

    destination = _AsyncBuffer()
    await sandbox.files.read_to(path, destination, timeout=120)
    assert hashlib.sha256(destination.buffer.getvalue()).hexdigest() == (
        hashlib.sha256(data).hexdigest()
    )


async def assert_async_streaming_exec_ends_on_a_signal(sandbox):
    """Async counterpart of assert_streaming_exec_ends_on_a_signal."""
    async with await sandbox.commands.start("printf ready; sleep 30") as handle:
        events = handle.events()

        first = await anext(events)
        assert isinstance(first, ProcessOutputEvent)
        assert first.type == "stdout"
        assert first.data == b"ready"

        await handle.signal(sig.SIGTERM)
        remaining = [event async for event in events]
        assert [type(event) for event in remaining] == [ProcessExitEvent]
        assert remaining[0].exit_code == 128 + sig.SIGTERM


async def assert_async_reattach(sandbox, namespace):
    """Async counterpart of assert_reattach."""
    await sandbox.close_connection()

    async with async_sandboxd_client() as fresh_client:
        reattached = await fresh_client.get_sandbox(
            sandbox.claim_name, namespace=namespace
        )
        assert await reattached.files.read("via-rest.txt") == b"written via REST\n"
        result = await reattached.commands.run("echo 'reattached ok'")
        assert result.exit_code == 0


def test_sandboxd_async_journey(temp_namespace, sandboxd_coldpool):
    """The async client's pass through the Pod tunnel, from a zero-replica pool."""

    async def scenario():
        async with async_sandboxd_client() as client:
            sandbox = await client.create_sandbox(
                warmpool=sandboxd_coldpool, namespace=temp_namespace
            )

            await sandbox.files.write("via-rest.txt", "written via REST\n")
            cat = await sandbox.commands.run("cat via-rest.txt")
            assert cat.exit_code == 0
            assert cat.stdout == "written via REST\n"

            await assert_async_streaming_exec_ends_on_a_signal(sandbox)
            await assert_async_round_trip(
                sandbox, "async-roundtrip.bin", 4 * 1024 * 1024
            )
            await assert_async_reattach(sandbox, temp_namespace)

    asyncio.run(scenario())
