# KEP-2535: Out-of-Workload Credential Proxy and Claim-Time Bindings

<!--
TOC is auto-generated via `make toc-update`.
-->

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
  - [High-Level Design](#high-level-design)
    - [Request and Lifecycle Flow](#request-and-lifecycle-flow)
    - [Security Invariants](#security-invariants)
    - [API Changes](#api-changes)
    - [Implementation Guidance](#implementation-guidance)
- [Scalability](#scalability)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

Introduce an opt-in, out-of-workload egress credential proxy and claim-time credential binding mechanism for `agent-sandbox`. Workloads inside untrusted `Sandbox` Pods perform authenticated HTTP/HTTPS and Git-over-HTTPS calls to canonical upstream hosts (such as `github.com` or `api.github.com`) without holding plaintext secrets in environment variables or mounted volumes. Because credential bindings are pushed dynamically over a control-plane-to-proxy channel when a `SandboxClaim` adopts a `Sandbox`, pre-warmed `SandboxWarmPool` Pods remain secret-free while idle and avoid the cold-start penalty imposed by `SandboxClaim.spec.env`.

## Motivation

AI coding and automation agents running inside `Sandbox` Pods routinely execute `git clone`, `git push`, `curl`, and SDK calls against authenticated external services. Existing mechanisms in `agent-sandbox` leave three architectural gaps:

1. **Plaintext exposure inside untrusted Pods**: Under the [Agent Sandbox Threat Model](../../security/threat_model.md), `Sandbox` Pods run untrusted, LLM-generated code. Mounting a Kubernetes `Secret` or passing tokens through `SandboxClaim.spec.env` exposes raw credentials inside the workload container, where arbitrary processes can read `/proc/self/environ` or filesystem mounts and exfiltrate them.
2. **`SandboxWarmPool` cold-start penalty**: Pod environment variables cannot be mutated after Pod creation. As documented on `SandboxTemplateSpec.envVarsInjectionPolicy`, any `SandboxClaim` that sets `spec.env` bypasses `SandboxWarmPool` adoption and forces a cold start.
3. **Canonical upstream FQDNs**: While the execution-scoped token pattern ([#1580](https://github.com/kubernetes-sigs/agent-sandbox/issues/1580)) works well for model gateways where `BASE_URL` can be pointed at an intermediate service, CLI tools such as `git`, `curl`, and language package managers connect directly to canonical upstream FQDNs.

### Goals

- Keep raw credential material outside the untrusted workload container across environment variables, filesystems, error messages, metrics, and logs.
- Preserve sub-second `SandboxWarmPool` adoption when a `SandboxClaim` attaches per-claim credentials.
- Inject HTTP headers (`Bearer`, custom API headers, and HTTP `Basic` authentication for Git smart HTTPS) only for matching scheme, host, port, HTTP method, and path prefix rules.
- Splice non-bound allowed HTTPS connections at the TCP/SNI layer without unnecessary TLS termination.
- Guarantee fail-closed binding activation before `SandboxClaim` reports `Ready=True`, and revoke bindings immediately upon claim expiry, deletion, or suspension.

### Non-Goals

- Replacing Kubernetes `Secret`s or external secret managers as a general secret storage backend.
- Providing an in-sandbox API that returns raw secret values to workload processes.
- Mutating arbitrary non-HTTP binary wire protocols (such as SSH agent forwarding or raw database protocols) in Phase 1.
- Bypassing or widening `SandboxTemplate.spec.networkPolicy` egress restrictions.

## Proposal

### User Stories

- As a platform engineer running multi-tenant coding agents on a `SandboxWarmPool`, I want each `SandboxClaim` to grant Git push/pull access to a specific repository using a namespace-local Kubernetes `Secret`, without exposing the token inside the agent container or triggering a cold Pod start.
- As a security engineer, I want outbound `30x` cross-origin redirects and non-matching paths on the same host to never receive injected `Authorization` headers, and I want credential access revoked immediately before workload teardown when a claim expires.

### High-Level Design

#### Request and Lifecycle Flow

```text
1. WarmPool Provisioning
   SandboxWarmPool creates Sandbox Pod from SandboxTemplate (credentialInjectionPolicy: Allowed)
     → Pod starts with isolated egress proxy + ephemeral CA bundle mounted into workload trust store
     → Proxy store is at revision 0 (zero credentials while idle in pool)

2. Claim-Time Binding
   User creates SandboxClaim referencing WarmPool and credentialBindings (Kubernetes Secret refs)
     → SandboxClaim controller adopts warm Sandbox and resolves Secrets in claim namespace
     → Controller pushes binding snapshot (revision N) to proxy and awaits revision acknowledgement
     → Only after revision N is active does SandboxClaim transition to Ready=True

3. Outbound Workload Traffic
   Workload runs `git clone https://github.com/org/repo.git` or `curl https://api.example.com/v1/...`
     → Outbound HTTPS CONNECT reaches the egress proxy
     → If destination host has no active binding: proxy splices raw TCP stream (zero TLS MITM)
     → If destination host has an active binding: proxy terminates TLS with ephemeral CA, matches
       (scheme, host, port, method, pathPrefix), injects Authorization/custom header, and forwards upstream

4. Revocation on Expiry / Suspension / Deletion
   SandboxClaim reaches shutdownTime, is deleted, or Sandbox enters operatingMode=Suspended
     → Controller revokes active proxy bindings before workload termination
```

#### Security Invariants

1. **Dual-mode selective TLS interception**: Supports both unprivileged `HTTPS_PROXY` `CONNECT` tunneling (compatible with `PodSecurityStandard: restricted`, gVisor, and Kata without `CAP_NET_ADMIN`) and transparent TCP/443 `ClientHello` SNI peeking (`HandleTransparentTLS`). Only hosts with at least one active binding undergo TLS termination using an ephemeral per-sandbox ECDSA CA. Traffic to unbound hosts is spliced directly via TCP so upstream certificate checks remain untouched.
2. **Deterministic compile-time disambiguation & path-traversal defense**: Bindings match `(scheme, exact FQDN or single-label wildcard, port, optional HTTP methods, canonical path prefix)` and default to HTTPS-only unless plaintext HTTP is explicitly opted into. Overlapping rules are rejected at `ApplyRevision` time (`ErrAmbiguousBinding`), restricted framing/routing headers (`Host`, `Content-Length`, `Transfer-Encoding`, `Proxy-*`, hop-by-hop headers) cannot be targeted, and requests carrying encoded path separators (`%2f`, `%5c`, `%00`) or dot-segment traversal (`..`) out of `pathPrefix` never receive credentials.
3. **Cross-origin redirect & response echo redaction**: The proxy forwards `30x` responses verbatim to the client without following redirects upstream, so cross-origin redirects are re-evaluated fresh without the original host's credential. Known raw and rendered credential strings echoed in upstream response headers are scrubbed to `[REDACTED]` before reaching the sandbox.
4. **Default-deny SSRF & connection desync protection**: The proxy dialer resolves target FQDNs once per dial and rejects loopback, link-local (including cloud metadata `169.254.169.254`), CGNAT, multicast, unspecified, and RFC1918/ULA private addresses. Inner HTTP/1.1 requests with missing or mismatched `Host` authorities are rejected (`400`/`421`), and connections with unconsumed request bodies on early upstream responses are closed immediately to prevent keep-alive stream desynchronization.
5. **Fail-closed revision transitions**: Invalid or ambiguous binding configurations fail validation without mutating the currently active snapshot, synchronized via an authenticated constant-time token control endpoint (`PUT / DELETE /v1/bindings`).

#### API Changes

Following project conventions in `extensions/api/v1beta1`, extension capabilities are staged on `SandboxTemplate` and `SandboxClaim` first, using explicit enum types rather than booleans:

```go
// CredentialInjectionPolicy controls whether a SandboxClaim may attach credential bindings.
// +kubebuilder:validation:Enum=Disallowed;Allowed
type CredentialInjectionPolicy string

const (
	CredentialInjectionPolicyDisallowed CredentialInjectionPolicy = "Disallowed"
	CredentialInjectionPolicyAllowed    CredentialInjectionPolicy = "Allowed"
)

// CredentialAuthScheme defines how the resolved secret is formatted into an HTTP header.
// +kubebuilder:validation:Enum=Bearer;Basic;Header
type CredentialAuthScheme string

// CredentialBinding maps outbound HTTP/HTTPS match rules to a Kubernetes Secret key.
type CredentialBinding struct {
	// name uniquely identifies this binding within the claim for status and audit logs.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name"`

	// host is an exact FQDN (e.g. "api.github.com") or subdomain wildcard (e.g. "*.example.com").
	// +required
	Host string `json:"host"`

	// port restricts matching to a specific TCP port; defaults to 443 for HTTPS.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port *int32 `json:"port,omitempty"`

	// pathPrefix restricts injection to requests under a URL path boundary (e.g. "/my-org/my-repo.git").
	// +optional
	PathPrefix string `json:"pathPrefix,omitempty"`

	// authScheme selects Bearer, Basic (e.g. Git smart HTTPS), or custom Header injection.
	// +required
	AuthScheme CredentialAuthScheme `json:"authScheme"`

	// headerName is required when authScheme is Header (defaults to "Authorization" otherwise).
	// +optional
	HeaderName string `json:"headerName,omitempty"`

	// username supplies the Basic auth username (defaults to "x-access-token" for Git PATs).
	// +optional
	Username string `json:"username,omitempty"`

	// secretKeyRef references the Secret in the SandboxClaim's namespace holding the credential value.
	// +required
	SecretKeyRef corev1.SecretKeySelector `json:"secretKeyRef"`
}
```

> **Open Design Alignment (#2535)**: Before finalizing generated CRD manifests, we are aligning with maintainers on whether `credentialBindings` should live inline on `SandboxClaimSpec` or in a dedicated `SandboxCredentialBinding` CRD (which could also target standalone `Sandbox` resources), and whether the reference data plane should default to a per-Pod sidecar or an optional shared namespace gateway.

#### Implementation Guidance

- **Core data-plane package (`internal/credentialproxy`)**: Implemented using only the Go standard library (`crypto/tls`, `crypto/x509`, `crypto/ecdsa`, `net/http`) to avoid adding external runtime dependencies to the distroless controller/proxy images:
  - `CA`: Ephemeral ECDSA P-256 root CA and bounded leaf-certificate cache keyed by normalized SNI hostname.
  - `Store`: Lock-free read path via `atomic.Pointer[Snapshot]` with validated, fail-closed `ApplyRevision` and `RevokeAll` transitions.
  - `Proxy`: HTTP forward / HTTPS `CONNECT` handler with selective SNI passthrough, header injection, redirect pass-through, and SSRF IP filtering.
- **Reconciler integration (`extensions/controllers/sandboxclaim_controller.go`)**:
  - Gate `credentialBindings` against `template.Spec.CredentialInjectionPolicy` (mirroring `EnvVarsInjectionPolicy`).
  - Maintain a persistent `CredentialsSynced` status condition on `SandboxClaim` (`True` / `False` / `Unknown`) and block `Ready=True` until the proxy acknowledges the expected binding revision.
  - Revoke bindings in the claim finalizer / expiry path before deleting or suspending the backing `Sandbox`.

## Scalability

- **Lock-free data-plane lookups**: Active binding snapshots use `atomic.Pointer`, so concurrent outbound requests read host/path rules with zero lock contention.
- **Bounded memory**: The ephemeral leaf certificate cache caps entries (`maxCachedCerts`) to prevent unbounded memory growth if a workload connects to many distinct subdomains.
- **Zero idle MITM cost**: Traffic to unbound hosts uses raw TCP `io.Copy` splicing after the `CONNECT` header, avoiding TLS handshake and HTTP parsing overhead for general internet traffic.
- **Bounded CRD footprint**: `credentialBindings` is capped (e.g. `MaxItems=32`) and secret payloads remain in Kubernetes `Secret` objects rather than being copied into `Sandbox` or `SandboxClaim` status.

## Alternatives

| Option | Why it falls short |
| --- | --- |
| `SandboxClaim.spec.env` or `Secret` volume mounts | Exposes plaintext secrets inside the untrusted Pod and forces a cold start, defeating `SandboxWarmPool`. |
| Custom base-URL gateway per upstream service (#1580 pattern) | Works for LLM SDKs with configurable `BASE_URL`, but does not transparently cover `git`, `curl`, or arbitrary HTTPS endpoints. |
| Intercepting all HTTPS traffic unconditionally | Breaks upstream certificate expectations on unrelated domains and wastes CPU/memory on public downloads. |
| External service mesh requirement (Istio / Cilium L7) | Heavy cluster-wide dependency; not portable across minimal Kubernetes clusters or `kind` out of the box. |
