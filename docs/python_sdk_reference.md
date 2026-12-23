<a id="k8s_agent_sandbox.sandbox_client"></a>

## k8s\_agent\_sandbox.sandbox\_client

This module provides the SandboxClient for interacting with the Agentic Sandbox.
It handles lifecycle management (claiming, waiting) and interaction (execution,
file I/O) via the Sandbox resource handle.

<a id="k8s_agent_sandbox.sandbox_client.SandboxClient"></a>

### SandboxClient Objects

```python
class SandboxClient(Generic[T])
```

A registry-based client for managing Sandbox lifecycles.
Tracks all active handles to ensure flat code structure and safe cleanup.

<a id="k8s_agent_sandbox.sandbox_client.SandboxClient.sandbox_class"></a>

#### sandbox\_class

type: ignore

<a id="k8s_agent_sandbox.sandbox_client.SandboxClient.__init__"></a>

#### \_\_init\_\_

```python
def __init__(connection_config: SandboxConnectionConfig | None = None,
             tracer_config: SandboxTracerConfig | None = None,
             cleanup: bool = False,
             api_client: client.ApiClient | None = None,
             *,
             file_config: SandboxFileConfig | None = None) -> None
```

Initializes the SandboxClient.

**Arguments**:

- `connection_config` - Configuration for connecting to the sandboxes.
  Defaults to SandboxLocalTunnelConnectionConfig() which uses
  kubectl port-forwarding. Sandboxd supports a Pod or router tunnel, or the
  explicit Service DNS / Pod IP in-cluster connection config.
- `tracer_config` - Configuration for OpenTelemetry tracing.
  Defaults to an empty SandboxTracerConfig (tracing disabled).
- `cleanup` - If True, registers an atexit hook to automatically delete
  tracked sandboxes when the program terminates, excluding claims
  explicitly named through create_sandbox(). Defaults to False.
- `api_client` - Optional pre-configured Kubernetes ``ApiClient`` forwarded
  to the underlying ``K8sHelper`` to target a specific cluster/context.
- `file_config` - File download limits for created and attached sandboxes.
  Defaults to unlimited downloads.

<a id="k8s_agent_sandbox.sandbox_client.SandboxClient.enable_auto_cleanup"></a>

#### enable\_auto\_cleanup

```python
def enable_auto_cleanup() -> Callable[[], None]
```

Deletes tracked sandboxes on SIGTERM, then terminates the process.

Claims named explicitly in create_sandbox() are kept, as in atexit cleanup.
Cleanup is cut off after 10 seconds. Returns a function that stops it, and
repeated calls return a no-op until then. Call it from the main thread,
since other threads cannot install a signal handler. An existing SIGTERM
handler or an ignored SIGTERM is left alone.

<a id="k8s_agent_sandbox.sandbox_client.SandboxClient.create_sandbox"></a>

#### create\_sandbox

```python
def create_sandbox(warmpool: str,
                   namespace: str = "default",
                   sandbox_ready_timeout: int = 180,
                   labels: dict[str, str] | None = None,
                   *,
                   claim_name: str | None = None,
                   adopt_existing: bool = False,
                   shutdown_after_seconds: int | None = None,
                   shutdown_policy: Literal["Delete", "DeleteForeground",
                                            "Retain"] | None = None,
                   ttl_seconds_after_finished: int | None = None,
                   volume_claim_templates: list[dict[str, Any]] | None = None,
                   pod_labels: dict[str, str] | None = None,
                   pod_annotations: dict[str, str] | None = None,
                   env: dict[str, str] | None = None) -> T
```

Provisions new Sandbox claim and returns a Sandbox handle which tracks
the underlying infrastructure.

**Arguments**:

- `warmpool` - Name of the SandboxWarmPool to use.
- `namespace` - Kubernetes namespace for the claim.
- `sandbox_ready_timeout` - Seconds to wait for the sandbox to be ready.
- `labels` - Optional Kubernetes labels to attach to the claim object
  (``SandboxClaim.metadata.labels``).
- `claim_name` - Optional DNS-1123 Claim name. Explicit names remain
  caller-owned and are excluded from automatic cleanup.
