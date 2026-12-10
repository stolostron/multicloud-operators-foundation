# Hub RoleBinding → UserPermissions: Setup and Test Guide

This guide covers setup and testing for the feature that surfaces direct
RoleBindings to discoverable ClusterRoles in `UserPermissions` — without
requiring a MulticlusterRoleAssignment (MCRA).

---

## Background

`UserPermissions` is populated by two processors in `discoverablePermissionProcessor`:

| Processor | What it watches | Use case |
|-----------|----------------|----------|
| `ClusterPermissionLister` | MCRA → ClusterPermission → RoleBinding chain | Managed cluster resource access |
| `RoleBindingLister` *(new)* | Direct RoleBindings to discoverable ClusterRoles on the hub | Hub functional permissions (policy, GitOps, app subscriptions) |

Hub functional permissions — policy authoring, GitOps, app subscriptions — are
**never** routed through MCRA. They are granted via direct RoleBindings on the hub.
Before this change, those bindings were invisible to UserPermissions.

**Deduplication:** ClusterPermission-sourced RoleBindings always carry an
`ownerReference` with `Kind: AppliedManifestWork`. Direct RoleBindings never do.
The new processor skips `AppliedManifestWork`-owned bindings — no overlap with the
existing path.

---

## Prerequisites

| Requirement | Notes |
|---|---|
| ACM/MCE installed on hub | `ocm-proxyserver` and the `UserPermissions` API live here |
| ClusterPermission CRD (`clusterpermissions.rbac.open-cluster-management.io`) | Installed as part of base ACM/MCE — the `discoverablePermissionProcessor` uses a `ClusterPermissionLister` and requires the CRD to exist |
| fine-grained RBAC feature gate (MCH) | **Not required** for this feature. That gate enables the MCRA controller which creates ClusterPermission objects from MCRAs. This feature uses direct RoleBindings and never touches MCRA. The ClusterPermission CRD is installed independently of this gate. |
| OpenShift HTPasswd IdP (or any IdP) | Needed to create test users. Steps below use HTPasswd. |

> **Note:** If you also want MCRA-based assignments to appear in UserPermissions
> alongside direct RoleBinding assignments, then fine-grained RBAC must be enabled
> at the MultiClusterHub level.

```bash
# Check fine-grained RBAC status
kubectl get multiclusterhub multiclusterhub -n open-cluster-management \
  -o jsonpath='{.spec.overrides.components[?(@.name=="fine-grained-rbac")]}'
```

---

## Step 0 — Build, push, and deploy the custom image

The feature is not in the released image yet. You must build, push, and deploy
your custom image before any of the steps below will work.

### 0a — Build

```bash
# Builds quay.io/<your-username>/multicloud-manager:dev (amd64)
IMAGE_REGISTRY=quay.io/<your-username> IMAGE_TAG=dev make images-amd64
```

See `Makefile` for full build options (`make images` for multi-arch).

### 0b — Push

```bash
podman push quay.io/<your-username>/multicloud-manager:dev

# Verify the push landed before deploying (avoids CDN propagation race)
podman pull quay.io/<your-username>/multicloud-manager:dev
```

Ensure the repository is **public** on quay.io, or add an image pull secret to
the cluster (`multicluster-engine` namespace).

### 0c — Deploy to cluster

```bash
# Verify what is currently running
oc get deployment ocm-proxyserver -n multicluster-engine \
  -o jsonpath='{.spec.template.spec.containers[0].image}'
# If this shows registry.redhat.io/... the operator has reverted — proceed below.

# Pause MCE operator (prevents it reverting your image)
kubectl annotate multiclusterengine multiclusterengine \
  installer.multicluster.openshift.io/pause=true --overwrite

# Set your image
kubectl set image deployment/ocm-proxyserver \
  -n multicluster-engine \
  ocm-proxyserver=quay.io/<your-username>/multicloud-manager:dev

# Ensure always re-pulled on restart (important for :dev mutable tag)
kubectl patch deployment ocm-proxyserver -n multicluster-engine \
  --type=json \
  -p='[{"op":"replace","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"Always"}]'

# Restart and wait
kubectl rollout restart deployment/ocm-proxyserver -n multicluster-engine
kubectl rollout status deployment/ocm-proxyserver -n multicluster-engine --timeout=120s

# Confirm
oc get deployment ocm-proxyserver -n multicluster-engine \
  -o jsonpath='{.spec.template.spec.containers[0].image}'
# expected: quay.io/<your-username>/multicloud-manager:dev
```

> **After an ACM/MCE upgrade:** the operator is automatically un-paused and the
> image is reset. Re-run steps 0b and 0c in full — a `rollout restart` alone is
> not sufficient because the deployment spec itself has been reset.

---

## Step 1 — Create a test user (htpasswd IdP)

