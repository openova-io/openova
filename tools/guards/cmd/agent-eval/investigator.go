package main

// The investigator. The records hand it one incident with every signal of it and take back a
// severity, a summary and the evidence behind them. The records apply the severity the way they
// apply every severity (judge/correlator.go 330-353): never less urgent than the incident is, and
// not at all when a person set it. The request and the answer here are the reference shape the
// records build and read; the records do not ask the investigator yet.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	investigate = "investigate"

	byRules  = "rules"  // who set a severity (store.go 92-94)
	byAgent  = "agent"  //
	byPerson = "person" //

	signalOpen    = "open"    // the states of a signal (store.go 79-80)
	signalCleared = "cleared" //

	maxSummary  = 600 // runes of the summary
	maxEvidence = 8   // items of the evidence
)

type invRequest struct {
	Task         string      `json:"task"`
	Organization string      `json:"organization"`
	Incident     invIncident `json:"incident"`
	Signals      []invSignal `json:"signals"`
}

type invIncident struct {
	IncidentID    string    `json:"incidentId"`
	Title         string    `json:"title"`
	Severity      int       `json:"severity"`
	SeveritySetBy string    `json:"severitySetBy"`
	OpenedAt      time.Time `json:"openedAt"`
	Entities      []string  `json:"entities"`
}

type invSignal struct {
	SignalID      string    `json:"signalId"`
	Kind          string    `json:"kind"`
	Entity        string    `json:"entity"`
	Title         string    `json:"title"`
	FirstSeen     time.Time `json:"firstSeen"`
	LastSeen      time.Time `json:"lastSeen"`
	State         string    `json:"state"`
	SeverityFloor int       `json:"severityFloor"`
}

// investigation is a valid answer of the investigator.
type investigation struct {
	Severity int
	Summary  string
	Evidence []string
}

type invOffer struct {
	req  invRequest
	text string
}

// investigatorOffer checks that input is a request as the records build it: one incident, every
// signal of it in order, and the entities of the incident those of its signals.
func investigatorOffer(input json.RawMessage) (offer, error) {
	var r invRequest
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
	return &invOffer{req: r, text: text}, nil
}

func (r invRequest) check() error {
	if r.Task != investigate {
		return fmt.Errorf("task is %q, not investigate", r.Task)
	}
	if strings.TrimSpace(r.Organization) == "" {
		return errors.New("organization is empty")
	}
	in := r.Incident
	switch {
	case in.IncidentID == "" || in.Title == "":
		return errors.New("incident: incidentId and title are required")
	case in.Severity < severityMost || in.Severity > severityLeast:
		return fmt.Errorf("incident %s: severity %d is not from 1 to 4", in.IncidentID, in.Severity)
	case in.SeveritySetBy != byRules && in.SeveritySetBy != byAgent && in.SeveritySetBy != byPerson:
		return fmt.Errorf("incident %s: severitySetBy %q is not rules, agent or person", in.IncidentID, in.SeveritySetBy)
	case in.OpenedAt.IsZero():
		return fmt.Errorf("incident %s has no openedAt", in.IncidentID)
	case in.OpenedAt.Location() != time.UTC:
		return fmt.Errorf("incident %s: openedAt %s is not in UTC; the records send UTC", in.IncidentID, in.OpenedAt.Format(offsetLayout))
	case len(r.Signals) == 0:
		return fmt.Errorf("incident %s has no signal; the records open an incident for a signal", in.IncidentID)
	}
	floor, err := checkSignals(r.Signals)
	if err != nil {
		return err
	}
	// The entities of an incident are those of its signals, each once, sorted, at most 10
	// (correlate.go 457-471).
	if want := entitiesOf(r.Signals); !slices.Equal(in.Entities, want) {
		return fmt.Errorf("incident %s: entities %q are not %q, those of its signals, each once, sorted, at most %d", in.IncidentID, in.Entities, want, maxEntities)
	}
	// The records keep an incident as urgent as every floor of its signals, cleared ones too,
	// unless a person set its severity (judge/correlator.go 330-353).
	if in.SeveritySetBy != byPerson && in.Severity > floor {
		return fmt.Errorf("incident %s: severity %d is less urgent than the floor %d of its signals, which the records never keep unless a person set it", in.IncidentID, in.Severity, floor)
	}
	return nil
}

