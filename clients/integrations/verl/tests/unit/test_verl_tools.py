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

"""Unit tests for k8s_agent_sandbox_verl."""

from __future__ import annotations

import asyncio
import dataclasses
from datetime import datetime, timezone
from pathlib import Path
import subprocess
import sys
from typing import Any, Literal

from pydantic import ValidationError
import pytest
import yaml

from k8s_agent_sandbox.exceptions import (
    SandboxClaimFailedError,
    SandboxNotFoundError,
    SandboxRequestError,
    SandboxResponseTooLargeError,
)
from k8s_agent_sandbox.files.async_filesystem import AsyncFilesystem
from k8s_agent_sandbox.models import (
    ExecutionResult,
    FileEntry,
    SandboxDirectConnectionConfig,
    SandboxFileConfig,
    SandboxGatewayConnectionConfig,
    SandboxdInClusterConnectionConfig,
    SandboxdPodTunnelConnectionConfig,
    SandboxdRouterTunnelConnectionConfig,
)
from k8s_agent_sandbox_verl import (
    MANAGED_BY_LABEL_KEY,
    MANAGED_BY_LABEL_VALUE,
    SESSION_HASH_LABEL_KEY,
    AgentSandboxBashTool,
    AgentSandboxFileTool,
    AgentSandboxPythonTool,
    SandboxSessionManager,
    ToolResponse,
    VerlSandboxToolConfig,
)


@dataclasses.dataclass
class FakeAgentData:
    """Stand-in for ``verl.experimental.agent_loop.tool_agent_loop.AgentData``."""

    request_id: str
    extra_fields: dict[str, Any] = dataclasses.field(default_factory=dict)


class LocalProcessCommands:
    """Executes real local shell commands inside a per-claim temporary directory."""

    def __init__(self, root: Path, *, allow_process_options: bool = True) -> None:
        self._root = root
        self._allow_process_options = allow_process_options
        self.calls: list[dict[str, Any]] = []

    async def run(
        self,
        command: str,
        timeout: int = 60,
        command_timeout: float | None = None,
        *,
        env: dict[str, str] | None = None,
        cwd: str | None = None,
    ) -> ExecutionResult:
        if not self._allow_process_options and (env is not None or cwd is not None):
            raise NotImplementedError("legacy runtime does not accept env or cwd")
        self.calls.append({
            "command": command,
            "timeout": timeout,
            "command_timeout": command_timeout,
            "env": env,
            "cwd": cwd,
        })
        workdir = self._root
        if cwd:
            candidate = Path(cwd)
            workdir = candidate if candidate.is_absolute() else (self._root / candidate)
            workdir.mkdir(parents=True, exist_ok=True)

        merged_env = {"PATH": "/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin"}
        if env:
            merged_env.update(env)

        proc = await asyncio.create_subprocess_shell(
            command,
            cwd=str(workdir),
            env=merged_env,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
        )
        effective_limit = command_timeout if command_timeout is not None else float(timeout)
        try:
            stdout_b, stderr_b = await asyncio.wait_for(proc.communicate(), timeout=effective_limit)
            return ExecutionResult(
                stdout=stdout_b.decode("utf-8", errors="replace"),
                stderr=stderr_b.decode("utf-8", errors="replace"),
                exit_code=proc.returncode if proc.returncode is not None else 0,
                timed_out=False,
            )
        except TimeoutError:
            proc.kill()
            stdout_b, stderr_b = await proc.communicate()
            return ExecutionResult(
                stdout=stdout_b.decode("utf-8", errors="replace"),
                stderr=stderr_b.decode("utf-8", errors="replace"),
                exit_code=124,
                timed_out=True,
            )


class LocalDirectoryFiles:
    """Performs real confined file operations inside a per-claim temporary directory."""

    def __init__(self, root: Path, *, max_download_size: int | None = None) -> None:
        self._root = root.resolve()
        self._max_download_size = max_download_size

    def _resolve(self, path: str) -> Path:
        raw = Path(path)
        candidate = (self._root / raw.relative_to("/")) if raw.is_absolute() else (self._root / raw)
        resolved = candidate.resolve()
        if resolved != self._root and self._root not in resolved.parents:
            raise ValueError(f"path escapes sandbox root: {path}")
        return resolved

    async def write(
        self,
        path: str,
        content: bytes | str,
        timeout: int = 60,
        allow_unsafe_paths: bool = False,
        append: bool = False,
        create_only: bool = False,
    ) -> None:
        del timeout, allow_unsafe_paths, create_only
        target = self._resolve(path)
        target.parent.mkdir(parents=True, exist_ok=True)
        data = content.encode("utf-8") if isinstance(content, str) else content
        if append and target.exists():
            target.write_bytes(target.read_bytes() + data)
        else:
            target.write_bytes(data)

    async def read(
        self,
        path: str,
        timeout: int = 60,
        allow_unsafe_paths: bool = False,
    ) -> bytes:
        del timeout, allow_unsafe_paths
        target = self._resolve(path)
        if not target.is_file():
            raise SandboxRequestError(f"File not found: {path}", status_code=404)
        raw = target.read_bytes()
        if self._max_download_size is not None and len(raw) > self._max_download_size:
            raise SandboxResponseTooLargeError(
                f"File size {len(raw)} exceeds limit of {self._max_download_size} bytes."
            )
        return raw

    async def list(self, path: str = ".", timeout: int = 60) -> list[FileEntry]:
        del timeout
        target = self._resolve(path)
        if not target.is_dir():
            raise SandboxRequestError(f"Directory not found: {path}", status_code=404)
        entries: list[FileEntry] = []
        for child in sorted(target.iterdir(), key=lambda p: p.name):
            stat = child.stat()
            entries.append(
                FileEntry(
                    name=child.name,
                    size=stat.st_size,
                    type="directory" if child.is_dir() else "file",
                    modified=datetime.fromtimestamp(stat.st_mtime, tz=timezone.utc),
                )
            )
        return entries


class FakeAsyncSandbox:
    """In-process ``AsyncSandbox`` stand-in backed by a real temporary directory."""

    def __init__(
        self,
        *,
        claim_name: str,
        sandbox_id: str,
        namespace: str,
        root: Path,
        allow_process_options: bool = True,
    ) -> None:
        self.claim_name: str | None = claim_name
        self.sandbox_id = sandbox_id
        self.namespace = namespace
        self.root = root
        self._commands = LocalProcessCommands(root, allow_process_options=allow_process_options)
        self._files = LocalDirectoryFiles(root)
        self.k8s_status: tuple[str, str] = ("SandboxReady", "")

    @property
    def commands(self) -> LocalProcessCommands:
        return self._commands

    @property
    def files(self) -> LocalDirectoryFiles:
        return self._files

    async def status(self) -> tuple[str, str]:
        return self.k8s_status


class FakeAsyncSandboxClient:
    """Records ``create_sandbox`` and ``delete_sandbox`` calls and spawns local workspaces."""

    def __init__(
        self,
        base_dir: Path,
        *,
        create_delay_s: float = 0.0,
        allow_process_options: bool = True,
        fail_create: Exception | None = None,
    ) -> None:
        self._base_dir = base_dir
        self._create_delay_s = create_delay_s
        self._allow_process_options = allow_process_options
        self.fail_create = fail_create
        self.created: list[dict[str, Any]] = []
        self.deleted: list[tuple[str, str]] = []
        self.closed = False
        self._counter = 0
        self.sandboxes: dict[str, FakeAsyncSandbox] = {}

    async def create_sandbox(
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
    ) -> FakeAsyncSandbox:
        if self._create_delay_s > 0:
            await asyncio.sleep(self._create_delay_s)
        if self.fail_create is not None:
            raise self.fail_create
        self._counter += 1
        resolved_claim = claim_name or f"sandbox-claim-{self._counter:04d}"
        sandbox_id = f"{warmpool}-pod-{self._counter:04d}"
        root = self._base_dir / resolved_claim
        root.mkdir(parents=True, exist_ok=True)
        handle = FakeAsyncSandbox(
            claim_name=resolved_claim,
            sandbox_id=sandbox_id,
            namespace=namespace,
            root=root,
            allow_process_options=self._allow_process_options,
        )
        self.sandboxes[resolved_claim] = handle
        self.created.append({
            "claim_name": resolved_claim,
            "sandbox_id": sandbox_id,
            "warmpool": warmpool,
            "namespace": namespace,
            "sandbox_ready_timeout": sandbox_ready_timeout,
            "labels": dict(labels or {}),
            "adopt_existing": adopt_existing,
            "shutdown_after_seconds": shutdown_after_seconds,
            "shutdown_policy": shutdown_policy,
        })
        return handle

    async def delete_sandbox(self, claim_name: str, namespace: str = "default") -> None:
        if claim_name not in self.sandboxes:
            raise SandboxNotFoundError(f"Claim {claim_name} already deleted")
        self.sandboxes.pop(claim_name, None)
        self.deleted.append((namespace, claim_name))

    async def close(self) -> None:
        self.closed = True


async def _simulate_agent_loop_call(
    tool: Any,
    parameters: dict[str, Any],
    agent_data: FakeAgentData,
    create_kwargs: dict[str, Any] | None = None,
) -> tuple[ToolResponse, float, dict[str, Any]]:
    """Mirror ``ToolAgentLoop._call_tool``'s exact create -> execute -> release sequence."""
    instance_id, _ = await tool.create(create_kwargs=create_kwargs or {})
    try:
        return await tool.execute(instance_id, parameters, agent_data=agent_data)
    finally:
        await tool.release(instance_id)


@pytest.fixture(autouse=True)
async def _cleanup_shared_managers() -> Any:
    yield
    await SandboxSessionManager.close_all_shared()


def test_mypy_strict_passes() -> None:
    package_root = Path(__file__).resolve().parents[2]
    result = subprocess.run(
        [
            sys.executable,
            "-m",
            "mypy",
            "--config-file",
            str(package_root / "pyproject.toml"),
            str(package_root / "k8s_agent_sandbox_verl"),
        ],
        capture_output=True,
        text=True,
        check=False,
    )
    assert result.returncode == 0, f"mypy failed:\n{result.stdout}\n{result.stderr}"


