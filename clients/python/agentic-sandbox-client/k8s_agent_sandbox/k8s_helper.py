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

import contextlib
import logging
import math
import time
from itertools import chain
from datetime import UTC, datetime
from typing import Any, Callable, Iterator, List, cast
from kubernetes import client, config, watch
import urllib3.exceptions
from .exceptions import SandboxClaimFailedError, SandboxMetadataError, SandboxNotFoundError, SandboxTemplateNotFoundError, SandboxWarmPoolNotFoundError
from .models import AdditionalPodMetadata
from .claim_adoption import is_valid_dns_subdomain
from .utils import (
    claim_delete_options,
    claim_uid,
    construct_sandbox_claim_env_spec,
    current_not_ready,
    is_valid_gateway_hostname,
    is_valid_ip,
    select_pod_ip,
)
from .constants import (
    CLAIM_API_GROUP,
    CLAIM_API_VERSION,
    CLAIM_PLURAL_NAME,
    CLAIM_DELETE_POLL_INTERVAL,
    TERMINAL_CLAIM_READY_REASONS,
    CLIENT_REQUEST_TIME_ANNOTATION,
    GATEWAY_API_GROUP,
    GATEWAY_API_VERSION,
    GATEWAY_PLURAL,
    SANDBOX_API_GROUP,
    SANDBOX_API_VERSION,
    SANDBOX_PLURAL_NAME,
    CREATED_BY_LABEL,
)

logger = logging.getLogger(__name__)

# urllib3 retries a timed-out GET or DELETE 3 times, so one call can make 4 requests.
_REQUEST_ATTEMPTS = 4


class _Budget:
    """Tracks the time left to delete a SandboxClaim.

    Older ``kubernetes`` releases apply ``_request_timeout`` only when it is an
    ``int`` or a tuple, so ``request_timeout`` returns a ``(connect, read)`` tuple.
    It gives each request a share of the time left, so retries stay within the deadline.
    """

    def __init__(self, name: str, timeout: float):
        self._name = name
        self._deadline = time.monotonic() + timeout

    def remaining(self) -> float:
        left = self._deadline - time.monotonic()
        if left <= 0:
            raise TimeoutError(f"SandboxClaim '{self._name}' was not deleted before the timeout.")
        return left

    def request_timeout(self) -> tuple[float, float]:
        share = self.remaining() / _REQUEST_ATTEMPTS
        return (share, share)

    @contextlib.contextmanager
    def guard(self) -> Iterator[None]:
        """Turns a request that stalls past the deadline into ``TimeoutError``."""
        try:
            yield
        except urllib3.exceptions.HTTPError as e:
            reason = getattr(e, "reason", e)
            # NewConnectionError subclasses ConnectTimeoutError, but a refused connection is not a timeout.
            stalled = isinstance(reason, urllib3.exceptions.TimeoutError) and not isinstance(
                reason, urllib3.exceptions.NewConnectionError)
            if time.monotonic() >= self._deadline or stalled:
                raise TimeoutError(f"SandboxClaim '{self._name}' was not deleted before the timeout.") from e
            raise


