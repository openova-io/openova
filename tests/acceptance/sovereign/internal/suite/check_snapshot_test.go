package suite

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// snapshotAPI answers routes R20 and R16 of one day as the API does: R20
// commits the day's file once and answers 409 exists after; R16 names the
// last commit of the file. fault makes it answer otherwise.
type snapshotAPI struct {
	sync.Mutex
	fault  string
	file   string // the last commit of the day's file; "" none
	posts  int
	asked  []string
	commit int
}

func (a *snapshotAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.Lock()
	defer a.Unlock()
	a.asked = append(a.asked, r.Method+" "+r.URL.RequestURI())
	day := "2026-12-07"
	write := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/compliance/snapshot"):
		a.posts++
		switch {
		case a.fault == "unavailable":
			write(http.StatusServiceUnavailable, map[string]string{"error": "git-unavailable", "detail": "the commit library is not configured"})
		case a.file != "" && a.fault != "twice":
			write(http.StatusConflict, map[string]string{"error": "exists", "detail": "The posture snapshot of " + day + " is committed; a snapshot is never rewritten."})
		default:
			a.commit++
			a.file = "c" + string(rune('0'+a.commit))
			if a.fault == "midnight" {
				day = "2026-12-06"
			}
			write(http.StatusAccepted, map[string]any{"changeId": "x", "commit": a.file, "noop": false, "state": "committed", "date": day})
		}
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compliance/history"):
		commit := &a.file
		switch {
		case a.fault == "nocommit":
			commit = nil
		case a.fault == "rewritten" || (a.fault == "moved" && a.posts > 1):
			c := a.file + "-again"
			commit = &c
		}
		points := []map[string]any{}
		if a.file != "" && a.fault != "nofile" {
			points = append(points, map[string]any{"date": day, "held": a.fault != "notheld", "overall": 71, "value": nil, "axes": map[string]int{}, "commit": commit})
		}
		write(http.StatusOK, map[string]any{"window": map[string]string{"from": day, "to": day}, "first": "2026-11-01", "points": points, "gaps": []string{}, "compare": nil})
	default:
		write(http.StatusNotFound, map[string]string{"error": "not-found"})
	}
}

// The check passes on the API's rules, whether the run takes the day's
// snapshot or the timer took it, and fails, naming why, on each way a
// snapshot is not one commit, is not read back or is written twice.
func TestSnapshotCheck(t *testing.T) {
	for fault, want := range map[string]string{
		"":            "",
		"held":        "",
		"twice":       "R20 committed the snapshot of the day a second time, as c2",
		"rewritten":   "R16 names the commit c1-again for the snapshot of 2026-12-07, R20 committed it as c1: the file was written again",
		"moved":       "R16 names the commit c1-again for the snapshot of 2026-12-07 after the second R20, c1 before it",
		"nocommit":    "R16 names no commit of the snapshot of 2026-12-07",
		"notheld":     "the snapshot of 2026-12-07 holds no posture of the Sovereign",
		"nofile":      "R16 holds no snapshot of 2026-12-07",
		"unavailable": "HTTP 503",
		"midnight":    "the run crossed midnight UTC",
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &snapshotAPI{fault: fault}
			if fault == "held" {
				a.file = "t1"
			}
			srv := httptest.NewServer(a)
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(snapshotID, StateExpectedFail)}}, []Check{snapshotCheck{}}, cc, true)
			if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
			if fault == "" {
				const base = "/api/v1/sovereigns/dep/compliance"
				wantAsked := []string{"POST " + base + "/snapshot", "GET " + base + "/history?days=1", "POST " + base + "/snapshot", "GET " + base + "/history?days=1"}
				if strings.Join(a.asked, "\n") != strings.Join(wantAsked, "\n") {
					t.Errorf("asked %q, want %q", a.asked, wantAsked)
				}
			}
		})
	}
}
