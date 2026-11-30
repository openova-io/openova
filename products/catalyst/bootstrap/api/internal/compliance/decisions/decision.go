// Package decisions is the ComplianceDecision kind of the compliance plane
// (CMP-081): a waiver of one check for one target, written to Git by the
// routes of this package and read back from the informer cache. Its state is
// derived, never stored (State); Source gives the read model the waived
// results, and Expiry changes them by push at the end of a waiver.
package decisions

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

const (
	// APIVersion and Kind of a decision object; its definition is
	// platform/kyverno-policies/chart/crds/compliancedecision.yaml.
	APIVersion = "compliance.openova.io/v1alpha1"
	Kind       = "ComplianceDecision"
	// Waive is the one decision of this package (CMP-085 adds remediate).
	Waive = "waive"
	// NamePrefix starts every decision name: "cd-" and the lower-cased
	// change identifier of the commit that created it.
	NamePrefix = "cd-"
	// Dir is the folder of the decision files in a region's policy folder.
	Dir = "decisions/"
)

// The states of a decision (State).
const (
	StateRevoked  = "revoked"
	StateRejected = "rejected"
	StatePending  = "pending"
	StateExpired  = "expired"
	StateActive   = "active"
)

// The verdicts of an approval.
const (
	VerdictApprove = "approve"
	VerdictReject  = "reject"
)

// Identity is a person, as the session names them.
type Identity struct {
	Email string `json:"email"`
	Name  string `json:"name"`
}

// Target is what a decision waives: a check, in a namespace ("" with no
// organization: every namespace), of one workload when Kind and Name are set.
type Target struct {
	Check     string `json:"check"`
	Namespace string `json:"namespace"`
	Kind      string `json:"kind,omitempty"`
	Name      string `json:"name,omitempty"`
}

// Reason is why a decision was asked for.
type Reason struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// Approval is one verdict of a person other than the requester.
type Approval struct {
	By      Identity  `json:"by"`
	At      time.Time `json:"at"`
	Verdict string    `json:"verdict"`
	Note    string    `json:"note,omitempty"`
}

// Revocation ends a decision.
type Revocation struct {
	By   Identity  `json:"by"`
	At   time.Time `json:"at"`
	Note string    `json:"note,omitempty"`
}

// Spec is the spec of a ComplianceDecision.
type Spec struct {
	Decision     string      `json:"decision"`
	Organization string      `json:"organization"`
	Target       Target      `json:"target"`
	Reason       Reason      `json:"reason"`
	RequestedBy  Identity    `json:"requestedBy"`
	RequestedAt  time.Time   `json:"requestedAt"`
	ExpiresAt    *time.Time  `json:"expiresAt,omitempty"`
	Approvals    []Approval  `json:"approvals"`
	Revoked      *Revocation `json:"revoked,omitempty"`
}

// Decision is one ComplianceDecision object.
type Decision struct {
	Name     string
	ChangeID string // the change identifier of the latest commit that changed the file
	Spec     Spec
}

// Parse reads a decision object. An object of another kind, or whose spec
// does not parse, is an error.
func Parse(obj *unstructured.Unstructured) (Decision, error) {
	if obj == nil || obj.GetAPIVersion() != APIVersion || obj.GetKind() != Kind {
		return Decision{}, fmt.Errorf("decisions: not a %s %s", APIVersion, Kind)
	}
	b, err := json.Marshal(obj.Object["spec"])
	if err != nil {
		return Decision{}, fmt.Errorf("decisions: %s: %w", obj.GetName(), err)
	}
	var s Spec
	if err := json.Unmarshal(b, &s); err != nil {
		return Decision{}, fmt.Errorf("decisions: %s: spec: %w", obj.GetName(), err)
	}
	return Decision{Name: obj.GetName(), ChangeID: obj.GetAnnotations()[intent.ChangeIDAnnotation], Spec: s}, nil
}

// Object returns the decision as an object without metadata other than its
// name; compliance.Serialize adds the label and the annotations of a policy file.
func (d Decision) Object() (*unstructured.Unstructured, error) {
	s := d.Spec
	if s.Approvals == nil {
		s.Approvals = []Approval{}
	}
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	spec := map[string]interface{}{}
	if err := json.Unmarshal(b, &spec); err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": APIVersion,
		"kind":       Kind,
		"metadata":   map[string]interface{}{"name": d.Name},
		"spec":       spec,
	}}, nil
}

// CheckRule is what the model says of one check for a waiver.
type CheckRule struct {
	Waivable bool
}

