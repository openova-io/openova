package observe

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
)

// metrics is one answer of a CNPG instance's metrics endpoint.
func metrics(inRecovery, count string, rows ...string) string {
	head := "# TYPE cnpg_pg_replication_in_recovery gauge\n" +
		"cnpg_pg_replication_in_recovery " + inRecovery + "\n" +
		"# TYPE cnpg_pg_replication_streaming_replicas gauge\n" +
		"cnpg_pg_replication_streaming_replicas " + count + "\n" +
		"# TYPE cnpg_pg_stat_replication_flush_diff_bytes gauge\n"
	return head + strings.Join(rows, "")
}

func row(app, diff string) string {
	return `cnpg_pg_stat_replication_flush_diff_bytes{application_name="` + app + `",client_addr="",client_port="1"} ` + diff + "\n"
}

func TestReadStream(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		want transition.Tri
		lag  int64
	}{
		"streams":                         {metrics("0", "1", row("db-b", "4096")), transition.True, 4096},
		"streams beside a local standby":  {metrics("0", "2", row("db-a-2", "0"), row("db-b", "7")), transition.True, 7},
		"ahead of the sampled position":   {metrics("0", "1", row("db-b", "-24")), transition.True, 0},
		"no connection at all":            {metrics("0", "0"), transition.False, 0},
		"only another standby":            {metrics("0", "1", row("db-a-2", "0")), transition.False, 0},
		"connected, nothing flushed yet":  {metrics("0", "1", row("db-b", "NaN")), transition.False, 0},
		"counts more than it lists":       {metrics("0", "1"), transition.Unknown, 0},
		"no count":                        {"cnpg_pg_replication_in_recovery 0\n", transition.Unknown, 0},
		"the instance is not a primary":   {metrics("1", "0"), transition.Unknown, 0},
		"the instance does not say which": {row("db-b", "0"), transition.Unknown, 0},
		"not a metrics answer":            {"<html>", transition.Unknown, 0},
		"empty":                           {"", transition.Unknown, 0},
	} {
		s := transition.StandbyStream{Peer: "db-b"}
		readStream(strings.NewReader(c.body), &s)
		if s.Streams != c.want || s.LagBytes != c.lag || (c.want == transition.Unknown) != (s.Detail != "") {
			t.Errorf("%s: %+v", name, s)
		}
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
			"metadata": map[string]interface{}{"name": app + "-db-a", "namespace": "acme", "labels": map[string]interface{}{"app.kubernetes.io/instance": app}},
			"spec":     map[string]interface{}{"replica": map[string]interface{}{"self": app + "-db-a", "primary": app + "-db-a", "source": app + "-db-b"}},
			"status": map[string]interface{}{"currentPrimary": app + "-db-a-1", "instancesReportedState": map[string]interface{}{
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
	if got == nil || got.Peer != "wp-db-b" || !got.CaughtUp() || len(asked) != 1 || asked[0] != "192.0.2.10" {
		t.Fatalf("asked %v, got %+v", asked, got)
	}
	// The reading reaches the other region whole.
	raw, err := json.Marshal(transition.DBStatus{Standby: got})
	if err != nil {
		t.Fatal(err)
	}
	var back transition.DBStatus
	if err := json.Unmarshal(raw, &back); err != nil || back.Standby == nil || *back.Standby != *got {
		t.Fatalf("%s -> %+v %v", raw, back.Standby, err)
	}

	// A failed read is no reading; it never says "no connection".
	o.Metrics = func(context.Context, string) (io.ReadCloser, error) { return nil, errors.New("refused") }
	if got := o.Observe(context.Background(), targets("wp"))["acme/wp"].DB.Standby; got == nil || got.Streams != transition.Unknown || !strings.Contains(got.Detail, "refused") {
		t.Fatalf("failed read: %+v", got)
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