// checkSignals checks the signals of one incident as the records store and order them, and
// returns the most urgent of their floors.
func checkSignals(signals []invSignal) (int, error) {
	taken := map[string]bool{}
	floor := severityLeast
	for i, s := range signals {
		switch {
		case s.SignalID == "" || taken[s.SignalID]:
			return 0, fmt.Errorf("signal %d: signalId %q is empty or taken", i+1, s.SignalID)
		case s.Kind == "" || s.Entity == "" || s.Title == "":
			return 0, fmt.Errorf("signal %s: kind, entity and title are required", s.SignalID)
		case s.FirstSeen.IsZero() || s.LastSeen.IsZero():
			return 0, fmt.Errorf("signal %s: firstSeen and lastSeen are required", s.SignalID)
		case s.FirstSeen.Location() != time.UTC:
			return 0, fmt.Errorf("signal %s: firstSeen %s is not in UTC; the records send UTC", s.SignalID, s.FirstSeen.Format(offsetLayout))
		case s.LastSeen.Location() != time.UTC:
			return 0, fmt.Errorf("signal %s: lastSeen %s is not in UTC; the records send UTC", s.SignalID, s.LastSeen.Format(offsetLayout))
		case s.LastSeen.Before(s.FirstSeen):
			return 0, fmt.Errorf("signal %s: lastSeen is before firstSeen; the records never store that", s.SignalID)
		case s.State != signalOpen && s.State != signalCleared:
			return 0, fmt.Errorf("signal %s: state %q is not open or cleared", s.SignalID, s.State)
		case s.SeverityFloor < severityMost || s.SeverityFloor > severityLeast:
			return 0, fmt.Errorf("signal %s: severityFloor %d is not from 1 to 4", s.SignalID, s.SeverityFloor)
		}
		// The records order signals by firstSeen, then signalId (correlate.go 473-480).
		if i > 0 {
			p := signals[i-1]
			if s.FirstSeen.Before(p.FirstSeen) || (s.FirstSeen.Equal(p.FirstSeen) && s.SignalID < p.SignalID) {
				return 0, fmt.Errorf("signal %s comes after %s; the records order signals by firstSeen, then signalId", s.SignalID, p.SignalID)
			}
		}
		taken[s.SignalID] = true
		floor = min(floor, s.SeverityFloor)
	}
	return floor, nil
}

// entitiesOf is the entities the records name for the signals of an incident.
func entitiesOf(signals []invSignal) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range signals {
		if !seen[s.Entity] {
			seen[s.Entity] = true
			out = append(out, s.Entity)
		}
	}
	sort.Strings(out)
	if len(out) > maxEntities {
		out = out[:maxEntities]
	}
	return out
}

func (o *invOffer) question() string { return o.text }

// judge validates an answer; its normal form is the severity, the one thing the records act on.
// The summary and the evidence are kept as the agent wrote them, so they are not compared.
func (o *invOffer) judge(answer []byte) (verdict, error) {
	a, err := validateInvestigation(o.req.Incident, answer)
	if err != nil {
		return verdict{}, err
	}
	return verdict{form: fmt.Sprintf("severity=%d", a.Severity)}, nil
}

// rule is the answer of the rules alone: they keep the severity the incident has.
func (o *invOffer) rule() (string, bool) {
	return fmt.Sprintf("severity=%d", o.req.Incident.Severity), true
}

var investigationKeys = []string{"evidence", "severity", "summary"}

// validateInvestigation validates an answer of the investigator for the incident in.
func validateInvestigation(in invIncident, answer []byte) (investigation, error) {
	var a investigation
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{errInvalidAnswer}, args...)...)
	}
	m, err := object(answer)
	if err != nil {
		return a, bad("the answer is not an object")
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if index(investigationKeys, k) < 0 {
			return a, bad("unknown key %q", k)
		}
	}
	for _, k := range investigationKeys {
		switch {
		case m[k] == nil:
			return a, bad("%s is missing", k)
		case string(bytes.TrimSpace(m[k])) == "null":
			return a, bad("%s is null", k)
		}
	}
	if json.Unmarshal(m["severity"], &a.Severity) != nil || a.Severity < severityMost || a.Severity > severityLeast {
		return a, bad("severity is not an integer from 1 to 4")
	}
	if json.Unmarshal(m["summary"], &a.Summary) != nil {
		return a, bad("summary is not a string")
	}
	switch n := utf8.RuneCountInString(a.Summary); {
	case strings.TrimSpace(a.Summary) == "":
		return a, bad("summary is empty")
	case n > maxSummary:
		return a, bad("summary has %d characters, at most %d", n, maxSummary)
	}
	if json.Unmarshal(m["evidence"], &a.Evidence) != nil {
		return a, bad("evidence is not a list of strings")
	}
	switch n := len(a.Evidence); {
	case n == 0:
		return a, bad("evidence is empty; the severity needs at least one fact behind it")
	case n > maxEvidence:
		return a, bad("evidence has %d items, at most %d", n, maxEvidence)
	}
	for i, e := range a.Evidence {
		if strings.TrimSpace(e) == "" {
			return a, bad("evidence %d is empty", i+1)
		}
	}
	switch {
	case in.SeveritySetBy == byPerson && a.Severity != in.Severity:
		return a, bad("severity %d: a person set %d, and the records never change a severity a person set", a.Severity, in.Severity)
	case a.Severity > in.Severity:
		return a, bad("severity %d is less urgent than the incident's %d; the records never make an incident less urgent", a.Severity, in.Severity)
	}
	return a, nil
}
