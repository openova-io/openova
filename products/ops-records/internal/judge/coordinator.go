package judge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openova-io/openova/products/ops-records/internal/correlate"
	"github.com/openova-io/openova/products/ops-records/internal/store"
)

// The coordinator judge.
const (
	Coordinator    = "coordinator"      // its name in Policy.Judges and in timelines
	SubjectCluster = "incident_cluster" // the subject kind of its questions
)

// UrgentSeverity is the least urgent severity that makes a question of the coordinator or the
// problem-manager urgent.
const UrgentSeverity = 2

// ValidateCoordination checks an answer of the coordinator against the request it was offered,
// in this order; the first failure rejects the whole answer:
//
//  1. The answer is one JSON object with exactly the keys decision, parentId and reason, each a
//     string; decision is group or separate.
//  2. The decision is one of the request's allowed decisions.
//  3. group names one of the offered incidents as the parent; separate names none.
//  4. The reason is not blank.
//
// It returns the grouping to apply.
func ValidateCoordination(req correlate.CoordinateRequest, answer json.RawMessage) (correlate.Grouping, error) {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrInvalidAnswer}, args...)...)
	}
	m, err := stringFields(answer, "decision", "parentId", "reason")
	if err != nil {
		return correlate.Grouping{}, bad("%v", err)
	}
	g := correlate.Grouping{Decision: m["decision"], ParentID: m["parentId"], Reason: m["reason"]}
	if g.Decision != correlate.CoordinateGroup && g.Decision != correlate.CoordinateSeparate {
		return g, bad("decision %q is not group or separate", g.Decision)
	}
	if !contains(req.Allowed, g.Decision) {
		return g, bad("decision %s is not allowed", g.Decision)
	}
	offered := false
	for _, in := range req.Incidents {
		offered = offered || in.IncidentID == g.ParentID
	}
	switch {
	case g.Decision == correlate.CoordinateGroup && !offered:
		return g, bad("parent %q is not an offered incident", g.ParentID)
	case g.Decision == correlate.CoordinateSeparate && g.ParentID != "":
		return g, bad("separate names the parent %q", g.ParentID)
	case strings.TrimSpace(g.Reason) == "":
		return g, bad("the reason is blank")
	}
	return g, nil
}

