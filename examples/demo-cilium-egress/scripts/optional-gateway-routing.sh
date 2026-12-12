#!/usr/bin/env bash
# Copyright 2026 The Kubernetes Authors.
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

# OPTIONAL ingress add-on: stand up the agent-sandbox "gateway routing" path
# (GKE Gateway API -> sandbox-router -> sandbox pod) and switch the two demo
# sandboxes to an HTTP exec-server image so they can be driven over HTTP.
#
# After this, you can drive `git clone` THROUGH the gateway and watch the same
# per-identity Cilium egress policy allow team-a and deny team-b.
#
# The router is the Go sandbox-router image from the installed agent-sandbox
# release. Cloud Build builds the exec-server image as a native amd64 image, so
# you need no local docker or buildx.
# The script requires gcloud and kubectl, and the Cloud Build API must be
# enabled. The script enables the GKE Gateway API controller on the cluster if
# it isn't already.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/../env.sh"

REPO_ROOT="$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --show-toplevel)"
DEMO="$REPO_ROOT/examples/demo-cilium-egress"
ROUTER_NAMESPACE="agent-sandbox-system"
AR_LOC="${AR_LOC:-us-central1}"
AR_REPO="${AR_REPO:-agent-sandbox-demo}"
AR="${AR_LOC}-docker.pkg.dev/${PROJECT}/${AR_REPO}"
SANDBOX_IMAGE="${SANDBOX_IMAGE:-$AR/exec-sandbox:latest}"