def test_config_connection_modes_and_validation() -> None:
    pod_ip_cfg = VerlSandboxToolConfig(warm_pool_name="pool-a")
    conn = pod_ip_cfg.build_connection_config()
    assert isinstance(conn, SandboxdInClusterConnectionConfig)
    assert conn.mode == "in-cluster-pod-ip"

    svc_cfg = VerlSandboxToolConfig(
        warm_pool_name="pool-a",
        connection_mode="in-cluster-service",
        rest_port=18080,
        grpc_port=19090,
    )
    svc_conn = svc_cfg.build_connection_config()
    assert isinstance(svc_conn, SandboxdInClusterConnectionConfig)
    assert svc_conn.mode == "in-cluster-service"
    assert svc_conn.rest_port == 18080

    router_cfg = VerlSandboxToolConfig(
        warm_pool_name="pool-a",
        connection_mode="router-tunnel",
        auth_token="sandbox-secret",
        router_auth_token="router-secret",
    )
    assert "sandbox-secret" not in repr(router_cfg)
    assert "router-secret" not in repr(router_cfg)
    assert "sandbox-secret" not in repr(router_cfg.pool_cache_key())
    assert "router-secret" not in repr(router_cfg.pool_cache_key())
    router_conn = router_cfg.build_connection_config()
    assert isinstance(router_conn, SandboxdRouterTunnelConnectionConfig)

    # Manager-level fields must differentiate pool_cache_key() while tool-only fields share it.
    cfg_ttl_a = VerlSandboxToolConfig(warm_pool_name="pool-a", idle_ttl_s=30.0)
    cfg_ttl_b = VerlSandboxToolConfig(warm_pool_name="pool-a", idle_ttl_s=60.0)
    cfg_cmd_b = VerlSandboxToolConfig(warm_pool_name="pool-a", idle_ttl_s=30.0, command_timeout_s=10.0)
    assert cfg_ttl_a.pool_cache_key() != cfg_ttl_b.pool_cache_key()
    assert cfg_ttl_a.pool_cache_key() == cfg_cmd_b.pool_cache_key()

    pod_tunnel_cfg = VerlSandboxToolConfig(
        warm_pool_name="pool-a",
        connection_mode="pod-tunnel",
    )
    assert isinstance(pod_tunnel_cfg.build_connection_config(), SandboxdPodTunnelConnectionConfig)

    direct_cfg = VerlSandboxToolConfig(
        warm_pool_name="pool-a",
        connection_mode="direct",
        api_url="http://router.example.internal:8080",
        router_auth_token="tok-123",
    )
    direct_conn = direct_cfg.build_connection_config()
    assert isinstance(direct_conn, SandboxDirectConnectionConfig)
    assert direct_conn.extra_headers["Authorization"] == "Bearer tok-123"

    gw_cfg = VerlSandboxToolConfig(
        warm_pool_name="pool-a",
        connection_mode="gateway",
        gateway_name="sandbox-gw",
    )
    assert isinstance(gw_cfg.build_connection_config(), SandboxGatewayConnectionConfig)

    with pytest.raises(ValidationError):
        VerlSandboxToolConfig(warm_pool_name="pool-a", unknown_key=True)  # type: ignore[call-arg]

    with pytest.raises(ValidationError):
        VerlSandboxToolConfig(warm_pool_name="pool-a", rest_port=8080, grpc_port=8080)

    with pytest.raises(ValidationError):
        VerlSandboxToolConfig(warm_pool_name="pool-a", connection_mode="direct")

    with pytest.raises(ValidationError):
        VerlSandboxToolConfig(warm_pool_name="pool-a", connection_mode="gateway")

    with pytest.raises(ValidationError):
        VerlSandboxToolConfig(
            warm_pool_name="pool-a",
            command_timeout_s=60.0,
            max_command_timeout_s=10.0,
        )

    with pytest.raises(ValidationError):
        VerlSandboxToolConfig(
            warm_pool_name="pool-a",
            claim_labels={"invalid label key/with spaces": "x"},
        )

    with pytest.raises(ValidationError):
        VerlSandboxToolConfig(
            warm_pool_name="pool-a",
            default_env={"BAD-ENV-NAME": "1"},
        )

    with pytest.raises(ValidationError):
        VerlSandboxToolConfig(
            warm_pool_name="pool-a",
            max_output_bytes=1024,
            max_file_read_bytes=512,
        )

    for inf_field in ("idle_ttl_s", "command_timeout_s", "max_command_timeout_s", "reward_timeout_s"):
        with pytest.raises(ValidationError):
            VerlSandboxToolConfig(
                warm_pool_name="pool-a",
                **{inf_field: float("inf")},  # type: ignore[arg-type]
            )


def test_bundled_yaml_configs_load_cleanly() -> None:
    package_root = Path(__file__).resolve().parents[2]
    template_yaml = yaml.safe_load((package_root / "configs" / "sandbox-template.yaml").read_text())
    warmpool_yaml = yaml.safe_load((package_root / "configs" / "warmpool.yaml").read_text())
    assert template_yaml["kind"] == "SandboxTemplate"
    assert warmpool_yaml["spec"]["sandboxTemplateRef"]["name"] == template_yaml["metadata"]["name"]

    tools_yaml = yaml.safe_load((package_root / "configs" / "verl-tools.yaml").read_text())
    assert len(tools_yaml["tools"]) == 2

    classes = {
        "k8s_agent_sandbox_verl.AgentSandboxBashTool": AgentSandboxBashTool,
        "k8s_agent_sandbox_verl.AgentSandboxPythonTool": AgentSandboxPythonTool,
        "k8s_agent_sandbox_verl.AgentSandboxFileTool": AgentSandboxFileTool,
    }
    names = []
    for entry in tools_yaml["tools"]:
        cls = classes[entry["class_name"]]
        tool = cls(config=entry["config"])
        names.append(tool.name)
    assert names == ["bash", "file"]


async def test_multiturn_cross_tool_sharing_via_shared_manager(tmp_path: Path) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    common_cfg = {
        "type": "native",
        "warm_pool_name": "verl-pool",
        "namespace": "rl-train",
        "ttl_s": 900,
        "python_executable": sys.executable,
    }
    bash_tool = AgentSandboxBashTool(common_cfg, client_factory=factory)
    py_tool = AgentSandboxPythonTool(common_cfg, client_factory=factory)
    file_tool = AgentSandboxFileTool(common_cfg, client_factory=factory)

    # All three tools share the same loop-scoped SandboxSessionManager automatically.
    assert bash_tool.session_manager is py_tool.session_manager
    assert py_tool.session_manager is file_tool.session_manager

    long_request_id = "rollout-step-42/sample-0007:" + ("x" * 90)
    agent_data = FakeAgentData(request_id=long_request_id)

    # Turn 1: Bash creates a Python module inside the sandbox.
    resp1, _, metrics1 = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "printf 'VALUE = 21\\n' > helper.py && echo created"},
        agent_data,
    )
    assert resp1.text == "created"
    assert metrics1["exit_code"] == 0
    assert len(fake_client.created) == 1
    assert len(fake_client.deleted) == 0

    created_meta = fake_client.created[0]
    assert created_meta["warmpool"] == "verl-pool"
    assert created_meta["namespace"] == "rl-train"
    assert created_meta["shutdown_after_seconds"] == 900
    assert created_meta["shutdown_policy"] == "Delete"
    assert created_meta["labels"][MANAGED_BY_LABEL_KEY] == MANAGED_BY_LABEL_VALUE
    assert len(created_meta["labels"][SESSION_HASH_LABEL_KEY]) == 16

    # Turn 2: Python tool (wrapped in Markdown fences) imports helper.py and writes result.txt.
    fenced_code = "```python\nimport helper\nopen('result.txt', 'w').write(str(helper.VALUE * 2))\nprint('computed')\n```"
    resp2, _, metrics2 = await _simulate_agent_loop_call(
        py_tool,
        {"code": fenced_code},
        agent_data,
    )
    assert resp2.text == "computed"
    assert metrics2["claim_name"] == metrics1["claim_name"]
    assert len(fake_client.created) == 1

    # Turn 3: File tool appends, lists, and reads result.txt from the same sandbox.
    await _simulate_agent_loop_call(
        file_tool,
        {"action": "write", "path": "result.txt", "content": "!", "append": True},
        agent_data,
    )
    list_resp, _, list_metrics = await _simulate_agent_loop_call(
        file_tool,
        {"action": "list", "path": "."},
        agent_data,
    )
    assert list_metrics["entry_count"] >= 2
    assert "helper.py" in (list_resp.text or "")
    assert "result.txt" in (list_resp.text or "")

    read_resp, _, _ = await _simulate_agent_loop_call(
        file_tool,
        {"action": "read", "path": "result.txt"},
        agent_data,
    )
    assert read_resp.text == "42!"
    assert len(fake_client.created) == 1
    assert len(fake_client.deleted) == 0

    # End of trajectory: release once, verify idempotency on repeat.
    released = await SandboxSessionManager.release_request(long_request_id)
    assert released == 1
    assert fake_client.deleted == [("rl-train", "sandbox-claim-0001")]
    assert await SandboxSessionManager.release_request(long_request_id) == 0


async def test_parallel_tool_calls_coalesce_and_isolate_trajectories(tmp_path: Path) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path, create_delay_s=0.05)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    cfg = VerlSandboxToolConfig(warm_pool_name="verl-pool")
    manager = SandboxSessionManager(cfg, client_factory=factory)
    bash_tool = AgentSandboxBashTool({"warm_pool_name": "verl-pool"}, session_manager=manager)

    traj_a = FakeAgentData(request_id="traj-a")
    traj_b = FakeAgentData(request_id="traj-b")

    results = await asyncio.gather(
        _simulate_agent_loop_call(bash_tool, {"command": "echo a1 > a1.txt && echo ok1"}, traj_a),
        _simulate_agent_loop_call(bash_tool, {"command": "echo a2 > a2.txt && echo ok2"}, traj_a),
        _simulate_agent_loop_call(bash_tool, {"command": "echo a3 > a3.txt && echo ok3"}, traj_a),
        _simulate_agent_loop_call(bash_tool, {"command": "echo b1 > b1.txt && echo okb"}, traj_b),
    )

    claims_a = {results[0][2]["claim_name"], results[1][2]["claim_name"], results[2][2]["claim_name"]}
    claim_b = results[3][2]["claim_name"]
    assert len(claims_a) == 1
    assert claim_b not in claims_a
    assert len(fake_client.created) == 2

    # Verify trajectory B cannot see trajectory A's files.
    check_b, _, check_b_metrics = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "test ! -f a1.txt && test -f b1.txt && echo isolated"},
        traj_b,
    )
    assert check_b_metrics["exit_code"] == 0
    assert check_b.text == "isolated"

    await manager.close()
    assert len(fake_client.deleted) == 2
    assert fake_client.closed is True


async def test_direct_lifecycle_and_stateless_modes_release_immediately(tmp_path: Path) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    manager = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool"),
        client_factory=factory,
    )
    bash_tool = AgentSandboxBashTool({"warm_pool_name": "verl-pool"}, session_manager=manager)

    # Direct BaseTool caller without agent_data: release(iid) deletes the claim immediately.
    iid, _ = await bash_tool.create(instance_id="manual-1")
    resp, _, _ = await bash_tool.execute(iid, {"command": "echo direct"})
    assert resp.text == "direct"
    assert len(fake_client.deleted) == 0
    await bash_tool.release(iid)
    assert len(fake_client.deleted) == 1

    # Stateless single-turn config (reuse_across_turns=False) deletes after each AgentLoop call.
    stateless_mgr = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool", reuse_across_turns=False),
        client_factory=factory,
    )
    stateless_tool = AgentSandboxBashTool(
        {"warm_pool_name": "verl-pool", "reuse_across_turns": False},
        session_manager=stateless_mgr,
    )
    await _simulate_agent_loop_call(
        stateless_tool,
        {"command": "echo one-shot"},
        FakeAgentData(request_id="req-stateless"),
    )
    assert len(fake_client.deleted) == 2


