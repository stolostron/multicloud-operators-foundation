package userpermission

import (
	"crypto/sha256"
	"fmt"
	"sort"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/labels"
	rbacv1listers "k8s.io/client-go/listers/rbac/v1"
	"k8s.io/klog/v2"
	clusterpermissionv1alpha1 "open-cluster-management.io/cluster-permission/api/v1alpha1"
	cplisters "open-cluster-management.io/cluster-permission/client/listers/api/v1alpha1"
	clusterv1listers "open-cluster-management.io/api/client/cluster/listers/cluster/v1"

	clusterviewv1alpha1 "github.com/stolostron/cluster-lifecycle-api/clusterview/v1alpha1"
	"github.com/stolostron/cluster-lifecycle-api/helpers/localcluster"
)

// discoverablePermissionProcessor processes discoverable ClusterRoles and ClusterPermissions,
// and direct RoleBindings to discoverable ClusterRoles (hub functional permissions).
type discoverablePermissionProcessor struct {
	clusterRoleLister       rbacv1listers.ClusterRoleLister
	clusterPermissionLister cplisters.ClusterPermissionLister
	roleBindingLister       rbacv1listers.RoleBindingLister
	managedClusterLister    clusterv1listers.ManagedClusterLister
}

// sync implements permissionProcessor for discoverablePermissionProcessor
// Gets discoverable ClusterRoles and processes ClusterPermissions
func (p *discoverablePermissionProcessor) sync(store *permissionStore) error {
	// Get all discoverable ClusterRoles
	roles, err := p.getDiscoverableClusterRoles()
	if err != nil {
		return err
	}

	// Store discoverable roles in the permission store
	store.setDiscoverableRoles(roles)

	// Process all ClusterPermissions
	if err := p.processAllClusterPermissions(store); err != nil {
		return err
	}

	// Process direct RoleBindings to discoverable ClusterRoles on the hub.
	// These represent hub functional permissions (policy authoring, app subscriptions, etc.)
	// that are never routed through MCRA/ClusterPermission.
	if err := p.processDirectRoleBindings(store); err != nil {
		return err
	}

	return nil
}

// getDiscoverableClusterRoles returns all ClusterRoles with the discoverable label
func (p *discoverablePermissionProcessor) getDiscoverableClusterRoles() ([]*rbacv1.ClusterRole, error) {
	allRoles, err := p.clusterRoleLister.List(labels.Everything())
	if err != nil {
		return nil, err
	}

	klog.V(4).Infof("Checking %d ClusterRoles for discoverable label %s=true",
		len(allRoles), clusterviewv1alpha1.DiscoverableClusterRoleLabel)

	var discoverableRoles []*rbacv1.ClusterRole
	for _, role := range allRoles {
		if role.Labels != nil && role.Labels[clusterviewv1alpha1.DiscoverableClusterRoleLabel] == "true" {
			klog.V(4).Infof("Found discoverable ClusterRole: %s", role.Name)
			discoverableRoles = append(discoverableRoles, role)
		}
	}

	klog.V(2).Infof("Found %d discoverable ClusterRoles", len(discoverableRoles))
	return discoverableRoles, nil
}

// processAllClusterPermissions gets all ClusterPermissions and processes their bindings
func (p *discoverablePermissionProcessor) processAllClusterPermissions(store *permissionStore) error {
	clusterPermissions, err := p.clusterPermissionLister.List(labels.Everything())
	if err != nil {
		return err
	}

	klog.V(2).Infof("Processing %d ClusterPermissions", len(clusterPermissions))

	for _, cp := range clusterPermissions {
		clusterName := cp.Namespace

		klog.V(4).Infof("Processing ClusterPermission %s/%s", cp.Namespace, cp.Name)

		// Process ClusterRoleBinding (single)
		if cp.Spec.ClusterRoleBinding != nil {
			p.processClusterRoleBinding(cp.Spec.ClusterRoleBinding, clusterName, store)
		}

		// Process ClusterRoleBindings (multiple)
		if cp.Spec.ClusterRoleBindings != nil {
			klog.V(4).Infof("ClusterPermission %s/%s has %d ClusterRoleBindings",
				cp.Namespace, cp.Name, len(*cp.Spec.ClusterRoleBindings))
			for _, binding := range *cp.Spec.ClusterRoleBindings {
				p.processClusterRoleBinding(&binding, clusterName, store)
			}
		}

		// Process RoleBindings
		if cp.Spec.RoleBindings != nil {
			klog.V(4).Infof("ClusterPermission %s/%s has %d RoleBindings",
				cp.Namespace, cp.Name, len(*cp.Spec.RoleBindings))
			for _, binding := range *cp.Spec.RoleBindings {
				p.processRoleBinding(&binding, clusterName, store)
			}
		}
	}

	return nil
}

