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

import ast
import gc
import json
import signal
import subprocess
import sys
import threading
import unittest
import weakref
from datetime import datetime, timezone
from http import HTTPStatus
from http.server import HTTPServer, BaseHTTPRequestHandler
from pathlib import Path
from unittest.mock import MagicMock, patch, ANY

import pytest
from requests.adapters import HTTPAdapter
from urllib3.util.retry import Retry

from kubernetes import config as k8s_config
from k8s_agent_sandbox.sandbox_client import SandboxClient
from k8s_agent_sandbox.sandbox import Sandbox
from k8s_agent_sandbox.connector import SandboxConnector
from k8s_agent_sandbox.models import AdditionalPodMetadata
from k8s_agent_sandbox.pod_metadata import validate_labels
from k8s_agent_sandbox.models import (
    SandboxDirectConnectionConfig,
    SandboxInClusterConnectionConfig,
    SandboxLocalTunnelConnectionConfig,
    SandboxdInClusterConnectionConfig,
)
from k8s_agent_sandbox.exceptions import (
    SandboxPortForwardError,
    SandboxRequestError,
    SandboxNotFoundError,
    SandboxMetadataError,
    SandboxWarmPoolMismatchError,
)
from k8s_agent_sandbox.k8s_helper import K8sHelper


class TestSandboxClient(unittest.TestCase):

    @patch('k8s_agent_sandbox.sandbox_client.K8sHelper')
    def setUp(self, MockK8sHelper):
        self.client = SandboxClient()
        self.mock_k8s_helper = self.client.k8s_helper
        self.mock_sandbox_class = MagicMock()
        self.client.sandbox_class = self.mock_sandbox_class

    @patch('k8s_agent_sandbox.sandbox_client.K8sHelper')
    def test_api_client_forwarded_to_k8s_helper(self, MockK8sHelper):
        sentinel = MagicMock(name="ApiClient")
        SandboxClient(api_client=sentinel)
        MockK8sHelper.assert_called_once_with(api_client=sentinel)

    @patch('uuid.uuid4')
    def test_create_sandbox_success(self, mock_uuid):
        mock_uuid.return_value.hex = '1234abcd'
        self.mock_k8s_helper.wait_for_claim_ready.return_value = "resolved-id"

        mock_sandbox_instance = MagicMock()
        self.mock_sandbox_class.return_value = mock_sandbox_instance

        with patch.object(self.client, '_create_claim') as mock_create_claim:
            # The create response's resourceVersion seeds the ready-wait
            # watch so it is served from the apiserver watch cache.
            mock_create_claim.return_value = {"metadata": {"resourceVersion": "12345"}}

            sandbox = self.client.create_sandbox("test-warmpool", "test-namespace")

            mock_create_claim.assert_called_once_with(
                "sandbox-claim-1234abcd",
                "test-warmpool",
                "test-namespace",
                labels=None,
                lifecycle=None,
                volume_claim_templates=None,
                pod_metadata=None,
                env=None,
            )
            # A single claim watch resolves the sandbox name AND readiness;
            # no separate wait on the Sandbox resource. The watch starts at
            # the created claim's resourceVersion.
            self.mock_k8s_helper.wait_for_claim_ready.assert_called_once_with(
                "sandbox-claim-1234abcd", "test-namespace", 180, resource_version="12345")
            self.mock_k8s_helper.wait_for_sandbox_ready.assert_not_called()
            self.assertEqual(sandbox, mock_sandbox_instance)
            
            # Verify the new sandbox is tracked in the registry
            self.assertEqual(len(self.client._active_connection_sandboxes), 1)
            self.assertEqual(self.client._active_connection_sandboxes[("test-namespace", "sandbox-claim-1234abcd")], mock_sandbox_instance)

    @patch('uuid.uuid4')
    def test_create_sandbox_failure_cleanup(self, mock_uuid):
        mock_uuid.return_value.hex = '1234abcd'
        self.mock_k8s_helper.wait_for_claim_ready.side_effect = Exception("Timeout Error")

        with patch.object(self.client, '_create_claim') as mock_create_claim:
            with self.assertRaises(Exception) as context:
                self.client.create_sandbox("test-warmpool", "test-namespace")
                
            self.assertEqual(str(context.exception), "Timeout Error")
            # Ensure delete_sandbox_claim is called to cleanup orphan claim on failure
            self.mock_k8s_helper.delete_sandbox_claim.assert_called_once_with("sandbox-claim-1234abcd", "test-namespace")

    @patch('uuid.uuid4')
    def test_create_sandbox_interrupt_cleanup(self, mock_uuid):
        mock_uuid.return_value.hex = '1234abcd'
        self.mock_k8s_helper.wait_for_claim_ready.side_effect = KeyboardInterrupt()

        with patch.object(self.client, '_create_claim'):
            with self.assertRaises(KeyboardInterrupt):
                self.client.create_sandbox("test-warmpool", "test-namespace")

        self.mock_k8s_helper.delete_sandbox_claim.assert_called_once_with("sandbox-claim-1234abcd", "test-namespace")

    def test_get_sandbox_existing_active(self):
        mock_sandbox = MagicMock()
        mock_sandbox.is_active = True
        mock_sandbox.sandbox_id = "resolved-id"
        self.client._active_connection_sandboxes[("test-namespace", "test-claim")] = mock_sandbox
        
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"
        self.mock_k8s_helper.get_sandbox.return_value = {"metadata": {}}

        sandbox = self.client.get_sandbox("test-claim", "test-namespace")
        
        self.assertEqual(sandbox, mock_sandbox)
        self.mock_sandbox_class.assert_not_called()

        mock_inactive_sandbox = MagicMock()
        mock_inactive_sandbox.is_active = False
        mock_inactive_sandbox.sandbox_id = "resolved-id"
        self.client._active_connection_sandboxes[("test-namespace", "test-claim")] = mock_inactive_sandbox
        
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"
        self.mock_k8s_helper.get_sandbox.return_value = {"metadata": {}}
        
        mock_new_sandbox = MagicMock()
        self.mock_sandbox_class.return_value = mock_new_sandbox
        
        sandbox = self.client.get_sandbox("test-claim", "test-namespace")
        
        self.assertEqual(sandbox, mock_new_sandbox)
        self.assertEqual(self.client._active_connection_sandboxes[("test-namespace", "test-claim")], mock_new_sandbox)
        self.mock_k8s_helper.get_sandbox.assert_called_with("resolved-id", "test-namespace")
        self.mock_sandbox_class.assert_called_once()

    def test_get_sandbox_replaces_handle_when_claim_rebinds(self):
        """A claim deleted and re-created under the same name binds to a new
        sandbox, so get_sandbox must not return the old sandbox's handle."""
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "python-aaaaa"
        self.mock_k8s_helper.get_sandbox.return_value = {"metadata": {}}
        old_handle = MagicMock()
        old_handle.is_active = True
        old_handle.sandbox_id = "python-aaaaa"
        new_handle = MagicMock()
        self.mock_sandbox_class.side_effect = [old_handle, new_handle]

        self.assertIs(self.client.get_sandbox("c1", "ns"), old_handle)

        # The claim is deleted and re-created; the warm pool binds it to a new sandbox.
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "python-bbbbb"

        sandbox = self.client.get_sandbox("c1", "ns")

        self.assertIs(sandbox, new_handle)
        self.assertEqual(self.mock_sandbox_class.call_args.kwargs["sandbox_id"], "python-bbbbb")
        self.assertIs(self.client._active_connection_sandboxes[("ns", "c1")], new_handle)
        # The stale handle is closed locally; nothing is deleted server-side.
        old_handle.close_connection.assert_called_once_with()
        old_handle.terminate.assert_not_called()
        self.mock_k8s_helper.delete_sandbox_claim.assert_not_called()

    def test_get_sandbox_replaces_stale_handle_when_close_fails(self):
        """A stale handle that fails to close is still replaced, so the caller
        gets a handle for the claim's current sandbox."""
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "python-bbbbb"
        self.mock_k8s_helper.get_sandbox.return_value = {"metadata": {}}
        stale_handle = MagicMock()
        stale_handle.is_active = True
        stale_handle.sandbox_id = "python-aaaaa"
        stale_handle.close_connection.side_effect = RuntimeError("socket already gone")
        self.client._active_connection_sandboxes[("ns", "c1")] = stale_handle
        new_handle = MagicMock()
        self.mock_sandbox_class.return_value = new_handle

        with self.assertLogs("k8s_agent_sandbox.sandbox_client", level="ERROR") as logs:
            sandbox = self.client.get_sandbox("c1", "ns")

        self.assertIs(sandbox, new_handle)
        self.assertEqual(self.mock_sandbox_class.call_args.kwargs["sandbox_id"], "python-bbbbb")
        self.assertIs(self.client._active_connection_sandboxes[("ns", "c1")], new_handle)
        stale_handle.close_connection.assert_called_once_with()
        self.assertIn("socket already gone", logs.output[0])

    def test_get_sandbox_not_found_k8s_error(self):
        self.mock_k8s_helper.resolve_sandbox_name.side_effect = Exception("Not found")
        
        with self.assertRaises(RuntimeError) as context:
            self.client.get_sandbox("test-claim", "test-namespace")
            
        self.assertIn("Sandbox claim 'test-claim' not found or resolution failed in namespace 'test-namespace'", str(context.exception))

    def test_get_sandbox_underlying_sandbox_not_found(self):
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"
        self.mock_k8s_helper.get_sandbox.return_value = None
        
        with self.assertRaises(RuntimeError) as context:
            self.client.get_sandbox("test-claim", "test-namespace")
            
        self.assertIn("Sandbox claim 'test-claim' not found or resolution failed in namespace 'test-namespace'", str(context.exception))
        self.assertIn("Underlying Sandbox 'resolved-id' not found.", str(context.exception))

    def test_list_active_sandboxes(self):
        mock_active = MagicMock()
        mock_active.is_active = True
        self.client._active_connection_sandboxes[("ns1", "active-claim")] = mock_active
        
        mock_inactive = MagicMock()
        mock_inactive.is_active = False
        self.client._active_connection_sandboxes[("ns2", "inactive-claim")] = mock_inactive
        
        active_list = self.client.list_active_sandboxes()
        
        self.assertEqual(active_list, [("ns1", "active-claim")])
        self.assertNotIn(("ns2", "inactive-claim"), self.client._active_connection_sandboxes)

    def test_list_all_sandboxes(self):
        self.mock_k8s_helper.list_sandbox_claims.return_value = ["sandbox-1", "sandbox-2"]
        
        result = self.client.list_all_sandboxes("test-namespace")
        
        self.mock_k8s_helper.list_sandbox_claims.assert_called_once_with("test-namespace", label_selector=None)
        self.assertEqual(result, ["sandbox-1", "sandbox-2"])

    def test_delete_sandbox_in_registry(self):
        mock_sandbox = MagicMock()
        self.client._active_connection_sandboxes[("test-namespace", "test-claim")] = mock_sandbox
        
        self.client.delete_sandbox("test-claim", "test-namespace")
        
        mock_sandbox.terminate.assert_called_once()
        self.assertNotIn(("test-namespace", "test-claim"), self.client._active_connection_sandboxes)
        self.mock_k8s_helper.delete_sandbox_claim.assert_not_called()

    def test_delete_sandbox_not_in_registry_success(self):
        with patch.object(self.client, '_delete_claim') as mock_delete_claim:
            self.client.delete_sandbox("test-claim", "test-namespace")
            
        mock_delete_claim.assert_called_once_with("test-claim", "test-namespace")

    def test_delete_all(self):
        mock_sandbox1 = MagicMock()
        mock_sandbox1.namespace = "ns1"
        self.client._active_connection_sandboxes[("ns1", "claim1")] = mock_sandbox1
        
        mock_sandbox2 = MagicMock()
        mock_sandbox2.namespace = "ns2"
        self.client._active_connection_sandboxes[("ns2", "claim2")] = mock_sandbox2
        
        with patch.object(self.client, 'delete_sandbox') as mock_delete:
            self.client.delete_all()
            self.assertEqual(mock_delete.call_count, 2)
            mock_delete.assert_any_call("claim1", namespace="ns1")
            mock_delete.assert_any_call("claim2", namespace="ns2")

    def _track_sandboxes(self):
        automatic = MagicMock()
        explicit = MagicMock()
        self.client._active_connection_sandboxes[("ns", "auto")] = automatic
        self.client._active_connection_sandboxes[("ns", "named")] = explicit
        self.client._explicit_claims.add(("ns", "named"))
        return automatic, explicit

    def test_context_manager_cleans_up_on_exit(self):
        automatic, explicit = self._track_sandboxes()

        with self.client as c:
            self.assertIs(c, self.client)
            automatic.terminate.assert_not_called()

        automatic.terminate.assert_called_once()
        # Caller-owned claims keep their Claim and only lose the connection.
        explicit.terminate.assert_not_called()
        explicit.close_connection.assert_called_once()

    def test_context_manager_cleans_up_on_exception(self):
        automatic, _ = self._track_sandboxes()

        with self.assertRaises(RuntimeError):
            with self.client:
                raise RuntimeError("boom")

        automatic.terminate.assert_called_once()

    def test_context_manager_deletes_attached_claim(self):
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"
        self.mock_k8s_helper.get_sandbox.return_value = {"metadata": {}}

        with self.client:
            attached = self.client.get_sandbox("claim", "ns")

        attached.terminate.assert_called_once()

    @patch('uuid.uuid4')
    def test_create_sandbox_with_labels(self, mock_uuid):
        mock_uuid.return_value.hex = '1234abcd'
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"

        mock_sandbox_instance = MagicMock()
        self.mock_sandbox_class.return_value = mock_sandbox_instance

        labels = {"agent": "code-agent", "team": "platform"}

        with patch.object(self.client, '_create_claim') as mock_create_claim, \
             patch.object(self.client, '_wait_for_sandbox_ready'):

            self.client.create_sandbox("test-warmpool", "test-namespace", labels=labels)

            mock_create_claim.assert_called_once_with(
                "sandbox-claim-1234abcd", "test-warmpool", "test-namespace",
                labels={"agent": "code-agent", "team": "platform"},
                lifecycle=None,
                volume_claim_templates=None,
                pod_metadata=None,
                env=None,
            )

    @patch('uuid.uuid4')
    def test_create_sandbox_with_pod_metadata(self, mock_uuid):
        mock_uuid.return_value.hex = '1234abcd'
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"

        mock_sandbox_instance = MagicMock()
        self.mock_sandbox_class.return_value = mock_sandbox_instance

        with patch.object(self.client, '_create_claim') as mock_create_claim, \
             patch.object(self.client, '_wait_for_sandbox_ready'):

            self.client.create_sandbox(
                "test-warmpool", "test-namespace",
                pod_labels={"client-id": "tenant-a"},
                pod_annotations={"note": "owned-by-tenant-a"},
            )

            mock_create_claim.assert_called_once_with(
                "sandbox-claim-1234abcd", "test-warmpool", "test-namespace",
                labels=None,
                lifecycle=None,
                volume_claim_templates=None,
                pod_metadata=AdditionalPodMetadata(
                    labels={"client-id": "tenant-a"},
                    annotations={"note": "owned-by-tenant-a"},
                ),
                env=None,
            )

    def test_create_sandbox_rejects_invalid_pod_label(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-warmpool", pod_labels={"bad key!": "value"})
        self.assertIn("invalid characters", str(ctx.exception))

    @patch('uuid.uuid4')
    def test_create_sandbox_with_volume_claim_templates(self, mock_uuid):
        mock_uuid.return_value.hex = '1234abcd'
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"

        mock_sandbox_instance = MagicMock()
        self.mock_sandbox_class.return_value = mock_sandbox_instance

        vcts = [{"metadata": {"name": "data"}, "spec": {"resources": {"requests": {"storage": "10Gi"}}}}]

        with patch.object(self.client, '_create_claim') as mock_create_claim, \
             patch.object(self.client, '_wait_for_sandbox_ready'):

            self.client.create_sandbox(
                "test-warmpool",
                "test-namespace",
                volume_claim_templates=vcts,
            )

            mock_create_claim.assert_called_once_with(
                "sandbox-claim-1234abcd", "test-warmpool", "test-namespace",
                labels=None,
                lifecycle=None,
                volume_claim_templates=vcts,
                pod_metadata=None,
                env=None,
            )

    def test_create_claim_with_volume_claim_templates(self):
        self.client.tracing_manager = MagicMock()
        self.client.tracing_manager.get_trace_context_json.return_value = "trace-data"

        vcts = [{"metadata": {"name": "data"}, "spec": {"resources": {"requests": {"storage": "10Gi"}}}}]
        self.client._create_claim(
            "test-claim",
            "test-warmpool",
            "test-namespace",
            volume_claim_templates=vcts,
        )

        self.mock_k8s_helper.create_sandbox_claim.assert_called_once_with(
            "test-claim", "test-warmpool", "test-namespace",
            annotations={"opentelemetry.io/trace-context": "trace-data"},
            labels=None,
            lifecycle=None,
            volume_claim_templates=vcts,
            pod_metadata=None,
            env=None,
        )

    def test_create_claim_with_labels(self):
        self.client.tracing_manager = MagicMock()
        self.client.tracing_manager.get_trace_context_json.return_value = "trace-data"

        labels = {"agent": "code-agent"}
        self.client._create_claim("test-claim", "test-warmpool", "test-namespace", labels=labels)

        self.mock_k8s_helper.create_sandbox_claim.assert_called_once_with(
            "test-claim", "test-warmpool", "test-namespace",
            annotations={"opentelemetry.io/trace-context": "trace-data"},
            labels={"agent": "code-agent"},
            lifecycle=None,
            volume_claim_templates=None,
            pod_metadata=None,
            env=None,
        )

    def test_create_claim_with_pod_metadata(self):
        self.client.tracing_manager = MagicMock()
        self.client.tracing_manager.get_trace_context_json.return_value = "trace-data"

        pod_metadata = AdditionalPodMetadata(labels={"client-id": "tenant-a"})
        self.client._create_claim(
            "test-claim", "test-warmpool", "test-namespace", pod_metadata=pod_metadata
        )

        self.mock_k8s_helper.create_sandbox_claim.assert_called_once_with(
            "test-claim", "test-warmpool", "test-namespace",
            annotations={"opentelemetry.io/trace-context": "trace-data"},
            labels=None,
            lifecycle=None,
            volume_claim_templates=None,
            pod_metadata=AdditionalPodMetadata(labels={"client-id": "tenant-a"}),
            env=None,
        )

    def test_create_claim(self):
        self.client.tracing_manager = MagicMock()
        self.client.tracing_manager.get_trace_context_json.return_value = "trace-data"

        self.client._create_claim("test-claim", "test-warmpool", "test-namespace")

        self.mock_k8s_helper.create_sandbox_claim.assert_called_once_with(
            "test-claim", "test-warmpool", "test-namespace",
            annotations={"opentelemetry.io/trace-context": "trace-data"},
            labels=None,
            lifecycle=None,
            volume_claim_templates=None,
            pod_metadata=None,
            env=None,
        )

    def test_validate_labels_rejects_invalid_value(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-warmpool", labels={"agent": "invalid value!"})
        self.assertIn("invalid characters", str(ctx.exception))

    def test_validate_labels_rejects_too_long_value(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-warmpool", labels={"agent": "a" * 64})
        self.assertIn("exceeds max length", str(ctx.exception))

    def test_validate_labels_rejects_empty_key(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-warmpool", labels={"": "value"})
        self.assertIn("Label key cannot be empty", str(ctx.exception))

    def test_validate_labels_rejects_invalid_key(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-warmpool", labels={"bad key!": "value"})
        self.assertIn("invalid characters", str(ctx.exception))

    def test_validate_labels_rejects_too_long_key(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-warmpool", labels={"a" * 64: "value"})
        self.assertIn("exceeds max length", str(ctx.exception))

    def test_validate_labels_rejects_trailing_newline(self):
        # A regex "$" also matches before a trailing newline.
        for labels in (
            {"agent": "value\n"},
            {"agent\n": "value"},
            {"app.kubernetes.io\n/name": "value"},
        ):
            with self.subTest(labels=labels), self.assertRaises(ValueError):
                validate_labels(labels)

    def test_validate_labels_accepts_prefixed_key(self):
        validate_labels({"app.kubernetes.io/name": "my-app"})

    def test_validate_labels_rejects_invalid_prefix(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-template", labels={"BAD PREFIX/name": "value"})
        self.assertIn("valid DNS subdomain", str(ctx.exception))

    def test_validate_labels_accepts_single_char_prefix(self):
        validate_labels({"a/name": "value"})

    def test_validate_labels_accepts_empty_value(self):
        validate_labels({"key": ""})

    def test_validate_labels_accepts_valid(self):
        validate_labels({"agent": "code-agent", "team": "platform-123"})

    def test_wait_for_sandbox_ready(self):
        self.client._wait_for_sandbox_ready("sandbox-id", "test-namespace", 45)
        
        self.mock_k8s_helper.wait_for_sandbox_ready.assert_called_once_with(
            "sandbox-id", "test-namespace", 45
        )

    @patch('uuid.uuid4')
    def test_create_sandbox_with_shutdown_after_seconds(self, mock_uuid):
        mock_uuid.return_value.hex = '1234abcd'
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"

        mock_sandbox_instance = MagicMock()
        self.mock_sandbox_class.return_value = mock_sandbox_instance

        with patch.object(self.client, '_create_claim') as mock_create_claim, \
             patch.object(self.client, '_wait_for_sandbox_ready'):

            self.client.create_sandbox(
                "test-warmpool", "test-namespace", shutdown_after_seconds=300
            )

            mock_create_claim.assert_called_once()
            lifecycle = mock_create_claim.call_args[1].get("lifecycle")
            self.assertIsNotNone(lifecycle)
            self.assertEqual(lifecycle["shutdownPolicy"], "Delete")
            self.assertIn("shutdownTime", lifecycle)

    @patch('uuid.uuid4')
    def test_create_sandbox_with_env(self, mock_uuid):
        mock_uuid.return_value.hex = '1234abcd'
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"

        mock_sandbox_instance = MagicMock()
        self.mock_sandbox_class.return_value = mock_sandbox_instance

        env = {"FOO": "bar", "DEBUG": "true"}

        with patch.object(self.client, '_create_claim') as mock_create_claim, \
             patch.object(self.client, '_wait_for_sandbox_ready'):

            self.client.create_sandbox("test-warmpool", "test-namespace", env=env)

            mock_create_claim.assert_called_once_with(
                "sandbox-claim-1234abcd",
                "test-warmpool",
                "test-namespace",
                labels=None,
                lifecycle=None,
                volume_claim_templates=None,
                pod_metadata=None,
                env=env,
            )

    @patch('uuid.uuid4')
    def test_create_sandbox_without_shutdown_after_seconds(self, mock_uuid):
        mock_uuid.return_value.hex = '1234abcd'
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"

        mock_sandbox_instance = MagicMock()
        self.mock_sandbox_class.return_value = mock_sandbox_instance

        with patch.object(self.client, '_create_claim') as mock_create_claim, \
             patch.object(self.client, '_wait_for_sandbox_ready'):

            self.client.create_sandbox("test-warmpool", "test-namespace")

            call_kwargs = mock_create_claim.call_args
            lifecycle = call_kwargs[1].get("lifecycle")
            self.assertIsNone(lifecycle)

    @patch("k8s_agent_sandbox.utils.datetime")
    def test_create_claim_with_lifecycle(self, mock_datetime):
        frozen_now = datetime(2026, 6, 15, 12, 0, 0, tzinfo=timezone.utc)
        mock_datetime.now.return_value = frozen_now
        mock_datetime.side_effect = lambda *a, **kw: datetime(*a, **kw)

        self.client.tracing_manager = MagicMock()
        self.client.tracing_manager.get_trace_context_json.return_value = None

        lifecycle = {
            "shutdownTime": "2026-06-15T12:05:00Z",
            "shutdownPolicy": "Delete",
        }
        self.client._create_claim(
            "test-claim", "test-warmpool", "test-namespace", lifecycle=lifecycle
        )

        self.mock_k8s_helper.create_sandbox_claim.assert_called_once_with(
            "test-claim", "test-warmpool", "test-namespace",
            annotations={},
            labels=None,
            lifecycle=lifecycle,
            volume_claim_templates=None,
            pod_metadata=None,
            env=None,
        )

    def test_create_claim_without_lifecycle(self):
        self.client.tracing_manager = MagicMock()
        self.client.tracing_manager.get_trace_context_json.return_value = None

        self.client._create_claim("test-claim", "test-warmpool", "test-namespace")

        self.mock_k8s_helper.create_sandbox_claim.assert_called_once_with(
            "test-claim", "test-warmpool", "test-namespace",
            annotations={},
            labels=None,
            lifecycle=None,
            volume_claim_templates=None,
            pod_metadata=None,
            env=None,
        )

    def test_create_claim_with_env(self):
        self.client.tracing_manager = MagicMock()
        self.client.tracing_manager.get_trace_context_json.return_value = None

        env = {"FOO": "bar"}
        self.client._create_claim("test-claim", "test-warmpool", "test-namespace", env=env)

        self.mock_k8s_helper.create_sandbox_claim.assert_called_once_with(
            "test-claim", "test-warmpool", "test-namespace",
            annotations={},
            labels=None,
            lifecycle=None,
            volume_claim_templates=None,
            pod_metadata=None,
            env=env,
        )

    def test_shutdown_after_seconds_validation_zero(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-warmpool", shutdown_after_seconds=0)
        self.assertIn("positive", str(ctx.exception))

    def test_shutdown_after_seconds_validation_negative(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-warmpool", shutdown_after_seconds=-1)
        self.assertIn("positive", str(ctx.exception))

    def test_shutdown_after_seconds_validation_bool(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-warmpool", shutdown_after_seconds=True)
        self.assertIn("integer", str(ctx.exception))

    def test_shutdown_after_seconds_validation_float(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-warmpool", shutdown_after_seconds=1.5)
        self.assertIn("integer", str(ctx.exception))

    def test_shutdown_after_seconds_validation_string(self):
        with self.assertRaises(ValueError) as ctx:
            self.client.create_sandbox("test-warmpool", shutdown_after_seconds="10")
        self.assertIn("integer", str(ctx.exception))

    def test_get_sandbox_claim_warmpool_name(self):
        self.mock_k8s_helper.get_sandbox_claim.return_value = {
            "spec": {"warmPoolRef": {"name": "my-warmpool"}},
        }
        warmpool_name = self.client.get_sandbox_claim_warmpool_name("my-claim", "my-namespace")
        self.assertEqual(warmpool_name, "my-warmpool")

    def test_get_sandbox_claim_warmpool_name_claim_not_found(self):
        self.mock_k8s_helper.get_sandbox_claim.return_value = None
        with self.assertRaises(SandboxNotFoundError):
            self.client.get_sandbox_claim_warmpool_name("my-claim", "my-namespace")

    def test_get_sandbox_with_matching_warmpool_name(self):
        self.mock_k8s_helper.get_sandbox_claim.return_value = {
            "spec": {"warmPoolRef": {"name": "my-warmpool"}},
        }
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"
        self.mock_k8s_helper.get_sandbox.return_value = {"metadata": {}}
        mock_new_sandbox = MagicMock()
        self.mock_sandbox_class.return_value = mock_new_sandbox

        sandbox = self.client.get_sandbox(
            "my-claim", "my-namespace", warmpool_name="my-warmpool"
        )

        self.assertEqual(sandbox, mock_new_sandbox)
        self.mock_k8s_helper.get_sandbox_claim.assert_called_once_with(
            "my-claim", "my-namespace"
        )

    def test_get_sandbox_with_mismatched_warmpool_name_raises_value_error(self):
        self.mock_k8s_helper.get_sandbox_claim.return_value = {
            "spec": {"warmPoolRef": {"name": "other-warmpool"}},
        }

        with self.assertRaisesRegex(
            ValueError,
            "SandboxClaim 'my-claim' in namespace 'my-namespace' references "
            "warm pool 'other-warmpool', not 'expected-warmpool'",
        ) as ctx:
            self.client.get_sandbox(
                "my-claim", "my-namespace", warmpool_name="expected-warmpool"
            )

        self.assertIsInstance(ctx.exception, SandboxWarmPoolMismatchError)
        self.mock_k8s_helper.resolve_sandbox_name.assert_not_called()

    def test_get_sandbox_lookup_value_error_wraps_not_found_and_keeps_shared_handle(self):
        existing = MagicMock()
        self.client._active_connection_sandboxes[("my-namespace", "my-claim")] = existing
        self.mock_k8s_helper.resolve_sandbox_name.side_effect = ValueError("invalid parameter")

        with self.assertRaises(SandboxNotFoundError):
            self.client.get_sandbox("my-claim", "my-namespace")

        # The claim and Sandbox still exist, so the shared handle stays open.
        existing.close_connection.assert_not_called()
        self.assertIn(
            ("my-namespace", "my-claim"),
            self.client._active_connection_sandboxes,
        )

    def test_delete_sandbox_not_in_registry_reraises_on_error(self):
        with patch.object(
            self.client, "_delete_claim", side_effect=RuntimeError("apiserver 500")
        ):
            with self.assertRaisesRegex(RuntimeError, "apiserver 500"):
                self.client.delete_sandbox("test-claim", "test-namespace")

    def test_failed_delete_stays_tracked_for_atexit_retry(self):
        key = ("test-namespace", "test-claim")
        mock_sandbox = MagicMock()
        # terminate() closes the connection before the claim delete fails.
        mock_sandbox.is_active = False
        mock_sandbox.terminate.side_effect = [RuntimeError("apiserver 500"), None]
        self.client._active_connection_sandboxes[key] = mock_sandbox

        with self.assertRaisesRegex(RuntimeError, "apiserver 500"):
            self.client.delete_sandbox("test-claim", "test-namespace")

        self.assertEqual(self.client.list_active_sandboxes(), [])
        self.assertIn(key, self.client._active_connection_sandboxes)

        SandboxClient._delete_automatic_sandboxes(self.client._active_connection_sandboxes, self.client._explicit_claims, self.client._failed_deletes)

        self.assertEqual(mock_sandbox.terminate.call_count, 2)
        self.assertNotIn(key, self.client._active_connection_sandboxes)
        self.assertNotIn(key, self.client._failed_deletes)

    def test_failed_delete_does_not_mark_replacement_handle(self):
        key = ("ns", "claim")
        old_sb = MagicMock()
        new_sb = MagicMock()
        self.client._active_connection_sandboxes[key] = old_sb

        def replace_then_fail():
            # A concurrent get_sandbox() tracks a new handle while terminate() runs.
            self.client._active_connection_sandboxes[key] = new_sb
            raise RuntimeError("apiserver 500")

        old_sb.terminate.side_effect = replace_then_fail

        with self.assertRaisesRegex(RuntimeError, "apiserver 500"):
            self.client.delete_sandbox("claim", "ns")

        self.assertNotIn(key, self.client._failed_deletes)
        self.assertIs(self.client._active_connection_sandboxes[key], new_sb)

    def test_successful_delete_keeps_replacement_handle_tracked(self):
        key = ("ns", "claim")
        old_sb = MagicMock()
        new_sb = MagicMock()
        self.client._active_connection_sandboxes[key] = old_sb
        self.client._failed_deletes.add(key)
        old_sb.terminate.side_effect = lambda: self.client._active_connection_sandboxes.__setitem__(key, new_sb)

        self.client.delete_sandbox("claim", "ns")

        self.assertIs(self.client._active_connection_sandboxes[key], new_sb)
        self.assertIn(key, self.client._failed_deletes)

    def test_get_sandbox_reusing_handle_clears_failed_delete(self):
        key = ("test-namespace", "test-claim")
        mock_sandbox = MagicMock()
        mock_sandbox.is_active = True
        mock_sandbox.sandbox_id = "resolved-id"
        self.client._active_connection_sandboxes[key] = mock_sandbox
        self.client._failed_deletes.add(key)
        self.mock_k8s_helper.resolve_sandbox_name.return_value = "resolved-id"
        self.mock_k8s_helper.get_sandbox.return_value = {"metadata": {}}

        self.assertIs(self.client.get_sandbox("test-claim", "test-namespace"), mock_sandbox)

        self.assertNotIn(key, self.client._failed_deletes)


    def test_get_sandbox_claim_warmpool_name_missing_warmpool_ref(self):
        self.mock_k8s_helper.get_sandbox_claim.return_value = {"spec": {}}
        with self.assertRaises(SandboxMetadataError):
            self.client.get_sandbox_claim_warmpool_name("my-claim", "my-namespace")

class SandboxHandler(BaseHTTPRequestHandler):
    """Minimal api handler with basic routing to exercise error paths."""

    def do_POST(self):
        if self.path == "/run":
            self._respond(HTTPStatus.ACCEPTED, {"status": "accepted", "message": "Trajectory execution started"})
        elif self.path == "/run-busy":
            self._respond(HTTPStatus.CONFLICT, {"detail": "A task is already running. Each sandbox can only execute one task at a time."})
        elif self.path == "/run-shutdown":
            self._respond(HTTPStatus.SERVICE_UNAVAILABLE, {"detail": "Service is shutting down, cannot accept new jobs"})
        elif self.path == "/run-500":
            self._respond(HTTPStatus.INTERNAL_SERVER_ERROR, {"detail": "Internal server error"})
        else:
            self._respond(HTTPStatus.NOT_FOUND, {"detail": "Not found"})

    def do_GET(self):
        if self.path == "/health":
            self._respond(HTTPStatus.OK, {"status": "healthy", "message": "Sandbox service is running"})
        else:
            self._respond(HTTPStatus.NOT_FOUND, {"detail": "Not found"})

    def _respond(self, status: HTTPStatus, body: dict):
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        payload = json.dumps(body).encode()
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def log_message(self, *args):
        pass


class TestRequestExceptions(unittest.TestCase):
    """Integration tests: real HTTP server + SandboxConnector.send_request()."""
    port: int
    server: HTTPServer
    server_thread: threading.Thread

    @classmethod
    def setUpClass(cls):
        cls.server = HTTPServer(("127.0.0.1", 0), SandboxHandler)
        cls.port = cls.server.server_address[1]
        cls.server_thread = threading.Thread(target=cls.server.serve_forever)
        cls.server_thread.daemon = True
        cls.server_thread.start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()
        cls.server_thread.join(timeout=5)

    def _make_connector(self) -> SandboxConnector:
        """Creates a SandboxConnector pointing at the local test server."""
        config = SandboxDirectConnectionConfig(
            api_url=f"http://127.0.0.1:{self.port}",
            server_port=self.port,
        )
        k8s_helper = MagicMock()
        connector = SandboxConnector(
            sandbox_id="test-sandbox",
            namespace="default",
            connection_config=config,
            k8s_helper=k8s_helper,
        )
        adapter = HTTPAdapter(max_retries=Retry(total=0))
        connector.session.mount("http://", adapter)
        return connector

    def test_run_accepted(self):
        """POST /run returns 202."""
        connector = self._make_connector()
        response = connector.send_request("POST", "run", json={"query": "test"})
        self.assertEqual(response.status_code, 202)
        self.assertEqual(response.json()["status"], "accepted")

    def test_health_ok(self):
        """GET /health returns 200."""
        connector = self._make_connector()
        response = connector.send_request("GET", "health")
        self.assertEqual(response.status_code, 200)

    def test_409_raises_sandbox_request_error(self):
        """Validates 409 SandboxRequestError."""
        connector = self._make_connector()
        with self.assertRaises(SandboxRequestError) as ctx:
            connector.send_request("POST", "run-busy")
        self.assertEqual(ctx.exception.status_code, 409)
        body = ctx.exception.response.json()
        self.assertIn("already running", body["detail"])

    def test_409_is_catchable_as_runtime_error(self):
        """Backwards compatibility: SandboxRequestError is still a RuntimeError."""
        connector = self._make_connector()
        with self.assertRaises(RuntimeError):
            connector.send_request("POST", "run-busy")

    def test_503_raises_sandbox_request_error(self):
        """Validates 503 SandboxRequestError."""
        connector = self._make_connector()
        with self.assertRaises(SandboxRequestError) as ctx:
            connector.send_request("POST", "run-shutdown")
        self.assertEqual(ctx.exception.status_code, 503)
        body = ctx.exception.response.json()
        self.assertIn("shutting down", body["detail"])

    def test_500_raises_sandbox_request_error(self):
        """Validates 500 SandboxRequestError."""
        connector = self._make_connector()
        with self.assertRaises(SandboxRequestError) as ctx:
            connector.send_request("POST", "run-500")
        self.assertEqual(ctx.exception.status_code, 500)

    def test_connection_refused_has_no_status_code(self):
        """Validates no status_code when server is unreachable."""
        config = SandboxDirectConnectionConfig(api_url="http://192.0.2.0", server_port=8888)
        k8s_helper = MagicMock()
        connector = SandboxConnector(
            sandbox_id="test-sandbox", namespace="default",
            connection_config=config, k8s_helper=k8s_helper,
        )
        adapter = HTTPAdapter(max_retries=Retry(total=0))
        connector.session.mount("http://", adapter)
        with self.assertRaises(SandboxRequestError) as ctx:
            connector.send_request("POST", "run", timeout=1)
        self.assertIsNone(ctx.exception.status_code)

    def test_port_forward_crash_raises_sandbox_port_forward_error(self):
        """Validates SandboxPortForwardError when verify_connection detects a crash."""
        connector = self._make_connector()
        with patch.object(connector.strategy, "verify_connection",
                          side_effect=SandboxPortForwardError("Kubectl Port-Forward crashed!")):
            with self.assertRaises(SandboxPortForwardError):
                connector.send_request("GET", "health")

    def test_port_forward_error_is_catchable_as_runtime_error(self):
        """Backwards compatibility: SandboxPortForwardError is still a RuntimeError."""
        connector = self._make_connector()
        with patch.object(connector.strategy, "verify_connection",
                          side_effect=SandboxPortForwardError("Kubectl Port-Forward crashed!")):
            with self.assertRaises(RuntimeError):
                connector.send_request("GET", "health")


class TestK8sHelperWatchNoneEvents(unittest.TestCase):
    """Tests that watch streams gracefully handle None events.

    The `watch` api can yield `None` when the underlying
    connection times out/drops/etc. These tests verify that the watch
    loop can handle this gracefully.
    """

    def setUp(self):
        with patch("kubernetes.config.load_incluster_config", side_effect=k8s_config.ConfigException("not in cluster")), \
             patch("kubernetes.config.load_kube_config"):
            self.helper = K8sHelper()
        self.helper.custom_objects_api = MagicMock()

    @patch("k8s_agent_sandbox.k8s_helper.watch.Watch")
    def test_wait_for_sandbox_ready_returns_pod_ip(self, mock_watch_cls):
        """wait_for_sandbox_ready returns the prioritized and normalized pod IP when present."""
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch
        mock_watch.stream.return_value = [{
            "type": "MODIFIED",
            "object": {
                "status": {
                    "conditions": [{"type": "Ready", "status": "True"}],
                    "podIPs": ["::ffff:10.244.0.5", "fd00::5"],
                },
            },
        }]
        result = self.helper.wait_for_sandbox_ready("test-sandbox", "default", timeout=10)
        self.assertEqual(result, "10.244.0.5")

    @patch("k8s_agent_sandbox.k8s_helper.watch.Watch")
    def test_wait_for_sandbox_ready_returns_none_when_no_pod_ips(self, mock_watch_cls):
        """wait_for_sandbox_ready returns None when podIPs is absent."""
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch
        mock_watch.stream.return_value = [{
            "type": "MODIFIED",
            "object": {
                "status": {
                    "conditions": [{"type": "Ready", "status": "True"}],
                },
            },
        }]
        result = self.helper.wait_for_sandbox_ready("test-sandbox", "default", timeout=10)
        self.assertIsNone(result)

    @patch("k8s_agent_sandbox.k8s_helper.watch.Watch")
    def test_wait_for_sandbox_ready_skips_none_events(self, mock_watch_cls):
        """None events from the watch stream should be skipped, not crash."""
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch

        ready_event = {
            "type": "MODIFIED",
            "object": {
                "metadata": {"name": "test-sandbox"},
                "status": {
                    "conditions": [
                        {"type": "Ready", "status": "True"},
                    ],
                },
            },
        }
        mock_watch.stream.return_value = [None, None, ready_event]
        self.helper.wait_for_sandbox_ready("test-sandbox", "default", timeout=10)

    @patch("k8s_agent_sandbox.k8s_helper.watch.Watch")
    def test_wait_for_sandbox_ready_all_none_times_out(self, mock_watch_cls):
        """A stream of only None events should exhaust the watch and raise TimeoutError."""
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch

        mock_watch.stream.return_value = [None, None, None]

        with self.assertRaises(TimeoutError):
            self.helper.wait_for_sandbox_ready("test-sandbox", "default", timeout=10)

    @patch("k8s_agent_sandbox.k8s_helper.watch.Watch")
    def test_wait_for_gateway_ip_skips_none_events(self, mock_watch_cls):
        """None events in the gateway watch should be skipped."""
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch

        gateway_ready_event = {
            "type": "MODIFIED",
            "object": {
                "status": {
                    "addresses": [{"value": "10.0.0.1"}],
                },
            },
        }
        mock_watch.stream.return_value = [None, gateway_ready_event]

        ip = self.helper.wait_for_gateway_ip("test-gateway", "default", timeout=10)
        self.assertEqual(ip, "10.0.0.1")


class TestSandboxClientInClusterConfig(unittest.TestCase):
    """Tests that SandboxClient stores and propagates SandboxInClusterConnectionConfig."""

    @patch('k8s_agent_sandbox.sandbox_client.K8sHelper')
    def test_in_cluster_config_stored(self, _):
        config = SandboxInClusterConnectionConfig()
        sc = SandboxClient(connection_config=config)
        self.assertIsInstance(sc.connection_config, SandboxInClusterConnectionConfig)

    @patch('k8s_agent_sandbox.sandbox_client.K8sHelper')
    def test_sandboxd_in_cluster_config_stored(self, _):
        config = SandboxdInClusterConnectionConfig(mode="in-cluster-service")
        client = SandboxClient(connection_config=config)
        self.assertIs(client.connection_config, config)

    @patch('k8s_agent_sandbox.sandbox_client.K8sHelper')
    def test_default_config_is_local_tunnel(self, _):
        sc = SandboxClient()
        self.assertIsInstance(sc.connection_config, SandboxLocalTunnelConnectionConfig)

    @patch('k8s_agent_sandbox.sandbox_client.K8sHelper')
    def test_in_cluster_config_custom_port(self, _):
        config = SandboxInClusterConnectionConfig(server_port=9000)
        sc = SandboxClient(connection_config=config)
        self.assertEqual(sc.connection_config.server_port, 9000)

    @patch('k8s_agent_sandbox.sandbox_client.K8sHelper')
    def test_in_cluster_config_default_port(self, _):
        config = SandboxInClusterConnectionConfig()
        sc = SandboxClient(connection_config=config)
        self.assertEqual(sc.connection_config.server_port, 8888)

    def _create_sandbox_with_in_cluster_config(self, namespace='default'):
        with patch('k8s_agent_sandbox.sandbox_client.K8sHelper'), \
             patch('uuid.uuid4') as mock_uuid:
            mock_uuid.return_value.hex = 'aabbccdd'
            client = SandboxClient(connection_config=SandboxInClusterConnectionConfig())
            client.k8s_helper.resolve_sandbox_name.return_value = 'my-sandbox'
            mock_sandbox_class = MagicMock()
            mock_sandbox_class.return_value = MagicMock()
            client.sandbox_class = mock_sandbox_class
            with patch.object(client, '_create_claim'), \
                 patch.object(client, '_wait_for_sandbox_ready'):
                client.create_sandbox('my-template', namespace=namespace)
            return mock_sandbox_class.call_args.kwargs

    def test_sandbox_created_with_in_cluster_config(self):
        call_kwargs = self._create_sandbox_with_in_cluster_config()
        self.assertIsInstance(call_kwargs['connection_config'], SandboxInClusterConnectionConfig)

    def test_sandbox_namespace_passed_correctly(self):
        call_kwargs = self._create_sandbox_with_in_cluster_config(namespace='prod')
        self.assertEqual(call_kwargs['namespace'], 'prod')

    def test_client_does_not_pass_pod_ip(self):
        """SandboxClient no longer threads pod_ip — Sandbox resolves it internally."""
        call_kwargs = self._create_sandbox_with_in_cluster_config()
        self.assertNotIn('pod_ip', call_kwargs)


from pydantic import ValidationError

class TestConnectionConfigValidation(unittest.TestCase):
    def test_valid_router_namespace(self):
        valid_namespaces = ["default", "agent-sandbox-system", "my-namespace-123", "kube-system"]
        for ns in valid_namespaces:
            config = SandboxLocalTunnelConnectionConfig(router_namespace=ns)
            self.assertEqual(config.router_namespace, ns)

    def test_invalid_router_namespace(self):
        invalid_namespaces = [
            "-invalid",        # starts with hyphen
            "invalid-",        # ends with hyphen
            "Uppercase",       # contains uppercase letters
            "ns_with_under",   # contains underscore
            "ns;echo",         # command injection attempt
            "ns|sh",           # pipe attempt
            "ns&rm",           # ampersand attempt
            "",                # empty namespace
            "default\n",       # trailing newline
        ]
        for ns in invalid_namespaces:
            with self.assertRaises(ValidationError):
                SandboxLocalTunnelConnectionConfig(router_namespace=ns)


class TestLibraryLogging(unittest.TestCase):
    """The SDK must leave root logger configuration to the application."""

    def test_import_leaves_root_logger_unconfigured(self):
        # Fresh interpreter: pytest itself installs root handlers in-process.
        code = (
            "import logging, k8s_agent_sandbox.sandbox_client\n"
            "root = logging.getLogger()\n"
            "assert not root.handlers, root.handlers\n"
            "assert root.level == logging.WARNING, root.level\n"
        )
        subprocess.run([sys.executable, "-c", code], check=True)

    def test_no_root_logger_calls(self):
        # logging.info() and friends call basicConfig() on a bare root logger.
        root_calls = {"debug", "info", "warning", "error", "exception", "critical", "log"}
        package_dir = Path(__file__).resolve().parents[2]
        offenders = []
        for path in package_dir.rglob("*.py"):
            if "test" in path.relative_to(package_dir).parts:
                continue
            for node in ast.walk(ast.parse(path.read_text())):
                if (isinstance(node, ast.Call)
                        and isinstance(node.func, ast.Attribute)
                        and isinstance(node.func.value, ast.Name)
                        and node.func.value.id == "logging"
                        and node.func.attr in root_calls):
                    offenders.append(f"{path.name}:{node.lineno}")
        self.assertEqual(offenders, [])


def test_tracked_handle_does_not_keep_its_client_alive():
    with patch('k8s_agent_sandbox.sandbox_client.K8sHelper'):
        client = SandboxClient(connection_config=SandboxDirectConnectionConfig(api_url="http://sandbox.invalid"))
    client.sandbox_class = Sandbox
    client.k8s_helper.wait_for_claim_ready.return_value = "sandbox-id"
    with patch.object(client, '_create_claim', return_value={}):
        sandbox = client.create_sandbox("pool", "ns")
    # With the collector off, only reference counting can free the client.
    gc.disable()
    try:
        client_ref = weakref.ref(client)
        del client
        assert client_ref() is None
    finally:
        gc.enable()
        sandbox.close_connection()


@pytest.mark.parametrize("tracked", [False, True], ids=["registry-empty", "registry-tracking"])
def test_dropped_client_is_freed_and_its_exit_hook_still_cleans_up(tracked):
    with patch('k8s_agent_sandbox.sandbox_client.K8sHelper'), \
            patch('k8s_agent_sandbox.sandbox_client.atexit') as mock_atexit:
        client = SandboxClient(
            connection_config=SandboxDirectConnectionConfig(api_url="http://sandbox.invalid"), cleanup=True
        )
    exit_hook = mock_atexit.register.call_args.args[0]
    client.sandbox_class = Sandbox
    helper = client.k8s_helper
    helper.wait_for_claim_ready.return_value = "sandbox-id"
    claim = {"metadata": {"uid": "uid-kept", "resourceVersion": "1"}, "spec": {"warmPoolRef": {"name": "pool"}}}
    with patch.object(client, '_create_claim', return_value=claim):
        generated = client.create_sandbox("pool", "ns")
        explicit = client.create_sandbox("pool", "ns", claim_name="kept")
    generated_name = generated.claim_name
    if not tracked:
        generated.terminate()
        explicit.terminate()
    helper.delete_sandbox_claim.reset_mock()
    # With the collector off, only reference counting can free the client.
    gc.disable()
    try:
        client_ref = weakref.ref(client)
        del client
        assert client_ref() is None
    finally:
        gc.enable()
    exit_hook()
    if tracked:
        helper.delete_sandbox_claim.assert_called_once_with(generated_name, "ns")
    else:
        helper.delete_sandbox_claim.assert_not_called()
    assert not generated.is_active
    assert not explicit.is_active


def test_enable_auto_cleanup_deletes_tracked_sandboxes_on_sigterm():
    script = """
import os, signal, time
from unittest.mock import patch
from k8s_agent_sandbox.sandbox_client import SandboxClient
from k8s_agent_sandbox.models import SandboxDirectConnectionConfig

class Tracked:
    def terminate(self):
        print("terminated", flush=True)

with patch("k8s_agent_sandbox.sandbox_client.K8sHelper"):
    client = SandboxClient(connection_config=SandboxDirectConnectionConfig(api_url="http://unused:8080"))
client._active_connection_sandboxes[("default", "claim-abc")] = Tracked()
client.enable_auto_cleanup()
os.kill(os.getpid(), signal.SIGTERM)
time.sleep(30)
"""
    result = subprocess.run([sys.executable, "-c", script], capture_output=True, text=True, timeout=30)
    assert result.returncode == -signal.SIGTERM, result.stderr
    assert result.stdout == "terminated\n"


def test_cleanup_client_does_not_install_sigterm_handler():
    # Start from the default action, since the handler is only installed over it.
    previous = signal.signal(signal.SIGTERM, signal.SIG_DFL)
    try:
        with patch("k8s_agent_sandbox.sandbox_client.K8sHelper"), \
                patch("k8s_agent_sandbox.sandbox_client.atexit"):
            SandboxClient(connection_config=SandboxDirectConnectionConfig(api_url="http://sandbox.invalid"), cleanup=True)
        assert signal.getsignal(signal.SIGTERM) is signal.SIG_DFL
    finally:
        signal.signal(signal.SIGTERM, previous)


if __name__ == '__main__':
    unittest.main()
