---
name: k8s-api-conventions
description: Guides the agent to follow Kubernetes API conventions for OSS standards.
---

# Kubernetes API Conventions Skill

## Purpose
This skill ensures that all Custom Resource Definitions (CRDs) generated or modified in this project follow the established conventions defined by the Kubernetes community.

## Instructions
1.  **CRDs as First-Class APIs**: Adhere to the guidelines in the official Kubernetes API conventions. CRDs must follow the same conventions regarding field naming, types, and structure (Spec/Status separation) as core Kubernetes resources.
    *   **Where the types live**: `Sandbox` is defined in `api/v1beta1/`. `SandboxClaim`, `SandboxTemplate`, and `SandboxWarmPool` are defined in `extensions/api/v1beta1/`. The CRD manifests under `k8s/crds/` and `helm/crds/` are generated from those types, so review and edit the Go types, not the YAML.
2.  **Primary Guidelines**: Rely on the condensed "Gotchas" below for 90% of standard CRD and API reviews. These represent the most common compliance failures derived from Kubernetes API conventions and community best practices, which automated linters often miss:
    *   **Label Values**: Do NOT use full resource names as label values. Kubernetes enforces a strict 63-character limit on label values, whereas resource names can be up to 253 characters. Using full resource names in labels can lead to asynchronous runtime failures (e.g., a parent resource is successfully created, but the controller continuously fails to create child resources due to label length limits). When resource names must be reflected in labels, implement safe truncation or hashing in the controller logic to ensure values remain under 63 characters.
    *   **Preview Features**: Do NOT use annotations for alpha/preview features. Use new API fields instead, to avoid migration difficulties later.
    *   **Status Properties**: Use `conditions` instead of `phase` for tracking state.
    *   **Condition Lifecycle**: Once a controller sets a condition, keep it and change its `status` (`True`, `False`, `Unknown`) instead of removing it. Removing a condition erases `lastTransitionTime`, the record of when it last changed, and breaks automation that waits for a status, such as `kubectl wait --for=condition=Suspended=False`. Set new conditions the first time the controller reconciles the object, using `Unknown` if the state isn't known yet. Clients should check `status` and treat a missing condition as `Unknown`, not as a separate state. Making an existing condition persistent changes behavior for clients that check presence, so it needs a release note (see `Suspended` in #1150).
    *   **Mutating Spec**: The `spec` of the primary Custom Resource (CR) being reconciled is user-owned and should not be modified and saved back to the API server by the reconciler. This avoids mutating user intent. Controllers may, however, create and update the `spec` of **secondary or target** objects (for example, the HPA controller updating a Deployment's `spec.replicas`).
    *   **Zero vs. Unset**: Use a pointer with `omitempty` when the zero value (e.g., `0`, `false`, `""`) is a valid user choice, so the controller can tell it apart from an unset field. When the zero value is not valid, a CRD field does not need a pointer, whether it is optional or required. Add the validation marker that rejects the zero value (for example `Minimum=1` or `MinLength=1`). OpenAPI validation then rejects an explicit zero before any controller sees the object, so a zero in the Go struct means unset. Keep `omitempty` on such an optional scalar, list, or map field. Without it, a Go client serializes the unset field as an explicit zero, and validation rejects the object. `omitempty` does not omit a struct, so use `omitzero` on struct fields.
    *   **Scalability**: Avoid storing unbounded lists of items in the API (etcd has size limits). Consider aggregating or summarizing lists in `status`.
    *   **Metrics Cardinality & Normalization**: Never introduce high or unbounded cardinality Prometheus labels (e.g., pod names, UIDs, timestamps, raw errors). When deriving label values from dynamic input or errors, apply metrics normalization (an allowlist switch or categorizer) to map strings into a small, fixed enum.
    *   **Think twice about booleans**: Avoid booleans for fields that might evolve to have more states in the future. Use enums or string fields instead.
    *   **Declarative Field Names**: Ensure field names describe the desired state, not an action (e.g., use `suspended` instead of `suspend`).
    *   **Lists over Maps**: Do not use maps of subobjects (e.g., `ports: {www: {port: 80}}`). Use a list of subobjects containing a `name` field (e.g., `ports: [{name: www, port: 80}]`). The only exceptions are pure string maps (labels, annotations).
    *   **Integer & Float Types**: Always use explicit `int32` or `int64` (preferring `int32`), never ambiguously sized `int` or unsigned integers (`uint`). Avoid floating-point types entirely in `spec`.
    *   **Duration & Timestamp Naming**: Express durations with a `Seconds` suffix (e.g., `periodSeconds`, `timeoutSeconds`). For timestamps, use `somethingTime` (e.g., `lastTransitionTime`), avoiding the word `stamp`.
    *   **Allocated Values in Status**: If a controller automatically allocates a resource (like a ClusterIP, port number, or storage ID) on behalf of the user, store the resulting allocated value in `status`, not `spec`.
    *   **Breaking Changes**: Whenever reviewing or proposing changes that alter existing default runtime behaviors, flag them as breaking changes that require deprecation cycles and migration paths.
    *   **Controller CLI Flags vs. Declarative CRs**: Do NOT use global controller command-line flags to configure tenant workload semantics or operational behaviors; all workload behavior must be configured declaratively via Custom Resources. When global CLI flags exist for platform-level baseline governance, ensure declarative Custom Resource configuration always takes precedence.
    *   **API Schema Minimization**: Do NOT expand CRD schemas with new fields unless strictly necessary. Avoid toggle proliferation (introducing multiple overlapping configuration mechanisms for a single behavior) and establish clear, declarative precedence hierarchies.
    *   **Controller Logging Discipline**: In high-frequency Reconcile loops, reserve `logger.Info` / `V(0)` for major state changes and lifecycle milestones (e.g., resource created, claim adopted). Require `logger.V(4).Info` for routine steady-state checks, cache lookups, or status fall-throughs.
    *   **Call-Site & Downstream Impact Auditing**: When modifying helper predicates, validation functions, or error return criteria, audit all call sites across reconcilers to prevent downstream side effects (e.g., premature queue evictions or cache drops).
3.  **Deep-Dive Reference**: If you encounter complex architectural ambiguity, custom subresources, or edge cases not covered by the Gotchas above, consult the full upstream specification at `references/api-conventions.md`.

## Reporting violations

When you review an API change, name the rule that each finding rests on:

*   **Cite the rule by name.** Use the bold name of a Gotcha above, such as "Zero vs. Unset". Do not quote the rule text.
*   **Cite the reference only when you read it.** If you consulted `references/api-conventions.md` for the finding, cite the heading of the section, such as "Optional vs. Required". Do not open the file only to cite it. If you know a convention but did not read it there, cite "upstream API conventions" without a heading.
*   **Label your own judgment.** If no written rule covers the finding, write `OPINION` instead of a rule name.

The rule name lets the author look up the convention. The `OPINION` label tells the author that the finding is your judgment, not a convention, so they can weigh it accordingly.

The format of the finding depends on who asked for the review:

*   **Another skill or the requester sets the format.** Follow that layout. Each finding still names the rule or carries the `OPINION` label, and still suggests a fix. For example, when a pull request review asks for inline comments of one or two sentences, name the rule inside the comment. The line that the comment is attached to already gives the location.
*   **Nothing else sets the format.** Report each finding with these three parts:
    *   **Location**: the file path and line range, relative to the repository root, for example `api/v1beta1/sandbox_types.go:120-128`.
    *   **Rule**: the rule name, or `OPINION`.
    *   **Fix**: the change you suggest.

## References
- [Kubernetes API Conventions](references/api-conventions.md)
