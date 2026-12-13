package judge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openova-io/openova/products/ops-records/internal/correlate"
	"github.com/openova-io/openova/products/ops-records/internal/store"
)

// The problem-manager judge.
const (
	ProblemManager    = "problem-manager"     // its name in Policy.Judges and in timelines
	SubjectRecurrence = "incident_recurrence" // the subject kind of its questions
)

// ValidateProblemLink checks an answer of the problem-manager against the request it was
// offered, in this order; the first failure rejects the whole answer:
//
//  1. The answer is one JSON object with exactly the keys decision, problemId, recurrenceOf and
//     reason, each a string; decision is link or none.
//  2. The decision is one of the request's allowed decisions.
//  3. link names an offered resolved incident as recurrenceOf, and as problemId an offered
//     problem record or new; none names neither.
//  4. The reason is not blank.
//
// It returns the answer to apply.
func ValidateProblemLink(req correlate.ProblemRequest, answer json.RawMessage) (correlate.ProblemAnswer, error) {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrInvalidAnswer}, args...)...)
	}
	m, err := stringFields(answer, "decision", "problemId", "recurrenceOf", "reason")
	if err != nil {
		return correlate.ProblemAnswer{}, bad("%v", err)
	}
	a := correlate.ProblemAnswer{Decision: m["decision"], ProblemID: m["problemId"], RecurrenceOf: m["recurrenceOf"],
		Reason: m["reason"]}
	if a.Decision != correlate.ProblemLink && a.Decision != correlate.ProblemNone {
		return a, bad("decision %q is not link or none", a.Decision)
	}
	if !contains(req.Allowed, a.Decision) {
		return a, bad("decision %s is not allowed", a.Decision)
	}
	offeredIncident, offeredProblem := false, a.ProblemID == correlate.ProblemNew
	for _, in := range req.Resolved {
		offeredIncident = offeredIncident || in.IncidentID == a.RecurrenceOf
	}
	for _, p := range req.Problems {
		offeredProblem = offeredProblem || p.ProblemID == a.ProblemID
	}
	switch {
	case a.Decision == correlate.ProblemLink && !offeredIncident:
		return a, bad("recurrenceOf %q is not an offered resolved incident", a.RecurrenceOf)
	case a.Decision == correlate.ProblemLink && !offeredProblem:
		return a, bad("problemId %q is not an offered problem record or %s", a.ProblemID, correlate.ProblemNew)
	case a.Decision == correlate.ProblemNone && (a.ProblemID != "" || a.RecurrenceOf != ""):
		return a, bad("none names the problem %q of %q", a.ProblemID, a.RecurrenceOf)
	case strings.TrimSpace(a.Reason) == "":
		return a, bad("the reason is blank")
	}
	return a, nil
}

// ProblemLinking is the question for the problem-manager about one recurrence. The rules link
// the incident by its rule result; a valid answer is written with the actor agent
// problem-manager, through l. The question is urgent when the incident has a severity of
// UrgentSeverity or more urgent.
func ProblemLinking(rec correlate.Recurrence, l correlate.Linker) Question {
	req, rule := correlate.PrepareRecurrence(rec)
	agent := correlate.Actor{Kind: store.ByAgent, Name: ProblemManager}
	return Question{Judge: ProblemManager, Organization: rec.Organization, SubjectKind: SubjectRecurrence,
		SubjectID: rec.Subject(), Urgent: rec.Incident.Severity <= UrgentSeverity, Offered: req, RuleResult: rule,
		Validate: func(answer json.RawMessage) (any, error) { return ValidateProblemLink(req, answer) },
		Rule: func(ctx context.Context, tx store.Tx, now time.Time) (any, error) {
			return l.Apply(ctx, tx, rec, rule, correlate.Rules, now)
		},
		Apply: func(ctx context.Context, tx store.Tx, answer any, now time.Time) error {
			_, err := l.Apply(ctx, tx, rec, answer.(correlate.ProblemAnswer), agent, now)
			return err
		},
		Revise: func(ctx context.Context, tx store.Tx, written, answer any, now time.Time) error {
			return ReviseProblemLink(ctx, tx, l, rec, written.(correlate.Linked), answer.(correlate.ProblemAnswer), agent, now)
		},
	}
}