```bash
export TEST_USER_PASSWORD=<your-password>   # set before running

# Branch on whether htpass-secret already exists
if oc get secret htpass-secret -n openshift-config &>/dev/null; then
  # Secret exists — export current htpasswd, then append new user
  oc get secret htpass-secret -n openshift-config \
    -o jsonpath='{.data.htpasswd}' | base64 -d > /tmp/htpasswd
  if [ ! -s /tmp/htpasswd ]; then
    echo "ERROR: exported htpasswd is empty — aborting" >&2; exit 1
  fi
  # Pass password via stdin (-i) so it does not appear in process args
  printf '%s\n' "${TEST_USER_PASSWORD}" | htpasswd -B -i /tmp/htpasswd testuser
else
  # Secret missing — create a fresh htpasswd file with the new user
  printf '%s\n' "${TEST_USER_PASSWORD}" | htpasswd -c -B -i /tmp/htpasswd testuser
fi

if [ $? -ne 0 ]; then
  echo "ERROR: htpasswd failed — aborting" >&2; exit 1
fi

# Create or update the secret
oc create secret generic htpass-secret \
  --from-file=htpasswd=/tmp/htpasswd \
  -n openshift-config \
  --dry-run=client -o yaml | oc apply -f -
```

OAuth pods roll in ~1-2 minutes. The user has no permissions yet.

---

## Step 2 — Create a discoverable ClusterRole

The `clusterview.open-cluster-management.io/discoverable: "true"` label is what
makes the role visible to the cache processor and surfaced in UserPermissions.

```bash
kubectl apply -f - <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: acm-policy-author-test
  labels:
    clusterview.open-cluster-management.io/discoverable: "true"
rules:
- apiGroups: ["policy.open-cluster-management.io"]
  resources: ["policies", "policysets", "placementbindings"]
  verbs: ["create", "delete", "get", "list", "patch", "update", "watch"]
- apiGroups: ["cluster.open-cluster-management.io"]
  resources: ["placements"]
  verbs: ["create", "delete", "get", "list", "patch", "update", "watch"]
EOF
```

---

## Step 3 — Bind the user

### 3a — Grant userpermissions read (required to query UserPermissions)

Users need `get/list` on `userpermissions.clusterview.open-cluster-management.io`
to query their own permissions. This is a ClusterRoleBinding (the resource is
cluster-scoped).

```bash
kubectl apply -f - <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: userpermissions-reader
rules:
- apiGroups: ["clusterview.open-cluster-management.io"]
  resources: ["userpermissions"]
  verbs: ["get", "list"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: testuser-userpermissions-reader
subjects:
- kind: User
  name: testuser
  apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: ClusterRole
  name: userpermissions-reader
  apiGroup: rbac.authorization.k8s.io
EOF
```

### 3b — Bind to the discoverable ClusterRole (no MCRA)

A namespace-scoped RoleBinding is sufficient. No ClusterRoleBinding, no MCRA, no
ClusterPermission.

```bash
kubectl apply -f - <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: testuser-policy-author
  namespace: default
subjects:
- kind: User
  name: testuser
  apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: ClusterRole
  name: acm-policy-author-test
  apiGroup: rbac.authorization.k8s.io
EOF
```

---

## Step 4 — Verify UserPermissions

Wait one cache sync cycle (~30s), then:

```bash
oc get userpermissions --as=testuser
# NAME               BINDINGS
# acm-policy-author-test  local-cluster(default)

oc get userpermissions --as=testuser -o yaml
# confirms: cluster=local-cluster, scope=namespace, namespaces=[default]
# and clusterRoleDefinition.rules matches the ClusterRole exactly
```

---

## Step 5 — Create a policy as testuser (CLI end-to-end)

This confirms the full flow: testuser creates hub resources → hub controller propagates
to managed clusters → compliance reported back — all without testuser touching a managed
cluster directly.

### Admin prerequisite (once per authoring namespace)

A `ManagedClusterSetBinding` must exist in the authoring namespace before any
Placement can find clusters. This is an **admin responsibility** — testuser cannot
create it (no `create managedclustersetbindings` permission) and should not need to.

```bash
# Check — if this returns a binding, skip the apply below
oc get managedclustersetbinding -n default

# If missing, admin creates it once:
kubectl apply -f - <<EOF
apiVersion: cluster.open-cluster-management.io/v1beta2
kind: ManagedClusterSetBinding
metadata:
  name: global
  namespace: default
spec:
  clusterSet: global
EOF
```

> **Scope note:** `global` selects all managed clusters. Use a narrower
> ManagedClusterSet to restrict which clusters testuser's policies can reach.

### Create the policy as testuser

