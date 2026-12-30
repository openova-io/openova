package correlate

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/products/ops-records/internal/ids"
	"github.com/openova-io/openova/products/ops-records/internal/store"
)

// The problem-manager's decisions about an incident that repeats a resolved one.
const (
	ProblemLink = "link" // the incident is linked to a problem record, an offered one or a new one
	ProblemNone = "none" // nothing is written
)

// ProblemNew is the problem identifier of a link that opens a new problem record.
const ProblemNew = "new"

// TaskLinkProblem names the problem-manager's task in its request.
const TaskLinkProblem = "link-problem"

// Timeline entries of problem links.
const (
	EventProblemLinked   = "problem_linked"
	EventProblemUnlinked = "problem_unlinked"
)

// MaxRecurrenceCandidates is the most resolved incidents a recurrence offers, the most
// recently resolved first.
const MaxRecurrenceCandidates = 5

// Recurrence is a root incident, open or mitigated and linked to no problem record, that holds
// an open signal with the fingerprint of a cleared signal of a resolved incident: the same
// problem was reported again after it was resolved.
type Recurrence struct {
	Organization string
	Incident     store.Incident
	Fingerprints []string         // the repeated fingerprints, sorted
	Resolved     []store.Incident // the resolved incidents it repeats, the most recently resolved first
	Problems     []store.Problem  // the problem records of Resolved, in that order, each once
}

// Subject names the recurrence by its incident.
func (r Recurrence) Subject() string { return r.Incident.ID }

// ProblemIncident is the recurring incident, as the problem-manager is shown it.
type ProblemIncident struct {
	IncidentID   string    `json:"incidentId"`
	Title        string    `json:"title"`
	Severity     int       `json:"severity"`
	State        string    `json:"state"`
	OpenedAt     time.Time `json:"openedAt"`
	Fingerprints []string  `json:"fingerprints"`
}

// ResolvedIncident is a resolved incident the recurring one repeats. ProblemID is empty when
// it is linked to no problem record.
type ResolvedIncident struct {
	IncidentID string    `json:"incidentId"`
	Title      string    `json:"title"`
	ResolvedAt time.Time `json:"resolvedAt"`
	ProblemID  string    `json:"problemId"`
}

// ProblemRecord is a problem record the problem-manager may link to.
type ProblemRecord struct {
	ProblemID string `json:"problemId"`
	Title     string `json:"title"`
	State     string `json:"state"`
}

// ProblemRequest is the question to the problem-manager about one recurrence.
type ProblemRequest struct {
	Task         string             `json:"task"` // TaskLinkProblem
	Organization string             `json:"organization"`
	Incident     ProblemIncident    `json:"incident"`
	Resolved     []ResolvedIncident `json:"resolved"`
	Problems     []ProblemRecord    `json:"problems"`
	Allowed      []string           `json:"allowed"`
}

// ProblemAnswer is a decision about a recurrence, in the form of the problem-manager's answer.
// For link, ProblemID is an offered problem record or ProblemNew and RecurrenceOf an offered
// resolved incident; for none both are empty.
type ProblemAnswer struct {
	Decision     string `json:"decision"`
	ProblemID    string `json:"problemId"`
	RecurrenceOf string `json:"recurrenceOf"`
	Reason       string `json:"reason"`
}

// Linked is what a problem link wrote.
type Linked struct {
	Organization     string `json:"organization"`
	Decision         string `json:"decision"`
	IncidentID       string `json:"incidentId"`
	ProblemID        string `json:"problemId,omitempty"`
	Created          bool   `json:"created,omitempty"`          // the link opened the problem record
	RecurrenceOf     string `json:"recurrenceOf,omitempty"`     // the resolved incident it repeats
	LinkedRecurrence bool   `json:"linkedRecurrence,omitempty"` // the link also linked that incident
	Note             string `json:"note,omitempty"`
}

// FindRecurrences returns the recurrences of every Organization (organization empty) or of
// one, in the order of LoadRoots.
func FindRecurrences(ctx context.Context, r store.Reader, organization string) ([]Recurrence, error) {
	roots, err := LoadRoots(ctx, r, organization)
	if err != nil {
		return nil, err
	}
	var out []Recurrence
	for _, v := range roots {
		if v.Incident.ProblemID != "" {
			continue
		}
		rec, found, err := recurrenceOf(ctx, r, v)
		if err != nil {
			return out, err
		}
		if found {
			out = append(out, rec)
		}
	}
	return out, nil
}

