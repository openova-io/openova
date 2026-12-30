package accessintent

// What a grant row says. Requested is not granted: a row is in force only
// when the access controller of the primary region reports the grant Active
// for the spec it holds now (status.phase Active at the current generation),
// read from that region's own object, never from a commit having succeeded.

import (
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

type approvalRow struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// grantRow is one grant as the routes answer it.
type grantRow struct {
	Namespace       string        `json:"namespace"`
	Name            string        `json:"name"`
	Target          string        `json:"target"`
	Subject         string        `json:"subject"`
	Reason          string        `json:"reason"`
	Ticket          string        `json:"ticket,omitempty"`
	NotBefore       time.Time     `json:"notBefore"`
	NotAfter        time.Time     `json:"notAfter"`
	Approvals       []approvalRow `json:"approvals"`
	ApprovalsNeeded int           `json:"approvalsNeeded"`
	ApprovalForced  bool          `json:"approvalForced"`
	Suspended       bool          `json:"suspended"`
	SuspendReason   string        `json:"suspendReason,omitempty"`
	Phase           string        `json:"phase"` // the primary region's phase for the current spec; "" while it has none
	InForce         bool          `json:"inForce"`
	Message         string        `json:"message"`
	ChangeID        string        `json:"changeId"`
}

// grantOf is the grant of an object, or false when it does not parse.
func grantOf(o *unstructured.Unstructured) (*accessv1.AccessGrant, bool) {
	if o == nil {
		return nil, false
	}
	var g accessv1.AccessGrant
	if typed(o, &g) != nil {
		return nil, false
	}
	return &g, true
}

// current is the status of live when it describes live's own generation.
func current(live *accessv1.AccessGrant) (accessv1.AccessGrantStatus, bool) {
	if live == nil || live.Status.Phase == "" || live.Status.ObservedGeneration != live.Generation {
		return accessv1.AccessGrantStatus{}, false
	}
	return live.Status, true
}

// rowOf is the row of grant g (the spec as Git or the cache holds it) with
// the status of live, the primary region's object of the same change (nil
// when that region has not applied it), on target t (nil when absent). Its
// message is the first case of the switch that holds.
func rowOf(g *accessv1.AccessGrant, live *accessv1.AccessGrant, t *accessv1.AccessTarget, now time.Time) grantRow {
	r := grantRow{Namespace: g.Namespace, Name: g.Name, Target: g.Spec.TargetRef.Name, Subject: g.Spec.Subject.Email,
		Reason: g.Spec.Reason, Ticket: g.Spec.Ticket, NotBefore: g.Spec.Window.NotBefore.UTC(), NotAfter: g.Spec.Window.NotAfter.UTC(),
		Approvals: []approvalRow{}, ApprovalForced: g.ApprovalForced(), Suspended: g.Spec.Suspended, SuspendReason: g.Spec.SuspendReason,
		ChangeID: g.Annotations[intent.ChangeIDAnnotation]}
	for _, a := range g.Spec.Approvals {
		r.Approvals = append(r.Approvals, approvalRow{By: a.By, At: a.At.UTC()})
	}
	if t != nil {
		r.ApprovalsNeeded = g.ApprovalsNeeded(t)
	}
	st, ok := current(live)
	if ok {
		r.Phase = st.Phase
	}
	notAfter := r.NotAfter.Format(time.RFC3339)
	switch {
	case ok && st.Phase == accessv1.PhaseActive && !g.Spec.Suspended && now.Before(r.NotAfter):
		r.InForce, r.Message = true, "in force until "+notAfter
	case g.Spec.Suspended:
		r.Message = "suspended: " + g.Spec.SuspendReason
	case !now.Before(r.NotAfter):
		r.Message = "ended at " + notAfter
	case t == nil:
		r.Message = "invalid: the target " + r.Target + " does not exist"
	case ok && st.Phase == accessv1.PhaseInvalid:
		r.Message = "invalid: " + st.Reason
	case len(g.Spec.Approvals) < r.ApprovalsNeeded:
		r.Message = fmt.Sprintf("requested, %d of %d approvals given", len(g.Spec.Approvals), r.ApprovalsNeeded)
	default:
		r.Message = "approved, not yet in force"
		if now.Before(r.NotBefore) {
			r.Message += "; the window opens at " + r.NotBefore.Format(time.RFC3339)
		}
	}
	return r
}

// undecided is the refusal of a decision on a grant that is not pending, by
// its spec on the server's clock (the table of doc.go); nil when it is.
func undecided(g *accessv1.AccessGrant, live *accessv1.AccessGrant, t *accessv1.AccessTarget, now time.Time, by string) *refusal {
	const code = "not-pending"
	switch {
	case g.Spec.Suspended:
		return &refusal{409, code, "the grant is suspended; an approver resumes it"}
	case !now.Before(g.Spec.Window.NotAfter.Time):
		return &refusal{409, code, "the grant ended at " + g.Spec.Window.NotAfter.UTC().Format(time.RFC3339)}
	case t == nil:
		return &refusal{409, code, "the target " + g.Spec.TargetRef.Name + " does not exist"}
	}
	var given []string
	for _, a := range g.Spec.Approvals {
		if a.By == by {
			return &refusal{409, "already-approved", "the grant already holds an approval by " + by}
		}
		given = append(given, a.By)
	}
	if len(g.Spec.Approvals) >= g.ApprovalsNeeded(t) {
		msg := "the grant is already decided: it needs no approval"
		if len(given) > 0 {
			msg = "the grant is already decided: approved by " + strings.Join(given, ", ")
		}
		return &refusal{409, code, msg}
	}
	if st, ok := current(live); ok && st.Phase == accessv1.PhaseInvalid {
		return &refusal{409, code, "the grant is invalid: " + st.Reason}
	}
	return nil
}
