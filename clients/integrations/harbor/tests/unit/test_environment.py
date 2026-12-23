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

"""The environment against Harbor's real base class, with fake clients."""

from __future__ import annotations

import json
from pathlib import Path

import pytest
from harbor.environments.base import BaseEnvironment
from harbor.environments.capabilities import EnvironmentCapabilities
from harbor.models.task.config import EnvironmentConfig
from harbor.models.trial.config import ResourceMode

from k8s_agent_sandbox_harbor import AgentSandboxEnvironment, ImageUnavailableError
from k8s_agent_sandbox_harbor.labels import LABEL_ENVIRONMENT, LABEL_MANAGED_BY, LABEL_TRIAL
from k8s_agent_sandbox_harbor.templates import POOLS, TEMPLATES

SESSION = "hello-world__bZZeEkw__env"


def make_env(task_dir: Path, trial_paths, env_config, **kwargs) -> AgentSandboxEnvironment:
    return AgentSandboxEnvironment(
        environment_dir=task_dir / "task" / "environment", environment_name="hello-world",
        session_id=SESSION, trial_paths=trial_paths, task_env_config=env_config, **kwargs)


def test_is_a_harbor_environment_with_static_capabilities(task_dir, trial_paths, env_config):
    env = make_env(task_dir, trial_paths, env_config, namespace="harbor")
    assert isinstance(env, BaseEnvironment) and env.type() == "agent-sandbox"
    assert env.capabilities == EnvironmentCapabilities(
        disable_internet=True, network_allowlist=True, network_allowlist_ipv4_addresses=True,
        network_allowlist_ipv6_addresses=True, network_allowlist_ipv4_cidrs=True,
        network_allowlist_ipv6_cidrs=True)
    assert env.resource_capabilities().fractional_cpus is True
    assert env.options.namespace == "harbor"
    assert env.image == "alexgshaw/hello-world:v1"
    assert env.claim_name.startswith("hb-trial-") and len(env.claim_name) <= 63


async def test_ip_allowlist_becomes_ipblock_egress_and_hostnames_are_rejected(
        task_dir, trial_paths, env_config, fake_clients):
    from harbor.models.task.config import NetworkMode, NetworkPolicy

    policy = NetworkPolicy(network_mode=NetworkMode.ALLOWLIST,
                           allowed_hosts=["10.1.2.3", "192.168.0.0/16", "2001:db8::1"])
    env = make_env(task_dir, trial_paths, env_config, network_policy=policy,
                   allowed_cidrs="10.1.2.3/32,192.168.0.0/16")
    await env.start(force_build=False)
    template = fake_clients["custom"].objects[(TEMPLATES, env._pool)]
    # Only the listed addresses, no DNS and no public egress.
    assert template["spec"]["networkPolicy"] == {"ingress": [], "egress": [{"to": [
        {"ipBlock": {"cidr": "10.1.2.3/32"}}, {"ipBlock": {"cidr": "192.168.0.0/16"}},
        {"ipBlock": {"cidr": "2001:db8::1/128"}}]}]}

    # A private range the operator did not list is refused before a claim exists.
    with pytest.raises(ValueError, match="reaches private"):
        make_env(task_dir, trial_paths, env_config, network_policy=policy)

    # A NetworkPolicy cannot express hostnames, so Harbor refuses them at construction.
    with pytest.raises(ValueError, match="hostnames"):
        make_env(task_dir, trial_paths, env_config, network_policy=NetworkPolicy(
            network_mode=NetworkMode.ALLOWLIST, allowed_hosts=["pypi.org"]))


async def test_no_network_task_gets_a_template_with_no_egress(
        task_dir, trial_paths, env_config, fake_clients):
    from harbor.models.task.config import NetworkMode, NetworkPolicy

    policy = NetworkPolicy(network_mode=NetworkMode.NO_NETWORK)
    env = make_env(task_dir, trial_paths, env_config, network_policy=policy)
    assert env.capabilities.disable_internet is True
    await env.start(force_build=False)
    template = fake_clients["custom"].objects[(TEMPLATES, env._pool)]
    assert template["spec"]["networkPolicy"] == {"ingress": [], "egress": []}


