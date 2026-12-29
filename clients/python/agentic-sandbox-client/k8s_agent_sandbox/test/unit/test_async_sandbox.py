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

"""Unit tests for the async Sandbox connection lifecycle."""

import asyncio
import gc
import unittest
import weakref

from unittest.mock import ANY, AsyncMock, MagicMock, call, patch

import pytest

pytest.importorskip("httpx")
pytest.importorskip("kubernetes_asyncio")

from pydantic import ValidationError

from k8s_agent_sandbox.exceptions import SandboxError, SandboxNotFoundError
from k8s_agent_sandbox.async_sandbox import AsyncSandbox
from k8s_agent_sandbox.models import (
    SandboxDirectConnectionConfig,
    SandboxHealth,
    SandboxInClusterConnectionConfig,
    SandboxMetadata,
    SandboxTracerConfig,
    SandboxdInClusterConnectionConfig,
    SandboxdPodTunnelConnectionConfig,
)


class TestAsyncSandbox(unittest.IsolatedAsyncioTestCase):

    @patch("k8s_agent_sandbox.async_sandbox.AsyncFilesystem")
    @patch("k8s_agent_sandbox.async_sandbox.AsyncCommandExecutor")
    @patch("k8s_agent_sandbox.async_sandbox.create_tracer_manager")
    @patch("k8s_agent_sandbox.async_sandbox.AsyncSandboxConnector")
    @patch("k8s_agent_sandbox.async_sandbox.AsyncK8sHelper")
    def setUp(
        self,
        mock_k8s_helper,
        mock_connector,
        mock_create_tracer_manager,
        mock_command_executor,
        mock_filesystem,
    ):
        self.mock_k8s_helper_cls = mock_k8s_helper
        self.mock_connector_cls = mock_connector
        self.mock_create_tracer_manager_func = mock_create_tracer_manager
        self.mock_command_executor_cls = mock_command_executor
        self.mock_filesystem_cls = mock_filesystem

        self.mock_k8s_helper = mock_k8s_helper.return_value
        self.mock_k8s_helper.get_sandbox = AsyncMock()
        self.mock_k8s_helper.delete_sandbox_claim = AsyncMock()
        self.mock_connector = mock_connector.return_value
        self.mock_connector.close = AsyncMock()
        self.mock_tracer_manager = MagicMock()
        self.mock_tracer = MagicMock()
        mock_create_tracer_manager.return_value = (
            self.mock_tracer_manager,
            self.mock_tracer,
        )
        self.mock_command_executor = mock_command_executor.return_value
        self.mock_filesystem = mock_filesystem.return_value

        self.sandbox_id = "test-sandbox"
        self.namespace = "test-namespace"
        self.claim_name = "test-claim"
        self.connection_config = SandboxDirectConnectionConfig(
            api_url="http://test-router:8080",
        )

        self.sandbox = AsyncSandbox(
            claim_name=self.claim_name,
            sandbox_id=self.sandbox_id,
            namespace=self.namespace,
            connection_config=self.connection_config,
        )

    RUNNING = {"metadata": {"uid": "original", "generation": 1}}
    SUSPENDED = {"metadata": {"uid": "original", "generation": 2}, "spec": {"operatingMode": "Suspended"}}

    async def test_suspend_then_resume(self):
        resumed = {"metadata": {"uid": "original", "generation": 3}}
        self.mock_k8s_helper.get_sandbox.side_effect = [self.RUNNING, self.SUSPENDED, self.SUSPENDED, resumed]
        self.mock_k8s_helper.patch_sandbox_operating_mode = AsyncMock(side_effect=[self.SUSPENDED, resumed])
        self.mock_k8s_helper.wait_for_sandbox_ready = AsyncMock()
        calls = MagicMock()
        calls.attach_mock(self.mock_k8s_helper.patch_sandbox_operating_mode, "patch")
        calls.attach_mock(self.mock_connector.close, "close")
        calls.attach_mock(self.mock_k8s_helper.wait_for_sandbox_ready, "wait")

        await self.sandbox.suspend()
        await self.sandbox.resume()

        self.assertEqual(calls.mock_calls, [
            call.patch(self.sandbox_id, self.namespace, "Suspended", "original"),
            call.close(),
            call.wait(self.sandbox_id, self.namespace, ANY, condition="Suspended", min_generation=2),
            call.patch(self.sandbox_id, self.namespace, "Running", "original"),
            call.wait(self.sandbox_id, self.namespace, ANY, condition="Ready", min_generation=3),
        ])
        self.assertTrue(self.sandbox.is_active)
        # AsyncSandboxConnector cannot be reused after close(), so suspend and resume replace it.
        self.assertIsNot(self.sandbox.connector, self.mock_connector)
        for engine in (self.sandbox.commands, self.sandbox.files, self.sandbox.watcher):
            self.assertIs(engine.connector, self.sandbox.connector)

    async def test_is_suspended_reports_requested_mode(self):
        self.mock_k8s_helper.get_sandbox.side_effect = [self.RUNNING, self.SUSPENDED]
        self.assertFalse(await self.sandbox.is_suspended())
        self.assertTrue(await self.sandbox.is_suspended())

    async def test_suspend_rejects_replaced_sandbox(self):
        self.mock_k8s_helper.get_sandbox.side_effect = [self.RUNNING, {"metadata": {"uid": "replacement"}}]
        await self.sandbox.is_suspended()
        with self.assertRaises(SandboxNotFoundError):
            await self.sandbox.suspend()

    async def test_suspend_rejects_mode_changed_during_wait(self):
        self.mock_k8s_helper.get_sandbox.return_value = self.RUNNING
        self.mock_k8s_helper.patch_sandbox_operating_mode = AsyncMock(return_value=self.SUSPENDED)
        self.mock_k8s_helper.wait_for_sandbox_ready = AsyncMock()
        with self.assertRaisesRegex(SandboxError, "changed operating mode"):
            await self.sandbox.suspend()

    async def test_resume_times_out_while_lifecycle_lock_held(self):
        async with self.sandbox._lifecycle_lock:
            with self.assertRaisesRegex(TimeoutError, "lifecycle lock"):
                await self.sandbox.resume(timeout=0)
    async def test_suspend_rejects_closed_handle(self):
        await self.sandbox.close_connection()
        with self.assertRaisesRegex(RuntimeError, "closed"):
            await self.sandbox.suspend()

    def test_init_with_defaults(self):
        """Tests sandbox initialization with default configurations."""
        self.mock_k8s_helper_cls.assert_called_once()

        self.mock_connector_cls.assert_called_once()
        args, kwargs = self.mock_connector_cls.call_args
        self.assertEqual(kwargs["sandbox_id"], self.sandbox_id)
        self.assertEqual(kwargs["namespace"], self.namespace)
        self.assertEqual(kwargs["connection_config"], self.connection_config)
        self.assertEqual(kwargs["k8s_helper"], self.mock_k8s_helper)

        self.mock_create_tracer_manager_func.assert_called_once()
        self.assertIsInstance(
            self.mock_create_tracer_manager_func.call_args[0][0],
            SandboxTracerConfig,
        )

        self.mock_command_executor_cls.assert_called_once_with(
            self.mock_connector,
            self.mock_tracer,
            "sandbox-client",
        )
        self.mock_filesystem_cls.assert_called_once_with(
            self.mock_connector,
            self.mock_tracer,
            "sandbox-client",
        )

        self.assertEqual(self.sandbox.claim_name, self.claim_name)
        self.assertEqual(self.sandbox.sandbox_id, self.sandbox_id)
        self.assertEqual(self.sandbox.namespace, self.namespace)
        self.assertEqual(self.sandbox.connection_config, self.connection_config)
        self.assertFalse(self.sandbox._is_closed)

    def test_init_requires_connection_config(self):
        """Tests that AsyncSandbox requires an explicit connection configuration."""
        with self.assertRaises(ValueError) as ctx:
            AsyncSandbox(
                claim_name="custom-claim",
                sandbox_id="custom-id",
                namespace="custom-ns",
                connection_config=None,
            )
        self.assertIn("connection_config is required", str(ctx.exception))

    @patch("k8s_agent_sandbox.async_sandbox.AsyncFilesystem")
    @patch("k8s_agent_sandbox.async_sandbox.AsyncCommandExecutor")
    @patch("k8s_agent_sandbox.async_sandbox.create_tracer_manager")
    @patch("k8s_agent_sandbox.async_sandbox.AsyncSandboxConnector")
    @patch("k8s_agent_sandbox.async_sandbox.AsyncK8sHelper")
    def test_init_with_custom_args(
        self,
        mock_k8s_helper,
        mock_connector,
        mock_create_tracer_manager,
        mock_command_executor,
        mock_filesystem,
    ):
        """Tests sandbox initialization with custom arguments."""
        mock_k8s_helper_instance = MagicMock()
        mock_connection_config = MagicMock()
        mock_tracer_config = SandboxTracerConfig(trace_service_name="custom-tracer")
        mock_tracer, mock_manager = MagicMock(), MagicMock()
        mock_create_tracer_manager.return_value = (mock_manager, mock_tracer)

        sandbox = AsyncSandbox(
            sandbox_id="custom-id",
            namespace="custom-ns",
            claim_name="custom-claim",
            connection_config=mock_connection_config,
            tracer_config=mock_tracer_config,
            k8s_helper=mock_k8s_helper_instance,
        )

        mock_k8s_helper.assert_not_called()
        self.assertEqual(sandbox.k8s_helper, mock_k8s_helper_instance)

        mock_connector.assert_called_once_with(
            sandbox_id="custom-id",
            namespace="custom-ns",
            connection_config=mock_connection_config,
            k8s_helper=mock_k8s_helper_instance,
            get_pod_ip=sandbox.get_pod_ip,
            get_pod_name=sandbox.get_pod_name,
            get_service_fqdn=sandbox.get_service_fqdn,
        )

        mock_create_tracer_manager.assert_called_once_with(mock_tracer_config)
        mock_command_executor.assert_called_once_with(
            mock_connector.return_value,
            mock_tracer,
            "custom-tracer",
        )
        mock_filesystem.assert_called_once_with(
            mock_connector.return_value,
            mock_tracer,
            "custom-tracer",
        )

    async def test_get_pod_name_with_annotation(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "metadata": {
                "annotations": {
                    "agents.x-k8s.io/pod-name": "annotated-pod-name",
                },
            },
        }
        self.assertEqual(await self.sandbox.get_pod_name(), "annotated-pod-name")

    async def test_get_pod_name_fallback(self):
        self.mock_k8s_helper.get_sandbox.return_value = None
        self.assertEqual(await self.sandbox.get_pod_name(), self.sandbox_id)

    async def test_get_pod_name_empty_annotation_falls_back(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "metadata": {
                "annotations": {
                    "agents.x-k8s.io/pod-name": "",
                },
            },
        }
        self.assertEqual(await self.sandbox.get_pod_name(), self.sandbox_id)

        # The fallback value is cached and not re-queried from Kubernetes.
        self.mock_k8s_helper.get_sandbox.reset_mock()
        self.assertEqual(await self.sandbox.get_pod_name(), self.sandbox_id)
        self.mock_k8s_helper.get_sandbox.assert_not_awaited()

    async def test_get_pod_name_caching(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "metadata": {
                "annotations": {
                    "agents.x-k8s.io/pod-name": "cached-pod-name",
                },
            },
        }
        self.assertEqual(await self.sandbox.get_pod_name(), "cached-pod-name")

        self.mock_k8s_helper.get_sandbox.reset_mock()
        self.assertEqual(await self.sandbox.get_pod_name(), "cached-pod-name")
        self.mock_k8s_helper.get_sandbox.assert_not_awaited()

    async def test_status_not_found(self):
        self.mock_k8s_helper.get_sandbox.return_value = None
        status, message = await self.sandbox.status()

        self.assertEqual(status, "SandboxNotFound")
        self.assertEqual(message, "Sandbox object not found in Kubernetes.")
        self.mock_k8s_helper.get_sandbox.assert_awaited_once_with(
            self.sandbox_id,
            self.namespace,
        )

    async def test_status_ready(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "conditions": [
                    {"type": "Ready", "status": "True", "message": ""},
                ],
            },
        }
        status, message = await self.sandbox.status()

        self.assertEqual(status, "SandboxReady")
        self.assertEqual(message, "")

    async def test_status_not_ready_with_message(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "conditions": [
                    {
                        "type": "Ready",
                        "status": "False",
                        "message": "Pod is initializing",
                    },
                ],
            },
        }
        status, message = await self.sandbox.status()

        self.assertEqual(status, "SandboxNotReady")
        self.assertEqual(message, "Pod is initializing")

    async def test_status_no_ready_condition(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "conditions": [
                    {"type": "PodScheduled", "status": "True"},
                ],
            },
        }
        status, message = await self.sandbox.status()

        self.assertEqual(status, "SandboxNotReady")
        self.assertEqual(message, "Unknown message")

    async def test_get_pod_ip(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "podIPs": ["10.244.0.5", "fd00::5"],
            },
        }
        self.assertEqual(await self.sandbox.get_pod_ip(), "10.244.0.5")

    async def test_get_pod_ip_returns_none_when_missing(self):
        self.mock_k8s_helper.get_sandbox.return_value = {"status": {}}
        self.assertIsNone(await self.sandbox.get_pod_ip())

    async def test_get_service_fqdn_uses_status(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {"serviceFQDN": "sandbox.agents.svc.example.internal"}
        }
        self.assertEqual(
            await self.sandbox.get_service_fqdn(),
            "sandbox.agents.svc.example.internal",
        )

    async def test_get_service_fqdn_returns_none_when_missing(self):
        self.mock_k8s_helper.get_sandbox.return_value = {"status": {}}
        self.assertIsNone(await self.sandbox.get_service_fqdn())

    def test_properties(self):
        """Tests the commands and files properties."""
        self.assertEqual(self.sandbox.commands, self.mock_command_executor)
        self.assertEqual(self.sandbox.files, self.mock_filesystem)

    def test_is_active(self):
        """Tests the is_active property."""
        self.assertTrue(self.sandbox.is_active)
        self.sandbox._is_closed = True
        self.assertFalse(self.sandbox.is_active)

    def test_close_for_atexit(self):
        """Atexit cleanup delegates without awaiting the connector."""
        self.mock_connector._close_for_atexit = MagicMock()

        self.sandbox._close_for_atexit()

        self.mock_connector._close_for_atexit.assert_called_once_with()
        self.assertIsNone(self.sandbox.commands)
        self.assertIsNone(self.sandbox.files)
        self.assertTrue(self.sandbox._is_closed)

    async def test_close_connection(self):
        """Tests the public close_connection method."""
        await self.sandbox.close_connection()

        self.mock_connector.close.assert_awaited_once()
        self.assertIsNone(self.sandbox.commands)
        self.assertIsNone(self.sandbox.files)
        self.mock_tracer_manager.end_lifecycle_span.assert_called_once()
        self.assertTrue(self.sandbox._is_closed)

        self.mock_connector.close.reset_mock()
        await self.sandbox.close_connection()
        self.mock_connector.close.assert_not_awaited()

    @patch("k8s_agent_sandbox.async_sandbox.logger.error")
    async def test_close_connection_with_tracing_error(self, mock_logging_error):
        """Tests close_connection with an error in tracing."""
        self.mock_tracer_manager.end_lifecycle_span.side_effect = Exception(
            "Tracer error",
        )
        await self.sandbox.close_connection()

        self.mock_connector.close.assert_awaited_once()
        self.assertTrue(self.sandbox._is_closed)
        mock_logging_error.assert_called_once_with(
            "Failed to end tracing span: Tracer error",
        )

    async def test_terminate(self):
        """Tests the terminate method."""
        with patch.object(
            self.sandbox,
            "close_connection",
            new_callable=AsyncMock,
        ) as mock_close:
            await self.sandbox.terminate()
            mock_close.assert_awaited_once()

        self.mock_k8s_helper.delete_sandbox_claim.assert_awaited_once_with(
            self.claim_name,
            self.namespace,
        )
        self.assertIsNone(self.sandbox.claim_name)

    async def test_get_sandbox_name_hash_from_k8s(self):
        """Tests retrieving sandbox name hash from status.selector when it is present."""
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "selector": "agents.x-k8s.io/sandbox-name-hash=abc12345",
            },
        }
        self.assertEqual(await self.sandbox.get_sandbox_name_hash(), "abc12345")
        self.mock_k8s_helper.get_sandbox.assert_awaited_once_with(
            self.sandbox_id,
            self.namespace,
            _request_timeout=None,
        )

    async def test_get_sandbox_name_hash_returns_none_when_selector_missing(self):
        """Tests that get_sandbox_name_hash returns None when status.selector is missing."""
        self.mock_k8s_helper.get_sandbox.return_value = {"status": {}}
        self.assertIsNone(await self.sandbox.get_sandbox_name_hash())
        self.mock_k8s_helper.get_sandbox.assert_awaited_once_with(
            self.sandbox_id,
            self.namespace,
            _request_timeout=None,
        )

    async def test_get_sandbox_name_hash_caching(self):
        """Tests that sandbox name hash is cached and does not query Kubernetes repeatedly."""
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "selector": "agents.x-k8s.io/sandbox-name-hash=mycachedhash",
            },
        }
        self.assertEqual(await self.sandbox.get_sandbox_name_hash(), "mycachedhash")

        self.mock_k8s_helper.get_sandbox.reset_mock()
        self.assertEqual(await self.sandbox.get_sandbox_name_hash(), "mycachedhash")
        self.mock_k8s_helper.get_sandbox.assert_not_awaited()

    async def test_get_sandbox_name_hash_with_combined_selector(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "metadata": {"name": "sandbox-633"},
            "status": {"selector": "agents.x-k8s.io/sandbox-name-hash=004575dd,agents.x-k8s.io/sandbox-uid=sandbox-uid"},
        }
        self.assertEqual(await self.sandbox.get_sandbox_name_hash(), "004575dd")
        self.assertEqual(await self.sandbox.get_sandbox_name_hash(), "004575dd")
        self.mock_k8s_helper.get_sandbox.assert_awaited_once_with(
            self.sandbox_id, self.namespace, _request_timeout=None,
        )

    async def test_get_sandbox_name_hash_forwards_request_timeout(self):
        self.sandbox._sandbox_name_hash = None
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {"selector": "agents.x-k8s.io/sandbox-name-hash=abc12345"},
        }
        self.assertEqual(await self.sandbox.get_sandbox_name_hash(request_timeout=7), "abc12345")
        self.mock_k8s_helper.get_sandbox.assert_awaited_once_with(
            self.sandbox_id, self.namespace, _request_timeout=7,
        )


