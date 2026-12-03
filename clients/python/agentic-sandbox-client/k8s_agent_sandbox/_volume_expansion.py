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

"""Shared PVC expansion checks and response mapping for both Kubernetes clients."""

from decimal import Decimal
from typing import Any

from .constants import CLAIM_API_GROUP, SANDBOX_API_GROUP
from .exceptions import SandboxMetadataError, SandboxNotFoundError
from .models import VolumeExpansionCondition, VolumeExpansionResult, _parse_storage_quantity

MAX_EXPANSION_ATTEMPTS = 5
EXPANSION_RETRY_DELAY = 0.01
MERGE_PATCH_CONTENT_TYPE = "application/merge-patch+json"
CREATION_IDENTITY_LOOKUP_TIMEOUT = 2.0


def can_skip_creation_identity_lookup(status: int | None) -> bool:
    """Return whether an already Ready claim can be used without an identity lookup."""
    return status in (403, 429) or (status is not None and 500 <= status < 600)


def _matches_api_group(api_version: str, expected: str) -> bool:
    group, _, version = api_version.partition("/")
    return group == expected and bool(version) and "/" not in version


def resource_uid(resource: dict[str, Any] | None) -> str | None:
    if not isinstance(resource, dict):
        return None
    uid = (resource.get("metadata") or {}).get("uid")
    return uid if isinstance(uid, str) and uid else None


def sandbox_uid_for_claim(
    sandbox: dict[str, Any] | None, sandbox_name: str, claim_uid: str | None,
) -> str | None:
    """Identify the active Sandbox and verify its owner when the claim UID is known."""
    if sandbox is None:
        raise SandboxNotFoundError(f"Sandbox '{sandbox_name}' no longer exists")
    uid = resource_uid(sandbox)
    if uid is None:
        return None
    metadata = sandbox.get("metadata") or {}
    if metadata.get("deletionTimestamp") is not None:
        raise SandboxNotFoundError(f"Sandbox '{sandbox_name}' is terminating")
    if claim_uid is not None and not any(
        owner.get("controller") is True
        and owner.get("uid") == claim_uid
        and owner.get("kind") == "SandboxClaim"
        and _matches_api_group(owner.get("apiVersion") or "", CLAIM_API_GROUP)
        for owner in metadata.get("ownerReferences") or []
    ):
        raise SandboxNotFoundError(f"Sandbox '{sandbox_name}' is no longer controlled by the original SandboxClaim")
    return uid


def validate_volume_template(
    sandbox: dict[str, Any] | None, sandbox_name: str, sandbox_uid: str, claim_uid: str, template_name: str,
) -> None:
    if sandbox_uid_for_claim(sandbox, sandbox_name, claim_uid) != sandbox_uid or sandbox is None:
        raise SandboxNotFoundError(f"Sandbox '{sandbox_name}' was replaced")
    templates = (sandbox.get("spec") or {}).get("volumeClaimTemplates") or []
    if not any((template.get("metadata") or {}).get("name") == template_name for template in templates):
        raise ValueError(f"Sandbox '{sandbox_name}' has no volume claim template '{template_name}'")


def validate_expansion_target(template_name: str, target: str) -> Decimal:
    if not template_name:
        raise ValueError("Volume claim template name must not be empty")
    quantity = _parse_storage_quantity(target)
    if quantity <= 0:
        raise ValueError("Target storage capacity must be positive")
    return quantity


def volume_claim_uid(pvc: Any, name: str, sandbox_uid: str, original_pvc_uid: str | None) -> str:
    metadata = pvc.metadata
    uid = metadata.uid
    if not isinstance(uid, str) or not uid or (original_pvc_uid is not None and uid != original_pvc_uid):
        raise SandboxMetadataError(f"PersistentVolumeClaim '{name}' has no UID or was replaced")
    if metadata.deletion_timestamp is not None:
        raise SandboxMetadataError(f"PersistentVolumeClaim '{name}' is terminating")
    if not any(
        owner.controller is True
        and owner.uid == sandbox_uid
        and owner.kind == "Sandbox"
        and _matches_api_group(owner.api_version or "", SANDBOX_API_GROUP)
        for owner in metadata.owner_references or []
    ):
        raise SandboxMetadataError(f"PersistentVolumeClaim '{name}' is not controlled by this Sandbox")
    return uid


def _requested_storage(pvc: Any) -> str:
    resources = pvc.spec.resources
    requests = resources.requests if resources is not None else None
    return str((requests or {}).get("storage", "0"))


def expansion_patch(
    pvc: Any, pvc_uid: str, target: str, target_quantity: Decimal,
) -> dict[str, Any] | None:
    if target_quantity <= _parse_storage_quantity(_requested_storage(pvc)):
        return None
    resource_version = pvc.metadata.resource_version
    if not resource_version:
        raise SandboxMetadataError("PersistentVolumeClaim has no resourceVersion")
    return {
        "metadata": {"uid": pvc_uid, "resourceVersion": resource_version},
        "spec": {"resources": {"requests": {"storage": target}}},
    }


def expansion_result(pvc: Any) -> VolumeExpansionResult:
    requested = _requested_storage(pvc)
    status = pvc.status
    if status is None:
        return VolumeExpansionResult(requested_capacity=requested)
    return VolumeExpansionResult(
        requested_capacity=requested,
        observed_capacity=(status.capacity or {}).get("storage"),
        resize_status=(getattr(status, "allocated_resource_statuses", None) or {}).get("storage", ""),
        conditions=[VolumeExpansionCondition.model_validate(condition) for condition in (status.conditions or [])],
    )