async def test_timeout_truncation_and_batch_safe_errors(tmp_path: Path) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    cfg_dict = {
        "warm_pool_name": "verl-pool",
        "command_timeout_s": 5.0,
        "max_command_timeout_s": 10.0,
        "max_output_bytes": 48,
        "python_executable": sys.executable,
    }
    manager = SandboxSessionManager(VerlSandboxToolConfig.model_validate(cfg_dict), client_factory=factory)
    bash_tool = AgentSandboxBashTool(cfg_dict, session_manager=manager)
    py_tool = AgentSandboxPythonTool(cfg_dict, session_manager=manager)
    file_tool = AgentSandboxFileTool(cfg_dict, session_manager=manager)
    agent = FakeAgentData(request_id="req-safety")

    # 1. Command timeout returns structured ToolResponse with exit code 124 and keeps session usable.
    timeout_resp, _, timeout_metrics = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "sleep 5", "timeout": 0.15},
        agent,
    )
    assert timeout_metrics["timed_out"] is True
    assert timeout_metrics["exit_code"] == 124
    assert "Command timed out" in (timeout_resp.text or "")

    # 2. Multi-byte UTF-8 output exceeding max_output_bytes truncates within total byte budget.
    utf8_resp, _, utf8_metrics = await _simulate_agent_loop_call(
        py_tool,
        {"code": "print('∑∏∫√' * 30)"},
        agent,
    )
    assert utf8_metrics["truncated"] is True
    assert (utf8_resp.text or "").endswith("...[truncated]")
    assert "\ufffd" not in (utf8_resp.text or "")
    assert len((utf8_resp.text or "").encode("utf-8")) <= 48

    # 3. Error messages and file write acknowledgements also obey max_output_bytes=48.
    long_bad_path = "../" + ("x" * 500)
    long_err_resp, _, long_err_m = await _simulate_agent_loop_call(
        file_tool,
        {"action": "read", "path": long_bad_path},
        agent,
    )
    assert long_err_m["error"] == "ValueError"
    assert long_err_m["truncated"] is True
    assert len((long_err_resp.text or "").encode("utf-8")) <= 48

    long_ok_path = "dir/" + ("a" * 80) + ".txt"
    write_ack_resp, _, write_ack_m = await _simulate_agent_loop_call(
        file_tool,
        {"action": "write", "path": long_ok_path, "content": "ok"},
        agent,
    )
    assert write_ack_m["truncated"] is True
    assert len((write_ack_resp.text or "").encode("utf-8")) <= 48

    # 3. Path traversal and missing file return ToolResponse errors without crashing the batch.
    traversal_resp, _, traversal_metrics = await _simulate_agent_loop_call(
        file_tool,
        {"action": "read", "path": "../../etc/passwd"},
        agent,
    )
    assert traversal_metrics["error"] == "ValueError"
    assert "Sandbox tool 'file' error" in (traversal_resp.text or "")

    missing_resp, _, missing_metrics = await _simulate_agent_loop_call(
        file_tool,
        {"action": "read", "path": "nonexistent.txt"},
        agent,
    )
    assert missing_metrics["error"] == "SandboxRequestError"
    assert missing_metrics["truncated"] is True
    assert len((missing_resp.text or "").encode("utf-8")) <= 48

    full_file_tool = AgentSandboxFileTool({"warm_pool_name": "verl-pool"}, session_manager=manager)
    full_missing_resp, _, full_missing_m = await _simulate_agent_loop_call(
        full_file_tool,
        {"action": "read", "path": "nonexistent.txt"},
        agent,
    )
    assert full_missing_m["error"] == "SandboxRequestError"
    assert "404" in (full_missing_resp.text or "") or "File not found" in (full_missing_resp.text or "")

    # 4. Claim creation failure surfaces as ToolResponse and leaves no leaked session record.
    failing_client = FakeAsyncSandboxClient(
        tmp_path,
        fail_create=SandboxClaimFailedError("SandboxWarmPool quota exceeded"),
    )

    async def failing_factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return failing_client

    fail_mgr = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="broken-pool"),
        client_factory=failing_factory,
    )
    fail_tool = AgentSandboxBashTool({"warm_pool_name": "broken-pool"}, session_manager=fail_mgr)
    err_resp, _, err_metrics = await _simulate_agent_loop_call(
        fail_tool,
        {"command": "echo hi"},
        FakeAgentData(request_id="req-broken"),
    )
    assert err_metrics["error"] == "SandboxClaimFailedError"
    assert "quota exceeded" in (err_resp.text or "")
    assert fail_mgr.active_session_ids == []


async def test_idle_ttl_and_max_active_sessions_eviction(tmp_path: Path) -> None:
    now = [100.0]
    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    cfg_dict = {
        "warm_pool_name": "verl-pool",
        "ttl_s": 600,
        "idle_ttl_s": 30.0,
        "max_active_sessions": 2,
    }
    manager = SandboxSessionManager(
        VerlSandboxToolConfig.model_validate(cfg_dict),
        client_factory=factory,
        clock=lambda: now[0],
    )
    bash_tool = AgentSandboxBashTool(cfg_dict, session_manager=manager)

    await _simulate_agent_loop_call(bash_tool, {"command": "echo 1"}, FakeAgentData("s1"))
    now[0] += 5.0
    await _simulate_agent_loop_call(bash_tool, {"command": "echo 2"}, FakeAgentData("s2"))
    assert manager.active_session_ids == ["s1", "s2"]

    # Checking out s3 when max_active_sessions=2 evicts LRU session s1.
    now[0] += 5.0
    await _simulate_agent_loop_call(bash_tool, {"command": "echo 3"}, FakeAgentData("s3"))
    assert manager.active_session_ids == ["s2", "s3"]
    assert fake_client.deleted == [("default", "sandbox-claim-0001")]

    # Advancing past idle_ttl_s (30s) reaps idle sessions and gives reused ID s2 a fresh claim.
    now[0] += 35.0
    _, _, s2_new_metrics = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo 2-fresh"},
        FakeAgentData("s2"),
    )
    assert s2_new_metrics["claim_name"] == "sandbox-claim-0004"
    assert len(fake_client.deleted) == 3


async def test_calc_reward_and_legacy_runtime_shell_folding(tmp_path: Path) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path, allow_process_options=False)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    cfg_dict = {
        "warm_pool_name": "verl-pool",
        "connection_mode": "direct",
        "api_url": "http://legacy-router.internal:8080",
        "default_cwd": "sub",
        "default_env": {"GREETING": "hello world"},
        "reward_command": "test -f answer.txt && cat answer.txt",
        "reward_parse_stdout": True,
    }
    manager = SandboxSessionManager(VerlSandboxToolConfig.model_validate(cfg_dict), client_factory=factory)
    bash_tool = AgentSandboxBashTool(cfg_dict, session_manager=manager)
    agent = FakeAgentData(request_id="req-reward")

    # Legacy runtime folds env and cwd into the shell string without passing env/cwd kwargs.
    # Pre-create the configured default_cwd inside the sandbox root before running commands in it.
    await _simulate_agent_loop_call(
        AgentSandboxFileTool(
            {
                "warm_pool_name": "verl-pool",
                "connection_mode": "direct",
                "api_url": "http://legacy-router.internal:8080",
            },
            session_manager=manager,
        ),
        {"action": "write", "path": "sub/.keep", "content": ""},
        agent,
    )
    resp, _, _ = await _simulate_agent_loop_call(
        bash_tool,
        {"command": 'printf "%s\\n0.875\\n" "$GREETING" > answer.txt && head -n 1 answer.txt'},
        agent,
    )
    assert resp.text == "hello world"

    reward = await bash_tool.calc_reward("req-reward")
    assert reward == pytest.approx(0.875)

    # Removing answer.txt drops reward to 0.0.
    await _simulate_agent_loop_call(bash_tool, {"command": "mv answer.txt answer.bak"}, agent)
    assert await bash_tool.calc_reward("req-reward") == 0.0


async def test_per_sample_create_kwargs_overrides_and_explicit_release(tmp_path: Path) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    manager = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="default-pool", ttl_s=600),
        client_factory=factory,
    )
    bash_tool = AgentSandboxBashTool({"warm_pool_name": "default-pool"}, session_manager=manager)
    agent = FakeAgentData(request_id="req-default")

    # Override session_id, warm_pool_name, claim_labels, and ttl_s per trajectory via create_kwargs.
    override_kwargs = {
        "session_id": "custom-traj-99",
        "warm_pool_name": "swe-task-pool",
        "claim_labels": {"task": "django-123"},
        "ttl_s": 300,
    }
    resp1, _, _ = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo step1 > step.txt && cat step.txt"},
        agent,
        create_kwargs=override_kwargs,
    )
    assert resp1.text == "step1"
    assert fake_client.created[0]["warmpool"] == "swe-task-pool"
    assert fake_client.created[0]["shutdown_after_seconds"] == 300
    assert fake_client.created[0]["labels"]["task"] == "django-123"
    assert manager.active_session_ids == ["custom-traj-99"]

    resp2, _, _ = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "cat step.txt"},
        agent,
        create_kwargs={"session_id": "custom-traj-99"},
    )
    assert resp2.text == "step1"
    # Overridden session_id is bound onto agent_data (without mutating extra_fields) so release_request(agent) finds it.
    assert await manager.release_session(
        __import__(
            "k8s_agent_sandbox_verl",
            fromlist=["resolve_trajectory_session_id"],
        ).resolve_trajectory_session_id(agent)
    ) is True
    assert manager.active_session_ids == []
    assert len(fake_client.deleted) == 1


async def test_in_flight_call_protected_from_idle_release(tmp_path: Path) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    manager = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool"),
        client_factory=factory,
    )
    bash_tool = AgentSandboxBashTool({"warm_pool_name": "verl-pool"}, session_manager=manager)
    agent = FakeAgentData(request_id="req-inflight")

    task = asyncio.create_task(
        _simulate_agent_loop_call(bash_tool, {"command": "sleep 0.25 && echo finished"}, agent)
    )
    await asyncio.sleep(0.05)
    record = manager.get_record("req-inflight")
    assert record is not None
    assert record.in_flight == 1

    # Idle-only eviction must refuse to delete a claim while a command is running.
    assert await manager.release_session("req-inflight", only_if_idle=True) is False
    assert len(fake_client.deleted) == 0

    resp, _, _ = await task
    assert resp.text == "finished"
    assert await manager.release_session("req-inflight", only_if_idle=True) is True
    assert len(fake_client.deleted) == 1


async def test_nonzero_exit_and_stderr_formatting(tmp_path: Path) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    manager = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool"),
        client_factory=factory,
    )
    bash_tool = AgentSandboxBashTool({"warm_pool_name": "verl-pool"}, session_manager=manager)
    resp, _, metrics = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo out_line && echo err_line >&2 && exit 7"},
        FakeAgentData(request_id="req-exit"),
    )
    assert metrics["exit_code"] == 7
    assert metrics["timed_out"] is False
    text = resp.text or ""
    assert "[Exit code: 7]" in text
    assert "out_line" in text
    assert "[stderr]\nerr_line" in text


async def test_context_bound_api_client_closed_on_manager_close(tmp_path: Path) -> None:
    from k8s_agent_sandbox_verl.session import _ContextBoundClientWrapper

    fake_sdk = FakeAsyncSandboxClient(tmp_path)
    api_closed = False

    class FakeApiClient:
        async def close(self) -> None:
            nonlocal api_closed
            api_closed = True

    wrapped = _ContextBoundClientWrapper(fake_sdk, FakeApiClient())  # type: ignore[arg-type]

    async def factory(_: VerlSandboxToolConfig) -> Any:
        return wrapped

    manager = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool", kube_context="kind-test"),
        client_factory=factory,
    )
    bash_tool = AgentSandboxBashTool({"warm_pool_name": "verl-pool"}, session_manager=manager)
    await _simulate_agent_loop_call(bash_tool, {"command": "echo ok"}, FakeAgentData("req-ctx"))
    await manager.close()
    assert fake_sdk.closed is True
    assert api_closed is True


