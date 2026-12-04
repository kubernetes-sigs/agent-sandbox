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

set -euo pipefail
umask 077

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
run=$PREVIEW_LAB_DIR
cluster=$PREVIEW_KIND_CLUSTER
namespace=preview-2471
system=agent-sandbox-system
image_prefix=local/$cluster
openssl_bin=$(command -v openssl)
port=18443
if [[ -n ${PREVIEW_LAB_PORT:-} ]]; then port=$PREVIEW_LAB_PORT; fi
mkdir -p "$run"
cd "$repo"

k() { kubectl --kubeconfig "$run/kubeconfig" --context "kind-$cluster" "$@"; }
kw() { k -n "$namespace" "$@"; }
controller_image=$image_prefix-controller:dev
router_image=$image_prefix-router:dev
app_image=$image_prefix-app:dev

if [[ ! -f "$run/kubeconfig" ]]; then
  kind create cluster --name "$cluster" --image "${PREVIEW_KIND_IMAGE:-kindest/node:v1.36.1}" \
    --kubeconfig "$run/kubeconfig" --wait 120s
fi
[[ $(kubectl --kubeconfig "$run/kubeconfig" config current-context) == "kind-$cluster" ]]
k get nodes -o name
k wait --for=condition=Ready node --all --timeout=120s
arch=$(go env GOARCH)
case $(docker info --format '{{.Architecture}}') in
  aarch64|arm64) arch=arm64 ;;
  x86_64|amd64) arch=amd64 ;;
esac
if [[ ! -x "$run/controller" ]]; then
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -o "$run/controller" ./cmd/agent-sandbox-controller
fi
if [[ ! -x "$run/router" ]]; then
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -o "$run/router" ./sandbox-router/cmd
fi
if [[ ! -x "$run/app" ]]; then
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -o "$run/app" ./examples/sandbox-preview/cmd/app
fi
go build -o "$run/token" ./examples/sandbox-preview/cmd/token
for image in controller router app; do
  mkdir -p "$run/image-$image"
  cp "$run/$image" "$run/image-$image/service"
  cat > "$run/image-$image/Dockerfile" <<'DOCKER'
FROM scratch
COPY service /service
USER 65532:65532
ENTRYPOINT ["/service"]
DOCKER
  docker build --quiet -t "$image_prefix-$image:dev" "$run/image-$image"
done
kind load docker-image --name "$cluster" "$controller_image" "$router_image" "$app_image"

make_ca() {
  "$openssl_bin" req -new -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=$1" \
    -keyout "$run/$1.key" -out "$run/$1.crt" 2>"$run/cert.log"
}
make_cert() {
  local prefix=$1 host=$2 issuer=$3
  "$openssl_bin" req -new -newkey rsa:2048 -nodes -subj "/CN=$host" \
    -keyout "$run/$prefix.key" -out "$run/$prefix.csr" 2>"$run/cert.log"
  printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n' "$host" > "$run/$prefix.ext"
  "$openssl_bin" x509 -req -in "$run/$prefix.csr" -CA "$run/$issuer.crt" -CAkey "$run/$issuer.key" \
    -CAcreateserial -days 1 -extfile "$run/$prefix.ext" -out "$run/$prefix.crt" 2>"$run/cert.log"
}
make_ca edge-ca
make_ca pod-ca
make_cert edge '*.preview.test' edge-ca
"$run/token" init "$run"

k apply -f k8s/crds/agents.x-k8s.io_sandboxes.yaml
k wait --for=condition=Established crd/sandboxes.agents.x-k8s.io --timeout=90s
k apply -f k8s/rbac.generated.yaml
sed "s|ko://sigs.k8s.io/agent-sandbox/cmd/agent-sandbox-controller|$controller_image|" k8s/controller.yaml | k apply -f -
k -n "$system" rollout status deployment/agent-sandbox-controller --timeout=120s
k apply -f examples/policy/vap/preview-ownership.yaml
k create namespace "$namespace"
k label namespace "$namespace" agents.x-k8s.io/preview-isolation=enforced
k apply -f sandbox-router/deploy/serviceaccount.yaml -f sandbox-router/deploy/rbac.yaml
k create clusterrole preview-2471-sandbox-reader --verb=get,list,watch --resource=sandboxes.agents.x-k8s.io
k -n "$namespace" create rolebinding preview-2471-sandbox-reader \
  --clusterrole=preview-2471-sandbox-reader --serviceaccount="$system:sandbox-router"
k create clusterrole preview-2471-namespace-reader --verb=get --resource=namespaces --resource-name="$namespace"
k create clusterrolebinding preview-2471-namespace-reader \
  --clusterrole=preview-2471-namespace-reader --serviceaccount="$system:sandbox-router"
