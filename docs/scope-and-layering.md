# Scope and Layering

Agent Sandbox is a Kubernetes [SIG Apps](https://github.com/kubernetes/community/tree/master/sig-apps) subproject (`sigs.k8s.io/agent-sandbox`). It provides declarative Kubernetes custom resources and controllers for managing isolated, stateful, singleton workloads backed by Pods.

This document explains where Agent Sandbox sits in a Kubernetes stack, what it leaves to other layers, and how it relates to other projects that users frequently ask about, such as Agent Substrate and OpenShell.

## Layers of the stack

Agent Sandbox focuses on Kubernetes-native sandbox orchestration. It builds directly on core Kubernetes primitives, relies on container runtimes underneath for isolation, and leaves higher-level agent policy and application logic to layers above it.

```mermaid
flowchart TB
    Above["Policy, credential brokering, and agent layers (for example, OpenShell on Kubernetes, agent frameworks)"]
    AgentSandbox["Agent Sandbox (Sandbox CRD, optional extensions, router, daemon, SDKs)"]
    K8s["Kubernetes (Pods, Services, PVCs, RBAC, namespaces, NetworkPolicy, scheduling)"]
    Runtime["Isolation runtimes (for example, gVisor, Kata Containers via RuntimeClass)"]

    Above -->|"creates Sandbox or SandboxClaim"| AgentSandbox
    AgentSandbox -->|"reconciles"| K8s
    K8s -->|"runs Pods on"| Runtime
```

| Layer | Primary responsibility | Provided by |
| --- | --- | --- |
| Policy, governance, and agent layers | Fine-grained egress policy, credential brokering, policy verification, agent loops, and frameworks | Higher-level tools such as OpenShell on Kubernetes, agent frameworks, or custom controllers |
| Sandbox orchestration | Declarative singleton stateful workload API, lifecycle, and optional pooling, routing, guest daemon, and SDKs | Agent Sandbox |
| Cluster primitives | Scheduling, Pods, Services, PVCs, namespaces, RBAC, `NetworkPolicy`, resource quotas, and admission control | Kubernetes |
| Isolation runtime | Kernel or VM boundary isolating untrusted code from the host and other workloads | `RuntimeClass` runtime such as gVisor or Kata Containers |

### What Agent Sandbox owns

* **Core API (`agents.x-k8s.io/v1beta1`):** The `Sandbox` resource represents a single stateful Pod with a stable identity, optional persistent storage, and lifecycle management. Lifecycle management covers creation, pausing and resuming with persistent storage, and scheduled deletion.
* **Optional extensions (`extensions.agents.x-k8s.io/v1beta1`):** `SandboxTemplate` defines reusable blueprints, `SandboxWarmPool` keeps pre-warmed sandboxes ready, and `SandboxClaim` allocates a sandbox from a template or warm pool.
* **Optional data-plane and client components:** The repository also ships `sandbox-router` for HTTP and gRPC routing with pluggable authorization, `sandboxd` for in-sandbox process execution and filesystem APIs, and Go, Python, and TypeScript SDKs.

Every `Sandbox` remains a standard Kubernetes resource managed through the Kubernetes API server. Cluster operators continue to use standard tooling such as `kubectl`, RBAC, namespaces, `NetworkPolicy`, `RuntimeClass`, quotas, and admission control. For security boundaries and template defaults such as managed `NetworkPolicy` and service account token settings, see the [Threat Model](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/docs/security/threat_model.md).

### What Agent Sandbox delegates

* **Low-level isolation (below):** Agent Sandbox does not implement kernel, hypervisor, or hardware isolation itself. It delegates that boundary to the runtime configured through a Pod's `RuntimeClass`, such as [gVisor](https://gvisor.dev/) or [Kata Containers](https://katacontainers.io/).
* **Agent policy, credentials, and orchestration (above):** Per-process or application-layer egress inspection, credential brokering outside the sandbox, policy verification, model routing, and agent harnesses sit outside Agent Sandbox's core scope. You can compose Agent Sandbox with higher-level projects or cluster add-ons for those needs. See [examples](https://github.com/kubernetes-sigs/agent-sandbox/tree/main/examples) for integration patterns.

## Related projects

Users often ask whether Agent Sandbox uses Agent Substrate or OpenShell, and how these projects fit together. Agent Sandbox does not depend on either project. Entries below are listed in alphabetical order.

> **Note:** This section covers each project strictly in relation to Agent Sandbox. It is not a full feature comparison or a cross-project reference architecture. Each project evolves independently, and some capabilities overlap across the ecosystem. Consult each project's own documentation for current features and for how other projects compare or integrate with each other.

| Project | Relationship to Agent Sandbox |
| --- | --- |
| [Agent Substrate](https://github.com/agent-substrate/substrate) | Independent peer project that also runs on Kubernetes. Use cases overlap, and neither project depends on the other. |
| [OpenShell](https://github.com/ai-openshell/openshell) | Runs above Agent Sandbox on Kubernetes. Its Kubernetes compute driver creates `Sandbox` (`agents.x-k8s.io`) resources. Agent Sandbox does not depend on OpenShell. |

### Agent Substrate

[Agent Substrate](https://github.com/agent-substrate/substrate) is an independent peer project that also runs isolated, stateful workloads on Kubernetes. Its use cases overlap with Agent Sandbox, and neither project depends on the other. Teams typically choose one or the other for a given workload's sandbox layer rather than stacking them together.

The main difference is the control-plane model. Agent Sandbox models each sandbox as a Kubernetes custom resource (`Sandbox`) backed by its own Pod, keeping per-sandbox lifecycle directly on the Kubernetes API server. Agent Substrate runs on Kubernetes for underlying worker capacity, while managing individual workloads (called actors) through its own control plane and multiplexing them across worker Pods with checkpoint and restore.

See Agent Substrate's [architecture documentation](https://github.com/agent-substrate/substrate/blob/main/docs/concepts/architecture.md) for architecture details and current capabilities.

### OpenShell

[OpenShell](https://github.com/ai-openshell/openshell) is a policy-enforced agent runtime that sits above Agent Sandbox on Kubernetes. Agent Sandbox does not depend on OpenShell.

On Kubernetes, OpenShell's Kubernetes compute driver uses the core Agent Sandbox `Sandbox` API (`agents.x-k8s.io`) to create `Sandbox` resources, and the Agent Sandbox controller manages the underlying workload Pods. Deploying OpenShell on Kubernetes requires installing the core Agent Sandbox controller and `Sandbox` CRD (`sandbox.yaml`) first. OpenShell also supports other compute backends outside Kubernetes.

See OpenShell's [Kubernetes setup guide](https://docs.nvidia.com/openshell/latest/kubernetes/setup) for installation steps and current capabilities.

---

To add a project or correct an entry, open a pull request. Maintainers of a listed project are welcome to edit their own entry.
