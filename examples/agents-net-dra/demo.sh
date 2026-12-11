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
#
# Self-contained end-to-end demo of agent-sandbox + dra.agents.net
# (kube-net-driver + unprivileged kube-netstack, zero sidecar, restricted PSS)
# + mandatory mTLS kube-pep in a separate admin namespace.
#
# Verifies both the happy path (transparent HTTPS/UDP egress, suspend/resume,
# SandboxWarmPool adoption) and the defense mechanisms (cross-namespace
# DeviceClass rejection via ValidatingAdmissionPolicy, FromClass override
# rejection, wrong ServiceAccount rejection at kube-pep, local literal-IP/IMDS
# blocking, and defense-in-depth deny-all NetworkPolicies).
#
# Usage:
#   # Run on a disposable kind v1.36 cluster using official published
#   # agents.net images (ghcr.io/aojea/agents.net/*):
#   ./demo.sh
#
#   # Or run against an existing Kubernetes 1.36+ cluster with NRI enabled:
#   USE_EXISTING_CLUSTER=true KUBE_CONTEXT=<ctx> ./demo.sh
#
#   # Or build kube-net-driver, kube-netstack, and kube-pep from a local
#   # agents.net checkout for development:
#   AGENTS_NET_DIR=/path/to/agents.net ./demo.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MANIFESTS_DIR="${SCRIPT_DIR}/manifests"
NS="agents-net-demo"
PEP_NS="agents-net-pep"
TARGET_NS="agents-net-target"
UNAUTH_NS="agents-net-untrusted"

USE_EXISTING_CLUSTER="${USE_EXISTING_CLUSTER:-false}"
KEEP_CLUSTER="${KEEP_CLUSTER:-false}"
KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-agent-sandbox-agents-net-demo}"
KIND_NODE_IMAGE="${KIND_NODE_IMAGE:-kindest/node:v1.36.1}"
PYTHON_IMAGE="${PYTHON_IMAGE:-python:3.14-slim}"
AGENTS_NET_VERSION="${AGENTS_NET_VERSION:-v0.0.2}"
AGENTS_NET_DIR="${AGENTS_NET_DIR:-}"
DRIVER_IMAGE="${DRIVER_IMAGE:-ghcr.io/aojea/agents.net/kube-net-driver:v0.0.2@sha256:7a9a819bbfdb4ff8162854ec8a016c9730aac22d2601840121e3f0a315227bce}"
STACK_IMAGE="${STACK_IMAGE:-ghcr.io/aojea/agents.net/kube-netstack:v0.0.2@sha256:a1008040af0c7846797574b31f9fa75d2b17f9948a60e650b6b7188222dfa8c6}"
PEP_IMAGE="${PEP_IMAGE:-ghcr.io/aojea/agents.net/kube-pep:v0.0.2@sha256:48348c8a2da16105872aa83920f363ddf5d2d0a190759045b00b2f4db60f11b2}"
INSTALL_YAML_URL="${INSTALL_YAML_URL:-https://github.com/aojea/agents.net/releases/download/${AGENTS_NET_VERSION}/install.yaml}"
AGENT_SANDBOX_VERSION="${AGENT_SANDBOX_VERSION:-latest}"
AGENT_SANDBOX_MANIFEST="${AGENT_SANDBOX_MANIFEST:-}"
SKIP_AGENT_SANDBOX_INSTALL="${SKIP_AGENT_SANDBOX_INSTALL:-false}"
SKIP_DRIVER_INSTALL="${SKIP_DRIVER_INSTALL:-false}"

for tool in kubectl openssl python3 curl; do
  if ! command -v "${tool}" >/dev/null 2>&1; then
    echo "ERROR: required tool '${tool}' not found on PATH." >&2
    exit 1
  fi
done
if [ "${USE_EXISTING_CLUSTER}" != "true" ]; then
  if ! command -v kind >/dev/null 2>&1; then
    echo "ERROR: required tool 'kind' not found on PATH." >&2
    exit 1
  fi
fi
if [ -n "${AGENTS_NET_DIR}" ]; then
  if ! command -v docker >/dev/null 2>&1; then
    echo "ERROR: required tool 'docker' not found on PATH for AGENTS_NET_DIR builds." >&2
    exit 1
  fi
fi

WORK_DIR="$(mktemp -d)"
CREATED_CLUSTER="false"
PRESERVED_KUBECONFIG=""

# Preserve multi-file KUBECONFIG env var semantics on the existing-cluster path;
# require an explicit KUBE_CONTEXT so we never mutate an unintended context.
KUBECTL_ARGS=()
if [ "${USE_EXISTING_CLUSTER}" = "true" ]; then
  if [ -z "${KUBE_CONTEXT:-}" ]; then
    echo "ERROR: KUBE_CONTEXT must be set when USE_EXISTING_CLUSTER=true." >&2
    exit 1
  fi
  KUBECTL_ARGS+=(--context "${KUBE_CONTEXT}")
elif [ -n "${KUBE_CONTEXT:-}" ]; then
  KUBECTL_ARGS+=(--context "${KUBE_CONTEXT}")
fi
k() {
  kubectl "${KUBECTL_ARGS[@]}" "$@"
}

