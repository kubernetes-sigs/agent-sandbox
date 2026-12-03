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
"""
Async version of :class:`SandboxClient` for use in async applications.

Requires the ``async`` optional dependencies::

    pip install k8s-agent-sandbox[async]
"""

import atexit
import functools
import asyncio
import contextlib
import logging
import math
import sys
import tempfile
import uuid
from time import monotonic
from types import TracebackType
from typing import Any, Callable, Generic, Literal, Self, TypeVar

import aiohttp
from kubernetes import client as sync_client
from kubernetes_asyncio import client as async_client
from kubernetes_asyncio.client import ApiException

from ._volume_expansion import (
    CREATION_IDENTITY_LOOKUP_TIMEOUT,
    can_skip_creation_identity_lookup,
    resource_uid,
    sandbox_uid_for_claim,
)
from .claim_adoption import validate_claim_name, validate_claim_for_adoption, is_already_exists
from .async_k8s_helper import AsyncK8sHelper
from .async_connector import _DefaultSSLContext
from .async_sandbox import AsyncSandbox
from .exceptions import SandboxNotFoundError
from .k8s_helper import K8sHelper
from .pod_metadata import build_pod_metadata, validate_labels
from .utils import construct_sandbox_claim_lifecycle_spec, run_cleanup_on_sigterm
from .models import AdditionalPodMetadata, SandboxConnectionConfig, SandboxFileConfig, SandboxTracerConfig
from .trace_manager import async_trace_span, create_tracer_manager, initialize_tracer, trace

logger = logging.getLogger(__name__)

T = TypeVar("T", bound=AsyncSandbox)

# Bounds each per-claim delete issued by the atexit cleanup below. urllib3
# (used by the synchronous K8sHelper) has no default read timeout, so an
# unresponsive apiserver would otherwise hang process exit indefinitely.
_ATEXIT_DELETE_REQUEST_TIMEOUT_SECONDS = 300

# Connection/auth fields, copied from an injected kubernetes_asyncio Configuration onto a
# sync one by _sync_configuration_from_async, since the sync Configuration is only used
# for atexit cleanup and needs nothing beyond connecting and authenticating.
_CONNECTION_FIELDS = (
    "host", "api_key", "api_key_prefix", "username", "password",
    "ssl_ca_cert", "cert_file", "key_file", "verify_ssl",
    "proxy_headers", "tls_server_name", "assert_hostname",
    "socket_options", "retries", "connection_pool_maxsize",
)


def _sync_configuration_from_async(async_configuration: Any) -> sync_client.Configuration:
    """Builds the sync Configuration atexit cleanup uses from an injected async one, copying only
    ``_CONNECTION_FIELDS`` so sync-only fields (e.g. ``no_proxy``) keep their defaults and an async
    ``refresh_api_key_hook`` is never carried over."""
    sync_configuration = sync_client.Configuration()
    for field in _CONNECTION_FIELDS:
        if hasattr(async_configuration, field):
            setattr(sync_configuration, field, getattr(async_configuration, field))
    # kubernetes_asyncio leaves proxy unset and lets aiohttp read HTTPS_PROXY/NO_PROXY, while the sync
    # Configuration reads them itself, so only an explicit proxy may override that.
    if async_configuration.proxy:
        sync_configuration.proxy = async_configuration.proxy
    # Copied so neither the refresh hook nor the alias below mutates the injected config.
    sync_configuration.api_key = dict(async_configuration.api_key)
    sync_configuration.api_key_prefix = dict(async_configuration.api_key_prefix)
    _refresh_api_key_for_atexit(async_configuration.refresh_api_key_hook, sync_configuration)
    # kubernetes<36's auth_settings() reads "authorization", not kubernetes_asyncio's "BearerToken".
    for values in (sync_configuration.api_key, sync_configuration.api_key_prefix):
        if "BearerToken" in values:
            values.setdefault("authorization", values["BearerToken"])
    return sync_configuration


def _refresh_api_key_for_atexit(refresh_api_key_hook: Any, sync_configuration: Any) -> None:
    """Runs the injected client's ``refresh_api_key_hook`` against the sync copy, since kubernetes_asyncio
    only runs it when preparing a request and the token may have expired since the last one. An async hook
    can't be awaited at atexit, so its coroutine is closed unrun and the live ``api_key`` is used as-is."""
    if refresh_api_key_hook is None:
        return
    try:
        result = refresh_api_key_hook(sync_configuration)
        if asyncio.iscoroutine(result):
            result.close()
    except Exception as e:
        if sys.stderr is not None:
            print(
                "[agent-sandbox] Warning: failed to refresh API key during atexit "
                f"cleanup, using the last known one: {e}",
                file=sys.stderr,
            )


