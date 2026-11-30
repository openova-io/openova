package decisions

// The engine exception of a waiver on an enforcing policy (CMP-083). The
// approval commit of route R10 adds the file exceptions/<decision name>.yaml
// to every region's policy folder when the waiver thereby becomes active, the
// check's source is kyverno and the policy's live mode is enforce; Flux
// applies it in each region. The commit of a revocation (R11) deletes it, and
// the sweep of expiry.go deletes every exception whose decision is no longer
// active. Nothing here writes to a cluster.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/adapters"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

const (
	// ExceptionAPIVersion and ExceptionKind are the engine's exception object.
	ExceptionAPIVersion = "policies.kyverno.io/v1"
	ExceptionKind       = "PolicyException"
	// ExceptionNamespace is the only namespace in which the engine honours an
	// exception (features.policyExceptions.namespace of platform/kyverno/chart);
	// the policy chart creates it.
	ExceptionNamespace = "catalyst-policy-exceptions"
	// ExceptionDir is the folder of the exception files in a region's policy folder.
	ExceptionDir = "exceptions/"
	// DecisionLabel names the decision an exception is rendered from.
	DecisionLabel = "catalyst.openova.io/decision"
	// ExpiresAtAnnotation carries the decision's expiresAt. It is a record for
	// a reader: the engine ends the exception only when the file is deleted.
	ExpiresAtAnnotation = "catalyst.openova.io/expires-at"
	// ValidatingPolicyKind is the policy kind an exception refers to.
	ValidatingPolicyKind = "ValidatingPolicy"
)

// policyDir is the policy folder of a region, relative to the region's folder.
const policyDir = "platform/" + compliance.PolicyModule + "/"

// RenderException returns the PolicyException of the waiver d on the policy
// named after its check, of kind policyKind: in ExceptionNamespace, named and
// labelled after the decision, with the decision's expiresAt as an
// annotation and one match condition, ScopeExpression. compliance.Serialize
// adds the label, the change identifier and the annotation of a policy file.
//
// The exception carries no time condition and no spec.expiresAt: on the
// engine line 1.19 the engine refuses an exception whose match condition
// calls time.now() when it is created, and it honoured spec.expiresAt 300 s
// after its time (spike CMP-S1, questions 4 and its follow-up). So the
// exception ends when the commit that follows the end of the waiver deletes
// the file (Sweep).
func RenderException(d Decision, policyKind string) (*unstructured.Unstructured, error) {
	s := d.Spec
	switch {
	case !nameRE.MatchString(d.Name):
		return nil, fmt.Errorf("decisions: %q is not a decision name", d.Name)
	case s.Decision != Waive:
		return nil, fmt.Errorf("decisions: %s is not a waiver", d.Name)
	case policyKind != ValidatingPolicyKind:
		return nil, fmt.Errorf("decisions: an exception refers to a %s, not a %q", ValidatingPolicyKind, policyKind)
	case s.Target.Check == "":
		return nil, fmt.Errorf("decisions: %s names no check", d.Name)
	case s.ExpiresAt == nil:
		return nil, fmt.Errorf("decisions: %s has no expiresAt", d.Name)
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": ExceptionAPIVersion,
		"kind":       ExceptionKind,
		"metadata": map[string]interface{}{
			"name":        d.Name,
			"namespace":   ExceptionNamespace,
			"labels":      map[string]interface{}{DecisionLabel: d.Name},
			"annotations": map[string]interface{}{ExpiresAtAnnotation: s.ExpiresAt.UTC().Format(time.RFC3339)},
		},
		"spec": map[string]interface{}{
			"policyRefs":      []interface{}{map[string]interface{}{"name": s.Target.Check, "kind": policyKind}},
			"matchConditions": []interface{}{map[string]interface{}{"name": "scope", "expression": ScopeExpression(s)}},
		},
	}}, nil
}