def test_validate_definition_rejects_compose_and_imageless_tasks(task_dir, trial_paths, env_config):
    env_dir = task_dir / "task" / "environment"
    (env_dir / "docker-compose.yaml").write_text("services: {}")
    with pytest.raises(ValueError, match="docker-compose"):
        make_env(task_dir, trial_paths, env_config)
    (env_dir / "docker-compose.yaml").unlink()
    with pytest.raises(ImageUnavailableError, match="image_map"):
        make_env(task_dir, trial_paths, EnvironmentConfig(cpus=1, memory_mb=1024))
    (env_dir / "Dockerfile").unlink()
    with pytest.raises(FileNotFoundError):
        make_env(task_dir, trial_paths, EnvironmentConfig(cpus=1, memory_mb=1024))


def test_resources_follow_task_and_multipliers(task_dir, trial_paths):
    cfg = EnvironmentConfig(docker_image="i", cpus=0.5, memory_mb=4096, storage_mb=10240)
    r = make_env(task_dir, trial_paths, cfg, memory_limit_multiplier="1.5")._resources()
    assert (r.cpu_request, r.cpu_limit) == ("500m", "500m")
    assert (r.memory_request, r.memory_limit, r.storage_request) == ("4096Mi", "6144Mi", "10240Mi")
    r0 = make_env(task_dir, trial_paths, cfg, cpu_limit_multiplier="0", memory_limit_multiplier="0")._resources()
    assert r0.cpu_limit is None and r0.memory_limit is None
    # Harbor's explicit policies win over the multipliers.
    r_lim = make_env(task_dir, trial_paths, cfg, cpu_enforcement_policy=ResourceMode.LIMIT,
                     memory_enforcement_policy=ResourceMode.IGNORE)._resources()
    assert (r_lim.cpu_request, r_lim.cpu_limit, r_lim.memory_request, r_lim.memory_limit) == \
        (None, "500m", None, None)


async def test_start_exec_files_stop_lifecycle(task_dir, trial_paths, env_config, fake_clients):
    env = make_env(task_dir, trial_paths, env_config, namespace="harbor", warm_replicas="1",
                   claim_ttl_s="7200")
    await env.start(force_build=False)

    # One template + pool for the image, one claim for the trial, with the labels.
    custom, sc, transport = fake_clients["custom"], fake_clients["sandbox_client"], fake_clients["transport"]
    assert {p for p, _ in custom.objects} == {TEMPLATES, POOLS}
    (claim,) = sc.created
    assert claim["warmpool"] == env._pool and claim["namespace"] == "harbor"
    assert claim["shutdown_after_seconds"] == 7200 and claim["claim_name"] == env.claim_name
    assert claim["labels"][LABEL_TRIAL] == SESSION and claim["labels"][LABEL_ENVIRONMENT] == "hello-world"
    assert LABEL_MANAGED_BY in claim["labels"]
    assert transport.ready_waits == 1 and transport.pod == "sb-1-pod"
    # The session user is probed first; then Harbor's standard directories are
    # created as root. The local stand-in runs as this process's user: on a
    # root CI runner the su wrapper is dropped, elsewhere Harbor's "root" stays.
    import os
    assert transport.execs[0]["script"] == "id -u" and transport.execs[0]["user"] is None
    first = transport.execs[1]
    expected_user = None if os.getuid() == 0 else "root"
    assert first["user"] == expected_user and "mkdir -p" in first["script"] and "/logs/agent" in first["script"]
    assert (transport.root / "logs" / "verifier").is_dir() and (transport.root / "tests").is_dir()

    # exec resolves cwd from the Dockerfile WORKDIR and merges persistent env.
    env._persistent_env = {"IS_SANDBOX": "1"}
    r = await env.exec("echo $IS_SANDBOX-$EXTRA", env={"EXTRA": "e"}, timeout_sec=5)
    assert r.return_code == 0 and r.stdout.strip() == "1-e"
    last = transport.execs[-1]
    assert last["cwd"] == "/app" and last["timeout_sec"] == 5 and last["user"] is None
    with env.with_default_user("agent"):
        await env.exec("true")
    assert transport.execs[-1]["user"] == "agent"

    # Files round-trip through the tar paths.
    local = task_dir / "tests"
    (local / "sub").mkdir(parents=True)
    (local / "test.sh").write_text("#!/bin/sh\necho ok\n")
    (local / "sub" / "x").write_text("x")
    await env.upload_dir(local, "/tests")
    assert (transport.root / "tests" / "sub" / "x").read_text() == "x"
    await env.upload_file(local / "test.sh", "/solution/run.sh")
    assert (transport.root / "solution" / "run.sh").read_text().startswith("#!/bin/sh")
    out = task_dir / "down"
    await env.download_dir("/tests", out)
    assert (out / "test.sh").exists() and (out / "sub" / "x").read_text() == "x"
    await env.download_file("/solution/run.sh", task_dir / "run-copy.sh")
    assert (task_dir / "run-copy.sh").read_text().startswith("#!/bin/sh")

    # Timings exist and stop deletes the claim once.
    assert set(env.timings()) >= {"template_s", "claim_ready_s", "exec_ready_s", "exec_count"}
    await env.stop(delete=True)
    assert sc.sandboxes[0].terminated == 1
    await env.stop(delete=True)                     # idempotent
    assert sc.sandboxes[0].terminated == 1
    with pytest.raises(RuntimeError, match="not started"):
        await env.exec("true")


