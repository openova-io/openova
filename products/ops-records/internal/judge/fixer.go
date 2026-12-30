package judge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/ops-records/internal/correlate"
	"github.com/openova-io/openova/products/ops-records/internal/ids"
	"github.com/openova-io/openova/products/ops-records/internal/store"
)

// The fixer judge. It reads an open incident and either proposes one change, which it opens
// itself with the MCP tool propose_change as a pull request on the branch change/<id> of the
// Organization's tenant repository, or proposes none. A person merges the pull request; the
// fixer never merges and never writes to a cluster.
const (
	Fixer      = "fixer"        // its name in Policy.Judges and in timelines
	SubjectFix = "incident_fix" // the subject kind of its questions

	EventFixProposed = "fix_proposed" // the fixer proposed a change: data changeId, pullRequestURL, reason
	EventFixNone     = "fix_none"     // the fixer proposed no change: data reason

	FixProposed = "proposed"
	FixNone     = "none"

	// TaskProposeFix is the task of the fixer's request.
	TaskProposeFix = "propose-fix"
	// TenantRepository is the name of the repository of an Organization that propose_change
	// opens its pull requests on: <organization>/catalyst-tenant.
	TenantRepository = "catalyst-tenant"
	// fixSignals caps the signals offered with an incident.
	fixSignals = 20
)

// FixRequest is what the fixer is offered about one incident.
type FixRequest struct {
	Task         string      `json:"task"`
	Organization string      `json:"organization"`
	Incident     FixIncident `json:"incident"`
	Signals      []FixSignal `json:"signals"`
	Repository   string      `json:"repository"`
	Allowed      []string    `json:"allowed"`
}

// FixIncident is the incident of a FixRequest.
type FixIncident struct {
	IncidentID string    `json:"incidentId"`
	Title      string    `json:"title"`
	Severity   int       `json:"severity"`
	State      string    `json:"state"`
	OpenedAt   time.Time `json:"openedAt"`
}

// FixSignal is one signal of the incident of a FixRequest.
type FixSignal struct {
	Kind       string `json:"kind"`
	EntityKind string `json:"entityKind"`
	EntityRef  string `json:"entityRef"`
	Cluster    string `json:"cluster"`
	State      string `json:"state"`
	Title      string `json:"title"`
}

// FixAnswer is a valid answer of the fixer.
type FixAnswer struct {
	Decision       string
	ChangeID       string
	PullRequestURL string
	Reason         string
}

// ValidateFix checks an answer of the fixer against the request it was offered, in this order;
// the first failure rejects the whole answer:
//
//  1. The answer is one JSON object with exactly the keys decision, changeId, pullRequestURL
//     and reason, each a string; decision is proposed or none.
//  2. The decision is one of the request's allowed decisions.
//  3. proposed names a change identifier (a ULID) and the https URL of one pull request of the
//     request's repository, path /<organization>/catalyst-tenant/pulls/<number>; none names
//     neither.
//  4. The reason is not blank.
//
// It returns the answer to apply.
func ValidateFix(req FixRequest, answer json.RawMessage) (FixAnswer, error) {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrInvalidAnswer}, args...)...)
	}
	m, err := stringFields(answer, "decision", "changeId", "pullRequestURL", "reason")
	if err != nil {
		return FixAnswer{}, bad("%v", err)
	}
	a := FixAnswer{Decision: m["decision"], ChangeID: m["changeId"], PullRequestURL: m["pullRequestURL"],
		Reason: m["reason"]}
	if a.Decision != FixProposed && a.Decision != FixNone {
		return a, bad("decision %q is not proposed or none", a.Decision)
	}
	if !contains(req.Allowed, a.Decision) {
		return a, bad("decision %s is not allowed", a.Decision)
	}
	switch {
	case a.Decision == FixProposed && !ids.Valid(a.ChangeID):
		return a, bad("changeId %q is not a change identifier", a.ChangeID)
	case a.Decision == FixProposed && !pullRequestOf(a.PullRequestURL, req.Repository):
		return a, bad("pullRequestURL %q is not a pull request of %s", a.PullRequestURL, req.Repository)
	case a.Decision == FixNone && (a.ChangeID != "" || a.PullRequestURL != ""):
		return a, bad("none names the change %q at %q", a.ChangeID, a.PullRequestURL)
	case strings.TrimSpace(a.Reason) == "":
		return a, bad("the reason is blank")
	}
	return a, nil
}

// pullRequestOf reports whether raw is the https URL of one pull request of the repository
// repo (owner/name), with no query, fragment or user.
func pullRequestOf(raw, repo string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Opaque != "" {
		return false
	}
	rest, ok := strings.CutPrefix(u.Path, "/"+repo+"/pulls/")
	if !ok {
		return false
	}
	// The number is canonical decimal: no sign, no leading zero, not zero.
	n, err := strconv.ParseUint(rest, 10, 63)
	return err == nil && n > 0 && strconv.FormatUint(n, 10) == rest
}