// processClusterRoleBinding processes a ClusterRoleBinding and adds permissions to the store
func (p *discoverablePermissionProcessor) processClusterRoleBinding(
	binding *clusterpermissionv1alpha1.ClusterRoleBinding,
	clusterName string,
	store *permissionStore,
) {
	if binding == nil || binding.RoleRef == nil || binding.RoleRef.Name == "" {
		klog.V(4).Info("Skipping nil or empty ClusterRoleBinding")
		return
	}

	roleRefName := binding.RoleRef.Name
	klog.V(4).Infof("Processing ClusterRoleBinding for role %s in cluster %s", roleRefName, clusterName)

	if !store.hasDiscoverableRole(roleRefName) {
		klog.V(4).Infof("Skipping ClusterRoleBinding: role %s is not in discoverable roles set", roleRefName)
		return
	}

	clusterBinding := clusterviewv1alpha1.ClusterBinding{
		Cluster:    clusterName,
		Scope:      clusterviewv1alpha1.BindingScopeCluster,
		Namespaces: []string{"*"},
	}

	subjects, ok := extractSubjectsFromClusterRoleBinding(binding)
	if !ok {
		klog.V(4).Infof("Skipping ClusterRoleBinding for role %s: no subjects found", roleRefName)
		return
	}

	klog.V(4).Infof("Adding ClusterRoleBinding for discoverable role %s with %d subject(s)",
		roleRefName, len(subjects))

	store.addPermissionForSubjects(subjects, roleRefName, clusterBinding)
}

// processRoleBinding processes a RoleBinding and adds permissions to the store
func (p *discoverablePermissionProcessor) processRoleBinding(
	binding *clusterpermissionv1alpha1.RoleBinding,
	clusterName string,
	store *permissionStore,
) {
	if binding == nil || binding.RoleRef.Name == "" {
		klog.V(4).Info("Skipping nil or empty RoleBinding")
		return
	}

	roleRefName := binding.RoleRef.Name
	klog.V(4).Infof("Processing RoleBinding for role %s in cluster %s, namespace %s",
		roleRefName, clusterName, binding.Namespace)

	if !store.hasDiscoverableRole(roleRefName) {
		klog.V(4).Infof("Skipping RoleBinding: role %s is not in discoverable roles set", roleRefName)
		return
	}

	namespace := binding.Namespace

	namespaceBinding := clusterviewv1alpha1.ClusterBinding{
		Cluster:    clusterName,
		Scope:      clusterviewv1alpha1.BindingScopeNamespace,
		Namespaces: []string{namespace},
	}

	subjects, ok := extractSubjectsFromRoleBinding(binding)
	if !ok {
		klog.V(4).Infof("Skipping RoleBinding for role %s: no subjects found", roleRefName)
		return
	}

	klog.V(4).Infof("Adding RoleBinding for discoverable role %s with %d subject(s)",
		roleRefName, len(subjects))

	store.addPermissionForSubjects(subjects, roleRefName, namespaceBinding)
}

// processDirectRoleBindings handles RoleBindings that were created directly on the hub
// (not via MCRA → ClusterPermission → AppliedManifestWork). These represent hub functional
// permissions such as policy authoring and app subscription management.
//
// Deduplication: ClusterPermission-sourced RoleBindings always carry an ownerReference
// with Kind=AppliedManifestWork. Direct RoleBindings never do. We skip the former so
// there is no overlap with processAllClusterPermissions.
func (p *discoverablePermissionProcessor) processDirectRoleBindings(store *permissionStore) error {
	allRoleBindings, err := p.roleBindingLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list RoleBindings: %w", err)
	}

	klog.V(4).Infof("Checking %d RoleBindings for direct discoverable bindings", len(allRoleBindings))

	// Resolve the hub cluster name once per sync — avoids repeated lister scans.
	hubName := p.resolveHubClusterName()

	for _, rb := range allRoleBindings {
		// Skip RoleBindings owned by AppliedManifestWork — those come via the
		// ClusterPermission path and are already handled by processAllClusterPermissions.
		if isOwnedByAppliedManifestWork(rb) {
			continue
		}

		// Only process bindings to ClusterRoles (not Roles).
		if rb.RoleRef.Kind != "ClusterRole" {
			continue
		}

		roleRefName := rb.RoleRef.Name
		if !store.hasDiscoverableRole(roleRefName) {
			continue
		}

		if len(rb.Subjects) == 0 {
			continue
		}

		binding := clusterviewv1alpha1.ClusterBinding{
			Cluster:    hubName,
			Scope:      clusterviewv1alpha1.BindingScopeNamespace,
			Namespaces: []string{rb.Namespace},
		}

		klog.V(4).Infof("Adding direct RoleBinding %s/%s for discoverable role %s",
			rb.Namespace, rb.Name, roleRefName)

		store.addPermissionForSubjects(rb.Subjects, roleRefName, binding)
	}

	return nil
}

// resolveHubClusterName finds the ManagedCluster that represents the hub itself by looking
// for the self-managed label. Falls back to hubClusterName ("local-cluster") with a warning
// when no self-managed cluster is found — preserving correct behaviour on standard MCE
// deployments while warning clearly on non-standard ones.
func (p *discoverablePermissionProcessor) resolveHubClusterName() string {
	clusters, err := p.managedClusterLister.List(labels.Everything())
	if err != nil {
		klog.Warningf("Failed to list ManagedClusters to resolve hub cluster name, using default %q: %v",
			hubClusterName, err)
		return hubClusterName
	}
	for _, c := range clusters {
		if localcluster.IsClusterSelfManaged(c) {
			return c.Name
		}
	}
	klog.Warningf("No self-managed ManagedCluster found; using default hub cluster name %q. "+
		"Direct RoleBinding UserPermissions may be incorrect if the hub cluster has been renamed.",
		hubClusterName)
	return hubClusterName
}

