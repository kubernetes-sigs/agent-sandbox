# veRL Integration (`k8s-agent-sandbox-verl`)

Runs [veRL](https://github.com/volcengine/verl) `ToolAgentLoop` multi-turn RL rollout tool calls inside pre-warmed Kubernetes Agent Sandbox pods (`SandboxClaim` -> `SandboxWarmPool`).

veRL's `ToolAgentLoop` calls `create()`, `execute()`, and `release()` around each tool invocation and instantiates each configured tool class separately. `k8s-agent-sandbox-verl` shares a trajectory-scoped `SandboxSessionManager` keyed by trajectory identity (`agent_data.request_id` or a process-local weak binding on `agent_data`), so `AgentSandboxBashTool`, `AgentSandboxPythonTool`, and `AgentSandboxFileTool` reuse one warm-pool pod across turns in the same rollout without forking veRL or mutating `agent_data.extra_fields`.

## Installation

Install from a tagged release of this repository onto your veRL rollout workers:

```bash
pip install 'git+https://github.com/kubernetes-sigs/agent-sandbox.git@<tag>#subdirectory=clients/integrations/verl'
```

Replace `<tag>` with an `agent-sandbox` release tag that includes `clients/integrations/verl` (requires `k8s-agent-sandbox>=1.0.12`). Trajectory reuse requires `verl>=0.7.0` (where `ToolAgentLoop` passes `agent_data` into `tool.execute()`). When installing into an environment that does not already carry `verl`, pass the `[verl]` extra if you want `pip` to pull `verl>=0.7.0` alongside the adapter.

## Quick Start

1. Deploy a `SandboxTemplate` and `SandboxWarmPool` running `sandboxd`:

```bash
kubectl apply -f clients/integrations/verl/configs/sandbox-template.yaml
kubectl apply -f clients/integrations/verl/configs/warmpool.yaml
```

2. Point veRL's `actor_rollout_ref.rollout.multi_turn.tool_config_path` at `configs/verl-tools.yaml`:

```yaml
tools:
  - class_name: k8s_agent_sandbox_verl.AgentSandboxBashTool
    config:
      type: native
      warm_pool_name: verl-sandbox-pool
      namespace: default
      connection_mode: router-tunnel
      ttl_s: 1800
  - class_name: k8s_agent_sandbox_verl.AgentSandboxFileTool
    config:
      type: native
      warm_pool_name: verl-sandbox-pool
      namespace: default
      connection_mode: router-tunnel
      ttl_s: 1800
```

`AgentSandboxPythonTool` requires a Python interpreter inside the sandbox container image (`python_executable`, default `python3`). Copy `/usr/local/bin/sandboxd` into your Python/toolchain image (Topology B in `packages/sandboxd/USER_GUIDE.md`) before enabling `AgentSandboxPythonTool`.

## Connection Modes

| `connection_mode` | SDK Config | When to Use |
| :--- | :--- | :--- |
| `in-cluster-pod-ip` (default) | `SandboxdInClusterConnectionConfig(mode="in-cluster-pod-ip")` | Ray rollout workers run in the same cluster/VPC and reach `sandboxd` ports `8080`/`9090` on the Pod IP (requires `spec.networkPolicy` on `SandboxTemplate` admitting the workers on TCP `8080`/`9090`). |
| `in-cluster-service` | `SandboxdInClusterConnectionConfig(mode="in-cluster-service")` | In-cluster workers connecting via per-sandbox Service FQDN (`spec.service: true` and `spec.networkPolicy` admitting TCP `8080`/`9090`). |
| `router-tunnel` | `SandboxdRouterTunnelConnectionConfig` | Off-cluster drivers or gVisor/Kata sandboxes reached via `sandbox-router-svc` (works under the default managed `NetworkPolicy`). |
| `pod-tunnel` | `SandboxdPodTunnelConnectionConfig` | Local development against `kind` or remote clusters via `kubectl port-forward` to the sandbox pod. |
| `direct` | `SandboxDirectConnectionConfig` | Legacy HTTP runtime or an ingress-exposed `api_url`. |
| `gateway` | `SandboxGatewayConnectionConfig` | Legacy HTTP runtime exposed via Kubernetes Gateway API (`gateway_name`). |

## Trajectory Lifecycle and Cleanup

- **Multi-turn reuse (`reuse_across_turns: true`, default)**: Calls arriving through `ToolAgentLoop` share one `SandboxClaim` per trajectory, including concurrent tool calls (`asyncio.gather`) within the same turn. When `full_determinism=True` causes veRL to emit fixed `det-<priority>` request IDs, the integration binds a unique trajectory token to each `AgentData` instance in a process-local weak map (without mutating `agent_data.extra_fields`) so consecutive rollouts never contaminate each other and multi-worker `DataProto.concat` keys stay uniform. If you override `session_id` via `tools_kwargs[*].create_kwargs`, pass the same `session_id` to every tool in the trajectory.
- **Explicit release and reward verification**: Call `await SandboxSessionManager.release_request(agent_data)` (or pass `resolve_trajectory_session_id(agent_data)`) when a trajectory completes to free the pod immediately. Raw `request_id` strings work only when they equal the stored session ID (unsuffixed non-deterministic rollouts without `session_id` overrides); deterministic rollouts (`full_determinism=True`) and overridden sessions must pass `agent_data` or the resolved session ID. Custom reward verifiers can call `await tool.calc_reward(session_id, agent_data=agent_data)` before releasing (`ToolAgentLoop` itself does not invoke `calc_reward()` automatically).
- **Idle, download, and output bounds**: `max_file_read_bytes` (default `4 MiB`) bounds raw `sandboxd` file downloads via `SandboxFileConfig(max_download_size=...)`, while `max_output_bytes` (default `64 KiB`) truncates decoded text returned in `ToolResponse`. Set `idle_ttl_s` or `max_active_sessions` to reap idle claims on long-lived rollout workers.
- **Controller-side TTL backstop**: Every `SandboxClaim` sets `spec.lifecycle.shutdownTime` (`now + ttl_s`) with `shutdownPolicy: Delete`, so the controller deletes orphaned sandboxes even if a rollout worker process crashes.

## Required RBAC

The service account or kubeconfig used by rollout workers needs:

- `extensions.agents.x-k8s.io` (in `namespace`): `sandboxclaims` (`create`, `list`, `watch`, `delete`)
- `agents.x-k8s.io` (in `namespace`): `sandboxes` (`get`)
- Core (`""`), for `pod-tunnel` (in `namespace`): `pods` (`get`) and `pods/portforward` (`create`)
- Core (`""`), for `router-tunnel` (in `router_namespace`): `services` (`get`), `pods` (`get`, `list`), and `pods/portforward` (`create`)
- `gateway.networking.k8s.io`, for `gateway` (in `gateway_namespace`): `gateways` (`list`, `watch`)

## Testing

```bash
pytest clients/integrations/verl
mypy --config-file clients/integrations/verl/pyproject.toml clients/integrations/verl/k8s_agent_sandbox_verl
```
