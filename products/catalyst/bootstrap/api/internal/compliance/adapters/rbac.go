package adapters

import (
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// RBAC reads the RbacAssessmentReport objects (of a Role) and the
// ClusterRbacAssessmentReport objects (of a ClusterRole) of the scanner. Each
// gives one finding of rbac-no-critical on the role it names: fail when the
// report lists a failed check of severity critical or high, pass otherwise.
// The finding of a ClusterRole carries the property ownerSide sovereign: a
// cluster role is the Sovereign's to fix, while the check's ownerSide in the
// model, organization, holds for a Role of a namespace.
type RBAC struct{}

// Kinds returns the informer kinds of the two role assessment reports.
func (RBAC) Kinds() []string { return []string{"rbacassessmentreport", "clusterrbacassessmentreport"} }

// ReadsModel: the reports are applied again after a model event (ConfigAudit).
func (RBAC) ReadsModel() {}

// Apply returns the one finding of the report; nil for a deletion, a report
// of another group or one that names no Role or ClusterRole.
func (RBAC) Apply(ev k8scache.Event, _ compliance.Resolver) []compliance.Finding {
	kind, ns, name, ok := scannedBy(ev)
	if !ok || (kind != "Role" && kind != "ClusterRole") {
		return nil
	}
	if kind == "ClusterRole" {
		ns = ""
	}
	failed := failedChecks(ev.Object)
	ids := append(append([]string{}, failed["critical"]...), failed["high"]...)
	f := judged(ev, CheckRBACNoCritical, SourceTrivyRBAC, compliance.SubjectKey{Cluster: ev.Cluster, Namespace: ns, Kind: kind, Name: name},
		ids, "critical or high checks of the role assessment")
	if kind == "ClusterRole" {
		f.Properties["ownerSide"] = "sovereign"
	}
	return []compliance.Finding{f}
}
