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

import gc
import threading
import unittest
import weakref

from unittest.mock import ANY, MagicMock, call, patch

import pytest

from pydantic import ValidationError

from k8s_agent_sandbox.exceptions import SandboxError, SandboxNotFoundError
from k8s_agent_sandbox.sandbox import Sandbox
from k8s_agent_sandbox.models import (
    SandboxDirectConnectionConfig,
    SandboxHealth,
    SandboxInClusterConnectionConfig,
    SandboxLocalTunnelConnectionConfig,
    SandboxMetadata,
    SandboxTracerConfig,
    SandboxdInClusterConnectionConfig,
    SandboxdPodTunnelConnectionConfig,
)
from k8s_agent_sandbox.utils import select_pod_ip


class TestSandbox(unittest.TestCase):

    @patch('k8s_agent_sandbox.sandbox.Filesystem')
    @patch('k8s_agent_sandbox.sandbox.CommandExecutor')
    @patch('k8s_agent_sandbox.sandbox.create_tracer_manager')
    @patch('k8s_agent_sandbox.sandbox.SandboxConnector')
    @patch('k8s_agent_sandbox.sandbox.K8sHelper')
    def setUp(self, mock_k8s_helper, mock_connector, mock_create_tracer_manager, mock_command_executor, mock_filesystem):
        self.mock_k8s_helper_cls = mock_k8s_helper
        self.mock_connector_cls = mock_connector
        self.mock_create_tracer_manager_func = mock_create_tracer_manager
        self.mock_command_executor_cls = mock_command_executor
        self.mock_filesystem_cls = mock_filesystem

        self.mock_k8s_helper = mock_k8s_helper.return_value
        self.mock_connector = mock_connector.return_value
        self.mock_tracer_manager = MagicMock()
        self.mock_tracer = MagicMock()
        mock_create_tracer_manager.return_value = (self.mock_tracer_manager, self.mock_tracer)
        self.mock_command_executor = mock_command_executor.return_value
        self.mock_filesystem = mock_filesystem.return_value

        self.sandbox_id = "test-sandbox"
        self.namespace = "test-namespace"
        self.claim_name = "test-claim"

        self.sandbox = Sandbox(
            claim_name=self.claim_name,
            sandbox_id=self.sandbox_id,
            namespace=self.namespace,
        )

    RUNNING = {"metadata": {"uid": "original", "generation": 1}}
    SUSPENDED = {"metadata": {"uid": "original", "generation": 2}, "spec": {"operatingMode": "Suspended"}}

    def test_suspend_then_resume(self):
        resumed = {"metadata": {"uid": "original", "generation": 3}}
        self.mock_k8s_helper.get_sandbox.side_effect = [self.RUNNING, self.SUSPENDED, self.SUSPENDED, resumed]
        self.mock_k8s_helper.patch_sandbox_operating_mode.side_effect = [self.SUSPENDED, resumed]
        calls = MagicMock()
        calls.attach_mock(self.mock_k8s_helper.patch_sandbox_operating_mode, "patch")
        calls.attach_mock(self.mock_connector.close, "close")
        calls.attach_mock(self.mock_k8s_helper.wait_for_sandbox_ready, "wait")

        self.sandbox.suspend()
        self.sandbox.resume()

        self.assertEqual(calls.mock_calls, [
            call.patch(self.sandbox_id, self.namespace, "Suspended", "original"),
            call.close(),
            call.wait(self.sandbox_id, self.namespace, ANY, condition="Suspended", min_generation=2),
            call.patch(self.sandbox_id, self.namespace, "Running", "original"),
            call.close(),
            call.wait(self.sandbox_id, self.namespace, ANY, condition="Ready", min_generation=3),
        ])
        self.assertTrue(self.sandbox.is_active)

    def test_is_suspended_reports_requested_mode(self):
        self.mock_k8s_helper.get_sandbox.side_effect = [self.RUNNING, self.SUSPENDED]
        self.assertFalse(self.sandbox.is_suspended())
        self.assertTrue(self.sandbox.is_suspended())

    def test_suspend_rejects_replaced_sandbox(self):
        self.mock_k8s_helper.get_sandbox.side_effect = [self.RUNNING, {"metadata": {"uid": "replacement"}}]
        self.sandbox.is_suspended()
        with self.assertRaises(SandboxNotFoundError):
            self.sandbox.suspend()

    def test_suspend_rejects_mode_changed_during_wait(self):
        self.mock_k8s_helper.get_sandbox.return_value = self.RUNNING
        self.mock_k8s_helper.patch_sandbox_operating_mode.return_value = self.SUSPENDED
        with self.assertRaisesRegex(SandboxError, "changed operating mode"):
            self.sandbox.suspend()

    def test_resume_times_out_while_lifecycle_lock_held(self):
        with self.sandbox._lifecycle_lock, self.assertRaisesRegex(TimeoutError, "lifecycle lock"):
            self.sandbox.resume(timeout=0)
    def test_suspend_rejects_closed_handle(self):
        self.sandbox.close_connection()
        with self.assertRaisesRegex(RuntimeError, "closed"):
            self.sandbox.suspend()

    def test_init_with_defaults(self):
        """Tests sandbox initialization with default configurations."""
        self.mock_k8s_helper_cls.assert_called_once()

        self.mock_connector_cls.assert_called_once()
        args, kwargs = self.mock_connector_cls.call_args
        self.assertEqual(kwargs['sandbox_id'], self.sandbox_id)
        self.assertEqual(kwargs['namespace'], self.namespace)
        self.assertIsInstance(kwargs['connection_config'], SandboxLocalTunnelConnectionConfig)
        self.assertEqual(kwargs['k8s_helper'], self.mock_k8s_helper)

        self.mock_create_tracer_manager_func.assert_called_once()
        self.assertIsInstance(self.mock_create_tracer_manager_func.call_args[0][0], SandboxTracerConfig)

        self.mock_command_executor_cls.assert_called_once_with(self.mock_connector, self.mock_tracer, 'sandbox-client')
        self.mock_filesystem_cls.assert_called_once_with(self.mock_connector, self.mock_tracer, 'sandbox-client')

        self.assertEqual(self.sandbox.claim_name, self.claim_name)
        self.assertEqual(self.sandbox.sandbox_id, self.sandbox_id)
        self.assertEqual(self.sandbox.namespace, self.namespace)
        self.assertFalse(self.sandbox._is_closed)

    @patch('k8s_agent_sandbox.sandbox.Filesystem')
    @patch('k8s_agent_sandbox.sandbox.CommandExecutor')
    @patch('k8s_agent_sandbox.sandbox.create_tracer_manager')
    @patch('k8s_agent_sandbox.sandbox.SandboxConnector')
    @patch('k8s_agent_sandbox.sandbox.K8sHelper')
    def test_init_with_custom_args(self, mock_k8s_helper, mock_connector, mock_create_tracer_manager, mock_command_executor, mock_filesystem):
        """Tests sandbox initialization with custom arguments."""
        mock_k8s_helper_instance = MagicMock()
        mock_connection_config = MagicMock()
        mock_tracer_config = SandboxTracerConfig(trace_service_name="custom-tracer")
        mock_tracer, mock_manager = MagicMock(), MagicMock()
        mock_create_tracer_manager.return_value = (mock_manager, mock_tracer)

        sandbox = Sandbox(
            sandbox_id="custom-id",
            namespace="custom-ns",
            claim_name="custom-claim",
            connection_config=mock_connection_config,
            tracer_config=mock_tracer_config,
            k8s_helper=mock_k8s_helper_instance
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
        mock_command_executor.assert_called_once_with(mock_connector.return_value, mock_tracer, "custom-tracer")
        mock_filesystem.assert_called_once_with(mock_connector.return_value, mock_tracer, "custom-tracer")

    @patch('k8s_agent_sandbox.sandbox.Filesystem')
    @patch('k8s_agent_sandbox.sandbox.CommandExecutor')
    @patch('k8s_agent_sandbox.sandbox.create_tracer_manager')
    @patch('k8s_agent_sandbox.sandbox.SandboxConnector')
    @patch('k8s_agent_sandbox.sandbox.K8sHelper')
    def test_in_cluster_passes_pod_ip_callback(
        self,
        mock_k8s_helper,
        mock_connector,
        mock_create_tracer_manager,
        mock_command_executor,
        mock_filesystem,
    ):
        config = SandboxInClusterConnectionConfig()
        mock_create_tracer_manager.return_value = (MagicMock(), MagicMock())

        sandbox = Sandbox(
            claim_name=self.claim_name,
            sandbox_id=self.sandbox_id,
            namespace=self.namespace,
            connection_config=config,
        )

        callback = mock_connector.call_args.kwargs["get_pod_ip"]
        self.assertIs(callback.__self__, sandbox)
        self.assertIs(callback.__func__, Sandbox.get_pod_ip)

    def test_get_pod_name_with_annotation(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "metadata": {
                "annotations": {
                    'agents.x-k8s.io/pod-name': "annotated-pod-name"
                }
            }
        }
        self.assertEqual(self.sandbox.get_pod_name(), "annotated-pod-name")

    def test_get_pod_name_fallback(self):
        self.mock_k8s_helper.get_sandbox.return_value = None
        self.assertEqual(self.sandbox.get_pod_name(), self.sandbox_id)

    def test_get_pod_name_empty_annotation_falls_back(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "metadata": {
                "annotations": {
                    'agents.x-k8s.io/pod-name': ""
                }
            }
        }
        self.assertEqual(self.sandbox.get_pod_name(), self.sandbox_id)

        # The fallback value is cached and not re-queried from Kubernetes.
        self.mock_k8s_helper.get_sandbox.reset_mock()
        self.assertEqual(self.sandbox.get_pod_name(), self.sandbox_id)
        self.mock_k8s_helper.get_sandbox.assert_not_called()

    def test_status_not_found(self):
        self.mock_k8s_helper.get_sandbox.return_value = None
        status, message = self.sandbox.status()
        
        self.assertEqual(status, "SandboxNotFound")
        self.assertEqual(message, "Sandbox object not found in Kubernetes.")
        self.mock_k8s_helper.get_sandbox.assert_called_once_with(self.sandbox_id, self.namespace)

    def test_status_ready(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "conditions": [
                    {"type": "Ready", "status": "True", "message": ""}
                ]
            }
        }
        status, message = self.sandbox.status()
        
        self.assertEqual(status, "SandboxReady")
        self.assertEqual(message, "")

    def test_status_not_ready_with_message(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "conditions": [
                    {"type": "Ready", "status": "False", "message": "Pod is initializing"}
                ]
            }
        }
        status, message = self.sandbox.status()
        
        self.assertEqual(status, "SandboxNotReady")
        self.assertEqual(message, "Pod is initializing")

    def test_status_no_ready_condition(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "conditions": [
                    {"type": "PodScheduled", "status": "True"}
                ]
            }
        }
        status, message = self.sandbox.status()
        
        self.assertEqual(status, "SandboxNotReady")
        self.assertEqual(message, "Unknown message")

    def test_properties(self):
        """Tests the commands and files properties."""
        self.assertEqual(self.sandbox.commands, self.mock_command_executor)
        self.assertEqual(self.sandbox.files, self.mock_filesystem)

    def test_is_active(self):
        """Tests the is_active property."""
        self.assertTrue(self.sandbox.is_active)
        self.sandbox._is_closed = True
        self.assertFalse(self.sandbox.is_active)

    def test_close_connection(self):
        """Tests the public close_connection method."""
        self.sandbox.close_connection()

        self.mock_connector.close.assert_called_once()
        self.assertIsNone(self.sandbox.commands)
        self.assertIsNone(self.sandbox.files)
        self.mock_tracer_manager.end_lifecycle_span.assert_called_once()
        self.assertTrue(self.sandbox._is_closed)

        # Test idempotency
        self.mock_connector.close.reset_mock()
        self.sandbox.close_connection()
        self.mock_connector.close.assert_not_called()

    @patch('k8s_agent_sandbox.sandbox.logger.error')
    def test_close_connection_with_tracing_error(self, mock_logging_error):
        """Tests close_connection with an error in tracing."""
        self.mock_tracer_manager.end_lifecycle_span.side_effect = Exception("Tracer error")
        self.sandbox.close_connection()

        self.mock_connector.close.assert_called_once()
        self.assertTrue(self.sandbox._is_closed)
        mock_logging_error.assert_called_once_with("Failed to end tracing span: Tracer error")

    def test_terminate(self):
        """Tests the terminate method."""
        with patch.object(self.sandbox, 'close_connection') as mock_close:
            self.sandbox.terminate()
            mock_close.assert_called_once()

        self.mock_k8s_helper.delete_sandbox_claim.assert_called_once_with(self.claim_name, self.namespace)

    def test_get_sandbox_name_hash_from_k8s(self):
        """Tests retrieving sandbox name hash from status.selector when it is present."""
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "selector": "agents.x-k8s.io/sandbox-name-hash=abc12345"
            }
        }
        # Verify it returns correct parsed hash
        self.assertEqual(self.sandbox.get_sandbox_name_hash(), "abc12345")
        self.mock_k8s_helper.get_sandbox.assert_called_once_with(
            self.sandbox_id, self.namespace, _request_timeout=None
        )

    def test_get_sandbox_name_hash_returns_none_when_selector_missing(self):
        """Tests that get_sandbox_name_hash returns None when status.selector is missing."""
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {}
        }
        self.assertIsNone(self.sandbox.get_sandbox_name_hash())
        self.mock_k8s_helper.get_sandbox.assert_called_once_with(
            self.sandbox_id, self.namespace, _request_timeout=None
        )

    def test_get_sandbox_name_hash_with_combined_selector(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "metadata": {"name": "sandbox-633"},
            "status": {"selector": "agents.x-k8s.io/sandbox-name-hash=004575dd,agents.x-k8s.io/sandbox-uid=sandbox-uid"},
        }
        self.assertEqual(self.sandbox.get_sandbox_name_hash(), "004575dd")
        self.assertEqual(self.sandbox.get_sandbox_name_hash(), "004575dd")
        self.mock_k8s_helper.get_sandbox.assert_called_once_with(
            self.sandbox_id, self.namespace, _request_timeout=None
        )


    def test_get_sandbox_name_hash_caching(self):
        """Tests that sandbox name hash is cached and does not query Kubernetes repeatedly."""
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "selector": "agents.x-k8s.io/sandbox-name-hash=mycachedhash"
            }
        }
        # Call it once to populate cache
        self.assertEqual(self.sandbox.get_sandbox_name_hash(), "mycachedhash")
        
        # Reset mock and call again - it should return cached value without querying K8s helper again
        self.mock_k8s_helper.get_sandbox.reset_mock()
        self.assertEqual(self.sandbox.get_sandbox_name_hash(), "mycachedhash")
        self.mock_k8s_helper.get_sandbox.assert_not_called()

    def test_get_sandbox_name_hash_forwards_request_timeout(self):
        self.sandbox._sandbox_name_hash = None
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {"selector": "agents.x-k8s.io/sandbox-name-hash=abc12345"}
        }
        self.assertEqual(self.sandbox.get_sandbox_name_hash(request_timeout=7), "abc12345")
        self.mock_k8s_helper.get_sandbox.assert_called_once_with(
            self.sandbox_id, self.namespace, _request_timeout=7
        )

    def test_get_pod_ip(self):
        """Tests that get_pod_ip returns the pod IP when present."""
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "podIPs": ["10.244.0.42"]
            }
        }
        self.assertEqual(self.sandbox.get_pod_ip(), "10.244.0.42")

    def test_get_pod_ip_prioritization_and_normalization(self):
        """Tests that get_pod_ip uses select_pod_ip to prioritize and normalize IPs."""
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {
                "podIPs": ["::ffff:10.244.0.42", "2001:db8::1"]
            }
        }
        self.assertEqual(self.sandbox.get_pod_ip(), "10.244.0.42")

    def test_get_service_fqdn_uses_status_and_preserves_cluster_domain(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {"serviceFQDN": "my-sandbox.dev.svc.example.internal"}
        }
        self.assertEqual(
            self.sandbox.get_service_fqdn(), "my-sandbox.dev.svc.example.internal"
        )

    def test_get_service_fqdn_returns_none_when_missing(self):
        self.mock_k8s_helper.get_sandbox.return_value = {"status": {}}
        self.assertIsNone(self.sandbox.get_service_fqdn())


