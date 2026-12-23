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

"""veRL BaseTool implementations backed by agent-sandbox SandboxClaims."""

from __future__ import annotations

import asyncio
from collections import OrderedDict
from collections.abc import Mapping
import dataclasses
from datetime import datetime, timedelta, timezone
import logging
import math
import re
import shlex
from typing import Any
from uuid import uuid4

from k8s_agent_sandbox.models import ExecutionResult, FileEntry

from ._compat import (
    BaseTool,
    OpenAIFunctionParametersSchema,
    OpenAIFunctionPropertySchema,
    OpenAIFunctionSchema,
    OpenAIFunctionToolSchema,
    ToolResponse,
)
from .config import VerlSandboxToolConfig, validate_string_labels
from .session import (
    ClientFactory,
    SandboxSessionManager,
    SessionRecord,
    bind_trajectory_session_id,
    get_bound_trajectory_session_id,
    resolve_trajectory_session_id,
)

logger = logging.getLogger(__name__)

_TRUNCATION_SUFFIX = "\n...[truncated]"
_MAX_TRACKED_INVOCATIONS = 4096
_DETERMINISTIC_REQUEST_ID_RE = re.compile(r"^det-\d+$")
_FENCED_CODE_RE = re.compile(
    r"^\s*```(?:python|py)?\s*\n(.*?)\n```\s*$",
    re.DOTALL | re.IGNORECASE,
)


@dataclasses.dataclass
class _InvocationState:
    """Per-call state bridging ``create()``, ``execute()``, and ``release()``."""

    explicit_instance_id: bool
    create_kwargs: dict[str, Any]
    bound_session_id: str | None = None
    via_agent_loop: bool = False
    checked_out: bool = False
    in_execute: bool = False
    invalid_create_kwargs_type: str | None = None


def _cap_utf8_text(text: str, max_bytes: int) -> tuple[str, bool]:
    """Bound ``text`` (including any truncation marker) to valid UTF-8 of ``<= max_bytes``."""
    encoded = text.encode("utf-8", errors="replace")
    if len(encoded) <= max_bytes:
        return (text if text.isascii() else encoded.decode("utf-8")), False
    suffix_bytes = _TRUNCATION_SUFFIX.encode("utf-8")
    if max_bytes <= len(suffix_bytes):
        return encoded[:max_bytes].decode("utf-8", errors="ignore"), True
    budget = max_bytes - len(suffix_bytes)
    clipped = encoded[:budget].decode("utf-8", errors="ignore")
    return clipped + _TRUNCATION_SUFFIX, True


def _format_execution_result(
    result: ExecutionResult,
    *,
    timeout_s: float,
    max_output_bytes: int,
) -> tuple[str, bool]:
    """Format an ``ExecutionResult`` into bounded text for ``ToolResponse``."""
    parts: list[str] = []
    if result.timed_out:
        parts.append(f"[Command timed out after {timeout_s:g}s (exit code {result.exit_code})]")
    elif result.exit_code != 0:
        parts.append(f"[Exit code: {result.exit_code}]")

    if result.stdout:
        parts.append(result.stdout.rstrip("\n"))
    if result.stderr:
        label = "[stderr]\n" if result.stdout else ""
        parts.append(f"{label}{result.stderr.rstrip(chr(10))}")

    combined = "\n".join(parts) if parts else "[Exit code: 0]"
    return _cap_utf8_text(combined, max_output_bytes)


def _strip_code_fences(code: str) -> str:
    """Strip a single enclosing Markdown fence when a model wraps a Python snippet."""
    match = _FENCED_CODE_RE.match(code)
    if match is not None and "```" not in match.group(1):
        return match.group(1)
    return code


