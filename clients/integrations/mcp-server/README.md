# Kubernetes Agent Sandbox MCP Server

This MCP (Model Context Protocol) server provides tools to interact with Kubernetes Agent Sandbox, allowing language models to seamlessly provision, manage, and execute operations inside isolated sandbox environments.

## Tools

The MCP server exposes the following tools:

* **`create_sandbox`**: Creates a new Kubernetes agent sandbox from a warmpool.
  * **Arguments**:
    * `warmpool` (str)
    * `namespace` (str)
    * `sandbox_ready_timeout` (int, default: 180)
    * `labels` (dict)
    * `shutdown_after_seconds` (int, default: 300). Set as `None` to disable a timeout.
    * `pod_labels` (dict)
    * `pod_annotations` (dict)
  * **Returns**: The claim name of the newly created sandbox.

* **`delete_sandbox`**: Deletes a target sandbox claim.
  * **Arguments**:
    * `sandbox_claim_name` (str)
    * `namespace` (str)

* **`execute_command`**: Executes a shell command inside a sandbox.
  * **Arguments**:
    * `sandbox_claim_name` (str)
    * `namespace` (str)
    * `command` (str)
    * `timeout` (int, default: 60)
    * `max_output_chars` (int, default: 30000, min: 128, max: 300000) — Combined stdout/stderr character budget, including omission markers.
  * **Returns**: `exit_code`, `timed_out`, `stdout`, and `stderr`, plus `stdout_total_chars`, `stderr_total_chars`, `stdout_truncated`, and `stderr_truncated`.
  * **Output budget**: stdout and stderr initially share the budget equally (stderr gets the odd character), and unused capacity is available to the other stream. Short output is unchanged. Each oversized stream keeps equal-sized beginning and end excerpts, with at most one extra character at the end, separated by `[... N characters omitted ...]`. The marker and its surrounding newlines count toward the budget; the minimum leaves room for a marker in both streams.
    Character counts use Unicode code points, not UTF-8 bytes, visual characters, or model tokens. The `*_total_chars` fields describe the SDK's output before this tool truncates it; the `*_truncated` fields indicate whether this tool omitted content. Truncation preserves the original exit code, including nonzero exits, and never reruns the command.
  * **Timeouts**: The sandbox stops a command that runs longer than `timeout`. The tool then returns `timed_out: true` and exit code 124. A legacy runtime that predates `command_timeout` ignores the limit, so the command may keep running after the client gives up, which happens 10 seconds after `timeout`. Through the sandbox router, a legacy runtime request is also bounded by the router's `--proxy-timeout` (180s by default), so a longer `timeout` ends in a 502/504 error instead of `timed_out: true`.
  * **Compatibility**: Output exceeding the default budget is now truncated, and the response includes four new metadata fields and `timed_out`. Callers needing a larger excerpt can set `max_output_chars` up to 300000; clients with strict response schemas must accept the new fields. No output files are created. This limit applies to stdout/stderr text in completed results, not exception messages or the complete serialized MCP response. The SDK has already received the full result, so this does not reduce runtime capture memory.

* **`upload_file`**: Uploads a file to a target sandbox.
  * **Arguments**:
    * `sandbox_claim_name` (str)
    * `namespace` (str)
    * `path` (str)
    * `content` (str)
    * `binary` (bool, default: False) — Base64-encoded strings should be passed if `binary` is set to True.
    * `timeout` (int, default: 60)
  * **Returns**: The number of bytes written to the file.

* **`download_file`**: Downloads a file from a target sandbox.
  * **Arguments**:
    * `sandbox_claim_name` (str)
    * `namespace` (str)
    * `path` (str)
    * `binary` (bool, default: False) — If True, returns the contents as a base64-encoded string.
    * `timeout` (int, default: 60)
  * **Returns**: Content of the file and the number of bytes read.

