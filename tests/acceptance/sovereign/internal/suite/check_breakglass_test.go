package suite

import (
	"context"
	"encoding/json"
	"errors"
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

// breakGlassAPI answers route R18 of two regions c1 and c2, the compliance
// stream and the break-glass write POST .../k8s/apply. c1 has 3 uses before
// the write; fault breaks one rule of the check.
type breakGlassAPI struct {
	sync.Mutex
	t        *testing.T
	fault    string
	frames   chan string
	written  bool
	after    int // reads of R18 after the write
	waiting  bool
	early    int // requests made while the check waits for its change frame
	applied  []string
	notKnown string
}

func (a *breakGlassAPI) uses(n int) map[string]any { return map[string]any{"uses": n, "reason": ""} }

func (a *breakGlassAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/compliance/stream") {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": connected\n\n")
		for {
			w.(http.Flusher).Flush()
			select {
			case text := <-a.frames:
				_, _ = fmt.Fprintf(w, "event: change\ndata: %s\n\n", text)
			case <-r.Context().Done():
				return
			}
		}
	}
	a.Lock()
	defer a.Unlock()
	if a.waiting {
		a.early++
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/k8s/apply"):
		var body struct{ YAML, Reason string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.applied = append(a.applied, r.Method+" "+r.URL.Path+" "+body.Reason+"\n"+body.YAML)
		if a.fault == "write refused" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"break-glass-owner-only"}`)
			return
		}
		a.written, a.waiting = true, true
		frame := func(cluster, kind string) string {
			return fmt.Sprintf(`{"seq":7,"cluster":%q,"scopes":[{"scope":"sovereign","id":""}],"kinds":[%q]}`, cluster, kind)
		}
		go func() { // the frames come a moment after the write: a request before them is one made while waiting
			time.Sleep(50 * time.Millisecond)
			a.Lock()
			defer a.Unlock()
			switch a.fault {
			case "silent":
				return
			case "another cluster":
				a.frames <- frame("c2", "break-glass")
				a.frames <- frame("c1", "producer")
			default:
				a.frames <- frame("c1", "producer")
				a.frames <- frame("c1", "break-glass")
				a.frames <- frame("c1", "runtime")
			}
			a.waiting = false
		}()
		_, _ = io.WriteString(w, `{"created":1,"updated":0,"items":[{"kind":"ConfigMap","created":true}]}`)
	case strings.HasSuffix(r.URL.Path, "/compliance/clusters"):
		c1 := 3
		if a.written {
			a.after++
			switch a.fault {
			case "twice":
				c1 += 2
			case "uncounted":
			case "late": // counted from the second read after the write
				c1 += min(a.after-1, 1)
			default:
				c1++
			}
		}
		one, two := a.uses(c1), a.uses(0)
		total := map[string]any{"since": "2026-11-22T09:00:00Z", "regionNotKnown": a.uses(1)}
		switch a.fault {
		case "not known":
			one = map[string]any{"uses": nil, "reason": a.notKnown}
		case "a number with a reason":
			two["reason"] = "why"
		case "region not known not known":
			total["regionNotKnown"] = map[string]any{"uses": nil, "reason": a.notKnown}
		case "no since":
			total["since"] = nil
		}
		body := map[string]any{"items": []any{map[string]any{"cluster": "c1", "breakGlass": one}, map[string]any{"cluster": "c2", "breakGlass": two}}, "breakGlass": total}
		switch a.fault {
		case "older":
			body = map[string]any{"items": []any{map[string]any{"cluster": "c1"}}}
		case "no region":
			body["items"] = []any{}
		case "refused":
			w.WriteHeader(http.StatusInternalServerError)
			body = map[string]any{"error": "internal"}
		}
		_ = json.NewEncoder(w).Encode(body)
	default:
		a.t.Errorf("the check called %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestBreakGlassCheck(t *testing.T) {
	const down = "The stream of the audit events is not connected since 2026-12-06T10:00:00Z"
	for fault, want := range map[string]string{
		"":                           "",
		"late":                       "", // the count rises at the second frame: read again on each frame
		"refused":                    "GET /api/v1/sovereigns/dep/compliance/clusters: HTTP 500",
		"older":                      "R18 answers no break-glass uses",
		"no region":                  "R18 lists no region",
		"not known":                  "the break-glass uses of region c1 are not known: " + down,
		"a number with a reason":     `the break-glass uses of region c2 are 0 with the reason "why"`,
		"region not known not known": "the break-glass uses of no known region are not known: " + down,
		"no since":                   "R18 counts the break-glass uses from a time it does not name",
		"namespace refused":          "admission webhook denied the request",
		"write refused":              "POST /api/v1/sovereigns/dep/k8s/apply: HTTP 403",
		"silent":                     "not within 300ms (0 frames read): no frame arrived",
		"another cluster":            "not within 300ms (2 frames read): no frame of kind break-glass named the cluster c1",
		"uncounted":                  "the uses of c1 are 3, 3 before the write",
		"twice":                      "one break-glass write raised the uses of c1 from 3 to 5: a write is one use",
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &breakGlassAPI{t: t, fault: fault, frames: make(chan string, 8), notKnown: down}
			calls := []string{}
			kubectl := func(region kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
				calls = append(calls, region.ID+": "+strings.Join(args, " "))
				if fault == "namespace refused" && args[0] == "create" {
					return nil, errors.New("admission webhook denied the request")
				}
				return nil, nil
			}
			srv := httptest.NewServer(a)
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}, {ID: "c2"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(breakGlassID, StateExpectedFail)}},
				[]Check{breakGlassCheck{kubectl: kubectl, wait: 300 * time.Millisecond}}, cc, true)
			res := r.run.Checks[0]
			if (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
			a.Lock()
			defer a.Unlock()
			if a.early != 0 {
				t.Errorf("the check made %d requests while it waited for its change frame", a.early)
			}
			// The namespace the check creates in the first region is the one it
			// applies to and the one it deletes, whatever the outcome.
			var ns string
			if len(calls) > 0 {
				ns = strings.TrimPrefix(calls[0], "region-a: create namespace ")
			}
			wantCalls := []string{"region-a: create namespace " + ns, "region-a: delete namespace " + ns + " --wait=false --ignore-not-found"}
			switch {
			case map[string]bool{"refused": true, "older": true, "no region": true, "not known": true, "a number with a reason": true, "region not known not known": true, "no since": true}[fault]:
				wantCalls = []string{}
			case fault == "namespace refused":
				wantCalls = wantCalls[:1]
			}
			if !strings.HasPrefix(ns, "cmp-g30-") && len(wantCalls) > 0 || strings.Join(calls, "|") != strings.Join(wantCalls, "|") {
				t.Errorf("kubectl calls %q; want %q", calls, wantCalls)
			}
			if len(wantCalls) == 2 {
				doc := fmt.Sprintf("POST /api/v1/sovereigns/dep/k8s/apply %s\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cmp-g30\n  namespace: %s\ndata:\n  check: CMP-G30\n", breakGlassReason, ns)
				if len(a.applied) != 1 || a.applied[0] != doc {
					t.Errorf("the writes %q; want one: %q", a.applied, doc)
				}
			}
		})
	}
}
