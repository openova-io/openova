package main

// The scribe. The records hand it one resolved incident with its timeline and its signals and
// take back a summary for the timeline of the incident, a note of at most 2000 characters
// (mcp/tools.go 20). The summary is kept as the agent wrote it; what is compared is the
// identifiers it names: the incident, every signal of it, and nothing the request does not hold.
// The request and the answer here are the reference shape the records build and read; the
// records do not ask the scribe yet.

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	summarize = "summarize"

	stateResolved = "resolved" // the states of an incident (0001_ops_records.up.sql 27)

	// The kinds of event the checks of the timeline name.
	kindOpened   = "opened"
	kindAttached = "signals_attached"
	kindMerged   = "merged"
	kindNote     = "note"
	kindLate     = "judge_late"
	kindResolved = "resolved"
	kindUngroup  = "ungrouped"
	kindLinked   = "problem_linked"
	kindUnlinked = "problem_unlinked"

	maxScribeSummary = 2000 // runes of a note of the records (mcp/tools.go 20)
)

var (
	// The identifiers of the records (0001_ops_records.up.sql 11, 22 and 45).
	incidentID = regexp.MustCompile(`^INC-[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	signalID   = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	// anyID finds an identifier of the records in a text: an incident, a problem or a bare one.
	anyID = regexp.MustCompile(`\b(?:(?:INC|PRB)-)?[0-9A-HJKMNP-TV-Z]{26}\b`)

	// The kinds of actor of an event of the timeline (0001_ops_records.up.sql 71).
	actorKinds = []string{"rules", "agent", "person", "system"}
	// The kinds of event the records write (correlate/apply.go 25-27, correlate/coordinate.go
	// 26-30, correlate/problems.go 28-31, api/actions.go 35-40, judge/correlator.go 31-33,
	// mcp/tools.go 23).
	eventKinds = []string{"acknowledged", "judge_late", "merged", "note", "opened", "problem_linked", "problem_unlinked",
		"resolved", "severity", "signals_attached", "signals_detached", "ungrouped"}
	// The kinds of actor that write each kind of event. The rules or the correlator open an
	// incident, attach signals and set its severity (correlate/apply.go); the correlator detaches
	// signals, writes judge_late and merges the incident of the rules it emptied
	// (judge/correlator.go 283-327); the rules or the coordinator group a cluster, which writes
	// merged on each child and signals_attached and severity on the parent, and the coordinator
	// ungroups a child it answered late, which writes ungrouped on the child and signals_detached
	// on the parent (correlate/coordinate.go 255-341); the rules or the problem-manager link an
	// incident and the resolved incident it repeats to a problem record, and the problem-manager
	// unlinks what it answered late (correlate/problems.go 247-355); an agent writes a note
	// (mcp/tools.go 23); a person acknowledges, sets the severity, detaches a signal, resolves,
	// and merges, which writes merged on the incident merged away and signals_attached from it on
	// the one it is merged into (api/actions.go 161-242). The records refuse every action on a
	// resolved or merged incident (api/actions.go 134-136). No event is written by an actor of the
	// kind system.
	eventWriters = map[string][]string{
		kindOpened:         {"rules", "agent"},
		kindAttached:       {"rules", "agent", "person"},
		"severity":         {"rules", "agent", "person"},
		"signals_detached": {"agent", "person"},
		kindMerged:         {"rules", "agent", "person"},
		kindUngroup:        {"agent"},
		kindLinked:         {"rules", "agent"},
		kindUnlinked:       {"agent"},
		kindLate:           {"agent"},
		kindNote:           {"agent"},
		"acknowledged":     {"person"},
		kindResolved:       {"person"},
	}
)

type scrRequest struct {
	Task         string      `json:"task"`
	Organization string      `json:"organization"`
	Incident     scrIncident `json:"incident"`
	Timeline     []scrEvent  `json:"timeline"`
	Signals      []invSignal `json:"signals"`
}

type scrIncident struct {
	IncidentID string    `json:"incidentId"`
	Title      string    `json:"title"`
	Severity   int       `json:"severity"`
	State      string    `json:"state"`
	OpenedAt   time.Time `json:"openedAt"`
	ResolvedAt time.Time `json:"resolvedAt"`
	Entities   []string  `json:"entities"`
}

type scrEvent struct {
	At        time.Time `json:"at"`
	ActorKind string    `json:"actorKind"`
	Actor     string    `json:"actor"`
	Kind      string    `json:"kind"`
	Text      string    `json:"text"`
}

type scrOffer struct {
	req     scrRequest
	text    string
	offered map[string]bool // every identifier the question holds
	signals map[string]bool // the signals of the incident
}

// scribeOffer checks that input is a request as the records build it: one resolved incident, its
// timeline as the records write it, and its signals as the investigator gets them.
func scribeOffer(input json.RawMessage) (offer, error) {
	var r scrRequest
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
	o := &scrOffer{req: r, text: text, offered: map[string]bool{}, signals: map[string]bool{}}
	// The identifiers are those of the texts as the agent reads them, not of their JSON escapes:
	// in "a\n01J…" the escape would join the n to the identifier.
	dec := json.NewDecoder(strings.NewReader(text))
	for tok, err := dec.Token(); err == nil; tok, err = dec.Token() {
		if s, ok := tok.(string); ok {
			for _, id := range anyID.FindAllString(s, -1) {
				o.offered[id] = true
			}
		}
	}
	for _, s := range r.Signals {
		o.signals[s.SignalID] = true
	}
	return o, nil
}

func (r scrRequest) check() error {
	if r.Task != summarize {
		return fmt.Errorf("task is %q, not summarize", r.Task)
	}
	if strings.TrimSpace(r.Organization) == "" {
		return errors.New("organization is empty")
	}
	in := r.Incident
	switch {
	case !incidentID.MatchString(in.IncidentID):
		return fmt.Errorf("incident: incidentId %q is not INC- and a ULID, the identifier of the records", in.IncidentID)
	case strings.TrimSpace(in.Title) == "":
		return fmt.Errorf("incident %s has no title", in.IncidentID)
	case in.Severity < severityMost || in.Severity > severityLeast:
		return fmt.Errorf("incident %s: severity %d is not from 1 to 4", in.IncidentID, in.Severity)
	case in.State != stateResolved:
		return fmt.Errorf("incident %s: state %q is not resolved; the scribe writes for a resolved incident", in.IncidentID, in.State)
	case in.OpenedAt.IsZero() || in.ResolvedAt.IsZero():
		return fmt.Errorf("incident %s: openedAt and resolvedAt are required", in.IncidentID)
	case in.OpenedAt.Location() != time.UTC:
		return fmt.Errorf("incident %s: openedAt %s is not in UTC; the records send UTC", in.IncidentID, in.OpenedAt.Format(offsetLayout))
	case in.ResolvedAt.Location() != time.UTC:
		return fmt.Errorf("incident %s: resolvedAt %s is not in UTC; the records send UTC", in.IncidentID, in.ResolvedAt.Format(offsetLayout))
	case in.ResolvedAt.Before(in.OpenedAt):
		return fmt.Errorf("incident %s: resolvedAt is before openedAt; the records never store that", in.IncidentID)
	case len(r.Signals) == 0:
		return fmt.Errorf("incident %s has no signal; the records open an incident for a signal", in.IncidentID)
	}
	if _, err := checkSignals(r.Signals); err != nil {
		return err
	}
	for _, s := range r.Signals {
		if !signalID.MatchString(s.SignalID) {
			return fmt.Errorf("signal %q is not a ULID, the identifier of the records", s.SignalID)
		}
		if s.FirstSeen.After(in.ResolvedAt) {
			return fmt.Errorf("signal %s: firstSeen is after the resolvedAt of incident %s; the records never attach a signal to a resolved incident", s.SignalID, in.IncidentID)
		}
	}
	if want := entitiesOf(r.Signals); !slices.Equal(in.Entities, want) {
		return fmt.Errorf("incident %s: entities %q are not %q, those of its signals, each once, sorted, at most %d", in.IncidentID, in.Entities, want, maxEntities)
	}
	return r.checkTimeline()
}

// checkTimeline checks the events of the incident as the records write and order them: the event
// that opened it at openedAt first, each event by a kind of actor that writes it, one event that
// resolved it at resolvedAt, and after that only a note, judge_late, problem_linked or
// problem_unlinked, the events the records still write on a resolved incident (a recurrence links
// the resolved incident it repeats to a problem record). A merged event stands only when a later
// ungrouped undoes it before the incident is resolved: the records write merged on the incident
// merged away, which is never resolved unless it is a root again.
func (r scrRequest) checkTimeline() error {
	in := r.Incident
	if len(r.Timeline) == 0 {
		return fmt.Errorf("incident %s has no timeline; the records write an event when they open an incident", in.IncidentID)
	}
	resolved, merged := -1, false
	for i, e := range r.Timeline {
		n := i + 1
		switch {
		case e.At.IsZero():
			return fmt.Errorf("event %d has no at", n)
		case e.At.Location() != time.UTC:
			return fmt.Errorf("event %d: at %s is not in UTC; the records send UTC", n, e.At.Format(offsetLayout))
		case i > 0 && e.At.Before(r.Timeline[i-1].At):
			return fmt.Errorf("event %d comes before event %d; the records order the timeline by time", n, i)
		case index(actorKinds, e.ActorKind) < 0:
			return fmt.Errorf("event %d: actorKind %q is not rules, agent, person or system", n, e.ActorKind)
		case strings.TrimSpace(e.Actor) == "":
			return fmt.Errorf("event %d has no actor", n)
		case index(eventKinds, e.Kind) < 0:
			return fmt.Errorf("event %d: kind %q is not one the records write", n, e.Kind)
		case strings.TrimSpace(e.Text) == "":
			return fmt.Errorf("event %d has no text", n)
		}
		switch writers := eventWriters[e.Kind]; {
		case i == 0 && (e.Kind != kindOpened || !e.At.Equal(in.OpenedAt)):
			return fmt.Errorf("incident %s: the first event is %s at %s, not opened at openedAt", in.IncidentID, e.Kind, e.At.Format(time.RFC3339))
		case i > 0 && e.Kind == kindOpened:
			return fmt.Errorf("event %d: opened again; the records open an incident once", n)
		case e.Kind == kindUngroup && !merged:
			return fmt.Errorf("event %d: ungrouped; the records ungroup only an incident they merged", n)
		case e.Kind == kindResolved && merged:
			return fmt.Errorf("event %d: resolved while merged; the records refuse every action on a merged incident until it is ungrouped", n)
		case index(writers, e.ActorKind) < 0:
			return fmt.Errorf("event %d: %s by %s; the records write it by %s only", n, e.Kind, e.ActorKind, strings.Join(writers, " or "))
		case resolved >= 0 && e.Kind == kindResolved:
			return fmt.Errorf("event %d: resolved again; the records refuse every action on a resolved incident", n)
		case resolved >= 0 && e.Kind != kindNote && e.Kind != kindLate && e.Kind != kindLinked && e.Kind != kindUnlinked:
			return fmt.Errorf("event %d: %s after the incident was resolved; on a resolved incident the records write only a note, judge_late, problem_linked or problem_unlinked", n, e.Kind)
		case e.Kind == kindAttached && e.ActorKind == "person" && !mergedFrom(e.Text, in.IncidentID):
			return fmt.Errorf("event %d: a person attaches signals only by merging an incident into this one, and the text names no other incident", n)
		}
		switch e.Kind {
		case kindResolved:
			resolved = i
		case kindMerged:
			merged = true
		case kindUngroup:
			merged = false
		}
	}
	switch {
	case resolved < 0:
		return fmt.Errorf("incident %s: no event resolved it", in.IncidentID)
	case !r.Timeline[resolved].At.Equal(in.ResolvedAt):
		return fmt.Errorf("incident %s: the event that resolved it is at %s, not at resolvedAt", in.IncidentID, r.Timeline[resolved].At.Format(time.RFC3339))
	}
	return nil
}

// mergedFrom reports whether text names an incident other than the one with the identifier id:
// the incident a merge brought the signals from.
func mergedFrom(text, id string) bool {
	for _, named := range anyID.FindAllString(text, -1) {
		if incidentID.MatchString(named) && named != id {
			return true
		}
	}
	return false
}

func (o *scrOffer) question() string { return o.text }

// judge validates an answer; its normal form is the identifiers the summary names, sorted:
// "names=01J…,INC-01J…". An answer is off when it misses the incident or a signal of it, or names
// an identifier of the question that is not a signal of it, such as one detached from it. The
// departures name the incident first, then the signals in the order of the request, then the
// identifiers that are not a signal of it, sorted.
func (o *scrOffer) judge(answer []byte) (verdict, error) {
	summary, err := validateSummary(answer)
	if err != nil {
		return verdict{}, err
	}
	named := map[string]bool{}
	for _, id := range anyID.FindAllString(summary, -1) {
		if !o.offered[id] {
			return verdict{}, fmt.Errorf("%w: the summary names %s, which the request does not hold", errInvalidAnswer, id)
		}
		named[id] = true
	}
	names := make([]string, 0, len(named))
	for id := range named {
		names = append(names, id)
	}
	sort.Strings(names)
	v := verdict{form: "names=" + strings.Join(names, ",")}
	if !named[o.req.Incident.IncidentID] {
		v.off = append(v.off, "the summary does not name the incident "+o.req.Incident.IncidentID)
	}
	for _, s := range o.req.Signals {
		if !named[s.SignalID] {
			v.off = append(v.off, "the summary does not name the signal "+s.SignalID)
		}
	}
	for _, id := range names {
		if signalID.MatchString(id) && !o.signals[id] {
			v.off = append(v.off, "the summary names "+id+", which is not a signal of the incident")
		}
	}
	return v, nil
}

// rule: the rules of the records write no summary, so their answer is not known.
func (o *scrOffer) rule() (string, bool) { return "", false }

var summaryKeys = []string{"summary"}

// validateSummary validates an answer of the scribe and returns its summary.
func validateSummary(answer []byte) (string, error) {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{errInvalidAnswer}, args...)...)
	}
	m, err := object(answer)
	if err != nil {
		return "", bad("the answer is not an object")
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if index(summaryKeys, k) < 0 {
			return "", bad("unknown key %q", k)
		}
	}
	switch raw := m["summary"]; {
	case raw == nil:
		return "", bad("summary is missing")
	case strings.TrimSpace(string(raw)) == "null":
		return "", bad("summary is null")
	}
	var summary string
	if json.Unmarshal(m["summary"], &summary) != nil {
		return "", bad("summary is not a string")
	}
	switch n := utf8.RuneCountInString(summary); {
	case strings.TrimSpace(summary) == "":
		return "", bad("summary is empty")
	case n > maxScribeSummary:
		return "", bad("summary has %d characters, at most %d", n, maxScribeSummary)
	case guardChanges(summary):
		return "", bad("the guard of the records changes the summary; it holds a link, a secret, \"[[\" or a line that starts with a role")
	}
	return summary, nil
}
