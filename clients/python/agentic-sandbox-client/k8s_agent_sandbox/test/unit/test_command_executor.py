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

"""Tests for synchronous and asynchronous command execution."""

import asyncio
import signal as sig
import threading
import sys
import unittest
from datetime import timedelta
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock, patch

from k8s_agent_sandbox.commands.command_executor import CommandExecutor, _extract_executable
from k8s_agent_sandbox.commands.async_command_executor import AsyncCommandExecutor
from k8s_agent_sandbox.exceptions import SandboxClosedError, SandboxError
from k8s_agent_sandbox.models import (
    ExecutionResult,
    ProcessExitEvent,
    ProcessOutputEvent,
    PtySize,
)



class FakeRpcError(Exception):
    def __init__(self, code, details=""):
        super().__init__(details)
        self._code = code
        self._details = details

    def code(self):
        return self._code

    def details(self):
        return self._details


class DeadlineRpcError(FakeRpcError):
    def __init__(self):
        super().__init__("DEADLINE_EXCEEDED", "Deadline Exceeded")


TIME_LIMIT_EXCEEDED = 2


def _limited_response(stdout=b"", stderr=b"", exit_code=0, reason=1, truncated=False):
    return SimpleNamespace(
        stdout=stdout,
        stderr=stderr,
        exit_code=exit_code,
        termination_reason=reason,
        stdout_truncated=truncated,
        stderr_truncated=False,
    )


def _grpc_modules(stub):
    return {
        "grpc": SimpleNamespace(
            RpcError=FakeRpcError,
            StatusCode=SimpleNamespace(
                UNAVAILABLE="UNAVAILABLE",
                DEADLINE_EXCEEDED="DEADLINE_EXCEEDED",
                UNIMPLEMENTED="UNIMPLEMENTED",
                INVALID_ARGUMENT="INVALID_ARGUMENT",
            ),
        ),
        "k8s_agent_sandbox.commands._process_stubs": SimpleNamespace(
            process_pb2=SimpleNamespace(
                ProcessConfig=MagicMock(),
                ExecuteRequest=MagicMock(),
                ExecuteWithLimitsRequest=MagicMock(),
                EXECUTE_TERMINATION_REASON_TIME_LIMIT_EXCEEDED=TIME_LIMIT_EXCEEDED,
            ),
            process_pb2_grpc=stub,
        ),
    }