- `adopt_existing` - On AlreadyExists, attach to the existing named Claim after
  checking its warm pool and that it is not terminating. Requires
  claim_name. Creation options are not reapplied on adoption;
  the existing lifecycle is preserved.
- `shutdown_after_seconds` - Optional TTL in seconds. When set, the
  claim's ``spec.lifecycle`` is populated with a ``shutdownTime``
  of *now + shutdown_after_seconds* (UTC) and a ``shutdownPolicy``
  of ``"Delete"`` unless shutdown_policy is given.
  Must be a positive integer.
- `shutdown_policy` - Value for ``spec.lifecycle.shutdownPolicy``.
  When a timer is set and no policy is given, the SDK sends Delete;
  the API's own default for an omitted policy is Retain.
  Retain keeps the claim and deletes its Sandbox. With cleanup
  enabled and a generated name, the client still deletes a Retain
  claim on exit.
- `ttl_seconds_after_finished` - Seconds, zero or more, for
  ``spec.lifecycle.ttlSecondsAfterFinished``. The timer starts only
  when the Pod reaches Succeeded or Failed. A Pod with
  restartPolicy Always never does, so pair this with
  shutdown_after_seconds. With both timers, the earlier deadline wins.
- `volume_claim_templates` - Optional list of volume claim templates
  to override/merge with the sandbox template.
- `pod_labels` - Optional labels stamped onto the running Sandbox **Pod**
  via ``spec.additionalPodMetadata.labels``. Unlike ``labels``
  (which land on the claim object), these are readable from inside
  the sandbox through the Downward API.
- `pod_annotations` - Optional annotations stamped onto the running
  Sandbox **Pod** via ``spec.additionalPodMetadata.annotations``.
- `env` - Optional environment variables to inject into the SandboxClaim.
  Setting this populates ``spec.env`` and forces a cold start
  from the warm pool template instead of adopting a pre-warmed
  pod, which may increase startup latency. SandboxTemplate
  must set ``envVarsInjectionPolicy: Allowed``, or ``Overrides``
  to also replace variables the template sets.
  

**Example**:

  
  >>> client = SandboxClient()
  >>> sandbox = client.create_sandbox(warmpool="python-sandbox-pool")
  >>> sandbox.commands.run("echo 'Hello World'")

<a id="k8s_agent_sandbox.sandbox_client.SandboxClient.get_sandbox"></a>

#### get\_sandbox

```python
def get_sandbox(claim_name: str,
                namespace: str = "default",
                resolve_timeout: int = 30) -> T
```

Retrieves an existing sandbox handle given a sandbox claim name.
If the handle is closed or missing, it re-attaches to the infrastructure.

**Arguments**:

- `claim_name` - Name of the SandboxClaim to attach to.
- `namespace` - Kubernetes namespace the claim lives in.
- `resolve_timeout` - Seconds to wait while resolving the sandbox
  name from the claim status.

**Example**:

  
  >>> client = SandboxClient()
  >>> sandbox = client.get_sandbox(
  ...     "sandbox-claim-1234abcd",
  ... )
  >>> sandbox.commands.run("ls -la")

<a id="k8s_agent_sandbox.sandbox_client.SandboxClient.list_active_sandboxes"></a>

#### list\_active\_sandboxes

```python
def list_active_sandboxes() -> List[Tuple[str, str]]
```

Returns a list of (namespace, claim_name) tuples for the open handles this client tracks.

**Example**:

  
  >>> client = SandboxClient()
  >>> client.create_sandbox("python-sandbox-pool")
  >>> print(client.list_active_sandboxes())
  [('default', 'sandbox-claim-1234abcd')]

<a id="k8s_agent_sandbox.sandbox_client.SandboxClient.list_all_sandboxes"></a>

#### list\_all\_sandboxes

```python
def list_all_sandboxes(namespace: str = "default",
                       label_selector: str | None = None) -> List[str]
```

Lists all SandboxClaim names currently existing in the Kubernetes cluster
for the given namespace.

**Arguments**:

- `namespace` - Kubernetes namespace to list claims in.
- `label_selector` - Optional Kubernetes label selector string
  (e.g. ``"app=myapp"``). When set, only claims matching
  the selector are returned.
  

