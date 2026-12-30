// continuity.go — check continuity-healthy of the compliance model (CMP-113).
//
// One row per Application, the subject, that a Continuum governs, on axis
// resilience, read from the status the continuum controller writes on that
// Continuum (status.phase, status.converged, status.primaryRegion and
// status.desiredPrimaryRegion):
//
//   - pass when the phase is Healthy and the Continuum is converged (the
//     committed Primary is the desired one the status states);
//   - fail when the phase is Degraded or Failed;
//   - warn while the phase is Pending, Transitioning or Unknown, while it is
//     Healthy and not converged, and while the Continuum states no phase yet:
//     the group is moving or has not concluded, which is neither held nor
//     broken.
//
// The desired Primary is status.desiredPrimaryRegion, the region the
// controller computes converged against; spec.desiredPrimaryRegion is read
// only when the status names none, and such a Continuum is never converged
// (ContinuumPrimaries).
//
// An Application no Continuum governs has a skip row, not applicable: an
// Application in one region has no continuity to judge, as backup-recent says
// skip for a subject no schedule covers. When several Continuums name the
// same Application, the row is the worst of them (fail, then warn, then pass;
// ties by namespace and name). When the Continuum kind cannot be listed (a
// Sovereign without bp-continuum does not serve its definition, so the cache
// has no informer of it) the row is error: the kind is unread and the check
// not measured, never "no Continuum governs".
//
// spec.applicationRef is "<namespace>/<name>"; a bare name (written by the
// older platform charts) names an Application in the Continuum's own
// namespace. The application-controller renders the Continuum from the
// Application and writes the ref from the Application's own name, so a ref
// does not change in place; were it to, the Application it named before keeps
// its row until its own next event (the informers resync never).
package evaluators

import (
	"context"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
)

// CheckContinuityHealthy is the check of this evaluator.
const CheckContinuityHealthy = "continuity-healthy"

// The registry kinds this evaluator reads.
const (
	kindApplication = "application"
	kindContinuum   = "continuum"
)

// ContinuityEvaluator judges continuity-healthy on an Application.
type ContinuityEvaluator struct {
	now func() time.Time
}

// NewContinuityEvaluator returns the evaluator of continuity-healthy.
func NewContinuityEvaluator(cfg Config) *ContinuityEvaluator {
	cfg.defaults()
	return &ContinuityEvaluator{now: cfg.Now}
}

// Name is the check id.
func (*ContinuityEvaluator) Name() string { return CheckContinuityHealthy }

// Kinds are the registry kinds of the Application and of the Continuum.
func (*ContinuityEvaluator) Kinds() []string { return []string{kindApplication, kindContinuum} }

// Affected: an event of an Application affects the Application itself; an
// event of a Continuum affects the Application its spec.applicationRef names.
func (c *ContinuityEvaluator) Affected(_ Snapshot, ev Event) []SubjectKey {
	if ev.Object == nil {
		return nil
	}
	switch ev.Kind {
	case kindApplication:
		return itself(ev, c.Kinds())
	case kindContinuum:
		ns, name, ok := ContinuumApplication(ev.Object)
		if !ok {
			return nil
		}
		return []SubjectKey{{Kind: kindApplication, Namespace: ns, Name: name}}
	}
	return nil
}

// ContinuumApplication returns the namespace and the name of the Application
// a Continuum's spec.applicationRef names; false when it names none.
func ContinuumApplication(cr *unstructured.Unstructured) (namespace, name string, ok bool) {
	ref, _, _ := unstructured.NestedString(cr.Object, "spec", "applicationRef")
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", false
	}
	if ns, n, cut := strings.Cut(ref, "/"); cut {
		if ns == "" || n == "" || strings.Contains(n, "/") {
			return "", "", false
		}
		return ns, n, true
	}
	return cr.GetNamespace(), ref, true
}

// Primaries are the Primary regions of a Continuum as its status states them.
type Primaries struct {
	// Committed is status.primaryRegion, the region the group committed to.
	Committed string
	// Desired is status.desiredPrimaryRegion, the region the controller
	// computes converged against; spec.desiredPrimaryRegion only when the
	// status names none.
	Desired string
	// Stated reports that the status names the desired Primary.
	Stated bool
	// Converged is status.converged, and false whenever the status names no
	// desired Primary: a Desired read from the spec is never converged on.
	Converged bool
}

// ContinuumPrimaries reads the committed and the desired Primary of a
// Continuum, and whether it is converged, the one way the continuity check,
// the Resilience tab and the acceptance check all read them.
func ContinuumPrimaries(cr *unstructured.Unstructured) Primaries {
	committed, _, _ := unstructured.NestedString(cr.Object, "status", "primaryRegion")
	desired, _, _ := unstructured.NestedString(cr.Object, "status", "desiredPrimaryRegion")
	converged, _, _ := unstructured.NestedBool(cr.Object, "status", "converged")
	p := Primaries{Committed: committed, Desired: desired, Stated: desired != ""}
	if !p.Stated {
		p.Desired, _, _ = unstructured.NestedString(cr.Object, "spec", "desiredPrimaryRegion")
	}
	p.Converged = converged && p.Stated
	return p
}