async def test_stop_without_delete_keeps_the_claim(task_dir, trial_paths, env_config, fake_clients):
    env = make_env(task_dir, trial_paths, env_config)
    await env.start(force_build=False)
    await env.stop(delete=False)
    assert fake_clients["sandbox_client"].sandboxes[0].terminated == 0


async def test_stop_retries_a_failed_terminate(task_dir, trial_paths, env_config, fake_clients, monkeypatch):
    import k8s_agent_sandbox_harbor.environment as mod

    sleeps: list[float] = []

    async def no_sleep(seconds):
        sleeps.append(seconds)

    monkeypatch.setattr(mod.asyncio, "sleep", no_sleep)
    env = make_env(task_dir, trial_paths, env_config)
    await env.start(force_build=False)
    sb = fake_clients["sandbox_client"].sandboxes[0]
    sb._fail = 2
    await env.stop(delete=True)
    assert sb.terminated == 1 and sleeps == [2, 4]


async def test_stop_does_not_sleep_after_the_last_failed_terminate(task_dir, trial_paths, env_config,
                                                                   fake_clients, monkeypatch):
    import k8s_agent_sandbox_harbor.environment as mod

    sleeps: list[float] = []

    async def no_sleep(seconds):
        sleeps.append(seconds)

    monkeypatch.setattr(mod.asyncio, "sleep", no_sleep)
    env = make_env(task_dir, trial_paths, env_config)
    await env.start(force_build=False)
    sb = fake_clients["sandbox_client"].sandboxes[0]
    sb._fail = 3
    await env.stop(delete=True)
    assert sb.terminated == 0 and sleeps == [2, 4]            # nothing follows the third attempt


async def test_prebuilt_task_without_dockerfile_uploads_environment_dir(task_dir, trial_paths,
                                                                        env_config, fake_clients):
    env_dir = task_dir / "task" / "environment"
    (env_dir / "Dockerfile").unlink()
    (env_dir / "data.txt").write_text("seed")
    cfg = EnvironmentConfig(docker_image="alexgshaw/x:1", cpus=1, memory_mb=1024, workdir="/work")
    env = make_env(task_dir, trial_paths, cfg)
    await env.start(force_build=False)
    assert (fake_clients["transport"].root / "work" / "data.txt").read_text() == "seed"


async def test_two_trials_of_one_task_share_the_template(task_dir, trial_paths, env_config, fake_clients):
    a = make_env(task_dir, trial_paths, env_config)
    b = AgentSandboxEnvironment(environment_dir=task_dir / "task" / "environment",
                                environment_name="hello-world", session_id="other__env",
                                trial_paths=trial_paths, task_env_config=env_config)
    await a.start(force_build=False)
    await b.start(force_build=False)
    custom = fake_clients["custom"]
    assert len([c for c in custom.calls if c[0] == "create"]) == 2       # template + pool, once
    assert a.claim_name != b.claim_name and a._pool == b._pool