class TestCommandExecutor(unittest.TestCase):

    def test_extract_executable(self):
        tests = [
            ("echo hello", "echo"),
            ("/usr/bin/python3 -c 'print()'", "python3"),
            ("API_KEY=secret_token TOKEN=xyz ./run.sh --arg", "run.sh"),
            ("  ", ""),
            ("", ""),
        ]
        for command, expected in tests:
            with self.subTest(command=command):
                self.assertEqual(_extract_executable(command), expected)

    @patch("k8s_agent_sandbox.commands.command_executor.trace")
    def test_sync_executor_logs_executable(self, mock_trace):
        mock_span = MagicMock()
        mock_span.is_recording.return_value = True
        mock_trace.get_current_span.return_value = mock_span

        mock_connector = MagicMock()
        mock_connector.is_sandboxd.return_value = False  # legacy HTTP execute path
        mock_response = MagicMock()
        mock_response.json.return_value = {
            "stdout": "hello",
            "stderr": "",
            "exit_code": 0
        }
        mock_connector.send_request.return_value = mock_response

        executor = CommandExecutor(mock_connector, MagicMock(), "sandbox-client")
        result = executor.run("API_KEY=123 /usr/bin/python3 my_script.py")

        mock_span.set_attribute.assert_any_call("sandbox.command.executable", "python3")
        mock_span.set_attribute.assert_any_call("sandbox.exit_code", 0)
        self.assertEqual(result.stdout, "hello")

    def _legacy_connector(self, response_data):
        connector = MagicMock()
        connector.is_sandboxd.return_value = False
        connector.send_request.return_value.json.return_value = response_data
        return connector

    def test_sync_run_without_command_timeout_sends_command_only(self):
        connector = self._legacy_connector({"stdout": "", "stderr": "", "exit_code": 0})

        result = CommandExecutor(connector, MagicMock(), "sandbox-client").run(
            "echo hello", timeout=30
        )

        connector.send_request.assert_called_once_with(
            "POST", "execute", json={"command": "echo hello"}, timeout=30
        )
        self.assertFalse(result.timed_out)

    def test_sync_run_sends_command_timeout_and_outlasts_it(self):
        connector = self._legacy_connector({
            "stdout": "partial",
            "stderr": "Command timed out after 5 seconds",
            "exit_code": 124,
            "timed_out": True,
        })

        result = CommandExecutor(connector, MagicMock(), "sandbox-client").run(
            "sleep 60", command_timeout=5
        )

        args, kwargs = connector.send_request.call_args
        self.assertEqual(args, ("POST", "execute"))
        self.assertEqual(kwargs["json"], {"command": "sleep 60", "timeout_seconds": 5})
        # The default 60s read timeout already outlasts the 5s command limit.
        self.assertEqual(kwargs["timeout"], 60)
        self.assertTrue(result.timed_out)
        self.assertEqual(result.exit_code, 124)
        self.assertEqual(result.stdout, "partial")

    def test_sync_run_extends_read_timeout_past_command_timeout(self):
        connector = self._legacy_connector({"stdout": "", "stderr": "", "exit_code": 0})

        CommandExecutor(connector, MagicMock(), "sandbox-client").run(
            "make build", timeout=60, command_timeout=600
        )

        self.assertGreater(connector.send_request.call_args.kwargs["timeout"], 600)

    def test_sync_sandboxd_passes_command_timeout(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = True
        executor = CommandExecutor(connector, MagicMock(), "sandbox-client")
        with patch.object(executor, "_run_sandboxd") as run_sandboxd:
            run_sandboxd.return_value = ExecutionResult(exit_code=0)
            executor.run("echo hello", timeout=60, command_timeout=5)

        run_sandboxd.assert_called_once_with(
            "echo hello", 60, 5, env=None, cwd=None)

    def test_sync_sandboxd_time_limit_returns_retained_output(self):
        stub = MagicMock()
        rpc = stub.ProcessServiceStub.return_value.ExecuteWithLimits
        rpc.return_value = _limited_response(
            stdout=b"before\n", stderr=b"warn", exit_code=137,
            reason=TIME_LIMIT_EXCEEDED)
        modules = _grpc_modules(stub)
        process_pb2 = modules["k8s_agent_sandbox.commands._process_stubs"].process_pb2
        with patch.dict(sys.modules, modules):
            executor = CommandExecutor(MagicMock(), MagicMock(), "sandbox-client")
            result = executor._run_sandboxd("echo before; sleep 5", 60, 1)

        process_pb2.ExecuteWithLimitsRequest.assert_called_once_with(
            config=process_pb2.ProcessConfig.return_value,
            time_limit=timedelta(seconds=1))
        self.assertEqual(rpc.call_args.kwargs["timeout"], 11)
        self.assertEqual(result, ExecutionResult(
            stdout="before\n",
            stderr="warn\nCommand timed out after 1 seconds",
            exit_code=124,
            timed_out=True,
        ))
        stub.ProcessServiceStub.return_value.Execute.assert_not_called()

    def test_sync_sandboxd_exited_under_time_limit_keeps_exit_code(self):
        stub = MagicMock()
        stub.ProcessServiceStub.return_value.ExecuteWithLimits.return_value = (
            _limited_response(stdout=b"out", stderr=b"err", exit_code=3))
        with patch.dict(sys.modules, _grpc_modules(stub)):
            executor = CommandExecutor(MagicMock(), MagicMock(), "sandbox-client")
            result = executor._run_sandboxd("make test", 60, 5)

        self.assertEqual(result, ExecutionResult(stdout="out", stderr="err", exit_code=3))

    def test_sync_sandboxd_rejected_limit_falls_back_to_execute_deadline(self):
        # UNIMPLEMENTED: sandboxd before ExecuteWithLimits. INVALID_ARGUMENT:
        # command_timeout above --execute-max-time-limit.
        for code in ("UNIMPLEMENTED", "INVALID_ARGUMENT"):
            with self.subTest(code=code):
                stub = MagicMock()
                service = stub.ProcessServiceStub.return_value
                service.ExecuteWithLimits.side_effect = FakeRpcError(code)
                service.Execute.return_value = MagicMock(
                    stdout=b"ok", stderr=b"", exit_code=0)
                with patch.dict(sys.modules, _grpc_modules(stub)):
                    executor = CommandExecutor(MagicMock(), MagicMock(), "sandbox-client")
                    result = executor._run_sandboxd("echo ok", 60, 5)

                service.ExecuteWithLimits.assert_called_once()
                service.Execute.assert_called_once()
                self.assertEqual(service.Execute.call_args.kwargs["timeout"], 5)
                self.assertEqual(result, ExecutionResult(stdout="ok", exit_code=0))

    def test_sync_sandboxd_truncated_output_raises(self):
        stub = MagicMock()
        stub.ProcessServiceStub.return_value.ExecuteWithLimits.return_value = (
            _limited_response(stdout=b"x" * 1024, truncated=True))
        with patch.dict(sys.modules, _grpc_modules(stub)):
            executor = CommandExecutor(MagicMock(), MagicMock(), "sandbox-client")
            with self.assertRaisesRegex(RuntimeError, "truncated"):
                executor._run_sandboxd("yes", 60, 5)

    def test_sync_sandboxd_truncated_output_at_time_limit_reports_timed_out(self):
        stub = MagicMock()
        stub.ProcessServiceStub.return_value.ExecuteWithLimits.return_value = (
            _limited_response(stdout=b"x" * 1024, exit_code=137,
                              reason=TIME_LIMIT_EXCEEDED, truncated=True))
        with patch.dict(sys.modules, _grpc_modules(stub)):
            executor = CommandExecutor(MagicMock(), MagicMock(), "sandbox-client")
            result = executor._run_sandboxd("yes", 60, 5)

        self.assertTrue(result.timed_out)
        self.assertEqual(result.exit_code, 124)

    def test_sync_sandboxd_unavailable_invalidates_without_replaying(self):
        class UnavailableRpcError(Exception):
            def code(self):
                return "UNAVAILABLE"

            def details(self):
                return "connection lost"

        connector = MagicMock()
        channel = MagicMock()
        connector.grpc_channel.return_value = channel
        stub = MagicMock()
        stub.ProcessServiceStub.return_value.Execute.side_effect = UnavailableRpcError()
        fake_grpc = SimpleNamespace(
            RpcError=UnavailableRpcError,
            StatusCode=SimpleNamespace(UNAVAILABLE="UNAVAILABLE"),
        )
        with patch.dict(
            sys.modules,
            {
                "grpc": fake_grpc,
                "k8s_agent_sandbox.commands._process_stubs": SimpleNamespace(
                    process_pb2=SimpleNamespace(
                        ProcessConfig=MagicMock(), ExecuteRequest=MagicMock()
                    ),
                    process_pb2_grpc=stub,
                ),
            },
        ):
            executor = CommandExecutor(connector, MagicMock(), "sandbox-client")
            with self.assertRaisesRegex(RuntimeError, "connection lost"):
                executor._run_sandboxd("echo hello", timeout=12)
        connector.invalidate_sandboxd_transport.assert_called_once_with(channel)
        stub.ProcessServiceStub.return_value.Execute.assert_called_once()


    def test_sync_sandboxd_passes_env_and_cwd_to_process_config(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = True
        stub = MagicMock()
        stub.ProcessServiceStub.return_value.Execute.return_value = MagicMock(
            stdout=b"", stderr=b"", exit_code=0)
        process_pb2 = SimpleNamespace(
            ProcessConfig=MagicMock(), ExecuteRequest=MagicMock())
        with patch.dict(sys.modules, {
            "grpc": SimpleNamespace(RpcError=Exception),
            "k8s_agent_sandbox.commands._process_stubs": SimpleNamespace(
                process_pb2=process_pb2, process_pb2_grpc=stub),
        }):
            executor = CommandExecutor(connector, MagicMock(), "sandbox-client")
            executor.run("pwd", env={"A": "1"}, cwd="work")

        process_pb2.ProcessConfig.assert_called_once_with(
            command=["/bin/sh", "-c", "pwd"], env_vars={"A": "1"}, cwd="work")

    def test_sync_legacy_runtime_rejects_env_and_cwd(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = False
        executor = CommandExecutor(connector, MagicMock(), "sandbox-client")
        for kwargs in ({"env": {"A": "1"}}, {"cwd": "work"}):
            with self.subTest(kwargs=kwargs):
                with self.assertRaisesRegex(NotImplementedError, "sandboxd"):
                    executor.run("true", **kwargs)
        connector.send_request.assert_not_called()

    def test_sync_sandboxd_rejects_invalid_env_key(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = True
        executor = CommandExecutor(connector, MagicMock(), "sandbox-client")
        for key in ("", "A=B"):
            with self.subTest(key=key):
                with self.assertRaisesRegex(ValueError, "invalid env key"):
                    executor.run("true", env={key: "1"})
        connector.connect.assert_not_called()

    def test_sync_sandboxd_deadline_with_command_timeout_reports_timed_out(self):
        connector = MagicMock()
        stub = MagicMock()
        stub.ProcessServiceStub.return_value.ExecuteWithLimits.side_effect = (
            DeadlineRpcError())
        with patch.dict(sys.modules, _grpc_modules(stub)):
            executor = CommandExecutor(connector, MagicMock(), "sandbox-client")
            result = executor._run_sandboxd("sleep 30", timeout=60, command_timeout=2)

        self.assertTrue(result.timed_out)
        self.assertEqual(result.exit_code, 124)
        self.assertEqual(result.stderr, "Command timed out after 2 seconds")
        connector.invalidate_sandboxd_transport.assert_not_called()

    def test_sync_sandboxd_deadline_without_command_timeout_still_raises(self):
        stub = MagicMock()
        stub.ProcessServiceStub.return_value.Execute.side_effect = DeadlineRpcError()
        with patch.dict(sys.modules, _grpc_modules(stub)):
            executor = CommandExecutor(MagicMock(), MagicMock(), "sandbox-client")
            with self.assertRaisesRegex(RuntimeError, "Deadline Exceeded"):
                executor._run_sandboxd("sleep 30", timeout=2)


class TestAsyncCommandExecutor(unittest.IsolatedAsyncioTestCase):
    """Verify async command routing, results, and tracing."""

    @patch("k8s_agent_sandbox.commands.async_command_executor.trace")
    async def test_async_executor_logs_executable(self, mock_trace):
        mock_span = MagicMock()
        mock_span.is_recording.return_value = True
        mock_trace.get_current_span.return_value = mock_span

        mock_connector = MagicMock()
        mock_connector.is_sandboxd.return_value = False
        mock_response = MagicMock()
        mock_response.json.return_value = {
            "stdout": "hello_async",
            "stderr": "",
            "exit_code": 0
        }
        
        async def async_send(*args, **kwargs):
            return mock_response
        mock_connector.send_request = async_send

        executor = AsyncCommandExecutor(mock_connector, MagicMock(), "sandbox-client")
        result = await executor.run("API_KEY=123 /usr/bin/python3 my_script.py")

        mock_span.set_attribute.assert_any_call("sandbox.command.executable", "python3")
        mock_span.set_attribute.assert_any_call("sandbox.exit_code", 0)
        self.assertEqual(result.stdout, "hello_async")

    async def test_async_run_without_command_timeout_sends_command_only(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = False
        connector.send_request = AsyncMock(return_value=MagicMock())
        connector.send_request.return_value.json.return_value = {
            "stdout": "", "stderr": "", "exit_code": 0,
        }

        result = await AsyncCommandExecutor(connector, MagicMock(), "sandbox-client").run(
            "echo hello", timeout=30
        )

        connector.send_request.assert_awaited_once_with(
            "POST", "execute", json={"command": "echo hello"}, timeout=30
        )
        self.assertFalse(result.timed_out)

    async def test_async_run_sends_command_timeout_and_outlasts_it(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = False
        connector.send_request = AsyncMock(return_value=MagicMock())
        connector.send_request.return_value.json.return_value = {
            "stdout": "partial",
            "stderr": "Command timed out after 600 seconds",
            "exit_code": 124,
            "timed_out": True,
        }

        result = await AsyncCommandExecutor(connector, MagicMock(), "sandbox-client").run(
            "make build", timeout=60, command_timeout=600
        )

        kwargs = connector.send_request.call_args.kwargs
        self.assertEqual(kwargs["json"], {"command": "make build", "timeout_seconds": 600})
        self.assertGreater(kwargs["timeout"], 600)
        self.assertTrue(result.timed_out)
        self.assertEqual(result.exit_code, 124)
        self.assertEqual(result.stdout, "partial")

    async def test_async_sandboxd_passes_command_timeout(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = True
        executor = AsyncCommandExecutor(connector, MagicMock(), "sandbox-client")
        with patch.object(executor, "_run_sandboxd", new_callable=AsyncMock) as run_sandboxd:
            run_sandboxd.return_value = ExecutionResult(exit_code=0)
            await executor.run("echo hello", timeout=60, command_timeout=5)

        run_sandboxd.assert_awaited_once_with(
            "echo hello", 60, 5, env=None, cwd=None)

    def _async_connector(self):
        connector = MagicMock()
        connector.connect = AsyncMock()
        connector.grpc_channel = AsyncMock(return_value=MagicMock())
        connector.invalidate_sandboxd_transport = AsyncMock()
        return connector

    async def test_async_sandboxd_time_limit_returns_retained_output(self):
        stub = MagicMock()
        rpc = AsyncMock(return_value=_limited_response(
            stdout=b"before\n", exit_code=137, reason=TIME_LIMIT_EXCEEDED))
        stub.ProcessServiceStub.return_value.ExecuteWithLimits = rpc
        stub.ProcessServiceStub.return_value.Execute = AsyncMock()
        modules = _grpc_modules(stub)
        process_pb2 = modules["k8s_agent_sandbox.commands._process_stubs"].process_pb2
        with patch.dict(sys.modules, modules):
            executor = AsyncCommandExecutor(
                self._async_connector(), MagicMock(), "sandbox-client")
            result = await executor._run_sandboxd("echo before; sleep 5", 60, 1.5)

        process_pb2.ExecuteWithLimitsRequest.assert_called_once_with(
            config=process_pb2.ProcessConfig.return_value,
            time_limit=timedelta(seconds=1.5))
        self.assertEqual(rpc.call_args.kwargs["timeout"], 11.5)
        self.assertEqual(result, ExecutionResult(
            stdout="before\n",
            stderr="Command timed out after 1.5 seconds",
            exit_code=124,
            timed_out=True,
        ))
        stub.ProcessServiceStub.return_value.Execute.assert_not_awaited()

    async def test_async_sandboxd_rejected_limit_falls_back_to_execute_deadline(self):
        stub = MagicMock()
        service = stub.ProcessServiceStub.return_value
        service.ExecuteWithLimits = AsyncMock(side_effect=FakeRpcError("UNIMPLEMENTED"))
        service.Execute = AsyncMock(
            return_value=MagicMock(stdout=b"ok", stderr=b"", exit_code=0))
        with patch.dict(sys.modules, _grpc_modules(stub)):
            executor = AsyncCommandExecutor(
                self._async_connector(), MagicMock(), "sandbox-client")
            result = await executor._run_sandboxd("echo ok", 60, 5)

        service.ExecuteWithLimits.assert_awaited_once()
        service.Execute.assert_awaited_once()
        self.assertEqual(service.Execute.call_args.kwargs["timeout"], 5)
        self.assertEqual(result, ExecutionResult(stdout="ok", exit_code=0))

    async def test_async_sandboxd_executor_uses_grpc(self):
        mock_connector = MagicMock()
        mock_connector.is_sandboxd.return_value = True
        mock_connector.connect = AsyncMock()
        mock_connector.grpc_channel = AsyncMock(return_value=MagicMock())
        mock_response = MagicMock(stdout=b"hello", stderr=b"", exit_code=0)
        mock_pb2 = SimpleNamespace(
            ProcessConfig=MagicMock(), ExecuteRequest=MagicMock()
        )
        mock_pb2_grpc = SimpleNamespace(ProcessServiceStub=MagicMock())
        mock_pb2_grpc.ProcessServiceStub.return_value.Execute = AsyncMock(
            return_value=mock_response
        )
        mock_grpc = SimpleNamespace(RpcError=Exception)

        with patch.dict(
            sys.modules,
            {
                "grpc": mock_grpc,
                "k8s_agent_sandbox.commands._process_stubs": SimpleNamespace(
                    process_pb2=mock_pb2,
                    process_pb2_grpc=mock_pb2_grpc,
                )
            },
        ):
            executor = AsyncCommandExecutor(
                mock_connector, MagicMock(), "sandbox-client"
            )
            result = await executor.run("echo hello", timeout=12)

        mock_connector.connect.assert_awaited_once()
        mock_pb2.ExecuteRequest.assert_called_once()
        self.assertEqual(result.stdout, "hello")
        self.assertEqual(result.exit_code, 0)

    async def test_async_sandboxd_unavailable_invalidates_without_replaying(self):
        class UnavailableRpcError(Exception):
            def code(self):
                return "UNAVAILABLE"

            def details(self):
                return "connection lost"

        connector = MagicMock()
        connector.connect = AsyncMock()
        channel = MagicMock()
        connector.grpc_channel = AsyncMock(return_value=channel)
        connector.invalidate_sandboxd_transport = AsyncMock()
        stub = MagicMock()
        stub.ProcessServiceStub.return_value.Execute = AsyncMock(
            side_effect=UnavailableRpcError()
        )
        fake_grpc = SimpleNamespace(
            RpcError=UnavailableRpcError,
            StatusCode=SimpleNamespace(UNAVAILABLE="UNAVAILABLE"),
        )
        with patch.dict(
            sys.modules,
            {
                "grpc": fake_grpc,
                "k8s_agent_sandbox.commands._process_stubs": SimpleNamespace(
                    process_pb2=SimpleNamespace(
                        ProcessConfig=MagicMock(), ExecuteRequest=MagicMock()
                    ),
                    process_pb2_grpc=stub,
                ),
            },
        ):
            executor = AsyncCommandExecutor(connector, MagicMock(), "sandbox-client")
            with self.assertRaisesRegex(RuntimeError, "connection lost"):
                await executor._run_sandboxd("echo hello", timeout=12)
        connector.invalidate_sandboxd_transport.assert_awaited_once_with(channel)
        stub.ProcessServiceStub.return_value.Execute.assert_awaited_once()

    async def test_async_sandboxd_passes_env_and_cwd_to_process_config(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = True
        connector.connect = AsyncMock()
        connector.grpc_channel = AsyncMock(return_value=MagicMock())
        stub = MagicMock()
        stub.ProcessServiceStub.return_value.Execute = AsyncMock(
            return_value=MagicMock(stdout=b"", stderr=b"", exit_code=0))
        process_pb2 = SimpleNamespace(
            ProcessConfig=MagicMock(), ExecuteRequest=MagicMock())
        with patch.dict(sys.modules, {
            "grpc": SimpleNamespace(RpcError=Exception),
            "k8s_agent_sandbox.commands._process_stubs": SimpleNamespace(
                process_pb2=process_pb2, process_pb2_grpc=stub),
        }):
            executor = AsyncCommandExecutor(connector, MagicMock(), "sandbox-client")
            await executor.run("pwd", env={"A": "1"}, cwd="work")

        process_pb2.ProcessConfig.assert_called_once_with(
            command=["/bin/sh", "-c", "pwd"], env_vars={"A": "1"}, cwd="work")

    async def test_async_legacy_runtime_rejects_env_and_cwd(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = False
        connector.send_request = AsyncMock()
        executor = AsyncCommandExecutor(connector, MagicMock(), "sandbox-client")
        for kwargs in ({"env": {"A": "1"}}, {"cwd": "work"}):
            with self.subTest(kwargs=kwargs):
                with self.assertRaisesRegex(NotImplementedError, "sandboxd"):
                    await executor.run("true", **kwargs)
        connector.send_request.assert_not_awaited()

    async def test_async_sandboxd_rejects_invalid_env_key(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = True
        connector.connect = AsyncMock()
        executor = AsyncCommandExecutor(connector, MagicMock(), "sandbox-client")
        for key in ("", "A=B"):
            with self.subTest(key=key):
                with self.assertRaisesRegex(ValueError, "invalid env key"):
                    await executor.run("true", env={key: "1"})
        connector.connect.assert_not_awaited()

    async def test_async_sandboxd_deadline_with_command_timeout_reports_timed_out(self):
        connector = MagicMock()
        connector.connect = AsyncMock()
        connector.grpc_channel = AsyncMock(return_value=MagicMock())
        connector.invalidate_sandboxd_transport = AsyncMock()
        stub = MagicMock()
        stub.ProcessServiceStub.return_value.ExecuteWithLimits = AsyncMock(
            side_effect=DeadlineRpcError()
        )
        with patch.dict(sys.modules, _grpc_modules(stub)):
            executor = AsyncCommandExecutor(connector, MagicMock(), "sandbox-client")
            result = await executor._run_sandboxd(
                "sleep 30", timeout=60, command_timeout=1.5
            )

        self.assertTrue(result.timed_out)
        self.assertEqual(result.exit_code, 124)
        self.assertEqual(result.stderr, "Command timed out after 1.5 seconds")
        connector.invalidate_sandboxd_transport.assert_not_awaited()

    async def test_async_sandboxd_deadline_without_command_timeout_still_raises(self):
        connector = MagicMock()
        connector.connect = AsyncMock()
        connector.grpc_channel = AsyncMock(return_value=MagicMock())
        stub = MagicMock()
        stub.ProcessServiceStub.return_value.Execute = AsyncMock(
            side_effect=DeadlineRpcError()
        )
        with patch.dict(sys.modules, _grpc_modules(stub)):
            executor = AsyncCommandExecutor(connector, MagicMock(), "sandbox-client")
            with self.assertRaisesRegex(RuntimeError, "Deadline Exceeded"):
                await executor._run_sandboxd("sleep 30", timeout=1.5)


def _require_grpc():
    try:
        import grpc
        from k8s_agent_sandbox.commands._process_stubs import (
            process_pb2,
            process_pb2_grpc,
        )
    except ImportError:
        return None
    return process_pb2, process_pb2_grpc


def _make_start_response(
        pb2, *, init=None, stdout=None, stderr=None, exit_code=None):
    resp = pb2.StartResponse()
    if init is not None:
        resp.init.process_id = init
    elif stdout is not None:
        resp.stdout = stdout
    elif stderr is not None:
        resp.stderr = stderr
    elif exit_code is not None:
        resp.exit.exit_code = exit_code
    return resp


class _FakeStream:
    """Minimal server-stream stand-in yielding pre-built StartResponse messages."""

    def __init__(self, responses):
        self._responses = list(responses)
        self.cancelled = False

    def __iter__(self):
        return iter(self._responses)

    def cancel(self):
        self.cancelled = True


class TestProcessHandleSync(unittest.TestCase):
    """Exercise the streaming ProcessHandle using in-memory fakes.

    Skipped entirely when the grpc extra isn't installed, matching the
    treatment of the gRPC ProcessService path elsewhere in this suite.
    """

    def setUp(self):
        stubs = _require_grpc()
        if stubs is None:
            self.skipTest(
                "grpc extra not installed; sandboxd gRPC path is opt-in")
        self.pb2, self.pb2_grpc = stubs

    def _executor_with_stream(self, stream):
        stub = MagicMock()
        stub.Start.return_value = stream
        connector = MagicMock()
        connector.is_sandboxd.return_value = True
        connector.grpc_channel.return_value = MagicMock()
        executor = CommandExecutor(connector, MagicMock(), "sandbox-client")
        # Patch the stub factory so no real channel is dialed.
        patcher = patch(
            "k8s_agent_sandbox.commands._process_stubs.process_pb2_grpc.ProcessServiceStub",
            return_value=stub,)
        patcher.start()
        self.addCleanup(patcher.stop)
        return executor, connector, stub

    def test_start_yields_output_then_exit(self):
        # Init is consumed by start() to populate process_id, so the public
        # event stream carries only output and the terminal exit. A handle
        # that restarted the stream would replay Init and raise here.
        stream = _FakeStream([
            _make_start_response(self.pb2, init=42),
            _make_start_response(self.pb2, stdout=b"hello"),
            _make_start_response(self.pb2, stderr=b"warn"),
            _make_start_response(self.pb2, exit_code=0),
        ])
        executor, _, _ = self._executor_with_stream(stream)

        with executor.start("echo hello") as handle:
            events = list(handle.events())

        self.assertEqual(
            [(type(e), e.type) for e in events],
            [
                (ProcessOutputEvent, "stdout"),
                (ProcessOutputEvent, "stderr"),
                (ProcessExitEvent, "exit"),
            ],
        )
        self.assertEqual(events[0].data, b"hello")
        self.assertEqual(events[1].data, b"warn")
        self.assertEqual(events[2].exit_code, 0)

    def test_process_id_is_set_before_any_event_is_consumed(self):
        # Go's Start and TypeScript's start() both expose the pid immediately;
        # signalling must not require draining an event first.
        stream = _FakeStream([
            _make_start_response(self.pb2, init=42),
            _make_start_response(self.pb2, exit_code=0),
        ])
        executor, _, _ = self._executor_with_stream(stream)

        with executor.start("sleep 5") as handle:
            self.assertEqual(handle.process_id, 42)

    def test_start_passes_env_cwd_and_pty(self):
        stream = _FakeStream([
            _make_start_response(self.pb2, init=1),
            _make_start_response(self.pb2, exit_code=0),
        ])
        executor, _, stub = self._executor_with_stream(stream)

        with executor.start(
                "env", env={"FOO": "BAR"}, cwd="/workspace",
                pty=PtySize(cols=120, rows=40)):
            pass

        request = stub.Start.call_args.args[0]
        self.assertEqual(
            list(request.config.command), ["/bin/sh", "-c", "env"])
        self.assertEqual(dict(request.config.env_vars), {"FOO": "BAR"})
        self.assertEqual(request.config.cwd, "/workspace")
        self.assertEqual((request.pty.cols, request.pty.rows), (120, 40))
        # No gRPC deadline on the call: it would cap the process's lifetime,
        # not just the wait for Init.
        self.assertNotIn("timeout", stub.Start.call_args.kwargs)

    def test_signal_sends_mapped_proto_signal(self):
        for sent, expected in ((sig.SIGINT, "SIGNAL_SIGINT"),
                               ("SIGTERM", "SIGNAL_SIGTERM")):
            with self.subTest(signal=sent):
                stream = _FakeStream([
                    _make_start_response(self.pb2, init=7),
                    _make_start_response(self.pb2, exit_code=0),
                ])
                executor, _, stub = self._executor_with_stream(stream)

                with executor.start("sleep 5") as handle:
                    handle.signal(sent)
                    self.assertEqual(stub.SendSignal.call_args.kwargs, {"timeout": 5})
                    handle.signal(sent, timeout=10)
                    list(handle.events())

                request = stub.SendSignal.call_args.args[0]
                self.assertEqual(request.process_id, 7)
                self.assertEqual(request.signal, getattr(self.pb2, expected))
                self.assertEqual(stub.SendSignal.call_args.kwargs, {"timeout": 10})

    def test_signal_maps_grpc_errors_to_exception_taxonomy(self):
        import grpc

        for code, expected in (
            (grpc.StatusCode.NOT_FOUND, LookupError),
            (grpc.StatusCode.PERMISSION_DENIED, PermissionError),
        ):
            with self.subTest(code=code):
                stream = _FakeStream([_make_start_response(self.pb2, init=99)])
                executor, _, stub = self._executor_with_stream(stream)
                rpc_error = grpc.RpcError()
                rpc_error.code = lambda c=code: c
                rpc_error.details = lambda: "boom"
                stub.SendSignal.side_effect = rpc_error

                with executor.start("noop") as handle:
                    with self.assertRaises(expected):
                        handle.signal(sig.SIGTERM)

    def test_write_sends_str_as_utf8_in_1mib_chunks(self):
        stream = _FakeStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)

        with executor.start("cat") as handle:
            handle.write("h\u00e9llo")
            handle.write(b"x" * ((1 << 20) + 1), timeout=10)

        calls = stub.WriteStdin.call_args_list
        self.assertEqual(calls[0].args[0].input, "h\u00e9llo".encode("utf-8"))
        self.assertEqual(calls[0].args[0].process_id, 5)
        self.assertEqual(
            [len(c.args[0].input) for c in calls[1:]], [1 << 20, 1])
        self.assertLessEqual(calls[1].kwargs["timeout"], 10)

    def test_close_stdin_sends_eof(self):
        stream = _FakeStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)

        with executor.start("cat") as handle:
            handle.close_stdin()

        request = stub.WriteStdin.call_args.args[0]
        self.assertEqual(request.WhichOneof("payload"), "eof")
        self.assertLessEqual(stub.WriteStdin.call_args.kwargs["timeout"], 5.0)

    def test_resize_sends_the_new_size(self):
        stream = _FakeStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)

        with executor.start("sh", pty=PtySize(cols=80, rows=24)) as handle:
            handle.resize(PtySize(cols=200, rows=50))

        request = stub.ResizeTTY.call_args.args[0]
        self.assertEqual(
            (request.process_id, request.cols, request.rows), (5, 200, 50))

    def test_stdin_and_resize_map_grpc_errors(self):
        import grpc

        rpc_error = grpc.RpcError()
        rpc_error.code = lambda: grpc.StatusCode.NOT_FOUND
        rpc_error.details = lambda: "gone"
        stream = _FakeStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)
        stub.WriteStdin.side_effect = rpc_error
        stub.ResizeTTY.side_effect = rpc_error

        with executor.start("cat") as handle:
            with self.assertRaises(LookupError):
                handle.write("x")
            with self.assertRaises(LookupError):
                handle.close_stdin()
            with self.assertRaises(LookupError):
                handle.resize(PtySize(cols=1, rows=1))

    def test_write_with_an_exhausted_budget_times_out_without_an_rpc(self):
        stream = _FakeStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)

        with executor.start("cat") as handle:
            with self.assertRaises(TimeoutError):
                handle.write("x", timeout=0)
        stub.WriteStdin.assert_not_called()

    def test_calls_on_a_closed_handle_raise_without_an_rpc(self):
        stream = _FakeStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)

        with executor.start("cat") as handle:
            pass
        for call in (lambda: handle.write("x"), handle.close_stdin,
                     lambda: handle.resize(PtySize(cols=1, rows=1)),
                     handle.wait, lambda: handle.signal("SIGTERM")):
            with self.assertRaises(SandboxClosedError):
                call()
        self.assertTrue(issubclass(SandboxClosedError, SandboxError))
        stub.WriteStdin.assert_not_called()
        stub.ResizeTTY.assert_not_called()
        stub.SendSignal.assert_not_called()

    def test_close_stdin_rejects_pty_without_an_rpc(self):
        stream = _FakeStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)

        with executor.start("sh", pty=PtySize(cols=80, rows=24)) as handle:
            with self.assertRaisesRegex(ValueError, "PTY"):
                handle.close_stdin()
        stub.WriteStdin.assert_not_called()

    def test_write_waiter_times_out_behind_a_slow_write_without_an_rpc(self):
        stream = _FakeStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)
        entered, release = threading.Event(), threading.Event()

        def slow_write(request, timeout):
            entered.set()
            release.wait(5)

        stub.WriteStdin.side_effect = slow_write
        with executor.start("cat") as handle:
            writer = threading.Thread(target=handle.write, args=("a",))
            writer.start()
            self.assertTrue(entered.wait(5))
            try:
                with self.assertRaises(TimeoutError):
                    handle.write("b", timeout=0.05)
                with self.assertRaises(TimeoutError):
                    handle.close_stdin(timeout=0.05)
            finally:
                release.set()
                writer.join()
        self.assertEqual(stub.WriteStdin.call_count, 1)

    def test_write_closed_while_waiting_for_the_lock_sends_nothing(self):
        stream = _FakeStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)

        with executor.start("cat") as handle:
            handle._stdin_lock.acquire()
            errors = []

            def waiter():
                try:
                    handle.write("x")
                except Exception as e:
                    errors.append(e)

            thread = threading.Thread(target=waiter)
            thread.start()
            handle.close()
            handle._stdin_lock.release()
            thread.join(5)
        self.assertEqual(len(errors), 1)
        self.assertIsInstance(errors[0], SandboxClosedError)
        stub.WriteStdin.assert_not_called()

    def test_wait_and_signal_after_close_before_exit_raise(self):
        stream = _FakeStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)

        handle = executor.start("sleep 5")
        handle.close()
        with self.assertRaises(SandboxClosedError):
            handle.wait()
        with self.assertRaises(SandboxClosedError):
            handle.signal("SIGTERM")
        stub.SendSignal.assert_not_called()

    def test_wait_discards_output_and_returns_the_exit_event(self):
        stream = _FakeStream([
            _make_start_response(self.pb2, init=5),
            _make_start_response(self.pb2, stdout=b"out"),
            _make_start_response(self.pb2, exit_code=3),
        ])
        executor, _, _ = self._executor_with_stream(stream)

        with executor.start("sh") as handle:
            self.assertEqual(handle.wait(), ProcessExitEvent(exit_code=3))
            self.assertEqual(handle.wait(), ProcessExitEvent(exit_code=3))

    def test_signal_deadline_preserves_stream(self):
        import grpc

        rpc_error = grpc.RpcError()
        rpc_error.code = lambda: grpc.StatusCode.DEADLINE_EXCEEDED
        rpc_error.details = lambda: "Deadline Exceeded"
        stream = _FakeStream([
            _make_start_response(self.pb2, init=7),
            _make_start_response(self.pb2, stdout=b"still running"),
            _make_start_response(self.pb2, exit_code=0),
        ])
        executor, _, stub = self._executor_with_stream(stream)
        stub.SendSignal.side_effect = rpc_error

        with executor.start("noop") as handle:
            with self.assertRaisesRegex(TimeoutError, "Deadline Exceeded"):
                handle.signal(sig.SIGTERM)
            self.assertFalse(stream.cancelled)
            self.assertEqual(list(handle.events()), [
                ProcessOutputEvent(type="stdout", data=b"still running"),
                ProcessExitEvent(exit_code=0),
            ])

    def test_protocol_violations_are_rejected(self):
        # Mirrors the Go SDK's TestProcessHandle_ProtocolAndStableTerminal and
        # TestCommandsStart_InitializationFailures: a malformed stream must
        # fail loudly rather than look like a clean finish.
        init = lambda: _make_start_response(self.pb2, init=1)
        out = lambda: _make_start_response(self.pb2, stdout=b"late")
        exit_ = lambda: _make_start_response(self.pb2, exit_code=0)
        empty = lambda: self.pb2.StartResponse()

        cases = (
            ("output after exit", [init(), exit_(), out()]),
            ("duplicate exit", [init(), exit_(), exit_()]),
            ("repeated init", [init(), init()]),
            ("missing exit", [init(), out()]),
            ("unrecognized event", [init(), empty()]),
            # start() itself rejects a stream that does not open with Init.
            ("missing init", [out()]),
            ("empty stream", []),
            ("init with zero pid", [_make_start_response(self.pb2, init=0)]),
        )
        for name, responses in cases:
            with self.subTest(case=name):
                executor, _, _ = self._executor_with_stream(
                    _FakeStream(responses))
                with self.assertRaises(RuntimeError):
                    with executor.start("noop") as handle:
                        list(handle.events())

    def test_start_cancels_stream_when_init_fails(self):
        # start() has not returned, so the caller has no handle to close();
        # without an explicit cancel the RPC stays open until GC.
        for name, responses in (
            ("empty stream", []),
            ("missing init", [_make_start_response(self.pb2, stdout=b"x")]),
        ):
            with self.subTest(case=name):
                stream = _FakeStream(responses)
                executor, _, _ = self._executor_with_stream(stream)
                with self.assertRaises(RuntimeError):
                    executor.start("noop")
                self.assertTrue(stream.cancelled)

    def test_start_times_out_waiting_for_init(self):
        # The timeout bounds only the wait for Init; exceeding it must cancel
        # the stream and raise TimeoutError, not a generic RuntimeError.
        stream = _StalledStream()
        executor, _, _ = self._executor_with_stream(stream)
        with self.assertRaises(TimeoutError):
            executor.start("noop", timeout=0.05)
        self.assertTrue(stream.cancelled)

    def test_start_rejects_legacy_connector(self):
        connector = MagicMock()
        connector.is_sandboxd.return_value = False
        executor = CommandExecutor(connector, MagicMock(), "sandbox-client")
        with self.assertRaises(NotImplementedError):
            executor.start("echo hi")

    def test_context_manager_cancels_open_stream(self):
        stream = _FakeStream([_make_start_response(self.pb2, init=1)])
        executor, _, _ = self._executor_with_stream(stream)

        with executor.start("noop"):
            pass  # no exit event seen, so __exit__ must cancel
        self.assertTrue(stream.cancelled)