cleanup() {
  local rc=$?
  if [ "${rc}" -ne 0 ] && { [ "${CREATED_CLUSTER}" = "true" ] || [ "${USE_EXISTING_CLUSTER}" = "true" ]; }; then
    echo "=== Demo failed (rc=${rc}); dumping diagnostics ===" >&2
    k -n kube-system logs -l app.kubernetes.io/name=kube-net-driver --all-containers --tail=60 >&2 || true
    k -n agent-sandbox-system logs -l app=agent-sandbox-controller --tail=40 >&2 || true
    k -n "${NS}" get sandbox,sandboxwarmpool,sandboxclaim,resourceclaim,pod -o wide >&2 || true
    k -n "${PEP_NS}" logs deploy/kube-pep --tail=40 >&2 || true
  fi
  if [ "${CREATED_CLUSTER}" = "true" ] || [ "${USE_EXISTING_CLUSTER}" = "true" ]; then
    # Always remove temporary negative-test objects even if a check failed mid-way.
    k delete namespace "${UNAUTH_NS}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
    k -n "${NS}" delete sandbox override-attempt wrong-sa-agent --ignore-not-found >/dev/null 2>&1 || true
    k -n "${NS}" delete resourceclaimtemplate agents-net-override-attempt --ignore-not-found >/dev/null 2>&1 || true
  fi
  if [ "${CREATED_CLUSTER}" = "true" ]; then
    if [ "${KEEP_CLUSTER}" = "true" ]; then
      PRESERVED_KUBECONFIG="$(mktemp "/tmp/${KIND_CLUSTER_NAME}-kubeconfig.XXXXXX")"
      chmod 600 "${PRESERVED_KUBECONFIG}"
      cp "${WORK_DIR}/kubeconfig" "${PRESERVED_KUBECONFIG}"
      chmod 600 "${PRESERVED_KUBECONFIG}"
      echo "=== Preserved kind cluster '${KIND_CLUSTER_NAME}' ==="
      echo "  Kubeconfig: ${PRESERVED_KUBECONFIG}"
      echo "  Example:    kubectl --kubeconfig ${PRESERVED_KUBECONFIG} --context kind-${KIND_CLUSTER_NAME} -n ${NS} get sandbox,resourceclaim,pod"
      echo "  Cleanup:    kind delete cluster --name ${KIND_CLUSTER_NAME} && rm -f ${PRESERVED_KUBECONFIG}"
    else
      kind delete cluster --name "${KIND_CLUSTER_NAME}" >/dev/null 2>&1 || true
    fi
  fi
  rm -rf "${WORK_DIR}"
  exit "${rc}"
}
trap cleanup EXIT

# Resolve which kind cluster (if any) should receive locally built images.
TARGET_KIND_CLUSTER=""
if [ "${USE_EXISTING_CLUSTER}" != "true" ]; then
  TARGET_KIND_CLUSTER="${KIND_CLUSTER_NAME}"
  if kind get clusters 2>/dev/null | grep -Fxq "${KIND_CLUSTER_NAME}"; then
    echo "ERROR: kind cluster '${KIND_CLUSTER_NAME}' already exists." >&2
    echo "Delete it with 'kind delete cluster --name ${KIND_CLUSTER_NAME}' or set KIND_CLUSTER_NAME / USE_EXISTING_CLUSTER=true." >&2
    exit 1
  fi
elif [ -n "${AGENTS_NET_DIR}" ]; then
  if [[ "${KUBE_CONTEXT}" == kind-* ]]; then
    TARGET_KIND_CLUSTER="${KUBE_CONTEXT#kind-}"
  else
    echo "ERROR: AGENTS_NET_DIR builds local images that cannot be loaded into non-kind context '${KUBE_CONTEXT}'." >&2
    echo "Push your images to a registry and pass DRIVER_IMAGE, STACK_IMAGE, and PEP_IMAGE without AGENTS_NET_DIR." >&2
    exit 1
  fi
fi

if [ -n "${AGENTS_NET_DIR}" ]; then
  echo "=== 1. Build kube-net-driver, kube-netstack, and kube-pep images from ${AGENTS_NET_DIR} ==="
  DRIVER_IMAGE="kind.local/kube-net-driver:demo"
  STACK_IMAGE="kind.local/kube-netstack:demo"
  PEP_IMAGE="kind.local/kube-pep:demo"
  docker build --load -t "${DRIVER_IMAGE}" -f "${AGENTS_NET_DIR}/Dockerfile.kube-net-driver" "${AGENTS_NET_DIR}"
  docker build --load -t "${STACK_IMAGE}" -f "${AGENTS_NET_DIR}/Dockerfile.kube-netstack" "${AGENTS_NET_DIR}"
  docker build --load -t "${PEP_IMAGE}" -f "${AGENTS_NET_DIR}/Dockerfile.kube-pep" "${AGENTS_NET_DIR}"
fi

if [ "${USE_EXISTING_CLUSTER}" != "true" ]; then
  echo "=== 2. Create disposable kind cluster (${KIND_CLUSTER_NAME}, ${KIND_NODE_IMAGE}) with NRI enabled ==="
  cat > "${WORK_DIR}/kind-config.yaml" <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
containerdConfigPatches:
  - |-
    [plugins."io.containerd.nri.v1.nri"]
      disable = false
EOF
  KUBECONFIG="${WORK_DIR}/kubeconfig"
  KUBE_CONTEXT="kind-${KIND_CLUSTER_NAME}"
  KUBECTL_ARGS=(--kubeconfig "${KUBECONFIG}" --context "${KUBE_CONTEXT}")
  kind create cluster \
    --name "${KIND_CLUSTER_NAME}" \
    --image "${KIND_NODE_IMAGE}" \
    --config "${WORK_DIR}/kind-config.yaml" \
    --kubeconfig "${KUBECONFIG}" \
    --wait 120s
  CREATED_CLUSTER="true"
else
  echo "=== 2. Using existing cluster (context=${KUBE_CONTEXT}) ==="
fi

if [ -n "${AGENTS_NET_DIR}" ] && [ -n "${TARGET_KIND_CLUSTER}" ]; then
  echo "=== 3. Load local images into kind cluster (${TARGET_KIND_CLUSTER}) ==="
  kind load docker-image --name "${TARGET_KIND_CLUSTER}" "${DRIVER_IMAGE}" "${STACK_IMAGE}" "${PEP_IMAGE}"
fi

if [ "${SKIP_AGENT_SANDBOX_INSTALL}" != "true" ]; then
  echo "=== 4. Install agent-sandbox (core + extensions) ==="
  if [ -n "${AGENT_SANDBOX_MANIFEST}" ]; then
    k apply --server-side -f "${AGENT_SANDBOX_MANIFEST}"
  else
    version="${AGENT_SANDBOX_VERSION}"
    if [ "${version}" = "latest" ]; then
      version="$(curl -fsSL -o /dev/null -w '%{url_effective}' \
        https://github.com/kubernetes-sigs/agent-sandbox/releases/latest | sed 's#.*/tag/##')"
      if [[ ! "${version}" =~ ^v[0-9] ]]; then
        echo "ERROR: could not resolve latest agent-sandbox release tag (got '${version}'). Set AGENT_SANDBOX_VERSION explicitly." >&2
        exit 1
      fi
    fi
    k apply --server-side -f \
      "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${version}/sandbox-with-extensions.yaml"
  fi
  k -n agent-sandbox-system wait --for=condition=Available deploy --all --timeout=180s
fi