def _mock_json_response(payload):
    """Build a MagicMock shaped like a requests.Response for /health & /metadata."""
    response = MagicMock()
    response.json.return_value = payload
    return response


class _SandboxRuntimeTestBase(unittest.TestCase):
    """Shared setUp for ``Sandbox.health()`` / ``metadata()`` cases."""

    @patch('k8s_agent_sandbox.sandbox.Filesystem')
    @patch('k8s_agent_sandbox.sandbox.CommandExecutor')
    @patch('k8s_agent_sandbox.sandbox.create_tracer_manager')
    @patch('k8s_agent_sandbox.sandbox.SandboxConnector')
    @patch('k8s_agent_sandbox.sandbox.K8sHelper')
    def setUp(self, mock_k8s_helper, mock_connector, mock_create_tracer_manager, mock_command_executor, mock_filesystem):
        self.mock_connector = mock_connector.return_value
        self.mock_connector.is_sandboxd.return_value = True
        mock_create_tracer_manager.return_value = (MagicMock(), None)
        self.sandbox = Sandbox(
            claim_name="c", sandbox_id="s", namespace="n",
        )


class TestSandboxHealth(_SandboxRuntimeTestBase):
    """Exercises ``Sandbox.health()`` against a mocked sandboxd connector."""

    def test_health_calls_v1_endpoint(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"status": "ok", "uptime_seconds": 42})
        self.sandbox.health()
        self.mock_connector.send_request.assert_called_once_with(
            "GET", "v1/health", timeout=60)

    def test_health_returns_parsed_model(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"status": "ok", "uptime_seconds": 42})
        result = self.sandbox.health()
        self.assertEqual(result, SandboxHealth(status="ok", uptime_seconds=42))

    def test_health_missing_uptime_raises(self):
        # uptime_seconds is required, matching the Go and TypeScript SDKs:
        # sandboxd always serves it, so a body without it is malformed.
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"status": "ok"})
        with self.assertRaises(ValidationError):
            self.sandbox.health()

    def test_health_negative_uptime_raises(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"status": "ok", "uptime_seconds": -1})
        with self.assertRaises(ValidationError):
            self.sandbox.health()

    def test_health_legacy_runtime_raises(self):
        self.mock_connector.is_sandboxd.return_value = False
        with self.assertRaises(NotImplementedError):
            self.sandbox.health()
        self.mock_connector.send_request.assert_not_called()

    def test_health_honors_custom_timeout(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"status": "ok", "uptime_seconds": 42})
        self.sandbox.health(timeout=5)
        _, kwargs = self.mock_connector.send_request.call_args
        self.assertEqual(kwargs["timeout"], 5)