**Example**:

  
  >>> client = SandboxClient()
  >>> print(client.list_all_sandboxes(namespace="default"))
  ['sandbox-claim-1234abcd', 'sandbox-claim-5678efgh']

<a id="k8s_agent_sandbox.sandbox_client.SandboxClient.delete_sandbox"></a>

#### delete\_sandbox

```python
def delete_sandbox(claim_name: str, namespace: str = "default") -> None
```

Stops the client side connection and deletes the Kubernetes resources.

Raises the Kubernetes API error if the delete fails, unless the claim is
already gone. A tracked sandbox stays tracked, so a later call or
``delete_all()`` can retry it, and automatic cleanup retries a generated claim.

**Example**:

  
  >>> client = SandboxClient()
  >>> sandbox = client.create_sandbox("python-sandbox-pool")
  >>> client.delete_sandbox(sandbox.claim_name)

<a id="k8s_agent_sandbox.sandbox_client.SandboxClient.delete_all"></a>

#### delete\_all

```python
def delete_all() -> None
```

Cleanup all tracked sandboxes managed by this client.

A failed delete is logged, and that sandbox stays tracked for a later retry.
It also deletes a generated claim that ``create_sandbox()`` is still waiting
for or failed to roll back. A ``create_sandbox()`` call still waiting then fails.

**Example**:

  
  >>> client = SandboxClient()
  >>> client.create_sandbox("python-sandbox-pool")
  >>> client.create_sandbox("python-sandbox-pool")
  >>> client.delete_all()

<a id="k8s_agent_sandbox.sandbox_client.SandboxClient.get_sandbox_claim_warmpool_name"></a>

#### get\_sandbox\_claim\_warmpool\_name

```python
def get_sandbox_claim_warmpool_name(claim_name: str, namespace: str) -> str
```

Get warmpool name of a sandbox claim.

<a id="k8s_agent_sandbox.models"></a>

## k8s\_agent\_sandbox.models

Configuration and wire-format models for the Python SDK.

<a id="k8s_agent_sandbox.models.ExecutionResult"></a>

### ExecutionResult Objects

```python
class ExecutionResult(BaseModel)
```

A structured object for holding the result of a command execution.

<a id="k8s_agent_sandbox.models.ExecutionResult.stdout"></a>

#### stdout

Standard output from the command.

<a id="k8s_agent_sandbox.models.ExecutionResult.stderr"></a>

#### stderr

Standard error from the command.

<a id="k8s_agent_sandbox.models.ExecutionResult.exit_code"></a>

#### exit\_code

Exit code of the command.

<a id="k8s_agent_sandbox.models.ExecutionResult.timed_out"></a>

#### timed\_out

True if the runtime killed the command for exceeding its time limit.

<a id="k8s_agent_sandbox.models.LegacyExecuteRequest"></a>

### LegacyExecuteRequest Objects

```python
class LegacyExecuteRequest(BaseModel)
```

Request body for the legacy python-runtime /execute endpoint.

<a id="k8s_agent_sandbox.models.LegacyExecuteRequest.command"></a>

#### command

Shell command to run.

<a id="k8s_agent_sandbox.models.LegacyExecuteRequest.timeout_seconds"></a>

#### timeout\_seconds

Limit on how long the command may run; omitted when unset.

<a id="k8s_agent_sandbox.models.ProcessOutputEvent"></a>

### ProcessOutputEvent Objects

```python
class ProcessOutputEvent(BaseModel)
```

A chunk of stdout or stderr from a process started with commands.start().

``data`` is raw bytes, not text: a multi-byte character can be split
across two chunks, so callers decode the stream rather than each chunk.
A PTY process never produces ``stderr`` events, because the terminal
merges stderr into stdout.

<a id="k8s_agent_sandbox.models.ProcessExitEvent"></a>

### ProcessExitEvent Objects

```python
class ProcessExitEvent(BaseModel)
```

Terminal event of a process started with commands.start().

``exit_code`` is -1 when the process was killed by a signal: sandboxd
reports Go's ExitCode(), not the shell's 128+N convention.

<a id="k8s_agent_sandbox.models.PtySize"></a>

### PtySize Objects

```python
class PtySize(BaseModel)
```

Pseudo-terminal geometry for commands.start().

