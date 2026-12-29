# E2E testing

This guide provides instructions for running e2e tests.

## Prerequisites

See the [development guide](../../docs/development.md) for prerequisite tools
and for instructions on how to build/deploy agent-sandbox.

## Running the e2e tests

The e2e tests assume that the cluster is created and that the kubeconfig for the
cluster lives in `bin/KUBECONFIG`. This can be used to connect the e2e tests to
an arbitrary cluster, but for the sake of this guide we will use a
[kind cluster](https://github.com/kubernetes-sigs/kind).

First create a kind cluster and install `agent-sandbox`:

```shell
make deploy-kind
```

Next, run the e2e tests on the newly created kind cluster:

```shell
go test ./test/e2e/... --parallel=1
```

Note: the `--parallel=1` argument makes sure only a single test runs at a time.

## Namespace-scoped controller mode

`TestNamespacedModeScope` is gated because the regular suite expects a
cluster-scoped controller and creates arbitrary namespaces. Run it against a
controller configured to watch `agent-sandbox-watched`, with both
`agent-sandbox-watched` and `agent-sandbox-unwatched` created in advance:

```shell
NAMESPACED_MODE=true go test ./test/e2e \
  -run '^TestNamespacedModeScope$' \
  -count=1 \
  -v
```

The test proves that a Sandbox in `agent-sandbox-watched` is reconciled while a
Sandbox in `agent-sandbox-unwatched` receives no Pod, Service, or status update.
Set `NAMESPACED_MODE_WATCHED_NAMESPACES` to the same comma-separated value used
by `--namespace` to exercise multi-namespace mode.

### Testing the Helm chart's namespaced RBAC

`make deploy-kind` applies the manifests in `k8s/`, which bind the controller to
a ClusterRole. To test the namespace-scoped Roles that the Helm chart renders,
install the chart instead. The following steps watch the controller namespace,
where the chart creates the Role, and `agent-sandbox-watched`, where you apply
the Role from the install NOTES:

```shell
export KUBECONFIG="$PWD/bin/KUBECONFIG" IMAGE_TAG=namespaced-e2e
./dev/tools/create-kind-cluster --recreate agent-sandbox --kubeconfig "$KUBECONFIG"
./dev/tools/push-images --image-prefix=kind.local/ \
  --kind-cluster-name=agent-sandbox --controller-only
kubectl create namespace agent-sandbox-watched
kubectl create namespace agent-sandbox-unwatched
helm install agent-sandbox ./helm \
  --set image.repository=kind.local/agent-sandbox-controller \
  --set image.tag="$IMAGE_TAG" \
  --set 'controller.watchNamespace=agent-sandbox-system\,agent-sandbox-watched'
# Apply the cross-namespace RBAC that the install NOTES print.
helm get notes agent-sandbox | sed -n "/<<'EOF'/,/^  EOF/{//!p;}" | kubectl apply -f -
kubectl -n agent-sandbox-system rollout status deployment/agent-sandbox-controller

NAMESPACED_MODE=true \
  NAMESPACED_MODE_WATCHED_NAMESPACES=agent-sandbox-system,agent-sandbox-watched \
  go test ./test/e2e -run '^TestNamespacedModeScope$' -count=1 -v
```

If you skip the `helm get notes` step, the test fails. Without RBAC in
`agent-sandbox-watched`, the controller's caches never sync, so it reconciles
no namespace, including `agent-sandbox-system`.