```bash
kubectl apply --as=testuser -f - <<EOF
apiVersion: policy.open-cluster-management.io/v1
kind: Policy
metadata:
  name: test-testuser
  namespace: default
spec:
  remediationAction: inform
  disabled: false
  policy-templates:
  - objectDefinition:
      apiVersion: policy.open-cluster-management.io/v1
      kind: ConfigurationPolicy
      metadata:
        name: test-testuser-ns-bar
      spec:
        remediationAction: inform
        severity: low
        object-templates:
        - complianceType: musthave
          objectDefinition:
            apiVersion: v1
            kind: Namespace
            metadata:
              name: bar
---
apiVersion: cluster.open-cluster-management.io/v1beta1
kind: Placement
metadata:
  name: test-testuser-placement
  namespace: default
spec:
  clusterSets:
  - global
---
apiVersion: policy.open-cluster-management.io/v1
kind: PlacementBinding
metadata:
  name: test-testuser-binding
  namespace: default
placementRef:
  name: test-testuser-placement
  apiGroup: cluster.open-cluster-management.io
  kind: Placement
subjects:
- name: test-testuser
  apiGroup: policy.open-cluster-management.io
  kind: Policy
EOF
```

### Verify propagation and compliance

```bash
# Wait ~15s for the hub controller to propagate, then:
oc get policy test-testuser -n default -o jsonpath='{.status}' | python3 -m json.tool
# Expected: NonCompliant on all clusters (namespace "bar" does not exist)
# status.status lists each cluster by name — testuser needed no access to any of them
```

> **Key observation:** testuser has zero permissions on managed clusters. Policy
> propagation runs entirely through the hub controller using its own service account.
> The authoring user only needs hub RBAC.

---

## Step 6 — Compliance visibility: what testuser can and cannot see

### What testuser CAN see — root policy aggregated status

```bash
oc get policy test-testuser -n default --as=testuser \
  -o jsonpath='{.status}' | python3 -m json.tool
```

```json
{
    "compliant": "NonCompliant",
    "status": [
        { "clustername": "local-cluster",           "compliant": "NonCompliant" },
        { "clustername": "smcavey-joydeep-managed", "compliant": "NonCompliant" }
    ]
}
```

Compliance state per cluster — no spoke access required. Sufficient for
monitoring whether clusters are compliant.

### What testuser CANNOT see — violation detail in replicated policies

The replicated policy copies in cluster hub namespaces (`local-cluster`,
`smcavey-joydeep-managed`) carry the full violation message in
`status.details[].history[].message`. testuser cannot read them:

```bash
oc get policy default.test-testuser -n local-cluster --as=testuser
# Error: policies is forbidden: User "testuser" cannot get resource
# "policies" in namespace "local-cluster"
```

An admin can see the detail testuser is missing:

```bash
oc get policy default.test-testuser -n local-cluster \
  -o jsonpath='{.status.details}' | python3 -m json.tool
```

```json
[{
    "compliant": "NonCompliant",
    "history": [{
        "message": "NonCompliant; violation - namespaces [bar] not found",
        "lastTimestamp": "..."
    }],
    "templateMeta": { "name": "test-testuser-ns-bar" }
}]
```

### Summary

| What | testuser sees | Why |
|---|---|---|
| Per-cluster compliance state | ✓ `NonCompliant` / `Compliant` | Root policy `.status` in `default` — covered by RoleBinding |
| Which clusters are targeted | ✓ cluster names in `.status.status[]` | Same root policy |
| Violation detail ("why NonCompliant") | ✗ forbidden | Lives in replicated policy in cluster hub namespace — testuser has no access there |
| ConfigurationPolicy on spoke cluster | ✗ no spoke access | Testuser has no credentials on managed clusters |

**To give testuser violation detail:** an MCRA assignment scoped to the cluster
hub namespace would grant access to the replicated policy. This is a separate,
explicit grant — it is not implied by hub policy authoring access.

---

## End of session — resume MCE operator

```bash
kubectl annotate multiclusterengine multiclusterengine \
  installer.multicluster.openshift.io/pause- --overwrite
```

---

## After an ACM/MCE upgrade

An upgrade un-pauses the MCE operator and resets `ocm-proxyserver` back to the
release image. A `rollout restart` alone is not sufficient — the deployment spec
has already been reset. Run the full restore sequence:

```bash
# 1. Re-pause
kubectl annotate multiclusterengine multiclusterengine \
  installer.multicluster.openshift.io/pause=true --overwrite

# 2. Reset image AND imagePullPolicy (upgrade reverts both)
kubectl set image deployment/ocm-proxyserver \
  -n multicluster-engine \
  ocm-proxyserver=quay.io/<your-username>/multicloud-manager:dev
kubectl patch deployment ocm-proxyserver -n multicluster-engine \
  --type=json \
  -p='[{"op":"replace","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"Always"}]'

# 3. Restart
kubectl rollout restart deployment/ocm-proxyserver -n multicluster-engine
kubectl rollout status deployment/ocm-proxyserver -n multicluster-engine --timeout=120s
```
