package compliance_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/adapters"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The measure memory-efficiency (CMP-170) through the real routes, the real
// read of the usage, the real store adapter and the real cache resolver. Its
// inputs, in every row:
//
//   - the series: compliance.UsageQuery, asked by adapters.Mimir.Range
//     (adapters/usage.go, GET <store>/prometheus/api/v1/query_range, tenant
//     anonymous) of the store of the API's own region, c1 (CATALYST_MIMIR_URL,
//     cmd/api/main.go); here a test server, which answers 400 to any other
//     query, window or step.
//   - the window: the 24 hourly points from E-23h to E, E the last whole hour
//     at least five minutes before now (UsageWindowEnd): now is 12:30, E 12:00.
//   - the requests: the memory request of each container of the running Pods
//     of c1 in the cluster cache at the read. A read stands until the window
//     turns (an hour), a failed one a minute (TestAReadStandsUntilTheWindowTurns).
//
// The workloads of c1: acme/web (a Deployment, its ReplicaSet and one Pod with
// the container app), whose request and series each row sets (and whose Pod a
// row of a workload scaled to zero takes away), and acme/db (a
// StatefulSet, one running Pod, 100Mi requested and used every hour, and one
// Pending Pod without a request, which is not read), measured 100 whenever the
// store answers. c2, in the rows of two regions, has shop/cart.

var effNow = time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)

// effQuery is the one query the store answers: the mean of each hour of the
// working set of each container.
const effQuery = `max by (namespace, pod, container) (avg_over_time(container_memory_working_set_bytes{container!="",container!="POD"}[1h]))`

const mi = 1 << 20

// effStore is the metrics store: the series of web's container app (hours
// points of mi Mi, the newest), of db's container db and of a Pod the cache
// does not hold. down answers 503. It counts the reads.
type effStore struct {
	mu      sync.Mutex
	down    bool
	hours   int
	mi      int
	reads   int
	windows []time.Time
}

func (s *effStore) set(down bool, hours, mi int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down, s.hours, s.mi = down, hours, mi
}