// PrepareFix returns the request about the incident in with its signals.
func PrepareFix(in store.Incident, signals []store.Signal) FixRequest {
	req := FixRequest{Task: TaskProposeFix, Organization: in.Organization,
		Incident: FixIncident{IncidentID: in.ID, Title: in.Title, Severity: in.Severity, State: in.State,
			OpenedAt: in.OpenedAt.UTC()},
		Signals:    []FixSignal{},
		Repository: in.Organization + "/" + TenantRepository,
		Allowed:    []string{FixProposed, FixNone}}
	for _, s := range signals {
		if len(req.Signals) == fixSignals {
			break
		}
		req.Signals = append(req.Signals, FixSignal{Kind: s.Kind, EntityKind: s.EntityKind, EntityRef: s.EntityRef,
			Cluster: s.Cluster, State: s.State, Title: s.Title})
	}
	return req
}

// FixProposal is the question for the fixer about one open incident. The rules propose no
// change and write nothing; a valid answer is written with the actor agent fixer
// (ApplyFix). The question is urgent when the incident has a severity of UrgentSeverity or
// more urgent.
func FixProposal(in store.Incident, signals []store.Signal) Question {
	req := PrepareFix(in, signals)
	rule := FixAnswer{Decision: FixNone, Reason: "the rules propose no change"}
	return Question{Judge: Fixer, Organization: in.Organization, SubjectKind: SubjectFix, SubjectID: in.ID,
		Urgent: in.Severity <= UrgentSeverity, Offered: req,
		RuleResult: map[string]any{"decision": rule.Decision, "reason": rule.Reason},
		Validate:   func(answer json.RawMessage) (any, error) { return ValidateFix(req, answer) },
		Rule:       func(context.Context, store.Tx, time.Time) (any, error) { return rule, nil },
		Apply: func(ctx context.Context, tx store.Tx, answer any, now time.Time) error {
			return ApplyFix(ctx, tx, in, answer.(FixAnswer), now, "")
		},
		Revise: func(ctx context.Context, tx store.Tx, _ any, answer any, now time.Time) error {
			return ApplyFix(ctx, tx, in, answer.(FixAnswer), now, "late")
		},
	}
}

// ApplyFix writes an answer of the fixer about the incident in. proposed adds the change link
// (state open) and an entry fix_proposed on the incident; none writes an entry fix_none. A
// change identifier that is linked already fails with store.ErrConflict and writes nothing.
// A late answer (late not blank) writes an entry judge_late on the incident as well: the
// rules wrote nothing, so the late answer is applied as it is.
func ApplyFix(ctx context.Context, tx store.Tx, in store.Incident, answer FixAnswer, now time.Time, late string) error {
	agent := correlate.Actor{Kind: store.ByAgent, Name: Fixer}
	x, err := tx.GetIncident(ctx, in.Organization, in.ID)
	if err != nil {
		return err
	}
	if late != "" {
		if err := event(ctx, tx, x, now, agent, EventLate, map[string]any{"decision": answer.Decision,
			"changeId": answer.ChangeID, "pullRequestURL": answer.PullRequestURL, "reason": answer.Reason,
			"revision": "applied: the rules proposed no change"}); err != nil {
			return err
		}
	}
	if answer.Decision != FixProposed {
		return event(ctx, tx, x, now, agent, EventFixNone, map[string]any{"reason": answer.Reason})
	}
	if _, err := tx.AddChangeLink(ctx, store.ChangeLink{Organization: x.Organization, IncidentID: x.ID,
		ChangeID: answer.ChangeID, PullRequestURL: answer.PullRequestURL, State: store.ChangeOpen, ProposedBy: Fixer,
		At: now}); err != nil {
		return fmt.Errorf("judge: change %s: %w", answer.ChangeID, err)
	}
	return event(ctx, tx, x, now, agent, EventFixProposed, map[string]any{"changeId": answer.ChangeID,
		"pullRequestURL": answer.PullRequestURL, "reason": answer.Reason})
}

// FixerTicker asks the fixer about every open incident.
type FixerTicker struct {
	Store      store.Store
	Dispatcher *Dispatcher
}

// Tick asks about every open incident that is not merged into another, has no question in
// flight and was never asked about, and returns the identifiers of the judgements it started.
// An incident that fails does not stop the ones after it: Tick goes on and returns the errors
// of every failed incident, joined.
func (f *FixerTicker) Tick(ctx context.Context) ([]string, error) {
	open, err := f.Store.ListIncidents(ctx, store.IncidentFilter{State: store.IncidentOpen, Limit: store.MaxLimit})
	if err != nil {
		return nil, err
	}
	var asked []string
	var errs []error
	for _, in := range open {
		if in.ParentID != "" || f.Dispatcher.Busy(in.Organization, SubjectFix, in.ID) {
			continue
		}
		last, err := f.Store.ListJudgements(ctx, store.JudgementFilter{Organization: in.Organization, Judge: Fixer,
			SubjectKind: SubjectFix, SubjectID: in.ID, Limit: 1})
		if err != nil {
			errs = append(errs, fmt.Errorf("judge: incident %s: %w", in.ID, err))
			continue
		}
		if len(last) > 0 {
			continue
		}
		signals, err := f.Store.ListSignals(ctx, store.SignalFilter{Organization: in.Organization, IncidentID: in.ID,
			Limit: fixSignals})
		if err != nil {
			errs = append(errs, fmt.Errorf("judge: incident %s: %w", in.ID, err))
			continue
		}
		id, err := f.Dispatcher.Ask(ctx, FixProposal(in, signals))
		if errors.Is(err, ErrBusy) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("judge: incident %s: %w", in.ID, err))
			continue
		}
		asked = append(asked, id)
	}
	return asked, errors.Join(errs...)
}