k -n "$system" create secret generic preview-router-tls --from-file=tls.crt="$run/edge.crt" \
  --from-file=tls.key="$run/edge.key" --from-file=pod-ca.pem="$run/pod-ca.crt" \
  --from-file=verification.json="$run/verification.json"

k -n "$system" apply -f - <<YAML
apiVersion: apps/v1
kind: Deployment
metadata:
  name: preview-router
spec:
  selector:
    matchLabels:
      app: preview-router
  template:
    metadata:
      labels:
        app: preview-router
    spec:
      serviceAccountName: sandbox-router
      automountServiceAccountToken: true
      containers:
      - name: router
        image: $router_image
        imagePullPolicy: Never
        args:
        - --http-bind-address=
        - --https-bind-address=:8443
        - --tls-cert-file=/tls/tls.crt
        - --tls-key-file=/tls/tls.key
        - --preview-domain=preview.test
        - --preview-port=8443
        - --preview-upstream-ca-file=/tls/pod-ca.pem
        - --cache-enabled
        - --cache-namespace=$namespace
        - --authz-mode=scoped-token
        - --authz-scoped-token-verification-keys-file=/tls/verification.json
        readinessProbe:
          httpGet:
            path: /readyz
            port: 8081
        volumeMounts:
        - name: tls
          mountPath: /tls
          readOnly: true
      volumes:
      - name: tls
        secret:
          secretName: preview-router-tls
YAML
k -n "$system" rollout status deployment/preview-router --timeout=120s
k -n "$system" port-forward --address 127.0.0.1 deployment/preview-router "$port:8443" > "$run/forward.log" 2>&1 &
forward_pid=$!
trap 'kill "$forward_pid" 2>/dev/null || true' EXIT

retry() {
  local seconds=$1
  shift
  local deadline=$((SECONDS+seconds))
  while ! "$@"; do
    if (( SECONDS >= deadline )); then printf 'Timed out: %s\n' "$1" >&2; return 1; fi
    sleep 1
  done
}
forward_ready() { grep -q 'Forwarding from 127.0.0.1' "$run/forward.log"; }
retry 20 forward_ready

create_sandbox() {
  local name=$1 heading=$2
  kw apply -f - <<YAML
apiVersion: agents.x-k8s.io/v1beta1
kind: Sandbox
metadata:
  name: $name
spec:
  service: false
  podTemplate:
    spec:
      automountServiceAccountToken: false
      containers:
      - name: app
        image: $app_image
        imagePullPolicy: Never
        env:
        - name: WORKSPACE
          value: $heading
        - name: POD_UID
          valueFrom:
            fieldRef:
              fieldPath: metadata.uid
        readinessProbe:
          httpGet:
            path: /healthz
            port: 8443
            scheme: HTTPS
        volumeMounts:
        - name: tls
          mountPath: /tls
          readOnly: true
      volumes:
      - name: tls
        secret:
          secretName: $name-pod-tls
YAML
}
pod_changed() {
  pod_uid=$(kw get pod "$1" --ignore-not-found -o jsonpath='{.metadata.uid}')
  [[ -n "$pod_uid" && "$pod_uid" != "$2" ]]
}
certify_pod() {
  local name=$1 old_uid=$2
  retry 90 pod_changed "$name" "$old_uid"
  make_cert "$name-leaf" "$pod_uid.sandbox-preview.internal" pod-ca
  kw create secret generic "$name-pod-tls" --from-file=tls.crt="$run/$name-leaf.crt" \
    --from-file=tls.key="$run/$name-leaf.key" -o yaml --dry-run=client | kw apply -f -
}
binding_ready() {
  [[ $(kw get sandbox "$1" -o jsonpath='{.status.podUID}') == "$2" ]]
}
pod_deleted() {
  [[ -z $(kw get pod "$1" --ignore-not-found -o name) ]]
}
mint() {
  "$run/token" mint "$run" "$namespace" "$1" "$2" "$3" > "$4"
}
probe() {
  local uid=$1 token_file=$2 route=$3 url
  url="https://$uid.preview.test:$port"
  # curl reads the credential from standard input so it stays out of argv.
  printf 'header = "Authorization: Bearer %s"\n' "$(cat "$token_file")" |
    curl --config - --noproxy '*' --silent --show-error --max-time 8 --cacert "$run/edge-ca.crt" \
      --resolve "$uid.preview.test:$port:127.0.0.1" -o "$run/body" -w '%{http_code}' "$url$route"
}
assert_route() {
  [[ $(probe "$1" "$2" /healthz) == 200 ]] &&
    [[ $(cat "$run/body") == "$3" ]]
}
route_removed() {
  [[ $(probe "$1" "$2" /healthz) == 404 ]]
}
browser_input() {
  python3 - "$1" "$2" "$3" "$4" "$port" <<'PY'
import json
from pathlib import Path
import sys
uid, token_file, workspace, pod, port = sys.argv[1:]
print(json.dumps(dict(origin=f"https://{uid}.preview.test:{port}", token=Path(token_file).read_text().strip(), workspace=workspace, pod=pod)))
PY
}
export PREVIEW_CHROME
if [[ -z "${PREVIEW_CHROME:-}" ]]; then
  PREVIEW_CHROME='/Applications/Google Chrome.app/Contents/MacOS/Google Chrome'