class AgentSandboxBaseTool(BaseTool):
    """Base class for veRL tools executing inside pre-warmed ``SandboxClaim`` pods."""

    def __init__(
        self,
        config: Mapping[str, Any],
        tool_schema: OpenAIFunctionToolSchema | None = None,
        *,
        session_manager: SandboxSessionManager | None = None,
        client_factory: ClientFactory | None = None,
    ) -> None:
        normalized_cfg = dict(config) if isinstance(config, Mapping) else config
        self.sandbox_config = VerlSandboxToolConfig.model_validate(normalized_cfg)
        self._session_manager = session_manager
        self._client_factory = client_factory
        self._invocations: OrderedDict[str, _InvocationState] = OrderedDict()
        super().__init__(normalized_cfg, tool_schema or self.get_openai_tool_schema())

    @property
    def session_manager(self) -> SandboxSessionManager:
        """Return the ``SandboxSessionManager`` backing this tool."""
        if self._session_manager is None:
            self._session_manager = SandboxSessionManager.for_config(
                self.sandbox_config,
                client_factory=self._client_factory,
            )
        return self._session_manager

    async def create(
        self, instance_id: str | None = None, **kwargs: Any
    ) -> tuple[str, ToolResponse]:
        """Record an invocation handle before ``execute()`` resolves the trajectory."""
        explicit = instance_id is not None
        resolved_id = instance_id if instance_id is not None else f"call-{uuid4().hex}"
        raw_create_kwargs = kwargs.get("create_kwargs")
        invalid_ck_type: str | None = None
        if raw_create_kwargs is None:
            create_kwargs: dict[str, Any] = {}
        elif isinstance(raw_create_kwargs, Mapping):
            create_kwargs = dict(raw_create_kwargs)
        else:
            create_kwargs = {}
            invalid_ck_type = type(raw_create_kwargs).__name__
        for passthrough_key in ("session_id", "trajectory_id", "warm_pool_name", "claim_labels", "ttl_s"):
            if passthrough_key in kwargs and passthrough_key not in create_kwargs:
                create_kwargs[passthrough_key] = kwargs[passthrough_key]

        if resolved_id in self._invocations:
            self._invocations.pop(resolved_id, None)
        elif len(self._invocations) >= _MAX_TRACKED_INVOCATIONS:
            evict_key = next(
                (k for k, st in self._invocations.items() if not st.in_execute),
                None,
            )
            if evict_key is not None:
                self._invocations.pop(evict_key, None)

        self._invocations[resolved_id] = _InvocationState(
            explicit_instance_id=explicit,
            create_kwargs=create_kwargs,
            invalid_create_kwargs_type=invalid_ck_type,
        )
        return resolved_id, ToolResponse()

    def _resolve_session_id(
        self,
        instance_id: str,
        state: _InvocationState | None,
        agent_data: Any,
    ) -> str:
        has_agent_loop = agent_data is not None
        if state is not None:
            for key in ("session_id", "trajectory_id"):
                val = state.create_kwargs.get(key)
                if isinstance(val, str) and val:
                    if has_agent_loop and not state.explicit_instance_id:
                        state.via_agent_loop = True
                    bind_trajectory_session_id(agent_data, val)
                    return val
            if state.explicit_instance_id:
                return instance_id

        existing = get_bound_trajectory_session_id(agent_data)
        if existing is not None:
            if state is not None:
                state.via_agent_loop = True
            return existing

        request_id = getattr(agent_data, "request_id", None)
        if isinstance(request_id, str) and request_id:
            if state is not None:
                state.via_agent_loop = True
            # veRL's full_determinism=True sets request_id to "det-<priority>"
            # across trajectories. Bind a per-AgentData unique suffix in a
            # process-local weak map without mutating agent_data.extra_fields
            # (which would desynchronize DataProto.concat keys across workers).
            if _DETERMINISTIC_REQUEST_ID_RE.match(request_id):
                resolved = f"{request_id}-{uuid4().hex[:12]}"
                bind_trajectory_session_id(agent_data, resolved)
                return resolved
            return request_id

        if state is not None and has_agent_loop and not state.explicit_instance_id:
            state.via_agent_loop = True
        return instance_id

    def _clamp_timeout(self, requested: Any) -> float:
        if requested is None:
            return self.sandbox_config.command_timeout_s
        if isinstance(requested, bool):
            raise ValueError("timeout must be a positive number, not a boolean")
        try:
            value = float(requested)
        except (TypeError, ValueError, OverflowError) as exc:
            raise ValueError("timeout must be a finite positive number") from exc
        if not math.isfinite(value) or value <= 0:
            raise ValueError("timeout must be a finite positive number")
        try:
            _ = timedelta(seconds=value)
        except OverflowError as exc:
            raise ValueError("timeout is too large") from exc
        return min(value, self.sandbox_config.max_command_timeout_s)

    @staticmethod
    def _coerce_positive_int(value: Any, field_name: str) -> int | None:
        if value is None:
            return None
        if isinstance(value, bool):
            raise ValueError(f"{field_name} must be an integer, not a boolean")
        if not isinstance(value, int):
            raise ValueError(f"{field_name} must be an integer")
        if value <= 0:
            raise ValueError(f"{field_name} must be positive")
        try:
            _ = datetime.now(timezone.utc) + timedelta(seconds=value)
        except OverflowError as exc:
            raise ValueError(f"{field_name} is too large: {value}") from exc
        return value

    async def execute(
        self, instance_id: str, parameters: Mapping[str, Any], **kwargs: Any
    ) -> tuple[ToolResponse, float, dict[str, Any]]:
        """Execute the tool inside the trajectory's ``SandboxClaim``."""
        if not isinstance(parameters, Mapping):
            bounded_err, _ = _cap_utf8_text(
                f"Sandbox tool '{self.name}' error (TypeError): parameters must be a JSON object",
                self.sandbox_config.max_output_bytes,
            )
            return ToolResponse(text=bounded_err), 0.0, {"error": "TypeError"}
        params_dict = dict(parameters) if not isinstance(parameters, dict) else parameters

        agent_data = kwargs.get("agent_data")
        state = self._invocations.get(instance_id)
        if state is not None:
            state.in_execute = True
        create_kwargs = state.create_kwargs if state is not None else {}
        warm_pool_override = create_kwargs.get("warm_pool_name")
        labels_override = create_kwargs.get("claim_labels")
        ttl_raw = create_kwargs.get("ttl_s")

        try:
            if state is not None and state.invalid_create_kwargs_type is not None:
                raise TypeError(
                    f"create_kwargs must be a mapping, got {state.invalid_create_kwargs_type}"
                )
            ttl_override = self._coerce_positive_int(ttl_raw, "ttl_s")
            if warm_pool_override is not None and (
                not isinstance(warm_pool_override, str) or not warm_pool_override
            ):
                raise ValueError("warm_pool_name must be a non-empty string")
            validated_labels = (
                validate_string_labels(labels_override)
                if labels_override is not None
                else None
            )
            session_id = self._resolve_session_id(instance_id, state, agent_data)
            async with self.session_manager.checkout(
                session_id,
                warm_pool_name=warm_pool_override,
                claim_labels=validated_labels,
                ttl_s=ttl_override,
            ) as record:
                if state is not None:
                    state.bound_session_id = session_id
                    state.checked_out = True
                return await self._execute_in_sandbox(record, params_dict)
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            error_msg = f"Sandbox tool '{self.name}' error ({type(exc).__name__}): {exc}"
            bounded_msg, truncated = _cap_utf8_text(
                error_msg,
                self.sandbox_config.max_output_bytes,
            )
            return (
                ToolResponse(text=bounded_msg),
                0.0,
                {"error": type(exc).__name__, "truncated": truncated},
            )
        finally:
            if state is not None:
                state.in_execute = False

    async def _execute_in_sandbox(
        self,
        record: SessionRecord,
        parameters: dict[str, Any],
    ) -> tuple[ToolResponse, float, dict[str, Any]]:
        raise NotImplementedError

    async def _run_shell_command(
        self,
        record: SessionRecord,
        command: str,
        *,
        timeout_s: float,
        cwd: str | None = None,
        extra_env: dict[str, str] | None = None,
    ) -> ExecutionResult:
        effective_cwd = cwd if cwd is not None else self.sandbox_config.default_cwd
        merged_env = {**self.sandbox_config.default_env, **(extra_env or {})}

        commands = record.sandbox.commands
        if commands is None:
            raise RuntimeError("Sandbox commands interface is unavailable")

        # The legacy python-runtime rejects non-None env/cwd kwargs; fold them
        # into the shell invocation when not connected to sandboxd. Exit immediately
        # on a failed cd so later semicolon-separated statements do not run in
        # the wrong directory.
        if not self.sandbox_config.uses_sandboxd and (effective_cwd or merged_env):
            exports = " ".join(
                f"export {shlex.quote(k)}={shlex.quote(v)};"
                for k, v in merged_env.items()
            )
            cd_prefix = ""
            if effective_cwd:
                safe_cwd = "./-" if effective_cwd == "-" else effective_cwd
                cd_prefix = f"CDPATH='' cd -- {shlex.quote(safe_cwd)} || exit 125; "
            wrapped = f"{exports} {cd_prefix}{command}".strip()
            return await commands.run(
                wrapped,
                timeout=max(60, int(timeout_s) + 15),
                command_timeout=timeout_s,
            )

        return await commands.run(
            command,
            timeout=max(60, int(timeout_s) + 15),
            command_timeout=timeout_s,
            env=merged_env or None,
            cwd=effective_cwd,
        )

    async def calc_reward(self, instance_id: str, **kwargs: Any) -> float:
        """Run ``reward_command`` in the trajectory sandbox when configured."""
        reward_cmd = self.sandbox_config.reward_command
        if not reward_cmd:
            return 0.0

        state = self._invocations.get(instance_id)
        agent_data = kwargs.get("agent_data")
        session_id = (
            state.bound_session_id
            if state is not None and state.bound_session_id is not None
            else self._resolve_session_id(instance_id, state, agent_data)
        )

        try:
            async with self.session_manager.checkout_existing(session_id) as checked_out:
                if checked_out is None:
                    return 0.0
                result = await self._run_shell_command(
                    checked_out,
                    reward_cmd,
                    timeout_s=self.sandbox_config.reward_timeout_s,
                )
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.debug("calc_reward failed for session '%s': %s", session_id, exc)
            return 0.0

        if result.timed_out or result.exit_code != 0:
            return 0.0
        if self.sandbox_config.reward_parse_stdout:
            lines = [line.strip() for line in result.stdout.splitlines() if line.strip()]
            if not lines:
                return 0.0
            try:
                score = float(lines[-1])
            except ValueError:
                return 0.0
            return score if math.isfinite(score) else 0.0
        return 1.0

    async def release(self, instance_id: str, **kwargs: Any) -> None:
        """Release a per-call handle or delete the trajectory's ``SandboxClaim``."""
        force = kwargs.get("force", False)
        if not isinstance(force, bool):
            raise ValueError("'force' must be a boolean when provided")
        state = self._invocations.pop(instance_id, None)

        if state is None:
            # Direct release by trajectory request_id / session_id.
            await self.session_manager.release_session(instance_id, force=force)
            return

        if not state.checked_out and not force:
            return

        session_id = (
            state.bound_session_id
            if state.bound_session_id is not None
            else self._resolve_session_id(instance_id, state, None)
        )
        should_delete = (
            force
            or not self.sandbox_config.reuse_across_turns
            or not state.via_agent_loop
        )
        if should_delete:
            await self.session_manager.release_session(session_id, force=force)

    async def release_session(self, target: Any, *, force: bool = False) -> bool:
        """Explicitly delete the ``SandboxClaim`` for a session ID or ``AgentData``."""
        return await self.session_manager.release_session(
            resolve_trajectory_session_id(target),
            force=force,
        )


