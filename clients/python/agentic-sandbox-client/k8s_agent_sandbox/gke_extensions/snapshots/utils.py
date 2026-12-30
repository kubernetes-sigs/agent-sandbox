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

import logging
import time
from collections.abc import Callable
from datetime import datetime, timezone
from typing import Any, cast

import urllib3.exceptions
from kubernetes import watch
from kubernetes.client import ApiException
from pydantic import BaseModel

from k8s_agent_sandbox.constants import (
    PODSNAPSHOT_API_GROUP,
    PODSNAPSHOT_API_VERSION,
    PODSNAPSHOT_NAME_ANNOTATION,
    PODSNAPSHOT_PLURAL,
    PODSNAPSHOTMANUALTRIGGER_PLURAL,
    SANDBOX_RECHECK_REQUEST_TIMEOUT,
    SANDBOX_RECHECK_SECONDS,
)
from k8s_agent_sandbox.utils import sandbox_terminal_failure, sandbox_terminal_reason

logger = logging.getLogger(__name__)

SNAPSHOT_SUCCESS_CODE = 0
SNAPSHOT_ERROR_CODE = 1


class RestoreCheckResult(BaseModel):
    """Result of a restore check operation."""

    success: bool
    error_reason: str
    error_code: int


class SnapshotResult(BaseModel):
    """Result of a snapshot processing operation."""

    snapshot_uid: str
    snapshot_timestamp: str


def _get_snapshot_info(snapshot_obj: dict[str, Any]) -> SnapshotResult:
    """Get the details for Snapshot"""
    status = snapshot_obj.get("status", {})
    conditions = status.get("conditions") or []
    for condition in conditions:
        if (
            condition.get("type") == "Triggered"
            and condition.get("status") == "True"
            and condition.get("reason") == "Complete"
        ):
            snapshot_created = status.get("snapshotCreated") or {}
            snapshot_uid = snapshot_created.get("name")
            snapshot_timestamp = condition.get("lastTransitionTime")
            if not isinstance(snapshot_uid, str) or not isinstance(snapshot_timestamp, str):
                raise ValueError("Snapshot completed without required metadata.")
            return SnapshotResult(
                snapshot_uid=snapshot_uid,
                snapshot_timestamp=snapshot_timestamp,
            )
        elif (
            condition.get("type") == "Triggered"
            and condition.get("status") == "False"
            and condition.get("reason")
            in [
                "Failed",
                "Error",
            ]
        ):
            raise RuntimeError(
                f"Snapshot failed. Condition: {condition.get('message', 'Unknown error')}"
            )
    raise ValueError("Snapshot is not yet complete.")


def wait_for_snapshot_to_be_completed(
    k8s_helper: Any,
    namespace: str,
    trigger_name: str,
    podsnapshot_timeout: int,
    resource_version: str | None = None,
) -> SnapshotResult:
    """
    Waits for the PodSnapshotManualTrigger to be processed and returns SnapshotResult.
    """
    w = watch.Watch()
    logger.info(
        f"Waiting for snapshot manual trigger '{trigger_name}' to be processed..."
    )

    kwargs = {}
    if resource_version:
        kwargs["resource_version"] = resource_version

    try:
        for event in w.stream(
            func=k8s_helper.custom_objects_api.list_namespaced_custom_object,
            namespace=namespace,
            group=PODSNAPSHOT_API_GROUP,
            version=PODSNAPSHOT_API_VERSION,
            plural=PODSNAPSHOTMANUALTRIGGER_PLURAL,
            field_selector=f"metadata.name={trigger_name}",
            timeout_seconds=podsnapshot_timeout,
            # Client-side read timeout bounds a network stall; keep it above
            # timeout_seconds so the server closes an idle watch first.
            _request_timeout=podsnapshot_timeout + 10,
            **kwargs,
        ):
            if event is None:
                continue
            if event["type"] in ["ADDED", "MODIFIED"]:
                obj = event["object"]
                try:
                    result = _get_snapshot_info(obj)
                    logger.info(
                        f"Snapshot manual trigger '{trigger_name}' processed successfully. Created Snapshot UID: {result.snapshot_uid}"
                    )
                    return result
                except ValueError:
                    # Continue watching if snapshot is not yet complete
                    continue
            elif event["type"] == "ERROR":
                logger.error(f"Snapshot watch received error event: {event['object']}")
                raise RuntimeError(f"Snapshot watch error: {event['object']}")
            elif event["type"] == "DELETED":
                logger.error(
                    f"Snapshot manual trigger '{trigger_name}' was deleted before completion."
                )
                raise RuntimeError(
                    f"Snapshot manual trigger '{trigger_name}' was deleted."
                )
    except Exception as e:
        logger.error(f"Error watching snapshot: {e}")
        raise
    finally:
        w.stop()

    raise TimeoutError(
        f"Snapshot manual trigger '{trigger_name}' was not processed within {podsnapshot_timeout} seconds."
    )


