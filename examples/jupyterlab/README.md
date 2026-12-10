# JupyterLab on Agent-Sandbox

This directory also contains a variant that adds a companion analytics tool.
See [Variant: JupyterLab with a companion analytics tool](#variant-jupyterlab-with-a-companion-analytics-tool).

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

This guide deploys everything into the `default` namespace. A command in this
guide that has no namespace flag expects `default` to be the namespace of your
current `kubectl` context.

## Project Structure

```
.
├── README.md                    # This file
├── ../../README.md              # Agent-sandbox installation guide
├── jupyterlab.yaml              # The JupyterLab Sandbox
├── jupyterlab-base-path.yaml    # Variant served under the sandbox-router path prefix
├── verify_base_path.py          # Checks for the path-prefix variant
├── experiment.md                # Walkthrough for files/experiment.ipynb
├── analytics-tool/              # Variant with a companion analytics tool
├── imgs/                        # Images that this README shows
└── files/                       # Contents of the jupyter-init-files ConfigMap
    ├── download_models.py       # Script to download HuggingFace models
    ├── experiment.ipynb         # Notebook demonstrating complete ML workflow
    ├── requirements.txt         # Python dependencies
    └── welcome.ipynb            # Sample notebook
```

## Installation

The Sandbox's init container reads its scripts, requirements, and notebooks
from the `jupyter-init-files` ConfigMap. The files under `files/` are the only
copy of that content, so you create the ConfigMap from them.

1. **Create the ConfigMap from files:**

    ```bash
    kubectl create configmap jupyter-init-files \
      --from-file=files/download_models.py \
      --from-file=files/requirements.txt \
      --from-file=files/welcome.ipynb \
      --from-file=files/experiment.ipynb \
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
# "--- Downloading Qwen/Qwen3-Embedding-0.6B ---"
# "Successfully cached Qwen/Qwen3-Embedding-0.6B"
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
- Open http://localhost:8888/lab/tree/welcome.ipynb
- Or click `welcome.ipynb` in the JupyterLab file browser

The init container also copies `experiment.ipynb`, which `experiment.md` in
this directory walks through.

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

## Variant: JupyterLab with a companion analytics tool

This variant adds a second Sandbox next to JupyterLab. The second Sandbox runs
the analytics tool in `analytics-tool/`, a FastAPI server that executes shell
commands and Python code. A notebook in JupyterLab gives a LangChain agent a
tool that sends the code the model writes to that server, so the generated code
runs in the analytics tool Sandbox and not in the JupyterLab Pod.

The variant uses `jupyterlab.yaml` unchanged. It differs from the base example
only in the ConfigMap, which carries `analytics-tool/analytics.ipynb` and
`analytics-tool/notebook-requirements.txt`. That file lists the packages the
notebook imports and the packages the base init script needs.

| File in `analytics-tool/` | Purpose |
| --- | --- |
| `main.py`, `test_main.py` | The analytics tool server and its unit tests |
| `Dockerfile`, `requirements.in`, `requirements.txt`, `cloudbuild.yaml` | The image build for the server |
| `sandbox-python.yaml`, `analytics-svc.yaml` | The analytics tool Sandbox and the Service in front of it |
| `analytics.ipynb`, `notebook-requirements.txt` | The notebook and the packages it needs in JupyterLab |

### Prerequisites

- A running **GKE** cluster (**Standard** or **Autopilot**) with agent-sandbox
  installed, and `kubectl` access to it.
- The `gcloud` CLI. The steps build the image with Cloud Build and push it to
  Artifact Registry.
- A Google AI API key for the notebook's `ChatGoogleGenerativeAI` model.

### Deploy the analytics tool

Set `PROJECT_ID` to your Google Cloud project and change to the tool's
directory:

```bash
export PROJECT_ID="<your-project-id>"
cd analytics-tool
```

Create a repository in Artifact Registry:

```bash
gcloud artifacts repositories create analytics \
    --project=${PROJECT_ID} \
    --repository-format=docker \
    --location=us \
    --description="Analytics Repo"
```

Build and push the Docker image. `cloudbuild.yaml` tags it
`us-docker.pkg.dev/$PROJECT_ID/analytics/analytics-tool:1.0.0`:

```bash
gcloud builds submit --project=${PROJECT_ID} .
```

After the build completes, replace `$PROJECT_ID` in `sandbox-python.yaml` with
your project ID. Then apply the Sandbox and its Service, and return to the
example directory:

```bash
kubectl apply -f sandbox-python.yaml -n default
kubectl apply -f analytics-svc.yaml
cd ..
```

The Service is named `python-sandbox-service` and lives in the `default`
namespace, which is where the notebook looks for it.

### Deploy JupyterLab with the analytics notebook

The variant reuses the Sandbox name `jupyterlab-sandbox` and the ConfigMap name
`jupyter-init-files`. If you deployed the base example, run "Delete Everything"
under [Cleanup](#cleanup) first. On a workspace that it has already
initialized, the init container skips the whole setup. It then installs no
packages and does not copy `analytics.ipynb` into the workspace.

If you ran "Keep Data, Remove Deployment" earlier, the Pod and the workspace PVC
of the base example still exist without a Sandbox. Delete them as well:

```bash
kubectl delete pod jupyterlab-sandbox -n default --ignore-not-found
kubectl delete pvc workspace-jupyterlab-sandbox -n default --ignore-not-found
```

Create the ConfigMap with the analytics notebook and its requirements, then
apply the same manifest as the base example:

```bash
kubectl create configmap jupyter-init-files \
  --from-file=files/download_models.py \
  --from-file=requirements.txt=analytics-tool/notebook-requirements.txt \
  --from-file=analytics-tool/analytics.ipynb \
  --namespace=default

kubectl apply -f jupyterlab.yaml
```

Wait for the Sandbox as described in [Verify Installation](#verify-installation).
Then port-forward JupyterLab:

```bash
kubectl port-forward "pod/jupyterlab-sandbox" 8888:8888 -n default
```

Open <http://127.0.0.1:8888/lab/tree/analytics.ipynb>.

### Run the notebook

The notebook has three parts:

- **Download the data** downloads a Kaggle shopping dataset into JupyterLab so
  you can inspect it.
- **Data Uploading** calls the tool's `/execute` endpoint to download the same
  dataset into the tool Sandbox's `/my-data` volume.
- **Data analytics** defines the `analyze_movies` function with the LangChain
  `tool` decorator and runs an agent with it. The function's docstring tells
  the model how to return a plot. The function posts the generated code to the
  tool's `/execute-python` endpoint.

Before you run the **Data analytics** cell, set `GOOGLE_API_KEY` in that cell
to your API key.

The cell sends this query to the agent:

```log
Load /my-data/shopping_behavior_updated.csv. This data has 'Purchase Amount (USD)' column. Create a bar chart showing a sum of 'Purchase Amount (USD)' per column 'Location'.
```

The agent generates code and the tool runs it in the analytics tool Sandbox.
For example, the code might look like this:

```python
import pandas as pd
import matplotlib.pyplot as plt
import io
import base64

# Load the data
df = pd.read_csv('/my-data/shopping_behavior_updated.csv')

# Group by 'Location' and sum 'Purchase Amount (USD)'
purchase_amount_by_location = df.groupby('Location')['Purchase Amount (USD)'].sum()

# Create a bar chart
plt.figure(figsize=(10, 6))
purchase_amount_by_location.plot(kind='bar')
plt.title('Total Purchase Amount (USD) by Location')
plt.xlabel('Location')
plt.ylabel('Total Purchase Amount (USD)')
plt.xticks(rotation=45, ha='right')
plt.tight_layout()

# Save to buffer
buf = io.BytesIO()
plt.savefig(buf, format='png')
buf.seek(0)
img_str = base64.b64encode(buf.read()).decode('utf-8')
print(f"<IMG>{img_str}</IMG>")
```

The code ends by printing the plot as a base64 string inside `<IMG>` tags. The
`analyze_movies` function extracts that string with a regular expression,
decodes it, and displays the image in the notebook.

![Analytics output showing a bar chart of purchase amounts by location](https://raw.githubusercontent.com/kubernetes-sigs/agent-sandbox/main/examples/jupyterlab/imgs/analytics-output.png)

### Notes

- The analytics tool runs any Python code it receives and has no
  authentication. Any Pod that can reach the Service can use it, so do not
  expose the Service outside the cluster as written.
- The `/execute` endpoint accepts only the commands in `ALLOWED_COMMANDS` in
  `main.py`.
- `jupyterlab.yaml` still runs `files/download_models.py`, so the init
  container downloads the two base example models although this notebook does
  not use them.

### Clean up the variant

```bash
kubectl delete sandbox sandbox-python-example -n default
kubectl delete service python-sandbox-service -n default
kubectl delete sandbox jupyterlab-sandbox -n default
kubectl delete configmap jupyter-init-files -n default

gcloud artifacts repositories delete analytics \
    --project=${PROJECT_ID} \
    --location=us
```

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

The commands in this section recreate the ConfigMap for the base example. The
analytics variant builds its ConfigMap from other files. Its package list is
`analytics-tool/notebook-requirements.txt`, and `analytics.ipynb` is not in
`files/`. For that variant, delete the ConfigMap and rerun the
`kubectl create configmap` command from
[Deploy JupyterLab with the analytics notebook](#deploy-jupyterlab-with-the-analytics-notebook)
with your changes. Then force re-init as shown below. The init container keeps a
notebook that already exists in the workspace, so delete `analytics.ipynb` from
the workspace first if you changed it.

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
# Recreate the ConfigMap
kubectl delete configmap jupyter-init-files
kubectl create configmap jupyter-init-files \
  --from-file=files/download_models.py \
  --from-file=files/requirements.txt \
  --from-file=files/welcome.ipynb \
  --from-file=files/experiment.ipynb

# Force re-init
kubectl exec jupyterlab-sandbox -- rm /home/jovyan/.initialized
kubectl delete pod jupyterlab-sandbox
```

### Add More Models

Edit `files/download_models.py`:

```python
model_names = [
    "Qwen/Qwen3-Embedding-0.6B",
    "distilbert/distilbert-base-uncased-finetuned-sst-2-english",
    "meta-llama/Llama-3.2-1B-Instruct",                          # Add more
]
```

Then recreate ConfigMap and force re-init (same steps as above).

### Add More Notebooks

Add `.ipynb` files to the `files/` directory. The init container copies every
notebook in the ConfigMap into the workspace, and it keeps a notebook that
already exists there. To replace a notebook in the workspace with the ConfigMap
copy, delete it from the workspace before you force re-init. Recreate the
ConfigMap with all files:

```bash
kubectl delete configmap jupyter-init-files --namespace=default
kubectl create configmap jupyter-init-files \
  --from-file=files/ \
  --namespace=default
```

Then force re-init:

```bash
kubectl exec jupyterlab-sandbox --namespace=default -- rm /home/jovyan/.initialized
kubectl delete pod jupyterlab-sandbox --namespace=default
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
kubectl delete sandbox jupyterlab-sandbox --namespace=default

# Delete ConfigMap (and the Secret, only if you created the optional one)
kubectl delete configmap jupyter-init-files --namespace=default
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