class AgentSandboxBashTool(AgentSandboxBaseTool):
    """Execute shell commands inside a trajectory's ``SandboxClaim`` pod."""

    def get_openai_tool_schema(self) -> OpenAIFunctionToolSchema:
        return OpenAIFunctionToolSchema(
            type="function",
            function=OpenAIFunctionSchema(
                name="bash",
                description="Execute a bash command inside the isolated workspace sandbox.",
                parameters=OpenAIFunctionParametersSchema(
                    type="object",
                    properties={
                        "command": OpenAIFunctionPropertySchema(
                            type="string",
                            description="Shell command to execute.",
                        ),
                        "cwd": OpenAIFunctionPropertySchema(
                            type="string",
                            description="Optional working directory relative to or inside the sandbox.",
                        ),
                        "timeout": OpenAIFunctionPropertySchema(
                            type="number",
                            description="Optional command timeout in seconds.",
                        ),
                    },
                    required=["command"],
                ),
            ),
        )

    async def _execute_in_sandbox(
        self,
        record: SessionRecord,
        parameters: dict[str, Any],
    ) -> tuple[ToolResponse, float, dict[str, Any]]:
        command = parameters.get("command")
        if not isinstance(command, str) or not command.strip():
            raise ValueError("'command' must be a non-empty string")
        cwd = parameters.get("cwd")
        if cwd is not None and not isinstance(cwd, str):
            raise ValueError("'cwd' must be a string when provided")

        timeout_s = self._clamp_timeout(parameters.get("timeout"))
        result = await self._run_shell_command(
            record,
            command,
            timeout_s=timeout_s,
            cwd=cwd,
        )
        formatted, truncated = _format_execution_result(
            result,
            timeout_s=timeout_s,
            max_output_bytes=self.sandbox_config.max_output_bytes,
        )
        metrics: dict[str, Any] = {
            "exit_code": result.exit_code,
            "timed_out": result.timed_out,
            "truncated": truncated,
            "claim_name": record.claim_name,
            "sandbox_id": record.sandbox_id,
        }
        return ToolResponse(text=formatted), 0.0, metrics