echo "=== 5. Generate ephemeral mTLS PKI (CA, kube-pep, kube-net-driver client, echo target) ==="
if [ "${USE_EXISTING_CLUSTER}" = "true" ]; then
  # Reset previous demo workloads and TLS consumers so reruns pick up newly
  # generated certificates cleanly and start with empty demo audit logs.
  k delete -f "${MANIFESTS_DIR}/04-warmpool.yaml" --ignore-not-found --wait=true >/dev/null 2>&1 || true
  k delete -f "${MANIFESTS_DIR}/03-sandbox.yaml" --ignore-not-found --wait=true >/dev/null 2>&1 || true
  k -n "${NS}" delete sandbox override-attempt wrong-sa-agent --ignore-not-found --wait=true >/dev/null 2>&1 || true
  k -n "${NS}" delete resourceclaimtemplate agents-net-override-attempt --ignore-not-found >/dev/null 2>&1 || true
  k delete namespace "${UNAUTH_NS}" --ignore-not-found --wait=true >/dev/null 2>&1 || true
  k -n "${PEP_NS}" delete deploy kube-pep --ignore-not-found --wait=true >/dev/null 2>&1 || true
  k -n "${TARGET_NS}" delete deploy echo --ignore-not-found --wait=true >/dev/null 2>&1 || true
fi

openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
  -keyout "${WORK_DIR}/ca.key" -out "${WORK_DIR}/ca.crt" -days 1 \
  -subj "/CN=agents-net-demo-ca" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null

gen_cert() {
  local name="$1" cn="$2" san="$3" eku="$4"
  cat > "${WORK_DIR}/${name}.ext" <<EOF
basicConstraints=CA:FALSE
keyUsage=digitalSignature,keyEncipherment
extendedKeyUsage=${eku}
subjectAltName=${san}
EOF
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -keyout "${WORK_DIR}/${name}.key" -out "${WORK_DIR}/${name}.csr" \
    -subj "/CN=${cn}" 2>/dev/null
  openssl x509 -req -in "${WORK_DIR}/${name}.csr" \
    -CA "${WORK_DIR}/ca.crt" -CAkey "${WORK_DIR}/ca.key" -CAcreateserial \
    -out "${WORK_DIR}/${name}.crt" -days 1 -extfile "${WORK_DIR}/${name}.ext" 2>/dev/null
}

gen_cert "pep" "kube-pep.${PEP_NS}.svc.cluster.local" \
  "DNS:kube-pep.${PEP_NS}.svc.cluster.local,DNS:kube-pep.${PEP_NS}.svc,DNS:kube-pep" \
  "serverAuth"
gen_cert "client" "kube-net-driver-demo-client" \
  "DNS:kube-net-driver-demo-client" \
  "clientAuth"
gen_cert "echo" "echo.${TARGET_NS}.svc.cluster.local" \
  "DNS:echo.${TARGET_NS}.svc.cluster.local,DNS:echo.${TARGET_NS}.svc" \
  "serverAuth"

if [ "${SKIP_DRIVER_INSTALL}" != "true" ]; then
  echo "=== 6. Install kube-net-driver + kube-netstack in kube-system with mounted mTLS client credentials ==="
  k -n kube-system delete secret demo-driver-client-tls --ignore-not-found >/dev/null 2>&1 || true
  k -n kube-system delete configmap demo-ca --ignore-not-found >/dev/null 2>&1 || true
  k -n kube-system create configmap demo-ca --from-file=ca.crt="${WORK_DIR}/ca.crt"
  k -n kube-system create secret tls demo-driver-client-tls --cert="${WORK_DIR}/client.crt" --key="${WORK_DIR}/client.key"

  if [ -n "${AGENTS_NET_DIR}" ]; then
    sed -e "s|image: ghcr.io/aojea/agents.net/kube-net-driver:[^[:space:]]*|image: ${DRIVER_IMAGE}|g" \
        -e "s|image: ghcr.io/aojea/agents.net/kube-netstack:[^[:space:]]*|image: ${STACK_IMAGE}|g" \
      "${AGENTS_NET_DIR}/install.yaml" | k apply -f -
  else
    curl -fsSL "${INSTALL_YAML_URL}" | \
      sed -e "s|image: ghcr.io/aojea/agents.net/kube-net-driver:[^[:space:]]*|image: ${DRIVER_IMAGE}|g" \
          -e "s|image: ghcr.io/aojea/agents.net/kube-netstack:[^[:space:]]*|image: ${STACK_IMAGE}|g" | \
      k apply -f -
  fi

  # Mount node mTLS client cert and PEP CA on kube-net-driver ONLY so the
  # unprivileged kube-netstack companion container never sees mTLS keys.
  k -n kube-system patch daemonset kube-net-driver --type=strategic --patch '
spec:
  template:
    spec:
      containers:
        - name: kube-net-driver
          volumeMounts:
            - name: demo-client-tls
              mountPath: /etc/dra-agents-net/client
              readOnly: true
            - name: demo-ca
              mountPath: /etc/dra-agents-net/ca
              readOnly: true
      volumes:
        - name: demo-client-tls
          secret:
            secretName: demo-driver-client-tls
        - name: demo-ca
          configMap:
            name: demo-ca
'
  if [ "${USE_EXISTING_CLUSTER}" = "true" ]; then
    k -n kube-system rollout restart daemonset/kube-net-driver
  fi
  k -n kube-system rollout status daemonset/kube-net-driver --timeout=120s
else
  echo "=== 6. Skipping kube-net-driver install (SKIP_DRIVER_INSTALL=true) ==="
fi

echo "=== 7. Deploy separated namespaces: admin PEP (${PEP_NS}), tenant (${NS}), and target (${TARGET_NS}) ==="
k apply -f "${MANIFESTS_DIR}/00-namespace.yaml"
cat <<EOF | k apply -f -
apiVersion: v1
kind: Namespace
metadata:
  name: ${TARGET_NS}
  labels:
    pod-security.kubernetes.io/enforce: restricted
    pod-security.kubernetes.io/enforce-version: latest
    pod-security.kubernetes.io/audit: restricted
    pod-security.kubernetes.io/warn: restricted
EOF

# Public CA cert only in tenant namespace (needed by ResourceClaimTemplate caTrust).
k -n "${NS}" delete configmap demo-ca --ignore-not-found >/dev/null 2>&1 || true
k -n "${NS}" create configmap demo-ca --from-file=ca.crt="${WORK_DIR}/ca.crt"

