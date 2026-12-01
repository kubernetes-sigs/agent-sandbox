# JupyterLab on Agent-Sandbox

## Prerequisites

Clone the repository:
```bash
git clone https://github.com/kubernetes-sigs/agent-sandbox.git
cd agent-sandbox/examples/jupyterlab
```

**You must have agent-sandbox already installed on your cluster.** Follow the installation guide:

**[Agent-Sandbox Installation Guide](../../README.md)**

Make sure the agent-sandbox controller is running before proceeding:

```bash
kubectl get pods -n agent-sandbox-system
# Should show agent-sandbox-controller-* in Running state
```

## Project Structure

```
.
├── README.md                    # This file
├── ../../README.md              # Agent-sandbox installation guide
├── jupyterlab.yaml              # Modular deployment (Secret + Sandbox only)
├── jupyterlab-full.yaml         # All-in-one deployment (+ ConfigMap with file contents)
├── jupyterlab-base-path.yaml    # Variant served under the sandbox-router path prefix
├── verify_base_path.py          # Checks for the path-prefix variant
└── files/
    ├── download_models.py       # Script to download HuggingFace models
    ├── experiment.ipynb         # Notebook demonstrating complete ML workflow
    ├── requirements.txt         # Python dependencies
    └── welcome.ipynb            # Sample notebook
```

## Installation Methods

Choose one of two deployment methods:

### Method A: All-in-One Deployment

Use `jupyterlab-full.yaml` which contains everything in a single file.

**Steps:**

1. **Deploy everything:**

    ```bash
    kubectl apply -f jupyterlab-full.yaml
    ```

2. **Skip to "Verify Installation" section below.**


### Method B: Modular Deployment

Use `jupyterlab.yaml` + create ConfigMap from files. This keeps YAML clean.

**Steps:**

1. **Create the ConfigMap from files:**

    ```bash
    kubectl create configmap jupyter-init-files \
      --from-file=files/download_models.py \
      --from-file=files/requirements.txt \
      --from-file=files/welcome.ipynb \
      --namespace=default
    ```

    Verify the ConfigMap was created:

    ```bash
    kubectl get configmap jupyter-init-files -o yaml
    ```

2. **Deploy the Sandbox:**

    ```bash
    kubectl apply -f jupyterlab.yaml
    ```

    ---

## Verify Installation

### 1. Monitor Initialization

The init container will download packages and models on first run (~5-10 minutes):

```bash
# Watch pod creation
kubectl get pods -l sandbox=jupyterlab -w

# Check init container logs
kubectl logs -f jupyterlab-sandbox -c setup-environment

# You should see:
# "Installing Python dependencies to persistent storage..."
# "Downloading models to persistent storage..."
# "Initialization complete!"
```

### 2. Check Main Container

Once init completes, verify JupyterLab started:

```bash
# Check main container logs
kubectl logs -f jupyterlab-sandbox -c jupyterlab

# Look for: "Jupyter Server ... is running at http://0.0.0.0:8888"
```

### 3. Verify Pod is Running

```bash
kubectl get sandbox jupyterlab-sandbox
kubectl get pod jupyterlab-sandbox

# Both should show Running status
```

## Access JupyterLab

### Port Forward to Local Machine

```bash
kubectl port-forward --address 0.0.0.0 pod/jupyterlab-sandbox 8888:8888
```

**Access in browser:**
- Local: http://localhost:8888

**Navigate to the welcome notebook:**
- Open http://localhost:8888/lab/tree/work/welcome.ipynb
- Or click `welcome.ipynb` in the JupyterLab file browser

**No password required** (authentication disabled for sandbox use).

## Variant: JupyterLab under a browser path prefix

`jupyterlab-base-path.yaml` is a separate, smaller Sandbox named
`jupyterlab-base-path`. It has no init container, ConfigMap, or PVC, so you can
apply it without the installation steps above. It serves JupyterLab through the
sandbox-router at a browser-safe path:

```text
/sandboxes/<namespace>/<sandbox-id>/<port>/...
```