Mirrors the TypeScript SDK's ``PtySize``.

<a id="k8s_agent_sandbox.models.FileEntry"></a>

### FileEntry Objects

```python
class FileEntry(BaseModel)
```

Represents a file or directory entry in the sandbox.

Runtime-neutral: the SDK decodes both the legacy python-runtime wire
format (``mod_time`` as a float POSIX timestamp) and the sandboxd wire
format (``modified_at`` as an RFC 3339 string, plus ``mode``) into this
one shape. ``modified`` is always a timezone-aware datetime.

<a id="k8s_agent_sandbox.models.FileEntry.name"></a>

#### name

Name of the file.

<a id="k8s_agent_sandbox.models.FileEntry.size"></a>

#### size

Size of the file in bytes.

<a id="k8s_agent_sandbox.models.FileEntry.type"></a>

#### type

Type of the entry (file or directory).

<a id="k8s_agent_sandbox.models.FileEntry.modified"></a>

#### modified

Last modification time (timezone-aware).

<a id="k8s_agent_sandbox.models.FileEntry.mode"></a>

#### mode

Octal permission bits (sandboxd only), e.g. "0644".

<a id="k8s_agent_sandbox.models.FileEntry.from_legacy"></a>

#### from\_legacy

```python
@classmethod
def from_legacy(cls, entry: dict[str, Any]) -> "FileEntry"
```

Build from the legacy python-runtime listing entry.

<a id="k8s_agent_sandbox.models.FileEntry.from_sandboxd"></a>

#### from\_sandboxd

```python
@classmethod
def from_sandboxd(cls, entry: dict[str, Any]) -> "FileEntry"
```

Build from a sandboxd DirectoryListing entry.

<a id="k8s_agent_sandbox.models.FileEvent"></a>

### FileEvent Objects

```python
class FileEvent(BaseModel)
```

A filesystem change observed by :meth:`FileWatcher.watch`.

Mirrors the ``watcher.v1.FileEvent`` protobuf message with SDK-idiomatic
field names. ``type`` is a string matching the proto names (``create``,
``write``, ``remove``, ``rename``, ``chmod``, ``error``); future proto
versions may introduce additional values, so consumers should tolerate
unknown types rather than treating the set as closed.

For ``rename`` events, ``path`` carries the OLD (source) path; when the
new name lands inside the watched tree it arrives as a separate
``create`` event. Pair the two to reconstruct renames.

<a id="k8s_agent_sandbox.models.FileEvent.type"></a>

#### type

Kind of change observed (e.g. "create", "write", "rename").

<a id="k8s_agent_sandbox.models.FileEvent.path"></a>

#### path

Sandbox-relative path; for ``rename`` events the OLD path.

<a id="k8s_agent_sandbox.models.FileEvent.error"></a>

#### error

For ``error`` events, a human-readable message; empty otherwise.

<a id="k8s_agent_sandbox.models.SandboxHealth"></a>

### SandboxHealth Objects

```python
class SandboxHealth(BaseModel)
```

Sandbox liveness/readiness reported by sandboxd's /v1/health endpoint.

Mirrors the Go SDK's ``sandbox.Health`` and the TypeScript SDK's
``SandboxHealth``.

<a id="k8s_agent_sandbox.models.SandboxHealth.status"></a>

#### status

HealthResponse.status enum in the sandboxd spec.

<a id="k8s_agent_sandbox.models.SandboxHealth.uptime_seconds"></a>

#### uptime\_seconds

Seconds sandboxd has been running.

<a id="k8s_agent_sandbox.models.SandboxHealth.from_sandboxd"></a>

#### from\_sandboxd

```python
@classmethod
def from_sandboxd(cls, payload: dict[str, Any]) -> "SandboxHealth"
```

Build from a sandboxd /v1/health response body.

<a id="k8s_agent_sandbox.models.SandboxMetadata"></a>

### SandboxMetadata Objects

```python
class SandboxMetadata(BaseModel)
```

Runtime environment metadata reported by sandboxd's /v1/metadata endpoint.

Only non-sensitive orchestrator-injected configuration is exposed here;
the sandboxd spec forbids serving credentials from /v1/metadata. Mirrors
the Go SDK's ``sandbox.Metadata`` and the TypeScript SDK's
``SandboxMetadata``.