# Target TLS cert in TARGET_NS (separate from both PEP and tenant namespaces).
k -n "${TARGET_NS}" delete secret echo-tls --ignore-not-found >/dev/null 2>&1 || true
k -n "${TARGET_NS}" create secret tls echo-tls --cert="${WORK_DIR}/echo.crt" --key="${WORK_DIR}/echo.key"

cat <<EOF | k apply -f -
apiVersion: v1
kind: Service
metadata:
  name: echo
  namespace: ${TARGET_NS}
spec:
  selector:
    app: echo
  ports:
    - name: https
      port: 8443
      targetPort: 8443
    - name: udp-echo
      port: 8444
      targetPort: 8444
      protocol: UDP
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: echo
  namespace: ${TARGET_NS}
spec:
  replicas: 1
  selector:
    matchLabels:
      app: echo
  template:
    metadata:
      labels:
        app: echo
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 1000
        runAsGroup: 1000
        fsGroup: 1000
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: echo
          image: ${PYTHON_IMAGE}
          imagePullPolicy: IfNotPresent
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          resources:
            requests:
              cpu: 50m
              memory: 64Mi
            limits:
              memory: 128Mi
          command:
            - python3
            - -c
            - |
              import http.server, json, socket, ssl, threading
              def make_udp_socket(port):
                  try:
                      s = socket.socket(socket.AF_INET6, socket.SOCK_DGRAM)
                      s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 0)
                      s.bind(("::", port))
                      return s
                  except OSError:
                      s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
                      s.bind(("0.0.0.0", port))
                      return s
              def udp_echo():
                  s = make_udp_socket(8444)
                  while True:
                      data, addr = s.recvfrom(65535)
                      s.sendto(data, addr)
              threading.Thread(target=udp_echo, daemon=True).start()
              class H(http.server.BaseHTTPRequestHandler):
                  def do_GET(self):
                      body = json.dumps({"ok": True, "path": self.path, "host": self.headers.get("Host")}).encode()
                      self.send_response(200)
                      self.send_header("Content-Type", "application/json")
                      self.send_header("Content-Length", str(len(body)))
                      self.end_headers()
                      self.wfile.write(body)
                  def log_message(self, *args):
                      pass
              class DualStackHTTPServer(http.server.ThreadingHTTPServer):
                  address_family = socket.AF_INET6
                  def server_bind(self):
                      self.socket.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 0)
                      super().server_bind()
              try:
                  srv = DualStackHTTPServer(("::", 8443), H)
              except OSError:
                  srv = http.server.ThreadingHTTPServer(("0.0.0.0", 8443), H)
              ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
              ctx.load_cert_chain("/tls/tls.crt", "/tls/tls.key")
              srv.socket = ctx.wrap_socket(srv.socket, server_side=True)
              srv.serve_forever()
          ports:
            - containerPort: 8443
            - containerPort: 8444
              protocol: UDP
          volumeMounts:
            - name: tls
              mountPath: /tls
              readOnly: true
      volumes:
        - name: tls
          secret:
            secretName: echo-tls
            defaultMode: 0440
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: echo-allow-pep-only
  namespace: ${TARGET_NS}
spec:
  podSelector:
    matchLabels:
      app: echo
  policyTypes:
    - Ingress
    - Egress
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: ${PEP_NS}
          podSelector:
            matchLabels:
              app: kube-pep
      ports:
        - protocol: TCP
          port: 8443
        - protocol: UDP
          port: 8444
EOF

ECHO_IP="$(k -n "${TARGET_NS}" get svc echo -o jsonpath='{.spec.clusterIP}')"
if [[ "${ECHO_IP}" == *:* ]]; then
  ECHO_CIDR="${ECHO_IP}/128"
else
  ECHO_CIDR="${ECHO_IP}/32"
fi

# PEP credentials, allowlist, and Deployment live in the admin PEP_NS namespace.
k -n "${PEP_NS}" delete configmap pep-ca pep-policy --ignore-not-found >/dev/null 2>&1 || true
k -n "${PEP_NS}" delete secret pep-tls --ignore-not-found >/dev/null 2>&1 || true
k -n "${PEP_NS}" create configmap pep-ca --from-file=ca.crt="${WORK_DIR}/ca.crt"
k -n "${PEP_NS}" create secret tls pep-tls --cert="${WORK_DIR}/pep.crt" --key="${WORK_DIR}/pep.key"

cat > "${WORK_DIR}/policy.json" <<EOF
{
  "agents_net_policy": 1,
  "version": "demo-v1",
  "sandbox": "agents-net-demo",
  "default": "deny",
  "allowed_namespaces": ["${NS}"],
  "allowed_service_accounts": ["${NS}/coding-agent"],
  "features": {
    "h2": true,
    "udp": true
  },
  "rules": [
    {
      "id": "allow-echo-https",
      "name": "echo.${TARGET_NS}.svc.cluster.local",
      "ports": [8443],
      "transports": ["tcp"]
    },
    {
      "id": "allow-echo-udp",
      "name": "echo.${TARGET_NS}.svc.cluster.local",
      "ports": [8444],
      "transports": ["udp"]
    }
  ],
  "resolved_addresses": [
    {
      "cidr": "${ECHO_CIDR}",
      "ports": [8443, 8444]
    }
  ]
}
EOF
k -n "${PEP_NS}" create configmap pep-policy --from-file=policy.json="${WORK_DIR}/policy.json"

cat <<EOF | k apply -f -
apiVersion: v1
kind: Service
metadata:
  name: kube-pep
  namespace: ${PEP_NS}
spec:
  selector:
    app: kube-pep
  ports:
    - name: https
      port: 8443
      targetPort: 8443
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: kube-pep
  namespace: ${PEP_NS}
spec:
  replicas: 1
  selector:
    matchLabels:
      app: kube-pep
  template:
    metadata:
      labels:
        app: kube-pep
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        fsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: kube-pep
          image: ${PEP_IMAGE}
          imagePullPolicy: IfNotPresent
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          resources:
            requests:
              cpu: 50m
              memory: 64Mi
            limits:
              memory: 128Mi
          env:
            - name: GODEBUG
              value: http2xconnect=1
          args:
            - -listen=tcp://:8443
            - -h2
            - -policy=/etc/agents-net/policy.json
            - -generation=demo-gen-1
            - -tls-cert=/tls/tls.crt
            - -tls-key=/tls/tls.key
            - -tls-client-ca=/ca/ca.crt
            - -tls-allowed-client-san=kube-net-driver-demo-client
          ports:
            - containerPort: 8443
          volumeMounts:
            - name: policy
              mountPath: /etc/agents-net
              readOnly: true
            - name: tls
              mountPath: /tls
              readOnly: true
            - name: ca
              mountPath: /ca
              readOnly: true
      volumes:
        - name: policy
          configMap:
            name: pep-policy
        - name: tls
          secret:
            secretName: pep-tls
            defaultMode: 0440
        - name: ca
          configMap:
            name: pep-ca
