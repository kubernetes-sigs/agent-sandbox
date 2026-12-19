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

"""Async HTTP and sandboxd transports used by the Python SDK.

Router-based connections share an ``httpx`` client. The sandboxd runtime uses
either a direct in-cluster address or one ``kubectl port-forward`` to a Pod or
router. The connector owns both REST and gRPC transports.
"""
from __future__ import annotations

import asyncio
import inspect
import logging
import math
import os
import socket
import ssl
from collections.abc import Awaitable, Callable
from types import ModuleType
from typing import TYPE_CHECKING, Any, cast

import certifi

from ._async_http import backend_for_client, load_http_backend
from .async_k8s_helper import AsyncK8sHelper
from .exceptions import (
    SandboxNoServiceError,
    SandboxNotReadyError,
    SandboxPortForwardError,
    SandboxRequestError,
)
from .models import (
    SandboxConnectionConfig,
    SandboxDirectConnectionConfig,
    SandboxGatewayConnectionConfig,
    SandboxInClusterConnectionConfig,
    SandboxLocalTunnelConnectionConfig,
    SandboxdPodTunnelConnectionConfig,
    SandboxdInClusterConnectionConfig,
    SandboxdRouterTunnelConnectionConfig,
)
from .metrics import record_discovery_latency
from .utils import async_kubectl_kubeconfig_args, merge_headers, sandboxd_auth_headers

if TYPE_CHECKING:
    import httpx

    from ._async_http import AsyncHTTPClient, HTTPTimeout

logger = logging.getLogger(__name__)

RETRYABLE_STATUS_CODES = {500, 502, 503, 504}
# POST endpoints include command execution, so replaying them can duplicate
# side effects after the server handled a request but returned a 5xx response.
RETRYABLE_METHODS = {"GET", "PUT", "DELETE"}
MAX_RETRIES = 5
BACKOFF_FACTOR = 0.5
_ERROR_BODY_LIMIT = 64 * 1024


async def _capture_streamed_error_body(response: httpx.Response) -> None:
    """Preserve a bounded error body before closing a streamed response."""
    chunks: list[bytes] = []
    captured = 0
    try:
        async for chunk in response.aiter_bytes(chunk_size=8192):
            if not chunk:
                continue
            remaining = _ERROR_BODY_LIMIT - captured
            if remaining <= 0:
                break
            chunk = chunk[:remaining]
            chunks.append(chunk)
            captured += len(chunk)
            if captured >= _ERROR_BODY_LIMIT:
                break
        # httpx exposes content and text only after the response has been read.
        # Cache the bounded body so diagnostics remain available after close().
        response._content = b"".join(chunks)
    except Exception:
        # Error reporting must not hide the original request failure.
        logger.debug("Unable to capture streamed error response body", exc_info=True)


def _router_timeout_header_value(
    timeout: Any, timeout_type: type[HTTPTimeout]
) -> str | None:
    """Return a positive read timeout suitable for the router header."""
    value = None
    if isinstance(timeout, bool):
        return None
    if isinstance(timeout, (int, float)):
        value = timeout
    elif isinstance(timeout, timeout_type):
        value = timeout.read
    else:
        return None

    if value is None or not math.isfinite(value) or value <= 0:
        return None
    return str(value)


def _default_verify_locations() -> tuple[str | None, str | None]:
    if cafile := os.getenv("SSL_CERT_FILE"):
        return cafile, None
    if capath := os.getenv("SSL_CERT_DIR"):
        return None, capath
    return certifi.where(), None


def _create_default_ssl_context() -> ssl.SSLContext:
    cafile, capath = _default_verify_locations()
    return ssl.create_default_context(cafile=cafile, capath=capath)


def _build_ssl_context(config: SandboxDirectConnectionConfig) -> ssl.SSLContext:
    """Build the TLS context (httpx deprecates verify/cert paths)."""
    if config.ca_cert:
        context = ssl.create_default_context(cafile=config.ca_cert)
    else:
        # Same trust store as the default client.
        context = _create_default_ssl_context()
    if config.client_cert:
        context.load_cert_chain(*config.client_cert)
    return context


class _DefaultSSLContext:
    """Reuse default trust within one SDK client while detecting CA replacement.

    Callers must not modify a shared context after it has been returned.
    """

    def __init__(self) -> None:
        self._context: ssl.SSLContext | None = None
        self._key: tuple[str, int, int, int, int, int] | None = None

    def __call__(self) -> ssl.SSLContext:
        # Match HTTPX 0.28.1's trust selection.
        # test_httpx_default_trust_selection_contract fails if that selection
        # changes. Directory trust stores can change below the directory itself. Leave
        # those, and contexts with key logging, to HTTPX's normal loading path.
        cafile, capath = _default_verify_locations()
        if cafile is None or os.getenv("SSLKEYLOGFILE"):
            return ssl.create_default_context(cafile=cafile, capath=capath)
        try:
            info = os.stat(cafile)
        except OSError:
            # Let HTTPX report inaccessible trust stores through its normal path.
            return ssl.create_default_context(cafile=cafile)
        key = (cafile, info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns)
        if self._context is None or key != self._key:
            context = ssl.create_default_context(cafile=cafile)
            self._context = context
            self._key = key
        return self._context


