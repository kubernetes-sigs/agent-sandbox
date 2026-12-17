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
import logging
import math
import time
from datetime import UTC, datetime
from typing import Any, Callable, cast

import aiohttp
from kubernetes_asyncio import client, config, watch
from .constants import (
    CLAIM_API_GROUP,
    CLAIM_API_VERSION,
    CLAIM_PLURAL_NAME,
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
from .models import AdditionalPodMetadata, VolumeExpansionResult
from ._volume_expansion import (
    EXPANSION_RETRY_DELAY,
    MAX_EXPANSION_ATTEMPTS,
    MERGE_PATCH_CONTENT_TYPE,
    expansion_patch,
    expansion_result,
    sandbox_identity_for_expansion,
    validate_expansion_target,
    validate_volume_template,
    volume_claim_uid,
)
from .claim_adoption import is_valid_dns_subdomain
from .exceptions import SandboxClaimFailedError, SandboxMetadataError, SandboxNotFoundError, SandboxTemplateNotFoundError, SandboxWarmPoolNotFoundError
from .utils import (
    construct_sandbox_claim_env_spec,
    current_not_ready,
    is_valid_gateway_hostname,
    is_valid_ip,
    select_pod_ip,
)

logger = logging.getLogger(__name__)


class AsyncK8sHelper:
    """Async helper class for Kubernetes API interactions using kubernetes_asyncio."""

    def __init__(self, api_client: client.ApiClient | None = None) -> None:
        self._initialized = False
        self._init_lock = asyncio.Lock()
        self._api_client: client.ApiClient | None = api_client
        # An injected client is caller-owned; only close clients we create.
        self._owns_api_client = api_client is None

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
                self._api_client = client.ApiClient()
                self._owns_api_client = True
            self.custom_objects_api = client.CustomObjectsApi(self._api_client)
            self.core_v1_api = client.CoreV1Api(self._api_client)
            self._initialized = True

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
    ) -> dict[str, Any]:
        """Creates a SandboxClaim custom resource.

        Args:
            pod_metadata: Optional ``AdditionalPodMetadata`` (or an equivalent
                ``dict``, validated via ``model_validate``) serialized as
                ``spec.additionalPodMetadata`` so the labels and annotations
                propagate onto the running Sandbox Pod (as opposed to
                ``labels``, which only land on the SandboxClaim object).
        """
        await self._ensure_initialized()

        updated_annotations = dict(annotations) if annotations else {}
        if CLIENT_REQUEST_TIME_ANNOTATION not in updated_annotations:
            updated_annotations[CLIENT_REQUEST_TIME_ANNOTATION] = datetime.now(UTC).isoformat()

        metadata = {
            "name": name,
            "annotations": updated_annotations,
            "labels": {
                **(labels or {}),
                CREATED_BY_LABEL: "python-client",
            }
        }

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
        logger.info(
            f"Creating SandboxClaim '{name}' in namespace '{namespace}' using warm pool '{warmpool}'..."
        )
        return cast(dict[str, Any], await self.custom_objects_api.create_namespaced_custom_object(
            group=CLAIM_API_GROUP,
            version=CLAIM_API_VERSION,
            namespace=namespace,
            plural=CLAIM_PLURAL_NAME,
            body=manifest,
        ))

    async def resolve_sandbox_name(
        self, claim_name: str, namespace: str, timeout: int, resource_version: str | None = None,
        *, initial_claim: dict[str, Any] | None = None,
    ) -> str:
        """Resolves the actual Sandbox name from the SandboxClaim status.
        With warm pool adoption, the sandbox name may differ from the claim
        name. This method watches the SandboxClaim until the sandbox name
        appears in the claim's status, then returns it.

        Args:
            resource_version: Optional resourceVersion to start the watch
                from (e.g. ``metadata.resourceVersion`` of the create
                response). Defaults to ``"0"`` — see ``_watch_claim``.
            initial_claim: Optional GET response to evaluate before
                waiting for future watch events.
        """
        return await self._watch_claim(claim_name, namespace, timeout, require_ready=False,
                                       resource_version=resource_version, initial_claim=initial_claim)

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
        self, name: str, namespace: str, timeout: int,
        *, condition: str = "Ready", min_generation: int = 0,
    ) -> str | None:
        """Waits for the Sandbox custom resource to have a 'Ready' status.

        Returns the selected pod IP from the sandbox status when ready, or None if
        no valid IP can be selected.

        `condition` names the condition to wait for. The wait ignores a condition
        whose `observedGeneration` is less than `min_generation`.
        """
        await self._ensure_initialized()

        description = "ready" if condition == "Ready" else f"{condition}=True"
        deadline = time.monotonic() + timeout
        logger.info(f"Watching for Sandbox {name} to become {description}...")
        while True:
            remaining = math.ceil(deadline - time.monotonic())
            if remaining <= 0:
                raise TimeoutError(
                    f"Sandbox {name} did not become {description} within {timeout} seconds."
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
                                cond.get("type") == condition
                                and cond.get("status") == "True"
                                and (cond.get("observedGeneration") or 0) >= min_generation
                            ):
                                logger.info(f"Sandbox {name} is {description}.")
                                pod_ips = status.get("podIPs", [])
                                return select_pod_ip(pod_ips)
                    elif event["type"] == "DELETED":
                        logger.error(
                            f"Sandbox {name} was deleted before becoming {description}."
                        )
                        raise SandboxNotFoundError(
                            f"Sandbox {name} was deleted before becoming {description}."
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

    async def delete_sandbox_claim(self, name: str, namespace: str, *, expected_uid: str | None = None) -> None:
        """Deletes a SandboxClaim, optionally requiring a matching UID."""
        # An empty or "." name would DELETE the collection URL and remove every
        # claim in the namespace.
        if not is_valid_dns_subdomain(name):
            return
        await self._ensure_initialized()

        delete_kwargs: dict[str, Any] = {}
        if expected_uid is not None:
            delete_kwargs["body"] = client.V1DeleteOptions(
                preconditions=client.V1Preconditions(uid=expected_uid)
            )
        try:
            await self.custom_objects_api.delete_namespaced_custom_object(
                group=CLAIM_API_GROUP,
                version=CLAIM_API_VERSION,
                namespace=namespace,
                plural=CLAIM_PLURAL_NAME,
                name=name,
                **delete_kwargs,
            )
            logger.info(f"Terminated SandboxClaim: {name}")
        except client.ApiException as e:
            if e.status != 404:
                logger.error(f"Error terminating SandboxClaim {name}: {e}")
                raise

    async def patch_sandbox_operating_mode(
        self, name: str, namespace: str, mode: str, uid: str,
    ) -> dict[str, Any]:
        """Change operating mode only if the named Sandbox still has this UID."""
        if not uid:
            raise ValueError("Sandbox UID must not be empty")
        await self._ensure_initialized()
        # kubernetes_asyncio otherwise sends this dictionary body as JSON Patch.
        request_options: dict[str, Any] = {"_content_type": "application/merge-patch+json"}
        return cast(dict[str, Any], await self.custom_objects_api.patch_namespaced_custom_object(
            group=SANDBOX_API_GROUP,
            version=SANDBOX_API_VERSION,
            namespace=namespace,
            plural=SANDBOX_PLURAL_NAME,
            name=name,
            body={"metadata": {"uid": uid}, "spec": {"operatingMode": mode}},
            **request_options,
        ))

    async def _expand_volume(
        self,
        sandbox_name: str,
        namespace: str,
        sandbox_uid: str | None,
        claim_name: str,
        claim_uid: str | None,
        template_name: str,
        target: str,
        *,
        ensure_open: Callable[[], None],
        pin_identity: Callable[[str, str], None],
    ) -> VolumeExpansionResult:
        target_quantity = validate_expansion_target(template_name, target)
        await self._ensure_initialized()
        pvc_name = f"{template_name}-{sandbox_name}"
        pvc_uid = None
        attempts_remaining = MAX_EXPANSION_ATTEMPTS
        while True:
            ensure_open()
            sandbox = await self.get_sandbox(sandbox_name, namespace)
            sandbox_uid, claim_uid = sandbox_identity_for_expansion(
                sandbox, sandbox_name, sandbox_uid, claim_name, claim_uid,
            )
            pin_identity(sandbox_uid, claim_uid)
            assert sandbox is not None
            validate_volume_template(sandbox, sandbox_name, template_name)
            pvc = await self.core_v1_api.read_namespaced_persistent_volume_claim(pvc_name, namespace)
            pvc_uid = volume_claim_uid(pvc, pvc_name, sandbox_uid, pvc_uid)
            patch = expansion_patch(pvc, pvc_uid, target, target_quantity)
            if patch is None:
                return expansion_result(pvc)
            ensure_open()
            try:
                updated = await self._patch_volume_request(pvc_name, namespace, patch)
            except client.ApiException as error:
                attempts_remaining -= 1
                if error.status != 409 or attempts_remaining == 0:
                    raise
                await asyncio.sleep(EXPANSION_RETRY_DELAY)
            else:
                return expansion_result(updated)

    async def _patch_volume_request(
        self, name: str, namespace: str, patch: dict[str, Any],
    ) -> client.V1PersistentVolumeClaim:
        # The generated runtime accepts this option, but its stub omits it.
        request_options: dict[str, Any] = {"_content_type": MERGE_PATCH_CONTENT_TYPE}
        try:
            return await self.core_v1_api.patch_namespaced_persistent_volume_claim(
                name, namespace, patch, **request_options,
            )
        except client.ApiTypeError as error:
            if not str(error).startswith("Got an unexpected keyword argument '_content_type'"):
                raise
        # Older generated clients reject the content type option before sending
        # a request. Their ApiClient exposes the same authenticated transport.
        api_client: Any = getattr(self.core_v1_api, "api_client")
        return cast(client.V1PersistentVolumeClaim, await api_client.call_api(
            "/api/v1/namespaces/{namespace}/persistentvolumeclaims/{name}",
            "PATCH",
            path_params={"namespace": namespace, "name": name},
            header_params={"Content-Type": MERGE_PATCH_CONTENT_TYPE, "Accept": "application/json"},
            body=patch,
            response_types_map={200: "V1PersistentVolumeClaim", 201: "V1PersistentVolumeClaim"},
            auth_settings=["BearerToken"],
            _return_http_data_only=True,
        ))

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

    async def close(self) -> None:
        """Closes the shared Kubernetes API client session.

        A caller-injected ``api_client`` is left open and remains attached to
        this helper. Only a client created internally is closed and cleared.
        """
        if self._api_client and self._owns_api_client:
            await self._api_client.close()
            self._api_client = None
            self._initialized = False