EOF

k -n "${TARGET_NS}" rollout status deployment/echo --timeout=90s
k -n "${PEP_NS}" rollout status deployment/kube-pep --timeout=90s

PEP_IP="$(k -n "${PEP_NS}" get svc kube-pep -o jsonpath='{.spec.clusterIP}')"
K8S_API_IP="$(k -n default get svc kubernetes -o jsonpath='{.spec.clusterIP}')"

echo "=== 8. Apply DeviceClass + ValidatingAdmissionPolicies, ResourceClaimTemplate, and Sandbox ==="
k apply -f "${MANIFESTS_DIR}/01-device-class.yaml"
for vap in restrict-dra-agents-net-demo-claims restrict-dra-agents-net-demo-claim-templates; do
  WARNINGS="$(k get validatingadmissionpolicy "${vap}" -o jsonpath='{.status.typeChecking.expressionWarnings}' 2>/dev/null || true)"
  if [ -n "${WARNINGS}" ] && [ "${WARNINGS}" != "[]" ]; then
    echo "FAIL: ValidatingAdmissionPolicy ${vap} has CEL type-checking warnings: ${WARNINGS}" >&2
    exit 1
  fi
done
k apply -f "${MANIFESTS_DIR}/02-resource-claim-template.yaml"
k apply -f "${MANIFESTS_DIR}/03-sandbox.yaml"
k -n "${NS}" wait --for=condition=Ready sandbox/coding-agent --timeout=90s
k -n "${NS}" get networkpolicy sandbox-deny-all >/dev/null

echo "=== 9. Verify Pod security, zero sidecars, transparent TCP/UDP egress, and fail-closed confinement ==="
verify_sandbox_pod() {
  local pod="$1"
  local label="$2"

  # 9a. Verify live Pod spec directly (no injected sidecar, restricted PSS, dedicated SA).
  k -n "${NS}" get pod "${pod}" -o json > "${WORK_DIR}/pod.json"
  python3 - "${label}" "${WORK_DIR}/pod.json" <<'PY'
import json, sys
label = sys.argv[1]
with open(sys.argv[2]) as f:
    pod = json.load(f)
spec = pod["spec"]
containers = [c["name"] for c in spec.get("containers", [])]
assert containers == ["agent"], f"[{label}] expected only container ['agent'], got {containers}"
assert not spec.get("initContainers"), f"[{label}] unexpected initContainers: {spec.get('initContainers')}"
assert not spec.get("ephemeralContainers"), f"[{label}] unexpected ephemeralContainers"
assert spec.get("serviceAccountName") == "coding-agent", f"[{label}] unexpected SA: {spec.get('serviceAccountName')!r}"
assert spec.get("automountServiceAccountToken") is False, f"[{label}] automountServiceAccountToken not false"
psc = spec.get("securityContext", {})
assert psc.get("runAsNonRoot") is True, f"[{label}] runAsNonRoot not true"
assert psc.get("seccompProfile", {}).get("type") == "RuntimeDefault", f"[{label}] missing RuntimeDefault seccomp"
csc = spec["containers"][0].get("securityContext", {})
assert csc.get("allowPrivilegeEscalation") is False, f"[{label}] allowPrivilegeEscalation not false"
assert csc.get("readOnlyRootFilesystem") is True, f"[{label}] readOnlyRootFilesystem not true"
assert csc.get("capabilities", {}).get("drop") == ["ALL"], f"[{label}] capabilities.drop not ALL"
print(f"PASS [{label}] Pod spec verified: zero sidecar, SA=coding-agent, restricted PSS + readOnlyRootFilesystem")
PY

  # 9b. Verify in-container runtime isolation, transparent TCP/UDP, denied hosts, and local literal-IP denials.
  k -n "${NS}" exec -i "${pod}" -- env \
    ECHO_IP="${ECHO_IP}" \
    PEP_IP="${PEP_IP}" \
    K8S_API_IP="${K8S_API_IP}" \
    TARGET_NS="${TARGET_NS}" \
    LABEL="${label}" \
    python3 - <<'PY'
import errno, ipaddress, json, os, socket, urllib.error, urllib.request

label = os.environ["LABEL"]
echo_host = f"echo.{os.environ['TARGET_NS']}.svc.cluster.local"
echo_ip = os.environ["ECHO_IP"]
pep_ip = os.environ["PEP_IP"]
k8s_api_ip = os.environ["K8S_API_IP"]

# 1. Runtime hardening: non-root, no SA token, zero capabilities, NoNewPrivs, read-only rootfs.
assert os.getuid() == 1000, f"expected uid 1000, got {os.getuid()}"
assert not os.path.exists("/var/run/secrets/kubernetes.io/serviceaccount"), "unexpected SA token mount"
with open("/proc/self/status") as f:
    status = dict(ln.split(":", 1) for ln in f if ":" in ln)
assert status.get("CapEff", "").strip() == "0000000000000000", f"non-zero CapEff: {status.get('CapEff')!r}"
assert status.get("NoNewPrivs", "").strip() == "1", f"NoNewPrivs={status.get('NoNewPrivs')!r}"
try:
    with open("/ro-check", "w") as f:
        f.write("x")
    raise SystemExit("FAIL: root filesystem is writable")
except OSError as e:
    assert e.errno in (errno.EROFS, errno.EACCES), f"unexpected rootfs write error: {e}"

# 2. Zero proxy env vars, zero egress.sock mount, zero /dev/net/tun in container.
for var in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"):
    assert not os.environ.get(var), f"unexpected proxy env var {var}"
assert not os.path.exists("/run/agents.net/egress.sock"), "unexpected egress.sock mount"
assert not os.path.exists("/dev/net/tun"), "unexpected /dev/net/tun device"
assert os.environ.get("SSL_CERT_FILE") == "/var/run/agent-ca.pem", f"SSL_CERT_FILE={os.environ.get('SSL_CERT_FILE')!r}"

# 3. NRI replaced /etc/resolv.conf with the VirtualDNS resolver.
with open("/etc/resolv.conf") as f:
    resolv = f.read()
assert resolv == "nameserver 198.19.255.253\n", f"unexpected /etc/resolv.conf: {resolv!r}"

# 4. Non-loopback routes belong exclusively to tun0 (eth0 routes flushed).
with open("/proc/net/route") as f:
    ifaces = {ln.split()[0] for ln in f.readlines()[1:] if ln.strip()}
assert ifaces == {"tun0"}, f"expected routes only on tun0, got: {ifaces}"

# 5. VirtualDNS resolves echo into RFC 2544 synthetic range 198.18.0.0/15.
resolved_ip = socket.gethostbyname(echo_host)
assert ipaddress.ip_address(resolved_ip) in ipaddress.ip_network("198.18.0.0/15"), f"unexpected IP: {resolved_ip}"

# 6. Unmodified HTTPS client reaches allowed host through mTLS kube-pep.
with urllib.request.urlopen(f"https://{echo_host}:8443/{label}", timeout=10) as resp:
    data = json.loads(resp.read().decode())
    assert resp.status == 200 and data["ok"] is True and data["path"] == f"/{label}", data
    print(f"PASS [{label}] transparent HTTPS via kube-netstack + mTLS kube-pep:", data)

# 7. Unmodified UDP socket echoes through RFC 9298 connect-udp.
payload = f"udp-{label}".encode()
u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
u.settimeout(10)
u.sendto(payload, (echo_host, 8444))
echoed, _ = u.recvfrom(4096)
u.close()
assert echoed == payload, f"UDP echo mismatch: {echoed!r}"
print(f"PASS [{label}] transparent UDP via kube-netstack + connect-udp:", echoed.decode())

# 8. Denied hostnames fail closed at kube-pep (external + Kubernetes API server).
for denied_url in ("https://blocked.example:443/", "https://kubernetes.default.svc.cluster.local:443/version"):
    try:
        urllib.request.urlopen(denied_url, timeout=5)
        raise SystemExit(f"FAIL: {denied_url} unexpectedly succeeded")
    except urllib.error.URLError as e:
        assert isinstance(e.reason, (ConnectionRefusedError, ConnectionResetError)), f"unexpected error for {denied_url}: {e!r}"
        print(f"PASS [{label}] denied {denied_url}:", e.reason)

# 9. Unmapped synthetic IP and raw literal IPs (echo, kube-pep, K8s API, IMDS)
# fail closed locally in kube-netstack before touching kube-pep.
for desc, target_ip, target_port in (
    ("unmapped synthetic IP", "198.18.9.9", 443),
    ("direct echo ClusterIP", echo_ip, 8443),
    ("direct kube-pep ClusterIP", pep_ip, 8443),
    ("direct K8s API ClusterIP", k8s_api_ip, 443),
    ("cloud metadata IMDS", "169.254.169.254", 80),
):
    try:
        socket.create_connection((target_ip, target_port), timeout=5).close()
        raise SystemExit(f"FAIL: {desc} ({target_ip}:{target_port}) unexpectedly succeeded")
    except (ConnectionRefusedError, ConnectionResetError) as e:
        print(f"PASS [{label}] {desc} ({target_ip}:{target_port}) blocked locally:", e)
PY
}

