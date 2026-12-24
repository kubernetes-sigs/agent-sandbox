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

"""Validated configuration model for veRL Agent Sandbox tools."""

from __future__ import annotations

from collections.abc import Mapping
from datetime import datetime, timedelta, timezone
import hashlib
import re
from typing import Any, Literal
from urllib.parse import urlsplit

from pydantic import (
    BaseModel,
    ConfigDict,
    Field,
    ModelWrapValidatorHandler,
    SecretStr,
    ValidationError,
    field_validator,
    model_validator,
)
from pydantic_core import InitErrorDetails

from k8s_agent_sandbox.models import (
    SandboxConnectionConfig,
    SandboxDirectConnectionConfig,
    SandboxGatewayConnectionConfig,
    SandboxdInClusterConnectionConfig,
    SandboxdPodTunnelConnectionConfig,
    SandboxdRouterTunnelConnectionConfig,
)
from k8s_agent_sandbox.pod_metadata import validate_labels

_DNS_LABEL_PATTERN = r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
_POSIX_ENV_NAME_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")
_BEARER_TOKEN_RE = re.compile(r"^[\x21-\x7e]+$")
_SANDBOXD_MODES = frozenset({
    "in-cluster-pod-ip",
    "in-cluster-service",
    "router-tunnel",
    "pod-tunnel",
})


def validate_string_labels(labels: Any) -> dict[str, str]:
    """Validate that ``labels`` is a ``Mapping[str, str]`` with valid Kubernetes keys and values."""
    if not isinstance(labels, Mapping):
        raise ValueError("claim_labels must be a mapping of string keys and values")
    normalized: dict[str, str] = {}
    for key, value in labels.items():
        if not isinstance(key, str) or not isinstance(value, str):
            raise ValueError("claim_labels keys and values must be strings")
        normalized[key] = value
    if normalized:
        validate_labels(normalized)
    return normalized

ConnectionMode = Literal[
    "in-cluster-pod-ip",
    "in-cluster-service",
    "router-tunnel",
    "pod-tunnel",
    "direct",
    "gateway",
]


