package observe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// conn is one connection as the exporter gives it: bytes behind the writer.
type conn struct{ app, sent, flush, replay string }

// row is a standby that has all it was sent and is diff bytes behind.
func row(app, diff string) conn { return conn{app, diff, diff, diff} }

// metrics is one answer of a CNPG instance's metrics endpoint.
func metrics(inRecovery, count string, rows ...conn) string {
	var b strings.Builder
	family := func(name string, value func(conn) string) {
		b.WriteString("# TYPE " + name + " gauge\n")
		for i, r := range rows {
			if v := value(r); v != "" {
				fmt.Fprintf(&b, "%s{application_name=%q,client_addr=\"\",client_port=\"%d\"} %s\n", name, r.app, i, v)
			}
		}
	}
	b.WriteString("# TYPE cnpg_pg_replication_in_recovery gauge\ncnpg_pg_replication_in_recovery " + inRecovery + "\n" +
		"# TYPE cnpg_pg_replication_streaming_replicas gauge\ncnpg_pg_replication_streaming_replicas " + count + "\n")
	family("cnpg_pg_stat_replication_sent_diff_bytes", func(c conn) string { return c.sent })
	family("cnpg_pg_stat_replication_flush_diff_bytes", func(c conn) string { return c.flush })
	family("cnpg_pg_stat_replication_replay_diff_bytes", func(c conn) string { return c.replay })
	return b.String()
}

// diverged are the rows a PostgreSQL 16 primary gave, through the exporter's
// query, for an old writer that came back with a WAL tail of its own. The
// connection stays in the list in state "startup".
var diverged = []conn{
	{"db-b", "1376", "-13216", "-13216"},   // released writer, just back
	{"db-b", "1432", "-13160", "-13160"},   // later, still behind that tail
	{"db-b", "1792", "-12800", "-12800"},   // pinned to it again
	{"db-b", "162600", "148008", "148008"}, // the writer has passed the tail: writes wait
	{"db-b", "5144808", "-72", "-72"},      // the peer after a failover inside the region
	{"db-b", "280", "160", "160"},          // the same, later
}

func TestReadStream(t *testing.T) {
	type want struct {
		streams    transition.Tri
		lag, apply int64
		missing    string
	}
	yes, no, unknown := transition.True, transition.False, transition.Unknown
	many := strconv.Itoa(transition.CaughtUpLagBytes + 1)
	cases := map[string]struct {
		body string
		want want
	}{
		"streams, idle":                       {metrics("0", "1", row("db-b", "0")), want{yes, 0, 0, "db-a-2,db-a-3"}},
		"streams beside its local ones":       {metrics("0", "3", row("db-a-2", "0"), row("db-b", "7"), row("db-a-3", "8")), want{yes, 7, 7, ""}},
		"sent more than it has flushed":       {metrics("0", "1", conn{"db-b", "0", "4096", "8192"}), want{yes, 4096, 8192, "db-a-2,db-a-3"}},
		"receives and does not apply":         {metrics("0", "1", conn{"db-b", "0", "0", many}), want{yes, 0, transition.CaughtUpLagBytes + 1, "db-a-2,db-a-3"}},
		"two connections, one old":            {metrics("0", "2", diverged[1], row("db-b", "9")), want{yes, 9, 9, "db-a-2,db-a-3"}},
		"no connection at all":                {metrics("0", "0"), want{no, 0, 0, "db-a-2,db-a-3"}},
		"only its local ones":                 {metrics("0", "2", row("db-a-2", "0"), row("db-a-3", "0")), want{no, 0, 0, ""}},
		"a local one that went its own way":   {metrics("0", "2", conn{"db-a-2", "1376", "-13216", "-13216"}, row("db-b", "0")), want{yes, 0, 0, "db-a-2,db-a-3"}},
		"a local one far behind":              {metrics("0", "3", row("db-a-2", many), row("db-a-3", "0"), row("db-b", "0")), want{yes, 0, 0, "db-a-2"}},
		"without the pin one local is enough": {metrics("0", "3", row("db-a-2", many), row("db-a-3", "0"), row("db-b", "0")), want{yes, 0, 0, ""}},
		"a connection of something else":      {metrics("0", "1", conn{"backup", "0", "NaN", ""}), want{no, 0, 0, "db-a-2,db-a-3"}},
		"connected, nothing flushed yet":      {metrics("0", "1", conn{"db-b", "0", "NaN", "0"}), want{no, 0, 0, "db-a-2,db-a-3"}},
		"a position is missing":               {metrics("0", "1", conn{"db-b", "", "0", "0"}), want{unknown, 0, 0, ""}},
		"counts more than it lists":           {metrics("0", "1"), want{unknown, 0, 0, ""}},
		"no count":                            {"cnpg_pg_replication_in_recovery 0\n", want{unknown, 0, 0, ""}},
		"the instance is not a primary":       {metrics("1", "0"), want{unknown, 0, 0, ""}},
		"not a metrics answer":                {"<html>", want{unknown, 0, 0, ""}},
		"empty":                               {"", want{unknown, 0, 0, ""}},
	}
	for i, d := range diverged {
		cases[fmt.Sprintf("an old writer that came back, row %d", i)] = struct {
			body string
			want want
		}{metrics("0", "1", d), want{no, 0, 0, "db-a-2,db-a-3"}}
	}
	for name, c := range cases {
		s := transition.StandbyStream{Peer: "db-b", Pinned: name != "without the pin one local is enough"}
		readStream(strings.NewReader(c.body), []string{"db-a-2", "db-a-3"}, &s)
		got := want{s.Streams, s.LagBytes, s.ApplyLagBytes, strings.Join(s.LocalMissing, ",")}
		if got != c.want || (s.Streams == unknown) != (s.Detail != "") {
			t.Errorf("%s: %+v", name, s)
		}
	}
}