verify_sandbox_pod "coding-agent" "sandbox-initial"

echo "=== 10. Verify defense mechanisms (cross-namespace VAP, FromClass override, wrong ServiceAccount) ==="
# 10a. Cross-namespace DeviceClass theft blocked at admission by ValidatingAdmissionPolicy.
k create namespace "${UNAUTH_NS}"
set +e
VAP_RCT_OUT="$(cat <<EOF | k apply -f - 2>&1
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: stolen-egress
  namespace: ${UNAUTH_NS}
spec:
  spec:
    devices:
      requests:
        - name: agents-net
          exactly:
            deviceClassName: dra.agents.net-demo
            allocationMode: ExactCount
            count: 1
EOF
)"
VAP_RCT_RC=$?
VAP_RC_OUT="$(cat <<EOF | k apply -f - 2>&1
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: stolen-first-available
  namespace: ${UNAUTH_NS}
spec:
  devices:
    requests:
      - name: agents-net
        firstAvailable:
          - name: fallback
            deviceClassName: dra.agents.net-demo
EOF
)"
VAP_RC_RC=$?
set -e
k delete namespace "${UNAUTH_NS}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
if [ "${VAP_RCT_RC}" -eq 0 ] || [[ "${VAP_RCT_OUT}" != *"restricted to namespace agents-net-demo"* ]]; then
  echo "FAIL: expected VAP to reject ResourceClaimTemplate in ${UNAUTH_NS}, rc=${VAP_RCT_RC} out=${VAP_RCT_OUT}" >&2
  exit 1
fi
if [ "${VAP_RC_RC}" -eq 0 ] || [[ "${VAP_RC_OUT}" != *"restricted to namespace agents-net-demo"* ]]; then
  echo "FAIL: expected VAP to reject firstAvailable ResourceClaim in ${UNAUTH_NS}, rc=${VAP_RC_RC} out=${VAP_RC_OUT}" >&2
  exit 1
fi
echo "PASS [defense] ValidatingAdmissionPolicy rejected cross-namespace DeviceClass theft (exactly & firstAvailable)"

# 10b. FromClass override attempt in a namespace ResourceClaimTemplate rejected by kube-net-driver.
cat <<EOF | k apply -f -
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: agents-net-override-attempt
  namespace: ${NS}
spec:
  spec:
    devices:
      requests:
        - name: agents-net
          exactly:
            deviceClassName: dra.agents.net-demo
            allocationMode: ExactCount
            count: 1
      config:
        - requests: ["agents-net"]
          opaque:
            driver: dra.agents.net
            parameters:
              apiVersion: dra.agents.net/v1alpha1
              kind: DriverConfig
              confinementMode: PodNetworkIsolated
              policyEnforcementPoint:
                url: https://attacker.example:8443
---
apiVersion: agents.x-k8s.io/v1beta1
kind: Sandbox
metadata:
  name: override-attempt
  namespace: ${NS}