def _mock_json_response(payload):
    """Build a MagicMock shaped like an httpx.Response for /health & /metadata.

    ``.json()`` on httpx is synchronous even on an async response, so a plain
    MagicMock (not AsyncMock) with ``return_value`` matches the real API.
    """
    response = MagicMock()
    response.json.return_value = payload
    return response


class _AsyncSandboxRuntimeTestBase(unittest.IsolatedAsyncioTestCase):
    """Shared setUp for ``AsyncSandbox.health()`` / ``metadata()`` cases."""

    @patch("k8s_agent_sandbox.async_sandbox.AsyncFilesystem")
    @patch("k8s_agent_sandbox.async_sandbox.AsyncCommandExecutor")
    @patch("k8s_agent_sandbox.async_sandbox.create_tracer_manager")
    @patch("k8s_agent_sandbox.async_sandbox.AsyncSandboxConnector")
    @patch("k8s_agent_sandbox.async_sandbox.AsyncK8sHelper")
    def setUp(self, mock_k8s_helper, mock_connector, mock_create_tracer_manager,
              mock_command_executor, mock_filesystem):
        self.mock_connector = mock_connector.return_value
        self.mock_connector.send_request = AsyncMock()
        self.mock_connector.close = AsyncMock()
        self.mock_connector.is_sandboxd = MagicMock(return_value=True)
        mock_create_tracer_manager.return_value = (MagicMock(), None)
        self.sandbox = AsyncSandbox(
            claim_name="c",
            sandbox_id="s",
            namespace="n",
            connection_config=SandboxDirectConnectionConfig(
                api_url="http://test-router:8080"),
        )