class AsyncSandboxClient(Generic[T]):
    """
    Async registry-based client for managing Sandbox lifecycles.

    Use as an async context manager for automatic cleanup::

        async with AsyncSandboxClient(connection_config=config) as client:
            sandbox = await client.create_sandbox("python-sandbox-pool")
            result = await sandbox.commands.run("echo hello")

    ``connection_config`` is required — the async client does not support
    ``SandboxLocalTunnelConnectionConfig``.

    By default (``cleanup=True``) an atexit hook is registered that deletes
    tracked sandboxes on program termination, except explicitly named Claims.
    The hook also terminates
    loop-independent local resources such as sandboxd port-forward processes.
    Pass ``cleanup=False`` to opt out of this behavior::

        client = AsyncSandboxClient(connection_config=config, cleanup=False)

    Note that this default differs from the synchronous ``SandboxClient``,
    which defaults to ``cleanup=False``; the async client opts in to safer
    out-of-the-box cleanup.

    Use ``async with`` to delete automatically managed Claims and close local
    connections. Explicitly named Claims remain caller-owned and are not
    deleted on context exit. To delete them, explicitly call
    ``await client.delete_sandbox(...)`` or ``await client.delete_all()``
    before closing the client. Outside a context manager, call
    ``await client.close()`` to close connections and the Kubernetes API client.
    """

    sandbox_class: type[T] = AsyncSandbox  # type: ignore

    def __init__(
        self,
        connection_config: SandboxConnectionConfig | None = None,
        tracer_config: SandboxTracerConfig | None = None,
        cleanup: bool = True,
        api_client: async_client.ApiClient | None = None,
        *,
        file_config: SandboxFileConfig | None = None,
    ) -> None:
        """
        Args:
            connection_config: Configuration for connecting to the sandboxes.
                Required — the async client does not support
                ``SandboxLocalTunnelConnectionConfig``.
            tracer_config: Configuration for OpenTelemetry tracing.
                Defaults to an empty SandboxTracerConfig (tracing disabled).
            cleanup: If True, registers an atexit hook to automatically delete
                tracked sandboxes when the program terminates, excluding claims
                explicitly named through create_sandbox(). The hook
                synchronously terminates loop-independent local resources and
                uses the synchronous ``K8sHelper`` for claim deletion, so it
                remains usable during interpreter shutdown. Cleanup is
                best-effort — per-claim and top-level failures emit warnings to
                ``sys.stderr`` rather than raising. Defaults to True so that
                sandboxes are not leaked when a caller forgets to clean up;
                pass ``cleanup=False`` to opt out. Note this differs from the
                synchronous ``SandboxClient``, which defaults to False.
            api_client: Optional pre-configured ``kubernetes_asyncio`` ``ApiClient``
                forwarded to the underlying ``AsyncK8sHelper`` to target a specific
                cluster/context.
            file_config: File download limits for created and attached sandboxes.
                Defaults to unlimited downloads.
        """
        if connection_config is None:
            raise ValueError(
                "connection_config is required for AsyncSandboxClient. "
                "Use SandboxDirectConnectionConfig, SandboxGatewayConnectionConfig, "
                "SandboxInClusterConnectionConfig, SandboxdPodTunnelConnectionConfig, "
                "SandboxdRouterTunnelConnectionConfig, or SandboxdInClusterConnectionConfig. "
                "Sandboxd Pod and router tunnels support async port-forwarding."
            )

        self.connection_config = connection_config
        self.file_config = file_config

        self.tracer_config = tracer_config or SandboxTracerConfig()
        if self.tracer_config.enable_tracing:
            initialize_tracer(self.tracer_config.trace_service_name)
        self.tracing_manager, self.tracer = create_tracer_manager(self.tracer_config)

        self.k8s_helper = AsyncK8sHelper(api_client=api_client)

        # The exit hook holds these two containers, so the client changes them in place and never rebinds them.
        self._active_connection_sandboxes: dict[tuple[str, str], T] = {}
        self._explicit_claims: set[tuple[str, str]] = set()
        self._lock = asyncio.Lock()
        self._default_ssl_context = _DefaultSSLContext()

        # Bind a static method to the cleanup data with functools.partial, so the hook never keeps
        # the client alive. A bound method of the client would keep it alive until exit.
        # Pass the api_client itself, not a copy, so exit cleanup reads its settings as they are at exit.
        self._exit_cleanup = functools.partial(
            AsyncSandboxClient._atexit_cleanup, self._active_connection_sandboxes, self._explicit_claims, api_client
        )
        if cleanup:
            atexit.register(self._exit_cleanup)

    def enable_auto_cleanup(self) -> Callable[[], None]:
        """Deletes tracked sandboxes on SIGTERM, then terminates the process.

        Claims named explicitly in create_sandbox() are kept, as in atexit cleanup.
        Cleanup is cut off after 10 seconds. Returns a function that stops it, and
        repeated calls return a no-op until then. Call it from the main thread,
        since other threads cannot install a signal handler. An existing SIGTERM
        handler or an ignored SIGTERM is left alone.
        """
        return run_cleanup_on_sigterm(self._exit_cleanup)

    async def __aenter__(self) -> Self:
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc_val: BaseException | None,
        exc_tb: TracebackType | None,
    ) -> None:
        try:
            await self._delete_automatic_sandboxes()
        finally:
            await self.close()

    async def close(self) -> None:
        """Shuts down tracked sandbox connections and the K8s API client.

        A connection that fails to close remains tracked so a later call can
        retry its cleanup.
        """
        async with self._lock:
            for key, sandbox in list(self._active_connection_sandboxes.items()):
                try:
                    await sandbox.close_connection()
                except Exception as e:
                    logger.error(f"Failed to close sandbox connection: {e}")
                else:
                    self._active_connection_sandboxes.pop(key, None)
        await self.k8s_helper.close()
        self._default_ssl_context = _DefaultSSLContext()

    def _attach_handle(self, sandbox: T) -> None:
        """Attach client-owned TLS setup and termination tracking to a handle."""
        # Preserve existing sandbox_class constructor signatures.
        sandbox.connector._default_ssl_context = self._default_ssl_context
        sandbox._on_terminated = functools.partial(self._untrack, self._active_connection_sandboxes)

    def _new_attached_handle(
        self,
        claim_name: str,
        namespace: str,
        sandbox_id: str,
        sandbox_uid: str | None,
        claim_uid: str | None,
    ) -> T:
        sandbox = self.sandbox_class(
            claim_name=claim_name,
            sandbox_id=sandbox_id,
            namespace=namespace,
            connection_config=self.connection_config,
            tracer_config=self.tracer_config,
            k8s_helper=self.k8s_helper,
            **({"file_config": self.file_config} if self.file_config is not None else {}),
        )
        sandbox._lifecycle_uid = sandbox_uid
        sandbox._claim_uid = claim_uid if sandbox_uid is not None else None
        self._attach_handle(sandbox)
        return sandbox

    async def create_sandbox(
        self,
        warmpool: str,
        namespace: str = "default",
        sandbox_ready_timeout: int = 180,
        labels: dict[str, str] | None = None,
        *,
        claim_name: str | None = None,
        adopt_existing: bool = False,
        shutdown_after_seconds: int | None = None,
        shutdown_policy: Literal["Delete", "DeleteForeground", "Retain"] | None = None,
        ttl_seconds_after_finished: int | None = None,
        volume_claim_templates: list[dict[str, Any]] | None = None,
        pod_labels: dict[str, str] | None = None,
        pod_annotations: dict[str, str] | None = None,
        env: dict[str, str] | None = None,
    ) -> T:
        """Provisions a new Sandbox claim and returns an async Sandbox handle.

        Args:
            warmpool: Name of the SandboxWarmPool to use.
            namespace: Kubernetes namespace for the claim.
            sandbox_ready_timeout: Seconds to wait for the sandbox to be ready.
            labels: Optional Kubernetes labels to attach to the claim object
                (``SandboxClaim.metadata.labels``).
            claim_name: Optional DNS-1123 Claim name. Explicit names remain
                caller-owned and are excluded from automatic cleanup.
            adopt_existing: On AlreadyExists, attach to the existing named Claim after
                checking its warm pool and that it is not terminating. Requires
                claim_name. Creation options are not reapplied on adoption;
                the existing lifecycle is preserved.
            shutdown_after_seconds: Optional TTL in seconds. When set, the
                claim's ``spec.lifecycle`` is populated with a ``shutdownTime``
                of *now + shutdown_after_seconds* (UTC) and a ``shutdownPolicy``
                of ``"Delete"`` unless shutdown_policy is given.
                Must be a positive integer.
            shutdown_policy: Value for ``spec.lifecycle.shutdownPolicy``.
                When a timer is set and no policy is given, the SDK sends Delete;
                the API's own default for an omitted policy is Retain.
                Retain keeps the claim and deletes its Sandbox. With cleanup
                enabled and a generated name, the client still deletes a Retain
                claim on exit.
            ttl_seconds_after_finished: Seconds, zero or more, for
                ``spec.lifecycle.ttlSecondsAfterFinished``. The timer starts only
                when the Pod reaches Succeeded or Failed. A Pod with
                restartPolicy Always never does, so pair this with
                shutdown_after_seconds. With both timers, the earlier deadline wins.
            volume_claim_templates: Optional list of volume claim templates
                to override/merge with the sandbox template.
            pod_labels: Optional labels stamped onto the running Sandbox **Pod**
                via ``spec.additionalPodMetadata.labels``. Unlike ``labels``
                (which land on the claim object), these are readable from inside
                the sandbox through the Downward API.
            pod_annotations: Optional annotations stamped onto the running
                Sandbox **Pod** via ``spec.additionalPodMetadata.annotations``.
            env: Optional environment variables to inject into the SandboxClaim.
                Setting this populates ``spec.env`` and forces a cold start
                from the warm pool template instead of adopting a pre-warmed
                pod, which may increase startup latency.

        Example::

            async with AsyncSandboxClient(connection_config=config) as client:
                sandbox = await client.create_sandbox("python-sandbox-pool")
                result = await sandbox.commands.run("echo 'Hello'")
        """
        if not warmpool:
            raise ValueError("Warmpool name cannot be empty.")

        if labels:
            validate_labels(labels)

        pod_metadata = build_pod_metadata(pod_labels, pod_annotations)

        lifecycle = construct_sandbox_claim_lifecycle_spec(
            shutdown_after_seconds, shutdown_policy=shutdown_policy,
            ttl_seconds_after_finished=ttl_seconds_after_finished,
        ) or None

        generated_name = claim_name is None
        if adopt_existing and generated_name:
            raise ValueError("adopt_existing requires an explicit claim_name.")
        if claim_name is None:
            claim_name = f"sandbox-claim-{uuid.uuid4().hex[:8]}"
        else:
            validate_claim_name(claim_name)
            self._explicit_claims.add((namespace, claim_name))

        cleanup_generated = generated_name
        claim_uid = None
        key = (namespace, claim_name)

        try:
            try:
                created_claim: dict[str, Any] | None = await self._create_claim(
                    claim_name,
                    warmpool,
                    namespace,
                    labels=labels,
                    lifecycle=lifecycle,
                    volume_claim_templates=volume_claim_templates,
                    pod_metadata=pod_metadata,
                    env=env,
                )
            except ApiException as error:
                if error.status == 409:
                    cleanup_generated = False
                if not (adopt_existing and is_already_exists(error)):
                    raise
                created_claim = await self.k8s_helper.get_sandbox_claim(claim_name, namespace)
            if not generated_name:
                validate_claim_for_adoption(created_claim, claim_name, warmpool)
            # Wait for the claim to be bound and Ready in a single watch.
            # The claim status carries the sandbox name (which differs from
            # the claim name with warm pools) and the forwarded Ready
            # condition in the same status update, so no second watch on the
            # Sandbox resource is needed. The watch starts from the create
            # response's resourceVersion so the apiserver serves it from the
            # watch cache instead of a quorum etcd read per wait.
            claim_rv = None
            if isinstance(created_claim, dict):
                metadata = created_claim.get("metadata") or {}
                claim_rv = metadata.get("resourceVersion")
                claim_uid = resource_uid(created_claim)
            wait_kwargs: dict[str, Any] = {}
            if claim_uid is not None:
                wait_kwargs["expected_uid"] = claim_uid
            if not generated_name:
                wait_kwargs.update(expected_uid=claim_uid, initial_claim=created_claim)
            ready_deadline = monotonic() + sandbox_ready_timeout

            def remaining_revalidation_budget() -> float:
                remaining = ready_deadline - monotonic()
                if remaining <= 0:
                    raise TimeoutError(
                        f"Could not revalidate readiness of SandboxClaim '{claim_name}' "
                        f"within {sandbox_ready_timeout} seconds."
                    )
                return remaining

            revalidating = False
            while True:
                retry_timeout = remaining_revalidation_budget() if revalidating else None
                # The Kubernetes watch takes integer seconds. Keep its timeout
                # positive while the local timeout enforces the fractional budget.
                async with asyncio.timeout(retry_timeout):
                    async with self._lock:
                        previous = self._active_connection_sandboxes.get(key)
                    watch_timeout = (
                        math.ceil(remaining_revalidation_budget()) if revalidating else sandbox_ready_timeout
                    )
                    sandbox_id = await self._wait_for_claim_ready(
                        claim_name, namespace, watch_timeout, resource_version=claim_rv,
                        **wait_kwargs,
                    )
                lookup_timeout = min(CREATION_IDENTITY_LOOKUP_TIMEOUT, ready_deadline - monotonic())
                sandbox_uid = await self._try_read_created_sandbox_uid(
                    sandbox_id, namespace, claim_uid, lookup_timeout,
                )

                # Let an already Ready claim publish immediately if its
                # optional identity read used the last of the budget.
                publish_timeout = max(0.0, ready_deadline - monotonic()) if revalidating else None
                async with asyncio.timeout(publish_timeout), self._lock:
                    if self._active_connection_sandboxes.get(key) is not previous:
                        # Revalidate the original Claim without replaying its
                        # creation response before reusing or replacing a handle.
                        claim_rv = None
                        wait_kwargs.pop("initial_claim", None)
                        revalidating = True
                        continue
                    if previous and self._matches_attachment(previous, sandbox_id, sandbox_uid, claim_uid):
                        # Preserve extension state across serial retries on this client.
                        return previous
                    sandbox = self._new_attached_handle(claim_name, namespace, sandbox_id, sandbox_uid, claim_uid)
                    self._active_connection_sandboxes[key] = sandbox
                    break
        except (Exception, asyncio.CancelledError):
            if cleanup_generated:
                # Preserve legacy rollback even if the create response was lost.
                delete_kwargs = {"expected_uid": claim_uid} if claim_uid else {}
                try:
                    await asyncio.shield(self._delete_claim(claim_name, namespace, **delete_kwargs))
                except Exception as cleanup_error:
                    logger.error(f"Failed to roll back SandboxClaim '{claim_name}': {cleanup_error}")
            raise

        if previous is not None:
            await previous.close_connection()
        return sandbox

    async def _try_read_created_sandbox_uid(
        self, sandbox_id: str, namespace: str, claim_uid: str | None, lookup_timeout: float,
    ) -> str | None:
        if claim_uid is None or lookup_timeout <= 0:
            return None
        try:
            async with asyncio.timeout(lookup_timeout):
                sandbox_resource = await self.k8s_helper.get_sandbox(
                    sandbox_id, namespace, _request_timeout=lookup_timeout,
                )
        except ApiException as error:
            if not can_skip_creation_identity_lookup(error.status):
                raise
            # The Claim is Ready. A failed identity lookup only prevents expansion.
        except (aiohttp.ClientSSLError, aiohttp.ServerFingerprintMismatch):
            raise
        except (aiohttp.ClientConnectionError, aiohttp.ClientPayloadError, ConnectionError, TimeoutError):
            pass
        else:
            return sandbox_uid_for_claim(sandbox_resource, sandbox_id, claim_uid)
        return None

    async def get_sandbox(
        self,
        claim_name: str,
        namespace: str = "default",
        resolve_timeout: int = 30,
        warmpool_name: str | None = None,
    ) -> T:
        """Retrieves an existing sandbox handle given a sandbox claim name.

        Args:
            claim_name: Name of the SandboxClaim to attach to.
            namespace: Kubernetes namespace the claim lives in.
            resolve_timeout: Seconds to wait while resolving the sandbox
                name from the claim status.
            warmpool_name: Optional SandboxWarmPool name to validate against
                the existing claim's ``spec.warmPoolRef.name``.
                When supplied and the claim references a different
                warmpool, ``ValueError`` is raised before returning a
                handle. Mirrors the sync ``SandboxClient.get_sandbox``
                guard so async session-reattach callers get the same
                refuse-on-mismatch semantics.

        Example::

            sandbox = await client.get_sandbox("sandbox-claim-1234abcd")
            result = await sandbox.commands.run("ls -la")
        """
        key = (namespace, claim_name)

        while True:
            async with self._lock:
                existing = self._active_connection_sandboxes.get(key)
            sandbox_id, sandbox_uid, claim_uid = await self._resolve_attachment(
                claim_name, namespace, resolve_timeout, warmpool_name, existing,
            )

            new_handle = None
            if not (existing and self._matches_attachment(existing, sandbox_id, sandbox_uid, claim_uid)):
                new_handle = self._new_attached_handle(claim_name, namespace, sandbox_id, sandbox_uid, claim_uid)

            async with self._lock:
                tracked = self._active_connection_sandboxes.get(key)
                if tracked and self._matches_attachment(tracked, sandbox_id, sandbox_uid, claim_uid):
                    handle = tracked
                elif tracked is existing and new_handle is not None:
                    self._active_connection_sandboxes[key] = new_handle
                    handle = new_handle
                else:
                    # A concurrent attach published a different identity while
                    # our lookup was pending. Read Kubernetes again before replacing it.
                    handle = None

            discarded = existing if new_handle is not None and handle is new_handle else new_handle
            if discarded is not None:
                try:
                    await discarded.close_connection()
                except Exception as error:
                    logger.error(
                        f"Failed to close stale sandbox connection for '{claim_name}' "
                        f"in namespace '{namespace}': {error}"
                    )
            if handle is not None:
                return handle

    @staticmethod
    def _matches_attachment(
        handle: AsyncSandbox, sandbox_id: str, sandbox_uid: str | None, claim_uid: str | None,
    ) -> bool:
        return handle.is_active and handle.sandbox_id == sandbox_id and (
            (sandbox_uid is None and (claim_uid is None or handle._claim_uid in (None, claim_uid)))
            or (handle._lifecycle_uid, handle._claim_uid) == (sandbox_uid, claim_uid)
        )

    async def _resolve_attachment(
        self,
        claim_name: str,
        namespace: str,
        resolve_timeout: int,
        warmpool_name: str | None,
        existing: T | None,
    ) -> tuple[str, str | None, str | None]:
        try:
            claim_object = await self.k8s_helper.get_sandbox_claim(claim_name, namespace)
            if not claim_object:
                raise SandboxNotFoundError(
                    f"SandboxClaim '{claim_name}' not found in namespace '{namespace}'."
                )
            if warmpool_name is not None:
                existing_warmpool = (
                    claim_object.get("spec", {})
                    .get("warmPoolRef", {})
                    .get("name")
                )
                if existing_warmpool != warmpool_name:
                    raise ValueError(
                        f"SandboxClaim '{claim_name}' in namespace '{namespace}' references "
                        f"warmpool '{existing_warmpool}', not '{warmpool_name}'. Refusing "
                        f"to reattach."
                    )
            sandbox_id = await self.k8s_helper.resolve_sandbox_name(
                claim_name, namespace, timeout=resolve_timeout, initial_claim=claim_object
            )
            sandbox_object = await self.k8s_helper.get_sandbox(sandbox_id, namespace)
            if not sandbox_object:
                raise SandboxNotFoundError(f"Underlying Sandbox '{sandbox_id}' not found.")
            claim_uid = resource_uid(claim_object)
            sandbox_uid = sandbox_uid_for_claim(sandbox_object, sandbox_id, claim_uid)
        except ValueError:
            # Warmpool mismatch is a signed-off refusal — propagate
            # untouched so the caller sees the security-relevant reason
            # rather than a generic "not found" wrap.
            raise
        except Exception as e:
            # Other callers may hold this handle, so close it only once its claim
            # or Sandbox is gone. It stays tracked because cleanup only reaches
            # tracked handles.
            if existing and await self._claim_or_sandbox_gone(claim_name, existing.sandbox_id, namespace):
                await existing.close_connection()
            raise SandboxNotFoundError(
                f"Sandbox claim '{claim_name}' not found or resolution failed "
                f"in namespace '{namespace}': {e}"
            ) from e

        return sandbox_id, sandbox_uid, claim_uid

    async def _claim_or_sandbox_gone(self, claim_name: str, sandbox_id: str, namespace: str) -> bool:
        """Returns True if the claim or the Sandbox is gone, False if both exist or a GET fails."""
        try:
            claim = await self.k8s_helper.get_sandbox_claim(claim_name, namespace)
            if not claim:
                return True
            return await self.k8s_helper.get_sandbox(sandbox_id, namespace) is None
        except Exception:
            return False

    async def list_active_sandboxes(self) -> list[tuple[str, str]]:
        """Returns a list of ``(namespace, claim_name)`` tuples currently managed."""
        async with self._lock:
            for key, obj in list(self._active_connection_sandboxes.items()):
                if not obj.is_active:
                    self._active_connection_sandboxes.pop(key, None)
            return list(self._active_connection_sandboxes.keys())

    @staticmethod
    def _untrack(registry: dict[tuple[str, str], T], sandbox: AsyncSandbox) -> None:
        # terminate() calls this after a successful delete, while claim_name is still
        # set, so the None check only narrows its type. A newer handle may have
        # replaced this one for the same claim, so remove only this exact handle.
        # This is static and bound to the registry with functools.partial, so a tracked
        # handle never keeps the client alive. An instance method would keep it alive.
        if sandbox.claim_name is None:
            return
        key = (sandbox.namespace, sandbox.claim_name)
        if registry.get(key) is sandbox:
            del registry[key]

    async def list_all_sandboxes(self, namespace: str = "default", label_selector: str | None = None) -> list[str]:
        """Lists all SandboxClaim names in the Kubernetes cluster for a namespace.

        Args:
            namespace: Kubernetes namespace to list claims in.
            label_selector: Optional Kubernetes label selector string
                (e.g. ``"app=myapp"``). When set, only claims matching
                the selector are returned.
        """
        return await self.k8s_helper.list_sandbox_claims(namespace, label_selector=label_selector)

    async def delete_sandbox(self, claim_name: str, namespace: str = "default") -> None:
        """Stops the client side connection and deletes the Kubernetes resources."""
        key = (namespace, claim_name)
        async with self._lock:
            sandbox = self._active_connection_sandboxes.get(key)
        try:
            if sandbox:
                await sandbox.terminate()
                async with self._lock:
                    self._active_connection_sandboxes.pop(key, None)
            else:
                await self._delete_claim(claim_name, namespace)
        except Exception as e:
            logger.error(
                f"Failed to delete sandbox '{claim_name}' in namespace '{namespace}': {e}"
            )

    async def delete_all(self) -> None:
        """Cleanup all tracked sandboxes managed by this client."""
        async with self._lock:
            items = list(self._active_connection_sandboxes.items())

        for (ns, claim_name), _ in items:
            try:
                await self.delete_sandbox(claim_name, namespace=ns)
            except Exception as e:
                logger.error(f"Cleanup failed for {claim_name} in namespace {ns}: {e}")

    async def _delete_automatic_sandboxes(self) -> None:
        async with self._lock:
            claims = list(self._active_connection_sandboxes)
        for namespace, claim_name in claims:
            if (namespace, claim_name) not in self._explicit_claims:
                await self.delete_sandbox(claim_name, namespace)

    @staticmethod
    def _atexit_cleanup(
        registry: dict[tuple[str, str], T],
        explicit_claims: set[tuple[str, str]],
        injected_api_client: async_client.ApiClient | None,
    ) -> None:
        """Best-effort atexit cleanup for claims and local sandbox resources.

        Tracked sandbox handles use their synchronous, loop-independent
        emergency path first so sandboxd port-forward processes are not left
        behind. Claim deletion uses the synchronous :class:`K8sHelper` because
        an atexit handler may run after async event-loop resources and the
        process-wide executor have started shutting down. An injected
        ``api_client``'s connection settings are read at cleanup time and
        mirrored onto that helper so it targets the same cluster. Per-claim
        failures and top-level errors are reported to ``sys.stderr`` rather than raised.
        """
        try:
            claims = list(registry.keys())
            tracked = [
                (key, registry[key]) for key in claims
            ]
            if not tracked:
                return

            for _, sandbox in tracked:
                try:
                    sandbox._close_for_atexit()
                except Exception as e:
                    if sys.stderr is not None:
                        print(
                            "[agent-sandbox] Warning: failed to close sandbox "
                            f"connection during atexit cleanup: {e}",
                            file=sys.stderr,
                        )

            atexit_api_client = None
            if injected_api_client is not None:
                atexit_api_client = sync_client.ApiClient(
                    configuration=_sync_configuration_from_async(injected_api_client.configuration),
                    cookie=injected_api_client.cookie,
                )
                for name, value in dict(injected_api_client.default_headers).items():
                    atexit_api_client.set_default_header(name, value)

            # kubernetes registers its own atexit removal of extracted inline cert files, but Python drops
            # registrations made from inside a running atexit hook, so they go in a directory removed here.
            # An injected api_client loads no kubeconfig, so it needs no directory.
            kube_config_dir_cm = (
                contextlib.nullcontext() if atexit_api_client is not None else tempfile.TemporaryDirectory()
            )
            with kube_config_dir_cm as kube_config_dir:
                helper = K8sHelper(api_client=atexit_api_client, kube_config_temp_dir=kube_config_dir)
                for ns, claim_name in (key for key, _ in tracked):
                    if (ns, claim_name) in explicit_claims:
                        continue
                    try:
                        helper.delete_sandbox_claim(
                            claim_name,
                            ns,
                            _request_timeout=_ATEXIT_DELETE_REQUEST_TIMEOUT_SECONDS,
                        )
                    except Exception as e:
                        if sys.stderr is not None:
                            print(
                                f"[agent-sandbox] Warning: failed to delete sandbox claim "
                                f"'{claim_name}' in namespace '{ns}' during atexit cleanup: {e}",
                                file=sys.stderr,
                            )
        except Exception as e:
            if sys.stderr is not None:
                print(
                    f"[agent-sandbox] Warning: atexit cleanup failed: {e}",
                    file=sys.stderr,
                )

    @async_trace_span("create_claim")
    async def _create_claim(
        self,
        claim_name: str,
        warmpool_name: str,
        namespace: str,
        labels: dict[str, str] | None = None,
        lifecycle: dict[str, Any] | None = None,
        volume_claim_templates: list[dict[str, Any]] | None = None,
        pod_metadata: AdditionalPodMetadata | None = None,
        env: dict[str, str] | None = None,
    ) -> dict[str, Any]:
        """Create a claim with lifecycle, metadata, and trace context."""
        span = trace.get_current_span()
        if span.is_recording():
            span.set_attribute("sandbox.claim.name", claim_name)
            if lifecycle:
                if "shutdownTime" in lifecycle:
                    span.set_attribute("sandbox.lifecycle.shutdown_time", lifecycle["shutdownTime"])
                span.set_attribute("sandbox.lifecycle.shutdown_policy", lifecycle["shutdownPolicy"])

        annotations = {}
        if self.tracing_manager:
            trace_context_str = self.tracing_manager.get_trace_context_json()
            if trace_context_str:
                annotations["opentelemetry.io/trace-context"] = trace_context_str

        return await self.k8s_helper.create_sandbox_claim(
            claim_name,
            warmpool_name,
            namespace,
            annotations=annotations,
            labels=labels,
            lifecycle=lifecycle,
            volume_claim_templates=volume_claim_templates,
            pod_metadata=pod_metadata,
            env=env,
        )

    @async_trace_span("wait_for_claim_ready")
    async def _wait_for_claim_ready(self, claim_name: str, namespace: str, timeout: int, resource_version: str | None = None, **kwargs: Any) -> str:
        """Waits for the SandboxClaim to be bound and Ready, returning the sandbox name."""
        return await self.k8s_helper.wait_for_claim_ready(claim_name, namespace, timeout, resource_version=resource_version, **kwargs)

    @async_trace_span("wait_for_sandbox_ready")
    async def _wait_for_sandbox_ready(
        self, sandbox_id: str, namespace: str, timeout: int
    ) -> None:
        """Waits for the Sandbox custom resource to have a 'Ready' status."""
        await self.k8s_helper.wait_for_sandbox_ready(sandbox_id, namespace, timeout)

    @async_trace_span("delete_claim")
    async def _delete_claim(self, claim_name: str, namespace: str, **kwargs: Any) -> None:
        """Delete a claim through the client's shared Kubernetes helper."""
        await self.k8s_helper.delete_sandbox_claim(claim_name, namespace, **kwargs)
