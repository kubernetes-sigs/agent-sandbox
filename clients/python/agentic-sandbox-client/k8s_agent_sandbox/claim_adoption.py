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
"""Validation for explicitly named SandboxClaims without freezing mutable spec fields."""

import json
import re
from typing import Any

from .exceptions import SandboxNotFoundError, SandboxWarmPoolMismatchError


_DNS1123_SUBDOMAIN_RE = re.compile(
    r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
)
_DNS1123_SUBDOMAIN_MAX_LENGTH = 253


def is_valid_dns_subdomain(name: str) -> bool:
    """Reports whether name is a valid DNS-1123 subdomain."""
    return (
        isinstance(name, str)
        and 0 < len(name) <= _DNS1123_SUBDOMAIN_MAX_LENGTH
        and _DNS1123_SUBDOMAIN_RE.fullmatch(name) is not None
    )


def validate_claim_name(name: str) -> None:
    """Validates an explicit SandboxClaim name as a DNS-1123 subdomain."""
    if not is_valid_dns_subdomain(name):
        raise ValueError(
            f"Claim name '{name}' must be a valid DNS-1123 subdomain "
            "(lowercase alphanumerics, '-' and '.', starting and ending with an "
            f"alphanumeric; max {_DNS1123_SUBDOMAIN_MAX_LENGTH} characters)."
        )


def is_already_exists(error: Any) -> bool:
    """Report whether an ApiException is a 409 with Status reason AlreadyExists.

    A 409 can also be a plain write Conflict, such as a ResourceQuota update
    race, where the claim was never created.
    """
    if error.status != 409:
        return False
    try:
        body = json.loads(error.body)
    except (TypeError, ValueError):
        return False
    return isinstance(body, dict) and body.get("reason") == "AlreadyExists"


def claim_warmpool_name(claim: dict[str, Any]) -> str | None:
    """Return a SandboxClaim's ``spec.warmPoolRef.name``, tolerating null fields."""
    return ((claim.get("spec") or {}).get("warmPoolRef") or {}).get("name")


def validate_claim_warmpool(
    claim_name: str, namespace: str, existing_pool: str | None, expected_pool: str
) -> None:
    """Validate that a SandboxClaim references the expected SandboxWarmPool."""
    if existing_pool != expected_pool:
        raise SandboxWarmPoolMismatchError(
            f"SandboxClaim '{claim_name}' in namespace '{namespace}' references "
            f"warm pool '{existing_pool}', not '{expected_pool}'."
        )


def validate_claim_for_adoption(
    claim: dict[str, Any] | None, claim_name: str, namespace: str, warmpool: str
) -> None:
    """Check the pool, deletion state and identity needed for a UID-pinned watch."""
    if claim is None:
        raise SandboxNotFoundError(
            f"SandboxClaim '{claim_name}' disappeared after the create conflict; retry the request."
        )
    metadata = claim.get("metadata") or {}
    if metadata.get("deletionTimestamp"):
        raise ValueError(f"SandboxClaim '{claim_name}' is terminating.")
    validate_claim_warmpool(claim_name, namespace, claim_warmpool_name(claim), warmpool)
    for field in ("uid", "resourceVersion"):
        if not isinstance(metadata.get(field), str) or not metadata[field]:
            raise ValueError(f"SandboxClaim '{claim_name}' is missing metadata.{field}.")
