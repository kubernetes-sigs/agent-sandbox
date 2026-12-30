# Controller-Side Scoped-Token v2 Issuer

This overlay enables controller-side issuance of per-Sandbox scoped-token v2
credentials for `sandbox-router` (`--authz-mode=scoped-token` with Ed25519
verification keys).

## Delivery Channel and Security Model

- **Controller-managed `Secret` (not `Sandbox.status`)**: Each active Sandbox
  receives an owned `Opaque` Secret named `<sandbox-name>-router-token` (for
  names longer than 240 characters, truncated with `<name-hash>` to stay within
  Kubernetes' 253-character limit). Keeping bearer tokens out of
  `Sandbox.status` preserves RBAC separation between read-only Sandbox observers
  and credential consumers, and lets clusters apply Secret encryption at rest.
- **Least-privilege opt-in RBAC**: Secret permissions live in `rbac.yaml` here
  rather than `k8s/rbac.generated.yaml`, so deployments that do not enable the
  issuer never grant Secret access to the controller.
- **Scoped Secret informer cache**: When `--scoped-token-signing-key-file` is
  set, the manager restricts its Secret informer cache to
  `agents.x-k8s.io/credential-type=router-scoped-token`, so unrelated cluster
  Secrets are never cached.
- **Lifecycle**:
  - Unclaimed warm-pool Sandboxes (`agents.x-k8s.io/warm-pool-sandbox`) do not
    receive a token Secret until adopted by a `SandboxClaim`.
  - Active Sandboxes receive a sandbox-scoped v2 token bound to
    `(namespace, name, uid)` that is rotated automatically before expiry
    (`--scoped-token-renew-before`, default `10m` before the `1h` TTL) and
    capped to `spec.shutdownTime` when shorter than the TTL.
  - Suspended and expired Sandboxes delete their owned token Secret; deleting
    the Sandbox garbage-collects it via `ControllerReference`.
  - Unowned or foreign-owned Secrets at the target name are never overwritten
    or deleted.

## Signing Key Format

Mount a Kubernetes `Secret` containing `signing-key.json` with an unpadded
base64url Ed25519 32-byte seed (or 64-byte private key) and matching `kid`:

```json
{
  "kid": "2026-12",
  "privateKey": "<unpadded base64url Ed25519 32-byte seed or 64-byte private key>"
}
```

Private signing keys stay exclusively with the controller and must never be
mounted into `sandbox-router` (which holds only the public key set in a
ConfigMap; see [`sandbox-router/examples/scoped-token-v2/`](../../sandbox-router/examples/scoped-token-v2/)).

## Deployment

1. Configure and roll out `sandbox-router` with the matching public key set
   (`sandbox-router/examples/scoped-token-v2/`).
2. Create the versioned signing-key Secret in `agent-sandbox-system`:

   ```sh
   kubectl create secret generic agent-sandbox-scoped-token-signing-key-v1 \
     --namespace agent-sandbox-system \
     --from-file=signing-key.json=./signing-key.json \
     --dry-run=client -o yaml | kubectl apply -f -
   ```

3. Set a deployable controller image in `kustomization.yaml`. Because
   `k8s/controller.yaml` carries a `ko://` placeholder that `kubectl apply -k`
   cannot resolve, `kustomization.yaml` overrides it via `images:` to
   `registry.k8s.io/agent-sandbox/agent-sandbox-controller:latest`. Pin
   `newName` / `newTag` to a published release or your own built controller
   image that includes `--scoped-token-signing-key-file` before applying:

   ```sh
   (cd examples/scoped-token-issuer && kustomize edit set image \
     ko://sigs.k8s.io/agent-sandbox/cmd/agent-sandbox-controller=registry.k8s.io/agent-sandbox/agent-sandbox-controller:<tag>)
   ```

4. Apply this overlay:

   ```sh
   kubectl apply -k examples/scoped-token-issuer/
   kubectl rollout status deployment/agent-sandbox-controller --namespace agent-sandbox-system
   ```

## Secret Data Keys

Each controller-managed `<sandbox-name>-router-token` Secret contains:

| Key | Description |
| --- | --- |
| `token` | Signed `v2.<kid>.<payload>.<sig>` sandbox-scoped bearer token |
| `expires-at` | Token expiry timestamp in RFC3339 UTC |
| `kid` | Ed25519 key ID used to sign the token |
| `sandbox-uid` | `Sandbox.metadata.uid` bound into the token |

## Reader-First Key Rotation

1. Add the new public key alongside the current public key in
   `sandbox-router`'s versioned ConfigMap and wait for the router rollout to
   complete.
2. Create `agent-sandbox-scoped-token-signing-key-v2` with the new `kid` and
   private key, update `secretName` in `controller-patch.yaml`, and apply the
   overlay. On startup, the controller detects the `kid` change and re-mints
   every active Sandbox's token Secret with the new key.
3. Wait until all tokens signed by the previous key have expired, then remove
   the previous public key from `sandbox-router`'s ConfigMap and roll the
   router.
