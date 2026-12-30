package correlate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/ops-records/internal/store"
)

// short names an identifier of the test fixtures: i<n> for an incident, p<n> for a problem
// record, s<n> for a signal and - for none.
func short(id string) string {
	if id == "" {
		return "-"
	}
	n, err := strconv.Atoi(id[len(id)-4:])
	if err != nil {
		return id
	}
	switch {
	case strings.HasPrefix(id, "INC-"):
		return "i" + strconv.Itoa(n)
	case strings.HasPrefix(id, "PRB-"):
		return "p" + strconv.Itoa(n)
	}
	return "s" + strconv.Itoa(n)
}

func shorts(ids []string) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = short(id)
	}
	return strings.Join(out, ",")
}

// dump renders every incident with its timeline, every problem record and every signal of
// the store, one line each, for exact comparison.
func dump(t *testing.T, st store.Store) string {
	t.Helper()
	ctx := context.Background()
	ins, err := st.ListIncidents(ctx, store.IncidentFilter{Limit: store.MaxLimit})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(ins, func(i, j int) bool { return ins[i].ID < ins[j].ID })
	var b strings.Builder
	for _, in := range ins {
		evs, err := st.ListIncidentEvents(ctx, in.Organization, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		kinds := make([]string, len(evs))
		for i, e := range evs {
			kinds[i] = e.Actor + ":" + e.Kind
		}
		fmt.Fprintf(&b, "%s %s parent=%s sev=%d/%s problem=%s events=%s\n", short(in.ID), in.State, short(in.ParentID),
			in.Severity, in.SeveritySetBy, short(in.ProblemID), strings.Join(kinds, ","))
	}
	ps, err := st.SearchProblems(ctx, "", "", store.MaxLimit)
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].ID < ps[j].ID })
	for _, p := range ps {
		fmt.Fprintf(&b, "%s %s %q\n", short(p.ID), p.State, p.Title)
	}
	ss, err := st.ListSignals(ctx, store.SignalFilter{Limit: store.MaxLimit})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(ss, func(i, j int) bool { return ss[i].ID < ss[j].ID })
	for _, s := range ss {
		fmt.Fprintf(&b, "%s>%s\n", short(s.ID), short(s.IncidentID))
	}
	return b.String()
}

func fmtGrouped(g Grouped) string {
	children := make([]string, len(g.Children))
	for i, c := range g.Children {
		children[i] = short(c.IncidentID) + ":" + shorts(c.Signals)
	}
	return fmt.Sprintf("%s %s [%s] %s", g.Decision, short(g.ParentID), strings.Join(children, " "), g.Note)
}

// openedAt sets the time an incident was opened to t0 + d.
func openedAt(d time.Duration) func(*store.Incident) {
	return func(in *store.Incident) { in.OpenedAt = t0.Add(d) }
}

// of puts the signal in incident n.
func of(n int, s store.Signal) store.Signal { s.IncidentID = incID(n); return s }

// resolve makes in resolved at at.
func resolve(in *store.Incident, at time.Time) {
	in.State, in.ResolvedAt = store.IncidentResolved, &at
}

// update writes f's change to incident n of acme.
func update(n int, f func(*store.Incident)) func(context.Context, store.Tx) error {
	return func(ctx context.Context, tx store.Tx) error {
		in, err := tx.GetIncident(ctx, "acme", incID(n))
		if err != nil {
			return err
		}
		f(&in)
		return tx.UpdateIncident(ctx, in)
	}
}

const (
	entWeb = "deployment/acme/web"
	entDB  = "statefulset/acme/db"
)

