package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The wiring of the measure memory-efficiency (CMP-170) in the aggregator: on
// a Sovereign whose cache holds the cluster acme, the store is the one
// ComplianceConfig.UsageURL names (none when it is empty), it is read only
// once the cache has listed the Pods and their owners, the requests are
// those of the Pods of acme in the cache and each Pod counts for its top
// owner, and a read that landed sends a change frame of kind usage that
// names the workloads of acme.
func TestComplianceUsageWiring(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "t99.omani.works")
	obj := func(apiVersion, kind, name, ownerKind, owner string) runtime.Object {
		md := map[string]any{"namespace": "ns1", "name": name, "uid": name}
		if owner != "" {
			md["ownerReferences"] = []any{map[string]any{"apiVersion": "apps/v1", "kind": ownerKind, "name": owner, "uid": owner, "controller": true}}
		}
		o := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": md}
		if kind == "Pod" {
			o["spec"] = map[string]any{"containers": []any{map[string]any{"name": "app", "image": "x", "resources": map[string]any{"requests": map[string]any{"memory": "100Mi"}}}}}
			o["status"] = map[string]any{"phase": "Running"}
		}
		return &unstructured.Unstructured{Object: o}
	}
	var reads atomic.Int32
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		end, values := r.URL.Query().Get("end"), []any{}
		var e int64
		_, _ = fmt.Sscan(end, &e)
		for i := int64(23); i >= 0; i-- {
			values = append(values, []any{e - i*3600, fmt.Sprint(25 << 20)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": []any{
			map[string]any{"metric": map[string]string{"namespace": "ns1", "pod": "x-r-1", "container": "app"}, "values": values}}}})
	}))
	defer store.Close()

	model := testComplianceModel(kyverno("p"), 1)
	spec := model.Object["spec"].(map[string]any)
	spec["axes"] = append(spec["axes"].([]any), map[string]any{"id": "efficiency", "title": "Efficiency", "group": "all", "type": "measure",
		"measure": compliance.MeasureMemoryEfficiency, "naText": "No workload in view."})
	report := mkPolicyReport("ns1", "x", []map[string]any{{"policy": "p", "rule": "p", "result": "fail",
		"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "x"}}}})
	report.SetAPIVersion("wgpolicyk8s.io/v1alpha2")
	for _, c := range []struct {
		name    string
		url     string
		without string // a kind the cache does not list
		axis    usageAxis
		reads   int32
	}{
		{name: "no store configured", url: "", axis: usageAxis{NotMeasured: 1, Reason: compliance.ReasonUsageNoStore}},
		{name: "the cache has not listed the Pods", url: store.URL, without: "pod", axis: usageAxis{NotMeasured: 1, Reason: compliance.ReasonUsageNotListed}},
		{name: "the cache has not listed the owners", url: store.URL, without: "replicaset", axis: usageAxis{NotMeasured: 1, Reason: compliance.ReasonUsageNotListed}},
		{name: "the store of UsageURL is read", url: store.URL, axis: usageAxis{Value: intPtr(25), Subjects: 1}, reads: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			reads.Store(0)
			f := usageFactory(t, c.without, model.DeepCopy(), report.DeepCopy(),
				obj("apps/v1", "Deployment", "x", "", ""), obj("apps/v1", "ReplicaSet", "x-r", "Deployment", "x"), obj("v1", "Pod", "x-r-1", "ReplicaSet", "x-r"))
			ch := NewComplianceHandler(ComplianceConfig{UsageURL: c.url, SSEHeartbeatInterval: time.Second, SSEEventBuffer: 64}, quietComplianceLogger(), f, nil)
			frames, unsub := ch.stream.Subscribe("acme")
			defer unsub()
			ch.Start(context.Background())
			t.Cleanup(ch.Stop)
			wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := ch.WaitReady(wctx); err != nil { // the watch has subscribed: it receives the events of the first list
				t.Fatal(err)
			}
			if err := f.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			kinds := append([]string{k8scache.KindComplianceModel, "policyreport", "clusterpolicyreport"}, slices.DeleteFunc(slices.Clone(runtimeSyncKinds), func(k string) bool { return k == c.without })...)
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				s := f.Synced()["acme"]
				if len(ch.model.Current("acme")) == 1 && !slices.ContainsFunc(kinds, func(k string) bool { return !s[k] }) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("within 5s: subjects %v, kinds listed %v", ch.model.Current("acme"), s)
				}
			}
			if synced := ch.runtime.Synced(); synced != (c.without == "") {
				t.Fatalf("the cache has synced every kind rule R and the usage wait for: %t", synced)
			}
			h := NewWithPDM(quietComplianceLogger(), &fakePDM{})
			h.SetK8sCache(f, k8scache.NewSARCache(), "X-Forwarded-User")
			h.SetComplianceHandler(ch)
			r := chi.NewRouter()
			compliance.Register(r, h.CompliancePosture())
			axis := func() usageAxis {
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/posture?scope=workload&scopeId=acme/ns1/Deployment/x", nil))
				var p struct {
					Axes []struct {
						ID string `json:"id"`
						usageAxis
					} `json:"axes"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || rec.Code != http.StatusOK {
					t.Fatalf("GET posture: HTTP %d %s", rec.Code, rec.Body.String())
				}
				for _, a := range p.Axes {
					if a.ID == "efficiency" {
						return a.usageAxis
					}
				}
				t.Fatalf("GET posture: no axis efficiency in %s", rec.Body.String())
				return usageAxis{}
			}
			// The posture asks for the axis, as the scores of a report do: a read
			// starts unless one already has, and a change frame of kind usage names
			// the workloads of acme once it lands.
			if first, reading := axis(), (usageAxis{NotMeasured: 1, Reason: compliance.ReasonUsageReading}); c.reads > 0 && !reflect.DeepEqual(first, reading) && !reflect.DeepEqual(first, c.axis) {
				t.Fatalf("axis %s, want %s or %s", first, reading, c.axis)
			}
			usage := ""
			for deadline := time.After(map[bool]time.Duration{true: 5 * time.Second, false: 3 * compliance.ChangeWindow}[c.reads > 0]); usage == ""; {
				select {
				case fr := <-frames:
					var d struct{ Kinds []string }
					if fr.Event == compliance.EventChange && json.Unmarshal(fr.Data, &d) == nil && slices.Contains(d.Kinds, compliance.KindUsage) {
						usage = string(fr.Data)
					}
				case <-deadline:
					usage = "none"
				}
			}
			if c.reads == 0 && usage != "none" {
				t.Fatalf("a change frame of kind usage %s, with no read", usage)
			}
			if c.reads > 0 && (!strings.Contains(usage, `{"scope":"workload","id":"acme/ns1/Deployment/x"}`) || !strings.Contains(usage, `{"scope":"sovereign","id":""}`)) {
				t.Fatalf("change frame of kind usage %s, want one that names the workload acme/ns1/Deployment/x and the Sovereign", usage)
			}
			if got := axis(); !reflect.DeepEqual(got, c.axis) {
				t.Errorf("axis %s, want %s", got, c.axis)
			}
			if n := reads.Load(); n != c.reads {
				t.Errorf("the store was read %d times, want %d", n, c.reads)
			}
		})
	}
}

// usageAxis is what the posture says of the axis efficiency.
type usageAxis struct {
	Value       *int   `json:"value"`
	Subjects    int    `json:"subjects"`
	NotMeasured int    `json:"notMeasured"`
	Reason      string `json:"reason"`
}

func (a usageAxis) String() string {
	v := "null"
	if a.Value != nil {
		v = fmt.Sprint(*a.Value)
	}
	return fmt.Sprintf("value %s, subjects %d, not measured %d, reason %q", v, a.Subjects, a.NotMeasured, a.Reason)
}

// usageFactory is a cache of the cluster acme that lists objs and holds every
// kind rule R and the measure memory-efficiency wait for but without, and the
// kinds of the model and the reports.
func usageFactory(t *testing.T, without string, objs ...runtime.Object) *k8scache.Factory {
	t.Helper()
	reg, lists := k8scache.NewRegistry(), map[schema.GroupVersionResource]string{}
	add := func(name, group, version, kind string, namespaced bool) {
		gvr := schema.GroupVersionResource{Group: group, Version: version, Resource: name + "s"}
		if err := reg.Add(k8scache.Kind{Name: name, GVR: gvr, Namespaced: namespaced}); err != nil {
			t.Fatal(err)
		}
		lists[gvr] = kind + "List"
	}
	for _, k := range runtimeSyncKinds {
		if k == without {
			continue
		}
		group, kind := "apps", map[string]string{"replicaset": "ReplicaSet", "deployment": "Deployment", "statefulset": "StatefulSet", "daemonset": "DaemonSet"}[k]
		switch k {
		case "job", "cronjob":
			group, kind = "batch", map[string]string{"job": "Job", "cronjob": "CronJob"}[k]
		case "pod", "namespace":
			group, kind = "", map[string]string{"pod": "Pod", "namespace": "Namespace"}[k]
		}
		add(k, group, "v1", kind, k != "namespace")
	}
	add("policyreport", "wgpolicyk8s.io", "v1alpha2", "PolicyReport", true)
	add("clusterpolicyreport", "wgpolicyk8s.io", "v1alpha2", "ClusterPolicyReport", false)
	add(k8scache.KindComplianceModel, "compliance.openova.io", "v1alpha1", "ComplianceModel", false)
	f, err := k8scache.NewFactory(k8scache.Config{Logger: quietComplianceLogger(), Registry: reg,
		Clusters: []k8scache.ClusterRef{{ID: "acme", DynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists, objs...)}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	return f
}
