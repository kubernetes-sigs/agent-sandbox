# User Guide: Protecting Agentic Sandboxes with OPA Gatekeeper

## 1. Overview

This guide provides step-by-step instructions for configuring a OPA Gatekeeper security policy on a Kubernetes cluster. The goal of this policy is to **prevent any user or process from granting new permissions to a ServiceAccount that is actively being used by a custom `Sandbox` resource.**

This acts as a critical security boundary, preventing accidental or malicious privilege escalation for sandboxed environments.

**How it Works:**  
The policy intercepts all `RoleBinding` and `ClusterRoleBinding` creation requests. If the request targets a `ServiceAccount` that is referenced by a running `Sandbox`, OPA Gatekeeper will **block the request and return an error**.

---

## 2. Prerequisites

Before you begin, ensure you have the following:

- `kubectl` access to a Kubernetes **Standard** cluster with permissions to install Helm charts.
- Helm v3+ installed on your local machine.

Only the OSS Gatekeeper path needs Helm and a Standard cluster. It uses Helm for the install in Step 1 and the uninstall in section 5. The [GKE Policy Controller path](#7-using-gke-policy-controller) needs neither, and it also works on GKE Autopilot.

---

## 3. Configuration Steps

### Step 1: Install [OPA Gatekeeper](https://open-policy-agent.github.io/gatekeeper/website/docs/install/)

Use the following Helm commands to deploy it to your cluster.

```bash
# 1. Add the official OPA Gatekeeper Helm repository
helm repo add gatekeeper https://open-policy-agent.github.io/gatekeeper/charts

# 2. Update your local Helm repositories
helm repo update

# 3. Install OPA into its own namespace
helm install gatekeeper/gatekeeper --name-template=gatekeeper --namespace gatekeeper-system --create-namespace
```

You can verify the installation by checking the pods and CRDs in the gatekeeper-system namespace:

```bash
kubectl get pods -n gatekeeper-system
```

All pods should be in the `Running` state.

### Step 2: Verify Custom Resource Definitions (CRDs)

Ensure that the Gatekeeper CRDs are present in your cluster:

```bash
kubectl get crds | grep gatekeeper
```

If either CRD is not found, stop and resolve that issue before proceeding.

### Step 3: Define the Config and understanding Rego logic

- The `ConstraintTemplate` that you apply in Step 4 uses Rego code that tries to look up other resources in the cluster. Specifically, it uses `data.inventory` to find `Pod` objects, this is from the Rego logic:

```bash
# Find a pod using this ServiceAccount in the same namespace
pod := data.inventory.namespace[sa_namespace]["v1"]["Pod"][_]
```

- This line of code means: "Iterate through all Pods in the same namespace as the ServiceAccount in the RoleBinding/ClusterRoleBinding."
- `data.inventory` Comes from a Cache: Gatekeeper doesn't query the Kubernetes API server live for every admission request when data.inventory is used. This would be too slow and overload the API server. Instead, it maintains an in-memory cache of certain Kubernetes resources.
- The `Config` Resource Populates the Cache: The `Config` object in the `gatekeeper-system` namespace, specifically the `spec.sync.syncOnly` section, tells Gatekeeper which resources to watch and put into its cache.

Apply the config:
```bash
kubectl apply -f config-sandbox-binding.yaml
```

Apply the `Config` before the `ConstraintTemplate` and the `Constraint`. A `Constraint` that is active before Gatekeeper syncs the Pods admits a binding that it should deny, and admission does not check that binding again later. On a cluster that already runs `Sandbox` Pods, give Gatekeeper time to sync them before you apply the `Constraint` in Step 5.

### Step 4: Define the ConstraintTemplate

The ConstraintTemplate provides the Rego logic that Gatekeeper will use to enforce the policy. This template looks for `Pods` using the targeted `ServiceAccount` and checks if they are owned by a `Sandbox` CR.

Apply the template:

```bash
kubectl apply -f template-sandbox-binding.yaml
```

This creates a new CRD called `K8sPreventActiveServiceAccountBinding` that Gatekeeper will recognize. You can verify it by running the following:

```bash
kubectl get crd k8spreventactiveserviceaccountbinding

# You should see a crd like the following:
k8spreventactiveserviceaccountbinding.constraints.gatekeeper.sh   
```

### Step 5: Define the Constraint

The `Constraint` instantiates the template and specifies which resources it should apply to.

```bash
kubectl apply -f constraint-sandbox-binding.yaml
```

Gatekeeper will now start enforcing this policy on any new or updated `RoleBinding` or `ClusterRoleBinding` resources.

## 4. Testing and Verification

To confirm the policy is working, simulate an attempt to grant new permissions to a protected `ServiceAccount`.

### A. Set Up the Test Scenario

Apply the `Namespace`, `ServiceAccount` and `Sandbox` resources to the cluster.

```bash
kubectl apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: sandbox-ns
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: sandbox-sa
  namespace: sandbox-ns
---
apiVersion: agents.x-k8s.io/v1beta1
kind: Sandbox
metadata:
  name: sandbox-example
  namespace: sandbox-ns
spec:
  podTemplate:
    metadata:
      labels:
        sandbox: my-sandbox
      annotations:
        test: "yes"
    spec:
      serviceAccountName: sandbox-sa
      containers:
      - name: my-container
        image: busybox
        command: ["/bin/sh", "-c", "sleep 3600"]
EOF
```


### B. Trigger the Policy (Expected Failure)

Apply a `RoleBinding` that should fail

```bash
kubectl apply -f - <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: test-forbidden-binding
  namespace: sandbox-ns
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: view
subjects:
- kind: ServiceAccount
  name: sandbox-sa
  namespace: sandbox-ns
EOF
```

### C. Check the Expected Outcome
You should see an error like:
```bash
Error from server (Forbidden): error when creating "STDIN": admission webhook "validation.gatekeeper.sh" denied the request: [prevent-active-sa-binding] RoleBinding cannot be created/updated: ServiceAccount 'sandbox-ns/sandbox-sa' is in use by Pod 'sandbox-ns/sandbox-example', which is controlled by Sandbox CR 'sandbox-example'
```

If you see this error, your security policy is successfully configured and enforced. ✅


#### Scenario 2: Binding to an unused ServiceAccount (Should be ALLOWED)
Try to bind to `another-sa` in `test-ns`, assuming no `Sandbox` Pod uses it.

```bash
kubectl apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: test-ns
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: another-sa
  namespace: test-ns
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: test-allow
  namespace: test-ns
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: view
subjects:
- kind: ServiceAccount
  name: another-sa
  namespace: test-ns
EOF
```

You should see:

```bash
rolebinding.rbac.authorization.k8s.io/test-allow created
```

#### Scenario 3: Binding to a ServiceAccount used by a NON-Sandbox Pod (Should be ALLOWED)
If `sandbox` in `sandbox-ns` is used by a `Pod` not managed by an `Sandbox` CR (e.g., a standalone `Pod` or one managed by a `Deployment`), the binding should also be allowed, because the policy specifically checks for `ownerReferences` of kind `Sandbox`.


#### Summary of How it Works
The Rego code in the `ConstraintTemplate` intercepts the creation/update of `RoleBindings` and `ClusterRoleBindings`. For each `ServiceAccount` subject, it queries Gatekeeper's in-memory cache (data.inventory) for any Pods in the specified namespace that use this `ServiceAccount`. It then filters this list to include only `Pods` whose `metadata.ownerReferences` indicate they are owned by an `Sandbox` resource from the `agents.x-k8s.io` API group. If any such active `Pods` are found, the binding is rejected.
This setup effectively prevents assigning potentially elevated permissions to `ServiceAccounts` that are actively in use by your sandboxed workloads.


## 5. Uninstall

```bash
helm delete gatekeeper --namespace gatekeeper-system

# helm won't remove the crds so you have to run the following 
kubectl delete crd -l gatekeeper.sh/system=yes
```
## 6. Troubleshooting

The order in which you apply the manifests matters. Apply the `Config` first, then the `ConstraintTemplate`, and then the `Constraint`. If the status of the `ConstraintTemplate` shows an error, or Gatekeeper rejects the `Constraint`, delete the `Config` and the `ConstraintTemplate`, then restart the controller:

```bash
kubectl delete config config -n gatekeeper-system
kubectl delete constrainttemplate k8spreventactiveserviceaccountbinding
kubectl get pods -n gatekeeper-system
kubectl delete pod gatekeeper-controller-manager-xxxx-xxxx -n gatekeeper-system
```

Replace `gatekeeper-controller-manager-xxxx-xxxx` with the name that `kubectl get pods` prints.

Deleting the `ConstraintTemplate` also deletes every `Constraint` of its kind. Until you apply the `Constraint` again, nothing denies these bindings, so avoid changing bindings for Sandbox ServiceAccounts during the reset. If you created other constraints of this kind, apply them again as well.

Wait for the `gatekeeper-controller-manager` Pod to run again. Then apply the `Config` and the `ConstraintTemplate`. Describe the `ConstraintTemplate` and verify again that its status shows no errors. Then apply the `Constraint`.

## 7. Using GKE Policy Controller

[Policy Controller](https://cloud.google.com/kubernetes-engine/enterprise/policy-controller/docs/how-to/installing-policy-controller) is the Gatekeeper distribution that Google Cloud manages for GKE Standard and GKE Autopilot clusters. It accepts the same `Config`, `ConstraintTemplate`, and `Constraint` manifests, so only the installation and the uninstallation differ from this guide.

These steps assume a cluster that does not already use Policy Controller for other policies. On a cluster that does, do not apply `config-sandbox-binding.yaml` over the existing `Config`, and do not disable Policy Controller during cleanup. Applying the file replaces the list of kinds that the existing `Config` syncs, and disabling Policy Controller stops every policy it enforces.

Set these variables in your shell:

```bash
CLUSTER_LOCATION=<YOUR_CLUSTER_LOCATION>
CLUSTER_NAME=<YOUR_CLUSTER_NAME>
PROJECT_ID=$(gcloud config get project)
MEMBERSHIP_NAME=agentic-sandbox-fleet
```

Policy Controller is a fleet feature, so replace Step 1 with the following commands. They enable the API, register the cluster to a fleet, and enable Policy Controller. Run the `gcloud container fleet memberships register` command only if your cluster is not already registered. If it is already registered, set `MEMBERSHIP_NAME` to the name of the existing membership instead:

```bash
gcloud services enable anthospolicycontroller.googleapis.com

gcloud container fleet memberships register ${MEMBERSHIP_NAME} \
  --gke-cluster=${CLUSTER_LOCATION}/${CLUSTER_NAME} \
  --enable-workload-identity \
  --project=${PROJECT_ID}

gcloud container fleet policycontroller enable \
  --memberships=${MEMBERSHIP_NAME} \
  --project=${PROJECT_ID}
```

The registration fails on a GKE Standard cluster that does not have Workload Identity enabled. In that case, enable Workload Identity on the cluster, update each node pool to use the GKE metadata server, and register the cluster again. Updating a node pool recreates its nodes.

```bash
gcloud container clusters update ${CLUSTER_NAME} \
  --location=${CLUSTER_LOCATION} \
  --workload-pool=${PROJECT_ID}.svc.id.goog \
  --project=${PROJECT_ID}

gcloud container node-pools list \
  --cluster=${CLUSTER_NAME} \
  --location=${CLUSTER_LOCATION} \
  --project=${PROJECT_ID}

gcloud container node-pools update YOUR_NODE_POOL_NAME \
  --cluster=${CLUSTER_NAME} \
  --location=${CLUSTER_LOCATION} \
  --workload-metadata=GKE_METADATA \
  --project=${PROJECT_ID}
```

After the registration succeeds, run the `gcloud container fleet policycontroller enable` command again. The first attempt could not install Policy Controller, because the membership did not exist yet.

The `ConstraintTemplate` reads `data.inventory`, which Policy Controller populates only when referential rules are enabled:

```bash
gcloud container fleet policycontroller update \
  --memberships=${MEMBERSHIP_NAME} \
  --referential-rules \
  --project=${PROJECT_ID}
```

Check that the admission and audit components report the state `ACTIVE`:

```bash
gcloud container fleet policycontroller describe \
  --memberships=${MEMBERSHIP_NAME} \
  --project=${PROJECT_ID}
```

Then follow Step 2 to verify the CRDs, and apply the manifests in this order:

```bash
kubectl apply -f config-sandbox-binding.yaml
kubectl apply -f template-sandbox-binding.yaml
kubectl apply -f constraint-sandbox-binding.yaml
```

Apply the `Config` first. It tells Policy Controller to sync Pods into `data.inventory`, and the `ConstraintTemplate` finds a `Sandbox`-owned Pod only there. A `Constraint` that is active before the Pods are synced admits a binding that it should deny, and admission does not check that binding again later. Steps 3 through 5 explain what each manifest does. The testing section applies unchanged.

To uninstall, delete the `Constraint`, the `ConstraintTemplate`, and the `Config`. Then disable Policy Controller and unregister the cluster from the fleet, instead of running `helm delete`:

```bash
kubectl delete K8sPreventActiveServiceAccountBinding prevent-active-sa-binding
kubectl delete constrainttemplate k8spreventactiveserviceaccountbinding
kubectl delete config config -n gatekeeper-system

gcloud container fleet policycontroller disable \
  --memberships=${MEMBERSHIP_NAME} \
  --project=${PROJECT_ID}
```

The `disable` command returns before Policy Controller is gone from the cluster. Wait until the `gatekeeper-system` namespace no longer exists, which can take a few minutes, and check that no Gatekeeper CRDs remain:

```bash
kubectl get namespace gatekeeper-system
kubectl get crds | grep gatekeeper.sh
```

Delete any CRD that remains, for example:

```bash
kubectl delete crd configs.config.gatekeeper.sh
```

Then unregister the cluster, unless it was already registered before you followed this guide. Unregistering earlier removes fleet management while Policy Controller can still run on the cluster.

```bash
gcloud container fleet memberships unregister ${MEMBERSHIP_NAME} \
  --gke-cluster=${CLUSTER_LOCATION}/${CLUSTER_NAME} \
  --project=${PROJECT_ID}
```
