package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The run of the fakes: E is 12:00, the last whole hour five minutes before now.
var (
	effNow = time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)
	effEnd = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
)

// effObjects are the objects of region c1: the Deployment app/web (one running
// Pod of two days, 100Mi requested, and one that has finished, with no usage),
// the bare Pod app/young-1 (ten hours old), the CronJob app/nightly (a Pod
// of two days with no memory request) and the bare Pod app/quiet-1 (two days
// old, no finding names it: its posture answers 404 and the check skips it) —
// and a Pod owned by a kind the check does not follow.
func effObjects() string {
	old, young := effEnd.Add(-48*time.Hour).Format(time.RFC3339), effEnd.Add(-10*time.Hour).Format(time.RFC3339)
	ref := func(kind, name string) string {
		return fmt.Sprintf(`[{"kind":%q,"name":%q,"controller":true}]`, kind, name)
	}
	obj := func(kind, name, created, owners, phase, request string) string {
		res := `{}`
		if request != "" {
			res = fmt.Sprintf(`{"requests":{"cpu":"10m","memory":%q}}`, request)
		}
		return fmt.Sprintf(`{"kind":%q,"metadata":{"namespace":"app","name":%q,"creationTimestamp":%q,"ownerReferences":%s},"spec":{"containers":[{"name":"c","resources":%s}]},"status":{"phase":%q}}`,
			kind, name, created, owners, res, phase)
	}
	return `{"kind":"List","items":[` + strings.Join([]string{
		obj("Deployment", "web", old, "[]", "", ""),
		obj("ReplicaSet", "web-abc", old, ref("Deployment", "web"), "", ""),
		obj("Pod", "web-abc-1", old, ref("ReplicaSet", "web-abc"), "Running", "100Mi"),
		obj("Pod", "young-1", young, "[]", "Running", "100Mi"),
		obj("Job", "nightly-1", old, ref("CronJob", "nightly"), "", ""),
		obj("Pod", "nightly-1-x", old, ref("Job", "nightly-1"), "Running", ""),
		obj("Pod", "db-1", old, ref("Cluster", "db"), "Running", "100Mi"),
		obj("Pod", "quiet-1", old, "[]", "Running", "100Mi"),
		obj("Pod", "web-abc-0", old, ref("ReplicaSet", "web-abc"), "Succeeded", "100Mi"),
	}, ",") + `]}`
}

// effMimir answers the product's query: web-abc-1 has 300Mi at E-24h, 70Mi at
// E and 50Mi at each hour between (the window of E: floor(100 * 1220 / 2400) =
// 50, where rounding would give 51; the one before: floor(100 * 1250 / 2600) =
// 48), young-1 the last ten hours, nightly-1-x every hour. short: web-abc-1
// has only the last twelve hours, so neither window holds a day of it.
type effMimir struct{ down, short bool }

func (m effMimir) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case m.down:
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "no querier")
		return
	case r.URL.Path != effQueryPath || r.Header.Get("X-Scope-OrgID") != "anonymous" || q.Get("query") != effQuery || q.Get("step") != "3600" ||
		q.Get("start") != fmt.Sprint(effEnd.Add(-24*time.Hour).Unix()) || q.Get("end") != fmt.Sprint(effEnd.Unix()):
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	series := func(pod string, from int, at func(i int) int) map[string]any {
		var values []any
		for i := from; i <= 24; i++ {
			values = append(values, []any{effEnd.Add(time.Duration(i-24) * time.Hour).Unix(), fmt.Sprint(at(i) << 20)})
		}
		return map[string]any{"metric": map[string]string{"namespace": "app", "pod": pod, "container": "c"}, "values": values}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": []any{
		series("web-abc-1", map[bool]int{true: 12}[m.short], func(i int) int { return map[int]int{0: 300, 24: 70}[i] + map[bool]int{true: 50}[i > 0 && i < 24] }),
		series("young-1", 15, func(int) int { return 50 }),
		series("nightly-1-x", 0, func(int) int { return 50 }),
	}}})
}