async def test_nan_inf_bool_inputs_and_non_finite_reward_rejected(tmp_path: Path) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    cfg_dict = {
        "warm_pool_name": "verl-pool",
        "reward_command": "echo nan",
        "reward_parse_stdout": True,
    }
    manager = SandboxSessionManager(VerlSandboxToolConfig.model_validate(cfg_dict), client_factory=factory)
    bash_tool = AgentSandboxBashTool(cfg_dict, session_manager=manager)
    agent = FakeAgentData("req-num")

    for bad_timeout in (float("nan"), float("inf"), True, -1.0, 0.0):
        _, _, metrics = await _simulate_agent_loop_call(
            bash_tool,
            {"command": "echo x", "timeout": bad_timeout},
            agent,
        )
        assert metrics["error"] == "ValueError"

    _, _, bool_ttl_metrics = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo x"},
        agent,
        create_kwargs={"ttl_s": True},
    )
    assert bool_ttl_metrics["error"] == "ValueError"

    # Non-finite stdout ("nan") must return 0.0 rather than poisoning GRPO advantages with NaN.
    await _simulate_agent_loop_call(bash_tool, {"command": "echo ok"}, agent)
    assert await bash_tool.calc_reward("req-num") == 0.0


async def test_sandbox_not_found_evicts_dead_session_and_warmpool_mismatch_refused(
    tmp_path: Path,
) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    manager = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="pool-a"),
        client_factory=factory,
    )
    bash_tool = AgentSandboxBashTool({"warm_pool_name": "pool-a"}, session_manager=manager)
    agent = FakeAgentData("req-evict")

    _, _, m1 = await _simulate_agent_loop_call(bash_tool, {"command": "echo turn1"}, agent)
    assert m1["claim_name"] == "sandbox-claim-0001"

    # Refuses switching warm_pool_name on an already-bound session.
    mismatch_resp, _, mismatch_m = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo wrong_pool"},
        agent,
        create_kwargs={"warm_pool_name": "pool-b"},
    )
    assert mismatch_m["error"] == "ValueError"
    assert "already bound to warm pool 'pool-a'" in (mismatch_resp.text or "")

    # Simulate underlying pod/claim disappearing mid-trajectory -> SandboxNotFoundError evicts record.
    record = manager.get_record("req-evict")
    assert record is not None

    async def raise_gone(*_args: Any, **_kwargs: Any) -> ExecutionResult:
        raise SandboxNotFoundError("Sandbox pod disappeared")

    record.sandbox.commands.run = raise_gone  # type: ignore[method-assign]
    _, _, gone_m = await _simulate_agent_loop_call(bash_tool, {"command": "echo lost"}, agent)
    assert gone_m["error"] == "SandboxNotFoundError"
    assert manager.active_session_ids == []

    # Subsequent turn transparently provisions a fresh SandboxClaim instead of staying wedged.
    r3, _, m3 = await _simulate_agent_loop_call(bash_tool, {"command": "echo recovered"}, agent)
    assert r3.text == "recovered"
    assert m3["claim_name"] == "sandbox-claim-0002"


async def test_separate_client_factories_do_not_collide_in_shared_registry(
    tmp_path: Path,
) -> None:
    c1 = FakeAsyncSandboxClient(tmp_path / "c1")
    c2 = FakeAsyncSandboxClient(tmp_path / "c2")

    async def f1(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return c1

    async def f2(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return c2

    t1 = AgentSandboxBashTool({"warm_pool_name": "same-pool"}, client_factory=f1)
    t2 = AgentSandboxBashTool({"warm_pool_name": "same-pool"}, client_factory=f2)
    assert t1.session_manager is not t2.session_manager


async def test_real_async_filesystem_truncates_within_download_cap_and_rejects_oversized(
    tmp_path: Path,
) -> None:
    import httpx

    from k8s_agent_sandbox.trace_manager import create_tracer_manager

    files_store: dict[str, bytes] = {
        "/v1/files/medium.txt": ("abcde\n" * 30).encode("utf-8"),  # 180 bytes
        "/v1/files/huge.bin": b"x" * 512,  # 512 bytes (> max_file_read_bytes=256)
    }

    class StubSandboxdConnector:
        def is_sandboxd(self) -> bool:
            return True

        async def send_request(self, method: str, endpoint: str, **kwargs: Any) -> httpx.Response:
            del method, kwargs
            clean_path = "/" + endpoint.split("?", 1)[0].lstrip("/")
            payload = files_store[clean_path]
            return httpx.Response(
                200,
                content=payload,
                headers={"Content-Length": str(len(payload))},
            )

    from k8s_agent_sandbox.models import SandboxTracerConfig

    _, tracer = create_tracer_manager(SandboxTracerConfig())
    real_fs = AsyncFilesystem(
        StubSandboxdConnector(),  # type: ignore[arg-type]
        tracer,
        "test",
        file_config=SandboxFileConfig(max_download_size=256),
    )

    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    cfg = {"warm_pool_name": "p", "max_output_bytes": 64, "max_file_read_bytes": 256}
    manager = SandboxSessionManager(VerlSandboxToolConfig.model_validate(cfg), client_factory=factory)
    file_tool = AgentSandboxFileTool(cfg, session_manager=manager)
    agent = FakeAgentData("req-realfs")

    # Prime session and attach real AsyncFilesystem to the sandbox handle.
    await _simulate_agent_loop_call(file_tool, {"action": "list", "path": "."}, agent)
    rec = manager.get_record("req-realfs")
    assert rec is not None
    rec.sandbox._files = real_fs  # type: ignore[attr-defined]

    # 180-byte file (< max_file_read_bytes=256, > max_output_bytes=64) downloads and truncates cleanly.
    ok_resp, _, ok_m = await _simulate_agent_loop_call(
        file_tool,
        {"action": "read", "path": "medium.txt"},
        agent,
    )
    assert ok_m["bytes_read"] == 180
    assert ok_m["truncated"] is True
    assert (ok_resp.text or "").endswith("...[truncated]")

    # 512-byte file (> max_file_read_bytes=256) is blocked by SandboxFileConfig into ToolResponse.
    big_resp, _, big_m = await _simulate_agent_loop_call(
        file_tool,
        {"action": "read", "path": "huge.bin"},
        agent,
    )
    assert big_m["error"] == "SandboxResponseTooLargeError"
    assert big_m["truncated"] is True
    assert len((big_resp.text or "").encode("utf-8")) <= 64

    wide_file_tool = AgentSandboxFileTool(
        {"warm_pool_name": "p", "max_output_bytes": 256, "max_file_read_bytes": 256},
        session_manager=manager,
    )
    wide_big_resp, _, wide_big_m = await _simulate_agent_loop_call(
        wide_file_tool,
        {"action": "read", "path": "huge.bin"},
        agent,
    )
    assert wide_big_m["error"] == "SandboxResponseTooLargeError"
    assert "exceeds limit of 256 bytes" in (wide_big_resp.text or "")


async def test_release_and_concurrent_checkouts_do_not_split_session_lock(
    tmp_path: Path,
) -> None:
    delete_entered = asyncio.Event()
    allow_delete_finish = asyncio.Event()
    create_entered = asyncio.Event()

    class GatedClient(FakeAsyncSandboxClient):
        async def create_sandbox(self, *args: Any, **kwargs: Any) -> FakeAsyncSandbox:
            if len(self.created) >= 1:
                create_entered.set()
                await asyncio.sleep(0.05)
            return await super().create_sandbox(*args, **kwargs)

        async def delete_sandbox(self, claim_name: str, namespace: str = "default") -> None:
            delete_entered.set()
            await allow_delete_finish.wait()
            await super().delete_sandbox(claim_name, namespace=namespace)

    gated = GatedClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> GatedClient:
        return gated

    manager = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool"),
        client_factory=factory,
    )

    async with manager.checkout("s1") as r1:
        assert r1.claim_name == "sandbox-claim-0001"

    # Task A enters delete_sandbox while holding s1's lock; Task B queues on that lock.
    rel_task = asyncio.create_task(manager.release_session("s1"))
    await delete_entered.wait()

    async def grab() -> str:
        async with manager.checkout("s1") as rec:
            return rec.claim_name

    task_b = asyncio.create_task(grab())
    await asyncio.sleep(0.01)
    allow_delete_finish.set()
    await rel_task
    await create_entered.wait()

    # Task C arrives while Task B is inside create_sandbox; reference-counted lock prevents a 3rd claim.
    task_c = asyncio.create_task(grab())
    claim_b, claim_c = await asyncio.gather(task_b, task_c)
    assert claim_b == "sandbox-claim-0002"
    assert claim_c == "sandbox-claim-0002"
    assert len(gated.created) == 2

    allow_delete_finish.set()
    await manager.release_session("s1")
    assert manager._session_locks == {}


async def test_full_determinism_det_request_id_isolates_trajectories_and_shares_turns(
    tmp_path: Path,
) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    cfg = {"warm_pool_name": "verl-pool"}
    bash_tool = AgentSandboxBashTool(cfg, client_factory=factory)
    file_tool = AgentSandboxFileTool(cfg, client_factory=factory)

    # Two distinct rollouts both receive request_id="det-0" under veRL full_determinism=True.
    traj_1 = FakeAgentData(request_id="det-0")
    traj_2 = FakeAgentData(request_id="det-0")

    await _simulate_agent_loop_call(
        bash_tool,
        {"command": "printf 'secret_1' > marker.txt"},
        traj_1,
    )
    # Turn 2 of traj_1 (different tool!) sees marker.txt on the same SandboxClaim.
    read_1, _, _ = await _simulate_agent_loop_call(
        file_tool,
        {"action": "read", "path": "marker.txt"},
        traj_1,
    )
    assert read_1.text == "secret_1"

    # traj_2 with the same "det-0" request_id gets a clean sandbox with no marker.txt.
    check_2, _, m2 = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "test ! -f marker.txt && echo isolated_det"},
        traj_2,
    )
    assert m2["exit_code"] == 0
    assert check_2.text == "isolated_det"
    assert len(fake_client.created) == 2

    assert await SandboxSessionManager.release_request(traj_1) == 1
    assert await SandboxSessionManager.release_request(traj_2) == 1
    assert len(fake_client.deleted) == 2


async def test_close_racing_with_inflight_create_deletes_orphan_claim(
    tmp_path: Path,
) -> None:
    create_started = asyncio.Event()
    finish_create = asyncio.Event()

    class SlowCreateClient(FakeAsyncSandboxClient):
        async def create_sandbox(self, *args: Any, **kwargs: Any) -> FakeAsyncSandbox:
            create_started.set()
            await finish_create.wait()
            return await super().create_sandbox(*args, **kwargs)

    slow_client = SlowCreateClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> SlowCreateClient:
        return slow_client

    manager = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool"),
        client_factory=factory,
    )
    bash_tool = AgentSandboxBashTool({"warm_pool_name": "verl-pool"}, session_manager=manager)

    exec_task = asyncio.create_task(
        _simulate_agent_loop_call(bash_tool, {"command": "echo hi"}, FakeAgentData("req-race"))
    )
    await create_started.wait()
    close_task = asyncio.create_task(manager.close())
    await asyncio.sleep(0.01)
    finish_create.set()

    resp, _, metrics = await exec_task
    await close_task
    assert metrics["error"] == "RuntimeError"
    assert "closed" in (resp.text or "")
    assert manager.active_session_ids == []
    assert slow_client.deleted == [("default", "sandbox-claim-0001")]