class AgentSandboxPythonTool(AgentSandboxBaseTool):
    """Execute Python code snippets inside a trajectory's ``SandboxClaim`` pod."""

    def get_openai_tool_schema(self) -> OpenAIFunctionToolSchema:
        return OpenAIFunctionToolSchema(
            type="function",
            function=OpenAIFunctionSchema(
                name="python",
                description="Execute Python code inside the isolated workspace sandbox.",
                parameters=OpenAIFunctionParametersSchema(
                    type="object",
                    properties={
                        "code": OpenAIFunctionPropertySchema(
                            type="string",
                            description="Python source code to execute.",
                        ),
                        "cwd": OpenAIFunctionPropertySchema(
                            type="string",
                            description="Optional working directory inside the sandbox.",
                        ),
                        "timeout": OpenAIFunctionPropertySchema(
                            type="number",
                            description="Optional execution timeout in seconds.",
                        ),
                    },
                    required=["code"],
                ),
            ),
        )

    async def _execute_in_sandbox(
        self,
        record: SessionRecord,
        parameters: dict[str, Any],
    ) -> tuple[ToolResponse, float, dict[str, Any]]:
        raw_code = parameters.get("code")
        if not isinstance(raw_code, str) or not raw_code.strip():
            raise ValueError("'code' must be a non-empty string")
        code = (
            _strip_code_fences(raw_code)
            if self.sandbox_config.strip_markdown_fences
            else raw_code
        )
        cwd = parameters.get("cwd")
        if cwd is not None and not isinstance(cwd, str):
            raise ValueError("'cwd' must be a string when provided")

        timeout_s = self._clamp_timeout(parameters.get("timeout"))
        command = f"{shlex.quote(self.sandbox_config.python_executable)} -c {shlex.quote(code)}"
        result = await self._run_shell_command(
            record,
            command,
            timeout_s=timeout_s,
            cwd=cwd,
        )
        formatted, truncated = _format_execution_result(
            result,
            timeout_s=timeout_s,
            max_output_bytes=self.sandbox_config.max_output_bytes,
        )
        metrics: dict[str, Any] = {
            "exit_code": result.exit_code,
            "timed_out": result.timed_out,
            "truncated": truncated,
            "claim_name": record.claim_name,
            "sandbox_id": record.sandbox_id,
        }
        return ToolResponse(text=formatted), 0.0, metrics