func recurrenceOf(ctx context.Context, r store.Reader, v IncidentView) (Recurrence, bool, error) {
	x := v.Incident
	rec := Recurrence{Organization: x.Organization, Incident: x}
	resolved := map[string]store.Incident{}
	fps := map[string]bool{}
	for _, s := range v.Signals {
		if s.State != store.SignalOpen {
			continue
		}
		cleared, err := r.ListSignals(ctx, store.SignalFilter{Organization: x.Organization, Fingerprint: s.Fingerprint,
			State: store.SignalCleared, Limit: store.MaxLimit})
		if err != nil {
			return rec, false, err
		}
		for _, c := range cleared {
			if c.IncidentID == "" {
				continue
			}
			in, err := root(ctx, r, x.Organization, c.IncidentID)
			if err != nil {
				return rec, false, err
			}
			// The incident itself is open or mitigated, so a root that is resolved is another one.
			if in.State != store.IncidentResolved || in.ResolvedAt.After(s.LastSeen) {
				continue
			}
			resolved[in.ID] = in
			fps[s.Fingerprint] = true
		}
	}
	if len(resolved) == 0 {
		return rec, false, nil
	}
	for fp := range fps {
		rec.Fingerprints = append(rec.Fingerprints, fp)
	}
	sort.Strings(rec.Fingerprints)
	for _, in := range resolved {
		rec.Resolved = append(rec.Resolved, in)
	}
	sort.Slice(rec.Resolved, func(i, j int) bool {
		a, b := rec.Resolved[i], rec.Resolved[j]
		if !a.ResolvedAt.Equal(*b.ResolvedAt) {
			return a.ResolvedAt.After(*b.ResolvedAt)
		}
		return a.ID < b.ID
	})
	if len(rec.Resolved) > MaxRecurrenceCandidates {
		rec.Resolved = rec.Resolved[:MaxRecurrenceCandidates]
	}
	seen := map[string]bool{}
	for _, in := range rec.Resolved {
		if in.ProblemID == "" || seen[in.ProblemID] {
			continue
		}
		seen[in.ProblemID] = true
		p, err := r.GetProblem(ctx, x.Organization, in.ProblemID)
		if err != nil {
			return rec, false, err
		}
		rec.Problems = append(rec.Problems, p)
	}
	return rec, true, nil
}

// ProblemRule is the rule result for a recurrence: link to the problem record of the most
// recently resolved incident that has one, or else open a new problem record for the most
// recently resolved incident.
func ProblemRule(rec Recurrence) ProblemAnswer {
	for _, in := range rec.Resolved {
		if in.ProblemID != "" {
			return ProblemAnswer{Decision: ProblemLink, ProblemID: in.ProblemID, RecurrenceOf: in.ID,
				Reason: "rule: repeats " + in.ID + ", which is linked to " + in.ProblemID}
		}
	}
	return ProblemAnswer{Decision: ProblemLink, ProblemID: ProblemNew, RecurrenceOf: rec.Resolved[0].ID,
		Reason: "rule: repeats " + rec.Resolved[0].ID + ", which is linked to no problem record"}
}

// PrepareRecurrence builds the problem-manager's request about rec and the rule result.
func PrepareRecurrence(rec Recurrence) (ProblemRequest, ProblemAnswer) {
	x := rec.Incident
	req := ProblemRequest{Task: TaskLinkProblem, Organization: rec.Organization,
		Incident: ProblemIncident{IncidentID: x.ID, Title: x.Title, Severity: x.Severity, State: x.State,
			OpenedAt: x.OpenedAt, Fingerprints: rec.Fingerprints},
		Resolved: make([]ResolvedIncident, 0, len(rec.Resolved)),
		Problems: make([]ProblemRecord, 0, len(rec.Problems)),
		Allowed:  []string{ProblemLink, ProblemNone}}
	for _, in := range rec.Resolved {
		req.Resolved = append(req.Resolved, ResolvedIncident{IncidentID: in.ID, Title: in.Title,
			ResolvedAt: *in.ResolvedAt, ProblemID: in.ProblemID})
	}
	for _, p := range rec.Problems {
		req.Problems = append(req.Problems, ProblemRecord{ProblemID: p.ID, Title: p.Title, State: p.State})
	}
	return req, ProblemRule(rec)
}

// Linker writes problem links.
type Linker struct {
	// NewProblemID makes the identifier of a new problem record. Nil means ids.NewProblem.
	NewProblemID func() string
}