// stringFields decodes one JSON object whose keys are exactly keys, each a string.
func stringFields(raw json.RawMessage, keys ...string) (map[string]string, error) {
	m, err := object(raw)
	if err != nil {
		return nil, errors.New("the answer is not one JSON object")
	}
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	for k := range m {
		if !want[k] {
			return nil, fmt.Errorf("unknown key %q", k)
		}
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		v, ok := m[k]
		switch {
		case !ok:
			return nil, fmt.Errorf("%s is missing", k)
		case string(bytes.TrimSpace(v)) == "null":
			return nil, fmt.Errorf("%s is null", k)
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			return nil, fmt.Errorf("%s is not a string", k)
		}
		out[k] = s
	}
	return out, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Coordination is the question for the coordinator about one cluster. The rules group the
// cluster by its rule result; a valid answer is written with the actor agent coordinator. The
// question is urgent when an incident of the cluster has a severity of UrgentSeverity or more
// urgent.
func Coordination(c correlate.Cluster) Question {
	req, rule := correlate.PrepareCluster(c)
	urgent := false
	for _, v := range c.Incidents {
		urgent = urgent || v.Incident.Severity <= UrgentSeverity
	}
	agent := correlate.Actor{Kind: store.ByAgent, Name: Coordinator}
	return Question{Judge: Coordinator, Organization: c.Organization, SubjectKind: SubjectCluster,
		SubjectID: c.Subject(), Urgent: urgent, Offered: req, RuleResult: rule,
		Validate: func(answer json.RawMessage) (any, error) { return ValidateCoordination(req, answer) },
		Rule: func(ctx context.Context, tx store.Tx, now time.Time) (any, error) {
			return correlate.ApplyGrouping(ctx, tx, c, rule, correlate.Rules, now)
		},
		Apply: func(ctx context.Context, tx store.Tx, answer any, now time.Time) error {
			_, err := correlate.ApplyGrouping(ctx, tx, c, answer.(correlate.Grouping), agent, now)
			return err
		},
		Revise: func(ctx context.Context, tx store.Tx, written, answer any, now time.Time) error {
			return ReviseGrouping(ctx, tx, c, written.(correlate.Grouped), answer.(correlate.Grouping), agent, now)
		},
	}
}

// ReviseGrouping writes a late answer of the coordinator over what the rules wrote for the
// cluster c. Every case writes an entry judge_late on the rules' parent:
//
//   - When the rules grouped no incident, nothing else is written.
//   - When the rules' parent was merged, is resolved or has a severity a person set, or a child
//     the rules grouped is no longer its child or is resolved, a person has acted: nothing else
//     is written.
//   - group under the rules' parent: nothing else is written.
//   - Otherwise every child the rules grouped is ungrouped (correlate.Ungroup), and for group the
//     answer is applied (correlate.ApplyGrouping). A severity the rules raised is not lowered.
//
// What the rules wrote for another Organization, or a decision of theirs other than group, is
// an error: the rules group every cluster.
func ReviseGrouping(ctx context.Context, tx store.Tx, c correlate.Cluster, written correlate.Grouped,
	answer correlate.Grouping, by correlate.Actor, now time.Time) error {
	if written.Organization != c.Organization || written.Decision != correlate.CoordinateGroup {
		return fmt.Errorf("judge: revise: the rules wrote %q for %q, not a grouping of the cluster of %q",
			written.Decision, written.Organization, c.Organization)
	}
	parent, err := tx.GetIncident(ctx, c.Organization, written.ParentID)
	if err != nil {
		return err
	}
	note := func(how string) error {
		return event(ctx, tx, parent, now, by, EventLate, map[string]any{"decision": answer.Decision,
			"parentId": answer.ParentID, "reason": answer.Reason, "revision": how})
	}
	if len(written.Children) == 0 {
		return note("kept: the rules grouped nothing")
	}
	acted := parent.ParentID != "" || parent.State == store.IncidentResolved || parent.SeveritySetBy == store.ByPerson
	for _, ch := range written.Children {
		in, err := tx.GetIncident(ctx, c.Organization, ch.IncidentID)
		if err != nil {
			return err
		}
		acted = acted || in.ParentID != parent.ID || in.State == store.IncidentResolved
	}
	switch {
	case acted:
		return note("kept: a person acted on the incident")
	case answer.Decision == correlate.CoordinateGroup && answer.ParentID == parent.ID:
		return note("kept")
	}
	for _, ch := range written.Children {
		if _, err := correlate.Ungroup(ctx, tx, c.Organization, parent.ID, ch, by, now); err != nil {
			return err
		}
	}
	if answer.Decision != correlate.CoordinateGroup {
		return note("ungrouped")
	}
	if _, err := correlate.ApplyGrouping(ctx, tx, c, answer, by, now); err != nil {
		return err
	}
	return note("regrouped")
}

// CoordinationTicker asks the coordinator about every cluster of incidents.
type CoordinationTicker struct {
	Store      store.Store
	Dispatcher *Dispatcher
}

// Tick asks about every cluster that has no question in flight and was never asked about, and
// returns the identifiers of the judgements it started. A cluster is named by its newest
// incident, so an incident that joins a decided cluster makes it a new subject. A cluster that
// fails does not stop the clusters after it: Tick goes on and returns the errors of every
// failed cluster, joined.
func (c *CoordinationTicker) Tick(ctx context.Context) ([]string, error) {
	views, err := correlate.LoadRoots(ctx, c.Store, "")
	if err != nil {
		return nil, err
	}
	var asked []string
	var errs []error
	for _, cl := range correlate.Clusters(views) {
		subject := cl.Subject()
		if c.Dispatcher.Busy(cl.Organization, SubjectCluster, subject) {
			continue
		}
		last, err := c.Store.ListJudgements(ctx, store.JudgementFilter{Organization: cl.Organization, Judge: Coordinator,
			SubjectKind: SubjectCluster, SubjectID: subject, Limit: 1})
		if err != nil {
			errs = append(errs, fmt.Errorf("judge: cluster %s: %w", subject, err))
			continue
		}
		if len(last) > 0 {
			continue
		}
		id, err := c.Dispatcher.Ask(ctx, Coordination(cl))
		if errors.Is(err, ErrBusy) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("judge: cluster %s: %w", subject, err))
			continue
		}
		asked = append(asked, id)
	}
	return asked, errors.Join(errs...)
}
