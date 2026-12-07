# Browser previews on Kind

This local example builds the modified controller and router from this checkout,
runs two Sandbox applications, and confirms routing through the same public
HTTPS endpoint. It uses a private directory for the kubeconfig, certificate keys
and preview tokens. The Kind cluster and local images have their own names.

## Run the example

The host needs Docker, Kind, kubectl 1.36, Go, OpenSSL, Node.js, npm and a local
Chrome or Chromium executable. The script defaults to Google Chrome on macOS.
Set PREVIEW_CHROME to another Chromium executable if needed. It binds
the router to localhost on port 18443 by default. Set PREVIEW_LAB_PORT if
that port is already in use. The default Kind node image is Kubernetes v1.36.1.

```sh
export PREVIEW_LAB_DIR="$(mktemp -d)"
export PREVIEW_KIND_CLUSTER="sandbox-preview-2471-$(date +%s)"
bash examples/sandbox-preview/verify.sh
```

The script installs the Sandbox CRD, controller, and the preview ownership
admission policy. It applies the [preview deployment overlay](../../sandbox-router/examples/preview/)
with a locally built router image and applies the opt-in Sandbox ingress policy.
It then port-forwards the Service's HTTPS port.
The overlay grants the router read access to Pods and Sandboxes in the preview
namespace and permission to read that Namespace object. The script installs a
wildcard frontend certificate and a separate CA for Pod identities.
After each Pod starts, the script reads its UID and places a certificate
for that UID in the mounted Secret. An operator or platform issuer would
handle that provisioning in deployment.

Curl verifies the frontend certificate against the lab CA. Chromium uses
an isolated browser profile, a per-process hostname mapping to localhost,
and the frontend public key pin.

## What the script checks

- The preview router can read Pods in the preview namespace. Pod reads in other
  namespaces and cluster-wide Pod watches are denied.
- Separate HTTPS URLs, root-relative JavaScript assets, WebSocket messages,
  and host-only session cookies for two Sandboxes.
- Browser cross-origin read isolation, refusal of a credential for the other
  Sandbox, and refusal of a credential for a different port.
- Stable URL and an existing browser session after the backing Pod is replaced
  and receives a new certificate.
- An old URL stops serving when its Sandbox is deleted. A same-name Sandbox
  gets a new UID and the old credential cannot authorize it.

## Clean up the example

```sh
kind delete cluster --name "$PREVIEW_KIND_CLUSTER" --kubeconfig "$PREVIEW_LAB_DIR/kubeconfig"
```

Remove the private run directory when you are finished with its certificates,
tokens and browser session.