class TestSandboxMetadata(_SandboxRuntimeTestBase):
    """Exercises ``Sandbox.metadata()`` against a mocked sandboxd connector."""

    def test_metadata_calls_v1_endpoint(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"env": {}})
        self.sandbox.metadata()
        self.mock_connector.send_request.assert_called_once_with(
            "GET", "v1/metadata", timeout=60)

    def test_metadata_returns_parsed_model(self):
        env = {"SANDBOX_ID": "abc", "WORKSPACE": "/w"}
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"env": env})
        result = self.sandbox.metadata()
        self.assertEqual(result, SandboxMetadata(env=env))

    def test_metadata_missing_env_is_empty(self):
        # /v1/metadata's env is optional; a bare {} must decode, not raise.
        self.mock_connector.send_request.return_value = _mock_json_response({})
        self.assertEqual(self.sandbox.metadata(), SandboxMetadata(env={}))

    def test_metadata_null_env_is_empty(self):
        # Explicit null env — normalize to {} so callers don't have to
        # branch on None.
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"env": None})
        self.assertEqual(self.sandbox.metadata(), SandboxMetadata(env={}))

    def test_metadata_legacy_runtime_raises(self):
        self.mock_connector.is_sandboxd.return_value = False
        with self.assertRaises(NotImplementedError):
            self.sandbox.metadata()
        self.mock_connector.send_request.assert_not_called()

    def test_metadata_honors_custom_timeout(self):
        self.mock_connector.send_request.return_value = _mock_json_response(
            {"env": {}})
        self.sandbox.metadata(timeout=7)
        _, kwargs = self.mock_connector.send_request.call_args
        self.assertEqual(kwargs["timeout"], 7)