// The bytes only the peer holds: what it has flushed beyond what it was sent.
// They are named only while it does not follow.
func TestReadStream_HowFarThePeerIsAhead(t *testing.T) {
	read := func(rows ...conn) int64 {
		s := transition.StandbyStream{Peer: "db-b"}
		readStream(strings.NewReader(metrics("0", strconv.Itoa(len(rows)), rows...)), nil, &s)
		return s.AheadBytes
	}
	if got := read(conn{"db-b", "1376", "-13216", "-13216"}); got != 14592 {
		t.Errorf("the peer is 14592 bytes ahead, read %d", got)
	}
	if got := read(conn{"db-b", "1376", "-13216", "-13216"}, row("db-b", "9")); got != 0 {
		t.Errorf("a peer that follows is read as %d bytes ahead", got)
	}
	if got := read(conn{"db-a-2", "1376", "-13216", "-13216"}); got != 0 {
		t.Errorf("another instance's bytes are read as the peer's: %d", got)
	}
}

// An old writer that came back with a WAL tail of its own, from the reading to
// the decision: the writer in b never waits for it again, is released if it
// does, and is not demoted in its favour.
func TestAnOldWriterThatCameBackIsNeverTheStandby(t *testing.T) {
	m := transition.Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: []string{"b", "a"}}
	gs, _ := transition.Groups([]transition.Member{m})
	p := transition.Policy{RegionLoss: 300 * time.Second, PhaseTimeout: 900 * time.Second, GitWriterMoves: true}
	plan := func(waits bool, desired string, c conn) (time.Duration, *transition.Commit) {
		start := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
		clk := transition.StandbyClock{}
		for now := start; now.Sub(start) < 4000*time.Second; now = now.Add(10 * time.Second) {
			s := &transition.StandbyStream{Peer: "db-b", Pinned: waits}
			readStream(strings.NewReader(metrics("0", "1", c)), nil, s)
			st := func(primary bool, s *transition.StandbyStream) transition.RegionView {
				running := transition.False
				if primary {
					running = transition.True
				}
				return transition.RegionView{Reachable: true, LastSeen: now, Members: map[string]transition.MemberStatus{m.Key(): {
					Observed: true, AppliedPrimary: "b", ReleaseReady: true,
					DB: transition.DBStatus{Found: true, Ready: true, Primary: primary, RunningPrimary: running, PeerRule: true, Standby: s}}}}
			}
			v := transition.View{Now: now, Regions: map[string]transition.RegionView{"b": st(true, s), "a": st(false, nil)},
				Files: map[string]map[string]transition.FileView{m.Key(): {
					"b": {Exists: true, Desired: desired, Fields: regionfile.TransitionFields{Primary: "b", PeerStandby: waits}},
					"a": {Exists: true, Desired: desired, Fields: regionfile.TransitionFields{Primary: "b"}}}}}
			clk = clk.Next(v.Regions["b"], m.Key(), now)
			v.Standbys = map[string]map[string]transition.StandbyClock{m.Key(): {"b": clk}}
			if res := transition.Plan(gs[0], nil, v, p); res.Commit != nil {
				return now.Sub(start), res.Commit
			}
		}
		return 0, nil
	}
	for i, d := range diverged {
		if at, c := plan(false, "b", d); c != nil {
			t.Errorf("row %d: the released writer waits for it again after %s: %+v", i, at, c)
		}
		if at, c := plan(true, "b", d); c == nil || c.Fields.PeerStandby || at != p.RegionLoss+10*time.Second {
			t.Errorf("row %d: the writer that waits for it is not released at its bound: %s %+v", i, at, c)
		}
		if at, c := plan(false, "a", d); c != nil {
			t.Errorf("row %d: the move back to it begins after %s: %+v", i, at, c)
		}
	}
	// The same loop with a standby that follows does all three.
	if at, c := plan(false, "b", row("db-b", "0")); c == nil || !c.Fields.PeerStandby || at != transition.StandbyHold {
		t.Errorf("a standby that follows is not waited for again: %s %+v", at, c)
	}
	if at, c := plan(true, "a", row("db-b", "0")); c == nil || at != transition.StandbyHold {
		t.Errorf("the move to a standby that follows does not begin after the hold: %s %+v", at, c)
	}
}