async def test_non_dict_parameters_and_tool_response_schema_parity(tmp_path: Path) -> None:
    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    bash_tool = AgentSandboxBashTool({"warm_pool_name": "verl-pool"}, client_factory=factory)
    cid, _ = await bash_tool.create()
    resp, _, metrics = await bash_tool.execute(
        cid,
        ["not", "a", "dict"],  # type: ignore[arg-type]
        agent_data=FakeAgentData("req-bad-args"),
    )
    await bash_tool.release(cid)
    assert metrics["error"] == "TypeError"
    assert "parameters must be a JSON object" in (resp.text or "")
    assert len(fake_client.created) == 0

    with pytest.raises(ValidationError):
        ToolResponse(image=None)


async def test_reaper_checks_record_identity_against_aba_replacement(tmp_path: Path) -> None:
    now = [100.0]
    delete_a_started = asyncio.Event()
    resume_delete_a = asyncio.Event()

    class ABAClient(FakeAsyncSandboxClient):
        async def delete_sandbox(self, claim_name: str, namespace: str = "default") -> None:
            if claim_name == "sandbox-claim-0001":
                delete_a_started.set()
                await resume_delete_a.wait()
            await super().delete_sandbox(claim_name, namespace=namespace)

    client = ABAClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> ABAClient:
        return client

    cfg = VerlSandboxToolConfig(warm_pool_name="verl-pool", idle_ttl_s=20.0)
    manager = SandboxSessionManager(cfg, client_factory=factory, clock=lambda: now[0])
    bash_tool = AgentSandboxBashTool({"warm_pool_name": "verl-pool", "idle_ttl_s": 20.0}, session_manager=manager)

    # Create sessions A (claim-0001) and B (claim-0002), then advance past idle_ttl_s.
    await _simulate_agent_loop_call(bash_tool, {"command": "echo a"}, FakeAgentData("A"))
    await _simulate_agent_loop_call(bash_tool, {"command": "echo b_old"}, FakeAgentData("B"))
    now[0] += 25.0

    # Session C triggers reaping of [A, B]; reaping blocks while deleting A.
    task_c = asyncio.create_task(
        _simulate_agent_loop_call(bash_tool, {"command": "echo c"}, FakeAgentData("C"))
    )
    await delete_a_started.wait()

    # While A's delete is suspended, B checks out, replaces its own expired claim-0002 with claim-0003, and finishes.
    _, _, m_b_new = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "printf 'fresh_state' > keep.txt"},
        FakeAgentData("B"),
    )
    assert m_b_new["claim_name"] == "sandbox-claim-0003"

    resume_delete_a.set()
    await task_c

    # Reaping must NOT delete B's fresh replacement claim-0003!
    verify_b, _, verify_m = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "cat keep.txt"},
        FakeAgentData("B"),
    )
    assert verify_m["claim_name"] == "sandbox-claim-0003"
    assert verify_b.text == "fresh_state"


async def test_deferred_release_waits_for_parallel_checkouts_and_failed_delete_retries(
    tmp_path: Path,
) -> None:
    fail_next_delete = [False]

    class FlakyDeleteClient(FakeAsyncSandboxClient):
        async def delete_sandbox(self, claim_name: str, namespace: str = "default") -> None:
            if fail_next_delete[0]:
                raise RuntimeError("apiserver 503 transient failure")
            await super().delete_sandbox(claim_name, namespace=namespace)

    client = FlakyDeleteClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FlakyDeleteClient:
        return client

    # 1. With reuse_across_turns=False, two parallel calls sharing one session must both finish
    #    before the SandboxClaim is deleted.
    cfg_dict = {"warm_pool_name": "verl-pool", "reuse_across_turns": False}
    manager = SandboxSessionManager(VerlSandboxToolConfig.model_validate(cfg_dict), client_factory=factory)
    bash_tool = AgentSandboxBashTool(cfg_dict, session_manager=manager)
    agent = FakeAgentData("req-parallel-stateless")

    slow_entered = asyncio.Event()

    async def slow_call() -> str:
        async with manager.checkout("shared-turn") as rec:
            slow_entered.set()
            await asyncio.sleep(0.08)
            assert rec.claim_name in client.sandboxes
            res = await rec.sandbox.commands.run("echo still_alive")
            return res.stdout.strip()

    t_slow = asyncio.create_task(slow_call())
    await slow_entered.wait()
    # Ordinary release while in_flight=1 marks release_requested without popping _sessions,
    # so another parallel call (or calc_reward) in the same turn still shares the sandbox.
    assert await manager.release_session("shared-turn") is False
    assert "sandbox-claim-0001" in client.sandboxes
    async with manager.checkout("shared-turn") as sibling_rec:
        assert sibling_rec.claim_name == "sandbox-claim-0001"
        await sibling_rec.sandbox.files.write("sibling.txt", "shared_state")
    async with manager.checkout_existing("shared-turn") as reward_rec:
        assert reward_rec is not None
        assert reward_rec.claim_name == "sandbox-claim-0001"
        assert (await reward_rec.sandbox.files.read("sibling.txt")) == b"shared_state"
    # Still alive because t_slow has not exited yet.
    assert "sandbox-claim-0001" in client.sandboxes
    assert await t_slow == "still_alive"
    # Once the final checkout exits, the deferred deletion runs immediately.
    assert "sandbox-claim-0001" not in client.sandboxes

    # Forced release deletes an in-flight deferred claim immediately without double-deleting on exit.
    slow_entered_2 = asyncio.Event()
    allow_exit_2 = asyncio.Event()

    async def slow_forced_call() -> None:
        async with manager.checkout("forced-turn"):
            slow_entered_2.set()
            await allow_exit_2.wait()

    t_forced = asyncio.create_task(slow_forced_call())
    await slow_entered_2.wait()
    assert await manager.release_session("forced-turn") is False
    assert "sandbox-claim-0002" in client.sandboxes
    deleted_before = len(client.deleted)
    assert await manager.release_session("forced-turn", force=True) is True
    assert "sandbox-claim-0002" not in client.sandboxes
    allow_exit_2.set()
    await t_forced
    assert len(client.deleted) == deleted_before + 1

    # 2. Failed deletion stays in pending_delete_claims, returns False, and succeeds on retry.
    await _simulate_agent_loop_call(
        AgentSandboxBashTool({"warm_pool_name": "verl-pool"}, session_manager=manager),
        {"command": "echo retry_me"},
        agent,
    )
    fail_next_delete[0] = True
    assert await manager.release_session("req-parallel-stateless") is False
    assert manager.active_session_ids == []
    assert manager.pending_delete_claims == [("default", "sandbox-claim-0003")]

    fail_next_delete[0] = False
    assert await manager.release_session("req-parallel-stateless") is True
    assert manager.pending_delete_claims == []

    # 3. Limits shorter than the 15-byte truncation marker still obey max_bytes strictly.
    from k8s_agent_sandbox_verl.tools import _cap_utf8_text

    tiny_out, tiny_trunc = _cap_utf8_text("abcdef" * 10, 8)
    assert tiny_trunc is True
    assert len(tiny_out.encode("utf-8")) <= 8


async def test_expired_calc_reward_does_not_create_replacement_and_legacy_cd_failure_aborts(
    tmp_path: Path,
) -> None:
    now = [100.0]
    fake_client = FakeAsyncSandboxClient(tmp_path, allow_process_options=False)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    cfg_dict = {
        "warm_pool_name": "verl-pool",
        "connection_mode": "direct",
        "api_url": "http://legacy-router.internal:8080",
        "idle_ttl_s": 10.0,
        "reward_command": "test ! -f failure.txt",
    }
    manager = SandboxSessionManager(
        VerlSandboxToolConfig.model_validate(cfg_dict),
        client_factory=factory,
        clock=lambda: now[0],
    )
    bash_tool = AgentSandboxBashTool(cfg_dict, session_manager=manager)
    agent = FakeAgentData("req-exp-reward")

    # 1. Failed cd in legacy HTTP mode aborts before semicolon-chained commands execute.
    cd_resp, _, cd_m = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "printf first; printf leaked > marker.txt", "cwd": "missing_subdir"},
        agent,
    )
    assert cd_m["exit_code"] == 125
    check_no_leak, _, _ = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "test ! -f marker.txt && touch failure.txt && echo clean"},
        agent,
    )
    assert check_no_leak.text == "clean"
    assert await bash_tool.calc_reward("req-exp-reward") == 0.0
    assert len(fake_client.created) == 1

    # 2. After idle expiry, calc_reward must return 0.0 without creating an empty replacement sandbox.
    now[0] += 15.0
    assert await bash_tool.calc_reward("req-exp-reward") == 0.0
    assert len(fake_client.created) == 1
    assert manager.active_session_ids == []