// Policy is the waivers block of a cluster's model and the waivable flag of
// each check. Configured is false when the model has no waivers block: then
// no waiver is ever active, and a request is refused.
type Policy struct {
	Loaded            bool // a ComplianceModel object named default was read
	Configured        bool
	RequiredApprovals int
	MaxDays           int
	ReasonCodes       []string
	Checks            map[string]CheckRule
}

// PolicyOf reads spec.waivers and spec.checks[].{id,waivable} of a
// ComplianceModel object; nil gives a Policy that is not loaded.
func PolicyOf(model *unstructured.Unstructured) Policy {
	p := Policy{Checks: map[string]CheckRule{}}
	if model == nil {
		return p
	}
	p.Loaded = true
	var raw struct {
		Waivers *struct {
			RequiredApprovals int      `json:"requiredApprovals"`
			MaxDays           int      `json:"maxDays"`
			ReasonCodes       []string `json:"reasonCodes"`
		} `json:"waivers"`
		Checks []struct {
			ID       string `json:"id"`
			Waivable *bool  `json:"waivable"`
		} `json:"checks"`
	}
	b, err := json.Marshal(model.Object["spec"])
	if err != nil || json.Unmarshal(b, &raw) != nil {
		return p
	}
	for _, c := range raw.Checks {
		p.Checks[c.ID] = CheckRule{Waivable: c.Waivable == nil || *c.Waivable}
	}
	if w := raw.Waivers; w != nil && w.RequiredApprovals >= 1 && w.MaxDays >= 1 {
		p.Configured, p.RequiredApprovals, p.MaxDays, p.ReasonCodes = true, w.RequiredApprovals, w.MaxDays, w.ReasonCodes
	}
	return p
}

// approvals counts the distinct identities, other than the requester, that
// approved; e-mail addresses are compared without regard to case.
func approvals(s Spec) int {
	requester := strings.ToLower(s.RequestedBy.Email)
	seen := map[string]bool{}
	for _, a := range s.Approvals {
		if e := strings.ToLower(a.By.Email); a.Verdict == VerdictApprove && e != requester {
			seen[e] = true
		}
	}
	return len(seen)
}

// State is the state of a decision at now, the first row that holds:
//
//	revoked   spec.revoked is present
//	rejected  an approval has verdict reject
//	expired   a waiver at or after its expiresAt (or with none), approved or not
//	pending   a waiver with fewer approvals than the policy requires
//	active    a waiver, approved and in time
//
// A decision of another kind has no state of this package: "".
func State(s Spec, p Policy, now time.Time) string {
	switch {
	case s.Revoked != nil:
		return StateRevoked
	}
	for _, a := range s.Approvals {
		if a.Verdict == VerdictReject {
			return StateRejected
		}
	}
	if s.Decision != Waive {
		return ""
	}
	switch {
	case s.ExpiresAt == nil || !now.Before(*s.ExpiresAt):
		return StateExpired
	case !p.Configured || approvals(s) < p.RequiredApprovals:
		return StatePending
	}
	return StateActive
}

// Final reports whether no request changes the state any more.
func Final(state string) bool {
	return state == StateRevoked || state == StateRejected || state == StateExpired
}

// Covers reports whether the target of s holds subject k for check: the
// same check; the target's namespace, or every namespace when the namespace
// and the organization are both ""; and, when the target names a workload,
// that workload (the kind without regard to case).
func (s Spec) Covers(k compliance.SubjectKey, check string) bool {
	t := s.Target
	switch {
	case t.Check != check:
		return false
	case (t.Namespace != "" || s.Organization != "") && k.Namespace != t.Namespace:
		return false
	case t.Kind != "" && (!strings.EqualFold(k.Kind, t.Kind) || k.Name != t.Name):
		return false
	}
	return true
}

// sameSubjects reports whether the targets of s and o hold the same subjects
// as Covers reads them, whatever the organization says: the API writes no
// organization without a namespace.
func (s Spec) sameSubjects(o Spec) bool {
	a, b := s.Target, o.Target
	return a.Check == b.Check && a.Namespace == b.Namespace && strings.EqualFold(a.Kind, b.Kind) && a.Name == b.Name
}

