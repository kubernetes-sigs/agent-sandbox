# CI Runner Sandbox

Run each CI job in its own Agent Sandbox. Instead of executing untrusted
pull-request code on a shared, long-lived runner, the CI system claims a
pre-warmed sandbox per job, runs the build and test commands inside it,
echoes the output back to the CI log as each command finishes, and destroys
the sandbox when the job ends. Every job gets its own pod with a clean
environment and a hard resource ceiling, and a crashed CI job cannot leak a
sandbox because the claim carries a shutdown time the controller enforces.
Sandboxes can reach each other over the network unless the cluster restricts
it — see the ingress-isolation note under Production notes.

Output is per-command, not live-streamed: the legacy runtime this image uses
has no streaming exec. Use the sandboxd runtime — see
[sandboxd-sandbox](../sandboxd-sandbox) — if you need output while a long
build is still running.

This example is CI-agnostic. The driver script works from any system that can
run Python and reach the cluster's API server; a reference GitHub Actions
workflow is included.

## Files

* `Dockerfile`: CI tooling image — the Agent Sandbox Python runtime base plus
  `git`, `make`, `jq`, and `curl`. Extend it with your project's toolchain.
* `sandboxtemplate.yaml`: `ci-runner-template` — non-root, no service account
  token, an emptyDir `/workspace`, probes on the runtime port (8888), and a
  runtime exec timeout (`SANDBOX_EXEC_TIMEOUT_SECONDS`) matched to the
  driver's `--timeout`.
* `sandboxwarmpool.yaml`: `ci-runner-pool` — keeps 2 ready sandboxes so jobs
  claim in seconds instead of waiting for a cold pod start.
* `run_ci_job.py`: the driver. Claims a sandbox, runs commands in order,
  echoes their output, exits with the first failing command's exit code, and
  always terminates the sandbox.
* `github-actions-workflow.yaml`: reference workflow. Inert here — copy it to
  your repository's `.github/workflows/` to activate it.
* `requirements.txt`: driver dependency (`k8s-agent-sandbox`).
* `test_run_ci_job.py`: driver unit tests (mocked SDK, no cluster needed).

## Prerequisites

* A Kubernetes cluster with agent-sandbox **and the extension controllers**
  installed (`EXTENSIONS=true make deploy-kind` creates a local one).
* Python >= 3.11 with `pip install -r requirements.txt`.
* A kubeconfig whose credentials may create `SandboxClaim` objects in the CI
  namespace. Grant the least privilege you can — see
  [sandbox-ksa](../sandbox-ksa) for scoping sandbox-side credentials and your
  cluster's RBAC tooling for the CI side.

## Quickstart (kind)

1. Create a local cluster with the extension controllers and load the CI
   image into it:

   ```bash
   EXTENSIONS=true make deploy-kind
   docker build -t ci-runner-sandbox:v1 examples/ci-runner-sandbox
   kind load docker-image ci-runner-sandbox:v1 --name agent-sandbox
   ```

2. Apply the template and warm pool, then wait for it to be ready:

   ```bash
   kubectl --kubeconfig bin/KUBECONFIG apply -f examples/ci-runner-sandbox/sandboxtemplate.yaml \
                                             -f examples/ci-runner-sandbox/sandboxwarmpool.yaml
   kubectl --kubeconfig bin/KUBECONFIG wait --for=jsonpath='{.status.readyReplicas}'=2 \
     sandboxwarmpool/ci-runner-pool --timeout=120s
   ```

3. Deploy the sandbox-router. The driver uses the Python SDK's default
   connection mode, which opens a `kubectl port-forward` to the
   `sandbox-router-svc` Service in the `agent-sandbox-system` namespace and
   sends every command through the router. The manifests in
   [`sandbox-router/deploy/`](../../sandbox-router/deploy/) reference a
   `latest` image tag, and `registry.k8s.io` publishes the router image under
   release tags only, so replace that tag with a release when you apply them:

   ```bash
   export ROUTER_IMAGE=registry.k8s.io/agent-sandbox/sandbox-router-go:v1.0.12
   kubectl kustomize sandbox-router/deploy/ \
       | sed "s|registry.k8s.io/agent-sandbox/sandbox-router-go:latest|${ROUTER_IMAGE}|" \
       | kubectl --kubeconfig bin/KUBECONFIG apply -f -

   kubectl --kubeconfig bin/KUBECONFIG rollout status deployment/sandbox-router \
     -n agent-sandbox-system --timeout=120s
   ```

   The manifests leave the router at its default `--authz-mode=allow-all`,
   which accepts requests without credentials. Use this mode only for local
   testing.

