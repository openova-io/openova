package registrar

import (
	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
)

// RoleRules are the exact rules of the registrar's Kubernetes Role in its own namespace, and the
// chart that runs the registrar renders exactly them: the PartnerClient objects it writes, which
// the organization controller turns into sign-in clients, and the one definitions ConfigMap it
// reads: get and watch on that name only, never list and never another ConfigMap (its informer
// gets the object by name and watches with the field selector metadata.name, which the API server
// authorizes against resourceNames). Nothing else: no status, no patch, no deletecollection, no
// Secret, and no ClusterRole.
func RoleRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{
			APIGroups: []string{PartnerClientResource.Group},
			Resources: []string{PartnerClientResource.Resource},
			Verbs:     []string{"create", "get", "list", "watch", "update", "delete"},
		},
		{
			APIGroups:     []string{""},
			Resources:     []string{"configmaps"},
			ResourceNames: []string{definitions.ConfigMapName},
			Verbs:         definitions.Verbs,
		},
	}
}