# registry.k8s.io publishes the router image under release tags only, so use the
# tag of the installed controller unless ROUTER_IMAGE names another image.
if [ -z "${ROUTER_IMAGE:-}" ]; then
  if ! controller_image="$(kubectl -n "$ROUTER_NAMESPACE" get deploy agent-sandbox-controller \
      -o jsonpath='{.spec.template.spec.containers[0].image}')"; then
    echo "ERROR: cannot read the agent-sandbox-controller Deployment in $ROUTER_NAMESPACE." >&2
    echo "       Set ROUTER_IMAGE to a sandbox-router-go image and rerun." >&2
    exit 1
  fi
  # Drop a digest suffix, then take the tag after the last path segment.
  controller_ref="${controller_image%%@*}"
  controller_tag="${controller_ref##*/}"
  controller_tag="${controller_tag#*:}"
  if [[ "$controller_ref" == */agent-sandbox-controller:* && "$controller_tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]]; then
    ROUTER_IMAGE="registry.k8s.io/agent-sandbox/sandbox-router-go:${controller_tag}"
  else
    echo "ERROR: cannot derive a vX.Y.Z release tag from controller image '$controller_image'." >&2
    echo "       Set ROUTER_IMAGE to a sandbox-router-go image and rerun." >&2
    exit 1
  fi
fi
# The image reference goes into a sed replacement below.
if [[ ! "$ROUTER_IMAGE" =~ ^[A-Za-z0-9._/:@-]+$ ]]; then
  echo "ERROR: ROUTER_IMAGE '$ROUTER_IMAGE' is not a valid image reference." >&2
  exit 1
fi
# An earlier version of this add-on used ROUTER_IMAGE for the Python router
# image that it built. That image does not accept the Go router's flags.
warn_router_image() {
  if [[ "$ROUTER_IMAGE" != *sandbox-router-go* ]]; then
    echo "WARNING: ROUTER_IMAGE '$ROUTER_IMAGE' does not name a sandbox-router-go image." >&2
    echo "         If it is the Python router image, the router does not start with this add-on's flags." >&2
  fi
}
warn_router_image

# Render the router manifests before the script changes the cluster. The base
# manifests must carry the placeholder image on exactly one line, so a change to
# that line stops the script here.
placeholder="image: registry.k8s.io/agent-sandbox/sandbox-router-go:latest"
router_manifests="$(mktemp)"
trap 'rm -f "$router_manifests"' EXIT
kubectl kustomize "$DEMO/manifests/router" > "$router_manifests"
if [ "$(grep -c "^ *${placeholder}\$" "$router_manifests")" != 1 ]; then
  echo "ERROR: expected exactly one '$placeholder' line in the rendered router manifests." >&2
  exit 1
fi
sed -i.bak "s|^\( *\)${placeholder}\$|\1image: ${ROUTER_IMAGE}|" "$router_manifests"
rm -f "$router_manifests.bak"

# The router's namespace and its cluster-scoped RBAC are shared with any other
# sandbox-router install. manifests/router/kustomization.yaml labels everything
# this demo installs. Refuse to overwrite an object that lacks the label, before
# the script changes anything. A kind that the cluster does not serve yet, such
# as Gateway before step 0, has no objects to check.
# kubectl reports a kind that the API server does not serve as an unknown
# resource type. Any other failure stops the script, so the guard never skips
# an object it could not read.
get_err="$(mktemp)"
trap 'rm -f "$router_manifests" "$get_err"' EXIT
while read -r api kind name ns; do
  group="${api%/*}"; [ "$group" = "$api" ] && group=""
  if ! owner="$(kubectl get "${kind}${group:+.$group}" "$name" ${ns:+-n "$ns"} --ignore-not-found \
      -o jsonpath='{.metadata.name}{"|"}{.metadata.labels.app\.kubernetes\.io/part-of}' 2>"$get_err")"; then
    case "$(cat "$get_err")" in
      *"doesn't have a resource type"*|*"no matches for kind"*) continue ;;
    esac
    echo "ERROR: could not check $kind/$name: $(cat "$get_err")" >&2
    exit 1
  fi
  if [ -n "$owner" ] && [ "${owner#*|}" != "demo-cilium-egress" ]; then
    echo "ERROR: $kind/$name already exists and this demo did not install it." >&2
    echo "       This add-on would overwrite it and teardown would delete it." >&2
    echo "       Run the add-on on a cluster without another sandbox-router." >&2
    exit 1
  fi
done < <(awk '
  function emit()          { if (kind != "" && name != "") print api, kind, name, ns
                             api = kind = name = ns = "" }
  /^---/                   { emit() }
  /^apiVersion: /          { api = $2 }
  /^kind: /                { kind = $2 }
  /^[^ ]/                  { meta = /^metadata:/ }
  meta && /^  name: /      { name = $2 }
  meta && /^  namespace: / { ns = $2 }
  END                      { emit() }' "$router_manifests")

# 0. Ensure the GKE Gateway API controller is enabled on the cluster.
if ! kubectl get gatewayclass gke-l7-global-external-managed >/dev/null 2>&1; then
  echo "Enabling GKE Gateway API on the cluster (one-time, a few minutes)..."
  gcloud container clusters update "$CLUSTER" --zone "$ZONE" --project "$PROJECT" --gateway-api=standard
fi

# 1. Artifact Registry repo + build the exec-server image with Cloud Build.
if ! gcloud artifacts repositories describe "$AR_REPO" --location "$AR_LOC" --project "$PROJECT" >/dev/null 2>&1; then
  gcloud artifacts repositories create "$AR_REPO" --repository-format=docker --location "$AR_LOC" --project "$PROJECT"
fi
echo "Building the exec-server image with Cloud Build..."
gcloud builds submit --project "$PROJECT" --tag "$SANDBOX_IMAGE" "$DEMO/exec-sandbox"

# 2. Switch the sandboxes to the HTTP exec image (same identities/policies).
#    Delete first: agent-sandbox does not recreate the pod on an in-place image
#    change (see kubernetes-sigs/agent-sandbox#581), so we replace the Sandboxes.
kubectl delete sandbox sandbox-team-a sandbox-team-b -n "$NAMESPACE" --ignore-not-found
# Wait for deletion to finish so the re-apply doesn't race a terminating object.
kubectl wait --for=delete sandbox/sandbox-team-a sandbox/sandbox-team-b -n "$NAMESPACE" --timeout=180s 2>/dev/null || true
tmp="$(mktemp)"
sed "s#__SANDBOX_IMAGE__#${SANDBOX_IMAGE}#g" "$DEMO/manifests/ingress/30-sandboxes-http.yaml" > "$tmp"
kubectl apply -f "$tmp"; rm -f "$tmp"
kubectl wait --for=condition=Ready sandbox/sandbox-team-a sandbox/sandbox-team-b -n "$NAMESPACE" --timeout=180s

# 3. Deploy the router + GKE Gateway. The router runs --authz-mode=tokenreview
#    and rejects requests that lack a ServiceAccount token minted for the
#    sandbox-router audience.
kubectl apply -f "$router_manifests"
if ! kubectl -n "$ROUTER_NAMESPACE" rollout status deploy/sandbox-router --timeout=180s; then
  # Show why the router did not start, such as an image or flag mismatch.
  kubectl -n "$ROUTER_NAMESPACE" get pods -l app.kubernetes.io/name=sandbox-router >&2 || true
  kubectl -n "$ROUTER_NAMESPACE" logs -l app.kubernetes.io/name=sandbox-router --prefix --tail=20 >&2 || true
  warn_router_image
  exit 1
fi
echo "Router auth enabled; the router requires a Bearer token for every sandbox request."

# 4. Wait for the Gateway to get an external address (can take several minutes).
echo "Waiting for the Gateway external address..."
ip=""
for _ in $(seq 1 40); do
  ip="$(kubectl -n "$ROUTER_NAMESPACE" get gateway external-http-gateway -o jsonpath='{.status.addresses[0].value}' 2>/dev/null || true)"
  [ -n "$ip" ] && break
  sleep 20
done
echo "Gateway address: ${ip:-<pending>}"
[ -n "$ip" ] || { echo "ERROR: Gateway did not receive an external address within the timeout." >&2; exit 1; }

# 5. Remove the Python router, its token Secret, and its public Gateway, which
#    the previous version of this add-on left in the demo namespace.
#    The new router and Gateway are up by now, so a failed deploy keeps the old
#    path.
kubectl -n "$NAMESPACE" delete --ignore-not-found \
  gateways.gateway.networking.k8s.io/external-http-gateway \
  httproutes.gateway.networking.k8s.io/sandbox-router-route \
  healthcheckpolicies.networking.gke.io/router-health-check-policy \
  deploy/sandbox-router-deployment svc/sandbox-router-svc secret/sandbox-router-auth
echo
echo "Ingress is up. Verify end-to-end with:  ./scripts/test-ingress.sh"