It shows the contract that
[#1109](https://github.com/kubernetes-sigs/agent-sandbox/issues/1109) asks for:
the sandbox identity stays in the browser-visible path, and nothing in the
browser needs a wildcard host or custom headers.

### How it works

The router runs with two flags:

- `--path-routing-prefix=/sandboxes` lets a request address a sandbox by path.
- `--path-routing-preserve-prefix` forwards the full path to the sandbox
  instead of stripping the prefix.

The manifest (`jupyterlab-base-path.yaml`) starts JupyterLab with
`--ServerApp.base_url` set to the same prefix. JupyterLab then emits prefixed
redirects, `Set-Cookie` paths, asset URLs, kernelspec URLs and kernel
WebSockets on its own, so the router does not rewrite response bodies.

Without `--path-routing-preserve-prefix`, the router strips the prefix and
rewrites upstream `Location` and `Set-Cookie` paths under it. That mode is for
apps that have no base-path setting.

### Run it

Requires a cluster with the agent-sandbox controller and the sandbox-router
built from this repo (`sandbox-router/`).

The router must run with the path-routing flags. Add these to the container
`args` in `sandbox-router/deploy/deployment.yaml` (the manifest there ships
without them, so header-only behavior is unchanged for everyone else):

```yaml
        args:
        # ...existing args...
        - --path-routing-prefix=/sandboxes
        - --path-routing-preserve-prefix
```

Editing the file does not change a router that is already running. Apply the
change the same way you deployed the router. For the base manifests, run
`kubectl apply -k sandbox-router/deploy/` from the repository root. If you
deployed the router from an overlay or from the router's own chart in
`sandbox-router/helm`, set the two flags there instead, because the base
command replaces your Deployment's settings. The chart takes them as
`router.pathRoutingPrefix` and `router.extraArgs`.

The commands below use the `agent-sandbox-system` namespace and the
`sandbox-router-svc` Service, which is what the base manifests deploy. The
chart deploys the router into the Helm release namespace unless you set
`namespace.name`, and it names the Service after `service.name` when you set
it. If your router differs, use your namespace and Service name in the
`kubectl rollout status` and `kubectl port-forward` commands.

Then wait for the new router Pods:

```bash
kubectl rollout status deployment/sandbox-router -n agent-sandbox-system
```

`verify_base_path.py` uses the `websocket-client` Python package for its
kernel WebSocket check. Install it with `pip install websocket-client`.

Then, from this directory:

```bash
kubectl apply -f jupyterlab-base-path.yaml
kubectl wait --for=condition=Ready sandbox/jupyterlab-base-path -n default --timeout=300s

# The base manifests name the router Service sandbox-router-svc and put it in
# the agent-sandbox-system namespace (sandbox-router/deploy/service.yaml).
kubectl port-forward svc/sandbox-router-svc 8080:8080 -n agent-sandbox-system &

# Run the same contract checks against the router.
BASE_URL=http://127.0.0.1:8080 \
PREFIX=/sandboxes/default/jupyterlab-base-path/8888 \
  python3 verify_base_path.py
```

`verify_base_path.py` checks that:

- the app is not reachable without the prefix,
- a prefix without a trailing slash redirects to a prefixed `Location`,
- the lab page and its assets are under the prefix,
- kernelspec resource URLs are under the prefix,
- cookies are scoped to the prefix,
- a kernel starts over REST and executes code over a WebSocket under the prefix.

While the port-forward runs, the browser reaches JupyterLab at
<http://127.0.0.1:8080/sandboxes/default/jupyterlab-base-path/8888/lab>.

### Notes

- Authentication is disabled (`--ServerApp.token=''`) to keep the demo short.
  Do not expose this sandbox outside the cluster as written.
- The router manifests in `sandbox-router/deploy/` leave the router at its
  default `--authz-mode=allow-all`, which accepts requests without credentials.
  Anyone who can reach the router can therefore reach this JupyterLab server.
- Keep `--path-routing-preserve-prefix` on for this example. In the default
  mode the router strips the prefix, so JupyterLab receives paths that do not
  match its `base_url` and requests fail.
- The XSRF check stays on. With `base_url` set, the `_xsrf` cookie is scoped to
  the sandbox prefix instead of `Path=/`, so sandboxes do not collide.
- `base_url` is built from the Pod's namespace and name through the Downward
  API, so it matches the route the router uses without hardcoding either value.
- Delete the variant with `kubectl delete sandbox jupyterlab-base-path -n default`.

## What Gets Deployed

### Resources

1. **ConfigMap** (`jupyter-init-files`): Contains Python scripts and notebooks
2. **Sandbox** (`jupyterlab-sandbox`): Creates the JupyterLab environment with:
   - Init container: Downloads models and installs dependencies
   - Main container: Runs JupyterLab server
   - PVC: 20Gi persistent storage

## Optional: Gated or Private Models

The default models are public, so no HuggingFace token is needed and the
manifests do not reference one. If you add a gated or private model (see "Add
More Models"), give the init container a token. Do not give it to the
JupyterLab container, because notebook code can read that container's
environment.

1. Create the Secret (get a token from <https://huggingface.co/settings/tokens>):

    ```bash
    kubectl create secret generic jupyter-hf-token \
      --from-literal=token="<your-hf-token>" \
      --namespace=default
    ```

2. In the manifest, add this to the `env` list of the `setup-environment` init
   container only:

    ```yaml
    - name: HF_TOKEN
      valueFrom:
        secretKeyRef:
          name: jupyter-hf-token
          key: token
    ```

3. Apply the manifest again and force re-init (see "Add More Python Packages").

## Customization

### Add More Python Packages

Edit `files/requirements.txt`:

```
transformers>=4.51.0
torch
huggingface_hub
ipywidgets
pandas>=2.0.0        # Add your packages
scikit-learn
matplotlib
```

Then recreate the ConfigMap and force re-initialization:

```bash
# Method A (all-in-one): Edit jupyterlab-full.yaml and reapply
kubectl apply -f jupyterlab-full.yaml

# Method B (modular): Recreate ConfigMap
kubectl delete configmap jupyter-init-files
kubectl create configmap jupyter-init-files \
  --from-file=files/download_models.py \
  --from-file=files/requirements.txt \
  --from-file=files/welcome.ipynb

# Force re-init for both methods
kubectl exec jupyterlab-sandbox -- rm /home/jovyan/.initialized
kubectl delete pod jupyterlab-sandbox
```

### Add More Models

Edit `files/download_models.py`:

```python
model_names = [
    "Qwen/Qwen3-Embedding-0.6B",
    "distilbert-base-uncased-finetuned-sst-2-english",
    "meta-llama/Llama-3.2-1B-Instruct",                          # Add more
]
```

Then recreate ConfigMap and force re-init (same steps as above).

### Add More Notebooks

Add `.ipynb` files to the `files/` directory, then:

```bash
# Recreate ConfigMap with all files
kubectl delete configmap jupyter-init-files
kubectl create configmap jupyter-init-files \
  --from-file=files/ \
  --namespace=default

# Update init script to copy all notebooks
# Edit jupyterlab.yaml or jupyterlab-full.yaml:
# Change: cp /config/welcome.ipynb /home/jovyan/work/welcome.ipynb
# To:     cp /config/*.ipynb /home/jovyan/work/

# Reapply and restart
kubectl apply -f jupyterlab.yaml
kubectl delete pod jupyterlab-sandbox
```

### Change Storage Size

Modify `volumeClaimTemplates` in the Sandbox spec:

```yaml
volumeClaimTemplates:
  - metadata:
      name: workspace
    spec:
      resources:
        requests:
          storage: 50Gi  # Increase for large datasets
```

**Note:** You must delete the existing Sandbox and PVC to change storage size:

```bash
kubectl delete sandbox jupyterlab-sandbox
kubectl delete pvc workspace-jupyterlab-sandbox
kubectl apply -f jupyterlab.yaml
```

## Troubleshooting

### Init Container Fails

**Check init logs:**

```bash
kubectl logs jupyterlab-sandbox -c setup-environment
```

**Common issues:**

1. **Invalid HuggingFace token** - 401 Unauthorized errors (only if you added the optional token)
   - Solution: Verify your token at <https://huggingface.co/settings/tokens>
   - Update the secret:

     ```bash
     kubectl delete secret jupyter-hf-token
     kubectl create secret generic jupyter-hf-token \
       --from-literal=token="your_new_token_here" \
       --namespace=default
     ```

2. **Out of disk space** - Ephemeral storage exceeded
   - This shouldn't happen with current config (everything uses PVC)
   - Check PVC is mounted: `kubectl describe pod jupyterlab-sandbox | grep Volumes`

3. **Model download timeout** - Network issues or large model
   - Check init logs for specific error
   - Try with a smaller model first

### JupyterLab Not Starting

**Check main container logs:**

```bash
kubectl logs jupyterlab-sandbox -c jupyterlab
```

**Common issues:**

1. **Port already in use** - Unlikely in fresh pod
   - Verify with: `kubectl exec jupyterlab-sandbox -- netstat -tuln | grep 8888`

2. **Python packages not found** - Init failed or was skipped
   - Check if packages exist: `kubectl exec jupyterlab-sandbox -- ls /home/jovyan/.local/lib/python3.12/site-packages`
   - Force re-init: `kubectl exec jupyterlab-sandbox -- rm /home/jovyan/.initialized && kubectl delete pod jupyterlab-sandbox`

## Cleanup

### Delete Everything

```bash
# Delete Sandbox (also deletes pod and PVC)
kubectl delete sandbox jupyterlab-sandbox

# Delete ConfigMap (and the Secret, only if you created the optional one)
kubectl delete configmap jupyter-init-files
kubectl delete secret jupyter-hf-token --namespace=default --ignore-not-found
```

### Keep Data, Remove Deployment

```bash
# Delete just the Sandbox (keeps PVC)
kubectl delete sandbox jupyterlab-sandbox --cascade=orphan

# PVC remains - you can reattach it later
kubectl get pvc workspace-jupyterlab-sandbox
```

## Additional Resources

- [Agent-Sandbox GitHub](https://github.com/kubernetes-sigs/agent-sandbox)
- [JupyterLab Documentation](https://jupyterlab.readthedocs.io/)
- [HuggingFace Tokens](https://huggingface.co/settings/tokens)
- [Kubernetes Sandboxes](https://kubernetes.io/docs/concepts/workloads/pods/sandboxes/)