// ReviseProblemLink writes a late answer of the problem-manager over what the rules wrote for
// the recurrence rec. Every case writes an entry judge_late on the incident:
//
//   - When the rules linked nothing, nothing else is written.
//   - When the incident, or the resolved incident the rules linked with it, is no longer linked
//     to the rules' problem record, a person has acted: nothing else is written.
//   - A link to the rules' problem record, or a link new for the resolved incident the rules
//     linked with, which holds that record by now: nothing else is written.
//   - Otherwise the rules' links are removed (correlate.Unlink), and for link the answer is
//     applied (Linker.Apply). A problem record the rules opened stays: records are never
//     deleted.
//
// What the rules wrote for another incident is an error.
func ReviseProblemLink(ctx context.Context, tx store.Tx, l correlate.Linker, rec correlate.Recurrence,
	written correlate.Linked, answer correlate.ProblemAnswer, by correlate.Actor, now time.Time) error {
	if written.Organization != rec.Organization || written.IncidentID != rec.Incident.ID {
		return fmt.Errorf("judge: revise: the rules wrote for %s/%s, not for the recurrence %s/%s",
			written.Organization, written.IncidentID, rec.Organization, rec.Incident.ID)
	}
	x, err := tx.GetIncident(ctx, rec.Organization, rec.Incident.ID)
	if err != nil {
		return err
	}
	note := func(how string) error {
		return event(ctx, tx, x, now, by, EventLate, map[string]any{"decision": answer.Decision,
			"problemId": answer.ProblemID, "recurrenceOf": answer.RecurrenceOf, "reason": answer.Reason, "revision": how})
	}
	if written.ProblemID == "" {
		return note("kept: the rules linked nothing")
	}
	acted := x.ProblemID != written.ProblemID
	if written.LinkedRecurrence {
		prior, err := tx.GetIncident(ctx, rec.Organization, written.RecurrenceOf)
		if err != nil {
			return err
		}
		acted = acted || prior.ProblemID != written.ProblemID
	}
	same := answer.Decision == correlate.ProblemLink && (answer.ProblemID == written.ProblemID ||
		answer.ProblemID == correlate.ProblemNew && answer.RecurrenceOf == written.RecurrenceOf)
	switch {
	case acted:
		return note("kept: a person acted on the incident")
	case same:
		return note("kept")
	}
	if _, err := correlate.Unlink(ctx, tx, written, by, now); err != nil {
		return err
	}
	if answer.Decision != correlate.ProblemLink {
		return note("unlinked")
	}
	if _, err := l.Apply(ctx, tx, rec, answer, by, now); err != nil {
		return err
	}
	return note("relinked")
}

// ProblemTicker asks the problem-manager about every recurrence.
type ProblemTicker struct {
	Store      store.Store
	Dispatcher *Dispatcher
	Linker     correlate.Linker
}

// Tick asks about every recurrence that has no question in flight and was never asked about,
// and returns the identifiers of the judgements it started. A recurrence is named by its
// incident. A recurrence that fails does not stop the ones after it: Tick goes on and returns
// the errors of every failed recurrence, joined.
func (p *ProblemTicker) Tick(ctx context.Context) ([]string, error) {
	recs, err := correlate.FindRecurrences(ctx, p.Store, "")
	if err != nil {
		return nil, err
	}
	var asked []string
	var errs []error
	for _, rec := range recs {
		subject := rec.Subject()
		if p.Dispatcher.Busy(rec.Organization, SubjectRecurrence, subject) {
			continue
		}
		last, err := p.Store.ListJudgements(ctx, store.JudgementFilter{Organization: rec.Organization,
			Judge: ProblemManager, SubjectKind: SubjectRecurrence, SubjectID: subject, Limit: 1})
		if err != nil {
			errs = append(errs, fmt.Errorf("judge: recurrence %s: %w", subject, err))
			continue
		}
		if len(last) > 0 {
			continue
		}
		id, err := p.Dispatcher.Ask(ctx, ProblemLinking(rec, p.Linker))
		if errors.Is(err, ErrBusy) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("judge: recurrence %s: %w", subject, err))
			continue
		}
		asked = append(asked, id)
	}
	return asked, errors.Join(errs...)
}
