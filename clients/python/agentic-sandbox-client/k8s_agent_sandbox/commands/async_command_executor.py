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
import asyncio
from typing import Any, cast

"""Non-blocking command execution for legacy and sandboxd runtimes."""

from k8s_agent_sandbox.async_connector import AsyncSandboxConnector
from k8s_agent_sandbox.commands._process_handle import AsyncProcessHandle
from k8s_agent_sandbox.commands.command_executor import (
    _COMMAND_TIMEOUT_MARGIN_SECONDS,
    StdoutRetention,
    _check_process_options,
    _check_stdout_limit,
    _execute_request,
    _extract_executable,
    _falls_back_to_execute,
    _limited_execution_result,
    _limits_request,
    _process_config,
)
from k8s_agent_sandbox.models import ExecutionResult, PtySize
from k8s_agent_sandbox.trace_manager import async_trace_span, trace


class AsyncCommandExecutor:
    """Run commands through legacy HTTP or sandboxd's gRPC service."""

    def __init__(
        self, connector: AsyncSandboxConnector, tracer: Any, trace_service_name: str
    ) -> None:
        self.connector = connector
        self.tracer = tracer
        self.trace_service_name = trace_service_name

    @async_trace_span("run")
    async def run(
        self,
        command: str,
        timeout: int = 60,
        command_timeout: float | None = None,
        *,
        env: dict[str, str] | None = None,
        cwd: str | None = None,
        stdout_limit_bytes: int | None = None,
        stdout_retention: StdoutRetention = "head",
    ) -> ExecutionResult:
        """Run a shell command and return its output and exit code.

        Args:
            command: The shell command to run in the sandbox.
            timeout: Seconds to wait for the sandbox to respond.
            command_timeout: Optional limit, in seconds, on how long the command
                itself may run. The sandbox kills the command when it is
                exceeded, and the read timeout is extended past it so the
                result still arrives. Both runtimes report this as an
                ExecutionResult with exit code 124, ``timed_out`` set, and the
                output written before the limit. Legacy runtimes that predate
                the field ignore the limit. sandboxd versions without
                ExecuteWithLimits (v1.0.9 and earlier) enforce it as the gRPC
                deadline instead and do not return that output. Through the
                sandbox router a legacy runtime request is also bounded by the
                router's ``--proxy-timeout`` (180s by default), so a longer
                ``command_timeout`` ends in a 502/504 from the router instead
                of a ``timed_out`` result.
            env: Extra environment variables for the command, overriding the
                sandbox's own. Only the sandboxd runtime supports it; the
                legacy runtime raises NotImplementedError.
            cwd: Working directory for the command, confined to the sandbox
                root. Only the sandboxd runtime supports it; the legacy
                runtime raises NotImplementedError.
            stdout_limit_bytes: Optional cap on the stdout bytes returned.
                ``stdout_retention`` picks which bytes are kept, and
                ``stdout_truncated`` is set when output was dropped. Only
                sandboxd versions with ExecuteWithLimits support it; the legacy
                runtime and older sandboxd versions raise NotImplementedError.
            stdout_retention: Which stdout bytes to keep past the limit: the
                first (``"head"``), the last (``"tail"``), or half of each end
                (``"head_and_tail"``). sandboxd applies the same retention to
                stderr under its deployment stderr cap. Needs
                ``stdout_limit_bytes``. Older sandboxd versions raise
                NotImplementedError for the last two, after the command ran.
        """
        sandboxd = self.connector.is_sandboxd()
        _check_process_options(env, cwd, sandboxd)
        _check_stdout_limit(stdout_limit_bytes, stdout_retention, sandboxd)
        span = trace.get_current_span()
        if span.is_recording():
            executable = _extract_executable(command)
            span.set_attribute("sandbox.command.executable", executable)

        if sandboxd:
            result = await self._run_sandboxd(
                command,
                timeout,
                command_timeout,
                env=env,
                cwd=cwd,
                stdout_limit_bytes=stdout_limit_bytes,
                stdout_retention=stdout_retention,
            )
            if span.is_recording():
                span.set_attribute("sandbox.exit_code", result.exit_code)
            return result

        payload, read_timeout = _execute_request(command, timeout, command_timeout)
        response = await self.connector.send_request(
            "POST", "execute", json=payload, timeout=read_timeout
        )

        try:
            response_data = response.json()
        except ValueError as e:
            raise RuntimeError(
                f"Failed to decode JSON response from sandbox: {response.text}"
            ) from e
        try:
            result = ExecutionResult(**response_data)
        except Exception as e:
            raise RuntimeError(
                f"Server returned invalid execution result format: {response_data}"
            ) from e

        if span.is_recording():
            span.set_attribute("sandbox.exit_code", result.exit_code)
        return result

    async def _run_sandboxd(
        self,
        command: str,
        timeout: float,
        command_timeout: float | None = None,
        env: dict[str, str] | None = None,
        cwd: str | None = None,
        stdout_limit_bytes: int | None = None,
        stdout_retention: StdoutRetention = "head",
    ) -> ExecutionResult:
        """Execute through sandboxd while preserving the shell-string API.

        With command_timeout, an exceeded limit is returned as a timed-out
        ExecutionResult instead of raising. With stdout_limit_bytes, output
        past the limit is dropped and flagged on the result.
        """
        try:
            import grpc
            from k8s_agent_sandbox.commands._process_stubs import (
                process_pb2,
                process_pb2_grpc,
            )
        except ImportError as e:
            raise ImportError(
                "the sandboxd runtime requires gRPC support; install the "
                "'grpc' extra: pip install k8s-agent-sandbox[grpc]"
            ) from e

        await self.connector.connect()
        channel = await self.connector.grpc_channel()
        stub = process_pb2_grpc.ProcessServiceStub(channel)
        config = _process_config(process_pb2, command, env, cwd)
        try:
            if command_timeout is not None or stdout_limit_bytes is not None:
                try:
                    response = await stub.ExecuteWithLimits(
                        _limits_request(
                            process_pb2,
                            config,
                            command_timeout,
                            stdout_limit_bytes,
                            stdout_retention,
                        ),
                        timeout=(
                            timeout
                            if command_timeout is None
                            else command_timeout + _COMMAND_TIMEOUT_MARGIN_SECONDS
                        ),
                    )
                    return _limited_execution_result(
                        process_pb2,
                        response,
                        command_timeout,
                        stdout_limited=stdout_limit_bytes is not None,
                        stdout_retention=stdout_retention,
                    )
                except grpc.RpcError as e:
                    rpc_error = cast("grpc.aio.AioRpcError", e)
                    if not _falls_back_to_execute(
                        grpc, rpc_error.code(), stdout_limit_bytes
                    ):
                        raise
                if command_timeout is not None:
                    timeout = command_timeout
            response = await stub.Execute(
                process_pb2.ExecuteRequest(config=config), timeout=timeout
            )
        except grpc.RpcError as e:
            rpc_error = cast("grpc.aio.AioRpcError", e)
            if (
                command_timeout is not None
                and rpc_error.code() == grpc.StatusCode.DEADLINE_EXCEEDED
            ):
                return ExecutionResult(
                    stderr=f"Command timed out after {command_timeout:g} seconds",
                    exit_code=124,
                    timed_out=True,
                )
            if rpc_error.code() == grpc.StatusCode.UNAVAILABLE:
                await self.connector.invalidate_sandboxd_transport(channel)
            raise RuntimeError(
                f"sandboxd process service failed ({rpc_error.code()}): {rpc_error.details()}"
            ) from e
        return ExecutionResult(
            stdout=response.stdout.decode("utf-8", errors="replace"),
            stderr=response.stderr.decode("utf-8", errors="replace"),
            exit_code=response.exit_code,
        )

    @async_trace_span("start")
    async def start(
        self,
        command: str,
        timeout: float = 60,
        *,
        env: dict[str, str] | None = None,
        cwd: str | None = None,
        pty: PtySize | None = None,
    ) -> AsyncProcessHandle:
        """Start a command and stream its output as it is produced.

        Async mirror of :meth:`CommandExecutor.start`, returning an
        :class:`AsyncProcessHandle` whose ``events()`` is an async iterator
        and whose ``signal()`` is awaitable.

        Only the sandboxd runtime implements ProcessService.Start; the legacy
        python-runtime raises ``NotImplementedError``.
        """
        sandboxd = self.connector.is_sandboxd()
        if not sandboxd:
            raise NotImplementedError(
                "commands.start() requires the sandboxd runtime; the legacy "
                "python-runtime does not expose a streaming exec endpoint"
            )
        _check_process_options(env, cwd, sandboxd)
        span = trace.get_current_span()
        if span.is_recording():
            span.set_attribute(
                "sandbox.command.executable", _extract_executable(command))

        try:
            import grpc
            from k8s_agent_sandbox.commands._process_stubs import (
                process_pb2,
                process_pb2_grpc,
            )
        except ImportError as e:
            raise ImportError(
                "the sandboxd runtime requires gRPC support; install the "
                "'grpc' extra: pip install k8s-agent-sandbox[grpc]"
            ) from e

        # Publish the selected sandboxd gRPC target before dialing, as
        # _run_sandboxd does: a direct Pod IP connection refreshes its target
        # for every command.
        await self.connector.connect()
        channel = await self.connector.grpc_channel()
        stub = process_pb2_grpc.ProcessServiceStub(channel)
        request = process_pb2.StartRequest(
            config=_process_config(process_pb2, command, env, cwd),
            pty=process_pb2.PTY(cols=pty.cols, rows=pty.rows) if pty else None,
        )
        # An aio streaming call reports failures on the first read, not on the
        # call itself, so both are covered by one handler.
        stream_call = stub.Start(request)
        try:
            return await asyncio.wait_for(
                AsyncProcessHandle.from_stream(stub, process_pb2, stream_call),
                timeout,
            )
        except asyncio.TimeoutError as e:
            raise TimeoutError(
                f"sandboxd did not report the process started within {timeout}s"
            ) from e
        except grpc.RpcError as e:
            rpc_error = cast("grpc.aio.AioRpcError", e)
            if rpc_error.code() == grpc.StatusCode.UNAVAILABLE:
                await self.connector.invalidate_sandboxd_transport(channel)
            raise RuntimeError(
                f"sandboxd Start failed ({rpc_error.code()}): {rpc_error.details()}"
            ) from e
