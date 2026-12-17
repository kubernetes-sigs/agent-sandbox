// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sandbox

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"go.opentelemetry.io/otel/trace"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/rest"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

const (
	defaultNamespace               = "default"
	defaultServerPort              = 8888
	defaultSandboxdRESTPort        = 8080
	defaultSandboxdGRPCPort        = 9090
	defaultSandboxReadyTimeout     = 180 * time.Second
	defaultGatewayReadyTimeout     = 180 * time.Second
	defaultPortForwardReadyTimeout = 30 * time.Second
	defaultCleanupTimeout          = 30 * time.Second
	defaultRequestTimeout          = 180 * time.Second
	defaultPerAttemptTimeout       = 60 * time.Second
	defaultMaxDownloadSize         = 256 << 20 // 256 MB
	defaultMaxUploadSize           = 256 << 20 // 256 MB
)

// Runtime identifies the in-sandbox runtime API the SDK speaks.
type Runtime string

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

// Connectivity selects the transport used to reach the in-sandbox runtime.
type Connectivity string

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
	//
	// The Sandbox controller's per-Sandbox NetworkPolicy admits ingress only
	// from the sandbox-router Pods. A client that dials this Service from
	// another Pod needs an additional NetworkPolicy that allows its own
	// namespace or Pods. Without one, use ConnectivityRouterPortForward with
	// RuntimeSandboxd so the router enforces authorization.
	ConnectivityInClusterService Connectivity = "in-cluster-service"

	// ConnectivityInClusterPodIP dials Status.PodIP. It needs no Service, so
	// it works against any Sandbox without template changes.
	//
	// It carries the pod IP's reuse hazard: nothing detects that the sandbox
	// pod was rescheduled, so requests can continue to a stale address that
	// Kubernetes may have since reassigned to an unrelated pod. Use
	// ConnectivityInClusterService where that matters.
	//
	// Like ConnectivityInClusterService, it is subject to the controller's
	// router-only ingress policy on standalone Sandboxes; direct clients need
	// an additional NetworkPolicy.
	ConnectivityInClusterPodIP Connectivity = "in-cluster-pod-ip"
)

// isInCluster reports whether c dials the sandbox pod directly, by either
// addressing mode.
func (c Connectivity) isInCluster() bool {
	return c == ConnectivityInClusterPodIP || c == ConnectivityInClusterService
}

// Options configures a Sandbox instance.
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

// routerNamespace defaults lazily, not in setDefaults, so it follows the
// per-call Namespace that Client swaps in on CreateSandbox and GetSandbox.
func (o *Options) routerNamespace() string {
	if o.RouterNamespace != "" {
		return o.RouterNamespace
	}
	return o.Namespace
}