class TestAsyncSandboxHealth(_AsyncSandboxRuntimeTestBase):

    async def test_health_calls_v1_endpoint(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"status": "ok", "uptime_seconds": 42})
        await self.sandbox.health()
        self.mock_connector.send_request.assert_awaited_once_with(
            "GET", "v1/health", timeout=60)

    async def test_health_returns_parsed_model(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"status": "ok", "uptime_seconds": 42})
        result = await self.sandbox.health()
        self.assertEqual(result, SandboxHealth(status="ok", uptime_seconds=42))

    async def test_health_missing_uptime_raises(self):
        # uptime_seconds is required, matching the Go and TypeScript SDKs:
        # sandboxd always serves it, so a body without it is malformed.
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"status": "ok"})
        with self.assertRaises(ValidationError):
            await self.sandbox.health()

    async def test_health_negative_uptime_raises(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"status": "ok", "uptime_seconds": -1})
        with self.assertRaises(ValidationError):
            await self.sandbox.health()

    async def test_health_legacy_runtime_raises(self):
        self.mock_connector.is_sandboxd.return_value = False
        with self.assertRaises(NotImplementedError):
            await self.sandbox.health()
        self.mock_connector.send_request.assert_not_awaited()

    async def test_health_honors_custom_timeout(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"status": "ok", "uptime_seconds": 42})
        await self.sandbox.health(timeout=5)
        _, kwargs = self.mock_connector.send_request.call_args
        self.assertEqual(kwargs["timeout"], 5)