def wait_for_snapshot_ready(
    k8s_helper: Any,
    namespace: str,
    snapshot_uid: str,
    timeout: int,
) -> bool:
    """Polls until the PodSnapshot reports Ready=True, so callers never act on
    a snapshot the controller has not finished storing. Returns False on expiry.
    """
    start_time = time.time()
    while time.time() - start_time < timeout:
        try:
            # Custom-object responses are typed ``object`` by the generated
            # client (kubernetes >= 37); they are the decoded JSON dict.
            obj = cast(
                dict[str, Any],
                k8s_helper.custom_objects_api.get_namespaced_custom_object(
                    group=PODSNAPSHOT_API_GROUP,
                    version=PODSNAPSHOT_API_VERSION,
                    namespace=namespace,
                    plural=PODSNAPSHOT_PLURAL,
                    name=snapshot_uid,
                    _request_timeout=max(1, int(timeout - (time.time() - start_time))),
                ),
            )
            conditions = (obj.get("status") or {}).get("conditions") or []
            if any(
                c.get("type") == "Ready" and c.get("status") == "True"
                for c in conditions
            ):
                return True
        except ApiException as e:
            if e.status in (401, 403):
                # Permanent auth failures will not resolve by polling.
                raise
            # Not visible yet or transient: keep polling.
            logger.error(f"Error checking snapshot readiness: {e}")
        except urllib3.exceptions.HTTPError as e:
            logger.error(f"Transport error checking snapshot readiness: {e}")
        time.sleep(0.5)
    return False


def check_pod_restored_from_snapshot(
    k8s_helper: Any,
    namespace: str,
    pod_name: str,
    snapshot_uid: str,
    request_timeout: int | None = None,
) -> RestoreCheckResult:
    """Checks if a pod was restored from the provided snapshot."""
    try:
        pod = k8s_helper.core_v1_api.read_namespaced_pod(
            pod_name, namespace, _request_timeout=request_timeout
        )

        if not pod.status or not pod.status.conditions:
            return RestoreCheckResult(
                success=False,
                error_reason="Pod status or conditions not found.",
                error_code=SNAPSHOT_ERROR_CODE,
            )

        for condition in pod.status.conditions:
            if condition.type == "PodRestored":
                if condition.status == "True":
                    # Check if Snapshot UID is present in the condition.message
                    if condition.message and snapshot_uid in condition.message:
                        return RestoreCheckResult(
                            success=True,
                            error_reason="",
                            error_code=SNAPSHOT_SUCCESS_CODE,
                        )
                    else:
                        return RestoreCheckResult(
                            success=False,
                            error_reason=f"Pod was not restored from the given snapshot '{snapshot_uid}'. Actual condition message: '{condition.message}'",
                            error_code=SNAPSHOT_ERROR_CODE,
                        )
                else:
                    reason_val = condition.reason or ""
                    msg_val = condition.message or ""
                    reason = f" reason: '{reason_val}'"
                    msg = f" message: '{msg_val}'"
                    return RestoreCheckResult(
                        success=False,
                        error_reason=f"Restore attempted but pending or failed (status: '{condition.status}'{reason}{msg})",
                        error_code=SNAPSHOT_ERROR_CODE,
                    )

        return RestoreCheckResult(
            success=False,
            error_reason="Pod was started as a fresh instance",
            error_code=SNAPSHOT_ERROR_CODE,
        )

    except ApiException as e:
        logger.error(f"Failed to check pod restore status: {e}")
        return RestoreCheckResult(
            success=False,
            error_reason=f"Failed to check pod restore status: {e}",
            error_code=SNAPSHOT_ERROR_CODE,
        )
    except Exception as e:
        logger.exception(
            f"Unexpected error during restore check for snapshot UID '{snapshot_uid}': {e}"
        )
        return RestoreCheckResult(
            success=False,
            error_reason=f"Unexpected error: {e}",
            error_code=SNAPSHOT_ERROR_CODE,
        )


