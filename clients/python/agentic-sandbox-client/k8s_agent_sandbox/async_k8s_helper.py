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
import functools
import logging
import math
import time
from datetime import UTC, datetime
from collections.abc import AsyncGenerator, AsyncIterator, Awaitable, Callable
from typing import Any, cast

import aiohttp
from kubernetes_asyncio import client, config, watch
from kubernetes_asyncio.client.rest import RESTResponse
from . import batch_utils
from .constants import (
    CLAIM_API_GROUP,
    CLAIM_API_VERSION,
    CLAIM_LIST_PAGE_SIZE,
    CLAIM_PLURAL_NAME,
    TEMPLATE_PLURAL_NAME,
    WARMPOOL_PLURAL_NAME,
    CLIENT_REQUEST_TIME_ANNOTATION,
    GATEWAY_API_GROUP,
    GATEWAY_API_VERSION,
    GATEWAY_PLURAL,
    SANDBOX_API_GROUP,
    SANDBOX_API_VERSION,
    SANDBOX_PLURAL_NAME,
    CREATED_BY_LABEL,
    TERMINAL_CLAIM_READY_REASONS,
)
from .models import AdditionalPodMetadata
from .exceptions import SandboxClaimFailedError, SandboxMetadataError, SandboxNotFoundError, SandboxTemplateNotFoundError, SandboxWarmPoolNotFoundError
from .utils import (
    construct_sandbox_claim_env_spec,
    current_not_ready,
    is_valid_gateway_hostname,
    is_valid_ip,
    select_pod_ip,
    validate_pool_size,
)

logger = logging.getLogger(__name__)


async def _raise_for_status(response: aiohttp.ClientResponse) -> None:
    """Raises ``ApiException`` for a non-2xx response requested with ``_preload_content=False``,
    which kubernetes_asyncio returns unread without checking its status. The exception keeps the
    response's headers, such as Retry-After.
    """
    if 200 <= response.status <= 299:
        return
    try:
        raw = await response.read()
    except BaseException:
        # A body read cut short leaves the connection mid-response, so it can't go back to the pool.
        response.close()
        raise
    finally:
        response.release()
    # kubernetes_asyncio 36's stub types http_resp as an aiohttp response and ApiException.body as
    # bytes | None, though its own REST client passes a RESTResponse(resp, bytes) and
    # ApiClient.__call_api decodes body to str. Invalid UTF-8 bytes are replaced so a binary proxy
    # error page still raises ApiException instead of UnicodeDecodeError.
    err = client.ApiException(http_resp=cast(Any, RESTResponse(response, raw)))
    err.body = cast(Any, raw.decode("utf-8", errors="replace"))
    raise err


async def _drain_aiohttp_response(response: aiohttp.ClientResponse) -> None:
    """Validates HTTP status, drains, and releases a ``_preload_content=False`` aiohttp response."""
    await _raise_for_status(response)
    try:
        async for _ in response.content.iter_any():
            pass
    except BaseException:
        response.close()
        raise
    finally:
        # Release the response so an interruption mid-drain cannot leave its pooled connection
        # checked out; aiohttp closes incomplete transports on release.
        response.release()


async def _claim_list_pages(
    list_page: Callable[..., Awaitable[Any]],
    namespace: str,
    label_selector: str,
    _request_timeout: float | None,
    *,
    deadline: float | None = None,
) -> AsyncIterator[tuple[dict[str, Any], bool]]:
    """Yields ``(page, first)`` pairs for one paginated ``SandboxClaim`` list.

    An unpaginated ``SandboxClaim`` list fetches every claim of a batch in one HTTP response,
    holding the full raw JSON body and decoded text alongside the parsed dicts in driver memory
    during ``claim_batch``, ``get_batch``, ``410`` watch re-lists, and release counts.
    ``_claim_list_pages`` fetches the list in ``CLAIM_LIST_PAGE_SIZE`` chunks so driver memory
    holds only one page's response buffer at a time while keeping a single consistent snapshot
    at the first page's ``resourceVersion``.

    Yielding ``(page, first)`` tells the caller when the list starts (or restarts after a ``410``
    continue-token expiry) so the caller discards anything it gathered from earlier pages.
    """
    continue_token: str | None = None
    restarted = False
    while True:
        page_timeout = _request_timeout
        if deadline is not None:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError("SandboxClaim list exceeded its deadline")
            page_timeout = remaining if page_timeout is None else min(float(page_timeout), remaining)
        try:
            page = cast(dict[str, Any], await list_page(
                group=CLAIM_API_GROUP,
                version=CLAIM_API_VERSION,
                namespace=namespace,
                plural=CLAIM_PLURAL_NAME,
                label_selector=label_selector,
                limit=CLAIM_LIST_PAGE_SIZE,
                _continue=continue_token,
                _request_timeout=page_timeout,
            ))
        except client.ApiException as e:
            # A continue token expires after a few minutes, and a 410 isn't transient. Restarting the
            # list once without the token keeps its pages one consistent snapshot, which a watch
            # started at the list's resourceVersion relies on.
            if e.status != 410 or continue_token is None or restarted:
                raise
            restarted = True
            continue_token = None
            continue
        yield page, continue_token is None
        # A page may be empty while more follow, so only the continue token ends the list.
        continue_token = (page.get("metadata") or {}).get("continue") or None
        # Drop the generator frame's reference before fetching the next page so driver memory
        # never holds two pages at once.
        del page
        if continue_token is None:
            return