<a id="k8s_agent_sandbox.models.SandboxMetadata.env"></a>

#### env

Orchestrator-injected environment variables; empty when none apply.

<a id="k8s_agent_sandbox.models.SandboxMetadata.from_sandboxd"></a>

#### from\_sandboxd

```python
@classmethod
def from_sandboxd(cls, payload: dict[str, Any]) -> "SandboxMetadata"
```

Build from a sandboxd /v1/metadata response body.

<a id="k8s_agent_sandbox.models.SandboxClaimEnvVar"></a>

### SandboxClaimEnvVar Objects

```python
class SandboxClaimEnvVar(BaseModel)
```

Represents an environment variable entry in a SandboxClaim spec.

<a id="k8s_agent_sandbox.models.SandboxClaimEnvVar.name"></a>

#### name

Name of the environment variable.

<a id="k8s_agent_sandbox.models.SandboxClaimEnvVar.value"></a>

#### value

Value of the environment variable.

<a id="k8s_agent_sandbox.models.SandboxDirectConnectionConfig"></a>

### SandboxDirectConnectionConfig Objects

```python
class SandboxDirectConnectionConfig(BaseModel)
```

Configuration for connecting directly to a Sandbox URL.

``extra_headers`` and ``client_cert``/``ca_cert`` (mTLS) support a router
behind an authenticating gateway.

<a id="k8s_agent_sandbox.models.SandboxDirectConnectionConfig.api_url"></a>

#### api\_url

Direct URL to the router.

<a id="k8s_agent_sandbox.models.SandboxDirectConnectionConfig.server_port"></a>

#### server\_port

Port the sandbox container listens on.

<a id="k8s_agent_sandbox.models.SandboxDirectConnectionConfig.extra_headers"></a>

#### extra\_headers

Sent on every request.

<a id="k8s_agent_sandbox.models.SandboxDirectConnectionConfig.client_cert"></a>

#### client\_cert

(certificate path, private key path) for mTLS.

<a id="k8s_agent_sandbox.models.SandboxDirectConnectionConfig.ca_cert"></a>

#### ca\_cert

CA bundle path used to verify the router; default trust store if unset.

<a id="k8s_agent_sandbox.models.SandboxGatewayConnectionConfig"></a>

### SandboxGatewayConnectionConfig Objects

```python
class SandboxGatewayConnectionConfig(BaseModel)
```

Configuration for connecting via Kubernetes Gateway API.

<a id="k8s_agent_sandbox.models.SandboxGatewayConnectionConfig.gateway_name"></a>

#### gateway\_name

Name of the Gateway resource.

<a id="k8s_agent_sandbox.models.SandboxGatewayConnectionConfig.gateway_namespace"></a>

#### gateway\_namespace

Namespace where the Gateway resource resides.

<a id="k8s_agent_sandbox.models.SandboxGatewayConnectionConfig.gateway_ready_timeout"></a>

#### gateway\_ready\_timeout

Timeout in seconds to wait for Gateway IP.

<a id="k8s_agent_sandbox.models.SandboxGatewayConnectionConfig.server_port"></a>

#### server\_port

Port the sandbox container listens on.

<a id="k8s_agent_sandbox.models.SandboxLocalTunnelConnectionConfig"></a>

### SandboxLocalTunnelConnectionConfig Objects

```python
class SandboxLocalTunnelConnectionConfig(BaseModel)
```

Configuration for connecting via kubectl port-forward.

<a id="k8s_agent_sandbox.models.SandboxLocalTunnelConnectionConfig.port_forward_ready_timeout"></a>

#### port\_forward\_ready\_timeout

Timeout in seconds to wait for port-forward to be ready.

<a id="k8s_agent_sandbox.models.SandboxLocalTunnelConnectionConfig.server_port"></a>

#### server\_port

Port the sandbox container listens on.

<a id="k8s_agent_sandbox.models.SandboxLocalTunnelConnectionConfig.router_namespace"></a>

#### router\_namespace

Namespace where the Router service resides.

<a id="k8s_agent_sandbox.models.SandboxdPodTunnelConnectionConfig"></a>