func (s *effStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func (s *effStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	q := r.URL.Query()
	var end int64
	_, _ = fmt.Sscan(q.Get("end"), &end)
	switch {
	case s.down:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	case r.URL.Path != "/prometheus/api/v1/query_range" || r.Header.Get("X-Scope-OrgID") != "anonymous" || q.Get("query") != effQuery ||
		q.Get("step") != "3600" || end%3600 != 0 || q.Get("start") != fmt.Sprint(end-23*3600):
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.windows = append(s.windows, time.Unix(end, 0).UTC())
	series := func(pod, container string, n, mib int) map[string]any {
		values := []any{}
		for i := n - 1; i >= 0; i-- {
			values = append(values, []any{end - int64(i)*3600, fmt.Sprint(mib * mi)})
		}
		return map[string]any{"metric": map[string]string{"namespace": "acme", "pod": pod, "container": container}, "values": values}
	}
	result := []any{series("db-0", "db", 24, 100), series("gone-1", "app", 24, 1)}
	if s.hours > 0 {
		result = append(result, series("web-r-1", "app", s.hours, s.mi))
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": result}})
}

// owned is an object of the cache with its controller owner ("" none).
func owned(apiVersion, kind, ns, name, ownerKind, owner string) map[string]any {
	md := map[string]any{"namespace": ns, "name": name, "uid": name}
	if owner != "" {
		md["ownerReferences"] = []any{map[string]any{"apiVersion": "apps/v1", "kind": ownerKind, "name": owner, "uid": owner, "controller": true}}
	}
	return map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": md}
}

// runningPod is a running Pod of one container with a memory request ("" none).
func runningPod(ns, name, ownerKind, owner, container, request string) map[string]any {
	p := owned("v1", "Pod", ns, name, ownerKind, owner)
	res := map[string]any{"requests": map[string]any{"cpu": "10m"}}
	if request != "" {
		res["requests"].(map[string]any)["memory"] = request
	}
	p["spec"] = map[string]any{"containers": []any{map[string]any{"name": container, "image": "x", "resources": res}}}
	p["status"] = map[string]any{"phase": "Running"}
	return p
}

// findingOn is a report of the engine with one failed result on the workload.
func findingOn(kind, ns, name string) map[string]any {
	return map[string]any{"apiVersion": "wgpolicyk8s.io/v1alpha2", "kind": "PolicyReport",
		"metadata": map[string]any{"namespace": ns, "name": "kyverno-" + name, "labels": map[string]any{"app.kubernetes.io/managed-by": "kyverno"}},
		"results": []any{map[string]any{"policy": "probes-present", "rule": "probes-present", "result": "fail", "source": "KyvernoValidatingPolicy",
			"resources": []any{map[string]any{"kind": kind, "namespace": ns, "name": name}}, "timestamp": map[string]any{"seconds": effNow.Unix(), "nanos": int64(0)}}}}
}

// effModel is the sample model, with the axis efficiency when holds; without
// it, it is a model written before this change.
func effModel(t *testing.T, holds bool) map[string]any {
	o := sampleModel(t)
	if holds {
		spec := o["spec"].(map[string]any)
		spec["axes"] = append(spec["axes"].([]any), map[string]any{"id": "efficiency", "title": "Efficiency", "group": "run", "type": "measure",
			"measure": compliance.MeasureMemoryEfficiency, "naText": "No workload in view has a memory request and a day of memory usage to compare."})
	}
	return o
}

// effRig is the read model and the routes of c1 and, when c2 is "holds" or
// "lacks", of c2 with that model.
type effRig struct {
	router http.Handler
	landed chan string
	usage  *compliance.Usage
}

func newEffRig(t *testing.T, store string, listed bool, model, request, c2 string, stopped bool) effRig {
	t.Helper()
	s := &regionStore{objs: map[string]map[string][]*unstructured.Unstructured{}, listed: map[string]map[string]bool{}}
	clusters := []string{"c1"}
	kinds := []string{"compliancemodel", "policyreport", "clusterpolicyreport", "pod", "replicaset", "deployment", "statefulset", "daemonset", "job", "cronjob"}
	for _, c := range []string{"c1", c2} {
		if c == "" {
			continue
		}
		cl := map[bool]string{true: "c2", false: "c1"}[c != "c1"]
		s.listed[cl] = map[string]bool{}
		for _, k := range kinds {
			s.listed[cl][k] = true
		}
	}
	s.add("c1", "compliancemodel", effModel(t, model == "holds"))
	s.add("c1", "deployment", owned("apps/v1", "Deployment", "acme", "web", "", ""))
	s.add("c1", "replicaset", owned("apps/v1", "ReplicaSet", "acme", "web-r", "Deployment", "web"))
	if !stopped {
		s.add("c1", "pod", runningPod("acme", "web-r-1", "ReplicaSet", "web-r", "app", request))
	}
	s.add("c1", "statefulset", owned("apps/v1", "StatefulSet", "acme", "db", "", ""))
	s.add("c1", "pod", runningPod("acme", "db-0", "StatefulSet", "db", "db", "100Mi"))
	pending := runningPod("acme", "db-1", "StatefulSet", "db", "db", "") // not running: its container without a request is not read
	pending["status"] = map[string]any{"phase": "Pending"}
	s.add("c1", "pod", pending)
	if c2 != "" {
		clusters = append(clusters, "c2")
		s.add("c2", "compliancemodel", effModel(t, c2 == "holds"))
		s.add("c2", "deployment", owned("apps/v1", "Deployment", "shop", "cart", "", ""))
		s.add("c2", "pod", runningPod("shop", "cart-1", "Deployment", "cart", "app", "100Mi"))
	}
	resolver := compliance.NewCacheResolver(s)
	landed := make(chan string, 8)
	u := compliance.NewUsage(adapters.MimirAt(store), s, resolver, func() string { return "c1" }, func() bool { return listed }, func(cl string) { landed <- cl })
	u.Now = func() time.Time { return effNow }
	rm := compliance.NewReadModel(nil, resolver, adapters.PolicyReport{}).ReadModelsFrom(s).UsageFrom(u)
	apply := func(cluster, kind, ns, name string) {
		rm.Apply(k8scache.Event{Cluster: cluster, Kind: "policyreport", Type: k8scache.EventAdded, Object: &unstructured.Unstructured{Object: findingOn(kind, ns, name)}, At: effNow})
	}
	apply("c1", "Deployment", "acme", "web")
	apply("c1", "StatefulSet", "acme", "db")
	if c2 != "" {
		apply("c2", "Deployment", "shop", "cart")
	}
	r := chi.NewRouter()
	compliance.Register(r, compliance.Deps{Target: func(*http.Request) (compliance.Target, bool) {
		return compliance.Target{Cluster: "c1", Model: rm, Stream: compliance.NewStream(8), Clusters: func() []string { return clusters },
			Modes: func() map[string]string { return map[string]string{} }}, true
	}})
	return effRig{router: r, landed: landed, usage: u}
}

// effAxis is the axis efficiency of a posture; nil when the posture has none.
type effAxis struct {
	Value       *int   `json:"value"`
	Subjects    int    `json:"subjects"`
	NotMeasured int    `json:"notMeasured"`
	Reason      string `json:"reason"`
	SpeaksFor   *struct {
		Regions, Of int
		NotHeld     []struct{ Cluster, State string }
	} `json:"speaksFor"`
}

func (a *effAxis) String() string {
	if a == nil {
		return "no axis efficiency"
	}
	v := "null"
	if a.Value != nil {
		v = fmt.Sprint(*a.Value)
	}
	s := fmt.Sprintf("value %s, subjects %d, not measured %d, reason %q", v, a.Subjects, a.NotMeasured, a.Reason)
	if a.SpeaksFor != nil {
		s += fmt.Sprintf(", speaks for %d of %d, not held %v", a.SpeaksFor.Regions, a.SpeaksFor.Of, a.SpeaksFor.NotHeld)
	}
	return s
}

func (g effRig) axis(t *testing.T, query string) *effAxis {
	t.Helper()
	rec := httptest.NewRecorder()
	g.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/s1/compliance/posture"+query, nil))
	var p struct {
		Axes []struct {
			ID string `json:"id"`
			effAxis
		} `json:"axes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("GET posture%s: HTTP %d %s", query, rec.Code, rec.Body.String())
	}
	for _, a := range p.Axes {
		if a.ID == "efficiency" {
			return &a.effAxis
		}
	}
	return nil
}

// want is an axis: a value ("null" for none) and its counts and reason; "" no axis.
func want(value string, subjects, notMeasured int, reason string) string {
	return fmt.Sprintf("value %s, subjects %d, not measured %d, reason %q", value, subjects, notMeasured, reason)
}

const (
	webID    = "?scope=workload&scopeId=c1/acme/Deployment/web"
	noAxis   = "no axis efficiency"
	notHeldR = ", speaks for 1 of 2, not held [{c2 not-known}]"
)

// TestEfficiencyOfEveryInput is the table of the measure: a row per state of
// its inputs, the axis of web, of the Sovereign and of each region filter.
func TestEfficiencyOfEveryInput(t *testing.T) {
	refused := httptest.NewServer(http.NotFoundHandler())
	refusedURL := refused.URL
	refused.Close()
	full := want("75", 2, 0, "") // web 50 % and db 100 % pooled: (24*50 + 24*100) / (24*100 + 24*100)
	for _, c := range []struct {
		name string
		// the inputs
		store   string // "answers", "503" (the store answers an error), "refused" (nothing listens), "none" (no store configured)
		listed  bool   // the cache of c1 has listed the Pods and their owners
		model   string // the model of c1: "holds" the axis, "lacks" it (an object written before this change)
		c2      string // "": one region; else the model of c2, "holds" or "lacks"
		request string // the memory request of web's container
		stopped bool   // web has no running Pod (scaled to zero, as a CronJob between runs); its series stays in the store
		hours   int    // the points of web's series in the window; 0: no series
		mib     int    // web's usage at each point
		// the answers
		first        string // web's axis before the read landed
		web, sov     string // web's axis and the Sovereign's after it
		regionC1     string // ?region=c1, with c2 only
		regionC2     string // ?region=c2, with c2 only
		reads        int    // the reads of the store
		readsOnFirst bool   // a read lands after the first answer
	}{
		{name: "full window, usage below the request", store: "answers", listed: true, model: "holds", request: "100Mi", hours: 24, mib: 50,
			first: want("null", 0, 1, compliance.ReasonUsageReading), web: want("50", 1, 0, ""), sov: full, reads: 1, readsOnFirst: true},
		{name: "full window, usage above the request", store: "answers", listed: true, model: "holds", request: "100Mi", hours: 24, mib: 150,
			first: want("null", 0, 1, compliance.ReasonUsageReading), web: want("66", 1, 0, ""), sov: want("80", 2, 0, ""), reads: 1, readsOnFirst: true},
		{name: "full window, usage equals the request", store: "answers", listed: true, model: "holds", request: "100Mi", hours: 24, mib: 100,
			first: want("null", 0, 1, compliance.ReasonUsageReading), web: want("100", 1, 0, ""), sov: want("100", 2, 0, ""), reads: 1, readsOnFirst: true},
		{name: "partial window", store: "answers", listed: true, model: "holds", request: "100Mi", hours: 10, mib: 50,
			first: want("null", 0, 1, compliance.ReasonUsageReading), web: want("null", 0, 1, "Memory usage covers 10 of 24 hours"),
			sov: want("100", 1, 1, "1 workload is left out: Memory usage covers fewer than 24 hours (1)"), reads: 1, readsOnFirst: true},
		{name: "no data", store: "answers", listed: true, model: "holds", request: "100Mi", hours: 0,
			first: want("null", 0, 1, compliance.ReasonUsageReading), web: want("null", 0, 1, compliance.ReasonUsageNoSeries),
			sov: want("100", 1, 1, "1 workload is left out: No memory usage in the last 24 hours (1)"), reads: 1, readsOnFirst: true},
		{name: "requests absent", store: "answers", listed: true, model: "holds", request: "", hours: 24, mib: 50,
			first: want("null", 0, 1, compliance.ReasonUsageReading), web: want("null", 0, 1, compliance.ReasonUsageNoRequest),
			sov: want("100", 1, 1, "1 workload is left out: A container has no memory request (1)"), reads: 1, readsOnFirst: true},
		{name: "no running Pod", store: "answers", listed: true, model: "holds", request: "100Mi", stopped: true, hours: 24, mib: 50,
			first: want("null", 0, 1, compliance.ReasonUsageReading), web: want("null", 0, 1, compliance.ReasonUsageNoPod),
			sov: want("100", 1, 1, "1 workload is left out: "+compliance.ReasonUsageNoPod+" (1)"), reads: 1, readsOnFirst: true},
		{name: "store answers an error", store: "503", listed: true, model: "holds", request: "100Mi", hours: 24, mib: 50,
			first: want("null", 0, 1, compliance.ReasonUsageReading), web: want("null", 0, 1, "The metrics store did not answer: HTTP 503"),
			sov: want("null", 0, 2, "The metrics store did not answer: HTTP 503"), reads: 1, readsOnFirst: true},
		{name: "store unreachable", store: "refused", listed: true, model: "holds", request: "100Mi", hours: 24, mib: 50,
			first: want("null", 0, 1, compliance.ReasonUsageReading),
			web:   want("null", 0, 1, "The metrics store did not answer: dial tcp "+strings.TrimPrefix(refusedURL, "http://")+": connect: connection refused"),
			sov:   want("null", 0, 2, "The metrics store did not answer: dial tcp "+strings.TrimPrefix(refusedURL, "http://")+": connect: connection refused"), readsOnFirst: true},
		{name: "no store configured", store: "none", listed: true, model: "holds", request: "100Mi", hours: 24, mib: 50,
			first: want("null", 0, 1, compliance.ReasonUsageNoStore), web: want("null", 0, 1, compliance.ReasonUsageNoStore), sov: want("null", 0, 2, compliance.ReasonUsageNoStore)},
		{name: "the cache has not listed the Pods", store: "answers", listed: false, model: "holds", request: "100Mi", hours: 24, mib: 50,
			first: want("null", 0, 1, compliance.ReasonUsageNotListed), web: want("null", 0, 1, compliance.ReasonUsageNotListed), sov: want("null", 0, 2, compliance.ReasonUsageNotListed)},
		{name: "the model does not hold the axis", store: "answers", listed: true, model: "lacks", request: "100Mi", hours: 24, mib: 50,
			first: noAxis, web: noAxis, sov: noAxis},
		{name: "another region holds the axis", store: "answers", listed: true, model: "holds", c2: "holds", request: "100Mi", hours: 24, mib: 50,
			first: want("null", 0, 1, compliance.ReasonUsageReading), web: want("50", 1, 0, ""),
			sov:      want("75", 2, 1, "1 workload is left out: "+compliance.ReasonUsageNotDelivered+" (1)"),
			regionC1: full, regionC2: want("null", 0, 1, compliance.ReasonUsageNotDelivered), reads: 1, readsOnFirst: true},
		{name: "another region's model does not hold the axis", store: "answers", listed: true, model: "holds", c2: "lacks", request: "100Mi", hours: 24, mib: 50,
			first: want("null", 0, 1, compliance.ReasonUsageReading) + notHeldR, web: want("50", 1, 0, "") + notHeldR, sov: full + notHeldR,
			regionC1: full, regionC2: noAxis, reads: 1, readsOnFirst: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := &effStore{}
			st.set(c.store == "503", c.hours, c.mib)
			srv := httptest.NewServer(st)
			defer srv.Close()
			storeURL := map[string]string{"answers": srv.URL, "503": srv.URL, "refused": refusedURL, "none": ""}[c.store]
			g := newEffRig(t, storeURL, c.listed, c.model, c.request, c.c2, c.stopped)
			if got := g.axis(t, webID).String(); got != c.first {
				t.Fatalf("web's axis before the read landed: %s\nwant %s", got, c.first)
			}
			if c.readsOnFirst {
				select {
				case cl := <-g.landed:
					if cl != "c1" {
						t.Fatalf("the read landed for %q, want c1", cl)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the read did not land within 10s")
				}
			}
			checks := [][2]string{{webID, c.web}, {"", c.sov}}
			if c.c2 != "" {
				checks = append(checks, [2]string{"?region=c1", c.regionC1}, [2]string{"?region=c2", c.regionC2})
			}
			for _, q := range checks {
				if got := g.axis(t, q[0]).String(); got != q[1] {
					t.Errorf("GET posture%s: axis efficiency %s\nwant %s", q[0], got, q[1])
				}
			}
			noLanding(t, g, "after the reads of the row")
			if got := st.count(); got != c.reads {
				t.Errorf("the store was read %d times, want %d", got, c.reads)
			}
			if c.store == "answers" && c.reads > 0 && !reflect.DeepEqual(st.windows, []time.Time{effNow.Add(-30 * time.Minute)}) {
				t.Errorf("the windows read end at %v, want 12:00", st.windows)
			}
		})
	}
}

// noLanding fails the test when a read lands within 300ms: where no read may
// start, none lands, so the wait cannot flake; a read wrongly started does
// land within it (the store is a local test server).
func noLanding(t *testing.T, g effRig, step string) {
	t.Helper()
	select {
	case cl := <-g.landed:
		t.Fatalf("%s: a read landed (%s); the read of a window stands, a model without the axis reads nothing", step, cl)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestAReadStandsUntilTheWindowTurns: the table of a window stands for the
// whole hour; when the window turns the table of the hour before stands while
// the new one is read; a failed read stands a minute, then is tried again.
func TestAReadStandsUntilTheWindowTurns(t *testing.T) {
	st := &effStore{}
	st.set(false, 24, 50)
	srv := httptest.NewServer(st)
	defer srv.Close()
	g := newEffRig(t, srv.URL, true, "holds", "100Mi", "", false)
	var mu sync.Mutex
	now := effNow
	g.usage.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	at := func(d time.Duration) { mu.Lock(); now = effNow.Add(d); mu.Unlock() }
	land := func(step string) {
		t.Helper()
		select {
		case <-g.landed:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the read did not land within 10s", step)
		}
	}
	for _, s := range []struct {
		step  string
		at    time.Duration // after 12:30
		store [3]int        // down (1), hours, Mi, set before the answer
		web   string
		lands bool // a read starts at this answer and lands
		reads int  // the reads of the store after it
	}{
		{"12:30, nothing read yet", 0, [3]int{0, 24, 50}, want("null", 0, 1, compliance.ReasonUsageReading), true, 1},
		{"12:30, the window of 12:00 is read", 0, [3]int{0, 24, 50}, want("50", 1, 0, ""), false, 1},
		{"13:04, the same window: no read", 34 * time.Minute, [3]int{0, 24, 100}, want("50", 1, 0, ""), false, 1},
		{"13:05, the window of 13:00: the one of 12:00 stands while it is read", 35 * time.Minute, [3]int{0, 24, 100}, want("50", 1, 0, ""), true, 2},
		{"13:05, the window of 13:00 is read", 35 * time.Minute, [3]int{0, 24, 100}, want("100", 1, 0, ""), false, 2},
		{"14:05, the window of 14:00: the one of 13:00 stands while it is read", 95 * time.Minute, [3]int{1, 24, 50}, want("100", 1, 0, ""), true, 3},
		{"14:05, the read failed and stands", 95 * time.Minute, [3]int{0, 24, 50}, want("null", 0, 1, "The metrics store did not answer: HTTP 503"), false, 3},
		{"14:05:59, within a minute: no read", 95*time.Minute + 59*time.Second, [3]int{0, 24, 50}, want("null", 0, 1, "The metrics store did not answer: HTTP 503"), false, 3},
		{"14:06, a minute after: the failed read stands while it is read again", 96 * time.Minute, [3]int{0, 24, 50}, want("null", 0, 1, "The metrics store did not answer: HTTP 503"), true, 4},
		{"14:06, the window of 14:00 is read", 96 * time.Minute, [3]int{0, 24, 50}, want("50", 1, 0, ""), false, 4},
	} {
		at(s.at)
		st.set(s.store[0] == 1, s.store[1], s.store[2])
		if got := g.axis(t, webID).String(); got != s.web {
			t.Fatalf("%s: web's axis %s\nwant %s", s.step, got, s.web)
		}
		if s.lands {
			land(s.step)
		} else {
			noLanding(t, g, s.step)
		}
		if got := st.count(); got != s.reads {
			t.Fatalf("%s: the store was read %d times, want %d", s.step, got, s.reads)
		}
	}
	wantWindows := []time.Time{effNow.Add(-30 * time.Minute), effNow.Add(30 * time.Minute), effNow.Add(90 * time.Minute)}
	if !reflect.DeepEqual(st.windows, wantWindows) {
		t.Errorf("the windows read end at %v, want %v", st.windows, wantWindows)
	}
}

// TestAModelOfBeforeTheAxisStillLoads: the model the policy chart rendered
// before this change (no axis efficiency) loads as it did, without the axis;
// the row "the model does not hold the axis" of TestEfficiencyOfEveryInput
// holds that its posture names no axis efficiency and starts no read.
func TestAModelOfBeforeTheAxisStillLoads(t *testing.T) {
	for _, holds := range []bool{false, true} {
		m, err := compliance.LoadModel(&unstructured.Unstructured{Object: effModel(t, holds)})
		if err != nil {
			t.Fatalf("holds %t: %v", holds, err)
		}
		has := false
		for _, a := range m.Axes {
			has = has || a.ID == "efficiency" && a.Type == compliance.AxisTypeMeasure && a.Measure == compliance.MeasureMemoryEfficiency
		}
		if has != holds {
			t.Errorf("holds %t: the loaded model has the axis efficiency: %t", holds, has)
		}
	}
	// The model the policy chart renders (templates/compliance-model.yaml):
	// model/model.yaml verbatim with the checks of model/checks.yaml; the
	// exemptions the render builds are left empty, the loader needs the list.
	spec := map[string]any{}
	for _, f := range []string{"model.yaml", "checks.yaml"} {
		b, err := os.ReadFile(filepath.Clean(filepath.Join("../../../../../../platform/kyverno-policies/chart/model", f)))
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(b, &spec); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	spec["exemptions"] = []any{}
	m, err := compliance.LoadModel(&unstructured.Unstructured{Object: map[string]any{"apiVersion": "compliance.openova.io/v1alpha1", "kind": "ComplianceModel",
		"metadata": map[string]any{"name": "default"}, "spec": spec}})
	if err != nil {
		t.Fatalf("the policy chart's model: %v", err)
	}
	var got []string
	for _, a := range m.Axes {
		if a.Type == compliance.AxisTypeMeasure && a.Measure == compliance.MeasureMemoryEfficiency {
			got = append(got, a.ID+"/"+a.Group)
		}
	}
	if m.Version != "1.3.0" || !reflect.DeepEqual(got, []string{"efficiency/run"}) {
		t.Errorf("the policy chart's model %s has the measure memory-efficiency on %v, want version 1.3.0 and [efficiency/run]", m.Version, got)
	}
}