class AgentSandboxFileTool(AgentSandboxBaseTool):
    """Read, write, and list workspace files inside a trajectory's ``SandboxClaim`` pod."""

    def get_openai_tool_schema(self) -> OpenAIFunctionToolSchema:
        return OpenAIFunctionToolSchema(
            type="function",
            function=OpenAIFunctionSchema(
                name="file",
                description="Read, write, or list files in the isolated workspace sandbox.",
                parameters=OpenAIFunctionParametersSchema(
                    type="object",
                    properties={
                        "action": OpenAIFunctionPropertySchema(
                            type="string",
                            enum=["read", "write", "list"],
                            description="Filesystem operation to perform.",
                        ),
                        "path": OpenAIFunctionPropertySchema(
                            type="string",
                            description="Target file or directory path inside the sandbox.",
                        ),
                        "content": OpenAIFunctionPropertySchema(
                            type="string",
                            description="UTF-8 content to write when action is 'write'.",
                        ),
                        "append": OpenAIFunctionPropertySchema(
                            type="boolean",
                            description="Append to an existing file when action is 'write' (sandboxd only).",
                        ),
                    },
                    required=["action", "path"],
                ),
            ),
        )

    async def _execute_in_sandbox(
        self,
        record: SessionRecord,
        parameters: dict[str, Any],
    ) -> tuple[ToolResponse, float, dict[str, Any]]:
        action = parameters.get("action")
        path = parameters.get("path")
        if action not in ("read", "write", "list"):
            raise ValueError("'action' must be one of 'read', 'write', or 'list'")
        if not isinstance(path, str) or not path.strip():
            raise ValueError("'path' must be a non-empty string")

        op_timeout = max(30, int(self.sandbox_config.command_timeout_s))
        base_metrics: dict[str, Any] = {
            "action": action,
            "claim_name": record.claim_name,
            "sandbox_id": record.sandbox_id,
        }

        files = record.sandbox.files
        if files is None:
            raise RuntimeError("Sandbox files interface is unavailable")

        if action == "read":
            raw_bytes = await files.read(path, timeout=op_timeout)
            decoded = raw_bytes.decode("utf-8", errors="replace")
            bounded, truncated = _cap_utf8_text(decoded, self.sandbox_config.max_output_bytes)
            return (
                ToolResponse(text=bounded),
                0.0,
                {**base_metrics, "bytes_read": len(raw_bytes), "truncated": truncated},
            )

        if action == "write":
            content = parameters.get("content")
            if not isinstance(content, str):
                raise ValueError("'content' must be a string when action is 'write'")
            append = parameters.get("append", False)
            if not isinstance(append, bool):
                raise ValueError("'append' must be a boolean when provided")
            encoded_content = content.encode("utf-8")
            await files.write(
                path,
                encoded_content,
                timeout=op_timeout,
                append=append,
            )
            byte_len = len(encoded_content)
            ack, truncated = _cap_utf8_text(
                f"Wrote {byte_len} bytes to {path}.",
                self.sandbox_config.max_output_bytes,
            )
            return (
                ToolResponse(text=ack),
                0.0,
                {**base_metrics, "bytes_written": byte_len, "append": append, "truncated": truncated},
            )

        entries: list[FileEntry] = await files.list(path, timeout=op_timeout)
        lines = [f"{entry.type}\t{entry.size}\t{entry.name}" for entry in entries]
        listing = "\n".join(lines) if lines else "(empty directory)"
        bounded, truncated = _cap_utf8_text(listing, self.sandbox_config.max_output_bytes)
        return (
            ToolResponse(text=bounded),
            0.0,
            {**base_metrics, "entry_count": len(entries), "truncated": truncated},
        )