### SandboxdPodTunnelConnectionConfig Objects

```python
class SandboxdPodTunnelConnectionConfig(BaseModel)
```

Configuration for the sandboxd runtime via a direct pod port-forward.

sandboxd (KEP-539.2) exposes two listeners: the Filesystem & Runtime REST
API and the gRPC ProcessService. This config port-forwards directly to the
sandbox pod, reaching both.

For Kata or gVisor, use SandboxdRouterTunnelConnectionConfig or
SandboxdInClusterConnectionConfig.

<a id="k8s_agent_sandbox.models.SandboxdPodTunnelConnectionConfig.auth_token"></a>

#### auth\_token

Optional bearer token for sandboxd REST and gRPC.

<a id="k8s_agent_sandbox.models.SandboxdPodTunnelConnectionConfig.rest_port"></a>

#### rest\_port

sandboxd REST filesystem port on the pod.

<a id="k8s_agent_sandbox.models.SandboxdPodTunnelConnectionConfig.grpc_port"></a>

#### grpc\_port

sandboxd gRPC ProcessService port on the pod.

<a id="k8s_agent_sandbox.models.SandboxdPodTunnelConnectionConfig.port_forward_ready_timeout"></a>

#### port\_forward\_ready\_timeout

Seconds to wait for port-forward readiness.

<a id="k8s_agent_sandbox.models.SandboxdRouterTunnelConnectionConfig"></a>

### SandboxdRouterTunnelConnectionConfig Objects

```python
class SandboxdRouterTunnelConnectionConfig(BaseModel)
```

Connect to sandboxd through a port-forward to sandbox-router-svc.

REST and gRPC share the router's port 8080. Routing headers and metadata
select the Sandbox and its REST or gRPC port. gRPC requires sandbox-router
v1.0.9 or later. Set ``router_auth_token`` when the router requires
authentication. The SDK sends that token as ``Authorization``, which the
router strips. It sends ``auth_token`` as ``X-Sandboxd-Token``, which the
router forwards to sandboxd.
``pod_ip_routing`` stays false so the router selects the Pod from its cache
or DNS. Scoped tokens reject ``X-Sandbox-Pod-IP``.

<a id="k8s_agent_sandbox.models.SandboxdRouterTunnelConnectionConfig.auth_token"></a>

#### auth\_token

sandboxd token. Sent as X-Sandboxd-Token because the router strips Authorization.

<a id="k8s_agent_sandbox.models.SandboxdRouterTunnelConnectionConfig.router_auth_token"></a>

#### router\_auth\_token

Bearer token for the router. Sent as Authorization on REST and gRPC. The router strips it.

<a id="k8s_agent_sandbox.models.SandboxdRouterTunnelConnectionConfig.rest_port"></a>

#### rest\_port

sandboxd REST port, not the router port.

<a id="k8s_agent_sandbox.models.SandboxdRouterTunnelConnectionConfig.grpc_port"></a>

#### grpc\_port

sandboxd gRPC port, not the router port.

<a id="k8s_agent_sandbox.models.SandboxdRouterTunnelConnectionConfig.router_namespace"></a>

#### router\_namespace

Namespace of sandbox-router-svc. Defaults to agent-sandbox-system.

<a id="k8s_agent_sandbox.models.SandboxdRouterTunnelConnectionConfig.port_forward_ready_timeout"></a>

#### port\_forward\_ready\_timeout

Seconds to wait for the router tunnel. Must be positive.

<a id="k8s_agent_sandbox.models.SandboxdRouterTunnelConnectionConfig.pod_ip_routing"></a>

#### pod\_ip\_routing

Send X-Sandbox-Pod-IP on REST and gRPC. Current routers ignore it. Set true only for an older router with the cache disabled and a Sandbox without a Service.

<a id="k8s_agent_sandbox.models.SandboxdInClusterConnectionConfig"></a>

### SandboxdInClusterConnectionConfig Objects

```python
class SandboxdInClusterConnectionConfig(BaseModel)
```

Connect to sandboxd directly over the selected in-cluster address.

