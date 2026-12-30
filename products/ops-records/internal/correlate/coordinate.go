package correlate

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/products/ops-records/internal/store"
)

// The coordinator's decisions about a cluster of incidents that share an entity.
const (
	CoordinateGroup    = "group"    // the incidents become children of one parent, the major incident
	CoordinateSeparate = "separate" // nothing is written
)

// TaskCoordinate names the coordinator's task in its request.
const TaskCoordinate = "coordinate"

// Timeline entries of grouping. A grouped child gets merged and its parent signals_attached
// (EventAttached), as when a person merges; an ungrouped child gets ungrouped and its parent
// signals_detached.
const (
	EventMerged    = "merged"
	EventUngrouped = "ungrouped"
	EventDetached  = "signals_detached"
)

// MaxClusterIncidents is the most incidents a cluster offers. The later ones of a larger set
// form a cluster with the parent at the next decision, once the first ones are grouped.
const MaxClusterIncidents = 20

// Cluster is a set of root incidents of one Organization, open or mitigated, joined by shared
// entities: two incidents are in one cluster when a chain of incidents, each sharing an entity
// with the next, links them.
type Cluster struct {
	Organization string
	Entities     []string       // the entities at least two of its incidents share, sorted
	Incidents    []IncidentView // at least two, ordered by OpenedAt, then ID
}

// Subject names the cluster by its newest incident, so an incident that joins a decided
// cluster makes a new subject, and a decided cluster is not asked about again.
func (c Cluster) Subject() string {
	if len(c.Incidents) == 0 {
		return ""
	}
	return c.Incidents[len(c.Incidents)-1].Incident.ID
}

// ClusterIncident is an incident of a cluster, as the coordinator is shown it.
type ClusterIncident struct {
	IncidentID string    `json:"incidentId"`
	Title      string    `json:"title"`
	Severity   int       `json:"severity"`
	State      string    `json:"state"`
	OpenedAt   time.Time `json:"openedAt"`
	Entities   []string  `json:"entities"`
}

// CoordinateRequest is the question to the coordinator about one cluster.
type CoordinateRequest struct {
	Task         string            `json:"task"` // TaskCoordinate
	Organization string            `json:"organization"`
	Entities     []string          `json:"entities"`
	Incidents    []ClusterIncident `json:"incidents"`
	Allowed      []string          `json:"allowed"`
}

// Grouping is a decision about a cluster, in the form of the coordinator's answer. ParentID is
// empty for separate.
type Grouping struct {
	Decision string `json:"decision"`
	ParentID string `json:"parentId"`
	Reason   string `json:"reason"`
}

// GroupedChild is an incident a grouping made a child, with the signals it moved to the parent.
type GroupedChild struct {
	IncidentID string   `json:"incidentId"`
	Signals    []string `json:"signals"`
}

// Grouped is what a grouping wrote.
type Grouped struct {
	Organization string         `json:"organization"`
	Decision     string         `json:"decision"`
	ParentID     string         `json:"parentId,omitempty"`
	Children     []GroupedChild `json:"children,omitempty"`
	Note         string         `json:"note,omitempty"`
}

// LoadRoots reads the root incidents, open and mitigated, of every Organization (organization
// empty) or of one, each with its signals. It reads at most store.MaxLimit open and as many
// mitigated incidents per call.
func LoadRoots(ctx context.Context, r store.Reader, organization string) ([]IncidentView, error) {
	var out []IncidentView
	for _, state := range []string{store.IncidentOpen, store.IncidentMitigated} {
		ins, err := r.ListIncidents(ctx, store.IncidentFilter{Organization: organization, State: state,
			Limit: store.MaxLimit})
		if err != nil {
			return nil, err
		}
		for _, in := range ins {
			if in.ParentID != "" {
				continue
			}
			ss, err := r.ListSignals(ctx, store.SignalFilter{Organization: in.Organization, IncidentID: in.ID,
				Limit: store.MaxLimit})
			if err != nil {
				return nil, err
			}
			out = append(out, IncidentView{Incident: in, Signals: ss})
		}
	}
	return out, nil
}