func (o *Options) setDefaults() {
	if o.Namespace == "" {
		o.Namespace = defaultNamespace
	}
	if o.GatewayNamespace == "" {
		o.GatewayNamespace = defaultNamespace
	}
	if o.GatewayScheme == "" {
		o.GatewayScheme = "http"
	}
	if o.Runtime == "" {
		o.Runtime = RuntimeLegacyPython
	}
	if o.Connectivity == "" {
		o.Connectivity = ConnectivityPortForward
	}
	if o.ServerPort == 0 {
		o.ServerPort = defaultServerPort
	}
	if o.SandboxdRESTPort == 0 {
		o.SandboxdRESTPort = defaultSandboxdRESTPort
	}
	if o.SandboxdGRPCPort == 0 {
		o.SandboxdGRPCPort = defaultSandboxdGRPCPort
	}
	if o.SandboxReadyTimeout == 0 {
		o.SandboxReadyTimeout = defaultSandboxReadyTimeout
	}
	if o.GatewayReadyTimeout == 0 {
		o.GatewayReadyTimeout = defaultGatewayReadyTimeout
	}
	if o.PortForwardReadyTimeout == 0 {
		o.PortForwardReadyTimeout = defaultPortForwardReadyTimeout
	}
	if o.CleanupTimeout == 0 {
		o.CleanupTimeout = defaultCleanupTimeout
	}
	if o.RequestTimeout == 0 {
		o.RequestTimeout = defaultRequestTimeout
	}
	if o.PerAttemptTimeout == 0 {
		o.PerAttemptTimeout = defaultPerAttemptTimeout
	}
	if o.MaxDownloadSize == 0 {
		o.MaxDownloadSize = defaultMaxDownloadSize
	}
	if o.MaxUploadSize == 0 {
		o.MaxUploadSize = defaultMaxUploadSize
	}
	if o.TraceServiceName == "" {
		o.TraceServiceName = "sandbox-client"
	}
	if o.Logger.GetSink() == nil {
		if o.Quiet {
			o.Logger = logr.Discard()
		} else {
			o.Logger = funcr.New(func(prefix, args string) {
				if prefix != "" {
					fmt.Fprintf(os.Stderr, "%s: %s\n", prefix, args)
				} else {
					fmt.Fprintln(os.Stderr, args)
				}
			}, funcr.Options{LogTimestamp: true})
		}
	}
	o.Labels = maps.Clone(o.Labels)
	o.PodLabels = maps.Clone(o.PodLabels)
	o.PodAnnotations = maps.Clone(o.PodAnnotations)
	o.Env = slices.Clone(o.Env)
	o.VolumeClaimTemplates = cloneVolumeClaimTemplates(o.VolumeClaimTemplates)
}

func cloneVolumeClaimTemplates(in []sandboxv1beta1.PersistentVolumeClaimTemplate) []sandboxv1beta1.PersistentVolumeClaimTemplate {
	if len(in) == 0 {
		return nil
	}
	out := make([]sandboxv1beta1.PersistentVolumeClaimTemplate, len(in))
	for i := range in {
		in[i].DeepCopyInto(&out[i])
	}
	return out
}

// isValidDNSSubdomain checks RFC 1123 DNS subdomain rules: max 253 chars,
// dot-separated labels of [a-z0-9-] that start and end with alphanumeric.
// Per-label length is not enforced here because Kubernetes IsDNS1123Subdomain
// does not enforce it for resource names.
func isValidDNSSubdomain(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-':
			if i == 0 || i == len(s)-1 || s[i-1] == '.' {
				return false
			}
		case c == '.':
			if i == 0 || i == len(s)-1 || s[i-1] == '.' || s[i-1] == '-' {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// isValidDNSLabel checks RFC 1123 DNS label rules used for K8s namespaces:
// max 63, [a-z0-9-], no dots.
func isValidDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	for i, c := range s {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			continue
		}
		if c == '-' && i > 0 && i < len(s)-1 {
			continue
		}
		return false
	}
	return true
}

// validateWarmPoolName checks that a warm pool name is present and a valid DNS subdomain.
func validateWarmPoolName(name string) error {
	if name == "" {
		return fmt.Errorf("sandbox: WarmPoolName is required")
	}
	if !isValidDNSSubdomain(name) {
		return fmt.Errorf("sandbox: WarmPoolName %q is not a valid Kubernetes DNS subdomain name", name)
	}
	return nil
}