class TestSandboxTerminateIdempotent(unittest.TestCase):
    """`Sandbox.terminate()` must be idempotent — a second call must not
    issue a redundant DELETE."""

    @patch('k8s_agent_sandbox.sandbox.Filesystem')
    @patch('k8s_agent_sandbox.sandbox.CommandExecutor')
    @patch('k8s_agent_sandbox.sandbox.create_tracer_manager')
    @patch('k8s_agent_sandbox.sandbox.SandboxConnector')
    def _build_sandbox(self, mock_connector, mock_tracer, mock_cmd, mock_files, **options):
        mock_tracer.return_value = (MagicMock(), MagicMock())
        k8s_helper = MagicMock()
        return Sandbox(
            claim_name="my-claim",
            sandbox_id="my-claim",
            namespace="demo",
            connection_config=SandboxLocalTunnelConnectionConfig(),
            tracer_config=SandboxTracerConfig(),
            k8s_helper=k8s_helper,
            **options,
        ), k8s_helper

    def test_second_terminate_does_not_redelete(self):
        sandbox, helper = self._build_sandbox()

        sandbox.terminate()
        self.assertEqual(helper.delete_sandbox_claim.call_count, 1)
        self.assertIsNone(sandbox.claim_name)

        # Second call must be a no-op.
        sandbox.terminate()
        self.assertEqual(helper.delete_sandbox_claim.call_count, 1)

    def test_terminate_wait_uses_the_waiting_delete(self):
        sandbox, helper = self._build_sandbox(wait_for_termination=True, termination_timeout=10)
        helper.get_sandbox_claim_uid.return_value = "u1"

        with patch("k8s_agent_sandbox.sandbox.time", MagicMock(monotonic=MagicMock(side_effect=[0, 3]))):
            sandbox.terminate()

        # The initial GET spends part of the budget, so the wait gets the rest.
        helper.get_sandbox_claim_uid.assert_called_once_with("my-claim", "demo", 10)
        helper.delete_sandbox_claim_and_wait.assert_called_once_with("my-claim", "demo", 7, "u1")
        helper.delete_sandbox_claim.assert_not_called()
        self.assertIsNone(sandbox.claim_name)

    def test_terminate_wait_skips_delete_when_claim_is_gone(self):
        sandbox, helper = self._build_sandbox(wait_for_termination=True, termination_timeout=10)
        helper.get_sandbox_claim_uid.return_value = None

        sandbox.terminate()

        helper.delete_sandbox_claim_and_wait.assert_not_called()
        self.assertIsNone(sandbox.claim_name)

    def test_terminate_wait_retry_keeps_the_first_claim_uid(self):
        sandbox, helper = self._build_sandbox(wait_for_termination=True, termination_timeout=10)
        helper.get_sandbox_claim_uid.side_effect = ["u1", "u2"]
        helper.delete_sandbox_claim_and_wait.side_effect = [TimeoutError("still there"), None]

        with self.assertRaises(TimeoutError):
            sandbox.terminate()
        self.assertEqual(sandbox.claim_name, "my-claim")
        sandbox.terminate()

        self.assertEqual(helper.get_sandbox_claim_uid.call_count, 1)
        self.assertEqual(
            [c.args[3] for c in helper.delete_sandbox_claim_and_wait.call_args_list], ["u1", "u1"])

    def test_overlapping_terminates_keep_the_first_claim_uid(self):
        sandbox, helper = self._build_sandbox(wait_for_termination=True, termination_timeout=10)
        helper.delete_sandbox_claim_and_wait.side_effect = [TimeoutError("still there"), None]

        def get_uid_while_another_terminate_runs(*_):
            helper.get_sandbox_claim_uid.side_effect = ["u1"]
            with self.assertRaises(TimeoutError):
                sandbox.terminate()
            return "u2"

        helper.get_sandbox_claim_uid.side_effect = get_uid_while_another_terminate_runs
        sandbox.terminate()

        self.assertEqual(
            [c.args[3] for c in helper.delete_sandbox_claim_and_wait.call_args_list], ["u1", "u1"])

    def test_terminate_retry_without_wait_keeps_the_first_claim_uid(self):
        sandbox, helper = self._build_sandbox(wait_for_termination=True, termination_timeout=10)
        helper.get_sandbox_claim_uid.return_value = "u1"
        helper.delete_sandbox_claim_and_wait.side_effect = TimeoutError("still there")

        with self.assertRaises(TimeoutError):
            sandbox.terminate()
        sandbox._wait_for_termination = False
        sandbox.terminate()

        helper.delete_pinned_sandbox_claim.assert_called_once_with("my-claim", "demo", "u1")
        helper.delete_sandbox_claim.assert_not_called()
        self.assertIsNone(sandbox.claim_name)

    def test_failed_terminate_preserves_claim_name_for_retry(self):
        """When delete_sandbox_claim raises, claim_name must NOT be cleared —
        otherwise a transient 5xx / network blip would hide the error and
        the caller would have no handle to retry or clean up manually."""
        sandbox, helper = self._build_sandbox()

        helper.delete_sandbox_claim.side_effect = RuntimeError("transient 500")

        with self.assertRaisesRegex(RuntimeError, "transient 500"):
            sandbox.terminate()

        # claim_name must be preserved so the caller can retry.
        self.assertEqual(sandbox.claim_name, "my-claim")
        self.assertEqual(helper.delete_sandbox_claim.call_count, 1)

        # Retry succeeds and clears the handle.
        helper.delete_sandbox_claim.side_effect = None
        sandbox.terminate()
        self.assertEqual(helper.delete_sandbox_claim.call_count, 2)
        self.assertIsNone(sandbox.claim_name)