func TestClusters(t *testing.T) {
	wv := func(n int) store.Signal { return sig(n, "deployment", "acme/web", 3, 0) }
	dv := func(n int) store.Signal { return sig(n, "statefulset", "acme/db", 3, 0) }
	av := func(n int) store.Signal { return sig(n, "deployment", "acme/api", 3, 0) }
	beta := func(v IncidentView) IncidentView {
		v.Incident.Organization = "beta"
		v.Incident.ID = "INC-" + ulid(800+len(v.Signals))
		return v
	}
	merged := func(v IncidentView) IncidentView { v.Incident.ParentID = incID(99); return v }
	resolved := func(v IncidentView) IncidentView { resolve(&v.Incident, t0); return v }
	many := make([]IncidentView, 0, MaxClusterIncidents+2)
	for n := 1; n <= MaxClusterIncidents+2; n++ {
		many = append(many, view(n, 3, time.Duration(n)*time.Minute, wv(n)))
	}
	cases := []struct {
		name  string
		views []IncidentView
		want  []string // per cluster: organization, subject, incidents, entities
	}{
		{"two incidents that share an entity", []IncidentView{view(2, 3, time.Minute, wv(2)), view(1, 3, 0, wv(1), av(3))},
			[]string{"acme i2 [i1,i2] [" + entWeb + "]"}},
		{"a chain of shared entities is one cluster", []IncidentView{view(1, 3, 0, wv(1)), view(2, 3, time.Minute, wv(2), dv(3)),
			view(3, 3, 2*time.Minute, dv(4))}, []string{"acme i3 [i1,i2,i3] [" + entWeb + " " + entDB + "]"}},
		{"incidents opened at once are ordered by identifier", []IncidentView{view(5, 3, 0, wv(1)), view(4, 3, 0, wv(2))},
			[]string{"acme i5 [i4,i5] [" + entWeb + "]"}},
		{"no shared entity, no cluster", []IncidentView{view(1, 3, 0, wv(1)), view(2, 3, 0, dv(2))}, nil},
		{"one incident alone is no cluster", []IncidentView{view(1, 3, 0, wv(1), wv(2))}, nil},
		{"Organizations never share a cluster", []IncidentView{view(1, 3, 0, wv(1)), beta(view(2, 3, 0, wv(2)))}, nil},
		{"a merged or resolved incident joins no cluster", []IncidentView{view(1, 3, 0, wv(1)), merged(view(2, 3, 0, wv(2))),
			resolved(view(3, 3, 0, wv(3)))}, nil},
		{"two clusters, in the order of their first incident", []IncidentView{view(3, 3, 0, dv(3)), view(1, 3, time.Minute, wv(1)),
			view(4, 3, 2*time.Minute, dv(4)), view(2, 3, 3*time.Minute, wv(2))},
			[]string{"acme i4 [i3,i4] [" + entDB + "]", "acme i2 [i1,i2] [" + entWeb + "]"}},
		{"Organizations in name order", []IncidentView{beta(view(1, 3, 0, wv(1))), beta(view(2, 3, 0, wv(2), av(3))),
			view(3, 3, time.Hour, dv(4)), view(4, 3, time.Hour, dv(5))},
			[]string{"acme i4 [i3,i4] [" + entDB + "]", "beta i802 [i801,i802] [" + entWeb + "]"}},
		{"a cluster offers its oldest incidents", many, []string{fmt.Sprintf("acme i%d [%s] [%s]", MaxClusterIncidents,
			func() string {
				var s []string
				for n := 1; n <= MaxClusterIncidents; n++ {
					s = append(s, "i"+strconv.Itoa(n))
				}
				return strings.Join(s, ",")
			}(), entWeb)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, cl := range Clusters(c.views) {
				var ids []string
				for _, v := range cl.Incidents {
					ids = append(ids, v.Incident.ID)
				}
				got = append(got, fmt.Sprintf("%s %s [%s] %v", cl.Organization, short(cl.Subject()), shorts(ids), cl.Entities))
			}
			if fmt.Sprint(got) != fmt.Sprint(c.want) {
				t.Fatalf("clusters\n%v\nwant\n%v", got, c.want)
			}
		})
	}
	if s := (Cluster{}).Subject(); s != "" {
		t.Fatalf("an empty cluster names %q", s)
	}
}

