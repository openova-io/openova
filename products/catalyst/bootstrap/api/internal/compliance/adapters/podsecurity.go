package adapters

import (
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// CheckNamespacePodSecurityEnforced is the check of the pod security level of
// an Organization namespace (CMP-068), in platform/kyverno-policies/chart/model/checks.yaml.
const CheckNamespacePodSecurityEnforced = "namespace-pod-security-enforced"

const (
	labelOrganization = "openova.io/organization"
	labelEnforce      = "pod-security.kubernetes.io/enforce"
)

// PodSecurity reads the namespaces of a cluster. A namespace labelled
// openova.io/organization gives one finding of namespace-pod-security-enforced
// on itself: pass when its label pod-security.kubernetes.io/enforce is
// baseline or restricted, the levels at which the API server's Pod Security
// admission refuses a privileged Pod; fail otherwise. A namespace of no
// Organization gives none. The source is the evaluator, which every cluster's
// read model owns; the check is judged on each event of the namespace, with no
// timer.
type PodSecurity struct{}

// Kinds returns the informer kind of the namespaces.
func (PodSecurity) Kinds() []string { return []string{"namespace"} }

// Apply returns the one finding of an Organization namespace; nil for a
// deletion or a namespace of no Organization.
func (PodSecurity) Apply(ev k8scache.Event, _ compliance.Resolver) []compliance.Finding {
	if ev.Object == nil || ev.Type == k8scache.EventDeleted {
		return nil
	}
	labels := ev.Object.GetLabels()
	if labels[labelOrganization] == "" {
		return nil
	}
	name := ev.Object.GetName()
	level, set := labels[labelEnforce]
	f := compliance.Finding{
		Check: CheckNamespacePodSecurityEnforced, Source: compliance.SourceEvaluator,
		Subject:    compliance.SubjectKey{Cluster: ev.Cluster, Kind: "Namespace", Name: name},
		Result:     compliance.Pass,
		Message:    truncate("the namespace enforces the pod security level " + level),
		Evidence:   compliance.ObjectRef{APIVersion: "v1", Kind: "Namespace", Name: name},
		Properties: map[string]string{"enforce": level},
		ObservedAt: ev.At,
	}
	switch {
	case level == "baseline" || level == "restricted":
	case !set:
		f.Result = compliance.Fail
		f.Message = "the namespace has no label " + labelEnforce + ": a privileged Pod is admitted"
	case level == "":
		f.Result = compliance.Fail
		f.Message = "the namespace's label " + labelEnforce + " is empty: a privileged Pod is admitted"
	default:
		f.Result = compliance.Fail
		f.Message = truncate("the namespace enforces the pod security level " + level + ", below baseline: a privileged Pod is admitted")
	}
	return []compliance.Finding{f}
}
