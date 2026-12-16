#!/bin/bash
# Copyright 2025 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -e

export KIND_CLUSTER_NAME="agent-sandbox"
NO_BUILD=false
INTERACTIVE_FLAG=""
# push-images tags the Go router image with this prefix and tag when it loads
# the image into the kind cluster.
SANDBOX_ROUTER_IMG="kind.local/sandbox-router-go:gemini-cu"
# The router manifests carry this placeholder image.
ROUTER_PLACEHOLDER_IMG="registry.k8s.io/agent-sandbox/sandbox-router-go:latest"

while [[ "$#" -gt 0 ]]; do
    case $1 in
        --nobuild)
            NO_BUILD=true
            shift
            ;;
        --interactive)
            INTERACTIVE_FLAG="true"
            shift
            ;;
        *)
            echo "Unknown parameter passed: $1"
            exit 1
            ;;
    esac
done

if [ "$NO_BUILD" = false ]; then
    # following develop guide to make and deploy agent-sandbox to kind cluster
    SCRIPT_DIR=$(dirname "$0")
    PROJECT_ROOT=$(readlink -f "$SCRIPT_DIR/../../")

    echo "Building and deploying agent-sandbox to kind cluster from: $PROJECT_ROOT"
    (cd "$PROJECT_ROOT" && make build)
    (cd "$PROJECT_ROOT" && make deploy-kind EXTENSIONS=true)
    
    echo "Building sandbox-gemini-runtime image..."
    docker build -t sandbox-gemini-runtime:latest --load "$SCRIPT_DIR" # Build from the script's directory and load it

    echo "Building the sandbox-router image and loading it into kind cluster..."
    (cd "$PROJECT_ROOT" && ./dev/tools/push-images --image-prefix=kind.local/ \
        --kind-cluster-name="${KIND_CLUSTER_NAME}" --images sandbox-router-go --image-tag=gemini-cu)
    echo "Loading sandbox-runtime image into kind cluster..."
    kind load docker-image sandbox-gemini-runtime:latest --name "${KIND_CLUSTER_NAME}"
fi

SCRIPT_DIR=$(dirname "$0")
PROJECT_ROOT=$(readlink -f "$SCRIPT_DIR/../../")
echo "DEBUG: SCRIPT_DIR is $SCRIPT_DIR"
echo "DEBUG: PROJECT_ROOT is $PROJECT_ROOT"

# Create a temporary kubeconfig file for kind
KUBECFG_FILE=$(mktemp)
kind get kubeconfig --name "${KIND_CLUSTER_NAME}" > "$KUBECFG_FILE"
export KUBECONFIG="$KUBECFG_FILE"

# Cleanup function
cleanup() {
    echo "Cleaning up..."
    kubectl kustomize "$PROJECT_ROOT/sandbox-router/deploy" | kubectl delete --ignore-not-found -f -
    kubectl delete --ignore-not-found sandboxclaim -l agents.x-k8s.io/created-by=python-client
    kubectl delete --ignore-not-found secret gemini-api-key
    kubectl delete --ignore-not-found -f "$SCRIPT_DIR/sandbox-gemini-computer-use.yaml"
    rm -f "$KUBECFG_FILE" # Delete the temporary kubeconfig file
}
trap cleanup EXIT

echo "Applying CRD and deployment..."
ROUTER_MANIFESTS=$(kubectl kustomize "$PROJECT_ROOT/sandbox-router/deploy")
# Without the placeholder, sed changes nothing and the test would run the
# released router image instead of the one built above.
if ! grep -qF "$ROUTER_PLACEHOLDER_IMG" <<<"$ROUTER_MANIFESTS"; then
    echo "ERROR: $ROUTER_PLACEHOLDER_IMG not found in the router manifests." >&2
    exit 1
fi
sed "s|${ROUTER_PLACEHOLDER_IMG}|${SANDBOX_ROUTER_IMG}|" <<<"$ROUTER_MANIFESTS" | kubectl apply -f -
kubectl -n agent-sandbox-system rollout status deployment/sandbox-router --timeout=180s
kubectl apply -f "$SCRIPT_DIR/sandbox-gemini-computer-use.yaml"

# Ensure the local client is up-to-date for running tests
(cd "$PROJECT_ROOT/clients/python/agentic-sandbox-client" && pip install -e . --break-system-packages)

echo "Running the programmatic test..."
(cd "$PROJECT_ROOT" && python3 -m unittest "clients.python.agentic-sandbox-client.test_computer_use_extension")

echo "Test finished."