async def test_write_timings_lands_in_the_sandbox(task_dir, trial_paths, env_config, fake_clients):
    env = make_env(task_dir, trial_paths, env_config)
    await env.start(force_build=False)
    await env.write_timings("/logs/agent-sandbox/timings.json")
    data = json.loads((fake_clients["transport"].root / "logs" / "agent-sandbox" / "timings.json").read_text())
    assert "claim_ready_s" in data


def test_dockerfile_workdir_parsing():
    from k8s_agent_sandbox_harbor.environment import dockerfile_workdir
    assert dockerfile_workdir("FROM x\nWORKDIR /app\n") == "/app"
    assert dockerfile_workdir("FROM x\nWORKDIR /app\nworkdir src\n") == "/app/src"
    assert dockerfile_workdir("FROM x\nWORKDIR $HOME/app\n") is None
    assert dockerfile_workdir("FROM x\nRUN true\n") is None
    # A build stage's WORKDIR does not carry into a final stage built from an image.
    assert dockerfile_workdir("FROM a AS build\nWORKDIR /src\nFROM b\nCOPY --from=build /src/x /x\n") is None
    assert dockerfile_workdir("FROM a AS build\nWORKDIR /src\nfrom b\nWORKDIR /app\n") == "/app"
    # A stage built from an earlier stage inherits its WORKDIR, by name or by index.
    assert dockerfile_workdir("FROM ubuntu AS base\nWORKDIR /app\nFROM base\nWORKDIR src\n") == "/app/src"
    assert dockerfile_workdir("FROM ubuntu AS Base\nWORKDIR /app\nFROM --platform=linux/amd64 base AS final\n") == "/app"
    assert dockerfile_workdir("FROM a\nWORKDIR /zero\nFROM b\nWORKDIR /one\nFROM 0\n") == "/zero"
    # A relative WORKDIR on top of an image's unknown one cannot be resolved.
    assert dockerfile_workdir("FROM x\nWORKDIR src\n") is None
    assert dockerfile_workdir("FROM x\nWORKDIR $HOME/app\nWORKDIR src\n") is None


class _Groups:
    def __init__(self, names):
        self.groups = [type("G", (), {"name": n})() for n in names]


def _patch_kube(monkeypatch, *, groups=None, error=None, incluster=False):
    """Stand in for the kubernetes config loader and the discovery API."""
    from kubernetes import client as sync_client
    from kubernetes import config as sync_config

    calls = {}

    def load_kube_config(context=None, client_configuration=None):
        calls["context"] = context
        client_configuration.host = "https://api.example"

    def load_incluster_config(client_configuration=None):
        if not incluster:
            raise sync_config.ConfigException("not in cluster")

    class FakeApis:
        def __init__(self, api_client):
            pass

        def get_api_versions(self, _request_timeout=None):
            calls["timeout"] = _request_timeout
            if error:
                raise error
            return _Groups(groups or [])

    monkeypatch.setattr(sync_config, "load_kube_config", load_kube_config)
    monkeypatch.setattr(sync_config, "load_incluster_config", load_incluster_config)
    monkeypatch.setattr(sync_client, "ApisApi", FakeApis)
    return calls


def test_preflight_passes_with_the_crds_and_bounds_the_call(monkeypatch):
    calls = _patch_kube(monkeypatch, groups=["apps", "extensions.agents.x-k8s.io"])
    monkeypatch.setenv("K8S_SANDBOX_HARBOR_KUBE_CONTEXT", "prod")
    AgentSandboxEnvironment.preflight()
    assert calls == {"context": "prod", "timeout": 15}


def test_preflight_honors_kube_context_from_kwargs(monkeypatch):
    calls = _patch_kube(monkeypatch, groups=["extensions.agents.x-k8s.io"])
    monkeypatch.delenv("K8S_SANDBOX_HARBOR_KUBE_CONTEXT", raising=False)
    kwargs = {"kube_context": "staging"}
    AgentSandboxEnvironment.preflight(kwargs=kwargs)
    assert calls["context"] == "staging"
    assert kwargs == {"kube_context": "staging"}