// Apply writes a for the recurrence rec in the transaction tx, as the actor by:
//
//   - none writes nothing.
//   - link needs a resolved incident of rec and a problem record of rec or ProblemNew, or it
//     returns an error wrapping ErrBadDecision and writes nothing.
//   - When the incident, read again in tx, is linked to a problem record already, nothing is
//     written: a person or an earlier decision linked it.
//   - ProblemNew opens a problem record titled as the resolved incident, unless that incident,
//     read again in tx, is linked to one by now: then the link is to that one.
//   - The incident is linked, with an entry problem_linked; the resolved incident is linked too
//     when it is linked to none, with an entry problem_linked of its own.
func (l Linker) Apply(ctx context.Context, tx store.Tx, rec Recurrence, a ProblemAnswer, by Actor,
	now time.Time) (Linked, error) {
	out := Linked{Organization: rec.Organization, Decision: a.Decision, IncidentID: rec.Incident.ID}
	if by.Kind != store.ByRules && by.Kind != store.ByAgent || by.Name == "" {
		return out, fmt.Errorf("%w: actor %q %q", ErrBadDecision, by.Kind, by.Name)
	}
	switch a.Decision {
	case ProblemNone:
		return out, nil
	case ProblemLink:
	default:
		return out, fmt.Errorf("%w: decision %q", ErrBadDecision, a.Decision)
	}
	offeredIncident, offeredProblem := false, a.ProblemID == ProblemNew
	for _, in := range rec.Resolved {
		offeredIncident = offeredIncident || in.ID == a.RecurrenceOf
	}
	for _, p := range rec.Problems {
		offeredProblem = offeredProblem || p.ID == a.ProblemID
	}
	if !offeredIncident || !offeredProblem {
		return out, fmt.Errorf("%w: link %q of %q is not offered", ErrBadDecision, a.ProblemID, a.RecurrenceOf)
	}
	x, err := tx.GetIncident(ctx, rec.Organization, rec.Incident.ID)
	if err != nil {
		return out, err
	}
	if x.ProblemID != "" {
		out.Note = "the incident is linked to " + x.ProblemID + " already"
		return out, nil
	}
	prior, err := tx.GetIncident(ctx, rec.Organization, a.RecurrenceOf)
	if err != nil {
		return out, err
	}
	out.RecurrenceOf = prior.ID
	problemID := a.ProblemID
	if problemID == ProblemNew && prior.ProblemID != "" {
		problemID = prior.ProblemID
		out.Note = prior.ID + " is linked to " + problemID + " by now"
	}
	if problemID == ProblemNew {
		newID := l.NewProblemID
		if newID == nil {
			newID = ids.NewProblem
		}
		p := store.Problem{ID: newID(), Organization: rec.Organization, Title: prior.Title,
			Statement: fmt.Sprintf("%s repeats %s, resolved at %s (%s).", x.ID, prior.ID,
				prior.ResolvedAt.UTC().Format(time.RFC3339), strings.Join(rec.Fingerprints, ", ")),
			State: store.ProblemOpen, CreatedAt: now}
		if err := tx.InsertProblem(ctx, p); err != nil {
			return out, err
		}
		problemID, out.Created = p.ID, true
	} else if _, err := tx.GetProblem(ctx, rec.Organization, problemID); err != nil {
		return out, err
	}
	out.ProblemID = problemID
	x.ProblemID = problemID
	if err := tx.UpdateIncident(ctx, x); err != nil {
		return out, err
	}
	if err := appendEvent(ctx, tx, x, now, by, EventProblemLinked, map[string]any{"problemId": problemID,
		"recurrenceOf": prior.ID, "created": out.Created, "reason": a.Reason}); err != nil {
		return out, err
	}
	if prior.ProblemID != "" {
		return out, nil
	}
	prior.ProblemID = problemID
	if err := tx.UpdateIncident(ctx, prior); err != nil {
		return out, err
	}
	out.LinkedRecurrence = true
	return out, appendEvent(ctx, tx, prior, now, by, EventProblemLinked, map[string]any{"problemId": problemID,
		"recurrence": x.ID, "created": out.Created, "reason": a.Reason})
}

// Unlink removes the links l wrote that are still in place, each with an entry
// problem_unlinked. A problem record the link opened stays: records are never deleted. It
// reports whether it wrote anything.
func Unlink(ctx context.Context, tx store.Tx, l Linked, by Actor, now time.Time) (bool, error) {
	if l.ProblemID == "" {
		return false, nil
	}
	targets := []string{l.IncidentID}
	if l.LinkedRecurrence {
		targets = append(targets, l.RecurrenceOf)
	}
	wrote := false
	for _, id := range targets {
		in, err := tx.GetIncident(ctx, l.Organization, id)
		if err != nil {
			return wrote, err
		}
		if in.ProblemID != l.ProblemID {
			continue
		}
		in.ProblemID = ""
		if err := tx.UpdateIncident(ctx, in); err != nil {
			return wrote, err
		}
		if err := appendEvent(ctx, tx, in, now, by, EventProblemUnlinked, map[string]any{"problemId": l.ProblemID}); err != nil {
			return wrote, err
		}
		wrote = true
	}
	return wrote, nil
}

// ProblemEngine is the rule path of problem links: it links every recurrence by its rule
// result, without any agent. Tick may be called from several goroutines; one call runs at a
// time.
type ProblemEngine struct {
	Store  store.Store
	Linker Linker
	Now    func() time.Time // nil means time.Now

	mu sync.Mutex
}

// Tick links every recurrence, each in its own transaction, and returns what was written, in
// the order of FindRecurrences. A linked incident is no longer a recurrence, so a second call
// finds nothing.
func (e *ProblemEngine) Tick(ctx context.Context) ([]Linked, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if e.Now != nil {
		now = e.Now()
	}
	recs, err := FindRecurrences(ctx, e.Store, "")
	if err != nil {
		return nil, err
	}
	var out []Linked
	for _, rec := range recs {
		var res Linked
		err := e.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			var err error
			res, err = e.Linker.Apply(ctx, tx, rec, ProblemRule(rec), Rules, now)
			return err
		})
		if err != nil {
			return out, fmt.Errorf("correlate: recurrence %s/%s: %w", rec.Organization, rec.Subject(), err)
		}
		out = append(out, res)
	}
	return out, nil
}