// Clusters returns the clusters of the root incidents of views that are open or mitigated,
// Organization by Organization in name order, and within one in the order of their first
// incident. An incident that shares no entity with another is in no cluster.
func Clusters(views []IncidentView) []Cluster {
	byOrg := map[string][]IncidentView{}
	for _, v := range views {
		if v.Incident.ParentID != "" || v.Incident.State == store.IncidentResolved {
			continue
		}
		byOrg[v.Incident.Organization] = append(byOrg[v.Incident.Organization], v)
	}
	orgs := make([]string, 0, len(byOrg))
	for org := range byOrg {
		orgs = append(orgs, org)
	}
	sort.Strings(orgs)
	var out []Cluster
	for _, org := range orgs {
		list := byOrg[org]
		sortIncidents(list)
		up := make([]int, len(list))
		for i := range up {
			up[i] = i
		}
		find := func(i int) int {
			for up[i] != i {
				up[i] = up[up[i]]
				i = up[i]
			}
			return i
		}
		owner := map[string]int{}
		for i, v := range list {
			for _, e := range allEntities(v.Signals) {
				if j, seen := owner[e]; seen {
					up[find(i)] = find(j)
					continue
				}
				owner[e] = i
			}
		}
		members := map[int][]int{}
		var firsts []int
		for i := range list {
			r := find(i)
			if len(members[r]) == 0 {
				firsts = append(firsts, r)
			}
			members[r] = append(members[r], i)
		}
		for _, r := range firsts {
			idx := members[r]
			if len(idx) < 2 {
				continue
			}
			if len(idx) > MaxClusterIncidents {
				idx = idx[:MaxClusterIncidents]
			}
			c := Cluster{Organization: org}
			held := map[string]int{}
			for _, i := range idx {
				c.Incidents = append(c.Incidents, list[i])
				for _, e := range allEntities(list[i].Signals) {
					held[e]++
				}
			}
			for e, n := range held {
				if n >= 2 {
					c.Entities = append(c.Entities, e)
				}
			}
			sort.Strings(c.Entities)
			out = append(out, c)
		}
	}
	return out
}

// CoordinateRule is the rule result for a cluster: group every incident under the one opened
// first.
func CoordinateRule(c Cluster) Grouping {
	return Grouping{Decision: CoordinateGroup, ParentID: c.Incidents[0].Incident.ID,
		Reason: "rule: the incidents share " + strings.Join(c.Entities, ", ") + "; the first opened is the parent"}
}

// PrepareCluster builds the coordinator's request about c and the rule result.
func PrepareCluster(c Cluster) (CoordinateRequest, Grouping) {
	req := CoordinateRequest{Task: TaskCoordinate, Organization: c.Organization, Entities: c.Entities,
		Incidents: make([]ClusterIncident, 0, len(c.Incidents)), Allowed: []string{CoordinateGroup, CoordinateSeparate}}
	for _, v := range c.Incidents {
		req.Incidents = append(req.Incidents, ClusterIncident{IncidentID: v.Incident.ID, Title: v.Incident.Title,
			Severity: v.Incident.Severity, State: v.Incident.State, OpenedAt: v.Incident.OpenedAt,
			Entities: entities(v.Signals)})
	}
	return req, CoordinateRule(c)
}

// ApplyGrouping writes g for the cluster c in the transaction tx, as the actor by:
//
//   - separate writes nothing.
//   - group needs a parent that is an incident of c, or it returns an error wrapping
//     ErrBadDecision and writes nothing. The parent is followed to the incident it was merged
//     into. When that incident is resolved nothing is written.
//   - Every other incident of c that, read again in tx, is still a root and not resolved becomes
//     a child: all its signals move to the parent and its parent is set, with an entry merged on
//     the child and an entry signals_attached on the parent.
//   - The parent becomes as urgent as its most urgent child, never less urgent than it is,
//     unless a person set its severity; a changed severity writes an entry severity.
func ApplyGrouping(ctx context.Context, tx store.Tx, c Cluster, g Grouping, by Actor, now time.Time) (Grouped, error) {
	out := Grouped{Organization: c.Organization, Decision: g.Decision}
	if by.Kind != store.ByRules && by.Kind != store.ByAgent || by.Name == "" {
		return out, fmt.Errorf("%w: actor %q %q", ErrBadDecision, by.Kind, by.Name)
	}
	member := false
	for _, v := range c.Incidents {
		member = member || v.Incident.ID == g.ParentID
	}
	switch {
	case g.Decision == CoordinateSeparate:
		return out, nil
	case g.Decision != CoordinateGroup:
		return out, fmt.Errorf("%w: decision %q", ErrBadDecision, g.Decision)
	case !member:
		return out, fmt.Errorf("%w: parent %q is not an incident of the cluster", ErrBadDecision, g.ParentID)
	}
	parent, err := root(ctx, tx, c.Organization, g.ParentID)
	if err != nil {
		return out, err
	}
	out.ParentID = parent.ID
	if parent.State == store.IncidentResolved {
		out.Note = "the parent is resolved"
		return out, nil
	}
	want := parent.Severity
	for _, v := range c.Incidents {
		child, err := tx.GetIncident(ctx, c.Organization, v.Incident.ID)
		if err != nil {
			return out, err
		}
		if child.ID == parent.ID || child.ParentID != "" || child.State == store.IncidentResolved {
			continue
		}
		signals, err := tx.ListSignals(ctx, store.SignalFilter{Organization: c.Organization, IncidentID: child.ID,
			Limit: store.MaxLimit})
		if err != nil {
			return out, err
		}
		moved, err := moveSignals(ctx, tx, signals, parent.ID)
		if err != nil {
			return out, err
		}
		child.ParentID = parent.ID
		if err := tx.UpdateIncident(ctx, child); err != nil {
			return out, err
		}
		if err := appendEvent(ctx, tx, child, now, by, EventMerged, map[string]any{"into": parent.ID,
			"signals": moved, "entities": c.Entities, "reason": g.Reason}); err != nil {
			return out, err
		}
		if err := appendEvent(ctx, tx, parent, now, by, EventAttached, map[string]any{"from": child.ID,
			"signals": moved, "reason": g.Reason}); err != nil {
			return out, err
		}
		want = min(want, child.Severity)
		out.Children = append(out.Children, GroupedChild{IncidentID: child.ID, Signals: moved})
	}
	if len(out.Children) == 0 {
		out.Note = "no incident was left to group"
		return out, nil
	}
	if parent.SeveritySetBy != store.ByPerson && want < parent.Severity {
		from := parent.Severity
		parent.Severity, parent.SeveritySetBy = want, by.Kind
		if err := tx.UpdateIncident(ctx, parent); err != nil {
			return out, err
		}
		if err := appendEvent(ctx, tx, parent, now, by, EventSeverity, map[string]any{"from": from, "to": want}); err != nil {
			return out, err
		}
	}
	return out, nil
}