// writers is a region whose apps each run the writer of a pair.
func writers(apps ...string) *Observer {
	var objs []runtime.Object
	for _, app := range apps {
		objs = append(objs, &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
			"metadata": map[string]interface{}{"name": app, "namespace": "acme", "labels": map[string]interface{}{LabelApp: app, LabelRegion: region}},
			"spec":     map[string]interface{}{"releaseName": app, "targetNamespace": "acme"},
		}}, &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
			"metadata": map[string]interface{}{"name": app + "-db-a", "namespace": "acme", "labels": map[string]interface{}{"app.kubernetes.io/instance": app},
				"annotations": map[string]interface{}{AnnotationPeerStandbyRule: "true"}},
			"spec": map[string]interface{}{"replica": map[string]interface{}{"self": app + "-db-a", "primary": app + "-db-a", "source": app + "-db-b"},
				"postgresql": map[string]interface{}{"synchronous": map[string]interface{}{"number": int64(2), "standbyNamesPre": []interface{}{app + "-db-b"}}}},
			"status": map[string]interface{}{"currentPrimary": app + "-db-a-1", "instanceNames": []interface{}{app + "-db-a-1", app + "-db-a-2"}, "instancesReportedState": map[string]interface{}{
				app + "-db-a-1": map[string]interface{}{"isPrimary": true, "ip": "192.0.2.10"},
				app + "-db-a-2": map[string]interface{}{"isPrimary": false, "ip": "192.0.2.11"}}},
		}})
	}
	return &Observer{Region: region, Dyn: dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		HelmReleaseGVR: "HelmReleaseList", CNPGClusterGVR: "ClusterList", ApplicationGVR: "ApplicationList",
	}, objs...)}
}

func targets(apps ...string) []Target {
	var ts []Target
	for _, app := range apps {
		ts = append(ts, Target{Namespace: "acme", App: app, Stateful: true})
	}
	return ts
}