// ContinuityVerdict is rule C on one Continuum: the result and the sentence
// that says why.
func ContinuityVerdict(cr *unstructured.Unstructured) (result Result, message string) {
	phase, _, _ := unstructured.NestedString(cr.Object, "status", "phase")
	p := ContinuumPrimaries(cr)
	said, _, _ := unstructured.NestedString(cr.Object, "status", "transition", "message")
	who := "the Continuum " + cr.GetNamespace() + "/" + cr.GetName()
	because := ""
	if said != "" {
		because = ": " + said
	}
	switch {
	case phase == "Healthy" && p.Converged:
		return ResultPass, who + " is Healthy and converged on the Primary " + orNone(p.Committed)
	case phase == "Degraded" || phase == "Failed":
		return ResultFail, who + " is " + phase + because
	case phase == "Healthy":
		return ResultWarn, who + " is Healthy but not converged: the committed Primary is " + orNone(p.Committed) + ", " + desiredSaid(p)
	case phase == "":
		return ResultWarn, who + " states no phase: the continuum controller has not reported on it"
	default:
		return ResultWarn, who + " is " + phase + because
	}
}

// orNone names a region, or says there is none.
func orNone(region string) string {
	if region == "" {
		return "(none committed)"
	}
	return region
}

// desiredSaid names the desired Primary and where it was read.
func desiredSaid(p Primaries) string {
	switch {
	case p.Stated:
		return "the desired one " + p.Desired
	case p.Desired != "":
		return "and the status names no desired Primary (the spec asks for " + p.Desired + ")"
	}
	return "and neither the status nor the spec names a desired Primary"
}

// rank orders the results: the worse, the higher.
func rank(result Result) int {
	switch result {
	case ResultFail:
		return 2
	case ResultWarn:
		return 1
	}
	return 0
}

// Evaluate returns the one row of an Application: rule C on the Continuum
// that governs it, skip when none does, or error when the Continuum kind is
// unread; nothing for another object.
func (c *ContinuityEvaluator) Evaluate(_ context.Context, snap Snapshot, target *unstructured.Unstructured) []SyntheticReport {
	if target == nil || snap == nil || target.GetKind() != "Application" || !strings.HasPrefix(target.GetAPIVersion(), "apps.openova.io/") {
		return nil
	}
	app := target.GetNamespace() + "/" + target.GetName()
	all, err := snap.List(kindContinuum, labels.Everything())
	if err != nil {
		return []SyntheticReport{{Policy: CheckContinuityHealthy, Rule: CheckContinuityHealthy, Result: ResultError,
			Message:    "the kind " + kindContinuum + " is unread (" + err.Error() + "): the continuity of the Application " + app + " is not measured",
			Resource:   resourceFor(target), Namespace: target.GetNamespace(), Time: reportTime(c.now),
			Properties: map[string]string{"unread": kindContinuum}}}
	}
	var pick *unstructured.Unstructured
	var result Result
	var message string
	for _, cr := range all {
		ns, name, ok := ContinuumApplication(cr)
		if !ok || ns != target.GetNamespace() || name != target.GetName() {
			continue
		}
		r, m := ContinuityVerdict(cr)
		if pick == nil || rank(r) > rank(result) || (rank(r) == rank(result) && keyLess(cr, pick)) {
			pick, result, message = cr, r, m
		}
	}
	if pick == nil {
		return []SyntheticReport{{Policy: CheckContinuityHealthy, Rule: CheckContinuityHealthy, Result: ResultSkip,
			Message:  "no Continuum governs the Application " + app + ": it has no continuity to judge",
			Resource: resourceFor(target), Namespace: target.GetNamespace(), Time: reportTime(c.now)}}
	}
	phase, _, _ := unstructured.NestedString(pick.Object, "status", "phase")
	p := ContinuumPrimaries(pick)
	group, _, _ := unstructured.NestedString(pick.Object, "status", "transition", "group")
	row := SyntheticReport{Policy: CheckContinuityHealthy, Rule: CheckContinuityHealthy, Result: result, Message: message,
		Resource: resourceFor(target), Namespace: target.GetNamespace(), Time: reportTime(c.now),
		Evidence: &ObjectRef{APIVersion: pick.GetAPIVersion(), Kind: pick.GetKind(), Namespace: pick.GetNamespace(), Name: pick.GetName()},
		Properties: map[string]string{"phase": phase, "converged": strconv.FormatBool(p.Converged), "primaryRegion": p.Committed,
			"desiredPrimaryRegion": p.Desired, "group": group}}
	return []SyntheticReport{row}
}

// keyLess orders two objects by namespace, then name.
func keyLess(a, b *unstructured.Unstructured) bool {
	if a.GetNamespace() != b.GetNamespace() {
		return a.GetNamespace() < b.GetNamespace()
	}
	return a.GetName() < b.GetName()
}
