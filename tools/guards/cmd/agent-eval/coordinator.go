package main

// The coordinator. The records hand it a cluster, the root incidents of one Organization, open or
// mitigated, that shared entities join, and take back one decision: group them under one parent,
// the major incident, or keep them separate. The request, the answer and its validation are those
// of the records (correlate/coordinate.go and judge/coordinator.go).

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	coordinate = "coordinate"

	group    = "group"    // the decisions of the coordinator (correlate/coordinate.go 15-18)
	separate = "separate" //

	stateOpen      = "open"      // the states of an incident a cluster holds
	stateMitigated = "mitigated" //

	maxCluster = 20 // incidents of one cluster (correlate/coordinate.go 32-34)
)

type coordRequest struct {
	Task         string          `json:"task"`
	Organization string          `json:"organization"`
	Entities     []string        `json:"entities"`
	Incidents    []coordIncident `json:"incidents"`
	Allowed      []string        `json:"allowed"`
}

type coordIncident struct {
	IncidentID string    `json:"incidentId"`
	Title      string    `json:"title"`
	Severity   int       `json:"severity"`
	State      string    `json:"state"`
	OpenedAt   time.Time `json:"openedAt"`
	Entities   []string  `json:"entities"`
}

// grouping is a valid answer of the coordinator.
type grouping struct {
	Decision string
	ParentID string
	Reason   string
}

type coordOffer struct {
	req  coordRequest
	text string
}

// coordinatorOffer checks that input is a request as the records build it: one cluster of at least
// two incidents in the order they were opened, joined by the entities they share.
func coordinatorOffer(input json.RawMessage) (offer, error) {
	var r coordRequest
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
	return &coordOffer{req: r, text: text}, nil
}

func (r coordRequest) check() error {
	switch {
	case r.Task != coordinate:
		return fmt.Errorf("task is %q, not coordinate", r.Task)
	case strings.TrimSpace(r.Organization) == "":
		return errors.New("organization is empty")
	case !slices.Equal(r.Allowed, []string{group, separate}):
		return fmt.Errorf("allowed is %q, not the decisions the records allow, [group separate]", r.Allowed)
	case len(r.Incidents) < 2 || len(r.Incidents) > maxCluster:
		return fmt.Errorf("%d incidents; a cluster holds from 2 to %d", len(r.Incidents), maxCluster)
	}
	taken := map[string]bool{}
	named := map[string]int{} // how many incidents name an entity
	capped := false
	for i, in := range r.Incidents {
		switch {
		case !incidentID.MatchString(in.IncidentID) || taken[in.IncidentID]:
			return fmt.Errorf("incident %d: incidentId %q is not INC- and a ULID, the identifier of the records, or is taken", i+1, in.IncidentID)
		case strings.TrimSpace(in.Title) == "":
			return fmt.Errorf("incident %s has no title", in.IncidentID)
		case in.Severity < severityMost || in.Severity > severityLeast:
			return fmt.Errorf("incident %s: severity %d is not from 1 to 4", in.IncidentID, in.Severity)
		case in.State != stateOpen && in.State != stateMitigated:
			return fmt.Errorf("incident %s: state %q is not open or mitigated; a cluster holds incidents that are not resolved", in.IncidentID, in.State)
		case in.OpenedAt.IsZero():
			return fmt.Errorf("incident %s has no openedAt", in.IncidentID)
		case in.OpenedAt.Location() != time.UTC:
			return fmt.Errorf("incident %s: openedAt %s is not in UTC; the records send UTC", in.IncidentID, in.OpenedAt.Format(offsetLayout))
		case !sortedOnce(in.Entities) || len(in.Entities) > maxEntities:
			return fmt.Errorf("incident %s: entities %q are not those of its signals, at least one, each once, sorted, at most %d", in.IncidentID, in.Entities, maxEntities)
		}
		// The records order the incidents of a cluster by openedAt, then incidentId
		// (correlate/coordinate.go 395-404).
		if i > 0 {
			p := r.Incidents[i-1]
			if in.OpenedAt.Before(p.OpenedAt) || (in.OpenedAt.Equal(p.OpenedAt) && in.IncidentID < p.IncidentID) {
				return fmt.Errorf("incident %s comes after %s; the records order a cluster by openedAt, then incidentId", in.IncidentID, p.IncidentID)
			}
		}
		taken[in.IncidentID] = true
		capped = capped || len(in.Entities) == maxEntities
		for _, e := range in.Entities {
			named[e]++
		}
	}
	return r.checkEntities(named, capped)
}