4. Run a job. Commands after `--` execute in order inside the sandbox's
   `/workspace`:

   ```bash
   export KUBECONFIG=bin/KUBECONFIG
   python examples/ci-runner-sandbox/run_ci_job.py -- \
     "echo hello from the sandbox" \
     "python --version && git --version" \
     "exit 3"
   ```

   The driver prints each command's output, stops at the failing one, and
   exits with code `3` — the same contract a CI system expects from a build
   step. Verify the sandbox is gone:

   ```bash
   kubectl get sandboxclaims,sandboxes   # no ci-* objects remain
   ```

## Using it from CI

Point the driver at your cluster and pass your real build commands:

```bash
python run_ci_job.py \
  --namespace ci \
  --claim-name "${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}" \
  --timeout 1800 \
  -- \
  "git clone https://github.com/myorg/myrepo /workspace/repo" \
  "cd /workspace/repo && make test"
```

| Flag / env | Meaning |
| --- | --- |
| `--namespace` / `SANDBOX_NAMESPACE` | Namespace of the warm pool (default `default`). |
| `--warmpool` / `SANDBOX_WARMPOOL_NAME` | Pool to claim from (default `ci-runner-pool`). |
| `--timeout` / `CI_COMMAND_TIMEOUT` | Per-command wall-clock limit in seconds (default 1800). A killed command exits with code 124, provided the sandbox-router's timeouts and the runtime's `SANDBOX_EXEC_TIMEOUT_SECONDS` are at least as large — see Production notes. |
| `--ttl` | Backstop claim lifetime in seconds (default 3600). The controller deletes the claim and sandbox after it even if the driver dies. |
| `--claim-name` / `GITHUB_RUN_ID` | Run id embedded in the claim name (`ci-<sanitized-id>`) so a leaked sandbox traces back to its job. |
| `SANDBOX_KUBE_CONTEXT` | Optional kubeconfig context pinning both the claim and the data-plane tunnel to one cluster. |

See `github-actions-workflow.yaml` for a complete job definition, including
kubeconfig handling from a repository secret.

## Cleanup semantics

Three layers make sure no sandbox outlives its job:

1. The driver calls `terminate()` in a `finally` block — the normal path.
2. The claim's `shutdownTime` (set from `--ttl`) — the controller deletes the
   claim and sandbox even if the CI job is canceled or the runner crashes.
3. `shutdownPolicy: Delete` on SDK-created claims — nothing lingers in an
   expired state.

## Production notes

* **Real clusters:** push the image to a registry and change
  `imagePullPolicy` to `IfNotPresent` in the template.
* **Ingress isolation:** the runtime's `/execute` endpoint on port 8888 is
  unauthenticated, and this example ships no ingress NetworkPolicy. Without
  a cluster-level policy, code in one sandbox can reach another sandbox's
  `/execute`. Allow ingress to port 8888 only from the sandbox-router — see
  [composing-sandbox-nw-policies](../composing-sandbox-nw-policies).
* **Router timeouts:** commands reach the sandbox through the sandbox-router,
  which bounds a request with two arguments: `--proxy-timeout` (180s by
  default) is the total time budget, and `--response-header-timeout` (30s by
  default) bounds the wait for response headers. The legacy runtime sends the
  `/execute` response only after the command finishes, so both must be at
  least your `--timeout`; otherwise a long build fails with a 502/504 from
  the router instead of exiting with code 124. Change the arguments on the
  router deployment: the reference deployment passes `--proxy-timeout=180s`
  explicitly, and an explicit argument overrides the `PROXY_TIMEOUT_SECONDS`
  environment variable.
* **Sizing the pool:** set warm pool `replicas` to your peak number of
  concurrent jobs; claims beyond the pool wait for a cold start. Autoscale
  with [hpa-swp-scaling](../hpa-swp-scaling) or
  [keda-scale-to-zero](../keda-scale-to-zero).
* **Egress control:** CI jobs often only need your git host, package
  registries, and artifact storage. Restrict egress with a NetworkPolicy —
  see [composing-sandbox-nw-policies](../composing-sandbox-nw-policies) and
  [demo-cilium-egress](../demo-cilium-egress).
* **Dependency caches:** this example uses an emptyDir workspace, so every
  job downloads dependencies from scratch. For caches that survive across
  jobs, add `volumeClaimTemplates` to the template (see
  [warmpool-quickstart](../warmpool-quickstart)).

## Related examples

* [warmpool-quickstart](../warmpool-quickstart): the template/pool/claim
  lifecycle this example builds on.
* [claude-code-sandbox](../claude-code-sandbox): the same Python SDK driver
  pattern, driving a coding agent instead of CI commands.
* [kueue-agent-sandbox](../kueue-agent-sandbox): admission-control sandbox
  workloads when CI demand exceeds cluster capacity.