class _StalledStream:
    """Sync stream whose first read blocks until the call is cancelled."""

    def __init__(self) -> None:
        self._released = threading.Event()
        self.cancelled = False

    def __iter__(self):
        return self

    def __next__(self):
        import grpc
        self._released.wait(5)
        err = grpc.RpcError()
        err.code = lambda: grpc.StatusCode.CANCELLED
        err.details = lambda: "Cancelled"
        raise err

    def cancel(self):
        self.cancelled = True
        self._released.set()


class _StalledAsyncStream:
    """Async stream whose first read never completes on its own."""

    def __init__(self) -> None:
        self.cancelled = False

    async def read(self):
        await asyncio.sleep(5)

    def cancel(self):
        self.cancelled = True


class _FakeAsyncStream:
    """Async server-stream stand-in yielding pre-built StartResponse messages."""

    def __init__(self, responses):
        self._it = iter(list(responses))
        self.cancelled = False

    async def read(self):
        import grpc
        return next(self._it, grpc.aio.EOF)

    def __aiter__(self):
        # grpc.aio refuses to mix the iterator and read/write APIs on one RPC.
        # from_stream() consumes Init with read(), so any `async for` over the
        # stream would raise here exactly as it does against a real call.
        import grpc
        raise grpc.aio.UsageError(
            "The iterator and read/write APIs may not be mixed on a single RPC.")

    def cancel(self):
        self.cancelled = True