// ScopeExpression is the CEL condition that holds for an object inside the
// target of s, the subjects Covers holds and the objects that make them:
//
//	every namespace      true
//	a namespace N        object.metadata.?namespace.orValue('') == 'N'
//	a Deployment W       the namespace clause && (the Deployment, its ReplicaSets W-<hash>, their Pods)
//	a StatefulSet, a DaemonSet or a Job W
//	                     the namespace clause && (the object, its Pods)
//	a CronJob W          the namespace clause && (the CronJob, its Jobs W-<n>, their Pods)
//	another kind K W     the namespace clause && (the object, its kind in lower case)
//
// The namespace clause is left out when the target holds every namespace (no
// namespace and no organization, as Covers reads it). A kind is read without
// regard to case, as Covers reads it: a kind of the table by its name there,
// another by object.kind.lowerAscii() against the kind in lower case. Names
// are written as CEL string literals, and escaped for a regular expression
// where one is matched.
func ScopeExpression(s Spec) string {
	t := s.Target
	var clauses []string
	if t.Namespace != "" || s.Organization != "" {
		clauses = append(clauses, "object.metadata.?namespace.orValue('') == "+celString(t.Namespace))
	}
	if t.Kind != "" {
		clauses = append(clauses, workloadClause(t.Kind, t.Name))
	}
	if len(clauses) == 0 {
		return "true"
	}
	return strings.Join(clauses, " && ")
}

// workloadKinds are the kinds of the table of ScopeExpression, by their name
// in lower case.
var workloadKinds = map[string]string{"deployment": "Deployment", "statefulset": "StatefulSet", "daemonset": "DaemonSet", "job": "Job", "cronjob": "CronJob"}

// workloadClause is the clause of one workload of ScopeExpression.
func workloadClause(kind, name string) string {
	w := celString(name)
	re := func(suffix string) string { return celString("^" + regexp.QuoteMeta(name) + suffix) }
	self := func(k string) string {
		return "(object.kind == " + celString(k) + " && object.metadata.name == " + w + ")"
	}
	pod := func(owner string) string {
		return "(object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, " + owner + "))"
	}
	k, known := workloadKinds[strings.ToLower(kind)]
	switch {
	case !known:
		return "(object.kind.lowerAscii() == " + celString(strings.ToLower(kind)) + " && object.metadata.name == " + w + ")"
	case k == "Deployment":
		hash := re("-[a-z0-9]{6,10}$")
		return "(" + self(k) + " || (object.kind == 'ReplicaSet' && object.metadata.name.matches(" + hash + ")) || " +
			pod("o.kind == 'ReplicaSet' && o.name.matches("+hash+")") + ")"
	case k == "CronJob":
		job := re("-[0-9]+$")
		return "(" + self(k) + " || (object.kind == 'Job' && object.metadata.name.matches(" + job + ")) || " +
			pod("o.kind == 'Job' && o.name.matches("+job+")") + ")"
	}
	return "(" + self(k) + " || " + pod("o.kind == "+celString(k)+" && o.name == "+w) + ")"
}