// Admit applies the four rules of the admission policy
// catalyst-compliance-decision (templates/decision-admission.yaml of the
// policy chart) to a write of next over old (nil for a create).
func Admit(old *Spec, next Spec) error {
	if old != nil {
		same := old.Decision == next.Decision && old.Organization == next.Organization && old.Target == next.Target &&
			old.Reason == next.Reason && old.RequestedBy == next.RequestedBy && old.RequestedAt.Equal(next.RequestedAt) &&
			(old.ExpiresAt == nil) == (next.ExpiresAt == nil) && (old.ExpiresAt == nil || old.ExpiresAt.Equal(*next.ExpiresAt)) &&
			(old.Revoked == nil || (next.Revoked != nil && old.Revoked.By == next.Revoked.By &&
				old.Revoked.At.Equal(next.Revoked.At) && old.Revoked.Note == next.Revoked.Note))
		if !same {
			return fmt.Errorf("immutable: decision, organization, target, reason, requestedBy, requestedAt and expiresAt never change, nor does a revocation once present")
		}
		if len(next.Approvals) < len(old.Approvals) {
			return fmt.Errorf("append-only: the old approvals must be a prefix of the new ones")
		}
		for i, a := range old.Approvals {
			if b := next.Approvals[i]; a.By != b.By || !a.At.Equal(b.At) || a.Verdict != b.Verdict || a.Note != b.Note {
				return fmt.Errorf("append-only: the old approvals must be a prefix of the new ones")
			}
		}
	}
	requester := strings.ToLower(next.RequestedBy.Email)
	for _, a := range next.Approvals {
		if strings.ToLower(a.By.Email) == requester {
			return fmt.Errorf("self-approval: an approval by the requester of the decision is refused")
		}
	}
	if next.Decision == Waive && (next.ExpiresAt == nil || !next.ExpiresAt.After(next.RequestedAt)) {
		return fmt.Errorf("expiry: a waiver needs expiresAt later than requestedAt")
	}
	return nil
}

// Source reads the decisions and the model of each cluster from the informer
// store. It is the compliance.Waivers of the read model.
type Source struct {
	store compliance.Lister
}

var _ compliance.Waivers = (*Source)(nil)

// NewSource returns a Source over store (the informer cache).
func NewSource(store compliance.Lister) *Source { return &Source{store: store} }

// Policy returns the policy of the cluster's model object named default.
func (s *Source) Policy(cluster string) Policy {
	if s == nil || s.store == nil {
		return PolicyOf(nil)
	}
	objs, _, err := s.store.List(cluster, k8scache.KindComplianceModel, nil)
	if err != nil {
		return PolicyOf(nil)
	}
	for _, o := range objs {
		if o.GetName() == compliance.ModelObjectName {
			return PolicyOf(o)
		}
	}
	return PolicyOf(nil)
}

// OrgOf is the Organization of a namespace of the cluster: the label of the
// cached Namespace object, "" when there is none.
func (s *Source) OrgOf(cluster, namespace string) string {
	return compliance.NewCacheResolver(s.store).Subject(compliance.SubjectKey{Cluster: cluster, Kind: "Namespace", Name: namespace}).Organization
}

// Decisions returns the decisions cached from the cluster, by name. An
// object that does not parse is left out; a cluster whose store does not
// hold the kind has none.
func (s *Source) Decisions(cluster string) []Decision {
	if s == nil || s.store == nil {
		return nil
	}
	objs, _, err := s.store.List(cluster, k8scache.KindComplianceDecision, nil)
	if err != nil {
		return nil
	}
	out := make([]Decision, 0, len(objs))
	for _, o := range objs {
		if d, err := Parse(o); err == nil {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Covers is the compliance.Covers of the cluster at now: waived for a subject
// and a waivable check inside the target of a waiver active at now.
func (s *Source) Covers(cluster string, now time.Time) compliance.Covers {
	p := s.Policy(cluster)
	var active []Spec
	for _, d := range s.Decisions(cluster) {
		if State(d.Spec, p, now) == StateActive && p.Checks[d.Spec.Target.Check].Waivable {
			active = append(active, d.Spec)
		}
	}
	if len(active) == 0 {
		return nil
	}
	return func(k compliance.SubjectKey, check string) compliance.Result {
		for _, d := range active {
			if d.Covers(k, check) {
				return compliance.Waived
			}
		}
		return ""
	}
}

// NextChange is the nearest instant after now at which the state of a
// waiver of the cluster changes a result with no new object: the expiresAt
// of a waiver active at now (the end of a pending one changes no result).
// Zero when there is none.
func (s *Source) NextChange(cluster string, now time.Time) time.Time {
	p := s.Policy(cluster)
	var next time.Time
	for _, d := range s.Decisions(cluster) {
		if State(d.Spec, p, now) == StateActive && (next.IsZero() || d.Spec.ExpiresAt.Before(next)) {
			next = *d.Spec.ExpiresAt
		}
	}
	return next
}