class TestAsyncProcessHandle(unittest.IsolatedAsyncioTestCase):
    """Mirrors TestProcessHandleSync so sync/async behavior stays in lock-step."""

    def setUp(self):
        stubs = _require_grpc()
        if stubs is None:
            self.skipTest(
                "grpc extra not installed; sandboxd gRPC path is opt-in")
        self.pb2, self.pb2_grpc = stubs

    def _executor_with_stream(self, stream, *, send_signal=None):
        stub = MagicMock()
        stub.Start = MagicMock(return_value=stream)
        if send_signal is None:
            send_signal = AsyncMock(return_value=None)
        stub.SendSignal = send_signal

        async def _grpc_channel():
            return MagicMock()

        connector = MagicMock()
        connector.is_sandboxd = MagicMock(return_value=True)
        connector.grpc_channel = _grpc_channel
        # start() publishes the sandboxd target before dialing, as
        # _run_sandboxd does; the connector's connect() is awaited.
        connector.connect = AsyncMock(return_value=None)
        connector.invalidate_sandboxd_transport = AsyncMock(return_value=None)

        patcher = patch(
            "k8s_agent_sandbox.commands._process_stubs.process_pb2_grpc.ProcessServiceStub",
            return_value=stub,
        )
        patcher.start()
        self.addCleanup(patcher.stop)
        executor = AsyncCommandExecutor(connector, MagicMock(), "sandbox-client")
        return executor, connector, stub

    async def test_start_yields_output_then_exit(self):
        stream = _FakeAsyncStream([
            _make_start_response(self.pb2, init=42),
            _make_start_response(self.pb2, stdout=b"hello"),
            _make_start_response(self.pb2, stderr=b"warn"),
            _make_start_response(self.pb2, exit_code=0),
        ])
        executor, connector, _ = self._executor_with_stream(stream)

        async with await executor.start("echo hello") as handle:
            events = [e async for e in handle.events()]

        self.assertEqual(
            [(type(e), e.type) for e in events],
            [
                (ProcessOutputEvent, "stdout"),
                (ProcessOutputEvent, "stderr"),
                (ProcessExitEvent, "exit"),
            ],
        )
        self.assertEqual(events[0].data, b"hello")
        self.assertEqual(events[2].exit_code, 0)
        # start() must publish the sandboxd target before dialing, as
        # _run_sandboxd does, or a direct Pod IP connection dials a stale one.
        connector.connect.assert_awaited_once()

    async def test_process_id_is_set_before_any_event_is_consumed(self):
        stream = _FakeAsyncStream([
            _make_start_response(self.pb2, init=42),
            _make_start_response(self.pb2, exit_code=0),
        ])
        executor, _, _ = self._executor_with_stream(stream)

        async with await executor.start("sleep 5") as handle:
            self.assertEqual(handle.process_id, 42)

    async def test_start_passes_env_cwd_and_pty(self):
        stream = _FakeAsyncStream([
            _make_start_response(self.pb2, init=1),
            _make_start_response(self.pb2, exit_code=0),
        ])
        executor, _, stub = self._executor_with_stream(stream)

        async with await executor.start(
                "env", env={"FOO": "BAR"}, cwd="/workspace",
                pty=PtySize(cols=120, rows=40)):
            pass

        request = stub.Start.call_args.args[0]
        self.assertEqual(
            list(request.config.command), ["/bin/sh", "-c", "env"])
        self.assertEqual(dict(request.config.env_vars), {"FOO": "BAR"})
        self.assertEqual(request.config.cwd, "/workspace")
        self.assertEqual((request.pty.cols, request.pty.rows), (120, 40))
        # No gRPC deadline on the call: it would cap the process's lifetime,
        # not just the wait for Init.
        self.assertNotIn("timeout", stub.Start.call_args.kwargs)

    async def test_signal_sends_mapped_proto_signal(self):
        captured = []

        async def _send_signal(request, *, timeout):
            captured.append((request, timeout))
            return None

        stream = _FakeAsyncStream([
            _make_start_response(self.pb2, init=7),
            _make_start_response(self.pb2, exit_code=0),
        ])
        executor, _, _ = self._executor_with_stream(
            stream, send_signal=_send_signal)

        async with await executor.start("sleep 5") as handle:
            await handle.signal(sig.SIGINT)
            await handle.signal(sig.SIGINT, timeout=10)
            [e async for e in handle.events()]

        request, timeout = captured[0]
        self.assertEqual(request.process_id, 7)
        self.assertEqual(request.signal, self.pb2.SIGNAL_SIGINT)
        self.assertEqual(timeout, 5)
        self.assertEqual(captured[1][1], 10)

    async def test_write_sends_str_as_utf8_in_1mib_chunks(self):
        stream = _FakeAsyncStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)
        stub.WriteStdin = AsyncMock(return_value=None)

        async with await executor.start("cat") as handle:
            await handle.write("h\u00e9llo")
            await handle.write(b"x" * ((1 << 20) + 1), timeout=10)

        calls = stub.WriteStdin.call_args_list
        self.assertEqual(calls[0].args[0].input, "h\u00e9llo".encode("utf-8"))
        self.assertEqual(
            [len(c.args[0].input) for c in calls[1:]], [1 << 20, 1])
        self.assertLessEqual(calls[1].kwargs["timeout"], 10)

    async def test_close_stdin_and_resize_send_their_requests(self):
        stream = _FakeAsyncStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)
        stub.WriteStdin = AsyncMock(return_value=None)
        stub.ResizeTTY = AsyncMock(return_value=None)

        async with await executor.start("cat") as handle:
            await handle.close_stdin()
            await handle.resize(PtySize(cols=200, rows=50))

        self.assertEqual(
            stub.WriteStdin.call_args.args[0].WhichOneof("payload"), "eof")
        request = stub.ResizeTTY.call_args.args[0]
        self.assertEqual(
            (request.process_id, request.cols, request.rows), (5, 200, 50))

    async def test_stdin_and_resize_map_grpc_errors(self):
        import grpc

        rpc_error = grpc.aio.AioRpcError(
            grpc.StatusCode.NOT_FOUND,
            grpc.aio.Metadata(), grpc.aio.Metadata(), "gone")
        stream = _FakeAsyncStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)
        stub.WriteStdin = AsyncMock(side_effect=rpc_error)
        stub.ResizeTTY = AsyncMock(side_effect=rpc_error)

        async with await executor.start("cat") as handle:
            with self.assertRaises(LookupError):
                await handle.write("x")
            with self.assertRaises(LookupError):
                await handle.close_stdin()
            with self.assertRaises(LookupError):
                await handle.resize(PtySize(cols=1, rows=1))

    async def test_write_with_an_exhausted_budget_times_out_without_an_rpc(self):
        stream = _FakeAsyncStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)
        stub.WriteStdin = AsyncMock(return_value=None)

        async with await executor.start("cat") as handle:
            with self.assertRaises(TimeoutError):
                await handle.write("x", timeout=0)
        stub.WriteStdin.assert_not_called()

    async def test_calls_on_a_closed_handle_raise_without_an_rpc(self):
        stream = _FakeAsyncStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)
        stub.WriteStdin = AsyncMock(return_value=None)

        stub.ResizeTTY = AsyncMock(return_value=None)
        stub.SendSignal = AsyncMock(return_value=None)

        async with await executor.start("cat") as handle:
            pass
        for call in (lambda: handle.write("x"), handle.close_stdin,
                     lambda: handle.resize(PtySize(cols=1, rows=1)),
                     handle.wait, lambda: handle.signal("SIGTERM")):
            with self.assertRaises(SandboxClosedError):
                await call()
        stub.WriteStdin.assert_not_called()
        stub.ResizeTTY.assert_not_called()
        stub.SendSignal.assert_not_called()

    async def test_close_stdin_rejects_pty_without_an_rpc(self):
        stream = _FakeAsyncStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)
        stub.WriteStdin = AsyncMock(return_value=None)

        async with await executor.start(
                "sh", pty=PtySize(cols=80, rows=24)) as handle:
            with self.assertRaisesRegex(ValueError, "PTY"):
                await handle.close_stdin()
        stub.WriteStdin.assert_not_called()

    async def test_write_waiter_times_out_behind_a_slow_write_without_an_rpc(self):
        stream = _FakeAsyncStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)
        entered, release = asyncio.Event(), asyncio.Event()

        async def slow_write(request, timeout):
            entered.set()
            await release.wait()

        stub.WriteStdin = AsyncMock(side_effect=slow_write)
        async with await executor.start("cat") as handle:
            writer = asyncio.create_task(handle.write("a"))
            await entered.wait()
            try:
                with self.assertRaises(TimeoutError):
                    await handle.write("b", timeout=0.05)
                with self.assertRaises(TimeoutError):
                    await handle.close_stdin(timeout=0.05)
            finally:
                release.set()
                await writer
        self.assertEqual(stub.WriteStdin.call_count, 1)

    async def test_write_closed_while_waiting_for_the_lock_sends_nothing(self):
        stream = _FakeAsyncStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)
        stub.WriteStdin = AsyncMock(return_value=None)

        async with await executor.start("cat") as handle:
            await handle._stdin_lock.acquire()
            waiter = asyncio.create_task(handle.write("x"))
            await asyncio.sleep(0)
            await handle.close()
            handle._stdin_lock.release()
            with self.assertRaises(SandboxClosedError):
                await waiter
        stub.WriteStdin.assert_not_called()

    async def test_wait_and_signal_after_close_before_exit_raise(self):
        stream = _FakeAsyncStream([_make_start_response(self.pb2, init=5)])
        executor, _, stub = self._executor_with_stream(stream)
        stub.SendSignal = AsyncMock(return_value=None)

        handle = await executor.start("sleep 5")
        await handle.close()
        with self.assertRaises(SandboxClosedError):
            await handle.wait()
        with self.assertRaises(SandboxClosedError):
            await handle.signal("SIGTERM")
        stub.SendSignal.assert_not_called()

    async def test_wait_discards_output_and_returns_the_exit_event(self):
        stream = _FakeAsyncStream([
            _make_start_response(self.pb2, init=5),
            _make_start_response(self.pb2, stdout=b"out"),
            _make_start_response(self.pb2, exit_code=3),
        ])
        executor, _, _ = self._executor_with_stream(stream)

        async with await executor.start("sh") as handle:
            self.assertEqual(await handle.wait(), ProcessExitEvent(exit_code=3))
            self.assertEqual(await handle.wait(), ProcessExitEvent(exit_code=3))

    async def test_signal_deadline_preserves_stream(self):
        import grpc

        rpc_error = grpc.aio.AioRpcError(
            grpc.StatusCode.DEADLINE_EXCEEDED,
            grpc.aio.Metadata(), grpc.aio.Metadata(), "Deadline Exceeded")
        send_signal = AsyncMock(side_effect=rpc_error)
        stream = _FakeAsyncStream([
            _make_start_response(self.pb2, init=7),
            _make_start_response(self.pb2, stdout=b"still running"),
            _make_start_response(self.pb2, exit_code=0),
        ])
        executor, _, _ = self._executor_with_stream(
            stream, send_signal=send_signal)

        async with await executor.start("noop") as handle:
            with self.assertRaisesRegex(TimeoutError, "Deadline Exceeded"):
                await handle.signal(sig.SIGTERM)
            self.assertFalse(stream.cancelled)
            self.assertEqual([event async for event in handle.events()], [
                ProcessOutputEvent(type="stdout", data=b"still running"),
                ProcessExitEvent(exit_code=0),
            ])

    async def test_protocol_violations_are_rejected(self):
        # _to_event is shared with the sync path, which covers the full table;
        # the end-of-stream check is written separately in each events(), so
        # the async copy needs its own case.
        for name, responses in (
            ("missing exit", [_make_start_response(self.pb2, init=1),
                              _make_start_response(self.pb2, stdout=b"late")]),
            ("output after exit", [_make_start_response(self.pb2, init=1),
                                   _make_start_response(self.pb2, exit_code=0),
                                   _make_start_response(self.pb2, stdout=b"late")]),
        ):
            with self.subTest(case=name):
                executor, _, _ = self._executor_with_stream(
                    _FakeAsyncStream(responses))
                with self.assertRaises(RuntimeError):
                    async with await executor.start("noop") as handle:
                        [e async for e in handle.events()]

    async def test_start_cancels_stream_when_init_fails(self):
        # AsyncProcessHandle.from_stream has its own EOF check and cancel, so
        # the sync table does not cover it.
        for name, responses in (
            ("empty stream", []),
            ("missing init", [_make_start_response(self.pb2, stdout=b"x")]),
        ):
            with self.subTest(case=name):
                stream = _FakeAsyncStream(responses)
                executor, _, _ = self._executor_with_stream(stream)
                with self.assertRaises(RuntimeError):
                    await executor.start("noop")
                self.assertTrue(stream.cancelled)

    async def test_start_times_out_waiting_for_init(self):
        stream = _StalledAsyncStream()
        executor, _, _ = self._executor_with_stream(stream)
        with self.assertRaises(TimeoutError):
            await executor.start("noop", timeout=0.05)
        self.assertTrue(stream.cancelled)

    async def test_start_rejects_legacy_connector(self):
        connector = MagicMock()
        connector.is_sandboxd = MagicMock(return_value=False)
        executor = AsyncCommandExecutor(connector, MagicMock(), "sandbox-client")
        with self.assertRaises(NotImplementedError):
            await executor.start("echo hi")

    async def test_context_manager_cancels_open_stream(self):
        stream = _FakeAsyncStream([_make_start_response(self.pb2, init=1)])
        executor, _, _ = self._executor_with_stream(stream)

        async with await executor.start("noop"):
            pass  # no exit event seen, so __aexit__ must cancel
        self.assertTrue(stream.cancelled)


if __name__ == "__main__":
    unittest.main()