func TestPrepareCluster(t *testing.T) {
	a := view(1, 3, 0, sig(1, "deployment", "acme/web", 3, 0), sig(2, "deployment", "acme/api", 3, 0))
	b := view(2, 2, time.Minute, sig(3, "deployment", "acme/web", 2, 0))
	b.Incident.State = store.IncidentMitigated
	cs := Clusters([]IncidentView{b, a})
	if len(cs) != 1 {
		t.Fatalf("clusters %+v", cs)
	}
	req, rule := PrepareCluster(cs[0])
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"task":"coordinate","organization":"acme","entities":["deployment/acme/web"],"incidents":[` +
		`{"incidentId":"` + incID(1) + `","title":"incident 1","severity":3,"state":"open","openedAt":"2026-12-01T09:00:00Z",` +
		`"entities":["deployment/acme/api","deployment/acme/web"]},` +
		`{"incidentId":"` + incID(2) + `","title":"incident 2","severity":2,"state":"mitigated","openedAt":"2026-12-01T09:01:00Z",` +
		`"entities":["deployment/acme/web"]}],"allowed":["group","separate"]}`
	if string(raw) != want {
		t.Fatalf("request\n%s\nwant\n%s", raw, want)
	}
	if rule != (Grouping{Decision: CoordinateGroup, ParentID: incID(1),
		Reason: "rule: the incidents share deployment/acme/web; the first opened is the parent"}) {
		t.Fatalf("rule %+v", rule)
	}
}

// groupingStore seeds incidents 1, 2 and 3, opened in that order, where 1 and 2 share the web
// deployment and 2 and 3 the db statefulset, and incident 9, which holds no signal.
func groupingStore(t *testing.T, mutate1 func(*store.Incident)) *store.Memory {
	return seed(t, []store.Incident{
		incident(1, 3, func(in *store.Incident) {
			openedAt(-2 * time.Hour)(in)
			if mutate1 != nil {
				mutate1(in)
			}
		}),
		incident(2, 1, openedAt(-time.Hour)),
		incident(3, 4, openedAt(-30*time.Minute)),
		incident(9, 3, openedAt(-3*time.Hour)),
	}, []store.Signal{
		of(1, sig(1, "deployment", "acme/web", 3, 0)),
		of(2, sig(2, "deployment", "acme/web", 1, 0)),
		of(2, sig(3, "statefulset", "acme/db", 1, 0)),
		of(3, sig(4, "statefulset", "acme/db", 4, 0)),
	})
}

func clusterOf(t *testing.T, st store.Store) Cluster {
	t.Helper()
	views, err := LoadRoots(context.Background(), st, "acme")
	if err != nil {
		t.Fatal(err)
	}
	cs := Clusters(views)
	if len(cs) != 1 {
		t.Fatalf("clusters %+v", cs)
	}
	return cs[0]
}

func TestApplyGrouping(t *testing.T) {
	agent := Actor{Kind: store.ByAgent, Name: "coordinator"}
	person := func(in *store.Incident) { in.SeveritySetBy = store.ByPerson }
	group := func(n int) Grouping { return Grouping{Decision: CoordinateGroup, ParentID: incID(n), Reason: "shared"} }
	const untouched = "i1 open parent=- sev=3/rules problem=- events=\n" +
		"i2 open parent=- sev=1/rules problem=- events=\n" +
		"i3 open parent=- sev=4/rules problem=- events=\n" +
		"i9 open parent=- sev=3/rules problem=- events=\n" +
		"s1>i1\ns2>i2\ns3>i2\ns4>i3\n"
	cases := []struct {
		name      string
		mutate1   func(*store.Incident)
		meanwhile func(context.Context, store.Tx) error // a change after the cluster was read
		g         Grouping
		by        Actor
		wantErr   error
		want      string // fmtGrouped
		after     string // dump; empty means untouched
	}{
		{"the rules group every incident under the first opened, as urgent as the most urgent", nil, nil,
			group(1), Rules, nil, "group i1 [i2:s2,s3 i3:s4] ",
			"i1 open parent=- sev=1/rules problem=- events=correlate-rules:signals_attached,correlate-rules:signals_attached,correlate-rules:severity\n" +
				"i2 open parent=i1 sev=1/rules problem=- events=correlate-rules:merged\n" +
				"i3 open parent=i1 sev=4/rules problem=- events=correlate-rules:merged\n" +
				"i9 open parent=- sev=3/rules problem=- events=\n" +
				"s1>i1\ns2>i1\ns3>i1\ns4>i1\n"},
		{"an agent may choose another parent, which keeps its urgency", nil, nil, group(2), agent, nil,
			"group i2 [i1:s1 i3:s4] ",
			"i1 open parent=i2 sev=3/rules problem=- events=coordinator:merged\n" +
				"i2 open parent=- sev=1/rules problem=- events=coordinator:signals_attached,coordinator:signals_attached\n" +
				"i3 open parent=i2 sev=4/rules problem=- events=coordinator:merged\n" +
				"i9 open parent=- sev=3/rules problem=- events=\n" +
				"s1>i2\ns2>i2\ns3>i2\ns4>i2\n"},
		{"a severity a person set is never changed", person, nil, group(1), agent, nil, "group i1 [i2:s2,s3 i3:s4] ",
			"i1 open parent=- sev=3/person problem=- events=coordinator:signals_attached,coordinator:signals_attached\n" +
				"i2 open parent=i1 sev=1/rules problem=- events=coordinator:merged\n" +
				"i3 open parent=i1 sev=4/rules problem=- events=coordinator:merged\n" +
				"i9 open parent=- sev=3/rules problem=- events=\n" +
				"s1>i1\ns2>i1\ns3>i1\ns4>i1\n"},
		{"separate writes nothing", nil, nil, Grouping{Decision: CoordinateSeparate, Reason: "apart"}, agent, nil,
			"separate - [] ", ""},
		{"a member resolved meanwhile stays as it is", nil, update(3, func(in *store.Incident) { resolve(in, t0) }),
			group(1), Rules, nil, "group i1 [i2:s2,s3] ",
			"i1 open parent=- sev=1/rules problem=- events=correlate-rules:signals_attached,correlate-rules:severity\n" +
				"i2 open parent=i1 sev=1/rules problem=- events=correlate-rules:merged\n" +
				"i3 resolved parent=- sev=4/rules problem=- events=\n" +
				"i9 open parent=- sev=3/rules problem=- events=\n" +
				"s1>i1\ns2>i1\ns3>i1\ns4>i3\n"},
		{"a member merged meanwhile stays as it is", nil, update(2, func(in *store.Incident) { in.ParentID = incID(9) }),
			group(1), Rules, nil, "group i1 [i3:s4] ",
			"i1 open parent=- sev=3/rules problem=- events=correlate-rules:signals_attached\n" +
				"i2 open parent=i9 sev=1/rules problem=- events=\n" +
				"i3 open parent=i1 sev=4/rules problem=- events=correlate-rules:merged\n" +
				"i9 open parent=- sev=3/rules problem=- events=\n" +
				"s1>i1\ns2>i2\ns3>i2\ns4>i1\n"},
		{"a parent merged meanwhile is followed to the incident it joined", nil,
			update(1, func(in *store.Incident) { in.ParentID = incID(9) }), group(1), Rules, nil, "group i9 [i2:s2,s3 i3:s4] ",
			"i1 open parent=i9 sev=3/rules problem=- events=\n" +
				"i2 open parent=i9 sev=1/rules problem=- events=correlate-rules:merged\n" +
				"i3 open parent=i9 sev=4/rules problem=- events=correlate-rules:merged\n" +
				"i9 open parent=- sev=1/rules problem=- events=correlate-rules:signals_attached,correlate-rules:signals_attached,correlate-rules:severity\n" +
				"s1>i1\ns2>i9\ns3>i9\ns4>i9\n"},
		{"a resolved parent writes nothing", nil, update(1, func(in *store.Incident) { resolve(in, t0) }), group(1), Rules, nil,
			"group i1 [] the parent is resolved",
			"i1 resolved parent=- sev=3/rules problem=- events=\n" +
				"i2 open parent=- sev=1/rules problem=- events=\n" +
				"i3 open parent=- sev=4/rules problem=- events=\n" +
				"i9 open parent=- sev=3/rules problem=- events=\n" +
				"s1>i1\ns2>i2\ns3>i2\ns4>i3\n"},
		{"no member left writes nothing", nil, func(ctx context.Context, tx store.Tx) error {
			if err := update(2, func(in *store.Incident) { resolve(in, t0) })(ctx, tx); err != nil {
				return err
			}
			return update(3, func(in *store.Incident) { resolve(in, t0) })(ctx, tx)
		}, group(1), Rules, nil, "group i1 [] no incident was left to group",
			"i1 open parent=- sev=3/rules problem=- events=\n" +
				"i2 resolved parent=- sev=1/rules problem=- events=\n" +
				"i3 resolved parent=- sev=4/rules problem=- events=\n" +
				"i9 open parent=- sev=3/rules problem=- events=\n" +
				"s1>i1\ns2>i2\ns3>i2\ns4>i3\n"},
		{"a parent outside the cluster is refused", nil, nil, group(9), agent, ErrBadDecision, "", ""},
		{"an unknown decision is refused", nil, nil, Grouping{Decision: "merge", ParentID: incID(1)}, agent, ErrBadDecision, "", ""},
		{"a person is no actor of a decision", nil, nil, group(1), Actor{Kind: store.ByPerson, Name: "a@acme.example"},
			ErrBadDecision, "", ""},
		{"an actor needs a name", nil, nil, group(1), Actor{Kind: store.ByAgent}, ErrBadDecision, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			st := groupingStore(t, c.mutate1)
			cl := clusterOf(t, st)
			before := dump(t, st)
			if c.mutate1 == nil && before != untouched {
				t.Fatalf("seed\n%s", before)
			}
			if c.meanwhile != nil {
				if err := st.InTx(ctx, c.meanwhile); err != nil {
					t.Fatal(err)
				}
				before = dump(t, st)
			}
			var got Grouped
			err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
				var err error
				got, err = ApplyGrouping(ctx, tx, cl, c.g, c.by, t0)
				return err
			})
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("error %v, want %v", err, c.wantErr)
				}
				if after := dump(t, st); after != before {
					t.Fatalf("an error wrote\n%s", after)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s := fmtGrouped(got); s != c.want {
				t.Fatalf("result %q, want %q", s, c.want)
			}
			want := c.after
			if want == "" {
				want = before
			}
			if after := dump(t, st); after != want {
				t.Fatalf("store\n%s\nwant\n%s", after, want)
			}
		})
	}
}

// TestGroupingTimeline: the entries name the actor and hold the decision.
func TestGroupingTimeline(t *testing.T) {
	ctx := context.Background()
	st := groupingStore(t, nil)
	cl := clusterOf(t, st)
	by := Actor{Kind: store.ByAgent, Name: "coordinator"}
	if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, err := ApplyGrouping(ctx, tx, cl, Grouping{Decision: CoordinateGroup, ParentID: incID(1), Reason: "one outage"}, by, t0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	events := func(n int) string {
		evs, err := st.ListIncidentEvents(ctx, "acme", incID(n))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range evs {
			if !e.At.Equal(t0) || e.ActorKind != store.ByAgent || e.Actor != by.Name {
				t.Fatalf("event %+v", e)
			}
			out = append(out, e.Kind+" "+strings.ReplaceAll(string(e.Data), ulid(0)[:22], ""))
		}
		return strings.Join(out, "\n")
	}
	if got, want := events(2), `merged {"entities":["deployment/acme/web","statefulset/acme/db"],"into":"INC-0001",`+
		`"reason":"one outage","signals":["0002","0003"]}`; got != want {
		t.Fatalf("child\n%s\nwant\n%s", got, want)
	}
	if got, want := events(1), `signals_attached {"from":"INC-0002","reason":"one outage","signals":["0002","0003"]}`+"\n"+
		`signals_attached {"from":"INC-0003","reason":"one outage","signals":["0004"]}`+"\n"+
		`severity {"from":3,"to":1}`; got != want {
		t.Fatalf("parent\n%s\nwant\n%s", got, want)
	}
	in, err := st.GetIncident(ctx, "acme", incID(1))
	if err != nil || in.SeveritySetBy != store.ByAgent {
		t.Fatalf("parent %+v %v", in, err)
	}
}

func TestUngroup(t *testing.T) {
	ctx := context.Background()
	st := groupingStore(t, nil)
	cl := clusterOf(t, st)
	var g Grouped
	if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		g, err = ApplyGrouping(ctx, tx, cl, CoordinateRule(cl), Rules, t0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	by := Actor{Kind: store.ByAgent, Name: "coordinator"}
	ungroup := func(child GroupedChild) bool {
		var wrote bool
		if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			var err error
			wrote, err = Ungroup(ctx, tx, "acme", g.ParentID, child, by, t0.Add(time.Minute))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return wrote
	}
	// Signal 3 moved on to incident 9 since: it stays there.
	if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		s, err := tx.GetSignal(ctx, "acme", ulid(3))
		if err != nil {
			return err
		}
		s.IncidentID = incID(9)
		return tx.UpdateSignal(ctx, s)
	}); err != nil {
		t.Fatal(err)
	}
	if !ungroup(g.Children[0]) {
		t.Fatal("ungroup wrote nothing")
	}
	want := "i1 open parent=- sev=1/rules problem=- events=correlate-rules:signals_attached,correlate-rules:signals_attached,correlate-rules:severity,coordinator:signals_detached\n" +
		"i2 open parent=- sev=1/rules problem=- events=correlate-rules:merged,coordinator:ungrouped\n" +
		"i3 open parent=i1 sev=4/rules problem=- events=correlate-rules:merged\n" +
		"i9 open parent=- sev=3/rules problem=- events=\n" +
		"s1>i1\ns2>i2\ns3>i9\ns4>i1\n"
	if got := dump(t, st); got != want {
		t.Fatalf("store\n%s\nwant\n%s", got, want)
	}
	if ungroup(g.Children[0]) {
		t.Fatal("a second ungroup wrote again")
	}
	if got := dump(t, st); got != want {
		t.Fatalf("a second ungroup changed the store\n%s", got)
	}
	evs, err := st.ListIncidentEvents(ctx, "acme", incID(2))
	if err != nil {
		t.Fatal(err)
	}
	if d := string(evs[len(evs)-1].Data); d != `{"from":"`+incID(1)+`","signals":["`+ulid(2)+`"]}` {
		t.Fatalf("ungrouped %s", d)
	}
}

func TestCoordinateEngineTick(t *testing.T) {
	ctx := context.Background()
	st := seed(t, []store.Incident{
		incident(1, 3, openedAt(-time.Hour)),
		incident(2, 2, nil),
		incident(3, 3, nil),
		incident(4, 3, func(in *store.Incident) { in.Organization = "beta" }),
	}, []store.Signal{
		of(1, sig(1, "deployment", "acme/web", 3, 0)),
		of(2, sig(2, "deployment", "acme/web", 2, 0)),
		of(3, sig(3, "deployment", "acme/api", 3, 0)),
		with(of(4, sig(4, "deployment", "acme/web", 3, 0)), func(s *store.Signal) { s.Organization = "beta" }),
	})
	e := &CoordinateEngine{Store: st, Now: func() time.Time { return t0 }}
	got, err := e.Tick(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Organization != "acme" || fmtGrouped(got[0]) != "group i1 [i2:s2] " {
		t.Fatalf("tick %+v", got)
	}
	want := "i1 open parent=- sev=2/rules problem=- events=correlate-rules:signals_attached,correlate-rules:severity\n" +
		"i2 open parent=i1 sev=2/rules problem=- events=correlate-rules:merged\n" +
		"i3 open parent=- sev=3/rules problem=- events=\n" +
		"i4 open parent=- sev=3/rules problem=- events=\n" +
		"s1>i1\ns2>i1\ns3>i3\ns4>i4\n"
	if d := dump(t, st); d != want {
		t.Fatalf("store\n%s\nwant\n%s", d, want)
	}
	if again, err := e.Tick(ctx); err != nil || len(again) != 0 {
		t.Fatalf("a second tick %+v %v", again, err)
	}
}