// Ungroup makes child a root again when it is still a child of parentID, and moves back the
// signals the grouping moved that are still in the parent, with an entry ungrouped on the child
// and an entry signals_detached on the parent. It reports whether it wrote anything.
func Ungroup(ctx context.Context, tx store.Tx, organization, parentID string, child GroupedChild, by Actor,
	now time.Time) (bool, error) {
	in, err := tx.GetIncident(ctx, organization, child.IncidentID)
	if err != nil || in.ParentID != parentID {
		return false, err
	}
	parent, err := tx.GetIncident(ctx, organization, parentID)
	if err != nil {
		return false, err
	}
	var back []store.Signal
	for _, id := range child.Signals {
		s, err := tx.GetSignal(ctx, organization, id)
		if err != nil {
			return false, err
		}
		if s.IncidentID == parentID {
			back = append(back, s)
		}
	}
	moved, err := moveSignals(ctx, tx, back, in.ID)
	if err != nil {
		return false, err
	}
	in.ParentID = ""
	if err := tx.UpdateIncident(ctx, in); err != nil {
		return false, err
	}
	if err := appendEvent(ctx, tx, in, now, by, EventUngrouped, map[string]any{"from": parentID, "signals": moved}); err != nil {
		return false, err
	}
	return true, appendEvent(ctx, tx, parent, now, by, EventDetached, map[string]any{"to": in.ID, "signals": moved})
}

// CoordinateEngine is the rule path of grouping: it groups every cluster by its rule result,
// without any agent. Tick may be called from several goroutines; one call runs at a time.
type CoordinateEngine struct {
	Store store.Store
	Now   func() time.Time // nil means time.Now

	mu sync.Mutex
}

// Tick groups every cluster, each in its own transaction, and returns what was written, in the
// order of Clusters. A grouped child is no longer a root, so a second call finds nothing.
func (e *CoordinateEngine) Tick(ctx context.Context) ([]Grouped, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if e.Now != nil {
		now = e.Now()
	}
	views, err := LoadRoots(ctx, e.Store, "")
	if err != nil {
		return nil, err
	}
	var out []Grouped
	for _, c := range Clusters(views) {
		var res Grouped
		err := e.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			var err error
			res, err = ApplyGrouping(ctx, tx, c, CoordinateRule(c), Rules, now)
			return err
		})
		if err != nil {
			return out, fmt.Errorf("correlate: cluster %s/%s: %w", c.Organization, c.Subject(), err)
		}
		out = append(out, res)
	}
	return out, nil
}

// allEntities returns the entities of signals, sorted and each once.
func allEntities(signals []store.Signal) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range signals {
		if e := EntityOf(s); !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	sort.Strings(out)
	return out
}

// sortIncidents orders views by the time their incident was opened, then by its identifier.
func sortIncidents(views []IncidentView) {
	sort.Slice(views, func(i, j int) bool {
		a, b := views[i].Incident, views[j].Incident
		if !a.OpenedAt.Equal(b.OpenedAt) {
			return a.OpenedAt.Before(b.OpenedAt)
		}
		return a.ID < b.ID
	})
}
