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

"""Async handle for one running Sandbox and its local client resources."""

import asyncio
import logging
import time
from typing import Any, Callable, Literal

from .async_connector import AsyncSandboxConnector
from .async_k8s_helper import AsyncK8sHelper
from .commands.async_command_executor import AsyncCommandExecutor
from .constants import POD_NAME_ANNOTATION
from .exceptions import SandboxError, SandboxNotFoundError
from .files.async_filesystem import AsyncFilesystem
from .models import (
    SandboxConnectionConfig,
    SandboxFileConfig,
    SandboxHealth,
    SandboxMetadata,
    SandboxTracerConfig,
)
from .trace_manager import create_tracer_manager
from .trace_manager import async_trace_span
from .utils import claim_uid, select_pod_ip, extract_sandbox_name_hash
from .watcher.async_file_watcher import AsyncFileWatcher

logger = logging.getLogger(__name__)


class AsyncSandbox:
    """
    Represents an async connection to a specific running Sandbox instance.

    This class provides the async interface for interacting with the Sandbox:
    - Executing commands via the ``commands`` property.
    - Managing files via the ``files`` property.
    - Handling the underlying connection lifecycle.
    - Integrating with OpenTelemetry for tracing operations.

    Unlike the sync ``Sandbox``, ``connection_config`` is required because the
    async client does not support ``SandboxLocalTunnelConnectionConfig``.
    """

    # The client that tracks this handle sets this hook, so terminate() can drop the
    # client's entry once the claim is gone.
    _on_terminated: Callable[["AsyncSandbox"], None] | None = None
    # The client sets this when create_sandbox() tracks a claim it named itself, so close()
    # keeps that claim tracked for atexit cleanup.
    _generated_claim = False

    def __init__(
        self,
        claim_name: str,
        sandbox_id: str,
        namespace: str = "default",
        connection_config: SandboxConnectionConfig | None = None,
        tracer_config: SandboxTracerConfig | None = None,
        k8s_helper: AsyncK8sHelper | None = None,
        *,
        file_config: SandboxFileConfig | None = None,
        wait_for_termination: bool = False,
        termination_timeout: float = 180,
    ) -> None:
        if connection_config is None:
            raise ValueError(
                "connection_config is required for AsyncSandbox. "
                "Use SandboxDirectConnectionConfig, SandboxGatewayConnectionConfig, "
                "SandboxInClusterConnectionConfig, SandboxdPodTunnelConnectionConfig, "
                "SandboxdRouterTunnelConnectionConfig, or SandboxdInClusterConnectionConfig."
            )

        self.claim_name: str | None = claim_name
        self.sandbox_id = sandbox_id
        self.namespace = namespace
        self.connection_config = connection_config

        self.k8s_helper = k8s_helper or AsyncK8sHelper()

        self.connector = self._new_connector()

        self.tracer_config = tracer_config or SandboxTracerConfig()
        self.trace_service_name = self.tracer_config.trace_service_name
        self.tracing_manager, self.tracer = create_tracer_manager(self.tracer_config)

        self._commands: AsyncCommandExecutor | None = AsyncCommandExecutor(
            self.connector, self.tracer, self.trace_service_name
        )
        self._files: AsyncFilesystem | None = AsyncFilesystem(
            self.connector, self.tracer, self.trace_service_name,
            **({"file_config": file_config} if file_config is not None else {}),
        )
        self._watcher: AsyncFileWatcher | None = AsyncFileWatcher(
            self.connector, self.tracer, self.trace_service_name
        )

        self._lifecycle_uid: str | None = None
        self._claim_uid_to_delete: str | None = None
        self._wait_for_termination = wait_for_termination
        self._termination_timeout = termination_timeout
        self._lifecycle_lock = asyncio.Lock()
        self._is_closed = False
        self._pod_name: str | None = None
        self._sandbox_name_hash: str | None = None

    async def suspend(self, *, timeout: int = 180) -> None:
        """Suspend the Sandbox and wait for the controller to report `Suspended`.

        This handle stays active. `timeout` covers the wait for the condition and
        for another suspend or resume call on this handle to finish.
        """
        await self._change_operating_mode("Suspended", timeout)

    async def resume(self, *, timeout: int = 180) -> None:
        """Resume the Sandbox and wait for the controller to report `Ready`."""
        await self._change_operating_mode("Running", timeout)

    async def is_suspended(self) -> bool:
        """Return whether the requested operating mode is `Suspended`."""
        return (await self._read_lifecycle())[1] == "Suspended"

    async def _read_lifecycle(self) -> tuple[dict[str, Any], str]:
        """Return the Sandbox and its requested operating mode,
        and raise if the Sandbox was replaced.
        """
        resource = await self.k8s_helper.get_sandbox(self.sandbox_id, self.namespace)
        if resource is None:
            raise SandboxNotFoundError(f"Sandbox '{self.sandbox_id}' no longer exists")
        uid = resource["metadata"]["uid"]
        if self._lifecycle_uid not in (None, uid):
            raise SandboxNotFoundError(f"Sandbox '{self.sandbox_id}' was replaced")
        self._lifecycle_uid = uid
        return resource, resource.get("spec", {}).get("operatingMode", "Running")

    async def _change_operating_mode(self, mode: Literal["Running", "Suspended"], timeout: int) -> None:
        if self._is_closed:
            raise RuntimeError("Sandbox connection is closed")
        start = time.monotonic()
        try:
            # A free lock avoids wait_for's zero-timeout failures and cancellation handling.
            if self._lifecycle_lock.locked():
                await asyncio.wait_for(self._lifecycle_lock.acquire(), timeout=timeout)
            else:
                await self._lifecycle_lock.acquire()
        except TimeoutError:
            raise TimeoutError("Timed out waiting for the lifecycle lock") from None
        try:
            resource, current_mode = await self._read_lifecycle()
            if current_mode != mode:
                resource = await self.k8s_helper.patch_sandbox_operating_mode(
                    self.sandbox_id, self.namespace, mode, resource["metadata"]["uid"],
                )
            if "Suspended" in (mode, current_mode):
                # AsyncSandboxConnector cannot be reused after close().
                old_connector = self.connector
                connector = self._new_connector()
                connector.transfer_state_from(old_connector)
                for owner in (self, self._commands, self._files, self._watcher):
                    if owner is not None:
                        owner.connector = connector
                self._pod_name = None
                await old_connector.close()
            await self.k8s_helper.wait_for_sandbox_ready(
                self.sandbox_id, self.namespace, max(0, timeout - int(time.monotonic() - start)),
                condition="Suspended" if mode == "Suspended" else "Ready",
                min_generation=resource["metadata"]["generation"],
            )
            if (await self._read_lifecycle())[1] != mode:
                raise SandboxError(
                    f"Sandbox '{self.sandbox_id}' changed operating mode while waiting for {mode}"
                )
        finally:
            self._lifecycle_lock.release()

    def _new_connector(self) -> AsyncSandboxConnector:
        return AsyncSandboxConnector(
            sandbox_id=self.sandbox_id,
            namespace=self.namespace,
            connection_config=self.connection_config,
            k8s_helper=self.k8s_helper,
            get_pod_ip=self.get_pod_ip,
            get_pod_name=self.get_pod_name,
            get_service_fqdn=self.get_service_fqdn,
        )

    async def get_pod_name(self, request_timeout: int | None = None) -> str:
        """Fetches the Sandbox object from Kubernetes and retrieves its current pod name."""
        if self._pod_name is not None:
            return self._pod_name

        sandbox_object = (
            await self.k8s_helper.get_sandbox(
                self.sandbox_id, self.namespace, _request_timeout=request_timeout
            ) or {}
        )
        metadata = sandbox_object.get("metadata") or {}
        annotations = metadata.get("annotations") or {}
        pod_name = annotations.get(POD_NAME_ANNOTATION)
        self._pod_name = pod_name if pod_name else self.sandbox_id
        return self._pod_name

    async def get_sandbox_name_hash(self, request_timeout: int | None = None) -> str | None:
        """Fetches the Sandbox object from Kubernetes and retrieves its name hash from selector.
        Caches the result to avoid repeated API calls.
        """
        if self._sandbox_name_hash is not None:
            return self._sandbox_name_hash

        sandbox_object = (
            await self.k8s_helper.get_sandbox(
                self.sandbox_id, self.namespace, _request_timeout=request_timeout
            ) or {}
        )
        sandbox_name_hash = extract_sandbox_name_hash(sandbox_object)
        if sandbox_name_hash:
            self._sandbox_name_hash = sandbox_name_hash

        return sandbox_name_hash

    async def get_pod_ip(self) -> str | None:
        """Selects a pod IP from the Sandbox status (prefers IPv4, normalizes canonical form).

        Always queries the K8s API for the latest IP — the pod IP can change
        after a pod restart (e.g. when spec.operatingMode is set to Suspended and resumed
        via setting spec.operatingMode to Running).
        Returns None if no valid IP can be selected.
        """
        sandbox_object = await self.k8s_helper.get_sandbox(self.sandbox_id, self.namespace) or {}
        status_data = sandbox_object.get("status") or {}
        pod_ips = status_data.get("podIPs", [])
        return select_pod_ip(pod_ips)

    async def get_service_fqdn(self) -> str | None:
        """Return the controller-reported Service FQDN, when available."""
        sandbox_object = await self.k8s_helper.get_sandbox(self.sandbox_id, self.namespace) or {}
        status_data = sandbox_object.get("status") or {}
        fqdn = status_data.get("serviceFQDN")
        return fqdn if isinstance(fqdn, str) and fqdn else None

    async def status(self) -> tuple[str, str]:
        """
        Retrieves the current status of the Sandbox by inspecting its Kubernetes conditions.

        Returns a tuple of (status, message).
        status can be 'SandboxReady', 'SandboxNotFound', or 'SandboxNotReady'.
        message contains the Kubernetes condition message if available.
        """
        sandbox_object = await self.k8s_helper.get_sandbox(self.sandbox_id, self.namespace)
        if not sandbox_object:
            return "SandboxNotFound", "Sandbox object not found in Kubernetes."

        status_data = sandbox_object.get("status") or {}
        for cond in status_data.get("conditions") or []:
            if cond.get("type") == "Ready":
                message = cond.get("message", "")
                if cond.get("status") == "True":
                    return "SandboxReady", message
                return "SandboxNotReady", message

        return "SandboxNotReady", "Unknown message"

    @async_trace_span("health")
    async def health(self, timeout: int = 60) -> SandboxHealth:
        """Query sandboxd's /v1/health endpoint. sandboxd runtime only.

        The legacy python-runtime has no equivalent endpoint and raises
        ``NotImplementedError``.
        """
        if not self.connector.is_sandboxd():
            raise NotImplementedError(
                "health() is only supported by the sandboxd runtime; the "
                "legacy python-runtime has no equivalent endpoint"
            )
        response = await self.connector.send_request(
            "GET", "v1/health", timeout=timeout)
        return SandboxHealth.from_sandboxd(response.json())

    @async_trace_span("metadata")
    async def metadata(self, timeout: int = 60) -> SandboxMetadata:
        """Query sandboxd's /v1/metadata endpoint. sandboxd runtime only.

        Returns orchestrator-injected, non-sensitive runtime configuration
        (e.g. sandbox id, workspace path, env). The legacy python-runtime
        has no equivalent endpoint and raises ``NotImplementedError``.
        """
        if not self.connector.is_sandboxd():
            raise NotImplementedError(
                "metadata() is only supported by the sandboxd runtime; the "
                "legacy python-runtime has no equivalent endpoint"
            )
        response = await self.connector.send_request(
            "GET", "v1/metadata", timeout=timeout)
        return SandboxMetadata.from_sandboxd(response.json())

    @property
    def commands(self) -> AsyncCommandExecutor | None:
        """Return the command client while this handle is active."""
        return self._commands

    @property
    def files(self) -> AsyncFilesystem | None:
        """Return the filesystem client while this handle is active."""
        return self._files

    @property
    def watcher(self) -> AsyncFileWatcher | None:
        """Filesystem event streaming interface (sandboxd runtime only)."""
        return self._watcher

    @property
    def is_active(self) -> bool:
        """
        Returns True if the connection hasn't been explicitly closed
        and engines are still initialized.
        """
        return not self._is_closed and self._commands is not None and self._files is not None

    async def close_connection(self) -> None:
        """
        Closes the client-side connection and disables execution engines locally,
        but leaves the remote Kubernetes Sandbox infrastructure running.

        Use this to free up local resources (like port-forwards or HTTP sessions).
        The client keeps tracking the sandbox, so ``delete_all()`` still deletes it,
        and so does automatic cleanup unless ``create_sandbox()`` got a ``claim_name``.
        """
        if self._is_closed:
            return

        await self.connector.close()

        self._commands = None
        self._files = None
        self._watcher = None

        if self.tracing_manager:
            try:
                self.tracing_manager.end_lifecycle_span()
            except Exception as e:
                logger.error(f"Failed to end tracing span: {e}")

        self._is_closed = True
        logger.info(f"Connection to sandbox claim '{self.claim_name}' has been closed.")

    def _close_for_atexit(self) -> None:
        """Release local resources without touching the owning event loop."""
        self.connector._close_for_atexit()
        self._commands = None
        self._files = None
        self._watcher = None
        self._is_closed = True

    async def terminate(self) -> None:
        """
        Permanent deletion of all server side infrastructure and client side connection.

        This method is idempotent. After a successful delete, ``claim_name`` is
        cleared so later calls are a local no-op and do not issue another DELETE.
        If the claim is already gone remotely, ``delete_sandbox_claim`` treats a
        404 as success rather than raising.

        With ``wait_for_termination``, the claim is deleted in the foreground and
        this waits up to ``termination_timeout`` seconds until it is gone. On
        expiry it raises ``TimeoutError`` and keeps ``claim_name`` so you can retry.
        Needs ``get`` on SandboxClaims.
        """
        await self.close_connection()

        if not self.claim_name:
            # Already deleted (or never successfully created a claim).
            return

        if self._wait_for_termination:
            timeout = self._termination_timeout
            deadline = time.monotonic() + timeout
            # Remember the UID so a retry after a timeout cannot delete a same-name replacement.
            if self._claim_uid_to_delete is None:
                async with asyncio.timeout(timeout):
                    claim = await self.k8s_helper.get_sandbox_claim(self.claim_name, self.namespace)
                # An overlapping terminate() may have pinned the UID first.
                if self._claim_uid_to_delete is None:
                    self._claim_uid_to_delete = claim_uid(claim)
            if self._claim_uid_to_delete is not None:
                await self.k8s_helper.delete_sandbox_claim_and_wait(
                    self.claim_name, self.namespace, max(deadline - time.monotonic(), 0),
                    self._claim_uid_to_delete)
        elif self._claim_uid_to_delete:
            # After a timed-out waiting terminate, keep deleting only that Claim.
            await self.k8s_helper.delete_pinned_sandbox_claim(
                self.claim_name, self.namespace, self._claim_uid_to_delete)
        else:
            await self.k8s_helper.delete_sandbox_claim(self.claim_name, self.namespace)

        # The client stops tracking the handle here because its claim is gone. Call
        # _on_terminated before clearing claim_name, because that name is the client's key.
        # Drop the hook afterwards, so a kept handle does not keep the client's registry alive.
        if self._on_terminated is not None:
            self._on_terminated(self)
            self._on_terminated = None

        # Clear only after success so a failed delete can be retried.
        self.claim_name = None