// checkEntities checks the entities of the cluster: those at least two of its incidents share,
// sorted, each once (correlate/coordinate.go 180-193). The records count them over every signal,
// while an incident names at most maxEntities, so when one is cut the request shows only a part.
func (r coordRequest) checkEntities(named map[string]int, capped bool) error {
	var shared []string
	for e, n := range named {
		if n >= 2 {
			shared = append(shared, e)
		}
	}
	sort.Strings(shared)
	if !sortedOnce(r.Entities) {
		return fmt.Errorf("entities %q are not at least one entity, each once, sorted", r.Entities)
	}
	for _, e := range shared {
		if _, found := slices.BinarySearch(r.Entities, e); !found {
			return fmt.Errorf("entities %q do not name %s, which two incidents share", r.Entities, e)
		}
	}
	if capped {
		return nil
	}
	if !slices.Equal(r.Entities, shared) {
		return fmt.Errorf("entities %q are not %q, those at least two incidents share", r.Entities, shared)
	}
	// Every incident is joined to the first by a chain of incidents, each sharing an entity with
	// the next (correlate/coordinate.go 36-43), unless the records cut the cluster at maxCluster,
	// which can drop the incident a chain runs through (correlate/coordinate.go 177-179).
	if len(r.Incidents) == maxCluster {
		return nil
	}
	joined := map[string]bool{}
	for _, e := range r.Incidents[0].Entities {
		joined[e] = true
	}
	reached := map[int]bool{0: true}
	for grew := true; grew; {
		grew = false
		for i, in := range r.Incidents {
			if reached[i] || !slices.ContainsFunc(in.Entities, func(e string) bool { return joined[e] }) {
				continue
			}
			reached[i], grew = true, true
			for _, e := range in.Entities {
				joined[e] = true
			}
		}
	}
	for i, in := range r.Incidents {
		if !reached[i] {
			return fmt.Errorf("incident %s shares no entity with the rest of the cluster; the records do not put it in", in.IncidentID)
		}
	}
	return nil
}

// sortedOnce reports whether list holds at least one string, none empty, sorted, each once.
func sortedOnce(list []string) bool {
	if len(list) == 0 {
		return false
	}
	for i, s := range list {
		if strings.TrimSpace(s) == "" || (i > 0 && s <= list[i-1]) {
			return false
		}
	}
	return true
}

func (o *coordOffer) question() string { return o.text }

// judge validates an answer; its normal form is the decision and the parent, what the records act
// on. The reason is kept as the agent wrote it, so it is not compared.
func (o *coordOffer) judge(answer []byte) (verdict, error) {
	g, err := validateGrouping(o.req, answer)
	if err != nil {
		return verdict{}, err
	}
	return verdict{form: groupingForm(g.Decision, g.ParentID)}, nil
}

// rule is the answer of the rules alone: group every incident under the one opened first.
func (o *coordOffer) rule() (string, bool) {
	return groupingForm(group, o.req.Incidents[0].IncidentID), true
}

func groupingForm(decision, parent string) string {
	if decision == group {
		return "decision=group parent=" + parent
	}
	return "decision=" + decision
}

var groupingKeys = []string{"decision", "parentId", "reason"}

// validateGrouping validates an answer of the coordinator for the request r, as
// judge.ValidateCoordination does.
func validateGrouping(r coordRequest, answer []byte) (grouping, error) {
	m, err := stringKeys(answer, groupingKeys)
	if err != nil {
		return grouping{}, err
	}
	g := grouping{Decision: m["decision"], ParentID: m["parentId"], Reason: m["reason"]}
	offered := slices.ContainsFunc(r.Incidents, func(in coordIncident) bool { return in.IncidentID == g.ParentID })
	switch {
	case g.Decision != group && g.Decision != separate:
		return g, invalid("decision %q is not group or separate", g.Decision)
	case index(r.Allowed, g.Decision) < 0:
		return g, invalid("decision %s is not allowed", g.Decision)
	case g.Decision == group && !offered:
		return g, invalid("parent %q is not an offered incident", g.ParentID)
	case g.Decision == separate && g.ParentID != "":
		return g, invalid("separate names the parent %q", g.ParentID)
	case strings.TrimSpace(g.Reason) == "":
		return g, invalid("the reason is blank")
	}
	return g, nil
}

// invalid is an error of an invalid answer.
func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errInvalidAnswer}, args...)...)
}

// stringKeys reads an answer that is one JSON object with exactly the keys, each a string, as the
// records read the answers of the coordinator and the problem-manager.
func stringKeys(answer []byte, keys []string) (map[string]string, error) {
	m, err := object(answer)
	if err != nil {
		return nil, invalid("the answer is not an object")
	}
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	for _, k := range got {
		if index(keys, k) < 0 {
			return nil, invalid("unknown key %q", k)
		}
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			return nil, invalid("%s is missing", k)
		}
		var s *string
		if json.Unmarshal(v, &s) != nil {
			return nil, invalid("%s is not a string", k)
		}
		if s == nil {
			return nil, invalid("%s is null", k)
		}
		out[k] = *s
	}
	return out, nil
}
