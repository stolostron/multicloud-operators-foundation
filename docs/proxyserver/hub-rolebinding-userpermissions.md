# Hub RoleBinding → UserPermissions

## What this change does

`UserPermissions` was previously only populated via the MCRA →
ClusterPermission → RoleBinding chain. Direct RoleBindings to
discoverable ClusterRoles — hub functional permissions such as policy
authoring, GitOps, and app subscriptions — were invisible to the cache
and therefore invisible to Search, the ACM UI endpoints.

This change adds a `RoleBindingLister` to `discoverablePermissionProcessor`
so that any direct RoleBinding to a discoverable ClusterRole is automatically
surfaced in `UserPermissions` without requiring an MCRA.

## Motivation for this change

Today ACM hands platform administrators a set of low-level RBAC primitives and
expects them to assemble custom ClusterRoles for their users. The goal is to move
toward ACM shipping opinionated, meaningful ClusterRoles out of the box — roles
that capture *what a person in a job function actually needs to do*, not just raw
API permissions. Examples: `acm-policy-author` for governance teams, `rhacm-gitops-author`
for GitOps practitioners, `acm-app-subscription-author` for application teams.

These roles are marked discoverable
(`clusterview.open-cluster-management.io/discoverable: "true"`) so they can be
surfaced via the `clusterview` API endpoint. An administrator binds a user to one
of these roles with a single RoleBinding — and that should be enough for the
UserPermission API to reflect it. No MCRA, no ClusterPermission, no ManifestWork.

Without this change, that model breaks: hub functional roles granted via direct
RoleBinding are invisible to the UserPermission cache, which only processed the
MCRA → ClusterPermission path. The discoverable ClusterRole existed, the binding
existed, but UserPermissions saw nothing — making it impossible for Search, the
ACM UI, and the AuthZen PDP to give correct answers about what hub operations a
user is entitled to perform.

This change closes that gap. It is one step toward a unified RBAC system where
UserPermissions is the single source of truth for a user's full access picture —
hub functional permissions and managed cluster permissions together, surfaced
through one API, queryable by any consumer.

## How it works

A ClusterRole is **discoverable** if it carries the label:

```
clusterview.open-cluster-management.io/discoverable: "true"
```

When a user is bound to a discoverable ClusterRole via a **direct RoleBinding**
(not through MCRA), the cache now detects it and adds an entry:

```
cluster: local-cluster      # hub IS local-cluster — established MCE convention
scope:   namespace
namespaces: [<binding-namespace>]
```

**Deduplication:** ClusterPermission-sourced RoleBindings always carry an
`ownerReference` with `Kind: AppliedManifestWork`. Direct RoleBindings never
do. The processor skips `AppliedManifestWork`-owned bindings, so there is no
overlap with the existing ClusterPermission path.

## Example

Create a discoverable ClusterRole and bind a user:

```bash
kubectl apply -f - <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: acm-policy-author
  labels:
    clusterview.open-cluster-management.io/discoverable: "true"
rules:
- apiGroups: ["policy.open-cluster-management.io"]
  resources: ["policies", "policysets", "placementbindings"]
  verbs: ["create", "delete", "get", "list", "patch", "update", "watch"]
- apiGroups: ["cluster.open-cluster-management.io"]
  resources: ["placements"]
  verbs: ["create", "delete", "get", "list", "patch", "update", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: alice-policy-author
  namespace: default
subjects:
- kind: User
  name: alice
  apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: ClusterRole
  name: acm-policy-author
  apiGroup: rbac.authorization.k8s.io
EOF
```

Alice also needs `get/list` on the cluster-scoped `userpermissions` resource to
query her own permissions (the resource is served by `ocm-proxyserver`, not the
standard kube-apiserver RBAC):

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
  name: alice-userpermissions-reader
subjects:
- kind: User
  name: alice
  apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: ClusterRole
  name: userpermissions-reader
  apiGroup: rbac.authorization.k8s.io
EOF
```

After the next cache sync cycle, `alice` will appear in UserPermissions:

```bash
oc get userpermissions --as=alice
# NAME               BINDINGS
# acm-policy-author  local-cluster(default)
```

No MCRA, no ClusterPermission, no ManifestWork required.

## Deploying the change to a cluster

The `UserPermissions` cache runs inside the `ocm-proxyserver` deployment
in the `multicluster-engine` namespace.

### Step 1 — Build the image

```bash
IMAGE_REGISTRY=quay.io/<your-username> make images
# produces: quay.io/<your-username>/multicloud-manager:latest
```

### Step 2 — Push

```bash
podman push quay.io/<your-username>/multicloud-manager:<tag>
# ensure the repository is public, or add a pull secret to the cluster
```

### Step 3 — Pause the MCE operator (once per cluster session)

Without this, the MCE operator will reconcile and revert your image within
seconds.

```bash
kubectl annotate multiclusterengine multiclusterengine \
  installer.multicluster.openshift.io/pause=true --overwrite
```

### Step 4 — Patch the deployment

```bash
oc set image deployment/ocm-proxyserver \
  -n multicluster-engine \
  ocm-proxyserver=quay.io/<your-username>/multicloud-manager:<tag>

oc rollout status deployment/ocm-proxyserver -n multicluster-engine
```

### Step 5 — Verify

```bash
# Wait one cache sync cycle (~30s), then:
oc get userpermissions --as=<user>
```

### Step 6 — Resume the MCE operator when done testing

```bash
kubectl annotate multiclusterengine multiclusterengine \
  installer.multicluster.openshift.io/pause- --overwrite
```

> **Note:** Resuming the operator will revert the image to the official
> release image. Re-apply Step 3–4 if you need the custom image again.
