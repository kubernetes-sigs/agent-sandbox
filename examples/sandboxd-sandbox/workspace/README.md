# Initialize a persistent workspace on a warm sandboxd Pod

A trusted client can give each session different files and a process environment
without replacing the prewarmed Pod. This example loads a JSON configuration
and a binary asset, then runs a process with its own `AGENT_PROFILE`.
The process checks the file digests and the client checks the profile. The
optional recovery check replaces the Pod and runs the same checks without
uploading either file again.

## What binds at claim time

The template gives every warm Sandbox its own 1 GiB PVC at `/workspace`.
The client picks the **contents** after it claims a Sandbox. It creates
`config.json` and `asset.bin` with `WithCreateOnly` and passes the profile
with `WithEnv` on each command. The Pod environment stays unchanged. The
client checks the launch type, ownership and volume binding before uploading.
If the pool has no ready member, the controller can create a cold Sandbox.
The example rejects that fallback and cleans up the claim.

Omit `SandboxClaim.spec.env` and `spec.volumeClaimTemplates`. They trigger
cold starts, and this template disallows both overrides. The controller
replenishes the pool after adoption, so budget for one PVC per warm **and**
claimed Sandbox, plus any volumes still terminating.

Use this pattern for a per-session copy of small user assets. It cannot attach
an existing user PVC or NFS directory to a running Pod, synchronize changes
back to the source, or preserve a workspace for the next claim. A persistent
mount survives Pod replacement within the same Sandbox. Deleting the Sandbox
normally deletes its PVC. Check the StorageClass reclaim policy for the
underlying volume.

## Run the example

Use a disposable cluster with the extension controllers enabled, a default
dynamic StorageClass and a trusted kubeconfig. The volume must allow UID or
group 1000 to write, create hard links, change file modes and sync files.
The template uses a single Debian-based sandboxd container with Bash and
coreutils. Use an image that supports conditional writes and process
environment overrides. Pin a tested image digest for your deployment.

Run these commands from the repository root with a fresh namespace. The
client needs permission to manage its claims, read Sandboxes, Pods and PVCs,
and port-forward to Pods. The recovery check also needs to patch Sandboxes.

```sh
kubectl create namespace workspace-demo
kubectl label namespace workspace-demo pod-security.kubernetes.io/enforce=restricted
kubectl -n workspace-demo apply -f examples/sandboxd-sandbox/workspace/workspace.yaml
kubectl -n workspace-demo wait --for=jsonpath='{.status.readyReplicas}'=1 \
  sandboxwarmpool/sandboxd-workspace --timeout=180s

work=$(mktemp -d)
printf '{"language":"en"}\n' > "$work/settings.json"
printf 'example asset\n' > "$work/input.bin"
go run ./examples/sandboxd-sandbox/workspace \
  -profile demo-a -config "$work/settings.json" -asset "$work/input.bin" \
  -verify-recreation
```

The example accepts a JSON object up to 64 KiB and a regular asset file up
to 1 MiB. Use a non-secret profile of 1 to 64 ASCII letters, digits, hyphens
or underscores. The template reserves `unassigned` as the default value.

The first output line reports `connected` from the start of `CreateSandbox`
through SDK connection, including the Pod port-forward. The cumulative
`usable` time includes the Kubernetes checks, uploads and verification.
Kubernetes Ready alone does not mean that user data is ready. In an
application, wait for verification before handing the session to the user.

With `-verify-recreation`, the client calls `Suspend` and `Resume`. Look
for a **different Pod UID** and the **same PVC UID** on the second line.
The client also checks the claim, Sandbox and backing volume identities.
It supplies the profile again to the new process. Neither an existing
process nor its environment survives a restart.

The client closes the claim on success and on failure. A ten-minute shutdown
deadline covers client crashes. If a write fails, discard the session. The
two uploads are independent and a partial workspace is unusable. Wait for
the pool to refill before another run. When done, remove the dedicated
namespace and local inputs.

```sh
kubectl delete namespace workspace-demo
rm "$work/settings.json" "$work/input.bin"
rmdir "$work"
```

## Trust boundary

Run the client as a trusted operator. Choose local file paths yourself and
use non-sensitive sample data. Users must not have concurrent access to the
Pod during setup. The example trusts the controller, template, image and
provisioner to supply a fresh, private filesystem. The UID checks catch
misconfiguration and unexpected replacement. They do not authenticate users.

The Pod uses no service account token, privileged mount helper or host path.
The daemon listens on loopback and the client uses Pod port-forwarding.
Restrict port-forward and exec permissions to trusted callers. The template
also requests a deny-all NetworkPolicy. Enforcement depends on the cluster
network plugin. This example requires a runtime that supports port-forwarding.