class TestAsyncSandboxMetadata(_AsyncSandboxRuntimeTestBase):

    async def test_metadata_calls_v1_endpoint(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"env": {}})
        await self.sandbox.metadata()
        self.mock_connector.send_request.assert_awaited_once_with(
            "GET", "v1/metadata", timeout=60)

    async def test_metadata_returns_parsed_model(self):
        env = {"SANDBOX_ID": "abc", "WORKSPACE": "/w"}
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"env": env})
        result = await self.sandbox.metadata()
        self.assertEqual(result, SandboxMetadata(env=env))

    async def test_metadata_missing_env_is_empty(self):
        self.mock_connector.send_request.return_value = _mock_json_response({})
        self.assertEqual(
            await self.sandbox.metadata(), SandboxMetadata(env={}))

    async def test_metadata_null_env_is_empty(self):
        # Explicit null env — normalize to {} so callers don't have to
        # branch on None.
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"env": None})
        self.assertEqual(
            await self.sandbox.metadata(), SandboxMetadata(env={}))

    async def test_metadata_legacy_runtime_raises(self):
        self.mock_connector.is_sandboxd.return_value = False
        with self.assertRaises(NotImplementedError):
            await self.sandbox.metadata()
        self.mock_connector.send_request.assert_not_awaited()

    async def test_metadata_honors_custom_timeout(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"env": {}})
        await self.sandbox.metadata(timeout=7)
        _, kwargs = self.mock_connector.send_request.call_args
        self.assertEqual(kwargs["timeout"], 7)