* **`list_files`**: Lists the contents of a directory in a sandbox.
  * **Arguments**:
    * `sandbox_claim_name` (str)
    * `namespace` (str)
    * `path` (str)
    * `timeout` (int, default: 60)
    * `max_entries` (int, default: 1000, max: 10000) — Caps how many entries are returned.
  * **Returns**: The directory entries (each with `name`, `size`, `type` (`file` or `directory`) and `mod_time` as a POSIX timestamp), plus `total_entries` — the full count before truncation — and `truncated`.
  * **Note**: the response is capped at `max_entries` so that listing a directory with very many
    entries cannot exhaust an LLM's context window. When `truncated` is `True`, narrow the path or use
    `execute_command` for a targeted listing. The cap bounds the MCP response only; the SDK's
    `files.list()` has already materialized the full listing before this tool sees it.

* **`file_exists`**: Checks whether a file or directory exists in a sandbox.
  * **Arguments**:
    * `sandbox_claim_name` (str)
    * `namespace` (str)
    * `path` (str)
    * `timeout` (int, default: 60)
  * **Returns**: Whether the path exists. A missing path is a successful `exists: false` result, not an error.

* **`get_sandbox_status`**: Reports the readiness of a sandbox, derived from its Kubernetes conditions. 
  * **Arguments**:
    * `sandbox_claim_name` (str)
    * `namespace` (str)
  * **Returns**: `status` (one of `SandboxReady`, `SandboxNotReady`, or `SandboxNotFound`), `ready` (True only when the `Ready` condition is True), and `message` (the Kubernetes condition message, empty if none is set).

* **`get_sandbox_health`**: Reports whether `sandboxd` is serving inside a sandbox. Requires the sandboxd runtime.
  * **Arguments**:
    * `sandbox_claim_name` (str)
    * `namespace` (str)
    * `timeout` (int, default: 60)
  * **Returns**: `healthy` (True only when `sandboxd` is serving requests), `uptime_seconds` (how long `sandboxd` has been running, null when not healthy), and `message` (a short reason when not healthy, empty otherwise).
  * **Note**: this complements `get_sandbox_status`, which reports Kubernetes readiness. A sandbox whose
    Pod is Ready can still report `healthy` false here, because `sandboxd` stops serving while it shuts
    down. That case returns `healthy` false rather than failing, so an agent can decide whether to wait
    or create a new sandbox. On the legacy python-runtime the tool fails with an error naming the
    sandboxd requirement.

*(The server also provides a `get_sandboxes` resource to fetch a list of existing sandboxes.)*

## Configuration

The server is configured using environment variables via `pydantic-settings` and their names must start with the `K8S_SANDBOX` prefix. Nested configurations are denoted by a double underscore (`__`). You can define these variables in the environment or provide them via a `.env` file in the working directory.

### Connection Configuration

You must specify the connection method to the Kubernetes backend via the `K8S_SANDBOX_CONNECTION__TYPE` variable. It accepts four possible values: `"gateway"`, `"direct"`, `"in-cluster"`, or `"sandboxd-in-cluster"`. Depending on the chosen type, different environment variables apply:

#### 1. Gateway Connection (`K8S_SANDBOX_CONNECTION__TYPE="gateway"`)
Connects via a Kubernetes Gateway API resource.
* `K8S_SANDBOX_CONNECTION__GATEWAY_NAME`: Name of the Gateway resource. (Required)
* `K8S_SANDBOX_CONNECTION__GATEWAY_NAMESPACE`: Namespace where the Gateway resource resides. (Default: `"default"`)
* `K8S_SANDBOX_CONNECTION__GATEWAY_READY_TIMEOUT`: Timeout in seconds to wait for Gateway IP. (Default: `180`)
* `K8S_SANDBOX_CONNECTION__SERVER_PORT`: Port the sandbox container listens on. (Default: `8888`)