class K8sHelper:
    """Helper class for Kubernetes API interactions."""

    def __init__(self, api_client: client.ApiClient | None = None, *, kube_config_temp_dir: str | None = None) -> None:
        """When ``api_client`` is provided it is used directly; otherwise the underlying Kubernetes client
        config is loaded (in-cluster, then ``KUBECONFIG``, falling back to ``~/.kube/config`` if unset).

        ``kube_config_temp_dir`` is where inline kubeconfig cert data is extracted to files. Pass a directory
        the caller removes when the library's own atexit cleanup of those files cannot be registered."""
        # Kept so kubectl subprocesses can target the same cluster.
        self.injected_api_client = api_client
        if api_client is None:
            try:
                config.load_incluster_config()
            except config.ConfigException:
                config.load_kube_config(temp_file_path=kube_config_temp_dir)
        self.custom_objects_api = client.CustomObjectsApi(api_client)
        self.core_v1_api = client.CoreV1Api(api_client)

    def create_sandbox_claim(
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
                "name": warmpool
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
        logger.info(f"Creating SandboxClaim '{name}' in namespace '{namespace}' using warm pool '{warmpool}'...")
        return cast(dict[str, Any], self.custom_objects_api.create_namespaced_custom_object(
            group=CLAIM_API_GROUP,
            version=CLAIM_API_VERSION,
            namespace=namespace,
            plural=CLAIM_PLURAL_NAME,
            body=manifest
        ))

    def resolve_sandbox_name(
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
        return self._watch_claim(claim_name, namespace, timeout, require_ready=False,
                                 resource_version=resource_version, initial_claim=initial_claim)

    def wait_for_claim_ready(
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
        return self._watch_claim(claim_name, namespace, timeout, require_ready=True,
                                 resource_version=resource_version,
                                 expected_uid=expected_uid, initial_claim=initial_claim,
                                 require_current_generation=require_current_generation)

    def _watch_claim(self, claim_name: str, namespace: str, timeout: int, require_ready: bool,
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
                    f"'{claim_name}' within {timeout} seconds.")
            w = watch.Watch()
            try:
                event_iter = w.stream(
                    func=self.custom_objects_api.list_namespaced_custom_object,
                    namespace=namespace,
                    group=CLAIM_API_GROUP,
                    version=CLAIM_API_VERSION,
                    plural=CLAIM_PLURAL_NAME,
                    field_selector=f"metadata.name={claim_name}",
                    resource_version=rv,
                    timeout_seconds=remaining
                )
                # An already-ready GET may never produce another watch event.
                initial_events = [] if initial_claim is None else [
                    {"type": "ADDED", "object": initial_claim}
                ]
                initial_claim = None
                for event in chain(initial_events, event_iter):
                    if event is None:
                        continue
                    if event["type"] == "DELETED":
                        raise SandboxMetadataError(deleted_msg)
                    if event["type"] in ["ADDED", "MODIFIED"]:
                        claim_object = event['object']
                        metadata = claim_object.get("metadata") or {}
                        if expected_uid is not None and metadata.get("uid") != expected_uid:
                            raise SandboxNotFoundError(
                                f"SandboxClaim '{claim_name}' was replaced while waiting for readiness."
                            )
                        if expected_uid is not None and metadata.get("deletionTimestamp"):
                            raise SandboxNotFoundError(f"SandboxClaim '{claim_name}' is terminating.")
                        # Track the last-seen resourceVersion so a stream
                        # restart resumes instead of replaying history.
                        seen_rv = (claim_object.get('metadata') or {}).get('resourceVersion')
                        if seen_rv:
                            rv = seen_rv
                        status = claim_object.get('status') or {}

                        not_ready = current_not_ready(claim_object)
                        if not_ready is not None:
                            reason = not_ready.get('reason')
                            if reason == 'TemplateNotFound':
                                raise SandboxTemplateNotFoundError(
                                    f"SandboxTemplate requested does not exist: {not_ready.get('message', 'Template not found')}"
                                )
                            if reason == 'WarmPoolNotFound':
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
                        for cond in status.get('conditions', []):
                            if (cond.get('type') == 'Ready' and cond.get('status') == 'True'
                                    and (not require_current_generation
                                         or (metadata.get('generation') is not None
                                             and cond.get('observedGeneration') == metadata['generation']))):
                                ready = True

                        sandbox_status = status.get('sandbox', {})
                        # Support both 'name' (standard) and 'Name' (legacy, before CRD rename in #440)
                        name = sandbox_status.get('name', '') or sandbox_status.get('Name', '')
                        if name and (ready or not require_ready):
                            logger.info(
                                f"Resolved sandbox name '{name}' from claim status"
                                + (" (claim Ready)" if ready else ""))
                            return cast(str, name)
            except client.ApiException as e:
                if e.status == 410:
                    # The requested resourceVersion was compacted away:
                    # restart from the watch cache's current state.
                    logger.info(
                        f"Watch on claim '{claim_name}' expired (410 Gone at resourceVersion={rv}); "
                        "restarting from current state")
                    rv = "0"
                    continue
                raise
            except (
                urllib3.exceptions.ProtocolError,
                urllib3.exceptions.ReadTimeoutError,
                ConnectionError,
            ) as e:
                logger.warning(
                    f"Watch on claim '{claim_name}' disconnected ({type(e).__name__}: {e}); "
                    "reconnecting..."
                )
                time.sleep(min(0.5, max(0.0, deadline - time.monotonic())))
                continue
            finally:
                w.stop()

    def wait_for_sandbox_ready(
        self, name: str, namespace: str, timeout: int,
        *, condition: str = "Ready", min_generation: int = 0,
    ) -> str | None:
        """Waits for the Sandbox custom resource to have a 'Ready' status.

        Returns the selected pod IP from the sandbox status when ready, or None if
        no valid IP can be selected.

        `condition` names the condition to wait for. The wait ignores a condition
        whose `observedGeneration` is less than `min_generation`.
        """
        description = "ready" if condition == "Ready" else f"{condition}=True"
        deadline = time.monotonic() + timeout
        logger.info(f"Watching for Sandbox {name} to become {description}...")
        while True:
            remaining = math.ceil(deadline - time.monotonic())
            if remaining <= 0:
                raise TimeoutError(f"Sandbox {name} did not become {description} within {timeout} seconds.")
            w = watch.Watch()
            try:
                for event in w.stream(
                    func=self.custom_objects_api.list_namespaced_custom_object,
                    namespace=namespace,
                    group=SANDBOX_API_GROUP,
                    version=SANDBOX_API_VERSION,
                    plural=SANDBOX_PLURAL_NAME,
                    field_selector=f"metadata.name={name}",
                    timeout_seconds=remaining
                ):
                    if event is None:
                        continue
                    if event["type"] in ["ADDED", "MODIFIED"]:
                        sandbox_object = event['object']
                        status = sandbox_object.get('status') or {}
                        conditions = status.get('conditions', [])
                        for cond in conditions:
                            if (cond.get('type') == condition and cond.get('status') == 'True'
                                    and (cond.get('observedGeneration') or 0) >= min_generation):
                                logger.info(f"Sandbox {name} is {description}.")
                                w.stop()
                                pod_ips = status.get('podIPs', [])
                                return select_pod_ip(pod_ips)
                    elif event["type"] == "DELETED":
                        logger.error(f"Sandbox {name} was deleted before becoming {description}.")
                        w.stop()
                        raise SandboxNotFoundError(f"Sandbox {name} was deleted before becoming {description}.")
            except (
                urllib3.exceptions.ProtocolError,
                urllib3.exceptions.ReadTimeoutError,
                ConnectionError,
            ) as e:
                logger.warning(
                    f"Watch for Sandbox '{name}' disconnected ({type(e).__name__}: {e}); "
                    "reconnecting..."
                )
                time.sleep(min(0.5, max(0.0, deadline - time.monotonic())))
                continue

    def delete_sandbox_claim(
        self, name: str, namespace: str, _request_timeout: float | tuple[float, float] | None = None,
        *, expected_uid: str | None = None, foreground: bool = False,
    ) -> None:
        """Deletes a SandboxClaim custom resource.

        Args:
            _request_timeout: Optional timeout (seconds, or a ``(connect, read)``
                pair) forwarded to the underlying urllib3-based request.
            expected_uid: If provided, delete only the Claim with this UID.
            foreground: Delete with foreground propagation, so the Claim stays
                until the dependents the garbage collector knows about are gone.
        """
        # An empty or "." name would DELETE the collection URL and remove every
        # claim in the namespace.
        if not is_valid_dns_subdomain(name):
            return
        delete_kwargs: dict[str, Any] = {}
        body = claim_delete_options(
            expected_uid, foreground,
            options=client.V1DeleteOptions, preconditions=client.V1Preconditions,
        )
        if body is not None:
            delete_kwargs["body"] = body
        try:
            self.custom_objects_api.delete_namespaced_custom_object(
                group=CLAIM_API_GROUP,
                version=CLAIM_API_VERSION,
                namespace=namespace,
                plural=CLAIM_PLURAL_NAME,
                name=name,
                _request_timeout=_request_timeout,
                **delete_kwargs,
            )
            logger.info(f"Terminated SandboxClaim: {name}")
        except client.ApiException as e:
            if e.status != 404:
                logger.error(f"Error terminating SandboxClaim {name}: {e}")
                raise

    def _delete_unless_replaced(
        self, name: str, namespace: str, expected_uid: str, foreground: bool,
        request_timeout: Callable[[], tuple[float, float] | None],
    ) -> bool:
        """Deletes the Claim and returns True if a different Claim now has the name."""
        try:
            self.delete_sandbox_claim(
                name, namespace, request_timeout(), expected_uid=expected_uid, foreground=foreground)
        except client.ApiException as e:
            # A webhook can also reject the delete with a 409, so confirm the Claim was replaced.
            if e.status == 409 and claim_uid(self.get_sandbox_claim(name, namespace, request_timeout())) != expected_uid:
                return True
            raise
        return False

    def delete_pinned_sandbox_claim(self, name: str, namespace: str, expected_uid: str) -> None:
        """Deletes the SandboxClaim with ``expected_uid``. Returns normally if a different Claim now has the name."""
        self._delete_unless_replaced(name, namespace, expected_uid, False, lambda: None)

    def get_sandbox_claim_uid(self, name: str, namespace: str, timeout: float) -> str | None:
        """Returns the UID of the SandboxClaim, or ``None`` if it does not exist.

        Raises ``TimeoutError`` if the request does not finish within ``timeout`` seconds.
        """
        budget = _Budget(name, timeout)
        with budget.guard():
            return claim_uid(self.get_sandbox_claim(name, namespace, budget.request_timeout()))

    def delete_sandbox_claim_and_wait(
        self, name: str, namespace: str, timeout: float, expected_uid: str,
    ) -> None:
        """Deletes the SandboxClaim with ``expected_uid`` in the foreground and waits until it is gone.

        Raises ``TimeoutError`` if the Claim still exists after ``timeout``
        seconds, including the time spent in each API request. The Claim stays
        in place so the caller can retry.
        """
        budget = _Budget(name, timeout)
        with budget.guard():
            if self._delete_unless_replaced(name, namespace, expected_uid, True, budget.request_timeout):
                return
            while claim_uid(self.get_sandbox_claim(name, namespace, budget.request_timeout())) == expected_uid:
                time.sleep(min(CLAIM_DELETE_POLL_INTERVAL, budget.remaining()))

    def patch_sandbox_operating_mode(
        self, name: str, namespace: str, mode: str, uid: str,
    ) -> dict[str, Any]:
        """Change operating mode only if the named Sandbox still has this UID."""
        if not uid:
            raise ValueError("Sandbox UID must not be empty")
        # The API server rejects UID changes, so this also refuses a replaced Sandbox.
        return cast(dict[str, Any], self.custom_objects_api.patch_namespaced_custom_object(
            group=SANDBOX_API_GROUP,
            version=SANDBOX_API_VERSION,
            namespace=namespace,
            plural=SANDBOX_PLURAL_NAME,
            name=name,
            body={"metadata": {"uid": uid}, "spec": {"operatingMode": mode}},
        ))

    def get_sandbox(
        self, name: str, namespace: str,
        _request_timeout: float | tuple[float, float] | None = None,
    ) -> dict[str, Any] | None:
        """Gets a Sandbox custom resource."""
        try:
            # The generated client types custom-object responses as ``object``
            # (kubernetes >= 37); they are the decoded JSON dict at runtime.
            return cast(dict[str, Any], self.custom_objects_api.get_namespaced_custom_object(
                group=SANDBOX_API_GROUP,
                version=SANDBOX_API_VERSION,
                namespace=namespace,
                plural=SANDBOX_PLURAL_NAME,
                name=name,
                _request_timeout=_request_timeout,
            ))
        except client.ApiException as e:
            if e.status == 404:
                return None
            raise

    def patch_sandbox_claim(
        self, name: str, namespace: str, body: dict[str, Any],
        _request_timeout: float | tuple[float, float] | None = None,
    ) -> dict[str, Any]:
        """Patches a SandboxClaim custom resource."""
        return cast(dict[str, Any], self.custom_objects_api.patch_namespaced_custom_object(
            group=CLAIM_API_GROUP,
            version=CLAIM_API_VERSION,
            namespace=namespace,
            plural=CLAIM_PLURAL_NAME,
            name=name,
            body=body,
            _request_timeout=_request_timeout,
        ))

    def get_sandbox_claim(
        self, name: str, namespace: str, _request_timeout: float | tuple[float, float] | None = None,
    ) -> dict[str, Any] | None:
        """Gets a SandboxClaim custom resource (or ``None`` if it doesn't exist)."""
        try:
            return cast(dict[str, Any], self.custom_objects_api.get_namespaced_custom_object(
                group=CLAIM_API_GROUP,
                version=CLAIM_API_VERSION,
                namespace=namespace,
                plural=CLAIM_PLURAL_NAME,
                name=name,
                _request_timeout=_request_timeout,
            ))
        except client.ApiException as e:
            if e.status == 404:
                return None
            raise

    def list_sandbox_claims(self, namespace: str, label_selector: str | None = None) -> List[str]:
        """Lists all SandboxClaim custom resources in a namespace.

        Args:
            namespace: Kubernetes namespace to list claims in.
            label_selector: Optional Kubernetes label selector string
                (e.g. ``"app=myapp,env=prod"``). When set, only claims
                matching the selector are returned.
        """
        try:
            kwargs: dict[str, Any] = dict(
                group=CLAIM_API_GROUP,
                version=CLAIM_API_VERSION,
                namespace=namespace,
                plural=CLAIM_PLURAL_NAME,
            )
            if label_selector is not None:
                kwargs["label_selector"] = label_selector
            response = cast(dict[str, Any], self.custom_objects_api.list_namespaced_custom_object(**kwargs))
            return [
                item.get("metadata", {}).get("name") 
                for item in response.get("items", []) 
                if item.get("metadata", {}).get("name")
            ]
        except client.ApiException as e:
            logger.error(f"Error listing sandbox claims in namespace {namespace}: {e}")
            raise

    def wait_for_gateway_ip(self, gateway_name: str, namespace: str, timeout: int) -> str:
        """Waits for the Gateway to be assigned an external IP."""
        deadline = time.monotonic() + timeout
        logger.info(f"Waiting for Gateway '{gateway_name}' in namespace '{namespace}'...")
        while True:
            remaining = math.ceil(deadline - time.monotonic())
            if remaining <= 0:
                raise TimeoutError(f"Gateway '{gateway_name}' did not get an IP.")
            w = watch.Watch()
            for event in w.stream(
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
                    gateway_object = event['object']
                    status = gateway_object.get('status') or {}
                    addresses = status.get('addresses', [])
                    for address in addresses:
                        if not isinstance(address, dict):
                            continue
                        ip_address = address.get('value')
                        if not ip_address:
                            continue
                        
                        if not is_valid_ip(ip_address) and not is_valid_gateway_hostname(ip_address):
                            logger.warning(
                                "Gateway address rejected because %r is neither a valid IP address nor a valid gateway hostname.",
                                ip_address,
                            )
                            continue
                        
                        logger.info(f"Gateway ready. IP: {ip_address}")
                        w.stop()
                        return cast(str, ip_address)
