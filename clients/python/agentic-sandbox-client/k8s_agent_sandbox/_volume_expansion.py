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


def _matches_api_group(api_version: str, expected: str) -> bool:
    group, _, version = api_version.partition("/")
    return group == expected and bool(version) and "/" not in version


def resource_uid(resource: dict[str, Any] | None) -> str | None:
    if not isinstance(resource, dict):
        return None
    uid = (resource.get("metadata") or {}).get("uid")
    return uid if isinstance(uid, str) and uid else None


def sandbox_identity_for_expansion(
    sandbox: dict[str, Any] | None,
    sandbox_name: str,
    sandbox_uid: str | None,
    claim_name: str,
    claim_uid: str | None,
) -> tuple[str, str]:
    """Verify the active Sandbox and its controlling SandboxClaim, returning their UIDs."""
    if sandbox is None:
        raise SandboxNotFoundError(f"Sandbox '{sandbox_name}' no longer exists")
    metadata = sandbox.get("metadata") or {}
    if metadata.get("deletionTimestamp") is not None:
        raise SandboxNotFoundError(f"Sandbox '{sandbox_name}' is terminating")
    uid = resource_uid(sandbox)
    if uid is None:
        raise SandboxMetadataError(f"Sandbox '{sandbox_name}' has no UID")
    if sandbox_uid is not None and uid != sandbox_uid:
        raise SandboxNotFoundError(f"Sandbox '{sandbox_name}' was replaced")
    owner = next(
        (
            ref for ref in (metadata.get("ownerReferences") or [])
            if ref.get("controller") is True
            and ref.get("kind") == "SandboxClaim"
            and _matches_api_group(ref.get("apiVersion") or "", CLAIM_API_GROUP)
        ),
        None,
    )
    owner_uid = owner.get("uid") if isinstance(owner, dict) else None
    owner_name = owner.get("name") if isinstance(owner, dict) else None
    if (
        not isinstance(owner_uid, str)
        or not owner_uid
        or (owner_name is not None and owner_name != claim_name)
    ):
        raise SandboxNotFoundError(
            f"Sandbox '{sandbox_name}' is not controlled by SandboxClaim '{claim_name}'"
        )
    if claim_uid is not None and owner_uid != claim_uid:
        raise SandboxNotFoundError(
            f"Sandbox '{sandbox_name}' is no longer controlled by the original SandboxClaim"
        )
    return uid, owner_uid


def validate_volume_template(
    sandbox: dict[str, Any], sandbox_name: str, template_name: str,
) -> None:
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