def wait_for_snapshot_deletion(
    k8s_helper: Any,
    namespace: str,
    snapshot_uid: str,
    timeout: int = 180,
    resource_version: str | None = None,
) -> bool:
    """Waits for the PodSnapshot to be deleted from the cluster."""
    # Check if already deleted
    try:
        k8s_helper.custom_objects_api.get_namespaced_custom_object(
            group=PODSNAPSHOT_API_GROUP,
            version=PODSNAPSHOT_API_VERSION,
            namespace=namespace,
            plural=PODSNAPSHOT_PLURAL,
            name=snapshot_uid,
        )
    except ApiException as e:
        if e.status == 404:
            logger.info(f"PodSnapshot '{snapshot_uid}' already deleted.")
            return True
        raise

    w = watch.Watch()
    logger.info(f"Waiting for PodSnapshot '{snapshot_uid}' to be deleted...")

    kwargs = {}
    if resource_version:
        kwargs["resource_version"] = resource_version

    try:
        for event in w.stream(
            func=k8s_helper.custom_objects_api.list_namespaced_custom_object,
            namespace=namespace,
            group=PODSNAPSHOT_API_GROUP,
            version=PODSNAPSHOT_API_VERSION,
            plural=PODSNAPSHOT_PLURAL,
            field_selector=f"metadata.name={snapshot_uid}",
            timeout_seconds=timeout,
            **kwargs,
        ):
            if event["type"] == "DELETED":
                logger.info(f"PodSnapshot '{snapshot_uid}' confirmed deleted.")
                return True
            elif event["type"] == "ERROR":
                logger.error(
                    f"Snapshot deletion watch received error event: {event['object']}"
                )
                raise RuntimeError(f"Snapshot watch error: {event['object']}")
    except Exception as e:
        logger.error(f"Error watching snapshot deletion: {e}")
        raise
    finally:
        w.stop()

    logger.warning(f"Timed out waiting for PodSnapshot '{snapshot_uid}' to be deleted.")
    return False


def wait_for_pod_termination(
    k8s_helper: Any,
    namespace: str,
    pod_name: str,
    pod_uid: str,
    timeout: int = 180,
) -> bool:
    """Waits until the specified pod is terminated."""
    logger.info(
        f"Waiting up to {timeout}s for pod '{pod_name}' (UID: {pod_uid}) to terminate..."
    )
    start_time = time.time()
    while time.time() - start_time < timeout:
        try:
            pod = k8s_helper.core_v1_api.read_namespaced_pod(
                pod_name, namespace,
                _request_timeout=max(1, int(timeout - (time.time() - start_time))),
            )
            if pod.metadata.uid != pod_uid:
                # A new pod has taken this name; the old one has terminated.
                return True
        except ApiException as e:
            if e.status == 404:
                return True
            else:
                logger.error(f"Error checking pod status: {e}")
        except urllib3.exceptions.HTTPError as e:
            # Transport timeouts are retried while the budget remains.
            logger.error(f"Transport error checking pod status: {e}")
        time.sleep(2)
    return False