async def test_transport_and_numeric_exceptions_contained_and_strict_types_enforced(
    tmp_path: Path,
) -> None:
    import aiohttp
    import httpx
    from kubernetes_asyncio.client import ApiException

    from k8s_agent_sandbox_verl.tools import _cap_utf8_text

    # 1. Unpaired UTF-16 surrogates never escape _cap_utf8_text across all limits.
    for limit in (1, 4, 15, 16, 64):
        sanitized, _ = _cap_utf8_text("hi\ud800there", limit)
        assert len(sanitized.encode("utf-8")) <= limit

    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    cfg_dict = {"warm_pool_name": "verl-pool", "reward_command": "echo 1"}
    manager = SandboxSessionManager(VerlSandboxToolConfig.model_validate(cfg_dict), client_factory=factory)
    bash_tool = AgentSandboxBashTool(cfg_dict, session_manager=manager)
    file_tool = AgentSandboxFileTool({"warm_pool_name": "verl-pool"}, session_manager=manager)
    agent = FakeAgentData("req-hostile")

    # 2. Overflow / float ttl_s, non-string label values, string append="false", and surrogate paths.
    for bad_create_kwargs in (
        {"ttl_s": float("inf")},
        {"ttl_s": 1.9},
        {"ttl_s": 10**20},
        {"claim_labels": {"app": None}},
        {"warm_pool_name": ""},
    ):
        _, _, bad_m = await _simulate_agent_loop_call(
            bash_tool,
            {"command": "echo hi"},
            FakeAgentData(f"bad-{id(bad_create_kwargs)}"),
            create_kwargs=bad_create_kwargs,
        )
        assert bad_m["error"] == "ValueError"

    _, _, overflow_timeout_m = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo hi", "timeout": 10**400},
        agent,
    )
    assert overflow_timeout_m["error"] == "ValueError"

    _, _, bad_append_m = await _simulate_agent_loop_call(
        file_tool,
        {"action": "write", "path": "flag.txt", "content": "x", "append": "false"},
        agent,
    )
    assert bad_append_m["error"] == "ValueError"

    # Confirm FakeAsyncSandbox maps writes onto tmp_path / claim_name, then verify
    # unencodable UTF-8 fails BEFORE calling files.write() or touching that directory.
    await _simulate_agent_loop_call(
        file_tool,
        {"action": "write", "path": "good_utf8.txt", "content": "ok"},
        agent,
    )
    rec_check = manager.get_record("req-hostile")
    assert rec_check is not None
    workspace_dir = tmp_path / rec_check.claim_name
    assert (workspace_dir / "good_utf8.txt").exists()

    write_invocations = 0
    orig_write = rec_check.sandbox.files.write  # type: ignore[union-attr]

    async def counting_write(*args: Any, **kwargs: Any) -> None:
        nonlocal write_invocations
        write_invocations += 1
        await orig_write(*args, **kwargs)

    rec_check.sandbox.files.write = counting_write  # type: ignore[union-attr,method-assign]

    surrogate_resp, _, surrogate_m = await _simulate_agent_loop_call(
        file_tool,
        {"action": "write", "path": "bad_utf8.txt", "content": "a\ud800b"},
        agent,
    )
    assert surrogate_m["error"] == "UnicodeEncodeError"
    assert (surrogate_resp.text or "").encode("utf-8")
    assert write_invocations == 0
    assert not (workspace_dir / "bad_utf8.txt").exists()

    surrogate_path_resp, _, surrogate_path_m = await _simulate_agent_loop_call(
        file_tool,
        {"action": "read", "path": "../a\ud800b"},
        agent,
    )
    assert surrogate_path_m["error"] in ("ValueError", "UnicodeEncodeError")
    assert (surrogate_path_resp.text or "").encode("utf-8")

    # Non-boolean force="false" in release() must raise ValueError instead of deleting active claim.
    iid_force, _ = await bash_tool.create()
    await bash_tool.execute(iid_force, {"command": "echo keep"}, agent_data=agent)
    with pytest.raises(ValueError, match="force"):
        await bash_tool.release(iid_force, force="false")
    assert "req-hostile" in manager.active_session_ids

    # 3. Third-party transport exceptions (ApiException, httpx.HTTPError, aiohttp.ClientError)
    #    are contained into ToolResponse / 0.0 reward, whereas CancelledError still propagates.
    for transport_exc in (
        ApiException(status=403, reason="Forbidden"),
        httpx.ReadTimeout("sandboxd read timed out"),
        aiohttp.ClientConnectionError("apiserver disconnected"),
    ):
        err_client = FakeAsyncSandboxClient(tmp_path, fail_create=transport_exc)

        async def err_factory(
            _: VerlSandboxToolConfig,
            _c: FakeAsyncSandboxClient = err_client,
        ) -> FakeAsyncSandboxClient:
            return _c

        err_mgr = SandboxSessionManager(
            VerlSandboxToolConfig.model_validate(cfg_dict),
            client_factory=err_factory,
        )
        err_tool = AgentSandboxBashTool(cfg_dict, session_manager=err_mgr)
        resp, _, m = await _simulate_agent_loop_call(
            err_tool,
            {"command": "echo hi"},
            FakeAgentData("req-transport"),
        )
        assert m["error"] == type(transport_exc).__name__
        assert (resp.text or "").encode("utf-8")

    rec = manager.get_record("req-hostile")
    assert rec is not None

    async def raise_http_error(*_args: Any, **_kwargs: Any) -> ExecutionResult:
        raise httpx.ConnectError("connection reset")

    rec.sandbox.commands.run = raise_http_error  # type: ignore[method-assign]
    assert await bash_tool.calc_reward("req-hostile") == 0.0

    async def raise_cancelled(*_args: Any, **_kwargs: Any) -> ExecutionResult:
        raise asyncio.CancelledError

    rec.sandbox.commands.run = raise_cancelled  # type: ignore[method-assign]
    with pytest.raises(asyncio.CancelledError):
        await _simulate_agent_loop_call(bash_tool, {"command": "echo cancel"}, agent)


async def test_release_return_truthfulness_post_close_pending_and_concurrent_max_sessions(
    tmp_path: Path,
) -> None:
    failing_claims: set[str] = set()

    class SelectiveFailDeleteClient(FakeAsyncSandboxClient):
        async def create_sandbox(self, *args: Any, **kwargs: Any) -> FakeAsyncSandbox:
            await asyncio.sleep(0.02)
            return await super().create_sandbox(*args, **kwargs)

        async def delete_sandbox(self, claim_name: str, namespace: str = "default") -> None:
            if claim_name in failing_claims:
                raise RuntimeError(f"cannot delete {claim_name}")
            await super().delete_sandbox(claim_name, namespace=namespace)

    client = SelectiveFailDeleteClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> SelectiveFailDeleteClient:
        return client

    manager = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool"),
        client_factory=factory,
    )
    async with manager.checkout("A") as rec_a1:
        claim_a1 = rec_a1.claim_name
    async with manager.checkout("B") as rec_b1:
        claim_b1 = rec_b1.claim_name

    # 1. Another session's failed pending delete must NOT make release_session("A", force=True) return False.
    failing_claims.add(claim_b1)
    assert await manager.release_session("B") is False
    assert await manager.release_session("A", force=True) is True

    # 2. Same session having an older failed pending delete AND a new deletable record must return False.
    async with manager.checkout("A") as rec_a2:
        claim_a2 = rec_a2.claim_name
    failing_claims.add(claim_a2)
    assert await manager.release_session("A") is False
    async with manager.checkout("A") as rec_a3:
        assert rec_a3.claim_name != claim_a2
    assert await manager.release_session("A") is False
    assert ("default", claim_a2) in manager.pending_delete_claims

    # 3. After close() clears _client, unresolved pending deletes stay recorded and return False,
    #    while idle _session_locks never leak.
    await manager.close()
    assert manager._session_locks == {}
    assert ("default", claim_a2) in manager.pending_delete_claims
    assert await manager.release_session("A") is False
    assert ("default", claim_a2) in manager.pending_delete_claims
    assert claim_a1 not in [c for _, c in manager.pending_delete_claims]

    # 4. Concurrent checkouts with max_active_sessions=1 converge back to <= 1 cached session on exit.
    cap_client = SelectiveFailDeleteClient(tmp_path / "cap")

    async def cap_factory(_: VerlSandboxToolConfig) -> SelectiveFailDeleteClient:
        return cap_client

    cap_mgr = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool", max_active_sessions=1),
        client_factory=cap_factory,
    )

    async def run_one(sid: str) -> None:
        async with cap_mgr.checkout(sid) as r:
            await r.sandbox.commands.run("echo concurrent")

    await asyncio.gather(run_one("s1"), run_one("s2"))
    assert len(cap_mgr.active_session_ids) <= 1

    # 4b. Multiple parallel checkouts for the SAME new session_id count as 1 pending session
    #     and must NOT prematurely evict healthy idle sessions when within max_active_sessions.
    dedup_client = SelectiveFailDeleteClient(tmp_path / "dedup")

    async def dedup_factory(_: VerlSandboxToolConfig) -> SelectiveFailDeleteClient:
        return dedup_client

    dedup_mgr = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool", max_active_sessions=3),
        client_factory=dedup_factory,
    )
    async with dedup_mgr.checkout("s0") as r0:
        s0_claim = r0.claim_name
    await asyncio.gather(
        *(dedup_mgr.checkout("s1").__aenter__() for _ in range(3)),
        dedup_mgr.checkout("s2").__aenter__(),
    )
    assert "s0" in dedup_mgr.active_session_ids
    assert ("default", s0_claim) not in dedup_client.deleted
    await dedup_mgr.close()

    # 5. close_all_shared() still closes remaining managers if an earlier manager raises on close().
    await SandboxSessionManager.close_all_shared()
    m1 = SandboxSessionManager.for_config(
        VerlSandboxToolConfig(warm_pool_name="p1"),
        client_factory=cap_factory,
    )
    m2 = SandboxSessionManager.for_config(
        VerlSandboxToolConfig(warm_pool_name="p2"),
        client_factory=cap_factory,
    )
    await m2.checkout("s-m2").__aenter__()
    await m2.release_session("s-m2", force=True)

    async def boom_close() -> None:
        raise RuntimeError("m1 close boom")

    m1.close = boom_close  # type: ignore[method-assign]
    with pytest.raises(RuntimeError, match="m1 close boom"):
        await SandboxSessionManager.close_all_shared()
    assert m2._closed is True


async def test_eager_config_validation_and_legacy_cdpath_dash_hardening(
    tmp_path: Path,
) -> None:
    from k8s_agent_sandbox_verl import resolve_trajectory_session_id

    with pytest.raises(ValueError):
        resolve_trajectory_session_id("")

    for invalid_cfg in (
        {"warm_pool_name": "p", "auth_token": "bad token with spaces"},
        {"warm_pool_name": "p", "auth_token": "tok\ninjection"},
        {"warm_pool_name": "p", "ttl_s": 10**20, "auth_token": "TOP_SECRET_TOKEN_99"},
        {"warm_pool_name": "p", "rest_port": 8080, "grpc_port": 8080, "auth_token": "TOP_SECRET_TOKEN_99"},
        {"warm_pool_name": "p", "default_env": {"OK_NAME": "bad\x00val"}},
        {"warm_pool_name": "p", "claim_labels": {"app": None}},
        {"warm_pool_name": "p", "connection_mode": "direct", "api_url": "not-a-url"},
        {"warm_pool_name": "p", "connection_mode": "direct", "api_url": "http://:8080"},
        {"warm_pool_name": "p", "connection_mode": "direct", "api_url": "http://router:0"},
        {"warm_pool_name": "p", "connection_mode": "direct", "api_url": "http://router:8080\r\nX-Inj: 1"},
        {
            "warm_pool_name": "p",
            "connection_mode": "direct",
            "api_url": "http://router:8080",
            "auth_token": "TOP_SECRET_TOKEN_99",
        },
        {
            "warm_pool_name": "p",
            "connection_mode": "direct",
            "api_url": "http://router:8080",
            "router_auth_token": "TOP_SECRET_TOKEN_99\r\nheader",
        },
        {
            "warm_pool_name": "p",
            "connection_mode": "gateway",
            "gateway_name": "gw",
            "router_auth_token": "TOP_SECRET_TOKEN_99",
        },
    ):
        with pytest.raises(ValidationError) as exc_info:
            VerlSandboxToolConfig.model_validate(invalid_cfg)
        assert "TOP_SECRET_TOKEN_99" not in str(exc_info.value)
        assert "TOP_SECRET_TOKEN_99" not in repr(exc_info.value.errors())

    # Legacy HTTP wrapper ignores CDPATH and treats cwd="-" as literal directory "./-".
    fake_client = FakeAsyncSandboxClient(tmp_path, allow_process_options=False)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    cfg_dict = {
        "warm_pool_name": "verl-pool",
        "connection_mode": "direct",
        "api_url": "http://legacy-router.internal:8080",
        "default_env": {"CDPATH": "/"},
    }
    manager = SandboxSessionManager(VerlSandboxToolConfig.model_validate(cfg_dict), client_factory=factory)
    bash_tool = AgentSandboxBashTool(cfg_dict, session_manager=manager)
    file_tool = AgentSandboxFileTool(cfg_dict, session_manager=manager)
    agent = FakeAgentData("req-cdpath")

    await _simulate_agent_loop_call(
        file_tool,
        {"action": "write", "path": "tmp/local.txt", "content": "inside_sandbox"},
        agent,
    )
    await _simulate_agent_loop_call(
        file_tool,
        {"action": "write", "path": "-/dash.txt", "content": "dash_dir"},
        agent,
    )
    r_cdpath, _, _ = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "cat local.txt", "cwd": "tmp"},
        agent,
    )
    assert r_cdpath.text == "inside_sandbox"

    r_dash, _, _ = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "OLDPWD=/tmp; cat dash.txt", "cwd": "-"},
        agent,
    )
    assert r_dash.text == "dash_dir"