func (o *Options) validateCommon() error {
	if o.APIURL != "" {
		u, err := url.Parse(o.APIURL)
		if err != nil {
			return fmt.Errorf("sandbox: APIURL %q is not a valid URL: %w", o.APIURL, err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("sandbox: APIURL must have http or https scheme, got %q", o.APIURL)
		}
		if u.Host == "" {
			return fmt.Errorf("sandbox: APIURL %q must include a host", o.APIURL)
		}
	}
	if err := metav1validation.ValidateLabels(o.Labels, field.NewPath("Labels")).ToAggregate(); err != nil {
		return fmt.Errorf("sandbox: invalid Labels: %w", err)
	}
	if err := metav1validation.ValidateLabels(o.PodLabels, field.NewPath("PodLabels")).ToAggregate(); err != nil {
		return fmt.Errorf("sandbox: invalid PodLabels: %w", err)
	}
	if o.ShutdownAfter < 0 {
		return fmt.Errorf("sandbox: ShutdownAfter must not be negative, got %s", o.ShutdownAfter)
	}
	switch o.ShutdownPolicy {
	case "", extv1beta1.ShutdownPolicyDelete, extv1beta1.ShutdownPolicyDeleteForeground, extv1beta1.ShutdownPolicyRetain:
	default:
		return fmt.Errorf("sandbox: ShutdownPolicy must be Delete, DeleteForeground, or Retain, got %q", o.ShutdownPolicy)
	}
	if o.TTLSecondsAfterFinished != nil && *o.TTLSecondsAfterFinished < 0 {
		return fmt.Errorf("sandbox: TTLSecondsAfterFinished must not be negative, got %d", *o.TTLSecondsAfterFinished)
	}
	if o.ClaimName != "" && !isValidDNSSubdomain(o.ClaimName) {
		return fmt.Errorf("sandbox: ClaimName %q is not a valid Kubernetes DNS subdomain name", o.ClaimName)
	}
	if o.AdoptExisting && o.ClaimName == "" {
		return fmt.Errorf("sandbox: AdoptExisting requires ClaimName")
	}
	if !isValidDNSLabel(o.Namespace) {
		return fmt.Errorf("sandbox: Namespace %q is not a valid Kubernetes namespace (DNS label)", o.Namespace)
	}
	if o.RouterNamespace != "" && !isValidDNSLabel(o.RouterNamespace) {
		return fmt.Errorf("sandbox: RouterNamespace %q is not a valid Kubernetes namespace (DNS label)", o.RouterNamespace)
	}
	if !isValidDNSLabel(o.GatewayNamespace) {
		return fmt.Errorf("sandbox: GatewayNamespace %q is not a valid Kubernetes namespace (DNS label)", o.GatewayNamespace)
	}
	if o.GatewayName != "" && !isValidDNSSubdomain(o.GatewayName) {
		return fmt.Errorf("sandbox: GatewayName %q is not a valid Kubernetes DNS subdomain name", o.GatewayName)
	}
	if o.GatewayScheme != "http" && o.GatewayScheme != "https" {
		return fmt.Errorf("sandbox: GatewayScheme must be \"http\" or \"https\", got %q", o.GatewayScheme)
	}
	if o.ServerPort <= 0 || o.ServerPort > 65535 {
		return fmt.Errorf("sandbox: ServerPort must be between 1 and 65535, got %d", o.ServerPort)
	}
	if o.Runtime != RuntimeLegacyPython && o.Runtime != RuntimeSandboxd {
		return fmt.Errorf("sandbox: Runtime must be %q or %q, got %q", RuntimeLegacyPython, RuntimeSandboxd, o.Runtime)
	}
	switch o.Connectivity {
	case ConnectivityPortForward, ConnectivityRouterPortForward, ConnectivityInClusterPodIP, ConnectivityInClusterService:
	default:
		return fmt.Errorf("sandbox: Connectivity must be %q, %q, %q or %q, got %q",
			ConnectivityPortForward, ConnectivityRouterPortForward, ConnectivityInClusterPodIP, ConnectivityInClusterService, o.Connectivity)
	}
	if o.Connectivity.isInCluster() {
		if o.APIURL != "" {
			return fmt.Errorf("sandbox: %s connectivity cannot be combined with APIURL: both select an endpoint, so set only one", o.Connectivity)
		}
		if o.GatewayName != "" {
			return fmt.Errorf("sandbox: %s connectivity cannot be combined with GatewayName: the gateway routes through the sandbox-router, which in-cluster connectivity bypasses", o.Connectivity)
		}
	}
	if o.Connectivity == ConnectivityRouterPortForward {
		if o.Runtime != RuntimeSandboxd {
			return fmt.Errorf("sandbox: %s requires %s: the legacy runtime already port-forwards the sandbox-router when Connectivity is %s",
				ConnectivityRouterPortForward, RuntimeSandboxd, ConnectivityPortForward)
		}
		if o.APIURL != "" {
			return fmt.Errorf("sandbox: %s connectivity cannot be combined with APIURL: both select an endpoint, so set only one", o.Connectivity)
		}
		if o.GatewayName != "" {
			return fmt.Errorf("sandbox: %s connectivity cannot be combined with GatewayName: both reach the sandbox-router, so set only one", o.Connectivity)
		}
	}
	if o.Runtime == RuntimeSandboxd {
		if o.GatewayName != "" {
			return fmt.Errorf("sandbox: RuntimeSandboxd cannot be combined with GatewayName: Gateway mode does not support sandboxd yet; use %s, pod port-forward, or an in-cluster mode", ConnectivityRouterPortForward)
		}
		if o.SandboxdRESTPort <= 0 || o.SandboxdRESTPort > 65535 {
			return fmt.Errorf("sandbox: SandboxdRESTPort must be between 1 and 65535, got %d", o.SandboxdRESTPort)
		}
		if o.SandboxdGRPCPort <= 0 || o.SandboxdGRPCPort > 65535 {
			return fmt.Errorf("sandbox: SandboxdGRPCPort must be between 1 and 65535, got %d", o.SandboxdGRPCPort)
		}
		if o.SandboxdRESTPort == o.SandboxdGRPCPort {
			return fmt.Errorf("sandbox: SandboxdRESTPort and SandboxdGRPCPort must differ (both %d)", o.SandboxdRESTPort)
		}
	}
	if o.SandboxdAuthToken != "" {
		if o.Runtime != RuntimeSandboxd {
			return fmt.Errorf("sandbox: SandboxdAuthToken requires %s", RuntimeSandboxd)
		}
		// The error omits the token so a mistyped secret never reaches a log.
		if !validToken(o.SandboxdAuthToken) {
			return fmt.Errorf("sandbox: SandboxdAuthToken must be printable ASCII with no spaces")
		}
	}
	if o.RouterAuthToken != "" {
		if o.Connectivity != ConnectivityRouterPortForward {
			return fmt.Errorf("sandbox: RouterAuthToken requires %s", ConnectivityRouterPortForward)
		}
		if !validToken(o.RouterAuthToken) {
			return fmt.Errorf("sandbox: RouterAuthToken must be printable ASCII with no spaces")
		}
	}
	if o.SandboxReadyTimeout <= 0 {
		return fmt.Errorf("sandbox: SandboxReadyTimeout must be positive")
	}
	if o.GatewayReadyTimeout <= 0 {
		return fmt.Errorf("sandbox: GatewayReadyTimeout must be positive")
	}
	if o.PortForwardReadyTimeout <= 0 {
		return fmt.Errorf("sandbox: PortForwardReadyTimeout must be positive")
	}
	if o.CleanupTimeout <= 0 {
		return fmt.Errorf("sandbox: CleanupTimeout must be positive")
	}
	if o.RequestTimeout <= 0 {
		return fmt.Errorf("sandbox: RequestTimeout must be positive")
	}
	if o.PerAttemptTimeout <= 0 {
		return fmt.Errorf("sandbox: PerAttemptTimeout must be positive")
	}
	if o.MaxDownloadSize <= 0 {
		return fmt.Errorf("sandbox: MaxDownloadSize must be positive")
	}
	if o.MaxUploadSize <= 0 {
		return fmt.Errorf("sandbox: MaxUploadSize must be positive")
	}
	return nil
}

// validToken reports whether token is printable ASCII with no spaces.
func validToken(token string) bool {
	for i := range len(token) {
		if c := token[i]; c <= ' ' || c > '~' {
			return false
		}
	}
	return true
}