``in-cluster-service`` requires ``Sandbox.status.serviceFQDN`` and a Service
enabled on the Sandbox template. ``in-cluster-pod-ip`` uses
``Sandbox.status.podIPs``. Neither mode falls back to the other. sandboxd's
REST filesystem listener defaults to port 8080 and its gRPC ProcessService
listener to port 9090.

<a id="k8s_agent_sandbox.models.SandboxdInClusterConnectionConfig.auth_token"></a>

#### auth\_token

Optional bearer token for sandboxd REST and gRPC.

<a id="k8s_agent_sandbox.models.SandboxInClusterConnectionConfig"></a>

### SandboxInClusterConnectionConfig Objects

```python
class SandboxInClusterConnectionConfig(BaseModel)
```

Configuration for direct in-cluster connection to the sandbox pod, bypassing the router.

The client first uses the pod IP reported in the Sandbox status. If the pod IP
is unavailable, it falls back to the stable Kubernetes DNS endpoint:
    http://{sandbox_id}.{namespace}.svc.cluster.local:{server_port}

<a id="k8s_agent_sandbox.models.SandboxInClusterConnectionConfig.server_port"></a>

#### server\_port

Port the sandbox container listens on.

<a id="k8s_agent_sandbox.models.AdditionalPodMetadata"></a>

### AdditionalPodMetadata Objects

```python
class AdditionalPodMetadata(BaseModel)
```

Wire-format for SandboxClaim ``spec.additionalPodMetadata``.

Labels and annotations stamped onto the running Sandbox Pod (not the
SandboxClaim object). Omit empty sections so the manifest never carries
an empty ``additionalPodMetadata``.

<a id="k8s_agent_sandbox.models.SandboxFileConfig"></a>

### SandboxFileConfig Objects

```python
class SandboxFileConfig(BaseModel)
```

Client-side file download limits, shared by read() and read_to().

<a id="k8s_agent_sandbox.models.SandboxFileConfig.max_download_size"></a>

#### max\_download\_size

Maximum file bytes downloaded; None preserves unlimited reads.

<a id="k8s_agent_sandbox.models.SandboxTracerConfig"></a>

### SandboxTracerConfig Objects

```python
class SandboxTracerConfig(BaseModel)
```

Configuration for tracer level information

<a id="k8s_agent_sandbox.models.SandboxTracerConfig.enable_tracing"></a>

#### enable\_tracing

Whether to enable OpenTelemetry tracing.

<a id="k8s_agent_sandbox.models.SandboxTracerConfig.trace_service_name"></a>

#### trace\_service\_name

Service name used for traces.

<a id="k8s_agent_sandbox.exceptions"></a>

## k8s\_agent\_sandbox.exceptions

<a id="k8s_agent_sandbox.exceptions.SandboxError"></a>

### SandboxError Objects

```python
class SandboxError(RuntimeError)
```

Base class for all sandbox-related errors.

<a id="k8s_agent_sandbox.exceptions.SandboxResponseTooLargeError"></a>

### SandboxResponseTooLargeError Objects

```python
class SandboxResponseTooLargeError(SandboxError)
```

Raised when a file download exceeds its configured byte limit.

<a id="k8s_agent_sandbox.exceptions.SandboxNotReadyError"></a>

### SandboxNotReadyError Objects

```python
class SandboxNotReadyError(SandboxError)
```

Raised when the sandbox is not ready for communication.

<a id="k8s_agent_sandbox.exceptions.SandboxNoServiceError"></a>

### SandboxNoServiceError Objects

```python
class SandboxNoServiceError(SandboxError)
```

Raised in ``in-cluster-service`` mode if the Sandbox has no Service FQDN.

<a id="k8s_agent_sandbox.exceptions.SandboxNotFoundError"></a>

### SandboxNotFoundError Objects

```python
class SandboxNotFoundError(SandboxError)
```

Raised when the sandbox or sandbox claim cannot be found or was deleted.

<a id="k8s_agent_sandbox.exceptions.SnapshotNotFoundError"></a>

### SnapshotNotFoundError Objects

```python
class SnapshotNotFoundError(SandboxError)
```

Raised when the requested snapshot does not exist.

<a id="k8s_agent_sandbox.exceptions.SandboxTemplateNotFoundError"></a>

### SandboxTemplateNotFoundError Objects