func TestObserve_StandbyIsReadFromThePresentPrimary(t *testing.T) {
	o := writers("wp")
	var asked []string
	o.Metrics = func(_ context.Context, ip string) (io.ReadCloser, error) {
		asked = append(asked, ip)
		return io.NopCloser(strings.NewReader(metrics("0", "1", row("wp-db-b", "4096")))), nil
	}
	got := o.Observe(context.Background(), targets("wp"))["acme/wp"].DB.Standby
	if got == nil || !got.Pinned || got.Peer != "wp-db-b" || !got.CaughtUp() || !slices.Equal(got.LocalMissing, []string{"wp-db-a-2"}) || len(asked) != 1 || asked[0] != "192.0.2.10" {
		t.Fatalf("asked %v, got %+v", asked, got)
	}
	// The reading reaches the other region whole.
	raw, err := json.Marshal(transition.DBStatus{Standby: got})
	if err != nil {
		t.Fatal(err)
	}
	var back transition.DBStatus
	if err := json.Unmarshal(raw, &back); err != nil || !reflect.DeepEqual(back.Standby, got) {
		t.Fatalf("%s -> %+v %v", raw, back.Standby, err)
	}

	// Where only the peer must confirm, no write waits for a local one.
	cl, err := o.Dyn.Resource(CNPGClusterGVR).Namespace("acme").Get(context.Background(), "wp-db-a", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(cl.Object, int64(1), "spec", "postgresql", "synchronous", "number")
	if pinned, locals := standbysOf(cl); !pinned || locals != nil {
		t.Fatalf("number 1 with the peer named: %t %v", pinned, locals)
	}

	// A failed read is no reading; it never says "no connection".
	o.Metrics = func(context.Context, string) (io.ReadCloser, error) { return nil, errors.New("refused") }
	if got := o.Observe(context.Background(), targets("wp"))["acme/wp"].DB.Standby; got == nil || got.Streams != transition.Unknown || !strings.Contains(got.Detail, "refused") {
		t.Fatalf("failed read: %+v", got)
	}
}

// A Cluster whose chart does not declare the rule (a pair of another chart, or
// this one before it) is not asked and carries nothing of the rule.
func TestObserve_StandbyOnlyOfAChartThatDeclaresIt(t *testing.T) {
	for name, annotations := range map[string]map[string]string{"declared": {AnnotationPeerStandbyRule: "true"}, "none": nil, "another value": {AnnotationPeerStandbyRule: "false"}} {
		o, asked := writers("wp"), 0
		o.Metrics = func(context.Context, string) (io.ReadCloser, error) {
			asked++
			return nil, errors.New("refused")
		}
		cl, err := o.Dyn.Resource(CNPGClusterGVR).Namespace("acme").Get(context.Background(), "wp-db-a", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		cl.SetAnnotations(annotations)
		if _, err := o.Dyn.Resource(CNPGClusterGVR).Namespace("acme").Update(context.Background(), cl, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		db, declared := o.Observe(context.Background(), targets("wp"))["acme/wp"].DB, name == "declared"
		if db.PeerRule != declared || (db.Standby != nil) != declared || (asked == 1) != declared || !db.Primary {
			t.Errorf("%s: asked %d, %+v", name, asked, db)
		}
	}
}

// Nothing is asked of a Cluster that is no writer, that names no peer, or
// whose operator names no running primary.
func TestObserve_StandbyOnlyOfAWriterWithAPeer(t *testing.T) {
	never := func(context.Context, string) (io.ReadCloser, error) {
		t.Fatal("no instance may be asked")
		return nil, nil
	}
	o := newObserver() // a follower
	o.Metrics = never
	if got := o.Observe(context.Background(), []Target{{Namespace: "acme", App: "wp", Stateful: true}})["acme/wp"].DB.Standby; got != nil {
		t.Fatalf("a follower: %+v", got)
	}
	for name, edit := range map[string]func(*unstructured.Unstructured){
		"no peer": func(c *unstructured.Unstructured) { unstructured.RemoveNestedField(c.Object, "spec", "replica") },
		"no running primary": func(c *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(c.Object, "wp-db-a-2", "status", "currentPrimary")
		},
	} {
		o := writers("wp")
		o.Metrics = never
		cl, err := o.Dyn.Resource(CNPGClusterGVR).Namespace("acme").Get(context.Background(), "wp-db-a", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		edit(cl)
		if _, err := o.Dyn.Resource(CNPGClusterGVR).Namespace("acme").Update(context.Background(), cl, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		got := o.Observe(context.Background(), targets("wp"))["acme/wp"].DB.Standby
		if name == "no peer" && got != nil || name != "no peer" && (got == nil || got.Streams != transition.Unknown || got.Detail == "") {
			t.Fatalf("%s: %+v", name, got)
		}
	}
}

// Instances that do not answer cost the observation one read timeout, not one
// each: a peer region gives up on a whole answer after 5 s and would take this
// region for lost.
func TestObserve_SilentPrimariesCostOneTimeout(t *testing.T) {
	apps := []string{"one", "two", "three", "four"}
	o := writers(apps...)
	o.Metrics = func(ctx context.Context, _ string) (io.ReadCloser, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	begin := time.Now()
	got := o.Observe(context.Background(), targets(apps...))
	if took := time.Since(begin); took > 2*standbyReadTimeout {
		t.Fatalf("the reads ran one after another: %s", took)
	}
	for k, ms := range got {
		if ms.DB.Standby == nil || ms.DB.Standby.Streams != transition.Unknown {
			t.Fatalf("%s: %+v", k, ms.DB.Standby)
		}
	}
}