// isOwnedByAppliedManifestWork returns true if the RoleBinding was created by the work agent
// as part of the MCRA → ClusterPermission → ManifestWork chain.
func isOwnedByAppliedManifestWork(rb *rbacv1.RoleBinding) bool {
	for _, ref := range rb.OwnerReferences {
		if ref.Kind == "AppliedManifestWork" {
			return true
		}
	}
	return false
}

// getResourceVersionHash implements permissionProcessor for discoverablePermissionProcessor
// Computes a hash of resources relevant to discoverable permissions:
// - Discoverable ClusterRoles
// - ClusterPermissions
func (p *discoverablePermissionProcessor) getResourceVersionHash() (string, error) {
	h := sha256.New()
	var versions []string

	// 1. Discoverable ClusterRoles
	if err := p.addDiscoverableClusterRoleVersions(&versions); err != nil {
		return "", err
	}

	// 2. ClusterPermissions
	if err := p.addClusterPermissionVersions(&versions); err != nil {
		return "", err
	}

	// 3. Direct RoleBindings to discoverable ClusterRoles on the hub
	if err := p.addDirectRoleBindingVersions(&versions); err != nil {
		return "", err
	}

	// 4. Self-managed ManagedCluster (hub identity) — a label change that renames the hub
	// or removes self-management must trigger a rebuild so ClusterBinding.Cluster is updated.
	if err := p.addHubClusterVersion(&versions); err != nil {
		return "", err
	}

	// Sort for deterministic hashing
	sort.Strings(versions)

	// Write all versions to hash
	for _, v := range versions {
		_, _ = h.Write([]byte(v))
		_, _ = h.Write([]byte("\n"))
	}

	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// addDiscoverableClusterRoleVersions adds discoverable ClusterRole versions to the list
func (p *discoverablePermissionProcessor) addDiscoverableClusterRoleVersions(versions *[]string) error {
	clusterRoles, err := p.clusterRoleLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list ClusterRoles: %w", err)
	}
	for _, cr := range clusterRoles {
		if cr.Labels != nil && cr.Labels[clusterviewv1alpha1.DiscoverableClusterRoleLabel] == "true" {
			*versions = append(*versions, fmt.Sprintf(ClusterRoleVersionFormat, cr.Name, cr.ResourceVersion))
		}
	}
	return nil
}

// addDirectRoleBindingVersions adds versions for direct RoleBindings to discoverable ClusterRoles.
// Only includes RoleBindings not owned by AppliedManifestWork and whose ClusterRole carries
// the discoverable label — mirrors the filter in processDirectRoleBindings so that unrelated
// RoleBindings (admin, edit, view, operator roles, etc.) do not trigger unnecessary cache rebuilds.
func (p *discoverablePermissionProcessor) addDirectRoleBindingVersions(versions *[]string) error {
	allRoleBindings, err := p.roleBindingLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list RoleBindings: %w", err)
	}
	for _, rb := range allRoleBindings {
		if isOwnedByAppliedManifestWork(rb) {
			continue
		}
		if rb.RoleRef.Kind != "ClusterRole" {
			continue
		}
		cr, err := p.clusterRoleLister.Get(rb.RoleRef.Name)
		if err != nil || cr.Labels[clusterviewv1alpha1.DiscoverableClusterRoleLabel] != "true" {
			continue
		}
		*versions = append(*versions, fmt.Sprintf(RoleBindingFormat, rb.Namespace, rb.Name, rb.ResourceVersion))
	}
	return nil
}

// addHubClusterVersion adds the self-managed ManagedCluster's resourceVersion to the hash.
// This ensures that any change to the hub cluster's identity (label added/removed, cluster
// renamed) triggers a cache rebuild so ClusterBinding.Cluster reflects the new name.
func (p *discoverablePermissionProcessor) addHubClusterVersion(versions *[]string) error {
	clusters, err := p.managedClusterLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list ManagedClusters for hub version: %w", err)
	}
	for _, c := range clusters {
		if localcluster.IsClusterSelfManaged(c) {
			*versions = append(*versions, fmt.Sprintf("hub:%s:%s", c.Name, c.ResourceVersion))
			return nil
		}
	}
	return nil
}

// addClusterPermissionVersions adds ClusterPermission versions to the list
func (p *discoverablePermissionProcessor) addClusterPermissionVersions(versions *[]string) error {
	clusterPermissions, err := p.clusterPermissionLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list ClusterPermissions: %w", err)
	}
	for _, cp := range clusterPermissions {
		*versions = append(*versions, fmt.Sprintf(ClusterPermissionFormat, cp.Namespace, cp.ResourceVersion))
	}
	return nil
}