class TestAsyncSandboxTerminateIdempotent(unittest.IsolatedAsyncioTestCase):
    """`AsyncSandbox.terminate()` must be idempotent."""

    @patch("k8s_agent_sandbox.async_sandbox.AsyncFilesystem")
    @patch("k8s_agent_sandbox.async_sandbox.AsyncCommandExecutor")
    @patch("k8s_agent_sandbox.async_sandbox.create_tracer_manager")
    @patch("k8s_agent_sandbox.async_sandbox.AsyncSandboxConnector")
    def _build_sandbox(self, mock_connector, mock_tracer, mock_cmd, mock_files, **options):
        mock_connector.return_value.close = AsyncMock()
        mock_tracer.return_value = (MagicMock(), MagicMock())
        k8s_helper = MagicMock()
        k8s_helper.delete_sandbox_claim = AsyncMock()
        k8s_helper.get_sandbox = AsyncMock()
        return (
            AsyncSandbox(
                claim_name="my-claim",
                sandbox_id="my-claim",
                namespace="demo",
                connection_config=SandboxDirectConnectionConfig(
                    api_url="http://test-router:8080",
                ),
                tracer_config=SandboxTracerConfig(),
                k8s_helper=k8s_helper,
                **options,
            ),
            k8s_helper,
        )

    async def test_second_terminate_does_not_redelete(self):
        sandbox, helper = self._build_sandbox()

        await sandbox.terminate()
        self.assertEqual(helper.delete_sandbox_claim.await_count, 1)
        self.assertIsNone(sandbox.claim_name)

        await sandbox.terminate()
        self.assertEqual(helper.delete_sandbox_claim.await_count, 1)

    async def test_terminate_wait_uses_the_waiting_delete(self):
        sandbox, helper = self._build_sandbox(wait_for_termination=True, termination_timeout=10)
        helper.get_sandbox_claim = AsyncMock(return_value={"metadata": {"uid": "u1"}})
        helper.delete_sandbox_claim_and_wait = AsyncMock()

        with patch("k8s_agent_sandbox.async_sandbox.time", MagicMock(monotonic=MagicMock(side_effect=[0, 3]))):
            await sandbox.terminate()

        # The initial GET spends part of the budget, so the wait gets the rest.
        helper.delete_sandbox_claim_and_wait.assert_awaited_once_with("my-claim", "demo", 7, "u1")
        helper.delete_sandbox_claim.assert_not_awaited()
        self.assertIsNone(sandbox.claim_name)

    async def test_terminate_wait_skips_delete_when_claim_is_gone(self):
        sandbox, helper = self._build_sandbox(wait_for_termination=True, termination_timeout=10)
        helper.get_sandbox_claim = AsyncMock(return_value=None)
        helper.delete_sandbox_claim_and_wait = AsyncMock()

        await sandbox.terminate()

        helper.delete_sandbox_claim_and_wait.assert_not_awaited()
        self.assertIsNone(sandbox.claim_name)

    async def test_terminate_wait_retry_keeps_the_first_claim_uid(self):
        sandbox, helper = self._build_sandbox(wait_for_termination=True, termination_timeout=10)
        helper.get_sandbox_claim = AsyncMock(side_effect=[{"metadata": {"uid": "u1"}}, {"metadata": {"uid": "u2"}}])
        helper.delete_sandbox_claim_and_wait = AsyncMock(side_effect=[TimeoutError("still there"), None])

        with self.assertRaises(TimeoutError):
            await sandbox.terminate()
        self.assertEqual(sandbox.claim_name, "my-claim")
        await sandbox.terminate()

        self.assertEqual(helper.get_sandbox_claim.await_count, 1)
        self.assertEqual(
            [c.args[3] for c in helper.delete_sandbox_claim_and_wait.await_args_list], ["u1", "u1"])

    async def test_overlapping_terminates_keep_the_first_claim_uid(self):
        sandbox, helper = self._build_sandbox(wait_for_termination=True, termination_timeout=10)
        release_second = asyncio.Event()
        gets = []

        async def get_claim(*_):
            gets.append(None)
            if len(gets) == 1:
                await asyncio.sleep(0)
                return {"metadata": {"uid": "u1"}}
            await release_second.wait()
            return {"metadata": {"uid": "u2"}}

        helper.get_sandbox_claim = get_claim
        helper.delete_sandbox_claim_and_wait = AsyncMock(side_effect=[TimeoutError("still there"), None])

        first = asyncio.create_task(sandbox.terminate())
        second = asyncio.create_task(sandbox.terminate())
        with self.assertRaises(TimeoutError):
            await first
        release_second.set()
        await second

        self.assertEqual(
            [c.args[3] for c in helper.delete_sandbox_claim_and_wait.await_args_list], ["u1", "u1"])

    async def test_terminate_retry_without_wait_keeps_the_first_claim_uid(self):
        sandbox, helper = self._build_sandbox(wait_for_termination=True, termination_timeout=10)
        helper.get_sandbox_claim = AsyncMock(return_value={"metadata": {"uid": "u1"}})
        helper.delete_sandbox_claim_and_wait = AsyncMock(side_effect=TimeoutError("still there"))
        helper.delete_pinned_sandbox_claim = AsyncMock()

        with self.assertRaises(TimeoutError):
            await sandbox.terminate()
        sandbox._wait_for_termination = False
        await sandbox.terminate()

        helper.delete_pinned_sandbox_claim.assert_awaited_once_with("my-claim", "demo", "u1")
        helper.delete_sandbox_claim.assert_not_awaited()
        self.assertIsNone(sandbox.claim_name)

    async def test_failed_terminate_preserves_claim_name_for_retry(self):
        sandbox, helper = self._build_sandbox()

        helper.delete_sandbox_claim.side_effect = RuntimeError("transient 500")

        with self.assertRaisesRegex(RuntimeError, "transient 500"):
            await sandbox.terminate()

        self.assertEqual(sandbox.claim_name, "my-claim")
        self.assertEqual(helper.delete_sandbox_claim.await_count, 1)

        helper.delete_sandbox_claim.side_effect = None
        await sandbox.terminate()
        self.assertEqual(helper.delete_sandbox_claim.await_count, 2)
        self.assertIsNone(sandbox.claim_name)


CALLBACK_MODES = {
    "direct": SandboxDirectConnectionConfig(api_url="http://sandbox.invalid"),
    "in-cluster": SandboxInClusterConnectionConfig(),
    "sandboxd-pod-tunnel": SandboxdPodTunnelConnectionConfig(),
    "sandboxd-in-cluster": SandboxdInClusterConnectionConfig(mode="in-cluster-pod-ip"),
}


@pytest.mark.asyncio
@pytest.mark.parametrize("config", CALLBACK_MODES.values(), ids=CALLBACK_MODES.keys())
async def test_closed_handle_is_freed_without_the_cycle_collector(config):
    # With the collector off, only reference counting can free the handle.
    gc.disable()
    try:
        sandbox = AsyncSandbox("claim", "sandbox-id", "ns", connection_config=config, k8s_helper=MagicMock())
        handle, connector = weakref.ref(sandbox), weakref.ref(sandbox.connector)
        await sandbox.close_connection()
        del sandbox
        assert handle() is None
        assert connector() is None
    finally:
        gc.enable()


if __name__ == "__main__":
    unittest.main()
