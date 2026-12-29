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
This module provides the SandboxClient for interacting with the Agentic Sandbox.
It handles lifecycle management (claiming, waiting) and interaction (execution,
file I/O) via the Sandbox resource handle.
"""

import uuid
import atexit
import functools
import logging
from types import TracebackType
from typing import Any, Callable, Dict, Generic, List, Literal, Self, Tuple, Type, TypeVar

from kubernetes import client
from kubernetes.client import ApiException

from .claim_adoption import validate_claim_name, validate_claim_for_adoption, is_already_exists

# Import all tracing components from the trace_manager module
from .trace_manager import (
    create_tracer_manager, initialize_tracer, trace_span, trace
)
from .sandbox import Sandbox
from .models import (
    AdditionalPodMetadata,
    SandboxConnectionConfig,
    SandboxFileConfig,
    SandboxLocalTunnelConnectionConfig,
    SandboxTracerConfig,
)
from .k8s_helper import K8sHelper
from .pod_metadata import build_pod_metadata, validate_labels
from .utils import construct_sandbox_claim_lifecycle_spec, pin_claim_uid, run_cleanup_on_sigterm, sandbox_handle_options
from .exceptions import SandboxMetadataError, SandboxNotFoundError

logger = logging.getLogger(__name__)

T = TypeVar('T', bound=Sandbox)

class SandboxClient(Generic[T]):
    """
    A registry-based client for managing Sandbox lifecycles.
    Tracks all active handles to ensure flat code structure and safe cleanup.
    """

    sandbox_class: Type[T] = Sandbox  # type: ignore

    def __init__(
        self,
        connection_config: SandboxConnectionConfig | None = None,
        tracer_config: SandboxTracerConfig | None = None,
        cleanup: bool = False,
        api_client: client.ApiClient | None = None,
        *,
        file_config: SandboxFileConfig | None = None,
        wait_for_termination: bool = False,
        termination_timeout: float = 180,
    ) -> None:
        """
        Initializes the SandboxClient.

        Args:
            connection_config: Configuration for connecting to the sandboxes. 
                Defaults to SandboxLocalTunnelConnectionConfig() which uses 
                kubectl port-forwarding. Sandboxd supports a Pod or router tunnel, or the
                explicit Service DNS / Pod IP in-cluster connection config.
            tracer_config: Configuration for OpenTelemetry tracing. 
                Defaults to an empty SandboxTracerConfig (tracing disabled).
            cleanup: If True, registers an atexit hook to automatically delete
                tracked sandboxes when the program terminates, excluding claims
                explicitly named through create_sandbox(). Defaults to False.
            api_client: Optional pre-configured Kubernetes ``ApiClient`` forwarded
                to the underlying ``K8sHelper`` to target a specific cluster/context.
            file_config: File download limits for created and attached sandboxes.
                Defaults to unlimited downloads.
            wait_for_termination: If True, deleting a sandbox waits until its claim
                is gone: delete_sandbox(), delete_all(), context-manager exit,
                atexit or SIGTERM cleanup and every handle's terminate() use a
                foreground delete and wait. An untracked delete_sandbox() and
                pending-claim cleanup do not wait.
                Claims named through create_sandbox() are closed locally on
                exit, not deleted. If a claim outlasts the timeout,
                terminate() and delete_sandbox() raise ``TimeoutError``, while
                delete_all(), exit and atexit cleanup log it and continue. The
                claim stays tracked for a retry.
                Needs ``get`` on SandboxClaims.
            termination_timeout: Seconds to wait for each claim.
        """
        # Sandbox related configuration
        self.connection_config = connection_config or SandboxLocalTunnelConnectionConfig()
        self.file_config = file_config
        self._wait_for_termination = wait_for_termination
        self._termination_timeout = termination_timeout
        
        # Tracer configuration
        self.tracer_config = tracer_config or SandboxTracerConfig()
        if self.tracer_config.enable_tracing:
            initialize_tracer(self.tracer_config.trace_service_name)
        self.tracing_manager, self.tracer = create_tracer_manager(self.tracer_config)

        # Downstream Kubernetes Configuration
        self.k8s_helper = K8sHelper(api_client=api_client)
        
        # Tracks all the active client side connections to the created sandbox claims
        # The exit hook holds these containers, so the client changes them in place and never rebinds them.
        self._active_connection_sandboxes: Dict[Tuple[str, str], T] = {}
        self._explicit_claims: set[tuple[str, str]] = set()
        # Generated claims that create_sandbox() has no tracked handle for yet, mapped to their UIDs and
        # the helper that deletes them, so the exit hook keeps a helper alive only while its claim is pending.
        self._pending_claims: dict[tuple[str, str], tuple[str | None, K8sHelper]] = {}
        
        # Bind a static method to the cleanup data with functools.partial, so the hook never keeps
        # the client alive. A bound method of the client would keep it alive until exit.
        self._exit_cleanup = functools.partial(
            SandboxClient._delete_automatic_sandboxes, self._active_connection_sandboxes, self._explicit_claims,
            self._pending_claims,
        )
        # Optional automatic cleanup of sandboxes on program termination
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

    def __enter__(self) -> Self:
        return self

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc_val: BaseException | None,
        exc_tb: TracebackType | None,
    ) -> None:
        # Same cleanup as the atexit hook and AsyncSandboxClient.__aexit__.
        self._exit_cleanup()

    def create_sandbox(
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
        """Provisions new Sandbox claim and returns a Sandbox handle which tracks
           the underlying infrastructure.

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
                pod, which may increase startup latency. SandboxTemplate
                must set ``envVarsInjectionPolicy: Allowed``, or ``Overrides``
                to also replace variables the template sets.

        Example:

            >>> client = SandboxClient()
            >>> sandbox = client.create_sandbox(warmpool="python-sandbox-pool")
            >>> sandbox.commands.run("echo 'Hello World'")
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
        if generated_name:
            self._pending_claims[(namespace, claim_name)] = (None, self.k8s_helper)

        try:
            try:
                created_claim: dict[str, Any] | None = self._create_claim(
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
                    self._pending_claims.pop((namespace, claim_name), None)
                if not (adopt_existing and is_already_exists(error)):
                    raise
                created_claim = self.k8s_helper.get_sandbox_claim(claim_name, namespace)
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
                claim_uid = metadata.get("uid")
            if generated_name:
                self._pending_claims[(namespace, claim_name)] = (claim_uid, self.k8s_helper)
            wait_kwargs = {} if generated_name else {
                "expected_uid": claim_uid, "initial_claim": created_claim,
            }
            sandbox_id = self._wait_for_claim_ready(
                claim_name, namespace, sandbox_ready_timeout, resource_version=claim_rv,
                **wait_kwargs,
            )

            existing = self._active_connection_sandboxes.get((namespace, claim_name))
            if existing and existing.is_active and existing.sandbox_id == sandbox_id:
                pin_claim_uid(existing, created_claim)
                # Preserve extension state (for example snapshot trigger cleanup).
                return existing

            sandbox = self.sandbox_class(
                claim_name=claim_name,
                sandbox_id=sandbox_id,
                namespace=namespace,
                connection_config=self.connection_config,
                tracer_config=self.tracer_config,
                k8s_helper=self.k8s_helper,
                **self._handle_options(),
            )
            pin_claim_uid(sandbox, created_claim)
        except BaseException:
            if cleanup_generated:
                # Preserve legacy rollback even if the create response was lost.
                delete_kwargs = {"expected_uid": claim_uid} if claim_uid else {}
                try:
                    self._delete_claim(claim_name, namespace, **delete_kwargs)
                except Exception as cleanup_error:
                    logger.error(f"Failed to roll back SandboxClaim '{claim_name}': {cleanup_error}")
                else:
                    self._pending_claims.pop((namespace, claim_name), None)
            raise

        previous = self._active_connection_sandboxes.get((namespace, claim_name))
        sandbox._on_terminated = functools.partial(self._untrack, self._active_connection_sandboxes)
        self._active_connection_sandboxes[(namespace, claim_name)] = sandbox
        self._pending_claims.pop((namespace, claim_name), None)
        if previous is not None:
            previous.close_connection()
        return sandbox

    def get_sandbox(
        self,
        claim_name: str,
        namespace: str = "default",
        resolve_timeout: int = 30,
    ) -> T:
        """
        Retrieves an existing sandbox handle given a sandbox claim name.
        If the handle is closed or missing, it re-attaches to the infrastructure.

        Args:
            claim_name: Name of the SandboxClaim to attach to.
            namespace: Kubernetes namespace the claim lives in.
            resolve_timeout: Seconds to wait while resolving the sandbox
                name from the claim status.
        Example:

            >>> client = SandboxClient()
            >>> sandbox = client.get_sandbox(
            ...     "sandbox-claim-1234abcd",
            ... )
            >>> sandbox.commands.run("ls -la")
        """
        key = (namespace, claim_name)
        existing = self._active_connection_sandboxes.get(key)

        # Check if the sandbox actually exists in Kubernetes
        try:
            claim_object = self.k8s_helper.get_sandbox_claim(claim_name, namespace)
            if not claim_object:
                raise SandboxNotFoundError(f"SandboxClaim '{claim_name}' not found in namespace '{namespace}'.")
            sandbox_id = self.k8s_helper.resolve_sandbox_name(claim_name, namespace, timeout=resolve_timeout, initial_claim=claim_object)
            sandbox_object = self.k8s_helper.get_sandbox(sandbox_id, namespace)
            if not sandbox_object:
                raise SandboxNotFoundError(f"Underlying Sandbox '{sandbox_id}' not found.")
        except Exception as e:
            # Other callers may hold this handle, so close it only once its claim
            # or Sandbox is gone. It stays tracked because cleanup only reaches
            # tracked handles.
            if existing and self._claim_or_sandbox_gone(claim_name, existing.sandbox_id, namespace):
                existing.close_connection()
            raise SandboxNotFoundError(f"Sandbox claim '{claim_name}' not found or resolution failed in namespace '{namespace}': {e}") from e

        # Reuse the tracked handle only while it is active and still bound to the claim's current Sandbox
        if existing and existing.is_active and existing.sandbox_id == sandbox_id:
            pin_claim_uid(existing, claim_object)
            return existing

        # Close the inactive or stale handle. A failed close must not block its replacement.
        if existing:
            try:
                existing.close_connection()
            except Exception as e:
                logger.error(f"Failed to close stale sandbox connection for '{claim_name}' in namespace '{namespace}': {e}")

        # Re-attach: Create a fresh handle for the existing ID
        new_handle = self.sandbox_class(
            claim_name=claim_name,
            sandbox_id=sandbox_id,
            namespace=namespace,
            connection_config=self.connection_config,
            tracer_config=self.tracer_config,
            k8s_helper=self.k8s_helper,
            **self._handle_options(),
        )
        pin_claim_uid(new_handle, claim_object)

        new_handle._on_terminated = functools.partial(self._untrack, self._active_connection_sandboxes)
        self._active_connection_sandboxes[key] = new_handle
        return new_handle
    
    def _claim_or_sandbox_gone(self, claim_name: str, sandbox_id: str, namespace: str) -> bool:
        """Returns True if the claim or the Sandbox is gone, False if both exist or a GET fails."""
        try:
            claim = self.k8s_helper.get_sandbox_claim(claim_name, namespace)
            if not claim:
                return True
            return self.k8s_helper.get_sandbox(sandbox_id, namespace) is None
        except Exception:
            return False

    def list_active_sandboxes(self) -> List[Tuple[str, str]]:
        """Returns a list of (namespace, claim_name) tuples for the open handles this client tracks.

        Example:
        
            >>> client = SandboxClient()
            >>> client.create_sandbox("python-sandbox-pool")
            >>> print(client.list_active_sandboxes())
            [('default', 'sandbox-claim-1234abcd')]
        """
        return [key for key, obj in self._active_connection_sandboxes.items() if obj.is_active]
      
    @staticmethod
    def _untrack(registry: Dict[Tuple[str, str], T], sandbox: Sandbox) -> None:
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

    def _handle_options(self) -> dict[str, Any]:
        return sandbox_handle_options(self.file_config, self._wait_for_termination, self._termination_timeout)

    def list_all_sandboxes(self, namespace: str = "default", label_selector: str | None = None) -> List[str]:
        """
        Lists all SandboxClaim names currently existing in the Kubernetes cluster
        for the given namespace.

        Args:
            namespace: Kubernetes namespace to list claims in.
            label_selector: Optional Kubernetes label selector string
                (e.g. ``"app=myapp"``). When set, only claims matching
                the selector are returned.

        Example:

            >>> client = SandboxClient()
            >>> print(client.list_all_sandboxes(namespace="default"))
            ['sandbox-claim-1234abcd', 'sandbox-claim-5678efgh']
        """
        return self.k8s_helper.list_sandbox_claims(namespace, label_selector=label_selector)

    def delete_sandbox(self, claim_name: str, namespace: str = "default") -> None:
        """Stops the client side connection and deletes the Kubernetes resources.

        Raises the Kubernetes API error if the delete fails, unless the claim is
        already gone. A tracked sandbox stays tracked, so a later call or
        ``delete_all()`` can retry it, and automatic cleanup retries a generated claim.

        Example:
        
            >>> client = SandboxClient()
            >>> sandbox = client.create_sandbox("python-sandbox-pool")
            >>> client.delete_sandbox(sandbox.claim_name)
        """
        key = (namespace, claim_name)
        sandbox = self._active_connection_sandboxes.get(key)
        if sandbox:
            self._delete_tracked_sandbox(self._active_connection_sandboxes, key, sandbox)
            return
        self._delete_claim(claim_name, namespace)
            
    def delete_all(self) -> None:
        """
        Cleanup all tracked sandboxes managed by this client.

        A failed delete is logged, and that sandbox stays tracked for a later retry.
        It also deletes a generated claim that ``create_sandbox()`` is still waiting
        for or failed to roll back. A ``create_sandbox()`` call still waiting then fails.

        Example:
        
            >>> client = SandboxClient()
            >>> client.create_sandbox("python-sandbox-pool")
            >>> client.create_sandbox("python-sandbox-pool")
            >>> client.delete_all()
        """
        for (ns, claim_name), _ in list(self._active_connection_sandboxes.items()):
            try:
                self.delete_sandbox(claim_name, namespace=ns)
            except Exception as e:
                logger.error(
                    f"Cleanup failed for {claim_name} in namespace {ns}: {e}"
                )
        SandboxClient._delete_pending_claims(self._pending_claims)

    @staticmethod
    def _delete_pending_claims(pending_claims: dict[tuple[str, str], tuple[str | None, K8sHelper]]) -> None:
        for (namespace, claim_name), (uid, k8s_helper) in list(pending_claims.items()):
            try:
                k8s_helper.delete_sandbox_claim(claim_name, namespace, expected_uid=uid)
                pending_claims.pop((namespace, claim_name), None)
            except Exception as e:
                logger.error(f"Cleanup failed for {claim_name} in namespace {namespace}: {e}")

    @staticmethod
    def _delete_tracked_sandbox(registry: Dict[Tuple[str, str], T], key: Tuple[str, str], sandbox: Sandbox) -> None:
        # delete_sandbox and exit cleanup both call this, so they delete a tracked sandbox the same way.
        sandbox.terminate()
        if registry.get(key) is sandbox:
            del registry[key]

    @staticmethod
    def _delete_automatic_sandboxes(
        registry: Dict[Tuple[str, str], T], explicit_claims: set[tuple[str, str]],
        pending_claims: dict[tuple[str, str], tuple[str | None, K8sHelper]],
    ) -> None:
        for key, sandbox in list(registry.items()):
            namespace, claim_name = key
            try:
                if key in explicit_claims:
                    sandbox.close_connection()
                else:
                    # This static hook has no client to dispatch through, so it calls _delete_tracked_sandbox
                    # directly. A subclass override of delete_sandbox does not run during exit cleanup or __exit__.
                    SandboxClient._delete_tracked_sandbox(registry, key, sandbox)
            except Exception as e:
                logger.error(f"Cleanup failed for {claim_name} in namespace {namespace}: {e}")
        SandboxClient._delete_pending_claims(pending_claims)

    @trace_span("create_claim")
    def _create_claim(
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
        """Creates the SandboxClaim custom resource in the Kubernetes cluster."""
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

        return self.k8s_helper.create_sandbox_claim(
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

    @trace_span("wait_for_claim_ready")
    def _wait_for_claim_ready(self, claim_name: str, namespace: str, timeout: int, resource_version: str | None = None, **kwargs: Any) -> str:
        """Waits for the SandboxClaim to be bound and Ready, returning the sandbox name."""
        return self.k8s_helper.wait_for_claim_ready(claim_name, namespace, timeout, resource_version=resource_version, **kwargs)

    @trace_span("wait_for_sandbox_ready")
    def _wait_for_sandbox_ready(
        self, sandbox_id: str, namespace: str, timeout: int
    ) -> None:
        self.k8s_helper.wait_for_sandbox_ready(sandbox_id, namespace, timeout)

    @trace_span("delete_claim")
    def _delete_claim(self, claim_name: str, namespace: str, **kwargs: Any) -> None:
        """Deletes the SandboxClaim custom resource from the Kubernetes cluster."""
        self.k8s_helper.delete_sandbox_claim(claim_name, namespace, **kwargs)

    def get_sandbox_claim_warmpool_name(self, claim_name: str, namespace: str) -> str:
        """Get warmpool name of a sandbox claim."""
        claim_object = self.k8s_helper.get_sandbox_claim(claim_name, namespace)
        if not claim_object:
            raise SandboxNotFoundError(
                f"SandboxClaim '{claim_name}' not found in namespace '{namespace}'."
            )
        warmpool_name = (
            claim_object.get("spec", {})
            .get("warmPoolRef", {})
            .get("name")
        )
        if not isinstance(warmpool_name, str) or not warmpool_name:
            raise SandboxMetadataError(
                f"SandboxClaim '{claim_name}' is missing spec.warmPoolRef.name."
            )
        return warmpool_name
