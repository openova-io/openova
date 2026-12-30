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

// modeAPI is a Sovereign of two regions, a and b, on which a switch through R7
// reaches each region as the fault says.
type modeAPI struct {
	sync.Mutex
	fault  string
	mode   map[string]string // the engine's mode, by region
	git    string            // the mode the values document requests: the last switch committed
	id     string            // the change id of each region's ConfigMap
	n      int
	frames chan string
}

func (a *modeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/stream") {
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			w.(http.Flusher).Flush()
			select {
			case f := <-a.frames:
				_, _ = fmt.Fprintf(w, "event: change\ndata: %s\n\n", f)
			case <-r.Context().Done():
				return
			}
		}
	}
	a.Lock()
	defer a.Unlock()
	if r.Method == http.MethodPut {
		var b struct{ Mode string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		if a.fault == "refused" {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"bootstrap-window"}`)
			return
		}
		a.n++
		a.id, a.git = fmt.Sprintf("ch%d", a.n), b.Mode
		for _, reg := range []string{"region-a", "region-b"} {
			if reg == "region-a" || a.fault != "b-stays" {
				a.mode[reg] = b.Mode
			}
		}
		if a.fault != "silent" {
			a.frames <- `{"kinds":["policy"]}`
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprintf(w, `{"changeId":%q}`, a.id)
		return
	}
	state, regions := "in-force", []string{"sovereign-x", "dep-region-b"}
	if a.fault == "requested" {
		state = "requested"
	}
	if a.fault == "one-region" {
		regions = regions[:1]
	}
	var rows []map[string]any
	for i, c := range regions {
		rows = append(rows, map[string]any{"region": c, "state": state, "mode": a.mode[[]string{"region-a", "region-b"}[i]]})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"name": "topology-spread", "regions": rows}}})
}

// kubectl answers the engine's policy object and the ConfigMap of a region.
func (a *modeAPI) kubectl(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	a.Lock()
	defer a.Unlock()
	switch args[1] {
	case validatingPolicies:
		actions := `["Audit"]`
		if a.mode[r.ID] == modeEnforce {
			actions = `["Deny"]`
		}
		return []byte(`{"metadata":{"name":"topology-spread"},"spec":{"validationActions":` + actions + `}}`), nil
	case "configmap":
		id, data := a.id, "a"
		if a.fault == "stale-id" && r.ID == "region-b" {
			id = "ch0"
		}
		if a.fault == "data-differs" && r.ID == "region-b" {
			data = "b"
		}
		return []byte(`{"metadata":{"annotations":{"catalyst.openova.io/change-id":"` + id + `"}},"data":{"values.yaml":"` + data + `"}}`), nil
	}
	return nil, nil
}

func TestPolicyModeGitCheck(t *testing.T) {
	for fault, want := range map[string]string{
		"":             "",
		"refused":      "HTTP 409",
		"b-stays":      "the engine of region region-b carries audit",
		"requested":    "R6 shows region sovereign-x requested",
		"one-region":   "R6 lists the regions [sovereign-x] for the run's 2",
		"silent":       "a policy frame arrived: false",
		"stale-id":     `region region-b carries the change id "ch0", want "ch2"`,
		"data-differs": "the data of region region-b differs from region region-a's",
	} {
		t.Run(fault, func(t *testing.T) {
			a := &modeAPI{fault: fault, mode: map[string]string{"region-a": modeAudit, "region-b": modeAudit}, frames: make(chan string, 8)}
			srv := httptest.NewServer(a)
			defer srv.Close()
			c := policyModeGitCheck{kubectl: a.kubectl, wait: 300 * time.Millisecond}
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateExpectedFail)}}, []Check{c}, cc, true)
			if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
			// b-stays, requested, one-region and silent fail the wait after
			// the switch to enforce committed: the check switches it back.
			a.Lock()
			left, n := a.git, a.n
			a.Unlock()
			if left == modeEnforce {
				t.Fatalf("after the check the values document still requests %s (%d switches committed); want it switched back to %s", left, n, modeAudit)
			}
		})
	}
	if c, ok := registry[policyModeGitID].(policyModeGitCheck); !ok || c.kubectl == nil || c.wait != 180*time.Second {
		t.Fatal("the registry must hold CMP-G08 with kube.Region.Run and a wait of 180 seconds")
	}
}