class AsyncK8sHelper:
    """Async helper class for Kubernetes API interactions using kubernetes_asyncio."""

    def __init__(self, api_client: client.ApiClient | None = None, pool_size: int | None = None) -> None:
        """When ``api_client`` is provided it is used directly; otherwise the underlying Kubernetes client
        config is loaded on first use. ``pool_size`` sets the loaded client's connection pool size and
        can't be combined with ``api_client``."""
        validate_pool_size(pool_size, api_client)
        self._initialized = False
        self._init_lock = asyncio.Lock()
        self._pool_size = pool_size
        self._api_client: client.ApiClient | None = api_client
        # An injected client is caller-owned; only close clients we create.
        self._owns_api_client = api_client is None
        self._bulk_ext_list_forbidden: set[tuple[str, str]] = set()

    @property
    def injected_api_client(self) -> client.ApiClient | None:
        """The caller-provided client, or None when the ambient config is used.

        Kept so kubectl subprocesses can target the same cluster.
        """
        return None if self._owns_api_client else self._api_client

    async def _ensure_initialized(self) -> None:
        if self._initialized:
            return
        async with self._init_lock:
            if self._initialized:
                return
            if self._api_client is None:
                try:
                    config.load_incluster_config()
                except config.ConfigException:
                    await config.load_kube_config()
                if self._pool_size is None:
                    self._api_client = client.ApiClient()
                else:
                    configuration = client.Configuration.get_default_copy()
                    configuration.connection_pool_maxsize = self._pool_size
                    self._api_client = client.ApiClient(configuration=configuration)
                self._owns_api_client = True
            self.custom_objects_api = client.CustomObjectsApi(self._api_client)
            self.core_v1_api = client.CoreV1Api(self._api_client)
            self.coordination_v1_api = client.CoordinationV1Api(self._api_client)
            self._initialized = True

    async def api_pool_size(self) -> int | None:
        """Returns the size of the Kubernetes API connection pool that creates and the watch use, or
        ``None`` if it is unbounded."""
        await self._ensure_initialized()
        # aiohttp treats a limit of 0 or None as no limit.
        return cast(client.ApiClient, self._api_client).configuration.connection_pool_maxsize or None

    async def create_sandbox_claim(
        self,
        name: str,
        warmpool: str,
        namespace: str,
        annotations: dict[str, str] | None = None,
        labels: dict[str, str] | None = None,
        lifecycle: dict[str, Any] | None = None,
        volume_claim_templates: list[dict[str, Any]] | None = None,
        pod_metadata: AdditionalPodMetadata | dict[str, Any] | None = None,
        env: dict[str, str] | None = None,
        owner_references: list[dict[str, str]] | None = None,
        *,
        log_level: int = logging.INFO,
        _request_timeout: float | None = None,
        batch: bool = False,
    ) -> dict[str, Any]:
        """Creates a SandboxClaim custom resource.

        Args:
            pod_metadata: Optional ``AdditionalPodMetadata`` (or an equivalent
                ``dict``, validated via ``model_validate``) serialized as
                ``spec.additionalPodMetadata`` so the labels and annotations
                propagate onto the running Sandbox Pod (as opposed to
                ``labels``, which only land on the SandboxClaim object).
            owner_references: Optional ``metadata.ownerReferences`` for the claim, so the
                garbage collector deletes it once its owner is gone.
            log_level: Log level for the logger during this function call.
            _request_timeout: Optional total timeout in seconds, forwarded to kubernetes_asyncio.
            batch: Accepted for parity with ``K8sHelper.create_sandbox_claim``;
                ``aiohttp`` does not retry requests. When ``True`` on the stock
                client, drains the response body without JSON decoding and
                returns the submitted ``manifest`` dict (without server-assigned
                metadata such as ``uid`` or ``resourceVersion``).
        """
        await self._ensure_initialized()

        updated_annotations = dict(annotations) if annotations else {}
        if CLIENT_REQUEST_TIME_ANNOTATION not in updated_annotations:
            updated_annotations[CLIENT_REQUEST_TIME_ANNOTATION] = datetime.now(UTC).isoformat()

        metadata: dict[str, Any] = {
            "name": name,
            "annotations": updated_annotations,
            "labels": {
                **(labels or {}),
                CREATED_BY_LABEL: "python-client",
            }
        }
        if owner_references:
            metadata["ownerReferences"] = owner_references

        spec: dict[str, Any] = {
            "warmPoolRef": {
                "name": warmpool,
            }
        }
        if lifecycle:
            spec["lifecycle"] = lifecycle
        if volume_claim_templates:
            spec["volumeClaimTemplates"] = volume_claim_templates
        if pod_metadata:
            if isinstance(pod_metadata, dict):
                pod_metadata = AdditionalPodMetadata.model_validate(pod_metadata)
            spec["additionalPodMetadata"] = pod_metadata.model_dump(exclude_none=True)
        env_spec = construct_sandbox_claim_env_spec(env)
        if env_spec:
            spec["env"] = [
                env_var.model_dump(by_alias=True, exclude_none=True)
                for env_var in env_spec
            ]

        manifest = {
            "apiVersion": f"{CLAIM_API_GROUP}/{CLAIM_API_VERSION}",
            "kind": "SandboxClaim",
            "metadata": metadata,
            "spec": spec,
        }
        logger.log(
            log_level,
            f"Creating SandboxClaim '{name}' in namespace '{namespace}' using warm pool '{warmpool}'...",
        )
        api = self.custom_objects_api
        if (
            batch
            and type(api) is client.CustomObjectsApi
            and "create_namespaced_custom_object" not in api.__dict__
        ):
            raw_resp = await api.create_namespaced_custom_object(
                group=CLAIM_API_GROUP,
                version=CLAIM_API_VERSION,
                namespace=namespace,
                plural=CLAIM_PLURAL_NAME,
                body=manifest,
                _preload_content=False,
                _request_timeout=_request_timeout,
            )
            if isinstance(raw_resp, aiohttp.ClientResponse):
                await _drain_aiohttp_response(raw_resp)
                return manifest
            return cast(dict[str, Any], raw_resp)
        return cast(dict[str, Any], await api.create_namespaced_custom_object(
            group=CLAIM_API_GROUP,
            version=CLAIM_API_VERSION,
            namespace=namespace,
            plural=CLAIM_PLURAL_NAME,
            body=manifest,
            _request_timeout=_request_timeout,
        ))

    async def resolve_sandbox_name(
        self, claim_name: str, namespace: str, timeout: int, resource_version: str | None = None
    ) -> str:
        """Resolves the actual Sandbox name from the SandboxClaim status.
        With warm pool adoption, the sandbox name may differ from the claim
        name. This method watches the SandboxClaim until the sandbox name
        appears in the claim's status, then returns it.

        Args:
            resource_version: Optional resourceVersion to start the watch
                from (e.g. ``metadata.resourceVersion`` of the create
                response). Defaults to ``"0"`` — see ``_watch_claim``.
        """
        return await self._watch_claim(claim_name, namespace, timeout, require_ready=False,
                                       resource_version=resource_version)

    async def wait_for_claim_ready(
        self, claim_name: str, namespace: str, timeout: int, resource_version: str | None = None,
        *, expected_uid: str | None = None, initial_claim: dict[str, Any] | None = None,
        require_current_generation: bool = False,
    ) -> str:
        """Watches the SandboxClaim until it is bound to a sandbox AND its
        Ready condition is True, then returns the sandbox name.

        This is the lowest-latency ready-wait: the claim controller writes
        ``status.sandbox.name``, ``status.sandbox.podIPs`` and the forwarded
        Ready condition in a single status update on warm-pool adoption, so a
        single watch on the claim observes readiness without a second watch
        on the Sandbox resource (the claim's Ready condition is a direct
        forward of the Sandbox's Ready condition).

        Args:
            resource_version: Optional resourceVersion to start the watch
                from (e.g. ``metadata.resourceVersion`` of the create
                response). Defaults to ``"0"`` — see ``_watch_claim``.
            expected_uid: If provided, reject events for a same-name replacement.
            initial_claim: Optional create/GET response to evaluate before
                waiting for future watch events.
            require_current_generation: If True, also require the Ready condition's
                observedGeneration to equal metadata.generation in each snapshot.
                Missing generation fields remain pending. Defaults to False.
        """
        return await self._watch_claim(claim_name, namespace, timeout, require_ready=True,
                                       resource_version=resource_version,
                                       expected_uid=expected_uid, initial_claim=initial_claim,
                                       require_current_generation=require_current_generation)

    async def _watch_claim(self, claim_name: str, namespace: str, timeout: int, require_ready: bool,
                           resource_version: str | None = None,
                           *, expected_uid: str | None = None, initial_claim: dict[str, Any] | None = None,
                           require_current_generation: bool = False) -> str:
        """Shared SandboxClaim watch loop.

        Returns the sandbox name once ``status.sandbox.name`` is populated;
        when ``require_ready`` is set, additionally waits until the claim's
        Ready condition is True.

        The watch always starts from an explicit resourceVersion — the
        claim's own (from the create response) when the caller has it, else
        ``"0"`` — so the apiserver serves it from the watch cache. A watch
        with UNSET resourceVersion forces a quorum etcd read to establish
        initial state on every wait, which at high claim rates is pure
        apiserver/etcd load on the latency path. If the supplied version has
        been compacted away (410 Gone), the watch transparently restarts from
        ``"0"`` (current state from the watch cache).
        """
        await self._ensure_initialized()

        wait_target = "claim readiness" if require_ready else "sandbox name"
        # Existing tests assert on the exact resolve-path message.
        deleted_msg = (f"SandboxClaim '{claim_name}' was deleted while waiting for claim readiness"
                       if require_ready else
                       f"SandboxClaim '{claim_name}' was deleted while resolving sandbox name")
        deadline = time.monotonic() + timeout
        rv = resource_version or "0"
        logger.info(f"Watching claim '{claim_name}' for {wait_target} (from resourceVersion={rv})...")
        while True:
            # timeoutSeconds is integral; preserve a positive fractional budget.
            remaining = math.ceil(deadline - time.monotonic())
            if remaining <= 0:
                raise TimeoutError(
                    f"Could not resolve {wait_target} from claim "
                    f"'{claim_name}' within {timeout} seconds."
                )
            w = watch.Watch()
            try:
                async def events() -> Any:
                    # An already-ready GET may never produce another watch event.
                    if initial_claim is not None:
                        yield {"type": "ADDED", "object": initial_claim}
                    async for event in w.stream(
                        func=self.custom_objects_api.list_namespaced_custom_object,
                        namespace=namespace,
                        group=CLAIM_API_GROUP,
                        version=CLAIM_API_VERSION,
                        plural=CLAIM_PLURAL_NAME,
                        field_selector=f"metadata.name={claim_name}",
                        resource_version=rv,
                        timeout_seconds=remaining,
                    ):
                        yield event

                async for event in events():
                    if event is None:
                        continue
                    if event["type"] == "DELETED":
                        raise SandboxMetadataError(
                            deleted_msg
                        )
                    if event["type"] in ["ADDED", "MODIFIED"]:
                        claim_object = event["object"]
                        metadata = claim_object.get("metadata") or {}
                        if expected_uid is not None and metadata.get("uid") != expected_uid:
                            raise SandboxNotFoundError(
                                f"SandboxClaim '{claim_name}' was replaced while waiting for readiness."
                            )
                        if expected_uid is not None and metadata.get("deletionTimestamp"):
                            raise SandboxNotFoundError(f"SandboxClaim '{claim_name}' is terminating.")
                        # Track the last-seen resourceVersion so a stream
                        # restart resumes instead of replaying history.
                        seen_rv = (claim_object.get("metadata") or {}).get("resourceVersion")
                        if seen_rv:
                            rv = seen_rv
                        status = claim_object.get("status") or {}

                        not_ready = current_not_ready(claim_object)
                        if not_ready is not None:
                            reason = not_ready.get("reason")
                            if reason == "TemplateNotFound":
                                raise SandboxTemplateNotFoundError(
                                    f"SandboxTemplate requested does not exist: {not_ready.get('message', 'Template not found')}"
                                )
                            if reason == "WarmPoolNotFound":
                                raise SandboxWarmPoolNotFoundError(
                                    f"SandboxWarmPool requested does not exist: {not_ready.get('message', 'WarmPool not found')}"
                                )
                            if reason in TERMINAL_CLAIM_READY_REASONS:
                                # The controller reported a failure it will not
                                # retry; waiting out the timeout cannot succeed.
                                raise SandboxClaimFailedError(
                                    f"SandboxClaim '{claim_name}' failed with terminal reason "
                                    f"{reason}: {not_ready.get('message', '')}"
                                )

                        ready = False
                        for cond in status.get("conditions", []):
                            if (cond.get("type") == "Ready" and cond.get("status") == "True"
                                    and (not require_current_generation
                                         or (metadata.get("generation") is not None
                                             and cond.get("observedGeneration") == metadata["generation"]))):
                                ready = True

                        sandbox_status = status.get("sandbox", {})
                        # Support both 'name' (standard) and 'Name' (legacy, before CRD rename in #440)
                        name = sandbox_status.get("name", "") or sandbox_status.get("Name", "")
                        if name and (ready or not require_ready):
                            logger.info(
                                f"Resolved sandbox name '{name}' from claim status"
                                + (" (claim Ready)" if ready else "")
                            )
                            return cast(str, name)
            except client.ApiException as e:
                if e.status == 410:
                    # The requested resourceVersion was compacted away:
                    # restart from the watch cache's current state.
                    logger.info(
                        f"Watch on claim '{claim_name}' expired (410 Gone at resourceVersion={rv}); "
                        "restarting from current state"
                    )
                    rv = "0"
                    continue
                raise
            except aiohttp.ClientSSLError:
                raise
            except (
                aiohttp.ClientConnectionError,
                aiohttp.ClientPayloadError,
                ConnectionError,
            ) as e:
                logger.warning(
                    f"Watch on claim '{claim_name}' disconnected ({type(e).__name__}: {e}); "
                    "reconnecting..."
                )
                await asyncio.sleep(min(0.5, max(0.0, deadline - time.monotonic())))
                continue
            finally:
                initial_claim = None
                await w.close()

    async def wait_for_sandbox_ready(
        self, name: str, namespace: str, timeout: int
    ) -> str | None:
        """Waits for the Sandbox custom resource to have a 'Ready' status.

        Returns the selected pod IP from the sandbox status when ready, or None if
        no valid IP can be selected.
        """
        await self._ensure_initialized()

        deadline = time.monotonic() + timeout
        logger.info(f"Watching for Sandbox {name} to become ready...")
        while True:
            remaining = math.ceil(deadline - time.monotonic())
            if remaining <= 0:
                raise TimeoutError(
                    f"Sandbox {name} did not become ready within {timeout} seconds."
                )
            w = watch.Watch()
            try:
                async for event in w.stream(
                    func=self.custom_objects_api.list_namespaced_custom_object,
                    namespace=namespace,
                    group=SANDBOX_API_GROUP,
                    version=SANDBOX_API_VERSION,
                    plural=SANDBOX_PLURAL_NAME,
                    field_selector=f"metadata.name={name}",
                    timeout_seconds=remaining,
                ):
                    if event is None:
                        continue
                    if event["type"] in ["ADDED", "MODIFIED"]:
                        sandbox_object = event["object"]
                        status = sandbox_object.get("status") or {}
                        conditions = status.get("conditions", [])
                        for cond in conditions:
                            if (
                                cond.get("type") == "Ready"
                                and cond.get("status") == "True"
                            ):
                                logger.info(f"Sandbox {name} is ready.")
                                pod_ips = status.get("podIPs", [])
                                return select_pod_ip(pod_ips)
                    elif event["type"] == "DELETED":
                        logger.error(
                            f"Sandbox {name} was deleted before becoming ready."
                        )
                        raise SandboxNotFoundError(
                            f"Sandbox {name} was deleted before becoming ready."
                        )
            except aiohttp.ClientSSLError:
                raise
            except (
                aiohttp.ClientConnectionError,
                aiohttp.ClientPayloadError,
                ConnectionError,
            ) as e:
                logger.warning(
                    f"Watch for Sandbox '{name}' disconnected ({type(e).__name__}: {e}); "
                    "reconnecting..."
                )
                await asyncio.sleep(min(0.5, max(0.0, deadline - time.monotonic())))
                continue
            finally:
                await w.close()

    async def delete_sandbox_claim(
        self, name: str, namespace: str, *, expected_uid: str | None = None,
        log_level: int = logging.INFO, _request_timeout: float | None = None, batch: bool = False,
    ) -> None:
        """Deletes a SandboxClaim, optionally requiring a matching UID.

        Args:
            log_level: Log level for the logger during this function call.
            _request_timeout: Optional total timeout in seconds, forwarded to kubernetes_asyncio.
            batch: Accepted for parity with ``K8sHelper.delete_sandbox_claim``;
                ``aiohttp`` does not retry requests.
        """
        await self._ensure_initialized()

        delete_kwargs: dict[str, Any] = {}
        if expected_uid is not None:
            delete_kwargs["body"] = client.V1DeleteOptions(
                preconditions=client.V1Preconditions(uid=expected_uid)
            )
        api = self.custom_objects_api
        try:
            if (
                batch
                and type(api) is client.CustomObjectsApi
                and "delete_namespaced_custom_object" not in api.__dict__
            ):
                raw_resp = await api.delete_namespaced_custom_object(
                    group=CLAIM_API_GROUP,
                    version=CLAIM_API_VERSION,
                    namespace=namespace,
                    plural=CLAIM_PLURAL_NAME,
                    name=name,
                    _preload_content=False,
                    _request_timeout=_request_timeout,
                    **delete_kwargs,
                )
                if isinstance(raw_resp, aiohttp.ClientResponse):
                    await _drain_aiohttp_response(raw_resp)
            else:
                await api.delete_namespaced_custom_object(
                    group=CLAIM_API_GROUP,
                    version=CLAIM_API_VERSION,
                    namespace=namespace,
                    plural=CLAIM_PLURAL_NAME,
                    name=name,
                    _request_timeout=_request_timeout,
                    **delete_kwargs,
                )
            logger.log(log_level, f"Terminated SandboxClaim: {name}")
        except client.ApiException as e:
            if e.status != 404:
                logger.error(f"Error terminating SandboxClaim {name}: {e}")
                raise

    async def get_sandbox(self, name: str, namespace: str) -> dict[str, Any] | None:
        """Gets a Sandbox custom resource."""
        await self._ensure_initialized()

        try:
            return cast(dict[str, Any], await self.custom_objects_api.get_namespaced_custom_object(
                group=SANDBOX_API_GROUP,
                version=SANDBOX_API_VERSION,
                namespace=namespace,
                plural=SANDBOX_PLURAL_NAME,
                name=name,
            ))
        except client.ApiException as e:
            if e.status == 404:
                return None
            raise

    async def get_sandbox_claim(self, name: str, namespace: str) -> dict[str, Any] | None:
        """Gets a SandboxClaim custom resource (or ``None`` if it doesn't exist)."""
        await self._ensure_initialized()

        try:
            return cast(dict[str, Any], await self.custom_objects_api.get_namespaced_custom_object(
                group=CLAIM_API_GROUP,
                version=CLAIM_API_VERSION,
                namespace=namespace,
                plural=CLAIM_PLURAL_NAME,
                name=name,
            ))
        except client.ApiException as e:
            if e.status == 404:
                return None
            raise

    async def list_sandbox_claims(
        self, namespace: str, label_selector: str | None = None
    ) -> list[str]:
        """Lists all SandboxClaim custom resources in a namespace.

        Args:
            namespace: Kubernetes namespace to list claims in.
            label_selector: Optional Kubernetes label selector string
                (e.g. ``"app=myapp,env=prod"``). When set, only claims
                matching the selector are returned.
        """
        await self._ensure_initialized()

        try:
            kwargs: dict[str, Any] = dict(
                group=CLAIM_API_GROUP,
                version=CLAIM_API_VERSION,
                namespace=namespace,
                plural=CLAIM_PLURAL_NAME,
            )
            if label_selector is not None:
                kwargs["label_selector"] = label_selector
            response = await self.custom_objects_api.list_namespaced_custom_object(
                **kwargs
            )
            return [
                item.get("metadata", {}).get("name")
                for item in response.get("items", [])
                if item.get("metadata", {}).get("name")
            ]
        except client.ApiException as e:
            logger.error(f"Error listing sandbox claims in namespace {namespace}: {e}")
            raise

    async def wait_for_gateway_ip(
        self, gateway_name: str, namespace: str, timeout: int
    ) -> str:
        """Waits for the Gateway to be assigned an external IP."""
        await self._ensure_initialized()

        deadline = time.monotonic() + timeout
        logger.info(
            f"Waiting for Gateway '{gateway_name}' in namespace '{namespace}'..."
        )
        while True:
            remaining = math.ceil(deadline - time.monotonic())
            if remaining <= 0:
                raise TimeoutError(f"Gateway '{gateway_name}' did not get an IP.")
            w = watch.Watch()
            try:
                async for event in w.stream(
                    func=self.custom_objects_api.list_namespaced_custom_object,
                    namespace=namespace,
                    group=GATEWAY_API_GROUP,
                    version=GATEWAY_API_VERSION,
                    plural=GATEWAY_PLURAL,
                    field_selector=f"metadata.name={gateway_name}",
                    timeout_seconds=remaining,
                ):
                    if event is None:
                        continue
                    if event["type"] in ["ADDED", "MODIFIED"]:
                        gateway_object = event["object"]
                        status = gateway_object.get("status") or {}
                        addresses = status.get("addresses", [])
                        for address in addresses:
                            if not isinstance(address, dict):
                                continue
                            ip_address = address.get("value")
                            if not ip_address:
                                continue

                            if not is_valid_ip(
                                ip_address
                            ) and not is_valid_gateway_hostname(ip_address):
                                logger.warning(
                                    "Gateway address rejected because %r is neither a valid IP address nor a valid gateway hostname.",
                                    ip_address,
                                )
                                continue

                            logger.info(f"Gateway ready. IP: {ip_address}")
                            return cast(str, ip_address)
            finally:
                await w.close()

    async def list_sandbox_claim_objects(
        self,
        namespace: str,
        label_selector: str,
        _request_timeout: float | None = None,
        *,
        deadline: float | None = None,
    ) -> tuple[list[dict[str, Any]], str]:
        """Lists full SandboxClaim objects matching a label selector. Also returns the list's
        resourceVersion, so a subsequent watch does not miss any events.

        Args:
            _request_timeout: Optional total timeout in seconds for each page, forwarded to kubernetes_asyncio.
            deadline: Optional ``time.monotonic()`` deadline across the whole paginated list;
                caps each page's ``_request_timeout`` to the remaining budget and raises
                ``TimeoutError`` once the deadline passes.
        """
        await self._ensure_initialized()

        items: list[dict[str, Any]] = []
        resource_version = "0"
        async for page, first in _claim_list_pages(
            self.custom_objects_api.list_namespaced_custom_object,
            namespace,
            label_selector,
            _request_timeout,
            deadline=deadline,
        ):
            if first:
                items = []
                resource_version = (page.get("metadata") or {}).get("resourceVersion", "0")
            page_items = page.get("items", [])
            # Nothing in the SDK reads managedFields, so drop it only in memory from each parsed
            # dict to lower driver memory without modifying the live SandboxClaim in the cluster.
            for claim in page_items:
                (claim.get("metadata") or {}).pop("managedFields", None)
            items.extend(page_items)
        return items, resource_version

    async def count_live_sandbox_claims(
        self,
        namespace: str,
        label_selector: str,
        _request_timeout: float | None = None,
        *,
        deadline: float | None = None,
    ) -> int:
        """Counts matching ``SandboxClaim`` objects without ``metadata.deletionTimestamp``,
        holding one page of the list at a time.

        Between ``deletecollection`` rounds, ``release()`` and ``release_group()`` run a
        consistent read only to check whether any non-terminating claims still need deletion and
        whether the round made progress. Calling ``list_sandbox_claim_objects`` would materialize
        every surviving claim dict in driver memory just to count them (especially after a
        ``deletecollection`` timeout on a large batch), whereas ``count_live_sandbox_claims``
        folds one page at a time into an ``int`` and drops each page before advancing the
        generator.

        Args:
            _request_timeout: Optional total timeout in seconds for each page, forwarded to kubernetes_asyncio.
            deadline: Optional ``time.monotonic()`` deadline across the whole paginated list;
                caps each page's ``_request_timeout`` to the remaining budget and raises
                ``TimeoutError`` once the deadline passes.
        """
        await self._ensure_initialized()

        live = 0
        async for page, first in _claim_list_pages(
            self.custom_objects_api.list_namespaced_custom_object,
            namespace,
            label_selector,
            _request_timeout,
            deadline=deadline,
        ):
            if first:
                live = 0
            live += sum(1 for c in page.get("items", []) if not (c.get("metadata") or {}).get("deletionTimestamp"))
            # Drop this frame's reference before advancing the generator to fetch the next page.
            del page
        return live

    async def watch_sandbox_claims(
        self, namespace: str, label_selector: str, resource_version: str, timeout_seconds: int,
        _request_timeout: float | None = None
    ) -> AsyncGenerator[dict[str, Any], None]:
        """Uses a single watch starting at ``resource_version`` to yield raw watch events for multiple
        SandboxClaims matching a label selector.

        Args:
            _request_timeout: Optional total timeout in seconds, forwarded to kubernetes_asyncio.
        """
        await self._ensure_initialized()

        list_fn = self.custom_objects_api.list_namespaced_custom_object

        @functools.wraps(list_fn)
        async def _checked_list(*args: Any, **kwargs: Any) -> aiohttp.ClientResponse:
            # Watch.stream passes _preload_content=False, which skips the generated client's HTTP
            # status check. Validate non-2xx responses here so non-JSON errors raise ApiException
            # and 429 responses preserve their HTTP headers such as Retry-After.
            response = cast(aiohttp.ClientResponse, await list_fn(*args, **kwargs))
            await _raise_for_status(response)
            return response

        w = watch.Watch()
        if type(w) is watch.Watch:
            # CustomObjectsApi declares ``:return: object``, which causes Watch.unmarshal_event
            # to re-serialize ``json.dumps(js["raw_object"])`` and parse it again via
            # ``ApiClient.deserialize``. Returning "" skips that round-trip while preserving
            # resource_version tracking, BOOKMARK handling, and ERROR status exceptions.
            setattr(w, "get_return_type", lambda _func: "")
        try:
            async for event in w.stream(
                func=_checked_list,
                namespace=namespace,
                group=CLAIM_API_GROUP,
                version=CLAIM_API_VERSION,
                plural=CLAIM_PLURAL_NAME,
                label_selector=label_selector,
                resource_version=resource_version,
                timeout_seconds=timeout_seconds,
                allow_watch_bookmarks=True,
                _request_timeout=_request_timeout,
            ):
                # kubernetes_asyncio returns a line it can't decode as a str, which the sync client
                # drops like an empty line. Dropping it here too keeps both watches the same.
                if isinstance(event, dict):
                    yield event
        finally:
            await w.close()

    async def read_batch_lease(
        self, name: str, namespace: str, _request_timeout: float | None = None
    ) -> client.V1Lease | None:
        """Reads a batch Lease, or ``None`` if it doesn't exist.

        Args:
            _request_timeout: Optional total timeout in seconds, forwarded to kubernetes_asyncio.
        """
        await self._ensure_initialized()

        try:
            return await self.coordination_v1_api.read_namespaced_lease(
                name, namespace, _request_timeout=_request_timeout
            )
        except client.ApiException as e:
            if e.status == 404:
                return None
            raise

    async def replace_batch_lease(
        self, name: str, namespace: str, body: client.V1Lease, _request_timeout: float | None = None
    ) -> client.V1Lease:
        """Replaces a batch Lease, then returns the updated object.

        Args:
            _request_timeout: Optional total timeout in seconds, forwarded to kubernetes_asyncio.
        """
        await self._ensure_initialized()

        # Uses replace (PUT) over PATCH to have the apiserver reject stale resourceVersion updates
        # to handle races and ensure two clients cannot simultaneously hold the same batch lease.
        return await self.coordination_v1_api.replace_namespaced_lease(
            name, namespace, body, _request_timeout=_request_timeout
        )

    async def create_batch_lease(
        self, namespace: str, body: client.V1Lease, _request_timeout: float | None = None
    ) -> client.V1Lease:
        """Creates a batch Lease, then returns the created object. Raises a 409 ``ApiException`` if the Lease exists.

        Args:
            _request_timeout: Optional total timeout in seconds, forwarded to kubernetes_asyncio.
        """
        await self._ensure_initialized()

        return await self.coordination_v1_api.create_namespaced_lease(
            namespace, body, _request_timeout=_request_timeout
        )

    async def delete_batch_lease(
        self, name: str, namespace: str, _request_timeout: float | None = None,
        *, resource_version: str | None = None,
    ) -> None:
        """Deletes a batch Lease. A Lease that doesn't exist is treated as deleted.

        Args:
            _request_timeout: Optional total timeout in seconds, forwarded to kubernetes_asyncio.
            resource_version: If provided, delete the Lease only at this resourceVersion. A Lease
                someone has written since is left in place and also treated as deleted.

        Raises:
            ValueError: If ``resource_version`` is an empty string.
        """
        if resource_version is not None and not resource_version:
            raise ValueError("resource_version must not be empty")
        await self._ensure_initialized()

        delete_kwargs: dict[str, Any] = {}
        if resource_version is not None:
            delete_kwargs["body"] = client.V1DeleteOptions(
                preconditions=client.V1Preconditions(resource_version=resource_version)
            )
        try:
            await self.coordination_v1_api.delete_namespaced_lease(
                name, namespace, _request_timeout=_request_timeout, **delete_kwargs
            )
        except client.ApiException as e:
            if e.status != 404 and not (e.status == 409 and resource_version is not None):
                raise

    async def delete_sandbox_claims_by_label(
        self, namespace: str, label_selector: str, _request_timeout: float | None = None
    ) -> None:
        """Deletes every SandboxClaim matching a label selector with one deletecollection request.

        Args:
            _request_timeout: Optional total timeout in seconds, forwarded to kubernetes_asyncio.
        """
        await self._ensure_initialized()

        # Drain the response without decoding it because it lists every deleted claim and no caller
        # reads it. The sync client raises ApiException for a non-2xx response before returning it,
        # while the async client returns an unread response without checking its status, so only the
        # async helper checks the status.
        response = cast(aiohttp.ClientResponse, await self.custom_objects_api.delete_collection_namespaced_custom_object(
            group=CLAIM_API_GROUP,
            version=CLAIM_API_VERSION,
            namespace=namespace,
            plural=CLAIM_PLURAL_NAME,
            label_selector=label_selector,
            _preload_content=False,
            _request_timeout=_request_timeout,
        ))
        await _drain_aiohttp_response(response)

    async def list_sandbox_warmpools_ready(
        self,
        namespace: str,
        _request_timeout: float | None = None,
        *,
        deadline: float | None = None,
    ) -> dict[str, int]:
        """Lists SandboxWarmPool Ready replica counts across ``namespace`` in paginated chunks."""
        await self._ensure_initialized()

        ready_by_pool: dict[str, int] = {}
        continue_token: str | None = None
        restarted = False
        while True:
            page_timeout = _request_timeout
            if deadline is not None:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError("SandboxWarmPool list exceeded its deadline")
                page_timeout = remaining if page_timeout is None else min(float(page_timeout), remaining)
            try:
                list_kwargs: dict[str, Any] = {
                    "group": CLAIM_API_GROUP,
                    "version": CLAIM_API_VERSION,
                    "namespace": namespace,
                    "plural": WARMPOOL_PLURAL_NAME,
                    "limit": CLAIM_LIST_PAGE_SIZE,
                    "_request_timeout": page_timeout,
                }
                if continue_token is not None:
                    list_kwargs["_continue"] = continue_token
                page = cast(
                    dict[str, Any],
                    await self.custom_objects_api.list_namespaced_custom_object(**list_kwargs),
                )
            except client.ApiException as e:
                if e.status != 410 or continue_token is None or restarted:
                    raise
                restarted = True
                continue_token = None
                ready_by_pool.clear()
                continue
            for item in page.get("items", []):
                if not isinstance(item, dict):
                    continue
                meta = item.get("metadata")
                name = meta.get("name") if isinstance(meta, dict) else None
                if name:
                    ready_by_pool[name] = batch_utils.warmpool_ready_replicas(item)
            continue_token = (page.get("metadata") or {}).get("continue") or None
            del page
            if continue_token is None:
                return ready_by_pool

    async def list_sandbox_warmpool_summaries(
        self,
        namespace: str,
        _request_timeout: float | None = None,
        *,
        deadline: float | None = None,
    ) -> dict[str, tuple[int, str | None]]:
        """Lists ``(readyReplicas, sandboxTemplateRef.name)`` per SandboxWarmPool in ``namespace``."""
        await self._ensure_initialized()

        summaries: dict[str, tuple[int, str | None]] = {}
        continue_token: str | None = None
        restarted = False
        while True:
            page_timeout = _request_timeout
            if deadline is not None:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError("SandboxWarmPool list exceeded its deadline")
                page_timeout = remaining if page_timeout is None else min(float(page_timeout), remaining)
            try:
                list_kwargs: dict[str, Any] = {
                    "group": CLAIM_API_GROUP,
                    "version": CLAIM_API_VERSION,
                    "namespace": namespace,
                    "plural": WARMPOOL_PLURAL_NAME,
                    "limit": CLAIM_LIST_PAGE_SIZE,
                    "_request_timeout": page_timeout,
                }
                if continue_token is not None:
                    list_kwargs["_continue"] = continue_token
                page = cast(
                    dict[str, Any],
                    await self.custom_objects_api.list_namespaced_custom_object(**list_kwargs),
                )
            except client.ApiException as e:
                if e.status != 410 or continue_token is None or restarted:
                    raise
                restarted = True
                continue_token = None
                summaries.clear()
                continue
            for item in page.get("items", []):
                if not isinstance(item, dict):
                    continue
                meta = item.get("metadata")
                name = meta.get("name") if isinstance(meta, dict) else None
                if name:
                    summaries[name] = (
                        batch_utils.warmpool_ready_replicas(item),
                        batch_utils.warmpool_template_name(item),
                    )
            continue_token = (page.get("metadata") or {}).get("continue") or None
            del page
            if continue_token is None:
                return summaries

    async def list_sandbox_template_names(
        self,
        namespace: str,
        _request_timeout: float | None = None,
        *,
        deadline: float | None = None,
    ) -> set[str]:
        """Lists SandboxTemplate names across ``namespace`` in paginated chunks."""
        await self._ensure_initialized()

        names: set[str] = set()
        continue_token: str | None = None
        restarted = False
        while True:
            page_timeout = _request_timeout
            if deadline is not None:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError("SandboxTemplate list exceeded its deadline")
                page_timeout = remaining if page_timeout is None else min(float(page_timeout), remaining)
            try:
                list_kwargs: dict[str, Any] = {
                    "group": CLAIM_API_GROUP,
                    "version": CLAIM_API_VERSION,
                    "namespace": namespace,
                    "plural": TEMPLATE_PLURAL_NAME,
                    "limit": CLAIM_LIST_PAGE_SIZE,
                    "_request_timeout": page_timeout,
                }
                if continue_token is not None:
                    list_kwargs["_continue"] = continue_token
                page = cast(
                    dict[str, Any],
                    await self.custom_objects_api.list_namespaced_custom_object(**list_kwargs),
                )
            except client.ApiException as e:
                if e.status != 410 or continue_token is None or restarted:
                    raise
                restarted = True
                continue_token = None
                names.clear()
                continue
            for item in page.get("items", []):
                name = (item.get("metadata") or {}).get("name")
                if name:
                    names.add(name)
            continue_token = (page.get("metadata") or {}).get("continue") or None
            del page
            if continue_token is None:
                return names

    async def get_sandbox_warmpool(
        self, name: str, namespace: str, _request_timeout: float | None = None
    ) -> dict[str, Any] | None:
        """Gets a SandboxWarmPool custom resource (or ``None`` if it doesn't exist)."""
        return await self._get_extensions_object(
            WARMPOOL_PLURAL_NAME, name, namespace, _request_timeout
        )

    async def get_sandbox_template(
        self, name: str, namespace: str, _request_timeout: float | None = None
    ) -> dict[str, Any] | None:
        """Gets a SandboxTemplate custom resource (or ``None`` if it doesn't exist)."""
        return await self._get_extensions_object(
            TEMPLATE_PLURAL_NAME, name, namespace, _request_timeout
        )

    async def _get_extensions_object(
        self, plural: str, name: str, namespace: str, _request_timeout: float | None
    ) -> dict[str, Any] | None:
        """Gets an object in the extensions API group, or ``None`` if it doesn't exist."""
        await self._ensure_initialized()

        try:
            return cast(dict[str, Any], await self.custom_objects_api.get_namespaced_custom_object(
                group=CLAIM_API_GROUP,
                version=CLAIM_API_VERSION,
                namespace=namespace,
                plural=plural,
                name=name,
                _request_timeout=_request_timeout,
            ))
        except client.ApiException as e:
            if e.status == 404:
                return None
            raise

    async def close(self) -> None:
        """Closes the shared Kubernetes API client session.

        A caller-injected ``api_client`` is left open and remains attached to
        this helper. Only a client created internally is closed and cleared.
        """
        async with self._init_lock:
            if not (self._api_client and self._owns_api_client):
                return
            api_client = self._api_client
            self._api_client = None
            self._initialized = False
        await api_client.close()