// celString is s as a CEL string literal in single quotes: a backslash and a
// single quote are escaped, and a control character is written as \xHH.
func celString(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		switch {
		case r == '\\' || r == '\'':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// exceptionRel is the exception file of a decision, below the policy folder.
func exceptionRel(name string) string { return ExceptionDir + name + ".yaml" }

// checkSource is the source of a check of the cluster's model object named
// default; "" when the model or the check is not there.
func (s *Source) checkSource(cluster, check string) string {
	if s == nil || s.store == nil {
		return ""
	}
	objs, _, err := s.store.List(cluster, k8scache.KindComplianceModel, nil)
	if err != nil {
		return ""
	}
	for _, o := range objs {
		if o.GetName() != compliance.ModelObjectName {
			continue
		}
		checks, _, _ := unstructured.NestedSlice(o.Object, "spec", "checks")
		for _, c := range checks {
			if m, ok := c.(map[string]interface{}); ok && m["id"] == check {
				src, _ := m["source"].(string)
				return src
			}
		}
	}
	return ""
}

// enginePolicy is the policy an exception of check refers to in the cluster
// and its live mode: the ValidatingPolicy named after the check, when the
// check's source is kyverno and the cluster's cache holds that object. kind
// is "" otherwise.
func (s *Source) enginePolicy(cluster, check string) (kind, mode string) {
	if s.checkSource(cluster, check) != string(compliance.SourceKyverno) {
		return "", ""
	}
	objs, _, err := s.store.List(cluster, k8scache.KindValidatingPolicy, nil)
	if err != nil {
		return "", ""
	}
	for _, o := range objs {
		if o.GetName() == check && o.GetNamespace() == "" && o.GetKind() == ValidatingPolicyKind {
			if m, ok := (adapters.PolicyMode{}).Mode(o); ok {
				return ValidatingPolicyKind, m
			}
		}
	}
	return "", ""
}

// approvalException is the exception file that the approval commit adds for
// next (R10): when next is active at now, the check's source is kyverno and
// the policy's live mode in the cluster is enforce. None otherwise.
func (rt *Routes) approvalException(cluster string, next Decision, p Policy, now time.Time) ([]policyFile, error) {
	if State(next.Spec, p, now) != StateActive {
		return nil, nil
	}
	kind, mode := rt.Source.enginePolicy(cluster, next.Spec.Target.Check)
	if kind == "" || mode != adapters.ModeEnforce {
		return nil, nil
	}
	obj, err := RenderException(next, kind)
	if err != nil {
		return nil, err
	}
	return []policyFile{{rel: exceptionRel(next.Name), obj: obj}}, nil
}

// revocationException deletes the exception file of a decision in the
// revocation commit (R11), when the first region holds one.
func (rt *Routes) revocationException(ctx context.Context, name string) ([]policyFile, error) {
	regions, err := compliance.Regions(ctx, rt.Git, rt.FQDN)
	if err != nil {
		return nil, err
	}
	_, sha, err := rt.Git.Read(ctx, compliance.PolicyScope(rt.FQDN, regions), compliance.FleetRepo, rt.regionFile(regions[0], exceptionRel(name)))
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return []policyFile{{rel: exceptionRel(name), ifMatch: sha}}, nil
}

// AddExceptions is the commit that a switch of a policy to enforce (route
// R7) makes after its own: the exception file of every waiver of the check
// of that name that is active in the cluster's cache, in every region's
// folder, in one commit by author. The check's source must be kyverno and the
// cluster must hold a ValidatingPolicy of that name; its mode is not read,
// for the switch's own commit may not be applied yet. With no such waiver
// nothing is committed (Committed false).
func (rt *Routes) AddExceptions(ctx context.Context, cluster, policy string, author Identity) (gitwrite.Result, error) {
	if rt.Git == nil || rt.FQDN == "" {
		return gitwrite.Result{}, fmt.Errorf("%w: the commit library is not configured", gitwrite.ErrUnavailable)
	}
	p := rt.Source.Policy(cluster)
	if !p.Loaded || !p.Configured {
		return gitwrite.Result{}, fmt.Errorf("decisions: the model of cluster %s gives no state of a waiver", cluster)
	}
	kind, _ := rt.Source.enginePolicy(cluster, policy)
	if kind == "" {
		return gitwrite.Result{}, fmt.Errorf("decisions: cluster %s holds no %s %s of a check of source kyverno", cluster, ValidatingPolicyKind, policy)
	}
	now := rt.instant()
	var add []policyFile
	var next time.Time
	for _, d := range rt.Source.Decisions(cluster) {
		if d.Spec.Target.Check != policy || State(d.Spec, p, now) != StateActive {
			continue
		}
		obj, err := RenderException(d, kind)
		if err != nil {
			return gitwrite.Result{}, err
		}
		add = append(add, policyFile{rel: exceptionRel(d.Name), obj: obj})
		if next.IsZero() || d.Spec.ExpiresAt.Before(next) {
			next = *d.Spec.ExpiresAt
		}
	}
	if len(add) == 0 {
		return gitwrite.Result{}, nil
	}
	changeID := gitwrite.NewChangeID()
	files, err := serializeAll(changeID, add)
	if err != nil {
		return gitwrite.Result{}, err
	}
	if _, err := compliance.EnsurePolicyFiles(ctx, rt.Git, rt.FQDN); err != nil && !gitwrite.IsConflict(err) {
		return gitwrite.Result{}, err
	}
	res, err := rt.commit(ctx, files, gitwrite.Change{Summary: "Add engine exceptions of policy " + policy, ChangeID: changeID, Via: gitwrite.ViaAPI,
		Author: gitwrite.Identity{Name: author.Name, Email: author.Email}, Trailers: map[string]string{"Policy": policy}})
	if err == nil {
		rt.armSweep(next)
	}
	return res, err
}