class AsyncSandboxConnector:
    """
    Async connector for communicating with a Sandbox over HTTP using httpx.

    Supports DirectConnection, GatewayConnection, InCluster, and sandboxd
    modes, including Pod and router tunnels. The legacy LocalTunnel mode
    requires the synchronous SandboxConnector.
    """

    def __init__(
        self,
        sandbox_id: str,
        namespace: str,
        connection_config: SandboxConnectionConfig,
        k8s_helper: AsyncK8sHelper,
        get_pod_ip: Callable[[], Awaitable[str | None]] | None = None,
        get_pod_name: Callable[[], Awaitable[str | None]] | None = None,
        get_service_fqdn: Callable[[], Awaitable[str | None]] | None = None,
    ) -> None:
        if isinstance(connection_config, SandboxLocalTunnelConnectionConfig):
            raise ValueError(
                "AsyncSandboxConnector does not support SandboxLocalTunnelConnectionConfig. "
                "Use SandboxDirectConnectionConfig, SandboxGatewayConnectionConfig, "
                "SandboxInClusterConnectionConfig, "
                "SandboxdPodTunnelConnectionConfig, "
                "SandboxdRouterTunnelConnectionConfig, or "
                "SandboxdInClusterConnectionConfig instead. "
                "For local development, use the synchronous SandboxClient."
            )
        self.id = sandbox_id
        self.namespace = namespace
        self.connection_config = connection_config
        self._sandboxd_auth_headers = sandboxd_auth_headers(connection_config)
        self.k8s_helper = k8s_helper
        self._get_pod_ip = get_pod_ip
        self._get_service_fqdn = get_service_fqdn
        self._grpc_channel: Any = None
        self._grpc_channel_target: str | None = None
        self._grpc_channel_pod_ip: str | None = None
        self._incluster_target: str | None = None
        self._incluster_transport_token = object()
        # Command and filesystem calls may arrive together on first use. The
        # lock keeps channel creation and replacement single-owner.
        self._grpc_lock = asyncio.Lock()
        # Serialize endpoint resolution and teardown so close cannot race with
        # a new tunnel or gRPC channel being published.
        self._lifecycle_lock = asyncio.Lock()
        self._closed = False
        self._close_complete = False
        self.grpc_target: str | None = None
        self._sandboxd_strategy: (
            AsyncSandboxdPodTunnelStrategy | AsyncSandboxdInClusterStrategy | None
        ) = None
        if isinstance(connection_config, (SandboxdPodTunnelConnectionConfig, SandboxdRouterTunnelConnectionConfig)):
            self._sandboxd_strategy = AsyncSandboxdPodTunnelStrategy(
                sandbox_id=sandbox_id,
                namespace=namespace,
                config=connection_config,
                get_pod_name=get_pod_name,
                api_client=k8s_helper.injected_api_client,
            )
        elif isinstance(connection_config, SandboxdInClusterConnectionConfig):
            self._sandboxd_strategy = AsyncSandboxdInClusterStrategy(
                config=connection_config,
                get_pod_ip=get_pod_ip,
                get_service_fqdn=get_service_fqdn,
            )

        self._base_url: str | None = None
        self._pod_ip: str | None = None
        self._pod_ip_resolved = False
        self._pod_ip_auth_failed = False
        self._cached_pod_ip_url: str | None = None
        
        self._dns_url: str | None = None
        self._server_port: int | None = None
        if isinstance(connection_config, SandboxInClusterConnectionConfig):
            self._dns_url = (
                f"http://{sandbox_id}.{namespace}"
                f".svc.cluster.local:{connection_config.server_port}"
            )
            self._server_port = connection_config.server_port
        else:
            self._dns_url = None
            self._server_port = None

        self._inject_router_headers = not isinstance(
            connection_config,
            (
                SandboxInClusterConnectionConfig,
                SandboxdPodTunnelConnectionConfig,
                SandboxdInClusterConnectionConfig,
            ),
        )

        self._extra_headers: dict[str, str] = {}
        self._ssl_context: ssl.SSLContext | None = None
        self._default_ssl_context: Callable[[], ssl.SSLContext] = _create_default_ssl_context
        self._default_http_backend: ModuleType | None = None
        self._http: tuple[AsyncHTTPClient, ModuleType] | None = None
        if isinstance(connection_config, SandboxDirectConnectionConfig):
            self._extra_headers = connection_config.extra_headers
            if connection_config.ca_cert or connection_config.client_cert:
                # Load explicit certificates per handle so new handles observe
                # rotations. Report invalid paths during handle construction.
                self._ssl_context = _build_ssl_context(connection_config)

    def transfer_state_from(self, other: AsyncSandboxConnector) -> None:
        """Carry the default SSL-context provider when the handle replaces a closed connector."""
        self._default_http_backend = other._default_http_backend
        self._default_ssl_context = other._default_ssl_context

    def _ensure_http(self) -> tuple[AsyncHTTPClient, ModuleType]:
        """Create the HTTP client on first use within this connector's event loop."""
        if self._http is None:
            self._ensure_open()
            # Initialization is synchronous, so tasks on one event loop cannot
            # publish competing clients or contexts.
            backend = self._default_http_backend or load_http_backend()
            context = self._ssl_context or self._default_ssl_context()
            transport = backend.AsyncHTTPTransport(verify=context)
            client = backend.AsyncClient(transport=transport, timeout=60.0)
            self._default_http_backend = backend
            self._http = client, backend
        return self._http

    def _ensure_client(self) -> httpx.AsyncClient:
        client, _ = self._ensure_http()
        return cast("httpx.AsyncClient", client)

    @property
    def client(self) -> httpx.AsyncClient:
        """Return the HTTP client, creating it on first access."""
        return self._ensure_client()

    @client.setter
    def client(self, value: AsyncHTTPClient) -> None:
        self._http = value, backend_for_client(value)

    async def _resolve_base_url(self) -> str:
        """Resolve the HTTP endpoint for the configured connection mode."""
        if self._sandboxd_strategy is not None:
            if isinstance(self._sandboxd_strategy, AsyncSandboxdInClusterStrategy):
                # A failed Pod IP refresh must not leave the previous target usable.
                self.grpc_target = None
            try:
                base_url, self.grpc_target = await self._sandboxd_strategy.connect()
            except Exception:
                if isinstance(self._sandboxd_strategy, AsyncSandboxdInClusterStrategy):
                    self._incluster_target = None
                    self._incluster_transport_token = object()
                raise
            if isinstance(self._sandboxd_strategy, AsyncSandboxdInClusterStrategy):
                if self.grpc_target != self._incluster_target:
                    self._incluster_target = self.grpc_target
                    self._incluster_transport_token = object()
            return base_url

        if isinstance(self.connection_config, SandboxInClusterConnectionConfig):
            if self._get_pod_ip:
                if self._pod_ip_resolved:
                    if self._cached_pod_ip_url:
                        return self._cached_pod_ip_url
                else:
                    pod_ip = await self._get_pod_ip()
                    if pod_ip:
                        self._pod_ip = pod_ip
                        host = f"[{pod_ip}]" if ":" in pod_ip else pod_ip
                        cached = f"http://{host}:{self._server_port}"
                        self._cached_pod_ip_url = cached
                        self._pod_ip_resolved = True
                        return cached
            if self._dns_url is None:
                raise ValueError(
                    "AsyncSandboxConnector failed to resolve an in-cluster base URL."
                )
            return self._dns_url

        if self._base_url:
            return self._base_url

        if isinstance(self.connection_config, SandboxDirectConnectionConfig):
            self._base_url = self.connection_config.api_url
        elif isinstance(self.connection_config, SandboxGatewayConnectionConfig):
            with record_discovery_latency("gateway"):
                ip_address = await self.k8s_helper.wait_for_gateway_ip(
                    self.connection_config.gateway_name,
                    self.connection_config.gateway_namespace,
                    self.connection_config.gateway_ready_timeout,
                )
            host = f"[{ip_address}]" if ":" in ip_address else ip_address
            self._base_url = f"http://{host}"
        else:
            raise ValueError(
                f"AsyncSandboxConnector does not support {type(self.connection_config).__name__}."
            )

        if not isinstance(self._base_url, str):
            raise ValueError("AsyncSandboxConnector failed to resolve a base URL.")
        return self._base_url

    async def _routing_pod_ip(
        self, get_pod_ip: Callable[[], Awaitable[str | None]] | None
    ) -> str | None:
        """Return the Pod IP to advertise, or None when the router should resolve it."""
        if (
            isinstance(self.connection_config, SandboxdRouterTunnelConnectionConfig)
            and not self.connection_config.pod_ip_routing
        ):
            return None
        if not get_pod_ip or self._pod_ip_auth_failed:
            return None
        if not self._pod_ip_resolved:
            try:
                pod_ip = await get_pod_ip()
                if pod_ip:
                    self._pod_ip = pod_ip
                    self._pod_ip_resolved = True
            except Exception as e:
                status_code = getattr(getattr(e, "response", None), "status_code", None)
                if status_code in (401, 403):
                    self._pod_ip_auth_failed = True
                    logger.debug(f"K8s API auth failed ({status_code}). Permanently disabling direct pod IP routing for this client instance.")
                else:
                    logger.debug(f"Transient failure resolving pod IP for direct routing: {e}")
        return self._pod_ip

    async def send_request(
        self, method: str, endpoint: str, *, stream: bool = False, **kwargs: Any
    ) -> httpx.Response:
        """Sends an HTTP request asynchronously to the sandbox with standard parameters.

        This method automatically resolves the gateway connection, appends the router/sandbox
        identity headers, overrides redirect options to disable client-side automatic
        redirection (for security/SSRF mitigation), and raises appropriate exceptions on errors.

        Args:
            method: The HTTP method (e.g., "GET", "POST").
            endpoint: The API endpoint path.
            stream: Return the response without buffering its body. The caller
                must close streaming responses with ``aclose()``.
            **kwargs: Extra keyword arguments passed directly to the underlying
                `httpx.AsyncClient.request` invocation. Note that 'follow_redirects'
                is explicitly popped and overridden. `allowed_statuses` may be
                supplied as a set of status codes that should be returned without
                raising an HTTP status error.

        Returns:
            The `httpx.Response` object representing the response from the sandbox.

        Raises:
            SandboxRequestError: If a connection/HTTP status error occurs, or if a redirect is
                returned (status codes 301, 302, 303, 307, 308).

        Note on Redirect Handling:
            Automatic redirection (SSRF risk mitigation) is explicitly disabled in the
            HTTP client. If a redirect status code recognized by httpx (301, 302,
            303, 307, 308) is returned, a SandboxRequestError wrapping HTTPStatusError is
            raised. Non-redirect 3xx status codes, such as 300 (Multiple Choices), 304
            (Not Modified), 305 (Use Proxy), and 306 (Switch Proxy), do not trigger
            automatic client redirection or raise redirect errors; they are returned
            directly to the caller because httpx does not consider them redirects
            and raise_for_status only raises for status codes 400 and above.
        """
        async with self._lifecycle_lock:
            self._ensure_open()
            base_url = await self._resolve_base_url()
            transport_token = self._incluster_transport_token
        url = f"{base_url.rstrip('/')}/{endpoint.lstrip('/')}"
        http_client, backend = self._ensure_http()
        # preserve existing httpx types while httpx2 is in preview
        client = cast("httpx.AsyncClient", http_client)

        allowed_statuses = kwargs.pop("allowed_statuses", None)
        disable_retries = kwargs.pop("_disable_retries", False)
        # Precedence: config < caller < sandboxd auth / SDK routing headers.
        headers = merge_headers(
            self._extra_headers, kwargs.pop("headers", None), self._sandboxd_auth_headers
        )
        # For security and SSRF mitigation, the SDK explicitly mandates blocking all HTTP redirects
        # to the internal sandbox endpoints. Any user-provided redirect settings are overridden and
        # ignored. We pop 'follow_redirects' here to prevent a TypeError due to duplicate keyword
        # arguments when calling httpx.AsyncClient.request.
        kwargs.pop("follow_redirects", None)

        if self._inject_router_headers:
            if not isinstance(
                self.connection_config,
                (
                    SandboxDirectConnectionConfig,
                    SandboxGatewayConnectionConfig,
                    SandboxdRouterTunnelConnectionConfig,
                ),
            ):
                raise RuntimeError(
                    "router headers enabled for a non-router connection config"
                )
            router_headers = {
                "X-Sandbox-ID": self.id,
                "X-Sandbox-Namespace": self.namespace,
                "X-Sandbox-Port": str(
                    self.connection_config.rest_port
                    if isinstance(self.connection_config, SandboxdRouterTunnelConnectionConfig)
                    else self.connection_config.server_port
                ),
            }
            timeout_header = _router_timeout_header_value(
                kwargs.get("timeout"), backend.Timeout
            )
            if timeout_header is not None:
                router_headers["X-Sandbox-Timeout"] = timeout_header
            pod_ip = await self._routing_pod_ip(self._get_pod_ip)
            if pod_ip:
                router_headers["X-Sandbox-Pod-IP"] = pod_ip
            headers = merge_headers(headers, router_headers)

        stream_kwargs = {}
        if stream and "auth" in kwargs:
            stream_kwargs["auth"] = kwargs.pop("auth")

        last_response: httpx.Response | None = None
        max_retries = 0 if disable_retries else MAX_RETRIES
        for attempt in range(max_retries + 1):
            try:
                if stream:
                    request = client.build_request(
                        method, url, headers=headers, **kwargs
                    )
                    response = await client.send(
                        request,
                        follow_redirects=False,
                        stream=True,
                        **stream_kwargs,
                    )
                else:
                    response = await client.request(
                        method, url, headers=headers, follow_redirects=False, **kwargs
                    )
                if (
                    method.upper() in RETRYABLE_METHODS
                    and response.status_code in RETRYABLE_STATUS_CODES
                    and attempt < max_retries
                ):
                    if stream:
                        await response.aclose()
                    delay = BACKOFF_FACTOR * (2 ** attempt)
                    logger.warning(
                        f"Retryable status {response.status_code} from {url}, "
                        f"attempt {attempt + 1}/{MAX_RETRIES + 1}, retrying in {delay:.1f}s"
                    )
                    last_response = response
                    await asyncio.sleep(delay)
                    continue
                if response.is_redirect:
                    raise backend.HTTPStatusError(
                        f"Redirection is not allowed (status code {response.status_code}).",
                        request=response.request,
                        response=response,
                    )
                if allowed_statuses and response.status_code in allowed_statuses:
                    if stream and self.is_sandboxd():
                        response.extensions["sandboxd_transport_token"] = transport_token
                    return response
                response.raise_for_status()
                if stream and self.is_sandboxd():
                    response.extensions["sandboxd_transport_token"] = transport_token
                return response
            except backend.HTTPStatusError as e:
                if stream:
                    try:
                        await _capture_streamed_error_body(e.response)
                    finally:
                        await e.response.aclose()
                # 5xx: often a stale Pod IP after a pod swap, clear the cached
                # routing state so the next request re-resolves.
                if e.response.status_code >= 500:
                    if isinstance(self.connection_config, SandboxGatewayConnectionConfig):
                        self._base_url = None
                    self._pod_ip_resolved = False
                    self._cached_pod_ip_url = None
                    self._pod_ip = None
                raise SandboxRequestError(
                    f"Failed to communicate with the sandbox at {url}.",
                    status_code=e.response.status_code,
                    response=e.response,
                ) from e
            except backend.HTTPError as e:
                if attempt < max_retries and (
                    isinstance(e, (backend.ConnectError, backend.ConnectTimeout))
                    or method.upper() in RETRYABLE_METHODS
                ):
                    delay = BACKOFF_FACTOR * (2 ** attempt)
                    logger.warning(
                        f"Transport error from {url}: {e}, "
                        f"attempt {attempt + 1}/{MAX_RETRIES + 1}, retrying in {delay:.1f}s"
                    )
                    await asyncio.sleep(delay)
                    continue
                logger.error(f"Request to sandbox failed: {e}")
                if isinstance(self._sandboxd_strategy, AsyncSandboxdInClusterStrategy):
                    await self.invalidate_sandboxd_transport(
                        None, transport_token=transport_token
                    )
                # Clear cached URLs that may have gone stale.
                if isinstance(self.connection_config, SandboxGatewayConnectionConfig):
                    self._base_url = None
                self._pod_ip_resolved = False
                self._cached_pod_ip_url = None
                self._pod_ip = None
                raise SandboxRequestError(
                    f"Failed to communicate with the sandbox at {url}.",
                    status_code=None,
                    response=None,
                ) from e

        logger.error(f"All {max_retries + 1} attempts failed for {url}")
        raise SandboxRequestError(
            f"Failed to communicate with the sandbox at {url} after {max_retries + 1} attempts.",
            status_code=last_response.status_code if last_response else None,
            response=last_response,
        )

    async def connect(self) -> str:
        """Establish the configured transport and return its HTTP base URL."""
        async with self._lifecycle_lock:
            self._ensure_open()
            return await self._resolve_base_url()

    def _ensure_open(self) -> None:
        """Raise when an operation is attempted after connection teardown."""
        if self._closed:
            raise RuntimeError("sandbox connector is closed")

    def _close_for_atexit(self) -> None:
        """Release loop-independent local resources during interpreter shutdown.

        The regular async close path cannot be used from an ``atexit`` handler:
        its objects may have been created by an event loop that is already
        closed. Only the sandboxd subprocess has a synchronous termination
        operation, so leave async HTTP and gRPC objects to interpreter teardown.
        """
        self._closed = True
        try:
            if self._sandboxd_strategy is not None:
                self._sandboxd_strategy._close_for_atexit()
        finally:
            self.grpc_target = None
            self._grpc_channel = None
            self._grpc_channel_target = None
            self._grpc_channel_pod_ip = None
            self._base_url = None
            self._pod_ip_resolved = False
            self._cached_pod_ip_url = None
            self._pod_ip = None

    def is_sandboxd(self) -> bool:
        """Return whether this connector targets the sandboxd runtime."""
        return self._sandboxd_strategy is not None

    def should_inject_router_headers(self) -> bool:
        """Return whether requests pass through the sandbox router."""
        return self._inject_router_headers

    async def grpc_channel(self) -> Any:
        """Return the reusable ``grpc.aio`` channel for sandboxd commands.

        Dependency validation happens before endpoint setup so a missing
        optional extra never leaves a ``kubectl`` process behind.
        """
        self._ensure_open()
        strategy = self._sandboxd_strategy
        if strategy is None:
            raise RuntimeError("grpc_channel() is only available for the sandboxd runtime")
        try:
            import grpc
        except ImportError as e:
            raise ImportError(
                "the sandboxd runtime requires gRPC support; install the "
                "'grpc' extra: pip install k8s-agent-sandbox[grpc]"
            ) from e

        async with self._lifecycle_lock:
            self._ensure_open()
            async with self._grpc_lock:
                if not self.grpc_target:
                    _, self.grpc_target = await strategy.connect()
                pod_ip = (
                    await self._routing_pod_ip(self._get_pod_ip)
                    if isinstance(self.connection_config, SandboxdRouterTunnelConnectionConfig)
                    else None
                )
                if (
                    self._grpc_channel is not None
                    and self._grpc_channel_target == self.grpc_target
                    and self._grpc_channel_pod_ip == pod_ip
                ):
                    return self._grpc_channel
                if self._grpc_channel is not None:
                    result = self._grpc_channel.close()
                    if inspect.isawaitable(result):
                        await result
                    self._grpc_channel = None
                    self._grpc_channel_target = None
                    self._grpc_channel_pod_ip = None
                metadata = dict(self._sandboxd_auth_headers)
                if isinstance(self.connection_config, SandboxdRouterTunnelConnectionConfig):
                    metadata.update({
                        "x-sandbox-id": self.id,
                        "x-sandbox-namespace": self.namespace,
                        "x-sandbox-port": str(self.connection_config.grpc_port),
                    })
                    if pod_ip:
                        metadata["x-sandbox-pod-ip"] = pod_ip
                if not metadata:
                    channel = grpc.aio.insecure_channel(self.grpc_target)
                else:
                    from ._grpc_auth import async_metadata_interceptors

                    channel = grpc.aio.insecure_channel(
                        self.grpc_target, interceptors=async_metadata_interceptors(metadata)
                    )
                self._grpc_channel = channel
                self._grpc_channel_target = self.grpc_target
                self._grpc_channel_pod_ip = pod_ip
                return self._grpc_channel

    async def invalidate_sandboxd_transport(
        self, channel: Any | None, *, transport_token: object | None = None
    ) -> None:
        """Refresh a failed sandboxd endpoint without replaying its operation.

        Router connections drop their cached Pod IP. Direct connections also
        discard their transport.

        A gRPC failure supplies its channel; an HTTP failure supplies the
        request's token. A late failure must not close a replacement.
        """
        strategy = self._sandboxd_strategy
        if not isinstance(strategy, AsyncSandboxdInClusterStrategy) and not isinstance(
            self.connection_config, SandboxdRouterTunnelConnectionConfig
        ):
            return
        async with self._lifecycle_lock:
            if channel is not None and channel is not self._grpc_channel:
                return
            if (
                transport_token is not None
                and transport_token is not self._incluster_transport_token
            ):
                return
            if not isinstance(strategy, AsyncSandboxdInClusterStrategy):
                self._pod_ip_resolved = False
                self._pod_ip = None
                return
            async with self._grpc_lock:
                try:
                    if self._grpc_channel is not None:
                        result = self._grpc_channel.close()
                        if inspect.isawaitable(result):
                            await result
                except Exception:
                    logger.debug("Unable to close failed sandboxd channel", exc_info=True)
                finally:
                    self._incluster_transport_token = object()
                    self._incluster_target = None
                    self._grpc_channel = None
                    self._grpc_channel_target = None
                    self._grpc_channel_pod_ip = None
                    self.grpc_target = None
                    strategy.invalidate_service_fqdn()

    def _release_sandbox_callbacks(self) -> None:
        # The callbacks are bound methods of the handle. Keeping them once the handle
        # is closed for good makes the handle and its connector a reference cycle, which
        # holds the connector's sessions until the cyclic garbage collector happens to run.
        self._get_pod_ip = None
        self._get_service_fqdn = None
        strategy = self._sandboxd_strategy
        if isinstance(strategy, AsyncSandboxdPodTunnelStrategy):
            strategy._get_pod_name = None
        elif isinstance(strategy, AsyncSandboxdInClusterStrategy):
            strategy._get_pod_ip = None
            strategy._get_service_fqdn = None

    async def close(self) -> None:
        """Close HTTP, gRPC, and port-forward resources owned by the connector."""
        async with self._lifecycle_lock:
            if self._close_complete:
                return
            self._closed = True
            errors: list[BaseException] = []
            try:
                if self._http is not None:
                    client, _ = self._http
                    await client.aclose()
            except BaseException as exc:
                errors.append(exc)
            finally:
                async with self._grpc_lock:
                    if self._grpc_channel is not None:
                        try:
                            result = self._grpc_channel.close()
                            if inspect.isawaitable(result):
                                await result
                        except BaseException as exc:
                            errors.append(exc)
                        else:
                            self._grpc_channel = None
                            self._grpc_channel_target = None
                            self._grpc_channel_pod_ip = None
                if self._sandboxd_strategy is not None:
                    try:
                        await self._sandboxd_strategy.close()
                    except BaseException as exc:
                        errors.append(exc)
                    else:
                        self.grpc_target = None
                try:
                    if isinstance(
                        self.connection_config, SandboxGatewayConnectionConfig
                    ):
                        self._base_url = None
                    self._pod_ip_resolved = False
                    self._cached_pod_ip_url = None
                    self._pod_ip = None
                except BaseException as exc:
                    errors.append(exc)
                self._release_sandbox_callbacks()
            if errors:
                # Cancellation must remain observable even when an earlier
                # cleanup operation raised a regular exception.
                for error in errors:
                    if isinstance(error, asyncio.CancelledError):
                        raise error
                raise errors[0]
            self._close_complete = True