async def test_closing_records_accounting_cancellation_retention_and_state_invariants(
    tmp_path: Path,
) -> None:
    now = [100.0]
    delete_behavior: list[str] = ["ok"]  # "ok" | "error" | "cancel"

    class FaultInjectingClient(FakeAsyncSandboxClient):
        async def delete_sandbox(self, claim_name: str, namespace: str = "default") -> None:
            mode = delete_behavior[0]
            if mode == "error":
                raise RuntimeError("transient apiserver 503")
            if mode == "cancel":
                raise asyncio.CancelledError
            await super().delete_sandbox(claim_name, namespace=namespace)

    client = FaultInjectingClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FaultInjectingClient:
        return client

    manager = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool", ttl_s=20, idle_ttl_s=10.0),
        client_factory=factory,
        clock=lambda: now[0],
    )

    def assert_accounting_invariants() -> None:
        tracked = (
            {rec.claim_name for rec in manager._sessions.values() if not rec.deleted}
            | {rec.claim_name for rec in manager._closing_records.values() if not rec.deleted}
            | {claim_name for _, claim_name in manager.pending_delete_claims}
        )
        assert set(client.sandboxes.keys()) == tracked
        assert manager._session_locks == {}
        assert manager._creating_sessions == {}

    # 1. Hard-TTL expiry while old checkout is still in-flight moves old record to _closing_records
    #    and creates a replacement. Releasing the idle replacement MUST return False while the old
    #    closing record is still running, and clean up completely once the old checkout exits.
    old_entered = asyncio.Event()
    release_old = asyncio.Event()

    async def hold_old_checkout() -> str:
        async with manager.checkout("traj-1") as rec:
            old_entered.set()
            await release_old.wait()
            return rec.claim_name

    old_task = asyncio.create_task(hold_old_checkout())
    await old_entered.wait()
    assert_accounting_invariants()

    # Advance past hard ttl_s=20 so next checkout parks claim-0001 in _closing_records and creates claim-0002.
    now[0] += 25.0
    async with manager.checkout("traj-1") as replacement_rec:
        assert replacement_rec.claim_name == "sandbox-claim-0002"
    assert "sandbox-claim-0001" in client.sandboxes
    assert "sandbox-claim-0002" in client.sandboxes
    assert_accounting_invariants()

    # Releasing traj-1 deletes idle claim-0002, MUST return False because claim-0001 is still closing.
    assert await manager.release_session("traj-1") is False
    assert "sandbox-claim-0002" not in client.sandboxes
    assert "sandbox-claim-0001" in client.sandboxes
    assert_accounting_invariants()

    # 2. If asyncio.CancelledError interrupts deferred cleanup in _finish_checkout, the claim key
    #    MUST remain in pending_delete_claims so a subsequent release_session retries and deletes it.
    delete_behavior[0] = "cancel"
    release_old.set()
    with pytest.raises(asyncio.CancelledError):
        await old_task
    assert ("default", "sandbox-claim-0001") in manager.pending_delete_claims
    assert "sandbox-claim-0001" in client.sandboxes
    assert_accounting_invariants()

    delete_behavior[0] = "ok"
    assert await manager.release_session("traj-1") is True
    assert client.sandboxes == {}
    assert manager.pending_delete_claims == []
    assert_accounting_invariants()

    # 3. Force-deleting an in-flight claim that fails first, gets retried cleanly in the
    #    background, and later exits checkout during a 503 outage must NOT resurrect the deleted key.
    f_entered = asyncio.Event()
    f_exit = asyncio.Event()

    async def hold_forced() -> None:
        async with manager.checkout("traj-ghost") as rec:
            assert rec.claim_name == "sandbox-claim-0003"
            f_entered.set()
            await f_exit.wait()
            raise SandboxNotFoundError("already force-deleted")

    f_task = asyncio.create_task(hold_forced())
    await f_entered.wait()

    delete_behavior[0] = "error"
    assert await manager.release_session("traj-ghost", force=True) is False
    assert ("default", "sandbox-claim-0003") in manager.pending_delete_claims
    assert_accounting_invariants()

    # Background checkout retries and deletes claim-0003 cleanly.
    delete_behavior[0] = "ok"
    async with manager.checkout("traj-other"):
        pass
    assert ("default", "sandbox-claim-0003") not in manager.pending_delete_claims
    assert "sandbox-claim-0003" not in client.sandboxes
    assert await manager.release_session("traj-other") is True
    assert_accounting_invariants()

    # Now the old forced checkout exits during another transient 503; claim-0003 must NOT come back.
    delete_behavior[0] = "error"
    f_exit.set()
    with pytest.raises(SandboxNotFoundError):
        await f_task
    assert manager.pending_delete_claims == []
    assert client.sandboxes == {}
    assert_accounting_invariants()

    # 4. Contradictory release flags, premature eviction on invalid checkout args,
    #    empty stdout with reward_parse_stdout=True, failed-validation release preservation,
    #    clean extra_fields on unique request_ids, multi-fence code preservation, and close()
    #    waiting for in-flight delete_sandbox calls before closing client.
    with pytest.raises(ValueError, match="only_if_idle and force"):
        await manager.release_session("traj-1", only_if_idle=True, force=True)

    delete_behavior[0] = "ok"
    cap1_mgr = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool", max_active_sessions=1),
        client_factory=factory,
    )
    async with cap1_mgr.checkout("healthy"):
        pass
    with pytest.raises(ValueError):
        async with cap1_mgr.checkout("bad-ttl", ttl_s=-5):
            pass
    assert cap1_mgr.active_session_ids == ["healthy"]

    # Non-det request_id leaves empty extra_fields untouched; bad parameters before checkout do not release session.
    stateless_tool = AgentSandboxBashTool(
        {"warm_pool_name": "verl-pool", "reuse_across_turns": False},
        session_manager=cap1_mgr,
    )
    normal_agent = FakeAgentData("unique-req-42")
    bad_iid, _ = await stateless_tool.create(session_id="healthy")
    await stateless_tool.execute(bad_iid, "not-a-dict", agent_data=normal_agent)  # type: ignore[arg-type]
    await stateless_tool.release(bad_iid)
    assert cap1_mgr.active_session_ids == ["healthy"]

    keep_mgr = SandboxSessionManager(VerlSandboxToolConfig(warm_pool_name="verl-pool"), client_factory=factory)
    empty_reward_tool = AgentSandboxBashTool(
        {"warm_pool_name": "verl-pool", "reward_command": "true", "reward_parse_stdout": True},
        session_manager=keep_mgr,
    )
    await _simulate_agent_loop_call(empty_reward_tool, {"command": "echo hi"}, normal_agent)
    assert normal_agent.extra_fields == {}
    assert await empty_reward_tool.calc_reward("unique-req-42") == 0.0

    from k8s_agent_sandbox_verl.tools import _strip_code_fences

    multi_block = "```python\na = 1\n```\n```python\nb = 2\n```"
    assert _strip_code_fences(multi_block) == multi_block

    with pytest.raises(ValidationError):
        VerlSandboxToolConfig.model_validate({"warm_pool_name": "p", "command_timeout_s": 1e308})

    # 5. Pure public-API schedule: close() waits for an in-flight _finish_checkout delete_sandbox
    #    before calling client.close(), and cancelling close() mid-drain preserves _closing_client
    #    so retrying close() cleanly closes the underlying client once deletes finish.
    del_started = asyncio.Event()
    unblock_del = asyncio.Event()
    s2_retry_started = asyncio.Event()
    s2_retry_finish = asyncio.Event()
    attempts: dict[str, int] = {}
    close_calls = 0

    class DrainCheckClient(FakeAsyncSandboxClient):
        async def delete_sandbox(self, claim_name: str, namespace: str = "default") -> None:
            attempts[claim_name] = attempts.get(claim_name, 0) + 1
            attempt = attempts[claim_name]
            if claim_name == "sandbox-claim-0001":
                if not s1_exit.is_set():
                    raise RuntimeError("transient 503 on claim-1 while s1 active")
                del_started.set()
                await unblock_del.wait()
                assert not self.closed
                await super().delete_sandbox(claim_name, namespace=namespace)
                return
            if claim_name == "sandbox-claim-0002":
                if attempt == 1:
                    raise RuntimeError("transient 503 on claim-2")
                if attempt == 2:
                    s2_retry_started.set()
                    await s2_retry_finish.wait()
            await super().delete_sandbox(claim_name, namespace=namespace)

        async def close(self) -> None:
            nonlocal close_calls
            close_calls += 1
            await super().close()

    drain_client = DrainCheckClient(tmp_path / "drain")

    async def drain_factory(_: VerlSandboxToolConfig) -> DrainCheckClient:
        return drain_client

    drain_mgr = SandboxSessionManager(
        VerlSandboxToolConfig(warm_pool_name="verl-pool"),
        client_factory=drain_factory,
    )
    s1_ready = asyncio.Event()
    s1_exit = asyncio.Event()

    async def run_s1() -> None:
        async with drain_mgr.checkout("s1"):
            s1_ready.set()
            await s1_exit.wait()

    t1 = asyncio.create_task(run_s1())
    await asyncio.wait_for(s1_ready.wait(), timeout=2.0)
    assert await drain_mgr.release_session("s1") is False
    async with drain_mgr.checkout("s2"):
        pass

    close_task = asyncio.create_task(drain_mgr.close())
    await asyncio.wait_for(s2_retry_started.wait(), timeout=2.0)
    s1_exit.set()
    await asyncio.wait_for(del_started.wait(), timeout=2.0)
    s2_retry_finish.set()
    await asyncio.sleep(0.02)
    # close_task is now parked inside await self._deletes_drained.wait() with close_calls == 0.
    assert not close_task.done()
    assert close_calls == 0

    close_task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await close_task
    assert close_calls == 0

    retry_close = asyncio.create_task(drain_mgr.close())
    await asyncio.sleep(0.02)
    assert not retry_close.done()
    assert close_calls == 0

    unblock_del.set()
    await asyncio.wait_for(asyncio.gather(retry_close, t1), timeout=2.0)
    assert drain_client.closed is True
    assert close_calls == 1


