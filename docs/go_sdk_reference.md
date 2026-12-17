
## sandbox

```go
import "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
```

### Index

- [Constants](<#constants>)
- [Variables](<#variables>)
- [func NewTracerProvider\(ctx context.Context, serviceName string\) \(\*sdktrace.TracerProvider, error\)](<#NewTracerProvider>)
- [type CallOption](<#CallOption>)
  - [func WithAppend\(\) CallOption](<#WithAppend>)
  - [func WithCreateOnly\(\) CallOption](<#WithCreateOnly>)
  - [func WithEnv\(env map\[string\]string\) CallOption](<#WithEnv>)
  - [func WithMaxAttempts\(n int\) CallOption](<#WithMaxAttempts>)
  - [func WithMaxDepth\(n int\) CallOption](<#WithMaxDepth>)
  - [func WithPTY\(cols, rows uint32\) CallOption](<#WithPTY>)
  - [func WithRecursive\(\) CallOption](<#WithRecursive>)
  - [func WithTimeout\(d time.Duration\) CallOption](<#WithTimeout>)
  - [func WithWorkingDir\(dir string\) CallOption](<#WithWorkingDir>)
- [type Client](<#Client>)
  - [func NewClient\(\_ context.Context, opts Options\) \(\*Client, error\)](<#NewClient>)
  - [func \(c \*Client\) CreateSandbox\(ctx context.Context, warmPoolName, namespace string, opts ...CreateOption\) \(\*Sandbox, error\)](<#Client.CreateSandbox>)
  - [func \(c \*Client\) DeleteAll\(ctx context.Context\)](<#Client.DeleteAll>)
  - [func \(c \*Client\) DeleteSandbox\(ctx context.Context, claimName, namespace string\) error](<#Client.DeleteSandbox>)
  - [func \(c \*Client\) EnableAutoCleanup\(\) \(stop func\(\)\)](<#Client.EnableAutoCleanup>)
  - [func \(c \*Client\) GetSandbox\(ctx context.Context, claimName, namespace string\) \(\*Sandbox, error\)](<#Client.GetSandbox>)
  - [func \(c \*Client\) ListActiveSandboxes\(\) \[\]Key](<#Client.ListActiveSandboxes>)
  - [func \(c \*Client\) ListAllSandboxes\(ctx context.Context, namespace string, opts ...ListOption\) \(\[\]string, error\)](<#Client.ListAllSandboxes>)
- [type Commands](<#Commands>)
  - [func \(c \*Commands\) Run\(ctx context.Context, command string, opts ...CallOption\) \(\*ExecutionResult, error\)](<#Commands.Run>)
  - [func \(c \*Commands\) Start\(ctx context.Context, command string, opts ...CallOption\) \(handle \*ProcessHandle, err error\)](<#Commands.Start>)
- [type ConnectionStrategy](<#ConnectionStrategy>)
- [type Connectivity](<#Connectivity>)
- [type CreateOption](<#CreateOption>)
  - [func WithAdoptExisting\(\) CreateOption](<#WithAdoptExisting>)
  - [func WithClaimEnv\(env \[\]extv1beta1.EnvVar\) CreateOption](<#WithClaimEnv>)
  - [func WithClaimLabels\(labels map\[string\]string\) CreateOption](<#WithClaimLabels>)
  - [func WithClaimName\(name string\) CreateOption](<#WithClaimName>)
  - [func WithPodAnnotations\(annotations map\[string\]string\) CreateOption](<#WithPodAnnotations>)
  - [func WithPodLabels\(labels map\[string\]string\) CreateOption](<#WithPodLabels>)
  - [func WithSandboxReadyTimeout\(d time.Duration\) CreateOption](<#WithSandboxReadyTimeout>)
  - [func WithShutdownAfter\(d time.Duration\) CreateOption](<#WithShutdownAfter>)
  - [func WithShutdownPolicy\(p extv1beta1.ShutdownPolicy\) CreateOption](<#WithShutdownPolicy>)
  - [func WithTTLSecondsAfterFinished\(seconds int32\) CreateOption](<#WithTTLSecondsAfterFinished>)
  - [func WithVolumeClaimTemplates\(templates \[\]sandboxv1beta1.PersistentVolumeClaimTemplate\) CreateOption](<#WithVolumeClaimTemplates>)
- [type DirectStrategy](<#DirectStrategy>)
  - [func \(s \*DirectStrategy\) Close\(\) error](<#DirectStrategy.Close>)
  - [func \(s \*DirectStrategy\) Connect\(\_ context.Context\) \(string, error\)](<#DirectStrategy.Connect>)
- [type ExecutionResult](<#ExecutionResult>)
- [type FileEntry](<#FileEntry>)
- [type FileEvent](<#FileEvent>)
- [type FileEventType](<#FileEventType>)
- [type FileType](<#FileType>)
- [type Files](<#Files>)
  - [func \(f \*Files\) Copy\(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption\) error](<#Files.Copy>)
  - [func \(f \*Files\) Delete\(ctx context.Context, path string, recursive bool, opts ...CallOption\) error](<#Files.Delete>)
  - [func \(f \*Files\) Exists\(ctx context.Context, path string, opts ...CallOption\) \(bool, error\)](<#Files.Exists>)
  - [func \(f \*Files\) Extract\(ctx context.Context, path string, archive io.Reader, opts ...CallOption\) error](<#Files.Extract>)
  - [func \(f \*Files\) List\(ctx context.Context, path string, opts ...CallOption\) \(\[\]FileEntry, error\)](<#Files.List>)
  - [func \(f \*Files\) Mkdir\(ctx context.Context, path string, parents bool, opts ...CallOption\) error](<#Files.Mkdir>)
  - [func \(f \*Files\) Move\(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption\) error](<#Files.Move>)
  - [func \(f \*Files\) Read\(ctx context.Context, path string, opts ...CallOption\) \(\[\]byte, error\)](<#Files.Read>)
  - [func \(f \*Files\) ReadTo\(ctx context.Context, path string, destination io.Writer, opts ...CallOption\) \(int64, error\)](<#Files.ReadTo>)
  - [func \(f \*Files\) Stat\(ctx context.Context, path string, opts ...CallOption\) \(\*FileEntry, error\)](<#Files.Stat>)
  - [func \(f \*Files\) Write\(ctx context.Context, path string, content \[\]byte, opts ...CallOption\) error](<#Files.Write>)
  - [func \(f \*Files\) WriteReader\(ctx context.Context, path string, content io.Reader, opts ...CallOption\) error](<#Files.WriteReader>)
- [type HTTPError](<#HTTPError>)
  - [func \(e \*HTTPError\) Error\(\) string](<#HTTPError.Error>)
- [type Handle](<#Handle>)
- [type Health](<#Health>)
- [type Info](<#Info>)
- [type K8sHelper](<#K8sHelper>)
  - [func NewK8sHelper\(restConfig \*rest.Config, log logr.Logger\) \(\*K8sHelper, error\)](<#NewK8sHelper>)
  - [func \(h \*K8sHelper\) WaitForSandboxReady\(ctx context.Context, sandboxName, namespace string\) error](<#K8sHelper.WaitForSandboxReady>)
- [type Key](<#Key>)
- [type ListOption](<#ListOption>)
  - [func WithLabelSelector\(selector string\) ListOption](<#WithLabelSelector>)
- [type Metadata](<#Metadata>)
- [type Options](<#Options>)
- [type ProcessEvent](<#ProcessEvent>)
- [type ProcessEventType](<#ProcessEventType>)
- [type ProcessHandle](<#ProcessHandle>)
  - [func \(h \*ProcessHandle\) Close\(\) error](<#ProcessHandle.Close>)
  - [func \(h \*ProcessHandle\) CloseStdin\(ctx context.Context\) error](<#ProcessHandle.CloseStdin>)
  - [func \(h \*ProcessHandle\) ProcessID\(\) int32](<#ProcessHandle.ProcessID>)
  - [func \(h \*ProcessHandle\) Recv\(\) \(\*ProcessEvent, error\)](<#ProcessHandle.Recv>)
  - [func \(h \*ProcessHandle\) ResizeTTY\(ctx context.Context, cols, rows uint32\) error](<#ProcessHandle.ResizeTTY>)
  - [func \(h \*ProcessHandle\) SendSignal\(ctx context.Context, signal ProcessSignal\) error](<#ProcessHandle.SendSignal>)
  - [func \(h \*ProcessHandle\) WriteStdin\(ctx context.Context, data \[\]byte\) error](<#ProcessHandle.WriteStdin>)
- [type ProcessSignal](<#ProcessSignal>)
- [type Runtime](<#Runtime>)
- [type Sandbox](<#Sandbox>)
  - [func New\(\_ context.Context, opts Options\) \(\*Sandbox, error\)](<#New>)
  - [func \(s \*Sandbox\) Annotations\(\) map\[string\]string](<#Sandbox.Annotations>)
  - [func \(s \*Sandbox\) ClaimName\(\) string](<#Sandbox.ClaimName>)
  - [func \(s \*Sandbox\) Close\(ctx context.Context\) error](<#Sandbox.Close>)
  - [func \(s \*Sandbox\) Commands\(\) \*Commands](<#Sandbox.Commands>)
  - [func \(s \*Sandbox\) Copy\(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption\) error](<#Sandbox.Copy>)
  - [func \(s \*Sandbox\) Delete\(ctx context.Context, path string, recursive bool, opts ...CallOption\) error](<#Sandbox.Delete>)
  - [func \(s \*Sandbox\) Disconnect\(ctx context.Context\) error](<#Sandbox.Disconnect>)
  - [func \(s \*Sandbox\) Exists\(ctx context.Context, path string, opts ...CallOption\) \(bool, error\)](<#Sandbox.Exists>)
  - [func \(s \*Sandbox\) ExpandVolume\(ctx context.Context, templateName string, target resource.Quantity\) \(VolumeExpansionResult, error\)](<#Sandbox.ExpandVolume>)
  - [func \(s \*Sandbox\) Extract\(ctx context.Context, path string, archive io.Reader, opts ...CallOption\) error](<#Sandbox.Extract>)
  - [func \(s \*Sandbox\) Files\(\) \*Files](<#Sandbox.Files>)
  - [func \(s \*Sandbox\) Health\(ctx context.Context, opts ...CallOption\) \(\*Health, error\)](<#Sandbox.Health>)
  - [func \(s \*Sandbox\) IsReady\(\) bool](<#Sandbox.IsReady>)
  - [func \(s \*Sandbox\) IsSuspended\(ctx context.Context\) \(bool, error\)](<#Sandbox.IsSuspended>)
  - [func \(s \*Sandbox\) List\(ctx context.Context, path string, opts ...CallOption\) \(\[\]FileEntry, error\)](<#Sandbox.List>)
  - [func \(s \*Sandbox\) Metadata\(ctx context.Context, opts ...CallOption\) \(\*Metadata, error\)](<#Sandbox.Metadata>)
  - [func \(s \*Sandbox\) Mkdir\(ctx context.Context, path string, parents bool, opts ...CallOption\) error](<#Sandbox.Mkdir>)
  - [func \(s \*Sandbox\) Move\(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption\) error](<#Sandbox.Move>)
  - [func \(s \*Sandbox\) Open\(ctx context.Context\) \(retErr error\)](<#Sandbox.Open>)
  - [func \(s \*Sandbox\) PodIP\(\) string](<#Sandbox.PodIP>)
  - [func \(s \*Sandbox\) PodName\(\) string](<#Sandbox.PodName>)
  - [func \(s \*Sandbox\) Read\(ctx context.Context, path string, opts ...CallOption\) \(\[\]byte, error\)](<#Sandbox.Read>)
  - [func \(s \*Sandbox\) ReadTo\(ctx context.Context, path string, destination io.Writer, opts ...CallOption\) \(int64, error\)](<#Sandbox.ReadTo>)
  - [func \(s \*Sandbox\) Resume\(ctx context.Context, opts ...CallOption\) error](<#Sandbox.Resume>)
  - [func \(s \*Sandbox\) Run\(ctx context.Context, command string, opts ...CallOption\) \(\*ExecutionResult, error\)](<#Sandbox.Run>)
  - [func \(s \*Sandbox\) SandboxName\(\) string](<#Sandbox.SandboxName>)
  - [func \(s \*Sandbox\) ServiceFQDN\(\) string](<#Sandbox.ServiceFQDN>)
  - [func \(s \*Sandbox\) Stat\(ctx context.Context, path string, opts ...CallOption\) \(\*FileEntry, error\)](<#Sandbox.Stat>)
  - [func \(s \*Sandbox\) Suspend\(ctx context.Context, opts ...CallOption\) error](<#Sandbox.Suspend>)
  - [func \(s \*Sandbox\) WatchDir\(ctx context.Context, path string, recursive bool, opts ...CallOption\) \(\<\-chan FileEvent, error\)](<#Sandbox.WatchDir>)
  - [func \(s \*Sandbox\) Watchers\(\) \*Watchers](<#Sandbox.Watchers>)
  - [func \(s \*Sandbox\) Write\(ctx context.Context, path string, content \[\]byte, opts ...CallOption\) error](<#Sandbox.Write>)
  - [func \(s \*Sandbox\) WriteReader\(ctx context.Context, path string, content io.Reader, opts ...CallOption\) error](<#Sandbox.WriteReader>)
- [type VolumeExpansionResult](<#VolumeExpansionResult>)
  - [func \(r VolumeExpansionResult\) IsComplete\(\) bool](<#VolumeExpansionResult.IsComplete>)
- [type Watchers](<#Watchers>)
  - [func \(w \*Watchers\) WatchDir\(ctx context.Context, path string, recursive bool, opts ...CallOption\) \(\_ \<\-chan FileEvent, retErr error\)](<#Watchers.WatchDir>)


### Constants

<a name="PodNameAnnotation"></a>

```go
const (

    // PodNameAnnotation is the deprecated annotation key on a Sandbox resource that identifies the name of the underlying pod.
    // Deprecated: New Sandboxes use their own name for the backing pod while non-empty legacy annotations may still be honored.
    PodNameAnnotation = "agents.x-k8s.io/pod-name"
)
```

### Variables

<a name="AttrClaimName"></a>Span attribute keys in the sandbox.\* namespace.

```go
var (
    AttrClaimName         = attribute.Key("sandbox.claim.name")
    AttrCommandExecutable = attribute.Key("sandbox.command.executable")
    AttrExitCode          = attribute.Key("sandbox.exit_code")
    AttrFilePath          = attribute.Key("sandbox.file.path")
    AttrFileSize          = attribute.Key("sandbox.file.size")
    AttrFileCount         = attribute.Key("sandbox.file.count")
    AttrFileExists        = attribute.Key("sandbox.file.exists")
    AttrGatewayName       = attribute.Key("sandbox.gateway.name")
    AttrGatewayNamespace  = attribute.Key("sandbox.gateway.namespace")
    AttrRequestID         = attribute.Key("sandbox.request_id")
)
```

<a name="ErrNotReady"></a>Sentinel errors returned by the SDK.

```go
var (
    ErrNotReady         = errors.New("sandbox is not ready")
    ErrTimeout          = errors.New("operation timed out")
    ErrClaimFailed      = errors.New("claim creation failed")
    ErrWarmPoolNotFound = errors.New("sandbox warm pool not found")
    ErrTemplateNotFound = errors.New("sandbox template not found")
    ErrPortForwardDied  = errors.New("port-forward connection lost")
    ErrNoSandboxService = errors.New("sandbox has no headless Service")
    ErrAlreadyOpen      = errors.New("sandbox is already open; call Close first")
    ErrOrphanedClaim    = errors.New("orphaned claim; call Close() to retry deletion")
    ErrRetriesExhausted = errors.New("retries exhausted")
    ErrSandboxDeleted   = errors.New("sandbox was deleted before becoming ready")
    ErrGatewayDeleted   = errors.New("gateway was deleted during address discovery")
    ErrResponseTooLarge = errors.New("response exceeded 16 MB limit")
    // ErrUnsupportedByRuntime is returned by operations the selected
    // runtime or connection cannot perform (e.g. Delete on the legacy
    // python-runtime, or Run with RuntimeSandboxd and APIURL).
    ErrUnsupportedByRuntime = errors.New("operation not supported by the sandbox runtime")
    // ErrProcessProtocol indicates an invalid or incomplete process event stream.
    ErrProcessProtocol = errors.New("invalid process event stream")
    // ErrConcurrentRecv indicates that another Recv is already in progress.
    ErrConcurrentRecv = errors.New("concurrent Recv on process handle")
)
```

<a name="NewTracerProvider"></a>
### func [NewTracerProvider](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/tracing.go>)

```go
func NewTracerProvider(ctx context.Context, serviceName string) (*sdktrace.TracerProvider, error)
```

NewTracerProvider creates a TracerProvider with an OTLP/gRPC exporter. The endpoint is read from OTEL\_EXPORTER\_OTLP\_ENDPOINT \(default: localhost:4317\). serviceName becomes the service.name resource attribute. The caller owns the returned provider and must call Shutdown when done.

<a name="CallOption"></a>
### type [CallOption](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

CallOption configures per\-call behavior for SDK operations.

```go
type CallOption func(*callOptions)
```

<a name="WithAppend"></a>
#### func [WithAppend](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithAppend() CallOption
```

WithAppend makes Files.Write or Files.WriteReader add to the end of the file instead of replacing it. An append is not atomic, and the call does not retry unless WithMaxAttempts is set, because a retry can add the content twice. Other operations ignore it. It cannot be combined with WithCreateOnly. Returns ErrUnsupportedByRuntime on the legacy python\-runtime.

<a name="WithCreateOnly"></a>
#### func [WithCreateOnly](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithCreateOnly() CallOption
```

WithCreateOnly makes Files.Write or Files.WriteReader fail with a 412 HTTPError if the path already exists. The call does not retry unless WithMaxAttempts is set, because a retry after a lost response would fail with 412. Other operations ignore it. It cannot be combined with WithAppend. Returns ErrUnsupportedByRuntime on the legacy python\-runtime.

<a name="WithEnv"></a>
#### func [WithEnv](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithEnv(env map[string]string) CallOption
```

WithEnv sets environment variables for a single Run or Commands.Start, merged over the sandbox's own environment \(a key given here wins\). Repeated calls accumulate. Both return ErrUnsupportedByRuntime on the legacy python\-runtime, which cannot carry them. Other operations ignore it.

```
result, err := client.Run(ctx, "echo $GREETING", sandbox.WithEnv(map[string]string{"GREETING": "hi"}))
```

<a name="WithMaxAttempts"></a>
#### func [WithMaxAttempts](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithMaxAttempts(n int) CallOption
```

WithMaxAttempts sets the maximum number of attempts for an operation. Values ≤0 are ignored and the default is used \(1 for Run, 6 for file operations\). Commands.Start rejects values greater than 1 because a non\-idempotent process creation cannot be safely replayed.

```
result, err := client.Run(ctx, "cat /etc/hostname", sandbox.WithMaxAttempts(6))
```

<a name="WithMaxDepth"></a>
#### func [WithMaxDepth](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithMaxDepth(n int) CallOption
```

WithMaxDepth limits how many directory levels a recursive Files.List descends, where 1 lists only the directory's own entries. Values \<= 0 are ignored. It has no effect without WithRecursive.

<a name="WithPTY"></a>
#### func [WithPTY](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithPTY(cols, rows uint32) CallOption
```

WithPTY allocates a pseudo\-terminal for Commands.Start and merges stderr into stdout. Both dimensions must be in \[1, 65535\]. Run rejects the option; other operations ignore it.

<a name="WithRecursive"></a>
#### func [WithRecursive](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithRecursive() CallOption
```

WithRecursive makes Files.List include nested entries. Entry names are then paths relative to the listed directory. List returns ErrUnsupportedByRuntime on the legacy python\-runtime. Other operations ignore it.

<a name="WithTimeout"></a>
#### func [WithTimeout](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithTimeout(d time.Duration) CallOption
```

WithTimeout sets the total timeout for a single operation. HTTP operations override their default RequestTimeout. For Commands.Start it covers the entire stream, including startup; Start has no default timeout.

<a name="WithWorkingDir"></a>
#### func [WithWorkingDir](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithWorkingDir(dir string) CallOption
```

WithWorkingDir sets the working directory for Run or Commands.Start, relative to the sandbox root \(the default\). sandboxd rejects a directory that resolves outside the root. Both return ErrUnsupportedByRuntime on the legacy python\-runtime. Other operations ignore it.

<a name="Client"></a>
### type [Client](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/client.go>)

Client manages sandbox lifecycles and tracks active handles.

```go
type Client struct {
    // contains filtered or unexported fields
}
```

<a name="NewClient"></a>
#### func [NewClient](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/client.go>)

```go
func NewClient(_ context.Context, opts Options) (*Client, error)
```

NewClient creates a Client with shared configuration.

<a name="Client.CreateSandbox"></a>
#### func \(\*Client\) [CreateSandbox](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/client.go>)

```go
func (c *Client) CreateSandbox(ctx context.Context, warmPoolName, namespace string, opts ...CreateOption) (*Sandbox, error)
```

CreateSandbox provisions a new sandbox and returns a managed handle. Optional CreateOption values override or merge onto the Client's base Options for this call. On failure, a claim with a generated name is cleaned up, and the Client keeps tracking it if that delete fails. A claim named with WithClaimName is left in place, and the Client tracks it only once CreateSandbox succeeds. DeleteAll and auto\-cleanup also delete a claim with a generated name while CreateSandbox waits for its sandbox, and CreateSandbox then returns an error.

<a name="Client.DeleteAll"></a>
#### func \(\*Client\) [DeleteAll](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/client.go>)

```go
func (c *Client) DeleteAll(ctx context.Context)
```

DeleteAll closes every tracked handle, which deletes its claim. Best\-effort: the Client keeps tracking a handle whose Close fails, so a later DeleteAll retries it.

<a name="Client.DeleteSandbox"></a>
#### func \(\*Client\) [DeleteSandbox](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/client.go>)

```go
func (c *Client) DeleteSandbox(ctx context.Context, claimName, namespace string) error
```

DeleteSandbox closes the handle tracked for the claim, which deletes the claim. If Close fails, the Client keeps tracking the handle, so calling DeleteSandbox again retries it. A claim the Client does not track is deleted by name. If the tracked handle holds another claim by the time DeleteSandbox gets to it, DeleteSandbox leaves the handle alone.

<a name="Client.EnableAutoCleanup"></a>
#### func \(\*Client\) [EnableAutoCleanup](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/client.go>)

```go
func (c *Client) EnableAutoCleanup() (stop func())
```

EnableAutoCleanup deletes tracked sandboxes on SIGINT/SIGTERM. Claims created with WithClaimName are caller\-owned: their handles are disconnected but the claims are kept. Call the returned function to stop the signal handler.

<a name="Client.GetSandbox"></a>
#### func \(\*Client\) [GetSandbox](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/client.go>)

```go
func (c *Client) GetSandbox(ctx context.Context, claimName, namespace string) (*Sandbox, error)
```

GetSandbox retrieves an existing sandbox by claim name. Returns the cached handle if connected, otherwise re\-attaches. Re\-attaching returns ErrSandboxDeleted if the claim is being deleted or was replaced. A suspended sandbox returns a handle that is not ready; call Resume on it. If re\-attaching fails, the Client keeps tracking the previous handle so that DeleteAll still deletes its claim. It stops tracking that handle if the claim is gone or was replaced.

<a name="Client.ListActiveSandboxes"></a>
#### func \(\*Client\) [ListActiveSandboxes](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/client.go>)

```go
func (c *Client) ListActiveSandboxes() []Key
```

ListActiveSandboxes returns the connected and suspended handles, and stops tracking the other handles the caller disconnected.

<a name="Client.ListAllSandboxes"></a>
#### func \(\*Client\) [ListAllSandboxes](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/client.go>)

```go
func (c *Client) ListAllSandboxes(ctx context.Context, namespace string, opts ...ListOption) ([]string, error)
```

ListAllSandboxes lists SandboxClaim names in the given namespace, optionally narrowed with WithLabelSelector.

<a name="Commands"></a>
### type [Commands](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/commands.go>)

Commands provides command execution on a sandbox.

```go
type Commands struct {
    // contains filtered or unexported fields
}
```

<a name="Commands.Run"></a>
#### func \(\*Commands\) [Run](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/commands.go>)

```go
func (c *Commands) Run(ctx context.Context, command string, opts ...CallOption) (*ExecutionResult, error)
```

Run executes a command in the sandbox and returns the result. The combined JSON response \(stdout \+ stderr \+ metadata\) is limited to 16 MB; commands producing more output will fail with ErrResponseTooLarge.

Because command execution is not idempotent, Run defaults to a single attempt \(no retries\). For idempotent commands that should retry on transient server errors \(502, 503, etc.\), use WithMaxAttempts:

```
result, err := client.Run(ctx, "cat /etc/hostname", sandbox.WithMaxAttempts(6))
```

WithMaxAttempts applies only to the legacy runtime. With RuntimeSandboxd, Run issues a single gRPC Execute regardless of the configured attempts.

WithEnv and WithWorkingDir apply only to RuntimeSandboxd; the legacy runtime returns ErrUnsupportedByRuntime rather than silently ignoring them. Run rejects WithPTY with an InvalidArgument error because Execute has no terminal; use Start to run a command on a pseudo\-terminal.

<a name="Commands.Start"></a>
#### func \(\*Commands\) [Start](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/commands.go>)

```go
func (c *Commands) Start(ctx context.Context, command string, opts ...CallOption) (handle *ProcessHandle, err error)
```

Start starts a sandboxd command and returns after receiving its process ID. It preserves Run's shell\-string, WithEnv and WithWorkingDir semantics. Use WithPTY to allocate a pseudo\-terminal. The caller must Recv through the exit event to io.EOF, or Close the handle. The context and an explicit WithTimeout cover the entire stream; there is no default RequestTimeout. Start never retries and rejects WithMaxAttempts \> 1. The legacy runtime and REST\-only connections return ErrUnsupportedByRuntime.

<a name="ConnectionStrategy"></a>
### type [ConnectionStrategy](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/strategy.go>)

ConnectionStrategy defines how the SDK discovers or reaches a runtime's HTTP endpoint, either directly or through the sandbox\-router.

```go
type ConnectionStrategy interface {
    Connect(ctx context.Context) (baseURL string, err error)
    Close() error
}
```

<a name="Connectivity"></a>
### type [Connectivity](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/options.go>)

Connectivity selects the transport used to reach the in\-sandbox runtime.

```go
type Connectivity string
```

<a name="ConnectivityPortForward"></a>

```go
const (
    // ConnectivityPortForward reaches the sandbox over a SPDY port-forward
    // brokered by the apiserver. Works from anywhere a kubeconfig does,
    // including a laptop or CI runner. Default.
    //
    // With RuntimeSandboxd the forward targets the sandbox pod itself, which
    // does not work for Kata or gVisor pods: their workload does not listen in
    // the pod's host-side network namespace. Use an in-cluster mode, or
    // ConnectivityRouterPortForward.
    // RuntimeLegacyPython forwards to the sandbox-router instead and is
    // unaffected.
    ConnectivityPortForward Connectivity = "port-forward"

    // ConnectivityRouterPortForward port-forwards the sandbox-router, which
    // proxies sandboxd's REST API to SandboxdRESTPort and its gRPC API (Run,
    // Start, and Watchers) to SandboxdGRPCPort. gRPC needs sandbox-router
    // v1.0.9 or later. Requires RuntimeSandboxd. The legacy runtime already
    // uses ConnectivityPortForward for the same tunnel. This is the laptop or
    // CI path for Kata and gVisor sandboxes, which pod port-forward cannot
    // reach.
    //
    // The router strips the Authorization header, so with --auth-token-* the
    // SDK sends SandboxdAuthToken as X-Sandboxd-Token instead (sandboxd
    // accepts both). The router also caps each REST request at its
    // ProxyTimeout (default 180s), so raise ProxyTimeout for longer file
    // transfers.
    ConnectivityRouterPortForward Connectivity = "router-port-forward"
    // ConnectivityInClusterService dials the Sandbox's headless Service by
    // its in-cluster DNS name (Status.ServiceFQDN), taking the apiserver —
    // and, for RuntimeLegacyPython, the sandbox-router, off the data path.
    //
    // Prefer this over ConnectivityInClusterPodIP when sandboxes cross a trust
    // boundary. The Service's selector only ever matches its own Sandbox's
    // pod, so a pod IP that Kubernetes has since reassigned to another
    // tenant would be caught when the TTL expires. A deleted Sandbox takes
    // its Service with it: connections then fail rather than landing on a stranger.
    // (DNS caching still leaves a TTL-bounded window)
    //
    // Requires the Sandbox to have a Service — set spec.service: true on
    // the template. Open fails when Status.ServiceFQDN is empty rather than
    // falling back to the pod IP, so the safety property cannot be lost
    // silently.
    ConnectivityInClusterService Connectivity = "in-cluster-service"

    // ConnectivityInClusterPodIP dials Status.PodIP. It needs no Service, so
    // it works against any Sandbox without template changes.
    //
    // It carries the pod IP's reuse hazard: nothing detects that the sandbox
    // pod was rescheduled, so requests can continue to a stale address that
    // Kubernetes may have since reassigned to an unrelated pod. Use
    // ConnectivityInClusterService where that matters.
    ConnectivityInClusterPodIP Connectivity = "in-cluster-pod-ip"
)
```

<a name="CreateOption"></a>
### type [CreateOption](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

CreateOption configures per\-sandbox options for Client.CreateSandbox, overriding or merging onto the Client's base Options for that call.

```go
type CreateOption func(*createOptions)
```

<a name="WithAdoptExisting"></a>
#### func [WithAdoptExisting](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithAdoptExisting() CreateOption
```

WithAdoptExisting makes a single CreateSandbox call attach to an existing SandboxClaim named by WithClaimName instead of failing when it already exists. See Options.AdoptExisting for the checks applied to the existing claim.

<a name="WithClaimEnv"></a>
#### func [WithClaimEnv](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithClaimEnv(env []extv1beta1.EnvVar) CreateOption
```

WithClaimEnv sets the environment variables injected into the SandboxClaim for a single CreateSandbox call, replacing Client\-level Options.Env.

<a name="WithClaimLabels"></a>
#### func [WithClaimLabels](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithClaimLabels(labels map[string]string) CreateOption
```

WithClaimLabels merges labels onto the SandboxClaim metadata for a single CreateSandbox call. Per\-call keys override colliding Client\-level Options.Labels keys; the SDK's created\-by label always wins. Repeated calls accumulate.

<a name="WithClaimName"></a>
#### func [WithClaimName](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithClaimName(name string) CreateOption
```

WithClaimName sets a deterministic SandboxClaim name for a single CreateSandbox call. See Options.ClaimName.

<a name="WithPodAnnotations"></a>
#### func [WithPodAnnotations](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithPodAnnotations(annotations map[string]string) CreateOption
```

WithPodAnnotations merges annotations onto spec.additionalPodMetadata.annotations for a single CreateSandbox call. Per\-call keys override colliding Client\-level Options.PodAnnotations keys. Repeated calls accumulate.

<a name="WithPodLabels"></a>
#### func [WithPodLabels](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithPodLabels(labels map[string]string) CreateOption
```

WithPodLabels merges labels onto spec.additionalPodMetadata.labels for a single CreateSandbox call. Per\-call keys override colliding Client\-level Options.PodLabels keys. Repeated calls accumulate.

<a name="WithSandboxReadyTimeout"></a>
#### func [WithSandboxReadyTimeout](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithSandboxReadyTimeout(d time.Duration) CreateOption
```

WithSandboxReadyTimeout sets how long a single CreateSandbox call waits for the sandbox to become ready, replacing Client\-level Options.SandboxReadyTimeout. Zero keeps the Client\-level value.

<a name="WithShutdownAfter"></a>
#### func [WithShutdownAfter](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithShutdownAfter(d time.Duration) CreateOption
```

WithShutdownAfter sets the claim lifetime for a single CreateSandbox call, replacing Client\-level Options.ShutdownAfter. Zero means no expiry.

<a name="WithShutdownPolicy"></a>
#### func [WithShutdownPolicy](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithShutdownPolicy(p extv1beta1.ShutdownPolicy) CreateOption
```

WithShutdownPolicy sets spec.lifecycle.shutdownPolicy for a single CreateSandbox call, replacing Client\-level Options.ShutdownPolicy.

<a name="WithTTLSecondsAfterFinished"></a>
#### func [WithTTLSecondsAfterFinished](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithTTLSecondsAfterFinished(seconds int32) CreateOption
```

WithTTLSecondsAfterFinished sets spec.lifecycle.ttlSecondsAfterFinished for a single CreateSandbox call, replacing Client\-level Options.TTLSecondsAfterFinished.

<a name="WithVolumeClaimTemplates"></a>
#### func [WithVolumeClaimTemplates](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithVolumeClaimTemplates(templates []sandboxv1beta1.PersistentVolumeClaimTemplate) CreateOption
```

WithVolumeClaimTemplates sets spec.volumeClaimTemplates on the SandboxClaim for a single CreateSandbox call, replacing Client\-level Options.VolumeClaimTemplates.

<a name="DirectStrategy"></a>
### type [DirectStrategy](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/strategy.go>)

DirectStrategy connects using a pre\-configured URL, bypassing all discovery.

```go
type DirectStrategy struct {
    URL string
}
```

<a name="DirectStrategy.Close"></a>
#### func \(\*DirectStrategy\) [Close](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/strategy.go>)

```go
func (s *DirectStrategy) Close() error
```



<a name="DirectStrategy.Connect"></a>
#### func \(\*DirectStrategy\) [Connect](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/strategy.go>)

```go
func (s *DirectStrategy) Connect(_ context.Context) (string, error)
```



<a name="ExecutionResult"></a>
### type [ExecutionResult](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

ExecutionResult holds the result of a command execution in the sandbox.

```go
type ExecutionResult struct {
    Stdout   string `json:"stdout"`
    Stderr   string `json:"stderr"`
    ExitCode int    `json:"exit_code"`
}
```

<a name="FileEntry"></a>
### type [FileEntry](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

FileEntry represents a file or directory entry in the sandbox. It is runtime\-neutral: the SDK decodes the legacy wire format \(mod\_time as a float POSIX timestamp\) and the sandboxd wire format \(modified\_at as an RFC 3339 string, plus mode\) into this one shape.

```go
type FileEntry struct {
    // Name is the entry's base name, or its path relative to the listed
    // directory after a WithRecursive listing.
    Name    string
    Size    int64
    Type    FileType
    ModTime time.Time
    // Mode holds octal permission bits (e.g. "0644"). Only populated by
    // the sandboxd runtime; empty on legacy.
    Mode string
}
```

<a name="FileEvent"></a>
### type [FileEvent](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/watcher.go>)

FileEvent describes a single filesystem change within a watched directory.

```go
type FileEvent struct {
    // Type classifies the change.
    Type FileEventType
    // Path is the sandbox-relative path of the affected file or
    // directory. For Rename events this is the old (source) path; the
    // new path, when inside the watched tree, arrives as a separate
    // Create event.
    Path string
    // Error carries a human-readable message for Error events; empty otherwise.
    Error string
}
```

<a name="FileEventType"></a>
### type [FileEventType](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/watcher.go>)

FileEventType classifies a filesystem change observed by WatchDir.

```go
type FileEventType string
```

<a name="FileEventCreate"></a>

```go
const (
    // FileEventCreate indicates a new file or directory was created.
    FileEventCreate FileEventType = "create"
    // FileEventWrite indicates an existing file's contents were modified.
    FileEventWrite FileEventType = "write"
    // FileEventRemove indicates a file or directory was removed.
    FileEventRemove FileEventType = "remove"
    // FileEventRename indicates a file or directory was renamed or moved
    // out of the watched tree. Path carries the OLD (source) name; when
    // the new name lands inside the watched tree it arrives as a separate
    // FileEventCreate. Pair the two to reconstruct renames.
    FileEventRename FileEventType = "rename"
    // FileEventChmod indicates permissions or ownership changed.
    FileEventChmod FileEventType = "chmod"
    // FileEventError indicates a watch error. Terminal errors are the
    // last event before the stream ends; non-fatal ones (event overflow,
    // unwatchable subdirectories in recursive mode) arrive mid-stream
    // and the watch continues.
    FileEventError FileEventType = "error"
)
```

<a name="FileType"></a>
### type [FileType](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

FileType represents the type of a file entry.

```go
type FileType string
```

<a name="FileTypeFile"></a>

```go
const (
    FileTypeFile      FileType = "file"
    FileTypeDirectory FileType = "directory"
)
```

<a name="Files"></a>
### type [Files](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

Files provides file operations on a sandbox.

```go
type Files struct {
    // contains filtered or unexported fields
}
```

<a name="Files.Copy"></a>
#### func \(\*Files\) [Copy](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) Copy(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption) error
```

Copy copies the file or directory at source to destination, with the same destination rules, retry behavior, and runtime support as Move.

<a name="Files.Delete"></a>
#### func \(\*Files\) [Delete](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) Delete(ctx context.Context, path string, recursive bool, opts ...CallOption) error
```

Delete removes a file or directory in the sandbox. When recursive is true, directories are removed with their contents \(rm \-rf semantics\); otherwise deleting a non\-empty directory fails with a 409 HTTPError.

Only supported by the sandboxd runtime: the legacy python\-runtime has no delete endpoint, and calls return ErrUnsupportedByRuntime.

<a name="Files.Exists"></a>
#### func \(\*Files\) [Exists](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) Exists(ctx context.Context, path string, opts ...CallOption) (bool, error)
```

Exists checks if a file or directory exists at the given path in the sandbox.

<a name="Files.Extract"></a>
#### func \(\*Files\) [Extract](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) Extract(ctx context.Context, path string, archive io.Reader, opts ...CallOption) error
```

Extract unpacks a tar archive, optionally gzipped, into the directory at path, creating it when missing. "/" names the sandbox root. The archive is streamed once. Extract does not retry, and WithMaxAttempts above 1 is an error, because a reader cannot be replayed. The unpack is not atomic, so a failure leaves the entries written so far. The archive size is capped by MaxUploadSize.

Only supported by the sandboxd runtime.

<a name="Files.List"></a>
#### func \(\*Files\) [List](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) List(ctx context.Context, path string, opts ...CallOption) ([]FileEntry, error)
```

List returns the contents of a directory in the sandbox. WithRecursive includes nested entries, and WithMaxDepth limits how deep it goes. Both need the sandboxd runtime.

<a name="Files.Mkdir"></a>
#### func \(\*Files\) [Mkdir](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) Mkdir(ctx context.Context, path string, parents bool, opts ...CallOption) error
```

Mkdir creates a directory in the sandbox. It succeeds when the directory already exists, so it retries like Delete. When parents is false, a missing parent directory fails with a 404 HTTPError.

Only supported by the sandboxd runtime.

<a name="Files.Move"></a>
#### func \(\*Files\) [Move](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) Move(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption) error
```

Move renames the file or directory at source to destination, creating missing parent directories of destination. An existing destination fails with a 409 HTTPError unless overwrite is true, which replaces a file but never a directory.

Move does not retry unless WithMaxAttempts is set, because a repeat after a lost response fails with 404. Only supported by the sandboxd runtime.

<a name="Files.Read"></a>
#### func \(\*Files\) [Read](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) Read(ctx context.Context, path string, opts ...CallOption) ([]byte, error)
```

Read downloads a file from the sandbox and returns its complete contents. With the sandboxd runtime, reading a directory fails with a 409 HTTPError. Reading the sandbox root \("/" or "."\) is the exception: it fails locally before any request, so the error is not an HTTPError.

<a name="Files.ReadTo"></a>
#### func \(\*Files\) [ReadTo](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) ReadTo(ctx context.Context, path string, destination io.Writer, opts ...CallOption) (int64, error)
```

ReadTo downloads a file into a caller\-owned destination without buffering the complete response. It returns the number of bytes written. The destination is never closed. If the response exceeds MaxDownloadSize, ReadTo writes at most MaxDownloadSize bytes and returns an error. Data written before an error or context cancellation remains in the destination.

<a name="Files.Stat"></a>
#### func \(\*Files\) [Stat](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) Stat(ctx context.Context, path string, opts ...CallOption) (*FileEntry, error)
```

Stat returns the type, size, mode, and modification time of the file or directory at path. "/" names the sandbox root. A missing path fails with a 404 HTTPError.

Only supported by the sandboxd runtime.

<a name="Files.Write"></a>
#### func \(\*Files\) [Write](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) Write(ctx context.Context, path string, content []byte, opts ...CallOption) error
```

Write uploads content to the sandbox.

With the legacy runtime the path must be a plain filename without directory separators \(e.g., "script.py", not "dir/script.py"\). The sandboxd runtime supports relative paths and creates parent directories automatically. On sandboxd, WithAppend and WithCreateOnly add to the file or fail if it exists.

The entire content is buffered in memory to support retries on transient failures. Content exceeding MaxUploadSize \(default 256 MB\) is rejected before any network I/O.

<a name="Files.WriteReader"></a>
#### func \(\*Files\) [WriteReader](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/files.go>)

```go
func (f *Files) WriteReader(ctx context.Context, path string, content io.Reader, opts ...CallOption) error
```

WriteReader uploads content read from content without buffering the entire payload in memory. Streaming uploads use a single request attempt because a generic io.Reader cannot be replayed safely after a partial request. Passing WithMaxAttempts with a value greater than 1 returns an error; it is not silently reduced to a single attempt.

With the legacy runtime, path must be a plain filename. The sandboxd runtime accepts relative paths and creates parent directories automatically. For an unknown\-length reader, MaxUploadSize is enforced while the request is being streamed; the server may therefore receive a prefix before an oversized upload is rejected. Legacy streaming uploads use HTTP chunked transfer encoding, so compatible runtimes and proxies must accept streaming request bodies without a Content\-Length header.

<a name="HTTPError"></a>
### type [HTTPError](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

HTTPError represents a non\-OK HTTP response from the sandbox.

```go
type HTTPError struct {
    StatusCode int
    Body       string
    Operation  string
}
```

<a name="HTTPError.Error"></a>
#### func \(\*HTTPError\) [Error](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func (e *HTTPError) Error() string
```



<a name="Handle"></a>
### type [Handle](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

Handle provides high\-level interaction with a sandbox instance. Sandbox implements this interface; consumers should accept Handle in their APIs to enable testing with mocks. For sub\-object access \(Commands\(\), Files\(\)\), use the concrete \*Sandbox type directly.

```go
type Handle interface {
    Open(ctx context.Context) error
    Close(ctx context.Context) error
    Disconnect(ctx context.Context) error
    IsReady() bool

    Run(ctx context.Context, command string, opts ...CallOption) (*ExecutionResult, error)
    Write(ctx context.Context, path string, content []byte, opts ...CallOption) error
    Read(ctx context.Context, path string, opts ...CallOption) ([]byte, error)
    List(ctx context.Context, path string, opts ...CallOption) ([]FileEntry, error)
    Exists(ctx context.Context, path string, opts ...CallOption) (bool, error)
}
```

<a name="Health"></a>
### type [Health](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

Health is the sandboxd runtime's report from GET /v1/health.

```go
type Health struct {
    Status string `json:"status"`
    // UptimeSeconds is how long sandboxd has been running.
    UptimeSeconds int64 `json:"uptime_seconds"`
}
```

<a name="Info"></a>
### type [Info](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

Info provides read\-only access to sandbox identity metadata.

```go
type Info interface {
    ClaimName() string
    SandboxName() string
    PodName() string
    PodIP() string
    Annotations() map[string]string
}
```

<a name="K8sHelper"></a>
### type [K8sHelper](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/k8s.go>)

K8sHelper encapsulates all Kubernetes API interactions for sandbox lifecycle management. It can be shared across multiple Sandbox instances.

```go
type K8sHelper struct {
    AgentsClient     agentsv1beta1.AgentsV1beta1Interface
    ExtensionsClient extensionsv1beta1.ExtensionsV1beta1Interface
    DynamicClient    dynamic.Interface
    CoreClient       corev1client.CoreV1Interface
    DiscoveryClient  discoveryv1client.DiscoveryV1Interface
    RestConfig       *rest.Config

    Log logr.Logger
}
```

<a name="NewK8sHelper"></a>
#### func [NewK8sHelper](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/k8s.go>)

```go
func NewK8sHelper(restConfig *rest.Config, log logr.Logger) (*K8sHelper, error)
```

NewK8sHelper creates a K8sHelper by loading kubeconfig and constructing all required clientsets. If restConfig is non\-nil it is used directly; otherwise in\-cluster config is tried first, then \~/.kube/config.

<a name="K8sHelper.WaitForSandboxReady"></a>
#### func \(\*K8sHelper\) [WaitForSandboxReady](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/k8s.go>)

```go
func (h *K8sHelper) WaitForSandboxReady(ctx context.Context, sandboxName, namespace string) error
```

WaitForSandboxReady waits until the named Sandbox has a true Ready condition. sandboxName is the backing Sandbox name, not the SandboxClaim name. It does not connect to the runtime. Use a context deadline to bound the wait; cancellation and deadline errors are detectable with errors.Is. A missing Sandbox is waited for, while deletion observed during the watch returns ErrSandboxDeleted. A terminal Ready=False reason such as PodFailed returns ErrClaimFailed. API list/watch failures are retried until ctx ends.

<a name="Key"></a>
### type [Key](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/client.go>)

Key identifies a tracked sandbox in the registry.

```go
type Key struct {
    Namespace string
    ClaimName string
}
```

<a name="ListOption"></a>
### type [ListOption](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

ListOption configures Client.ListAllSandboxes.

```go
type ListOption func(*listOptions)
```

<a name="WithLabelSelector"></a>
#### func [WithLabelSelector](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

```go
func WithLabelSelector(selector string) ListOption
```

WithLabelSelector restricts the listing to claims matching a Kubernetes label selector, for example "app=agent,tier\!=dev". Pair it with Options.Labels, which stamps labels on the claims the client creates.

<a name="Metadata"></a>
### type [Metadata](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

Metadata is the non\-sensitive, workload\-scoped configuration sandboxd serves from GET /v1/metadata.

```go
type Metadata struct {
    // Env holds the environment variables sandboxd exposes: only names
    // matching its --metadata-env-prefix, minus anything that looks like a
    // credential. It is never nil.
    Env map[string]string `json:"env"`
}
```

<a name="Options"></a>
### type [Options](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/options.go>)

Options configures a Sandbox instance.

```go
type Options struct {
    // WarmPoolName is the name of the SandboxWarmPool to use.
    // Required in Options before calling Open() to provision a new sandbox.
    // Optional on Client-level Options; pass the pool name per-sandbox to
    // CreateSandbox instead.
    // Must be a valid Kubernetes DNS subdomain (lowercase, [a-z0-9.-]).
    WarmPoolName string

    // ClaimName is an optional deterministic name for the SandboxClaim.
    // When empty, Kubernetes generates a unique name with prefix "sandbox-claim-".
    // When set and a SandboxClaim with this name already exists in Namespace,
    // Open fails with ErrClaimFailed unless AdoptExisting is also set.
    // A named claim is caller-owned: a failed Open and
    // Client.EnableAutoCleanup leave it in place; Close still deletes it.
    // Must be a valid Kubernetes DNS subdomain (lowercase, [a-z0-9.-]).
    // NewClient rejects it; use WithClaimName with Client.CreateSandbox.
    ClaimName string

    // AdoptExisting makes Open attach to an existing SandboxClaim named
    // ClaimName when creating it returns HTTP 409 Conflict, instead of
    // failing. The existing claim must reference the same WarmPoolName and
    // must not be terminating, and Open fails if it is replaced or starts
    // terminating before its sandbox name resolves. Creation options are not
    // reapplied to an adopted claim.
    // Requires ClaimName. NewClient rejects it; use WithAdoptExisting with
    // Client.CreateSandbox.
    AdoptExisting bool

    // Runtime selects the in-sandbox runtime API. Default: RuntimeLegacyPython.
    // RuntimeSandboxd talks to sandboxd on the sandbox pod, so GatewayName is
    // not supported with it. APIURL remains available as an advanced/testing
    // escape hatch for the REST endpoint only: Run needs the gRPC endpoint and
    // returns ErrUnsupportedByRuntime with it.
    Runtime Runtime

    // Connectivity selects the transport. Default: ConnectivityPortForward.
    //
    // The in-cluster values conflict with both GatewayName and APIURL, and
    // require that this process runs inside the same cluster as the sandbox
    // pods. ConnectivityRouterPortForward also conflicts with GatewayName and
    // APIURL.
    Connectivity Connectivity

    // SandboxdRESTPort is the pod port of sandboxd's Filesystem & Runtime
    // REST API. Only used with RuntimeSandboxd. Default: 8080.
    SandboxdRESTPort int

    // SandboxdGRPCPort is the pod port of sandboxd's gRPC ProcessService.
    // Only used with RuntimeSandboxd. Default: 9090.
    SandboxdGRPCPort int

    // SandboxdAuthToken is the token for a sandboxd started with
    // --auth-token-sha256 or --auth-token-file. The SDK sends it on every
    // REST request and gRPC call, as "Authorization: Bearer <token>" or, with
    // ConnectivityRouterPortForward, as "X-Sandboxd-Token" because the router
    // strips Authorization. Only used with RuntimeSandboxd. Must be printable
    // ASCII with no spaces. The SDK never logs it. It is not encrypted on the
    // wire. Default: none.
    SandboxdAuthToken string

    // RouterAuthToken is the token for a sandbox-router started with
    // --authz-mode=tokenreview, or scoped-token with a v1 or sandbox-scoped v2
    // token. The SDK sends it as "Authorization: Bearer <token>" on every REST
    // request and gRPC call. A scoped token binds one Sandbox, so mint it after
    // the SandboxClaim binds, attach with GetSandbox on a Client of its own,
    // and set DisablePodIPRouting because the router rejects X-Sandbox-Pod-IP.
    // The token can't change after New or NewClient, so calls fail as
    // unauthenticated once it expires. Requires ConnectivityRouterPortForward.
    // Must be printable ASCII with no spaces. The SDK never logs it.
    // Default: none.
    RouterAuthToken string

    // Namespace where the SandboxClaim will be created. Default: "default".
    // Must be a valid Kubernetes DNS label (lowercase, [a-z0-9-]).
    Namespace string

    // RouterNamespace is where port-forward modes find sandbox-router-svc
    // (shipped manifests use "agent-sandbox-system"). Default: Namespace.
    RouterNamespace string

    // GatewayName enables Gateway mode. The client watches this Gateway resource
    // for an external IP, then routes through the sandbox-router.
    // Must be a valid Kubernetes DNS subdomain (lowercase, [a-z0-9.-]).
    GatewayName string

    // GatewayNamespace is where the Gateway lives. Default: "default".
    // Must be a valid Kubernetes DNS label (lowercase, [a-z0-9-]).
    GatewayNamespace string

    // GatewayScheme is the URL scheme used when constructing the base URL
    // from the Gateway's address. Default: "http".
    GatewayScheme string

    // APIURL enables Direct URL mode. The client connects directly to this URL,
    // bypassing gateway discovery. Takes precedence over GatewayName.
    APIURL string

    // ServerPort is the port the sandbox runtime listens on. Default: 8888.
    ServerPort int

    // Env is the list of environment variables to inject into the SandboxClaim.
    // Setting Env forces a cold start from the warm pool template.
    // SandboxTemplate must set envVarsInjectionPolicy to Allowed, or Overrides
    // to also replace variables the template sets.
    Env []extv1beta1.EnvVar

    // Labels are added to every SandboxClaim this client creates, so they can
    // be selected later (see WithLabelSelector). The SDK's own created-by label
    // always wins over a colliding key.
    Labels map[string]string

    // ShutdownAfter expires every SandboxClaim this client creates that long
    // after creation, so a crashed client cannot leak sandboxes. The claim
    // gets spec.lifecycle.shutdownTime and the Delete shutdown policy; the
    // deadline is rounded up to a whole second. Zero (the default) means no expiry.
    ShutdownAfter time.Duration

    // ShutdownPolicy sets spec.lifecycle.shutdownPolicy on every SandboxClaim
    // this client creates: Delete, DeleteForeground, or Retain. Empty means
    // Delete when ShutdownAfter or TTLSecondsAfterFinished is set. The API's own
    // default for an omitted policy is Retain.
    ShutdownPolicy extv1beta1.ShutdownPolicy

    // TTLSecondsAfterFinished sets spec.lifecycle.ttlSecondsAfterFinished on
    // every SandboxClaim this client creates. Nil (the default) leaves it unset.
    TTLSecondsAfterFinished *int32

    // PodLabels are propagated to the backing Sandbox Pod via
    // spec.additionalPodMetadata.labels (unlike Labels, which are placed on the
    // SandboxClaim object itself). Label keys must carry a domain prefix from
    // the controller's label-domain allowlist (default: sandbox.users.io).
    PodLabels map[string]string

    // PodAnnotations are propagated to the backing Sandbox Pod via
    // spec.additionalPodMetadata.annotations.
    PodAnnotations map[string]string

    // VolumeClaimTemplates is a list of persistent volume claim templates to
    // create for the sandbox via spec.volumeClaimTemplates. Setting
    // VolumeClaimTemplates forces a cold start because warm pool pods do not
    // have these volumes.
    VolumeClaimTemplates []sandboxv1beta1.PersistentVolumeClaimTemplate

    // SandboxReadyTimeout is how long to wait for the sandbox to become ready. Default: 180s.
    SandboxReadyTimeout time.Duration

    // GatewayReadyTimeout is how long to wait for the gateway IP. Default: 180s.
    GatewayReadyTimeout time.Duration

    // PortForwardReadyTimeout is how long to wait for port-forward to be established. Default: 30s.
    PortForwardReadyTimeout time.Duration

    // CleanupTimeout is how long to wait for claim deletion during both Open
    // rollback and Close. Uses a detached context so cleanup succeeds even if
    // the caller's context is already cancelled. Default: 30s.
    CleanupTimeout time.Duration

    // WaitForTermination makes Close delete the claim with foreground
    // propagation and wait until the claim is gone. The wait shares
    // CleanupTimeout, so raise it above the Pod's termination grace period.
    // Cancelling the context passed to Close stops the wait. The caller needs
    // "get" on SandboxClaims. Client.DeleteSandbox on a claim this client does
    // not track deletes it without waiting. Default: false.
    WaitForTermination bool

    // RequestTimeout is the total timeout for a single SDK method call
    // (e.g., Run, Read, Write), encompassing all retry attempts and backoff
    // sleeps. Applied only when the caller's context has no deadline.
    // Default: 180s.
    RequestTimeout time.Duration

    // PerAttemptTimeout bounds the time to receive response headers per
    // HTTP attempt. Stopped on success so body reads use RequestTimeout.
    // Default: 60s.
    PerAttemptTimeout time.Duration

    // MaxDownloadSize is the maximum response body size for Read() and ReadTo().
    // Run() uses a fixed 16 MB decode limit; List() and Exists() use a
    // fixed 8 MB internal limit. Default: 256 MB.
    MaxDownloadSize int64

    // MaxUploadSize is the maximum content size for Write() and WriteReader().
    // Write rejects oversized content before network I/O; WriteReader enforces
    // the limit while streaming. Default: 256 MB.
    MaxUploadSize int64

    // Logger for structured logging. Defaults to stderr at INFO level.
    // Provide a custom logr.Logger for full control, or set Quiet to
    // suppress output.
    Logger logr.Logger

    // Quiet suppresses the default stderr logger. Has no effect when a
    // custom Logger is provided (non-zero-value).
    Quiet bool

    // K8sHelper provides pre-constructed Kubernetes clients. If nil, a new
    // K8sHelper is created from RestConfig. Use this to share clients
    // across multiple Sandbox instances.
    K8sHelper *K8sHelper

    // RestConfig overrides the Kubernetes REST config. If nil, the client first
    // tries in-cluster config (for pods), then falls back to the default
    // kubeconfig (~/.kube/config or KUBECONFIG env). Ignored when K8sHelper is set.
    RestConfig *rest.Config

    // HTTPTransport overrides the HTTP transport for sandbox operations.
    // If nil, a default transport with sensible timeouts is created.
    // Use this for custom TLS, proxies, or other transport-level settings.
    HTTPTransport http.RoundTripper

    // TraceServiceName is the OpenTelemetry service name used for the tracer's
    // instrumentation scope and the resource's service.name attribute.
    // Default: "sandbox-client".
    TraceServiceName string

    // TracerProvider sets the OpenTelemetry TracerProvider for span creation.
    // If nil, falls back to otel.GetTracerProvider (noop by default).
    TracerProvider trace.TracerProvider

    // DisablePodIPRouting suppresses the X-Sandbox-Pod-IP header even when a
    // pod IP is available. Use in environments with strict network policies,
    // service meshes, or secure overlays where direct pod-to-pod IP routing is
    // restricted but service-based DNS routing works correctly.
    //
    // ConnectivityRouterPortForward sends X-Sandbox-Pod-IP by default. Current
    // routers dial it only when it is a loopback address and otherwise route
    // by the Sandbox name. Older routers dial the stored pod IP directly and
    // skip their cache and DNS lookup. If the sandbox pod was rescheduled,
    // that stale IP may now belong to another pod. Set DisablePodIPRouting:
    // true when an older router runs with --cache-enabled or the Sandbox has a
    // headless Service (spec.service: true), so the router resolves the live
    // pod by cache or DNS instead. Also set it with --authz-mode=scoped-token,
    // which rejects requests that carry the header.
    // Note: this only affects router-based transports that send X-Sandbox-* headers.
    // Default: false (header is sent when router headers are enabled and a pod IP is present).
    DisablePodIPRouting bool
}
```

<a name="ProcessEvent"></a>
### type [ProcessEvent](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

ProcessEvent contains one raw output chunk or the command's exit code. Output chunks need not be complete lines or valid UTF\-8. Events from stdout and stderr do not have a guaranteed global ordering.

```go
type ProcessEvent struct {
    Type ProcessEventType
    // Data is populated only for stdout/stderr and remains valid after Recv.
    Data []byte
    // ExitCode is populated only for exit events. A nonzero code is not an error.
    ExitCode int
}
```

<a name="ProcessEventType"></a>
### type [ProcessEventType](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

ProcessEventType identifies an output or exit event from a streaming command.

```go
type ProcessEventType string
```

<a name="ProcessEventStdout"></a>

```go
const (
    ProcessEventStdout ProcessEventType = "stdout"
    ProcessEventStderr ProcessEventType = "stderr"
    ProcessEventExit   ProcessEventType = "exit"
)
```

<a name="ProcessHandle"></a>
### type [ProcessHandle](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/process.go>)

ProcessHandle owns one Start stream, not the Sandbox or shared connection. Consume its events through io.EOF or call Close when abandoning the stream.

```go
type ProcessHandle struct {
    // contains filtered or unexported fields
}
```

<a name="ProcessHandle.Close"></a>
#### func \(\*ProcessHandle\) [Close](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/process.go>)

```go
func (h *ProcessHandle) Close() error
```

Close cancels only this session and is idempotent. A nil error acknowledges local cleanup, not synchronous remote process termination. For graceful shutdown, send a signal before cancelling the stream instead.

<a name="ProcessHandle.CloseStdin"></a>
#### func \(\*ProcessHandle\) [CloseStdin](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/process.go>)

```go
func (h *ProcessHandle) CloseStdin(ctx context.Context) error
```

CloseStdin sends EOF on the process's standard input. The daemon rejects it with FailedPrecondition for a PTY process.

<a name="ProcessHandle.ProcessID"></a>
#### func \(\*ProcessHandle\) [ProcessID](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/process.go>)

```go
func (h *ProcessHandle) ProcessID() int32
```

ProcessID returns the daemon\-local virtual ID, not an OS PID. It cannot identify a process across daemon restarts.

<a name="ProcessHandle.Recv"></a>
#### func \(\*ProcessHandle\) [Recv](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/process.go>)

```go
func (h *ProcessHandle) Recv() (*ProcessEvent, error)
```

Recv returns the next stdout, stderr or exit event. An exit event must be followed by io.EOF to confirm that the RPC also completed successfully. Nonzero exit codes are results; RPC and protocol failures remain errors. Only one Recv may be active; a second returns ErrConcurrentRecv without ending the stream. SendSignal and Close may run concurrently with Recv.

<a name="ProcessHandle.ResizeTTY"></a>
#### func \(\*ProcessHandle\) [ResizeTTY](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/process.go>)

```go
func (h *ProcessHandle) ResizeTTY(ctx context.Context, cols, rows uint32) error
```

ResizeTTY sets the process's terminal size in columns and rows. Both dimensions must be in \[1, 65535\]. The daemon returns FailedPrecondition for a process without a PTY. The context controls only this RPC.

<a name="ProcessHandle.SendSignal"></a>
#### func \(\*ProcessHandle\) [SendSignal](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/process.go>)

```go
func (h *ProcessHandle) SendSignal(ctx context.Context, signal ProcessSignal) error
```

SendSignal sends SIGINT, SIGTERM or SIGKILL to this process group using its original connection. Success means the signal was sent, not that the process exited. Its context controls only this RPC; failure does not cancel Start. Keep receiving events to observe the exit and the final RPC status.

<a name="ProcessHandle.WriteStdin"></a>
#### func \(\*ProcessHandle\) [WriteStdin](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/process.go>)

```go
func (h *ProcessHandle) WriteStdin(ctx context.Context, data []byte) error
```

WriteStdin sends data to the process's standard input in chunks of at most 1 MiB. Calls on one handle are serialized; a call waiting its turn returns when its context is done. It is not retried: if it fails partway, an unknown prefix of data has already been delivered. The context controls only these RPCs and does not cancel Start.

<a name="ProcessSignal"></a>
### type [ProcessSignal](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/types.go>)

ProcessSignal is a supported POSIX signal for a sandboxd process group.

```go
type ProcessSignal string
```

<a name="SignalSIGINT"></a>

```go
const (
    SignalSIGINT  ProcessSignal = "SIGINT"
    SignalSIGTERM ProcessSignal = "SIGTERM"
    SignalSIGKILL ProcessSignal = "SIGKILL"
)
```

<a name="Runtime"></a>
### type [Runtime](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/options.go>)

Runtime identifies the in\-sandbox runtime API the SDK speaks.

```go
type Runtime string
```

<a name="RuntimeLegacyPython"></a>

```go
const (
    // RuntimeLegacyPython is the python-runtime HTTP API (POST /upload,
    // GET /download|list|exists/{path}, POST /execute on port 8888),
    // reached through the sandbox-router unless Connectivity selects a
    // direct pod dial. Default.
    RuntimeLegacyPython Runtime = "legacy-python"
    // RuntimeSandboxd is the sandboxd hybrid API defined by KEP-539.2:
    // REST filesystem (/v1/files/...) on port 8080 plus gRPC
    // ProcessService on port 9090. The SDK reaches the sandbox pod directly
    // or over a port-forward (default), see Connectivity.
    RuntimeSandboxd Runtime = "sandboxd"
)
```

<a name="Sandbox"></a>
### type [Sandbox](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

Sandbox manages the lifecycle of a single agent\-sandbox instance. Operations are split across Commands and Files.

```go
type Sandbox struct {
    // contains filtered or unexported fields
}
```

<a name="New"></a>
#### func [New](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func New(_ context.Context, opts Options) (*Sandbox, error)
```

New creates a new Sandbox with the given options. Call Open\(\) to create a sandbox and establish connectivity.

<a name="Sandbox.Annotations"></a>
#### func \(\*Sandbox\) [Annotations](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Annotations() map[string]string
```



<a name="Sandbox.ClaimName"></a>
#### func \(\*Sandbox\) [ClaimName](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) ClaimName() string
```



<a name="Sandbox.Close"></a>
#### func \(\*Sandbox\) [Close](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Close(ctx context.Context) error
```

Close deletes the SandboxClaim and cleans up resources.

<a name="Sandbox.Commands"></a>
#### func \(\*Sandbox\) [Commands](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Commands() *Commands
```

Commands returns the command execution sub\-object.

<a name="Sandbox.Copy"></a>
#### func \(\*Sandbox\) [Copy](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Copy(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption) error
```

Copy copies a file or directory \(sandboxd runtime only\). See Files.Copy.

<a name="Sandbox.Delete"></a>
#### func \(\*Sandbox\) [Delete](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Delete(ctx context.Context, path string, recursive bool, opts ...CallOption) error
```

Delete removes a file or directory \(sandboxd runtime only; the legacy python\-runtime returns ErrUnsupportedByRuntime\). Not part of the Handle interface to avoid breaking existing implementers.

<a name="Sandbox.Disconnect"></a>
#### func \(\*Sandbox\) [Disconnect](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Disconnect(ctx context.Context) error
```

Disconnect closes the transport connection without deleting the SandboxClaim. The sandbox stays alive on the server. Call Open\(\) to reconnect. Disconnect is safe to call concurrently with Open; an in\-progress Open is cancelled before the transport is torn down.

<a name="Sandbox.Exists"></a>
#### func \(\*Sandbox\) [Exists](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Exists(ctx context.Context, path string, opts ...CallOption) (bool, error)
```



<a name="Sandbox.ExpandVolume"></a>
#### func \(\*Sandbox\) [ExpandVolume](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/volume_expansion.go>)

```go
func (s *Sandbox) ExpandVolume(ctx context.Context, templateName string, target resource.Quantity) (VolumeExpansionResult, error)
```

ExpandVolume requests a storage increase for the existing PVC created from the named volume claim template on the Sandbox resolved by Open, and returns the PVC state after submission. The original SandboxClaim must still control the Sandbox. Calling again with a target at or below the PVC's current request reads its progress without updating it. A replacement Pod that mounts the same PVC keeps the expanded capacity. If the PVC itself is deleted and recreated, the controller uses the storage request in Sandbox.spec.volumeClaimTemplates for the new claim.

The caller needs permission to get the Sandbox and get and patch the PVC. Kubernetes and the storage driver apply the expansion asynchronously.

<a name="Sandbox.Extract"></a>
#### func \(\*Sandbox\) [Extract](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Extract(ctx context.Context, path string, archive io.Reader, opts ...CallOption) error
```

Extract unpacks a tar archive into a directory \(sandboxd runtime only\). See Files.Extract.

<a name="Sandbox.Files"></a>
#### func \(\*Sandbox\) [Files](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Files() *Files
```

Files returns the file operations sub\-object.

<a name="Sandbox.Health"></a>
#### func \(\*Sandbox\) [Health](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Health(ctx context.Context, opts ...CallOption) (*Health, error)
```

Health returns sandboxd's report from GET /v1/health. It returns an HTTPError while sandboxd is shutting down, and ErrUnsupportedByRuntime on the legacy python\-runtime. It does not retry unless WithMaxAttempts is set. Not part of the Handle interface to avoid breaking existing implementers.

<a name="Sandbox.IsReady"></a>
#### func \(\*Sandbox\) [IsReady](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) IsReady() bool
```

IsReady returns true if the sandbox is ready for communication.

<a name="Sandbox.IsSuspended"></a>
#### func \(\*Sandbox\) [IsSuspended](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/operatingmode.go>)

```go
func (s *Sandbox) IsSuspended(ctx context.Context) (bool, error)
```

IsSuspended reports whether the Sandbox CR asks the controller to keep the sandbox suspended \(spec.operatingMode is Suspended\). It reflects the desired state, not whether the pod has finished terminating; Suspend waits for that.

<a name="Sandbox.List"></a>
#### func \(\*Sandbox\) [List](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) List(ctx context.Context, path string, opts ...CallOption) ([]FileEntry, error)
```



<a name="Sandbox.Metadata"></a>
#### func \(\*Sandbox\) [Metadata](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Metadata(ctx context.Context, opts ...CallOption) (*Metadata, error)
```

Metadata returns the workload\-scoped configuration sandboxd serves from GET /v1/metadata \(sandboxd runtime only; the legacy python\-runtime returns ErrUnsupportedByRuntime\). It does not retry unless WithMaxAttempts is set. Not part of the Handle interface to avoid breaking existing implementers.

<a name="Sandbox.Mkdir"></a>
#### func \(\*Sandbox\) [Mkdir](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Mkdir(ctx context.Context, path string, parents bool, opts ...CallOption) error
```

Mkdir creates a directory, and its missing parents when parents is true \(sandboxd runtime only\). See Files.Mkdir.

<a name="Sandbox.Move"></a>
#### func \(\*Sandbox\) [Move](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Move(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption) error
```

Move renames a file or directory \(sandboxd runtime only\). See Files.Move.

<a name="Sandbox.Open"></a>
#### func \(\*Sandbox\) [Open](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Open(ctx context.Context) (retErr error)
```

Open creates a SandboxClaim and waits for the sandbox to become ready, then discovers the API URL based on the configured connection mode. On failure after claim creation, a claim with a generated name is automatically deleted; if deletion also fails, call Close\(\) to retry. A claim named by ClaimName is caller\-owned and is left in place. Re\-opening a handle whose sandbox is suspended returns ErrNotReady and keeps the handle, so Resume can bring the sandbox back.

<a name="Sandbox.PodIP"></a>
#### func \(\*Sandbox\) [PodIP](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) PodIP() string
```



<a name="Sandbox.PodName"></a>
#### func \(\*Sandbox\) [PodName](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) PodName() string
```



<a name="Sandbox.Read"></a>
#### func \(\*Sandbox\) [Read](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Read(ctx context.Context, path string, opts ...CallOption) ([]byte, error)
```



<a name="Sandbox.ReadTo"></a>
#### func \(\*Sandbox\) [ReadTo](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) ReadTo(ctx context.Context, path string, destination io.Writer, opts ...CallOption) (int64, error)
```

ReadTo streams a file into a caller\-owned io.Writer without buffering the complete response. The destination is never closed.

<a name="Sandbox.Resume"></a>
#### func \(\*Sandbox\) [Resume](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/operatingmode.go>)

```go
func (s *Sandbox) Resume(ctx context.Context, opts ...CallOption) error
```

Resume makes a suspended sandbox runnable again: it sets the Sandbox's spec.operatingMode back to Running, waits for the sandbox to become Ready, and re\-establishes connectivity so the caller can keep using the same handle.

Resume is idempotent. On a sandbox that is already running it does not patch: Resume waits for the sandbox to report Ready at its current generation and leaves a connected transport alone, unless the pod behind the sandbox changed — another client may have suspended and resumed it — in which case Resume rebuilds the transport. A handle that lost its transport always reconnects. Pass WithTimeout to override Options.SandboxReadyTimeout as the wait budget.

<a name="Sandbox.Run"></a>
#### func \(\*Sandbox\) [Run](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Run(ctx context.Context, command string, opts ...CallOption) (*ExecutionResult, error)
```



<a name="Sandbox.SandboxName"></a>
#### func \(\*Sandbox\) [SandboxName](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) SandboxName() string
```



<a name="Sandbox.ServiceFQDN"></a>
#### func \(\*Sandbox\) [ServiceFQDN](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) ServiceFQDN() string
```

ServiceFQDN returns the in\-cluster DNS name of the Sandbox's headless Service, or "" when it has none \(spec.service unset or false\). Not part of the Info interface, which is frozen for backward compatibility.

<a name="Sandbox.Stat"></a>
#### func \(\*Sandbox\) [Stat](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Stat(ctx context.Context, path string, opts ...CallOption) (*FileEntry, error)
```

Stat returns the type, size, mode, and modification time of a file or directory \(sandboxd runtime only\). See Files.Stat.

<a name="Sandbox.Suspend"></a>
#### func \(\*Sandbox\) [Suspend](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/operatingmode.go>)

```go
func (s *Sandbox) Suspend(ctx context.Context, opts ...CallOption) error
```

Suspend puts the sandbox into the suspended state: it sets the Sandbox's spec.operatingMode to Suspended \(unless already set\), closes the transport, and waits for the Suspended condition, which the controller sets once the backing pod has terminated. The claim and sandbox identity are preserved, so Resume brings the same sandbox back.

Suspend is idempotent and also completes a suspension requested outside the SDK: it waits for the pod to terminate and closes a live transport instead of returning early. Pass WithTimeout to override Options.SandboxReadyTimeout as the wait budget.

<a name="Sandbox.WatchDir"></a>
#### func \(\*Sandbox\) [WatchDir](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) WatchDir(ctx context.Context, path string, recursive bool, opts ...CallOption) (<-chan FileEvent, error)
```

WatchDir streams filesystem events for a sandbox\-relative directory path. When recursive is true, subdirectories are watched too. The returned channel is closed when ctx is cancelled or the watch ends. Requires the sandboxd runtime. Convenience alias for Watchers\(\).WatchDir.

<a name="Sandbox.Watchers"></a>
#### func \(\*Sandbox\) [Watchers](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Watchers() *Watchers
```

Watchers returns the filesystem event streaming sub\-object. Requires the sandboxd runtime; WatchDir calls return an error on the legacy runtime.

<a name="Sandbox.Write"></a>
#### func \(\*Sandbox\) [Write](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) Write(ctx context.Context, path string, content []byte, opts ...CallOption) error
```



<a name="Sandbox.WriteReader"></a>
#### func \(\*Sandbox\) [WriteReader](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/sandbox.go>)

```go
func (s *Sandbox) WriteReader(ctx context.Context, path string, content io.Reader, opts ...CallOption) error
```

WriteReader streams content from an io.Reader without buffering the entire payload. Streaming uploads use a single request attempt because a generic reader cannot be replayed safely. Passing WithMaxAttempts with a value greater than 1 returns an error; it is not silently reduced to one attempt.

<a name="VolumeExpansionResult"></a>
### type [VolumeExpansionResult](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/volume_expansion.go>)

VolumeExpansionResult reports the requested storage and the capacity and resize status Kubernetes returned for the PVC.

```go
type VolumeExpansionResult struct {
    // RequestedCapacity is the effective storage request on the PVC.
    RequestedCapacity resource.Quantity
    // ObservedCapacity is nil until the PVC reports a storage capacity.
    ObservedCapacity *resource.Quantity
    // ResizeStatus is the allocated resource status for storage, when reported.
    ResizeStatus corev1.ClaimResourceStatus
    // Conditions contains the PVC conditions, including resize progress and errors.
    Conditions []corev1.PersistentVolumeClaimCondition
}
```

<a name="VolumeExpansionResult.IsComplete"></a>
#### func \(VolumeExpansionResult\) [IsComplete](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/volume_expansion.go>)

```go
func (r VolumeExpansionResult) IsComplete() bool
```

IsComplete reports whether the PVC has reached its effective requested capacity and reports no active resize or resize error.

<a name="Watchers"></a>
### type [Watchers](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/watcher.go>)

Watchers provides filesystem event streaming on a sandbox.

```go
type Watchers struct {
    // contains filtered or unexported fields
}
```

<a name="Watchers.WatchDir"></a>
#### func \(\*Watchers\) [WatchDir](<https://github.com/kubernetes-sigs/agent-sandbox/blob/main/clients/go/sandbox/watcher.go>)

```go
func (w *Watchers) WatchDir(ctx context.Context, path string, recursive bool, opts ...CallOption) (_ <-chan FileEvent, retErr error)
```

WatchDir streams filesystem events for the given sandbox\-relative directory path. When recursive is true, subdirectories are watched too: directories created during the watch are added automatically and removed ones dropped. Events are delivered on the returned channel until the context is cancelled, the watched directory is removed, or an error occurs. The channel is closed when no more events will arrive.

A nil return does not mean the watch was established: server\-side rejections such as NOT\_FOUND \(path does not exist\) and PERMISSION\_DENIED \(path escapes the sandbox root\) arrive on the first Recv and are delivered as a terminal FileEvent with Type == FileEventError before the channel is closed. Callers must therefore consume the channel and inspect events even when WatchDir returns without error.

The caller MUST consume events from the channel \(or cancel ctx\) to avoid leaking the background goroutine. When ctx is cancelled, the background goroutine exits and the channel is closed; events already buffered in the channel remain consumable, but events still in flight on the stream may be dropped.

An explicit WithTimeout covers the entire stream lifetime; there is no default timeout. WatchDir never retries and rejects WithMaxAttempts \> 1, like Commands.Start.

With the legacy runtime \(non\-sandboxd\), WatchDir returns an error because the legacy python\-runtime does not implement FileWatcherService.

Generated by [gomarkdoc](<https://github.com/princjef/gomarkdoc>)