// effAPI answers the posture routes and the stream; fault breaks one rule.
type effAPI struct {
	sync.Mutex
	fault  string
	read   bool // the window was read: the Sovereign axis has a value
	pushed chan string
}

func effRow(value any, subjects, notMeasured int, reason string) map[string]any {
	return map[string]any{"id": "efficiency", "value": value, "subjects": subjects, "notMeasured": notMeasured, "reason": reason}
}

func (a *effAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/stream") {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": connected\n\n")
		for {
			w.(http.Flusher).Flush()
			select {
			case text := <-a.pushed:
				_, _ = fmt.Fprintf(w, "event: change\ndata: %s\n\n", text)
			case <-r.Context().Done():
				return
			}
		}
	}
	a.Lock()
	defer a.Unlock()
	q, f := r.URL.Query(), a.fault
	axis := effRow(50, 1, 2, "2 workloads are left out: A container has no memory request (1); Memory usage covers fewer than 24 hours (1)")
	var body any
	switch {
	case q.Get("region") != "":
		row := effRow(nil, 0, 3, effNotDelivered)
		switch f {
		case "multi valued":
			row = effRow(50, 1, 2, effNotDelivered)
		case "multi reason":
			row["reason"] = "No metrics store is configured"
		}
		body = map[string]any{"cluster": q.Get("region"), "axes": []any{row}}
	case q.Get("scope") == "workload":
		rows := map[string]map[string]any{
			"c1/app/Deployment/web":  effRow(50, 1, 0, ""),
			"c1/app/Pod/young-1":     effRow(nil, 0, 1, "Memory usage covers 10 of 24 hours"),
			"c1/app/CronJob/nightly": effRow(nil, 0, 1, "A container has no memory request"),
		}
		switch f {
		case "previous window":
			rows["c1/app/Deployment/web"]["value"] = 48
		case "wrong value":
			rows["c1/app/Deployment/web"]["value"] = 49
		case "none valued":
			rows["c1/app/Deployment/web"] = effRow(nil, 0, 1, "Memory usage covers 13 of 24 hours")
		case "no data is zero":
			rows["c1/app/Pod/young-1"] = effRow(0, 1, 0, "")
		case "no request is full":
			rows["c1/app/CronJob/nightly"] = effRow(100, 1, 0, "")
		case "no reason":
			rows["c1/app/Pod/young-1"]["reason"] = ""
		case "several workloads":
			rows["c1/app/Deployment/web"]["subjects"] = 2
		case "with one left out":
			rows["c1/app/Deployment/web"] = effRow(50, 1, 1, "1 workload is left out: A container has no memory request (1)")
		case "workload not read":
			rows["c1/app/Deployment/web"] = effRow(nil, 0, 1, "No running Pod of the workload is in the cluster cache")
		}
		row, ok := rows[q.Get("scopeId")]
		switch {
		case f == "posture refused" && q.Get("scopeId") == "c1/app/Pod/young-1":
			w.WriteHeader(http.StatusForbidden)
			body = map[string]string{"error": "forbidden"}
		case !ok:
			w.WriteHeader(http.StatusNotFound)
			body = map[string]string{"error": "scope-not-found"}
		default:
			body = map[string]any{"cluster": "c1", "axes": []any{row}}
		}
	default:
		regions := []any{map[string]any{"cluster": "c1", "state": "delivered"}}
		if strings.HasPrefix(f, "multi") {
			regions = append(regions, map[string]any{"cluster": "c2", "state": "delivered"})
		}
		switch {
		case f == "no axis":
			axis = map[string]any{"id": "capacity", "value": 80}
		case f == "never read", f == "reading" && !a.read:
			axis = effRow(nil, 0, 3, effReading)
			if f == "reading" {
				a.read = true
				a.pushed <- `{"kinds":["usage"]}`
			}
		case f == "value of none":
			axis = effRow(0, 0, 3, "3 workloads are left out")
		case f == "left out unsaid":
			axis = effRow(50, 1, 2, "")
		}
		body = map[string]any{"cluster": "c1", "axes": []any{axis}, "regions": regions}
	}
	_ = json.NewEncoder(w).Encode(body)
}

