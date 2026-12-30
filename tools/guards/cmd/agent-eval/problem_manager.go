package main

// The problem-manager. The records hand it a recurrence, an open or mitigated incident whose
// signals repeat those of incidents already resolved, and take back one decision: link the
// incident to a problem record, an offered one or a new one, or write nothing. The request, the
// answer and its validation are those of the records (correlate/problems.go and
// judge/problem_manager.go).

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	linkProblem = "link-problem"

	link       = "link" // the decisions of the problem-manager (correlate/problems.go 16-22)
	none       = "none" //
	newProblem = "new"  // the problemId of a link that opens a problem record

	maxRecurrence = 5 // resolved incidents of one recurrence (correlate/problems.go 34-35)
)

// problemID is the identifier of a problem record of the records, PRB- and a ULID.
var problemID = regexp.MustCompile(`^PRB-[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

// problemStates are the states of a problem record (0001_ops_records.up.sql).
var problemStates = []string{"open", "known", "closed"}

type probRequest struct {
	Task         string         `json:"task"`
	Organization string         `json:"organization"`
	Incident     probIncident   `json:"incident"`
	Resolved     []probResolved `json:"resolved"`
	Problems     []probRecord   `json:"problems"`
	Allowed      []string       `json:"allowed"`
}

type probIncident struct {
	IncidentID   string    `json:"incidentId"`
	Title        string    `json:"title"`
	Severity     int       `json:"severity"`
	State        string    `json:"state"`
	OpenedAt     time.Time `json:"openedAt"`
	Fingerprints []string  `json:"fingerprints"`
}

type probResolved struct {
	IncidentID string    `json:"incidentId"`
	Title      string    `json:"title"`
	ResolvedAt time.Time `json:"resolvedAt"`
	ProblemID  string    `json:"problemId"`
}

type probRecord struct {
	ProblemID string `json:"problemId"`
	Title     string `json:"title"`
	State     string `json:"state"`
}

// problemLink is a valid answer of the problem-manager.
type problemLink struct {
	Decision     string
	ProblemID    string
	RecurrenceOf string
	Reason       string
}

type probOffer struct {
	req  probRequest
	text string
}

// problemManagerOffer checks that input is a request as the records build it: the incident, the
// resolved incidents it repeats, most recently resolved first, and their problem records.
func problemManagerOffer(input json.RawMessage) (offer, error) {
	var r probRequest
	if err := strict(input, &r); err != nil {
		return nil, err
	}
	if err := r.check(); err != nil {
		return nil, err
	}
	text, err := question(r)
	if err != nil {
		return nil, err
	}
	return &probOffer{req: r, text: text}, nil
}

func (r probRequest) check() error {
	in := r.Incident
	switch {
	case r.Task != linkProblem:
		return fmt.Errorf("task is %q, not link-problem", r.Task)
	case strings.TrimSpace(r.Organization) == "":
		return errors.New("organization is empty")
	case !slices.Equal(r.Allowed, []string{link, none}):
		return fmt.Errorf("allowed is %q, not the decisions the records allow, [link none]", r.Allowed)
	case !incidentID.MatchString(in.IncidentID):
		return fmt.Errorf("incidentId %q is not INC- and a ULID, the identifier of the records", in.IncidentID)
	case strings.TrimSpace(in.Title) == "":
		return fmt.Errorf("incident %s has no title", in.IncidentID)
	case in.Severity < severityMost || in.Severity > severityLeast:
		return fmt.Errorf("incident %s: severity %d is not from 1 to 4", in.IncidentID, in.Severity)
	case in.State != stateOpen && in.State != stateMitigated:
		return fmt.Errorf("incident %s: state %q is not open or mitigated; a recurrence is not resolved", in.IncidentID, in.State)
	case in.OpenedAt.IsZero():
		return fmt.Errorf("incident %s has no openedAt", in.IncidentID)
	case in.OpenedAt.Location() != time.UTC:
		return fmt.Errorf("incident %s: openedAt %s is not in UTC; the records send UTC", in.IncidentID, in.OpenedAt.Format(offsetLayout))
	case !sortedOnce(in.Fingerprints):
		return fmt.Errorf("incident %s: fingerprints %q are not those of its repeating signals, at least one, each once, sorted", in.IncidentID, in.Fingerprints)
	case len(r.Resolved) < 1 || len(r.Resolved) > maxRecurrence:
		return fmt.Errorf("%d resolved incidents; a recurrence repeats from 1 to %d", len(r.Resolved), maxRecurrence)
	}
	taken := map[string]bool{in.IncidentID: true}
	var problems []string // the problem records of the resolved incidents, each once, in their order
	for i, x := range r.Resolved {
		switch {
		case !incidentID.MatchString(x.IncidentID) || taken[x.IncidentID]:
			return fmt.Errorf("resolved %d: incidentId %q is not INC- and a ULID, or is taken (the incident itself or another)", i+1, x.IncidentID)
		case strings.TrimSpace(x.Title) == "":
			return fmt.Errorf("resolved %s has no title", x.IncidentID)
		case x.ResolvedAt.IsZero():
			return fmt.Errorf("resolved %s has no resolvedAt", x.IncidentID)
		case x.ResolvedAt.Location() != time.UTC:
			return fmt.Errorf("resolved %s: resolvedAt %s is not in UTC; the records send UTC", x.IncidentID, x.ResolvedAt.Format(offsetLayout))
		case x.ProblemID != "" && !problemID.MatchString(x.ProblemID):
			return fmt.Errorf("resolved %s: problemId %q is not empty or PRB- and a ULID", x.IncidentID, x.ProblemID)
		}
		// The records order the resolved incidents by resolvedAt, the most recent first, then
		// incidentId (correlate/problems.go 172-178).
		if i > 0 {
			p := r.Resolved[i-1]
			if x.ResolvedAt.After(p.ResolvedAt) || (x.ResolvedAt.Equal(p.ResolvedAt) && x.IncidentID < p.IncidentID) {
				return fmt.Errorf("resolved %s comes after %s; the records order them by resolvedAt, the most recent first, then incidentId", x.IncidentID, p.IncidentID)
			}
		}
		taken[x.IncidentID] = true
		if x.ProblemID != "" && index(problems, x.ProblemID) < 0 {
			problems = append(problems, x.ProblemID)
		}
	}
	got := make([]string, 0, len(r.Problems))
	for _, p := range r.Problems {
		if strings.TrimSpace(p.Title) == "" || index(problemStates, p.State) < 0 {
			return fmt.Errorf("problem %s: no title, or state %q is not open, known or closed", p.ProblemID, p.State)
		}
		got = append(got, p.ProblemID)
	}
	if !slices.Equal(got, problems) {
		return fmt.Errorf("problems %q are not %q, the problem records of the resolved incidents, each once, in their order", got, problems)
	}
	return nil
}

func (o *probOffer) question() string { return o.text }

// judge validates an answer; its normal form is the decision, the problem record and the resolved
// incident, what the records act on. The reason is kept as the agent wrote it, so it is not
// compared.
func (o *probOffer) judge(answer []byte) (verdict, error) {
	a, err := validateProblemLink(o.req, answer)
	if err != nil {
		return verdict{}, err
	}
	return verdict{form: problemForm(a.Decision, a.ProblemID, a.RecurrenceOf)}, nil
}

// rule is the answer of the rules alone: link to the problem record of the most recently resolved
// incident that has one, or else to a new one for the most recently resolved incident.
func (o *probOffer) rule() (string, bool) {
	for _, x := range o.req.Resolved {
		if x.ProblemID != "" {
			return problemForm(link, x.ProblemID, x.IncidentID), true
		}
	}
	return problemForm(link, newProblem, o.req.Resolved[0].IncidentID), true
}

func problemForm(decision, problem, of string) string {
	if decision == link {
		return "decision=link problem=" + problem + " of=" + of
	}
	return "decision=" + decision
}

var problemKeys = []string{"decision", "problemId", "reason", "recurrenceOf"}

// validateProblemLink validates an answer of the problem-manager for the request r, as
// judge.ValidateProblemLink does.
func validateProblemLink(r probRequest, answer []byte) (problemLink, error) {
	m, err := stringKeys(answer, problemKeys)
	if err != nil {
		return problemLink{}, err
	}
	a := problemLink{Decision: m["decision"], ProblemID: m["problemId"], RecurrenceOf: m["recurrenceOf"], Reason: m["reason"]}
	ofOffered := slices.ContainsFunc(r.Resolved, func(x probResolved) bool { return x.IncidentID == a.RecurrenceOf })
	problemOffered := a.ProblemID == newProblem ||
		slices.ContainsFunc(r.Problems, func(p probRecord) bool { return p.ProblemID == a.ProblemID })
	switch {
	case a.Decision != link && a.Decision != none:
		return a, invalid("decision %q is not link or none", a.Decision)
	case index(r.Allowed, a.Decision) < 0:
		return a, invalid("decision %s is not allowed", a.Decision)
	case a.Decision == link && !ofOffered:
		return a, invalid("recurrenceOf %q is not an offered resolved incident", a.RecurrenceOf)
	case a.Decision == link && !problemOffered:
		return a, invalid("problemId %q is not an offered problem record or new", a.ProblemID)
	case a.Decision == none && (a.ProblemID != "" || a.RecurrenceOf != ""):
		return a, invalid("none names the problem %q of %q", a.ProblemID, a.RecurrenceOf)
	case strings.TrimSpace(a.Reason) == "":
		return a, invalid("the reason is blank")
	}
	return a, nil
}