def wait_for_pod_ready(
    k8s_helper: Any,
    namespace: str,
    get_pod_name_func: Callable[[int], str | None],
    timeout: int = 180,
    sandbox_id: str | None = None,
) -> bool:
    """Waits until a newly created pod is ready.

    The lookup callback receives the remaining budget in seconds so a stalled
    pod-name read cannot outlive the wait. Checks the pod one last time at the
    deadline.

    Given a ``sandbox_id``, raises SandboxClaimFailedError once two polls in a
    row find that the Sandbox reports that its pod cannot become ready. Reads the
    Sandbox only when the pod has finished or is missing.
    """
    logger.info(f"Waiting up to {timeout}s for pod to become ready...")
    deadline = time.time() + timeout
    failed_sandbox: dict[str, Any] = {}
    recheck_at = 0.0
    lost_polls = 0
    last_poll = timeout <= 0
    while not last_poll:
        now = time.time()
        last_poll = now >= deadline
        try:
            pod_name = get_pod_name_func(max(1, int(deadline - now)))
        except Exception as e:
            # A failed lookup is retried within the budget, not raised past
            # the lifecycle response handlers.
            logger.error(f"Error resolving pod name: {e}")
            pod_name = None
        lost = False
        if pod_name:
            try:
                pod = k8s_helper.core_v1_api.read_namespaced_pod(
                    pod_name, namespace,
                    _request_timeout=max(1, int(deadline - time.time())),
                )
                if pod.metadata and not pod.metadata.deletion_timestamp and pod.status:
                    for condition in pod.status.conditions or []:
                        if condition.type == "Ready" and condition.status == "True":
                            return True
                    lost = pod.status.phase in ("Failed", "Succeeded")
            except ApiException as e:
                lost = e.status == 404
                if not lost:
                    logger.error(f"Error checking pod status: {e}")
            except urllib3.exceptions.HTTPError as e:
                # Transport timeouts are retried while the budget remains.
                logger.error(f"Transport error checking pod status: {e}")
        next_poll = time.time() + SANDBOX_RECHECK_SECONDS
        lost_polls = lost_polls + 1 if lost else 0
        if not lost:
            failed_sandbox = {}
        # A pod can stay lost for the whole wait, so read the Sandbox on the 1st,
        # 2nd, 4th, 8th... such poll, and on each poll after a failure.
        elif sandbox_id and not last_poll and recheck_at < deadline and (
            failed_sandbox or lost_polls.bit_count() == 1
        ):
            # A slow earlier read can end after this poll was due.
            time.sleep(max(0, recheck_at - time.time()))
            try:
                sandbox = k8s_helper.get_sandbox(
                    sandbox_id, namespace, _request_timeout=SANDBOX_RECHECK_REQUEST_TIMEOUT
                ) or {}
            except Exception as e:
                logger.error(f"Error checking sandbox status: {e}")
            else:
                failure = sandbox_terminal_failure(failed_sandbox, sandbox, sandbox_id, "PodReady")
                if failure is not None:
                    raise failure
                failed_sandbox = sandbox if sandbox_terminal_reason(sandbox, "PodReady") else {}
                recheck_at = time.time() + SANDBOX_RECHECK_SECONDS
        time.sleep(max(0, min(next_poll, deadline) - time.time()))
    return False


def wait_for_sandbox_propagation(
    k8s_helper: Any,
    namespace: str,
    sandbox_id: str,
    snapshot_uid: str | None,
    timeout: int = 30,
) -> bool:
    """Waits for the snapshot UID to propagate from SandboxClaim to Sandbox spec."""
    import logging

    logger = logging.getLogger(__name__)
    import time

    logger.info(
        f"Waiting up to {timeout}s for snapshot UID '{snapshot_uid}' to propagate to Sandbox '{sandbox_id}'..."
    )
    start_time = time.time()
    while time.time() - start_time < timeout:
        try:
            sandbox_obj = k8s_helper.get_sandbox(
                sandbox_id, namespace,
                _request_timeout=max(1, int(timeout - (time.time() - start_time))),
            )
            if sandbox_obj:
                spec = sandbox_obj.get("spec", {}) or {}
                pod_template = spec.get("podTemplate", {}) or {}
                metadata = pod_template.get("metadata", {}) or {}
                annotations = metadata.get("annotations", {}) or {}

                propagated_uid = annotations.get(PODSNAPSHOT_NAME_ANNOTATION)
                if propagated_uid == snapshot_uid:
                    if snapshot_uid is None:
                        logger.info(
                            "Restore annotation cleanup propagated successfully."
                        )
                    else:
                        logger.info("Snapshot UID propagated successfully.")
                    return True
        except Exception as e:
            logger.error(f"Error checking sandbox propagation: {e}")
        time.sleep(2)
    return False


def normalize_datetime(v: Any) -> datetime | None:
    """Normalizes a datetime object or ISO string to a timezone-aware UTC datetime."""
    if v is None:
        return None
    if isinstance(v, str):
        try:
            v = datetime.fromisoformat(v.replace("Z", "+00:00"))
        except ValueError as e:
            raise ValueError(f"Invalid ISO datetime string: {v}") from e
    if isinstance(v, datetime):
        if v.tzinfo is None or v.utcoffset() is None:
            return v.replace(tzinfo=timezone.utc)
        return v
    raise TypeError(f"Expected datetime or ISO format string, got {type(v)}")