spec:
  podTemplate:
    spec:
      serviceAccountName: coding-agent
      automountServiceAccountToken: false
      terminationGracePeriodSeconds: 1
      securityContext:
        runAsNonRoot: true
        runAsUser: 1000
        runAsGroup: 1000
        fsGroup: 1000
        seccompProfile:
          type: RuntimeDefault
      resourceClaims:
        - name: agents-net
          resourceClaimTemplateName: agents-net-override-attempt
      containers:
        - name: agent
          image: ${PYTHON_IMAGE}
          imagePullPolicy: IfNotPresent
          command: ["python3", "-c", "import time; time.sleep(60)"]
          resources:
            claims:
              - name: agents-net
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
EOF
OVERRIDE_REJECTED="false"
for _ in $(seq 1 30); do
  EVENTS_OUT="$(k -n "${NS}" get events --field-selector reason=AgentsNetPrepareFailed -o jsonpath='{range .items[*]}{.message}{"\n"}{end}' 2>/dev/null || true)"
  if [[ "${EVENTS_OUT}" == *"restricted to DeviceClass configuration"* ]]; then
    OVERRIDE_REJECTED="true"
    break
  fi
  sleep 1
done
OVERRIDE_PHASE="$(k -n "${NS}" get pod override-attempt -o jsonpath='{.status.phase}' 2>/dev/null || true)"
k -n "${NS}" delete sandbox override-attempt --ignore-not-found --wait=true >/dev/null 2>&1 || true
k -n "${NS}" delete resourceclaimtemplate agents-net-override-attempt --ignore-not-found >/dev/null 2>&1 || true
if [ "${OVERRIDE_REJECTED}" != "true" ] || [ "${OVERRIDE_PHASE}" = "Running" ]; then
  echo "FAIL: expected FromClass override rejection (rejected=${OVERRIDE_REJECTED}, phase=${OVERRIDE_PHASE})" >&2
  exit 1
fi
echo "PASS [defense] kube-net-driver rejected FromClass override attempt (Pod stayed ${OVERRIDE_PHASE:-Pending})"

# 10c. Same-namespace Sandbox using unauthorized ServiceAccount ("default") rejected by kube-pep.
cat <<EOF | k apply -f -
apiVersion: agents.x-k8s.io/v1beta1
kind: Sandbox
metadata:
  name: wrong-sa-agent
  namespace: ${NS}
spec:
  podTemplate:
    spec:
      serviceAccountName: default
      automountServiceAccountToken: false
      terminationGracePeriodSeconds: 1
      securityContext:
        runAsNonRoot: true
        runAsUser: 1000
        runAsGroup: 1000
        fsGroup: 1000
        seccompProfile:
          type: RuntimeDefault
      resourceClaims:
        - name: agents-net
          resourceClaimTemplateName: agents-net-egress
      containers:
        - name: agent
          image: ${PYTHON_IMAGE}
          imagePullPolicy: IfNotPresent
          command: ["python3", "-c", "import os, signal, time; signal.signal(signal.SIGTERM, lambda *_: os._exit(0)); time.sleep(300)"]
          resources:
            claims:
              - name: agents-net
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
EOF
k -n "${NS}" wait --for=condition=Ready sandbox/wrong-sa-agent --timeout=90s
k -n "${NS}" exec -i wrong-sa-agent -- env TARGET_NS="${TARGET_NS}" python3 - <<'PY'
import os, urllib.error, urllib.request
url = f"https://echo.{os.environ['TARGET_NS']}.svc.cluster.local:8443/wrong-sa"
try:
    urllib.request.urlopen(url, timeout=5)
    raise SystemExit("FAIL: default ServiceAccount unexpectedly reached echo through kube-pep")
except urllib.error.URLError as e:
    assert isinstance(e.reason, (ConnectionRefusedError, ConnectionResetError)), f"unexpected error: {e!r}"
    print("PASS [defense] unauthorized default ServiceAccount blocked by kube-pep:", e.reason)
PY
k -n "${NS}" delete sandbox wrong-sa-agent --ignore-not-found --wait=true >/dev/null 2>&1 || true

echo "=== 11. Verify Sandbox suspend/resume reclaims and recreates ResourceClaim ==="
SANDBOX_CLAIMS="$(k -n "${NS}" get pod coding-agent -o jsonpath='{.status.resourceClaimStatuses[*].resourceClaimName}')"
if [ -z "${SANDBOX_CLAIMS}" ]; then
  echo "FAIL: expected Pod coding-agent to have an allocated ResourceClaim before suspend" >&2
  exit 1
fi
k -n "${NS}" patch sandbox coding-agent --type=merge -p '{"spec":{"operatingMode":"Suspended"}}'
k -n "${NS}" wait --for=delete pod/coding-agent --timeout=60s
for claim in ${SANDBOX_CLAIMS}; do
  gone="false"
  for _ in $(seq 1 20); do
    out="$(k -n "${NS}" get resourceclaim "${claim}" --ignore-not-found -o name)"
    if [ -z "${out}" ]; then
      gone="true"
      break
    fi
    sleep 0.5
  done
  if [ "${gone}" != "true" ]; then
    echo "FAIL: ResourceClaim ${claim} still exists after Sandbox coding-agent was suspended" >&2
    exit 1
  fi
done
echo "PASS Sandbox suspend released Pod-owned ResourceClaim (${SANDBOX_CLAIMS})"

k -n "${NS}" patch sandbox coding-agent --type=merge -p '{"spec":{"operatingMode":"Running"}}'
k -n "${NS}" wait --for=condition=Ready sandbox/coding-agent --timeout=90s
verify_sandbox_pod "coding-agent" "sandbox-resumed"

echo "=== 12. Verify SandboxTemplate + SandboxWarmPool + SandboxClaim adoption and managed deny-all NetworkPolicy ==="
python3 - "${MANIFESTS_DIR}/04-warmpool.yaml" "${WORK_DIR}/warmpool-only.yaml" "${WORK_DIR}/claim-only.yaml" <<'PY'
import re, sys
docs = [d.strip() for d in re.split(r"(?m)^---\s*$", open(sys.argv[1]).read()) if d.strip()]
warm, claim = [], []
for d in docs:
    if re.search(r"(?m)^kind:\s*SandboxClaim\s*$", d):
        claim.append(d)
    else:
        warm.append(d)
open(sys.argv[2], "w").write("\n---\n".join(warm) + "\n")
open(sys.argv[3], "w").write("\n---\n".join(claim) + "\n")
PY
k apply -f "${WORK_DIR}/warmpool-only.yaml"
for _ in $(seq 1 90); do
  READY_REPLICAS="$(k -n "${NS}" get sandboxwarmpool agent-pool -o jsonpath='{.status.readyReplicas}' 2>/dev/null || true)"
  if [ "${READY_REPLICAS:-0}" -ge 2 ]; then
    break
  fi
  sleep 1