#### 2. Direct Connection (`K8S_SANDBOX_CONNECTION__TYPE="direct"`)
Connects directly to the Sandbox router API URL.
* `K8S_SANDBOX_CONNECTION__API_URL`: Direct URL to the router. (Required)
* `K8S_SANDBOX_CONNECTION__SERVER_PORT`: Port the sandbox container listens on. (Default: `8888`)

#### 3. In-Cluster Connection (`K8S_SANDBOX_CONNECTION__TYPE="in-cluster"`)
Connects directly to the sandbox pod from within the cluster (bypassing the router) using stable K8s DNS or the Pod IP.
* `K8S_SANDBOX_CONNECTION__USE_POD_IP`: If set to `true`, connect via the Pod IP fetched from the Sandbox status instead of cluster DNS. (Default: `false`)
* `K8S_SANDBOX_CONNECTION__SERVER_PORT`: Port the sandbox container listens on. (Default: `8888`)

#### 4. sandboxd In-Cluster Connection (`K8S_SANDBOX_CONNECTION__TYPE="sandboxd-in-cluster"`)
Connects directly to [sandboxd](../../../packages/sandboxd/USER_GUIDE.md) in the sandbox pod from within the cluster. It needs no sandbox-router and no `kubectl port-forward`. Commands run over sandboxd's gRPC port and file tools use its REST port.
* `K8S_SANDBOX_CONNECTION__MODE`: `in-cluster-service` (uses `Sandbox.status.serviceFQDN`, so the template needs `spec.service: true`) or `in-cluster-pod-ip` (uses `Sandbox.status.podIPs`). Neither falls back to the other. (Required)
* `K8S_SANDBOX_CONNECTION__REST_PORT`: sandboxd REST port. (Default: `8080`)
* `K8S_SANDBOX_CONNECTION__GRPC_PORT`: sandboxd gRPC port. (Default: `9090`)