class VerlSandboxToolConfig(BaseModel):
    """Configuration parsed from a veRL ``tools[*].config`` mapping.

    Unknown keys fail validation immediately so typos in a veRL YAML file
    surface at worker startup instead of silently falling back to defaults.
    """

    model_config = ConfigDict(extra="forbid", frozen=True, hide_input_in_errors=True)

    # veRL's tool_registry reads config.type ("native") before passing the
    # full config dict to the tool constructor.
    type: Literal["native"] = "native"

    warm_pool_name: str = Field(min_length=1)
    namespace: str = Field(
        default="default",
        min_length=1,
        max_length=63,
        pattern=_DNS_LABEL_PATTERN,
    )
    connection_mode: ConnectionMode = "in-cluster-pod-ip"

    # sandboxd ports (REST filesystem on 8080, gRPC ProcessService on 9090).
    rest_port: int = Field(default=8080, ge=1, le=65535)
    grpc_port: int = Field(default=9090, ge=1, le=65535)

    # Legacy HTTP / Gateway port.
    server_port: int = Field(default=8888, ge=1, le=65535)

    # Router / Direct / Gateway connection settings.
    router_namespace: str = Field(
        default="agent-sandbox-system",
        min_length=1,
        max_length=63,
        pattern=_DNS_LABEL_PATTERN,
    )
    api_url: str | None = None
    gateway_name: str | None = None
    gateway_namespace: str = Field(
        default="default",
        min_length=1,
        max_length=63,
        pattern=_DNS_LABEL_PATTERN,
    )
    gateway_ready_timeout_s: int = Field(default=180, gt=0)
    port_forward_ready_timeout_s: int = Field(default=30, gt=0)

    auth_token: SecretStr | None = Field(default=None, repr=False)
    router_auth_token: SecretStr | None = Field(default=None, repr=False)
    kube_context: str | None = None

    # Claim lifecycle and session reuse bounds.
    ttl_s: int = Field(default=1800, gt=0)
    idle_ttl_s: float | None = Field(default=None, gt=0, allow_inf_nan=False)
    max_active_sessions: int | None = Field(default=None, gt=0)
    ready_timeout_s: int = Field(default=180, gt=0)
    reuse_across_turns: bool = True
    claim_labels: dict[str, str] = Field(default_factory=dict)

    # Execution limits and defaults.
    command_timeout_s: float = Field(default=30.0, gt=0, allow_inf_nan=False)
    max_command_timeout_s: float = Field(default=300.0, gt=0, allow_inf_nan=False)
    max_output_bytes: int = Field(default=65536, gt=0)
    max_file_read_bytes: int = Field(default=4 * 1024 * 1024, gt=0)
    default_cwd: str | None = None
    default_env: dict[str, str] = Field(default_factory=dict)

    # Python tool and reward verification hooks.
    python_executable: str = Field(default="python3", min_length=1)
    strip_markdown_fences: bool = True
    reward_command: str | None = None
    reward_timeout_s: float = Field(default=60.0, gt=0, allow_inf_nan=False)
    reward_parse_stdout: bool = False

    @field_validator("claim_labels", mode="before")
    @classmethod
    def _validate_claim_labels(cls, labels: Any) -> dict[str, str]:
        if labels is None:
            return {}
        return validate_string_labels(labels)

    @field_validator("default_env", mode="before")
    @classmethod
    def _validate_default_env(cls, env: Any) -> dict[str, str]:
        if env is None:
            return {}
        if not isinstance(env, Mapping):
            raise ValueError("default_env must be a mapping of string keys and values")
        normalized: dict[str, str] = {}
        for name, value in env.items():
            if not isinstance(name, str) or not isinstance(value, str):
                raise ValueError("default_env keys and values must be strings")
            if not _POSIX_ENV_NAME_RE.fullmatch(name):
                raise ValueError(
                    f"Invalid environment variable name {name!r}: must match ^[A-Za-z_][A-Za-z0-9_]*$"
                )
            if "\x00" in value:
                raise ValueError(
                    f"Invalid environment variable {name!r}: value must not contain NUL bytes"
                )
            normalized[name] = value
        return normalized

    @model_validator(mode="after")
    def _validate_mode_constraints(self) -> VerlSandboxToolConfig:
        if self.max_command_timeout_s < self.command_timeout_s:
            raise ValueError("max_command_timeout_s must be >= command_timeout_s")
        if self.max_file_read_bytes < self.max_output_bytes:
            raise ValueError("max_file_read_bytes must be >= max_output_bytes")
        try:
            _ = datetime.now(timezone.utc) + timedelta(seconds=self.ttl_s)
            for timeout_field, timeout_val in (
                ("idle_ttl_s", self.idle_ttl_s),
                ("command_timeout_s", self.command_timeout_s),
                ("max_command_timeout_s", self.max_command_timeout_s),
                ("reward_timeout_s", self.reward_timeout_s),
            ):
                if timeout_val is not None:
                    _ = timedelta(seconds=timeout_val)
        except OverflowError as exc:
            raise ValueError(f"timeout or ttl value is too large: {exc}") from exc
        if self.connection_mode in _SANDBOXD_MODES and self.rest_port == self.grpc_port:
            raise ValueError("rest_port and grpc_port must be different for sandboxd modes")
        if self.connection_mode not in _SANDBOXD_MODES and self.auth_token is not None:
            raise ValueError("auth_token is only supported in sandboxd connection modes")
        if self.connection_mode not in ("router-tunnel", "direct") and self.router_auth_token is not None:
            raise ValueError(
                "router_auth_token is only supported when connection_mode is 'router-tunnel' or 'direct'"
            )
        if self.connection_mode != "direct" and self.api_url is not None:
            raise ValueError("api_url is only supported when connection_mode is 'direct'")
        if self.connection_mode == "direct":
            if not self.api_url:
                raise ValueError("api_url is required when connection_mode is 'direct'")
            if any(
                ch.isspace() or ord(ch) < 0x20 or ord(ch) == 0x7F
                for ch in self.api_url
            ):
                raise ValueError("api_url must not contain whitespace or control characters")
            parsed_url = urlsplit(self.api_url)
            try:
                url_port = parsed_url.port
            except ValueError as exc:
                raise ValueError("api_url has an invalid port") from exc
            if url_port is not None and url_port < 1:
                raise ValueError("api_url port must be >= 1")
            if parsed_url.scheme not in ("http", "https") or not parsed_url.hostname:
                raise ValueError("api_url must be a valid http:// or https:// URL")
            if parsed_url.username is not None or parsed_url.password is not None:
                raise ValueError(
                    "api_url must not embed userinfo credentials; use router_auth_token instead"
                )
            if self.router_auth_token is not None and not _BEARER_TOKEN_RE.fullmatch(
                self.router_auth_token.get_secret_value()
            ):
                raise ValueError("router_auth_token must be non-empty printable ASCII with no spaces")
        if self.connection_mode == "gateway" and not self.gateway_name:
            raise ValueError("gateway_name is required when connection_mode is 'gateway'")
        # Eagerly validate the underlying SDK connection config (including token format).
        _ = self.build_connection_config()
        return self

    @model_validator(mode="wrap")
    @classmethod
    def _redact_validation_errors(
        cls,
        value: Any,
        handler: ModelWrapValidatorHandler[VerlSandboxToolConfig],
    ) -> VerlSandboxToolConfig:
        if isinstance(value, Mapping) and not isinstance(value, dict):
            value = dict(value)
        try:
            return handler(value)
        except ValidationError as error:
            # Declared after mode="after" so Pydantic wraps outer model validators too,
            # stripping raw input dicts from structured error.errors() payloads.
            details = [
                InitErrorDetails(
                    type=item["type"],
                    loc=item["loc"],
                    input=None,
                    ctx=item.get("ctx", {}),
                )
                for item in error.errors(include_input=False, include_url=False)
            ]
            raise ValidationError.from_exception_data(
                cls.__name__,
                details,
                hide_input=True,
            ) from None

    @property
    def uses_sandboxd(self) -> bool:
        """Return whether the selected connection mode speaks to sandboxd."""
        return self.connection_mode in _SANDBOXD_MODES

    def build_connection_config(self) -> SandboxConnectionConfig:
        """Construct the Python SDK ``SandboxConnectionConfig`` for this tool."""
        if self.connection_mode in ("in-cluster-pod-ip", "in-cluster-service"):
            return SandboxdInClusterConnectionConfig(
                mode=self.connection_mode,
                rest_port=self.rest_port,
                grpc_port=self.grpc_port,
                auth_token=self.auth_token,
            )
        if self.connection_mode == "router-tunnel":
            return SandboxdRouterTunnelConnectionConfig(
                router_namespace=self.router_namespace,
                rest_port=self.rest_port,
                grpc_port=self.grpc_port,
                auth_token=self.auth_token,
                router_auth_token=self.router_auth_token,
                port_forward_ready_timeout=self.port_forward_ready_timeout_s,
            )
        if self.connection_mode == "pod-tunnel":
            return SandboxdPodTunnelConnectionConfig(
                rest_port=self.rest_port,
                grpc_port=self.grpc_port,
                auth_token=self.auth_token,
                port_forward_ready_timeout=self.port_forward_ready_timeout_s,
            )
        if self.connection_mode == "direct":
            assert self.api_url is not None
            headers: dict[str, str] = {}
            if self.router_auth_token is not None:
                headers["Authorization"] = f"Bearer {self.router_auth_token.get_secret_value()}"
            return SandboxDirectConnectionConfig(
                api_url=self.api_url,
                server_port=self.server_port,
                extra_headers=headers,
            )
        assert self.gateway_name is not None
        return SandboxGatewayConnectionConfig(
            gateway_name=self.gateway_name,
            gateway_namespace=self.gateway_namespace,
            gateway_ready_timeout=self.gateway_ready_timeout_s,
            server_port=self.server_port,
        )

    def pool_cache_key(self) -> tuple[Any, ...]:
        """Return a key identifying tools that can share one session manager.

        Secrets are hashed so plaintext tokens are never stored in dictionary keys.
        Manager-level lifecycle and download limits are included so tools with
        different session management policies do not silently shadow one another.
        """
        auth_digest = (
            hashlib.sha256(self.auth_token.get_secret_value().encode("utf-8")).hexdigest()
            if self.auth_token is not None
            else None
        )
        router_auth_digest = (
            hashlib.sha256(self.router_auth_token.get_secret_value().encode("utf-8")).hexdigest()
            if self.router_auth_token is not None
            else None
        )
        return (
            self.namespace,
            self.warm_pool_name,
            self.connection_mode,
            self.rest_port,
            self.grpc_port,
            self.server_port,
            self.router_namespace,
            self.api_url,
            self.gateway_name,
            self.gateway_namespace,
            self.gateway_ready_timeout_s,
            self.port_forward_ready_timeout_s,
            self.kube_context,
            self.ttl_s,
            self.idle_ttl_s,
            self.max_active_sessions,
            self.ready_timeout_s,
            self.max_file_read_bytes,
            tuple(sorted(self.claim_labels.items())),
            auth_digest,
            router_auth_digest,
        )