class TestSelectPodIP(unittest.TestCase):
    def test_select_pod_ip_empty(self):
        self.assertIsNone(select_pod_ip(None))
        self.assertIsNone(select_pod_ip([]))
        self.assertIsNone(select_pod_ip(["", "   "]))

    def test_select_pod_ip_single_ipv4(self):
        self.assertEqual(select_pod_ip(["10.244.0.42"]), "10.244.0.42")

    def test_select_pod_ip_single_ipv6(self):
        self.assertEqual(select_pod_ip(["2001:db8::1"]), "2001:db8::1")

    def test_select_pod_ip_dual_stack_ipv4_first(self):
        self.assertEqual(select_pod_ip(["10.244.0.42", "2001:db8::1"]), "10.244.0.42")

    def test_select_pod_ip_dual_stack_ipv6_first(self):
        self.assertEqual(select_pod_ip(["2001:db8::1", "10.244.0.42"]), "10.244.0.42")

    def test_select_pod_ip_multiple_ipv6_selects_first(self):
        self.assertEqual(select_pod_ip(["2001:db8::1", "2001:db8::2"]), "2001:db8::1")

    def test_select_pod_ip_skips_invalid(self):
        self.assertEqual(select_pod_ip(["not-a-valid-ip", "10.244.0.42"]), "10.244.0.42")
        self.assertEqual(select_pod_ip(["not-a-valid-ip", "2001:db8::1"]), "2001:db8::1")
        self.assertIsNone(select_pod_ip(["not-a-valid-ip", "bad-address"]))

    def test_select_pod_ip_whitespace_normalization(self):
        self.assertEqual(select_pod_ip(["  192.168.1.1  "]), "192.168.1.1")

    def test_select_pod_ip_ipv6_compression_normalization(self):
        self.assertEqual(select_pod_ip(["2001:db8:0:0:0:0:2:1"]), "2001:db8::2:1")

    def test_select_pod_ip_ipv4_mapped_ipv6_normalization(self):
        self.assertEqual(select_pod_ip(["::ffff:10.0.0.1"]), "10.0.0.1")

    def test_select_pod_ip_non_string(self):
        class ObjWithIP:
            def __init__(self, ip: str):
                self.ip = ip

        mixed_ips = [
            None,
            123,
            {"ip": "2001:db8::1"},
            ObjWithIP("10.244.0.42"),
        ]
        self.assertEqual(select_pod_ip(mixed_ips), "10.244.0.42")