The warm pool's template must run sandboxd, as in [examples/sandboxd-sandbox](../../../examples/sandboxd-sandbox/sandbox-template.yaml). The default `Managed` network policy admits only sandbox-router, so add a `spec.networkPolicy.ingress` rule to the template that admits the MCP server on TCP ports `8080` and `9090`. Supplying `spec.networkPolicy` replaces all secure defaults, so also add the `spec.networkPolicy.egress` rules the sandbox needs: an omitted egress list denies all outbound traffic. The server's service account needs `create`, `get`, `list`, `watch` and `delete` on `sandboxclaims`, and `get`, `list` and `watch` on `sandboxes`. It needs no `pods/portforward`. See the [sandboxd guide](../../../packages/sandboxd/USER_GUIDE.md#agent-sandbox-sdk-access) for details.


### General Settings

* `K8S_SANDBOX_SESSION_ID_LABEL_KEY`: The Kubernetes label key to apply for tracking session IDs on the sandboxes. (Default: `"mcp.k8s-agent-sandbox/session-id"`)
* `K8S_SANDBOX_PROBE_NAMESPACE`: Namespace the `/readyz` probe lists SandboxClaims in to confirm the Kubernetes API is reachable. Must be a namespace the server's service account can list claims in. (Default: `"default"`)

## Health checks

The server exposes two endpoints for Kubernetes probes:

| Endpoint | Meaning |
|---|---|
| `GET /healthz` | **Liveness.** The process is up and routing HTTP. Never contacts the Kubernetes API. |
| `GET /readyz` | **Readiness.** Lists SandboxClaims in `K8S_SANDBOX_PROBE_NAMESPACE` to confirm the Kubernetes API is reachable. Returns `200` with `{"ready": true}`, or `503` with `{"ready": false, "reason": "..."}`. |

`/readyz` failure reasons are `"starting"` (the server has not finished initializing) and
`"kubernetes API unavailable"`. The reason is deliberately generic — the endpoint is
unauthenticated, so the underlying exception is logged rather than returned.

`/healthz` is deliberately independent of the Kubernetes API: wiring a liveness probe to an
external dependency turns a transient control-plane blip into a rolling restart of every replica.
Use `/readyz` — which does check — to pull a pod out of the Service instead.

Because `/readyz` makes a real API call, keep `periodSeconds` modest rather than polling it
aggressively:

```yaml
livenessProbe:
  httpGet:
    path: /healthz
    port: 8000
  initialDelaySeconds: 5
readinessProbe:
  httpGet:
    path: /readyz
    port: 8000
  initialDelaySeconds: 5
  periodSeconds: 15
```

## Use with n8n

[n8n](https://n8n.io/) workflows can call the server's tools through n8n's `MCP Client` node. These steps run the server on your machine and n8n in Docker, against a kind cluster.

1. Follow Steps 1 to 7 of the [quickstart](../../../examples/quickstart/README.md) to create a kind cluster with the controller, the `python-warmpool` warm pool in the `agent-sandbox-demo` namespace, and the router.

1. Forward the router to your machine and leave the command running:

   ```bash
   kubectl port-forward svc/sandbox-router-svc 8080:8080 -n agent-sandbox-system
   ```

1. In a new terminal, go to the `clients/integrations/mcp-server` directory and create a `.env` file with this content:

   ```.env
   K8S_SANDBOX_CONNECTION__TYPE=direct
   K8S_SANDBOX_CONNECTION__API_URL=http://127.0.0.1:8080
   ```

1. Install and run the server. It listens on all interfaces so that the n8n container can reach it. The server has no authentication, so run it only on a trusted network (see [Security](#security)).

   ```bash
   python3 -m venv .venv
   . .venv/bin/activate
   pip install --no-cache-dir .
   uvicorn k8s_agent_sandbox_mcp_server.app:app --host 0.0.0.0 --port 8000
   ```

1. In a new terminal, run n8n:

   ```bash
   docker volume create n8n_agent_sandbox

   docker run -it --rm \
    --name n8n \
    -p 5678:5678 \
    --add-host=host.docker.internal:host-gateway \
    -e GENERIC_TIMEZONE="Etc/UTC" \
    -e TZ="Etc/UTC" \
    -e N8N_ENFORCE_SETTINGS_FILE_PERMISSIONS=true \
    -e N8N_RUNNERS_ENABLED=true \
    -v n8n_agent_sandbox:/home/node/.n8n \
    docker.n8n.io/n8nio/n8n
   ```

1. Open `http://127.0.0.1:5678`, create the owner account, and add an `MCP Client` node to a new workflow. Set `MCP Endpoint URL` to `http://host.docker.internal:8000/mcp` and `Tool` to `create_sandbox`. n8n reads the tool's arguments from the server and shows a field for each one. Set them as follows:

   - `warmpool`: `python-warmpool`
   - `namespace`: `agent-sandbox-demo`

1. Click `Execute step`, then check that n8n created a SandboxClaim:

   ```bash
   kubectl get sandboxclaim -n agent-sandbox-demo
   ```

   The output looks like this:

   ```log
   NAME                     READY   SANDBOX                 REASON              AGE
   sandbox-claim-99b54d6a   True    python-warmpool-76vg8   DependenciesReady   3s
   ```

The server ties each sandbox to the MCP session that created it, and its other tools reject a sandbox from any other session. These steps therefore cover only `create_sandbox`. Another `MCP Client` node can't run tools on this sandbox unless it uses the same MCP session.

To clean up, stop n8n and the server, then delete the cluster and the n8n data:

```bash
kind delete cluster --name agent-sandbox-demo
docker volume rm n8n_agent_sandbox
```

## Security

The server ships with **no authentication**: the Dockerfile serves streamable HTTP on `0.0.0.0:8000`, and any client that can reach that port gets a fresh session and full access to every tool (create sandboxes, execute arbitrary commands, read/write files) across any namespace its Kubernetes service account can touch.

Do not expose this server directly to untrusted networks. Deploy it behind an authenticating proxy or wire up [fastmcp's auth support](https://gofastmcp.com/servers/auth/authentication/) directly.