```python
class SandboxTemplateNotFoundError(SandboxError)
```

Raised when the requested sandbox template does not exist.

<a id="k8s_agent_sandbox.exceptions.SandboxWarmPoolNotFoundError"></a>

### SandboxWarmPoolNotFoundError Objects

```python
class SandboxWarmPoolNotFoundError(SandboxError)
```

Raised when the requested sandbox warm pool does not exist.

<a id="k8s_agent_sandbox.exceptions.SandboxPortForwardError"></a>

### SandboxPortForwardError Objects

```python
class SandboxPortForwardError(SandboxError)
```

Raised when the port-forward process crashes.

<a id="k8s_agent_sandbox.exceptions.SandboxMetadataError"></a>

### SandboxMetadataError Objects

```python
class SandboxMetadataError(SandboxError)
```

Raised when the sandbox object is missing expected metadata.

<a id="k8s_agent_sandbox.exceptions.SandboxRequestError"></a>

### SandboxRequestError Objects

```python
class SandboxRequestError(SandboxError)
```

Raised when an HTTP request to the sandbox fails.

**Attributes**:

- `status_code` - The HTTP status code, if available.
- `response` - The raw response object (``requests.Response`` or
  ``httpx.Response``), if available.

<a id="k8s_agent_sandbox.exceptions.SandboxClaimFailedError"></a>

### SandboxClaimFailedError Objects

```python
class SandboxClaimFailedError(SandboxError)
```

The SandboxClaim reported a terminal Ready=False reason.

The claim controller will not retry these (e.g. InvalidMetadata,
VolumeClaimTemplatesError, ClaimExpired); the claim will not become
ready without user action, so ready-waits raise instead of waiting
out the timeout.

<a id="k8s_agent_sandbox.exceptions.SandboxTimeoutError"></a>

### SandboxTimeoutError Objects

```python
class SandboxTimeoutError(SandboxError, TimeoutError)
```

Raised when an operation did not complete within its deadline.

Also a builtin ``TimeoutError`` so callers written against the previous
behaviour keep working. That makes it an ``OSError`` too, by way of
``TimeoutError``.

<a id="k8s_agent_sandbox.exceptions.SandboxClosedError"></a>

### SandboxClosedError Objects

```python
class SandboxClosedError(SandboxError)
```

Raised when an operation is attempted on a handle that was closed.

<a id="k8s_agent_sandbox.exceptions.SandboxConnectionError"></a>

### SandboxConnectionError Objects

```python
class SandboxConnectionError(SandboxError)
```

Raised when the sandboxd transport fails outside a timeout or cancellation.

**Attributes**:

- `kind` - Fixed classification of the failure, one of
  ``SANDBOX_CONNECTION_ERROR_KINDS``.
- `detail` - A truncated diagnostic, or ``None``. Never a raw response
  object, and never the untruncated server text.

<a id="k8s_agent_sandbox.exceptions.SandboxdRpcError"></a>

### SandboxdRpcError Objects

```python
class SandboxdRpcError(SandboxError)
```

Raised for a sandboxd gRPC status that is not a timeout or a transport failure.

**Attributes**:

- `code` - The gRPC status name in lowercase snake_case, for example
  ``"resource_exhausted"``, or ``"unknown"`` for an unrecognized
  status. Never the raw status details, which go in ``detail``.
- `detail` - A truncated diagnostic, or ``None``.

<a id="k8s_agent_sandbox.exceptions.SandboxdProcessNotFoundError"></a>

### SandboxdProcessNotFoundError Objects

```python
class SandboxdProcessNotFoundError(SandboxdRpcError, LookupError)
```

Raised when sandboxd has no record of the process being addressed.

Also a builtin ``LookupError``, which is what ``signal()`` raised for a
``NOT_FOUND`` status before this class existed.

<a id="k8s_agent_sandbox.exceptions.SandboxdPermissionError"></a>

### SandboxdPermissionError Objects

```python
class SandboxdPermissionError(SandboxdRpcError, PermissionError)
```

Raised when sandboxd refuses an operation on a path or process.

Also a builtin ``PermissionError``, which is what ``signal()`` raised for a
``PERMISSION_DENIED`` status before this class existed. That makes it an
``OSError`` too.