class AsyncSandboxdPodTunnelStrategy:
    """Own a Pod or router tunnel used by sandboxd's REST and gRPC clients.

    A single ``kubectl`` process forwards the required ports. Establishment and
    teardown are serialized because file and command operations can race on
    first use.
    """

    def __init__(
        self,
        sandbox_id: str,
        namespace: str,
        config: SandboxdPodTunnelConnectionConfig | SandboxdRouterTunnelConnectionConfig,
        get_pod_name: Callable[[], Awaitable[str | None]] | None = None,
        api_client: Any | None = None,
    ) -> None:
        self.sandbox_id = sandbox_id
        self.namespace = namespace
        self.config = config
        self._get_pod_name = get_pod_name
        # Injected client whose cluster kubectl must target instead of the ambient one.
        self._api_client = api_client
        self.port_forward_process: asyncio.subprocess.Process | None = None
        self.base_url: str | None = None
        self.grpc_target: str | None = None
        # Only one task may publish or tear down the shared subprocess state.
        self._lifecycle_lock = asyncio.Lock()
        self._closed = False

    @staticmethod
    def _get_free_port() -> int:
        """Return an unused loopback port for ``kubectl`` to bind."""
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
            sock.bind(("127.0.0.1", 0))
            return int(sock.getsockname()[1])

    @staticmethod
    async def _is_port_open(port: int) -> bool:
        """Check whether a forwarded local port accepts connections."""
        try:
            _reader, writer = await asyncio.wait_for(
                asyncio.open_connection("127.0.0.1", port), timeout=0.1
            )
            writer.close()
            await writer.wait_closed()
            return True
        except (asyncio.TimeoutError, ConnectionRefusedError, OSError):
            return False

    async def connect(self) -> tuple[str, str]:
        """Establish or reuse the tunnel and return REST and gRPC endpoints."""
        async with self._lifecycle_lock:
            if self._closed:
                raise SandboxPortForwardError("sandboxd port-forward strategy is closed")
            return await self._connect_locked()

    async def _connect_locked(self) -> tuple[str, str]:
        """Establish the tunnel while the caller holds ``_lifecycle_lock``."""
        if (
            self.base_url
            and self.grpc_target
            and self.port_forward_process
            and self.port_forward_process.returncode is None
        ):
            return self.base_url, self.grpc_target

        if self.port_forward_process:
            await self._close_locked()

        if isinstance(self.config, SandboxdRouterTunnelConnectionConfig):
            target = "svc/sandbox-router-svc"
            namespace = self.config.router_namespace
            # Same mode labels as the sync client.
            mode = "port_forward"
        else:
            mode = "sandboxd_pod_tunnel"
            pod_name = (
                await self._get_pod_name() if self._get_pod_name is not None else None
            )
            if not pod_name:
                raise SandboxPortForwardError(
                    "sandbox pod name not resolved yet; cannot port-forward to sandboxd"
                )
            target = f"pod/{pod_name}"
            namespace = self.namespace

        async with async_kubectl_kubeconfig_args(self._api_client) as kube_args:
            with record_discovery_latency(mode):
                return await self._start_tunnel_locked(target, namespace, kube_args)

    async def _start_tunnel_locked(
        self, target: str, namespace: str, kube_args: list[str]
    ) -> tuple[str, str]:
        """Start ``kubectl`` while the caller holds ``_lifecycle_lock``."""
        rest_local = self._get_free_port()
        if isinstance(self.config, SandboxdRouterTunnelConnectionConfig):
            grpc_local = rest_local
            mappings = [f"{rest_local}:8080"]
        else:
            grpc_local = self._get_free_port()
            mappings = [
                f"{rest_local}:{self.config.rest_port}",
                f"{grpc_local}:{self.config.grpc_port}",
            ]
        try:
            try:
                self.port_forward_process = await asyncio.create_subprocess_exec(
                    "kubectl",
                    "port-forward",
                    target,
                    *mappings,
                    "-n",
                    namespace,
                    *kube_args,
                    # kubectl logs each forwarded connection. Discard the
                    # long-lived subprocess output because this SDK has no log
                    # consumer for the forwarding process.
                    stdout=asyncio.subprocess.DEVNULL,
                    stderr=asyncio.subprocess.DEVNULL,
                )
            except OSError as e:
                raise SandboxPortForwardError(
                    "failed to start sandboxd port-forward for "
                    f"{namespace}/{target}: {e}"
                ) from e

            deadline = (
                asyncio.get_running_loop().time()
                + self.config.port_forward_ready_timeout
            )
            while asyncio.get_running_loop().time() < deadline:
                if self.port_forward_process.returncode is not None:
                    await self._close_locked()
                    raise SandboxPortForwardError(
                        "sandboxd port-forward exited before it was ready for "
                        f"{namespace}/{target}"
                    )
                if await self._is_port_open(rest_local) and await self._is_port_open(
                    grpc_local
                ):
                    self.base_url = f"http://127.0.0.1:{rest_local}"
                    self.grpc_target = f"127.0.0.1:{grpc_local}"
                    return self.base_url, self.grpc_target
                await asyncio.sleep(0.05)

            await self._close_locked()
            raise SandboxPortForwardError(
                "timed out waiting for sandboxd port-forward for "
                f"{namespace}/{target}"
            )
        except asyncio.CancelledError:
            await self._close_locked()
            raise

    async def close(self) -> None:
        """Stop the port-forward and clear its published endpoints."""
        async with self._lifecycle_lock:
            if self._closed and self.port_forward_process is None:
                return
            await self._close_locked()
            self._closed = True

    def _close_for_atexit(self) -> None:
        """Terminate the port-forward without awaiting loop-bound state."""
        self._closed = True
        process = self.port_forward_process
        self.port_forward_process = None
        self.base_url = None
        self.grpc_target = None
        if process is None:
            return

        # ``asyncio.subprocess.Process.wait()`` is tied to the loop that
        # created the process.  ``terminate``/``kill`` dispatch directly to
        # the child process and are safe for this last-resort shutdown path.
        try:
            if process.returncode is None:
                process.terminate()
        except (OSError, ProcessLookupError):
            pass
        try:
            if process.returncode is None:
                process.kill()
        except (OSError, ProcessLookupError):
            pass

    async def _close_locked(self) -> None:
        """Tear down subprocess state while holding ``_lifecycle_lock``."""
        process = self.port_forward_process
        if process is None:
            self.base_url = None
            self.grpc_target = None
            return
        if process.returncode is None:
            process.terminate()
            try:
                await asyncio.wait_for(process.wait(), timeout=2)
            except asyncio.TimeoutError:
                process.kill()
                await process.wait()
        self.port_forward_process = None
        self.base_url = None
        self.grpc_target = None