CALLBACK_MODES = {
    "direct": SandboxDirectConnectionConfig(api_url="http://sandbox.invalid"),
    "in-cluster": SandboxInClusterConnectionConfig(),
    "sandboxd-pod-tunnel": SandboxdPodTunnelConnectionConfig(),
    "sandboxd-in-cluster": SandboxdInClusterConnectionConfig(mode="in-cluster-pod-ip"),
}


@pytest.mark.parametrize("config", CALLBACK_MODES.values(), ids=CALLBACK_MODES.keys())
def test_closed_handle_is_freed_without_the_cycle_collector(config):
    # With the collector off, only reference counting can free the handle.
    gc.disable()
    try:
        sandbox = Sandbox("claim", "sandbox-id", "ns", connection_config=config, k8s_helper=MagicMock())
        handle, connector = weakref.ref(sandbox), weakref.ref(sandbox.connector)
        sandbox.close_connection()
        del sandbox
        assert handle() is None
        assert connector() is None
    finally:
        gc.enable()


def test_callbacks_are_released_only_between_transport_operations():
    config = SandboxdInClusterConnectionConfig(mode="in-cluster-pod-ip")
    sandbox = Sandbox("claim", "sandbox-id", "ns", connection_config=config, k8s_helper=MagicMock())
    connector = sandbox.connector
    # Holding the lock stands in for a connect() on another thread that is between checking a callback and calling it.
    with connector._transport_lock:
        release = threading.Thread(target=connector._release_sandbox_callbacks)
        release.start()
        release.join(timeout=0.2)
        assert connector.strategy._get_pod_ip is not None
    release.join()
    assert connector.strategy._get_pod_ip is None
    sandbox.close_connection()


def test_request_keeps_the_pod_ip_callback_it_connected_with():
    config = SandboxDirectConnectionConfig(api_url="http://sandbox.invalid")
    sandbox = Sandbox("claim", "sandbox-id", "ns", connection_config=config, k8s_helper=MagicMock())
    sandbox.k8s_helper.get_sandbox.return_value = {"status": {"podIPs": [{"ip": "10.0.0.5"}]}}
    connector = sandbox.connector
    connector.session = MagicMock()
    connector.session.request.return_value = MagicMock(is_redirect=False, status_code=200)
    # The release stands in for a close_connection() on another thread right after the request connected.
    with patch.object(connector.strategy, "verify_connection", side_effect=connector._release_sandbox_callbacks):
        connector.send_request("GET", "health")
    assert connector.session.request.call_args.kwargs["headers"]["X-Sandbox-Pod-IP"] == "10.0.0.5"
    sandbox.close_connection()


if __name__ == '__main__':
    unittest.main()
