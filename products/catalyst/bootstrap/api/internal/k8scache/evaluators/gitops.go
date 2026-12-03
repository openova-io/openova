// gitops.go — check gitops-in-sync of the compliance model (CMP-114).
//
// One row per Flux HelmRelease or Kustomization, the subject, on axis
// delivery, read from its Ready condition:
//
//   - pass when it is True;
//   - fail when it is False;
//   - error (not measured) while it is Unknown or absent: the controller has
//     not concluded, so nothing says the release is in sync or not.
//
// The pass row names no revision: a new revision that applies keeps the row.
package evaluators

import (
	"context"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// CheckGitOpsInSync is the check of this evaluator.
const CheckGitOpsInSync = "gitops-in-sync"

// gitOpsGroups are the API groups of the subjects, by kind.
var gitOpsGroups = map[string]string{"HelmRelease": "helm.toolkit.fluxcd.io/", "Kustomization": "kustomize.toolkit.fluxcd.io/"}

// GitOpsEvaluator judges gitops-in-sync on a HelmRelease or a Kustomization.
type GitOpsEvaluator struct {
	now func() time.Time
}

// NewGitOpsEvaluator returns the evaluator of gitops-in-sync.
func NewGitOpsEvaluator(cfg Config) *GitOpsEvaluator {
	cfg.defaults()
	return &GitOpsEvaluator{now: cfg.Now}
}

// Name is the check id.
func (*GitOpsEvaluator) Name() string { return CheckGitOpsInSync }

// Kinds are the registry kinds of the two Flux objects.
func (*GitOpsEvaluator) Kinds() []string { return []string{"helmrelease", "kustomization"} }

// Affected: an event of a HelmRelease or a Kustomization affects the object itself.
func (g *GitOpsEvaluator) Affected(_ Snapshot, ev Event) []SubjectKey { return itself(ev, g.Kinds()) }

// Evaluate returns the one row of a HelmRelease or a Kustomization of Flux,
// nothing for another object.
func (g *GitOpsEvaluator) Evaluate(_ context.Context, _ Snapshot, target *unstructured.Unstructured) []SyntheticReport {
	if target == nil {
		return nil
	}
	if group, ok := gitOpsGroups[target.GetKind()]; !ok || !strings.HasPrefix(target.GetAPIVersion(), group) {
		return nil
	}
	ready, reason, message := conditionOf(target, "Ready")
	row := SyntheticReport{Policy: CheckGitOpsInSync, Rule: CheckGitOpsInSync, Resource: resourceFor(target),
		Namespace: target.GetNamespace(), Time: reportTime(g.now), Properties: map[string]string{"ready": ready, "reason": reason}}
	switch ready {
	case "True":
		row.Result = ResultPass
		row.Message = "the " + target.GetKind() + " is Ready"
	case "False":
		row.Result = ResultFail
		row.Message = "the " + target.GetKind() + " is not Ready: " + readyText(ready, reason, message)
	default:
		row.Result = ResultError
		row.Message = "the " + target.GetKind() + " has not concluded: " + readyText(ready, reason, message)
	}
	return []SyntheticReport{row}
}
