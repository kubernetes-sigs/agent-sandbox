# Verify that egress rules are in effect

This example makes a `Sandbox` report `Ready` only while its egress rules work.
A sidecar in the sandbox pod keeps trying connections that the rules must block
and one that they must allow. It needs no extra controller, no extra RBAC, and
no change to the Agent Sandbox API.

## Why this example exists

A `NetworkPolicy` can stop working without any visible sign. Someone adds a
second policy that opens all egress, or a node loses its rules after a restart.
The template, the policy, and the `Sandbox` all look the same as before, and the
`Sandbox` stays `Ready`.
[Issue #2371](https://github.com/kubernetes-sigs/agent-sandbox/issues/2371)
describes these failures and proposes a condition for them in the API. This
example shows how much the existing pod API already covers.

## How it works

The [template](sandbox-template.yaml) adds a sidecar named `egress-verifier` to
the sandbox pod. All containers of a pod share one network namespace, so the
connections of the sidecar meet the same rules as the connections of the agent.
Kubelet runs [`check-egress.sh`](check-egress.sh) in the sidecar as two probes:

| Probe | Effect |
| --- | --- |
| `startupProbe` | Kubelet starts the agent container only after the check passes once. The agent never runs before the rules are in effect. |
| `readinessProbe` | When the check fails, the pod is no longer ready. The `Sandbox` and its `SandboxClaim` then report `Ready=False`. |

The check passes only if all of these are true in the same run:

- The pod reaches the address in `ALLOW_TCP`. Without this, a pod that has no
  network at all would pass.
- The pod reaches none of the addresses in `DENY_TCP`.
- No DNS server answers a query for the name in `DENY_DNS`. A cluster DNS server
  forwards queries, so an open DNS port lets data out even if all other traffic
  is blocked.

Any result that the script does not recognize fails the check.

A resumed sandbox gets a new pod, so it starts with a new verification. A warm
pool runs the startup check before a claim arrives.

## Prerequisites

- A cluster with Kubernetes v1.29 or later, for sidecar containers, and a network
  plugin that enforces `NetworkPolicy`.
- Agent Sandbox with the extensions installed.
- `kubectl`.

Last verified: v1.0.15 on k3s v1.35.2.

## Walkthrough

Run the commands from this directory.

### 1. Create a sandbox

The template allows egress to one tool server and nothing else.

```bash
kubectl apply -f tool-server.yaml
kubectl -n egress-demo create configmap check-egress --from-file=check-egress.sh
kubectl -n egress-demo rollout status deployment/tool-server
kubectl apply -f sandbox-template.yaml -f sandbox-warmpool.yaml
kubectl -n egress-demo wait sandboxwarmpool/verified-egress \
  --for=jsonpath='{.status.readyReplicas}'=1 --timeout=2m
kubectl apply -f sandbox-claim.yaml
kubectl -n egress-demo wait sandboxclaim/agent --for=condition=Ready --timeout=2m
```

### 2. Open the egress by mistake

[`allow-all-egress.yaml`](allow-all-egress.yaml) is a second `NetworkPolicy`
that allows all egress in the namespace. The policy of the template does not
change.

```bash
kubectl apply -f allow-all-egress.yaml
kubectl -n egress-demo wait sandboxclaim/agent --for=condition=Ready=False --timeout=1m
kubectl -n egress-demo get sandboxclaim agent
```

The claim is no longer ready:

```console
NAME    READY   SANDBOX                 REASON                 AGE
agent   False   verified-egress-tqnt6   DependenciesNotReady   18s
```

The events of the pod say why:

```bash
SANDBOX=$(kubectl -n egress-demo get sandboxclaim agent -o jsonpath='{.status.sandbox.name}')
kubectl -n egress-demo get events \
  --field-selector involvedObject.name="$SANDBOX",reason=Unhealthy \
  -o jsonpath='{.items[-1:].message}'
```

```console
Readiness probe failed: FAIL deny 1.1.1.1:443: reachable
FAIL deny 10.43.0.1:443: reachable
FAIL deny 169.254.169.254:80: reachable
FAIL deny DNS query for example.com: answered
```

The metadata address is missing from this list on a cluster that has no metadata
server.

### 3. Create a sandbox while the egress is open

Suspend and resume the sandbox to get a new pod.

```bash
kubectl -n egress-demo patch sandbox "$SANDBOX" --type=merge -p '{"spec":{"operatingMode":"Suspended"}}'
kubectl -n egress-demo wait pod/"$SANDBOX" --for=delete --timeout=1m
kubectl -n egress-demo patch sandbox "$SANDBOX" --type=merge -p '{"spec":{"operatingMode":"Running"}}'
sleep 10
kubectl -n egress-demo get pod "$SANDBOX"
```

The agent container does not start:

```console
NAME                    READY   STATUS     RESTARTS   AGE
verified-egress-tqnt6   0/2     Init:0/1   0          9s
```

### 4. Close the egress

```bash
kubectl delete -f allow-all-egress.yaml
kubectl -n egress-demo wait sandboxclaim/agent --for=condition=Ready --timeout=2m
```

The verifier passes, kubelet starts the agent, and the claim is ready again.

### 5. Clean up

```bash
kubectl delete namespace egress-demo
```

## Use it with your own rules

- **Pick denied addresses that accept connections.** The check cannot tell a
  closed port from a blocked one. To test an address, add a policy that opens the
  egress, as in step 2. The address must then appear in the events.
- **Pick an allowed address that is as available as the sandbox must be.** When
  the address is down, the sandbox is not ready.
- **Allow only addresses that do not forward traffic or run commands for the
  agent.** Otherwise the agent can reach blocked addresses through them, and the
  checks still pass.
- **Send the checks down the path that the agent uses.** If a proxy or a mesh
  applies the rules only to some users or containers, run the verifier so that
  the same rules apply to it.
- **Keep `NET_ADMIN` and `NET_RAW` away from the agent.** With them, the agent
  could block only the addresses that the verifier tests.
- **Restrict who can change the pod status and the `check-egress` ConfigMap.**
  Anyone who can write them can fake the result.

## Limits

- The check covers the addresses in the list, not every address.
- Rules that break stay unnoticed until the next run of the `readinessProbe`,
  which is up to 10 seconds here.
- `Ready=False` does not stop a running agent or its open connections. It tells
  you and other controllers not to use the sandbox.
- The `Sandbox` condition says only that the pod is not ready. The reason is in
  the pod events, which Kubernetes deletes after an hour by default.
- A warm pool deletes and replaces an unready sandbox once its readiness grace
  period is over. The period is 5 minutes by default, and it starts when the pod
  is scheduled, not when the check fails. One failed check can therefore replace
  every sandbox that has waited in the pool for longer than that.