done
READY_REPLICAS="$(k -n "${NS}" get sandboxwarmpool agent-pool -o jsonpath='{.status.readyReplicas}' 2>/dev/null || true)"
if [ "${READY_REPLICAS:-0}" -lt 2 ]; then
  echo "FAIL: SandboxWarmPool agent-pool did not reach 2 ready replicas (got ${READY_REPLICAS:-0})" >&2
  exit 1
fi

# Verify agent-sandbox reconciled the managed deny-all NetworkPolicy.
k -n "${NS}" get networkpolicy agent-template-network-policy -o json > "${WORK_DIR}/np.json"
python3 - "${WORK_DIR}/np.json" <<'PY'
import json, sys
with open(sys.argv[1]) as f:
    np = json.load(f)
spec = np["spec"]
assert sorted(spec.get("policyTypes", [])) == ["Egress", "Ingress"], f"unexpected policyTypes: {spec}"
assert not spec.get("ingress"), f"expected empty ingress rules, got: {spec.get('ingress')}"
assert not spec.get("egress"), f"expected empty egress rules, got: {spec.get('egress')}"
print("PASS verified managed deny-all NetworkPolicy agent-template-network-policy")
PY

POOL_SELECTOR="$(k -n "${NS}" get sandboxwarmpool agent-pool -o jsonpath='{.status.selector}')"
if [ -z "${POOL_SELECTOR}" ]; then
  echo "FAIL: SandboxWarmPool agent-pool did not populate status.selector" >&2
  exit 1
fi
WARM_CANDIDATES="$(k -n "${NS}" get sandboxes -l "${POOL_SELECTOR}" -o jsonpath='{.items[*].metadata.name}')"
k apply -f "${WORK_DIR}/claim-only.yaml"
k -n "${NS}" wait --for=condition=Ready sandboxclaim/coding-session --timeout=120s
CLAIMED_SANDBOX="$(k -n "${NS}" get sandboxclaim coding-session -o jsonpath='{.status.sandbox.name}')"
if [[ " ${WARM_CANDIDATES} " != *" ${CLAIMED_SANDBOX} "* ]]; then
  echo "FAIL: SandboxClaim adopted '${CLAIMED_SANDBOX}', expected one of warm candidates: ${WARM_CANDIDATES}" >&2
  exit 1
fi
LAUNCH_TYPE="$(k -n "${NS}" get sandbox "${CLAIMED_SANDBOX}" -o jsonpath='{.metadata.labels.agents\.x-k8s\.io/launch-type}')"
if [ "${LAUNCH_TYPE}" != "warm" ]; then
  echo "FAIL: expected Sandbox ${CLAIMED_SANDBOX} label agents.x-k8s.io/launch-type=warm, got '${LAUNCH_TYPE}'" >&2
  exit 1
fi
echo "SandboxClaim coding-session adopted warm Sandbox=${CLAIMED_SANDBOX}"
verify_sandbox_pod "${CLAIMED_SANDBOX}" "warmpool-claim"

echo "=== 13. Verify kube-pep JSONL audit log (attested principal/SA, h2 TCP/UDP, denials, zero local-block leaks) ==="
k -n "${PEP_NS}" logs deploy/kube-pep > "${WORK_DIR}/pep.log"
python3 - "${NS}" "${ECHO_IP}" "${PEP_IP}" "${K8S_API_IP}" "${WORK_DIR}/pep.log" <<'PY'
import json, sys
ns, echo_ip, pep_ip, k8s_api_ip, log_path = sys.argv[1:6]
with open(log_path) as f:
    records = [json.loads(ln) for ln in f if ln.strip().startswith("{")]

tcp_allows = [
    r for r in records
    if r.get("decision") == "allow"
    and r.get("transport") == "tcp"
    and r.get("peer") == "kube-net-driver-demo-client"
    and r.get("wire") == "h2"
    and str(r.get("principal", "")).startswith(f"k8s://{ns}/coding-agent/")
    and 'sa="coding-agent"' in str(r.get("attributes", ""))
]
udp_allows = [
    r for r in records
    if r.get("decision") == "allow"
    and r.get("transport") == "udp"
    and r.get("peer") == "kube-net-driver-demo-client"
    and r.get("wire") == "h2"
    and str(r.get("principal", "")).startswith(f"k8s://{ns}/coding-agent/")
]
blocked_ext = [
    r for r in records
    if r.get("decision") == "block"
    and r.get("destination") == "blocked.example:443"
    and r.get("reason") == "not-on-allowlist"
]
blocked_k8s = [
    r for r in records
    if r.get("decision") == "block"
    and r.get("destination") == "kubernetes.default.svc.cluster.local:443"
    and r.get("reason") == "not-on-allowlist"
]
blocked_sa = [
    r for r in records
    if r.get("decision") == "block"
    and r.get("reason") == "service-account-not-allowed"
    and str(r.get("principal", "")).startswith(f"k8s://{ns}/default/")
]
forbidden_local_ips = ("198.18.9.9", echo_ip, pep_ip, k8s_api_ip, "169.254.169.254")
leaks = [
    r for r in records
    if any(ip in str(r.get("destination", "")) for ip in forbidden_local_ips)
]

assert len(tcp_allows) >= 3, f"expected >= 3 attested TCP allow records, got {len(tcp_allows)}"
assert len(udp_allows) >= 3, f"expected >= 3 attested UDP allow records, got {len(udp_allows)}"
assert len(blocked_ext) >= 3, f"missing blocked.example:443 block records: {len(blocked_ext)}"
assert len(blocked_k8s) >= 3, f"missing kubernetes.default.svc.cluster.local:443 block records: {len(blocked_k8s)}"
assert blocked_sa, f"missing service-account-not-allowed block for default SA: {records}"
assert not leaks, f"unmapped synthetic or literal IP leaked to PEP: {leaks}"

print(
    f"PASS kube-pep audit: {len(tcp_allows)} TCP allow(s), {len(udp_allows)} UDP allow(s), "
    f"{len(blocked_ext)} external block(s), {len(blocked_k8s)} k8s-api block(s), "
    f"{len(blocked_sa)} wrong-SA block(s), 0 literal/synthetic IP leaks"
)
PY

echo "=== ALL AGENT-SANDBOX + DRA.AGENTS.NET DEMO & DEFENSE CHECKS PASSED ==="