class AsyncSandboxdInClusterStrategy:
    """Resolve one in-cluster host for sandboxd's REST and gRPC listeners."""

    def __init__(
        self,
        config: SandboxdInClusterConnectionConfig,
        get_pod_ip: Callable[[], Awaitable[str | None]] | None,
        get_service_fqdn: Callable[[], Awaitable[str | None]] | None,
    ) -> None:
        self.config = config
        self._get_pod_ip = get_pod_ip
        self._get_service_fqdn = get_service_fqdn
        self._service_fqdn: str | None = None
        self.grpc_target: str | None = None

    async def connect(self) -> tuple[str, str]:
        """Resolve REST and gRPC endpoints from the selected Sandbox status field."""
        self.grpc_target = None
        if self.config.mode == "in-cluster-service":
            fqdn = self._service_fqdn
            if fqdn is None:
                fqdn = (
                    await self._get_service_fqdn()
                    if self._get_service_fqdn is not None else None
                )
                if not fqdn:
                    raise SandboxNoServiceError(
                        "Sandbox has no Service FQDN; enable spec.service: true "
                        "on its template to use in-cluster-service connectivity"
                    )
                self._service_fqdn = fqdn
            host = fqdn
        else:
            pod_ip = await self._get_pod_ip() if self._get_pod_ip is not None else None
            if not pod_ip:
                raise SandboxNotReadyError(
                    "sandbox pod IP not resolved yet; cannot connect to sandboxd"
                )
            host = pod_ip

        formatted_host = f"[{host}]" if ":" in host else host
        target = f"{formatted_host}:{self.config.grpc_port}"
        self.grpc_target = target
        return f"http://{formatted_host}:{self.config.rest_port}", target

    def invalidate_service_fqdn(self) -> None:
        """Refresh Service status after a DNS or transport failure."""
        self._service_fqdn = None
        self.grpc_target = None

    async def close(self) -> None:
        self.invalidate_service_fqdn()

    def _close_for_atexit(self) -> None:
        self.invalidate_service_fqdn()