fi
export PREVIEW_PLAYWRIGHT="$run/browser/node_modules/playwright-core"
if [[ ! -d "$PREVIEW_PLAYWRIGHT" ]]; then
  npm install --prefix "$run/browser" --no-audit --no-fund playwright-core@1.65.2
fi
browser_profile=$(mktemp -d "$run/browser-profile.XXXXXXXX")
export PREVIEW_BROWSER_STATE="$browser_profile/session.json"
export PREVIEW_EDGE_SPKI
PREVIEW_EDGE_SPKI=$("$openssl_bin" x509 -in "$run/edge.crt" -pubkey -noout |
  "$openssl_bin" pkey -pubin -outform der | "$openssl_bin" dgst -sha256 -binary |
  "$openssl_bin" base64 -A)

create_sandbox alpha alpha
create_sandbox bravo bravo
certify_pod alpha ""
alpha_pod=$pod_uid
certify_pod bravo ""
bravo_pod=$pod_uid
retry 90 binding_ready alpha "$alpha_pod"
retry 90 binding_ready bravo "$bravo_pod"
alpha=$(kw get sandbox alpha -o jsonpath='{.metadata.uid}')
bravo=$(kw get sandbox bravo -o jsonpath='{.metadata.uid}')
[[ "$alpha" != "$bravo" ]]
mint alpha "$alpha" 8443 "$run/alpha.token"
mint bravo "$bravo" 8443 "$run/bravo.token"
mint alpha "$alpha" 9443 "$run/other-port.token"
retry 90 assert_route "$alpha" "$run/alpha.token" "alpha/$alpha_pod"
retry 90 assert_route "$bravo" "$run/bravo.token" "bravo/$bravo_pod"
[[ $(probe "$bravo" "$run/alpha.token" /healthz) == 403 ]]
[[ $(probe "$alpha" "$run/other-port.token" /healthz) == 403 ]]
echo 'Strict TLS and preview authorization passed for both origins'
browser_input "$alpha" "$run/alpha.token" alpha "$alpha_pod" > "$run/alpha.json"
browser_input "$bravo" "$run/bravo.token" bravo "$bravo_pod" > "$run/bravo.json"
node "$here/browser.cjs" "$run/alpha.json" "$run/bravo.json"

kw delete secret alpha-pod-tls
kw delete pod alpha --wait=false
certify_pod alpha "$alpha_pod"
alpha_pod=$pod_uid
retry 90 binding_ready alpha "$alpha_pod"
[[ $(kw get sandbox alpha -o jsonpath='{.metadata.uid}') == "$alpha" ]]
retry 90 assert_route "$alpha" "$run/alpha.token" "alpha/$alpha_pod"
echo 'Pod replacement retained the original preview URL'
browser_input "$alpha" "$run/alpha.token" alpha "$alpha_pod" > "$run/alpha.json"
PREVIEW_EXPECT_SESSION=1 node "$here/browser.cjs" "$run/alpha.json"

kw delete sandbox alpha --timeout=90s
retry 90 pod_deleted alpha
retry 30 route_removed "$alpha" "$run/alpha.token"
echo 'The deleted Sandbox URL returned 404 before recreation'
kw delete secret alpha-pod-tls
create_sandbox alpha alpha-new
certify_pod alpha ""
new_pod=$pod_uid
retry 90 binding_ready alpha "$new_pod"
alpha_new=$(kw get sandbox alpha -o jsonpath='{.metadata.uid}')
[[ "$alpha_new" != "$alpha" ]]
mint alpha "$alpha_new" 8443 "$run/alpha-new.token"
retry 90 assert_route "$alpha_new" "$run/alpha-new.token" "alpha-new/$new_pod"
[[ $(probe "$alpha" "$run/alpha.token" /healthz) == 404 ]]
[[ $(probe "$alpha_new" "$run/alpha.token" /healthz) == 403 ]]
echo 'Same-name Sandbox recreation invalidated the old URL and token'
browser_input "$alpha_new" "$run/alpha-new.token" alpha-new "$new_pod" > "$run/alpha-new.json"
node "$here/browser.cjs" "$run/alpha-new.json"
echo 'Preview Kind verification passed'