func TestEfficiencyCheck(t *testing.T) {
	for fault, want := range map[string]string{
		"":                   "",
		"reading":            "",
		"previous window":    "",
		"multi":              "",
		"never read":         "not within 200ms",
		"no axis":            "the posture has no axis efficiency",
		"value of none":      "the axis efficiency of the Sovereign has value 0, subjects 0",
		"left out unsaid":    `the axis efficiency of the Sovereign has value 50, subjects 1, not measured 2, reason ""`,
		"store down":         "HTTP 503 no querier",
		"wrong value":        "the axis efficiency of c1/app/Deployment/web has value 49, subjects 1, not measured 0, reason \"\"; the recomputation is 50 for the window of E and 48 for the one before",
		"none valued":        "none of the 3 workloads older than a day has a value of the axis efficiency",
		"posture refused":    "young-1: HTTP 403",
		"several workloads":  "the axis efficiency of c1/app/Deployment/web has value 50, subjects 2, not measured 0",
		"with one left out":  "the axis efficiency of c1/app/Deployment/web has value 50, subjects 1, not measured 1",
		"workload not read":  "the axis efficiency of c1/app/Deployment/web has value null, subjects 0, not measured 1, reason \"No running Pod of the workload is in the cluster cache\"; the recomputation is 50 for the window of E and 48 for the one before",
		"no request is full": "the axis efficiency of c1/app/CronJob/nightly has value 100, subjects 1, not measured 0, reason \"\"; the recomputation is not measured",
		"no data is zero":    "the axis efficiency of c1/app/Pod/young-1 has value 0, subjects 1, not measured 0, reason \"\"; the recomputation is not measured",
		"no reason":          "the axis efficiency of c1/app/Pod/young-1 has value null, subjects 0, not measured 1, reason \"\"",
		"multi valued":       "the axis efficiency of region c2 has value 50",
		"multi reason":       `the axis efficiency of region c2 has value null, subjects 0, not measured 3, reason "No metrics store is configured"`,
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &effAPI{fault: fault, pushed: make(chan string, 8)}
			srv := httptest.NewServer(a)
			defer srv.Close()
			store := httptest.NewServer(effMimir{down: fault == "store down", short: fault == "none valued"})
			defer store.Close()
			var calls []string
			check := efficiencyCheck{wait: 200 * time.Millisecond, now: func() time.Time { return effNow },
				kubectl: func(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
					calls = append(calls, r.ID+": "+strings.Join(args, " "))
					return []byte(effObjects()), nil
				},
				forward: func(_ context.Context, r kube.Region, ns, svc string, port int) (string, func(), error) {
					calls = append(calls, fmt.Sprintf("%s: forward %s/%s:%d", r.ID, ns, svc, port))
					return strings.TrimPrefix(store.URL, "http://"), func() {}, nil
				}}
			regions := []kube.Region{{ID: "region-a"}}
			if strings.HasPrefix(fault, "multi") {
				regions = append(regions, kube.Region{ID: "c2"})
			}
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: regions}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(effID, StateExpectedFail)}}, []Check{check}, cc, true)
			res := r.run.Checks[0]
			if (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
			if want == "" && strings.Join(calls, "; ") != "region-a: get "+effKinds+" --all-namespaces -o json; region-a: forward mimir/mimir-query-frontend:8080" {
				t.Fatalf("calls %v: the check reads the objects and the store of the first region only", calls)
			}
		})
	}
}

// TestEffBytes reads the memory quantities the API reads, rounded up.
func TestEffBytes(t *testing.T) {
	for q, want := range map[string]float64{"100Mi": 100 << 20, "1.5Gi": 1.5 * (1 << 30), "500M": 5e8, "1e3": 1000, "128974848": 128974848, "100m": 1, "1E": 1e18} {
		if got, ok := effBytes(q); !ok || got != want {
			t.Errorf("effBytes(%q) = %v, %t; want %v", q, got, ok, want)
		}
	}
	for _, q := range []string{"", "Mi", "ten"} {
		if _, ok := effBytes(q); ok {
			t.Errorf("effBytes(%q) reads a quantity", q)
		}
	}
}