async def test_zero_extra_fields_mutation_cross_loop_isolation_not_ready_eviction_and_bounds(
    tmp_path: Path,
) -> None:
    from collections.abc import Iterator, Mapping
    import threading

    from k8s_agent_sandbox.exceptions import SandboxNotReadyError

    from k8s_agent_sandbox_verl import resolve_trajectory_session_id

    class CustomMapping(Mapping[str, Any]):
        def __init__(self, data: dict[str, Any]) -> None:
            self._data = data

        def __getitem__(self, key: str) -> Any:
            return self._data[key]

        def __iter__(self) -> Iterator[str]:
            return iter(self._data)

        def __len__(self) -> int:
            return len(self._data)

    fake_client = FakeAsyncSandboxClient(tmp_path)

    async def factory(_: VerlSandboxToolConfig) -> FakeAsyncSandboxClient:
        return fake_client

    # 1. Custom Mapping (such as OmegaConf DictConfig) works across config, create_kwargs, and parameters;
    #    non-mapping create_kwargs returns a structured TypeError instead of silently dropping session_id.
    mapped_cfg = CustomMapping({
        "warm_pool_name": "verl-pool",
        "claim_labels": CustomMapping({"env": "rl"}),
        "default_env": CustomMapping({"STAGE": "rollout"}),
    })
    bash_tool = AgentSandboxBashTool(mapped_cfg, client_factory=factory)

    # 2. Both full_determinism=True ("det-0") and overridden session_id leave agent_data.extra_fields
    #    completely untouched (preventing multi-worker DataProto.concat key mismatches and Turn 1->2
    #    extra_fields merge skips) while resolving consistently across turns and release_request().
    det_agent = FakeAgentData("det-0")
    override_agent = FakeAgentData("req-orig")

    r_det, _, m_det = await _simulate_agent_loop_call(
        bash_tool,
        CustomMapping({"command": "echo det_ok"}),
        det_agent,
    )
    assert r_det.text == "det_ok"
    assert det_agent.extra_fields == {}
    assert resolve_trajectory_session_id(det_agent).startswith("det-0-")

    r_ov, _, _ = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo ov_ok"},
        override_agent,
        create_kwargs=CustomMapping({"session_id": "custom-s99"}),
    )
    assert r_ov.text == "ov_ok"
    assert override_agent.extra_fields == {}
    assert resolve_trajectory_session_id(override_agent) == "custom-s99"

    _, _, bad_ck_m = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo x"},
        FakeAgentData("req-bad-ck"),
        create_kwargs="not-a-mapping",  # type: ignore[arg-type]
    )
    assert bad_ck_m["error"] == "TypeError"

    # 3. Real tunnel dead-pod error modes: SandboxNotReadyError, SandboxPortForwardError,
    #    and router-tunnel gRPC RuntimeError / REST 502 SandboxRequestError paired with
    #    sandbox.status() != "SandboxReady" invalidate and self-heal, while healthy 404s stay cached.
    from k8s_agent_sandbox.exceptions import SandboxPortForwardError, SandboxRequestError

    rec_det = bash_tool.session_manager.get_record(resolve_trajectory_session_id(det_agent))
    assert rec_det is not None
    old_claim = m_det["claim_name"]

    async def raise_not_ready(*_a: Any, **_kw: Any) -> ExecutionResult:
        raise SandboxNotReadyError("sandbox pod IP not resolved yet")

    rec_det.sandbox.commands.run = raise_not_ready  # type: ignore[union-attr,method-assign]
    _, _, nr_m = await _simulate_agent_loop_call(bash_tool, {"command": "echo lost"}, det_agent)
    assert nr_m["error"] == "SandboxNotReadyError"
    r_recov, _, m_recov = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo healed"},
        det_agent,
    )
    assert r_recov.text == "healed"
    assert m_recov["claim_name"] != old_claim

    # When gRPC raises bare RuntimeError (StatusCode.UNAVAILABLE) or REST raises SandboxRequestError (502),
    # healthy status() == "SandboxReady" keeps the session, whereas "SandboxNotFound" evicts and heals.
    rec_router = bash_tool.session_manager.get_record(resolve_trajectory_session_id(det_agent))
    assert rec_router is not None
    claim_before_transient = rec_router.claim_name
    orig_run = rec_router.sandbox.commands.run  # type: ignore[union-attr]

    async def raise_grpc_unavailable(*_a: Any, **_kw: Any) -> ExecutionResult:
        raise RuntimeError("sandboxd process service failed (StatusCode.UNAVAILABLE): backend gone")

    rec_router.sandbox.commands.run = raise_grpc_unavailable  # type: ignore[union-attr,method-assign]
    _, _, blip_m = await _simulate_agent_loop_call(bash_tool, {"command": "echo blip"}, det_agent)
    assert blip_m["error"] == "RuntimeError"
    assert bash_tool.session_manager.get_record(resolve_trajectory_session_id(det_agent)) is rec_router

    rec_router.sandbox.k8s_status = ("SandboxNotFound", "Sandbox object not found")  # type: ignore[attr-defined]
    _, _, dead_m = await _simulate_agent_loop_call(bash_tool, {"command": "echo dead"}, det_agent)
    assert dead_m["error"] == "RuntimeError"
    assert bash_tool.session_manager.get_record(resolve_trajectory_session_id(det_agent)) is None

    rec_router.sandbox.commands.run = orig_run  # type: ignore[union-attr,method-assign]
    r_healed2, _, m_healed2 = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo healed_after_router_unavailable"},
        det_agent,
    )
    assert r_healed2.text == "healed_after_router_unavailable"
    assert m_healed2["claim_name"] != claim_before_transient

    # SandboxPortForwardError checks sandbox.status() first: a transient router/tunnel
    # failure while SandboxReady preserves the workspace, whereas SandboxNotFound evicts and heals.
    rec_pf = bash_tool.session_manager.get_record(resolve_trajectory_session_id(det_agent))
    assert rec_pf is not None
    claim_before_pf = rec_pf.claim_name
    orig_pf_run = rec_pf.sandbox.commands.run  # type: ignore[union-attr]

    async def raise_pf_dead(*_a: Any, **_kw: Any) -> ExecutionResult:
        raise SandboxPortForwardError("port-forward exited before ready")

    rec_pf.sandbox.commands.run = raise_pf_dead  # type: ignore[union-attr,method-assign]
    _, _, pf_alive_m = await _simulate_agent_loop_call(bash_tool, {"command": "echo pf_blip"}, det_agent)
    assert pf_alive_m["error"] == "SandboxPortForwardError"
    assert bash_tool.session_manager.get_record(resolve_trajectory_session_id(det_agent)) is rec_pf

    rec_pf.sandbox.k8s_status = ("SandboxNotFound", "pod deleted")  # type: ignore[attr-defined]
    _, _, pf_m = await _simulate_agent_loop_call(bash_tool, {"command": "echo pf_dead"}, det_agent)
    assert pf_m["error"] == "SandboxPortForwardError"
    assert bash_tool.session_manager.get_record(resolve_trajectory_session_id(det_agent)) is None

    rec_pf.sandbox.commands.run = orig_pf_run  # type: ignore[union-attr,method-assign]
    r_healed3, _, m_healed3 = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo healed_after_pf"},
        det_agent,
    )
    assert r_healed3.text == "healed_after_pf"
    assert m_healed3["claim_name"] != claim_before_pf

    # REST 502 SandboxRequestError with SandboxNotFound also evicts and heals, whereas a 404
    # SandboxRequestError (missing file inside a live sandbox) skips status() probing altogether.
    rec_502 = bash_tool.session_manager.get_record(resolve_trajectory_session_id(det_agent))
    assert rec_502 is not None
    claim_before_502 = rec_502.claim_name
    status_probe_calls = 0

    async def tracked_status() -> tuple[str, str]:
        nonlocal status_probe_calls
        status_probe_calls += 1
        return ("SandboxNotFound", "gone")

    rec_502.sandbox.status = tracked_status  # type: ignore[method-assign]

    async def raise_404(*_a: Any, **_kw: Any) -> ExecutionResult:
        raise SandboxRequestError("404 File not found", status_code=404)

    rec_502.sandbox.commands.run = raise_404  # type: ignore[union-attr,method-assign]
    _, _, m_404 = await _simulate_agent_loop_call(bash_tool, {"command": "echo 404"}, det_agent)
    assert m_404["error"] == "SandboxRequestError"
    assert status_probe_calls == 0
    assert bash_tool.session_manager.get_record(resolve_trajectory_session_id(det_agent)) is rec_502

    async def raise_502(*_a: Any, **_kw: Any) -> ExecutionResult:
        raise SandboxRequestError("502 Bad Gateway", status_code=502)

    rec_502.sandbox.commands.run = raise_502  # type: ignore[union-attr,method-assign]
    _, _, m_502 = await _simulate_agent_loop_call(bash_tool, {"command": "echo 502"}, det_agent)
    assert m_502["error"] == "SandboxRequestError"
    assert status_probe_calls == 1
    r_healed4, _, m_healed4 = await _simulate_agent_loop_call(
        bash_tool,
        {"command": "echo healed_after_502"},
        det_agent,
    )
    assert r_healed4.text == "healed_after_502"
    assert m_healed4["claim_name"] != claim_before_502

    # 4. api_url is rejected outside direct mode and rejects embedded userinfo credentials with 0 leak.
    for bad_url_cfg in (
        {"warm_pool_name": "p", "api_url": "http://unused:8080"},
        {
            "warm_pool_name": "p",
            "connection_mode": "direct",
            "api_url": "http://admin:SUPER_SECRET_PW_77@router:8080",
        },
    ):
        with pytest.raises(ValidationError) as exc_info:
            VerlSandboxToolConfig.model_validate(bad_url_cfg)
        assert "SUPER_SECRET_PW_77" not in str(exc_info.value)
        assert "SUPER_SECRET_PW_77" not in repr(exc_info.value.errors())

    # 5. High-concurrency pending handles awaiting their first execute() retain all create_kwargs
    #    overrides (such as session_id and warm_pool_name) until release() is called.
    pending_handles: list[str] = []
    for idx in range(5000):
        hid, _ = await bash_tool.create(create_kwargs={"session_id": f"pending-sess-{idx}"})
        pending_handles.append(hid)
    first_hid = pending_handles[0]
    first_agent = FakeAgentData("fallback-req-0")
    r_first, _, _ = await bash_tool.execute(first_hid, {"command": "echo preserved"}, agent_data=first_agent)
    assert r_first.text == "preserved"
    assert resolve_trajectory_session_id(first_agent) == "pending-sess-0"
    for hid in pending_handles:
        await bash_tool.release(hid)
    assert len(bash_tool._invocations) == 0

    # 6. Cross-event-loop release_request() / close_all_shared() never touches another thread's loop.
    other_loop_error: list[BaseException] = []
    other_started = threading.Event()
    allow_other_exit = threading.Event()

    def run_other_loop() -> None:
        loop2 = asyncio.new_event_loop()
        asyncio.set_event_loop(loop2)

        async def body() -> None:
            t_other = AgentSandboxBashTool({"warm_pool_name": "verl-pool"}, client_factory=factory)
            await _simulate_agent_loop_call(
                t_other,
                {"command": "echo loop2"},
                FakeAgentData("shared-cross-loop-id"),
            )
            other_started.set()
            await asyncio.to_thread(allow_other_exit.wait)
            assert t_other.session_manager.active_session_ids == ["shared-cross-loop-id"]
            await SandboxSessionManager.close_all_shared()

        try:
            loop2.run_until_complete(body())
        except BaseException as exc:
            other_loop_error.append(exc)
        finally:
            loop2.close()

    worker_thread = threading.Thread(target=run_other_loop)
    worker_thread.start()
    assert other_started.wait(timeout=5.0)
    # Calling release_request and close_all_shared on the main loop must NOT touch loop2's manager.
    assert await SandboxSessionManager.release_request("shared-cross-loop-id") == 0
    await SandboxSessionManager.close_all_shared()
    allow_other_exit.set()
    worker_thread.join(timeout=5.0)
    assert other_loop_error == []