def test_preflight_fails_without_the_crds(monkeypatch):
    _patch_kube(monkeypatch, groups=["apps"])
    with pytest.raises(SystemExit, match="extensions.agents.x-k8s.io"):
        AgentSandboxEnvironment.preflight()


def test_preflight_unreachable_named_context_fails_but_current_context_only_warns(monkeypatch, caplog):
    _patch_kube(monkeypatch, error=TimeoutError("connect timeout"))
    monkeypatch.delenv("K8S_SANDBOX_HARBOR_KUBE_CONTEXT", raising=False)
    with caplog.at_level("WARNING"):
        AgentSandboxEnvironment.preflight()                 # warns, does not exit
    assert "cannot reach the API server of the current context" in caplog.text
    monkeypatch.setenv("K8S_SANDBOX_HARBOR_KUBE_CONTEXT", "prod")
    with pytest.raises(SystemExit, match="cannot reach the API server of prod"):
        AgentSandboxEnvironment.preflight()


def test_preflight_in_cluster_error_names_the_in_cluster_server(monkeypatch):
    _patch_kube(monkeypatch, error=TimeoutError("connect timeout"), incluster=True)
    with pytest.raises(SystemExit, match="cannot reach the in-cluster API server"):
        AgentSandboxEnvironment.preflight(kwargs={"kube_context": "staging"})


async def test_root_session_skips_su_for_root_requests(task_dir, trial_paths, env_config, fake_clients):
    env = make_env(task_dir, trial_paths, env_config)
    await env.start(force_build=False)
    env._uid = 0                                            # as on a real root sandbox
    await env.exec("true", user="root")
    await env.exec("true", user=0)
    await env.exec("true", user="agent")
    users = [e["user"] for e in fake_clients["transport"].execs[-3:]]
    assert users == [None, None, "agent"]
    env._uid = 1000
    await env.exec("true", user="root")
    assert fake_clients["transport"].execs[-1]["user"] == "root"


async def test_start_fails_when_the_directories_cannot_be_created(task_dir, trial_paths, env_config,
                                                                   fake_clients, monkeypatch):
    transport = fake_clients["transport"]
    real_exec = transport.exec

    async def failing_exec(script, **kw):
        if "mkdir -p" in script:
            from harbor.environments.base import ExecResult
            return ExecResult(stdout="", stderr="su: Authentication failure", return_code=1)
        return await real_exec(script, **kw)

    monkeypatch.setattr(transport, "exec", failing_exec)
    env = make_env(task_dir, trial_paths, env_config)
    with pytest.raises(RuntimeError, match="Authentication failure"):
        await env.start(force_build=False)


async def test_close_clients_closes_the_api_client_and_executor():
    import concurrent.futures

    from k8s_agent_sandbox_harbor import _clients as mod
    from k8s_agent_sandbox_harbor.options import EnvironmentOptions
    from k8s_agent_sandbox_harbor.templates import TemplateStore

    class Closable:
        closed = 0

        async def close(self):
            self.closed += 1

    api, sc = Closable(), Closable()
    ex = concurrent.futures.ThreadPoolExecutor(max_workers=1)
    mod._clients[("ctx", "ns")] = mod.Clients(sandbox_client=sc, custom_objects=object(),
                                             core_v1_factory=lambda: None, executor=ex,
                                             templates=TemplateStore(object(), "ns", EnvironmentOptions()),
                                             api_client=api)
    await mod.close_clients()
    assert api.closed == 1 and sc.closed == 1 and mod._clients == {} and ex._shutdown


async def test_a_failed_create_deletes_the_named_claim(task_dir, trial_paths, env_config, fake_clients):
    sc = fake_clients["sandbox_client"]
    deleted: list[tuple[str, str]] = []

    async def failing_create(*a, **kw):
        raise TimeoutError("claim not Ready in time")

    async def delete_sandbox(claim_name, namespace="default"):
        deleted.append((claim_name, namespace))

    sc.create_sandbox = failing_create
    sc.delete_sandbox = delete_sandbox
    env = make_env(task_dir, trial_paths, env_config, namespace="harbor")
    with pytest.raises(TimeoutError):
        await env.start(force_build=False)
    assert deleted == [(env.claim_name, "harbor")]
    await env.stop(delete=True)                              # nothing to delete, no error
