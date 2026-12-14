package suite

import (
	"context"
	"encoding/json"
	"errors"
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

// The access objects of region-a. Counted by hand: two grants are active now
// (g-open and g-open-unsuspended; the others are suspended, expired, not yet
// open, not Active or without a window), one target needs no approval (t-free;
// an absent required is the default true), and three findings carry no
// disposition (one of s-mixed, both of s-open).
func accessObjects(now time.Time) map[string][]any {
	at := func(d time.Duration) string { return now.Add(d).UTC().Format(time.RFC3339) }
	target := func(name string, policy any) any {
		spec := map[string]any{}
		if policy != nil {
			spec["policy"] = policy
		}
		return map[string]any{"metadata": map[string]any{"name": name, "namespace": "acme"}, "spec": spec}
	}
	finding := func(id string, disposed bool) any {
		f := map[string]any{"id": id, "ruleId": "sudo", "severity": "high"}
		if disposed {
			f["disposition"] = map[string]any{"by": "owner@acme", "at": at(-time.Minute), "decision": "dismissed"}
		}
		return f
	}
	session := func(name string, findings ...any) any {
		o := map[string]any{"metadata": map[string]any{"name": name, "namespace": "acme"}}
		if findings != nil {
			o["status"] = map[string]any{"review": map[string]any{"state": "reviewed", "findings": findings}}
		}
		return o
	}
	return map[string][]any{
		"accessgrants.access.openova.io": {
			accessGrant("g-open", "Active", nil, at(-time.Hour), at(time.Hour)),
			accessGrant("g-open-unsuspended", "Active", false, at(-time.Hour), at(time.Hour)),
			accessGrant("g-suspended", "Active", true, at(-time.Hour), at(time.Hour)),
			accessGrant("g-expired", "Active", nil, at(-2*time.Hour), at(-time.Hour)),
			accessGrant("g-later", "Active", nil, at(time.Hour), at(2*time.Hour)),
			accessGrant("g-pending", "Pending", nil, at(-time.Hour), at(time.Hour)),
			accessGrant("g-no-window", "Active", nil, "", ""),
		},
		"accesstargets.access.openova.io": {
			target("t-free", map[string]any{"approval": map[string]any{"required": false}}),
			target("t-approved", map[string]any{"approval": map[string]any{"required": true}}),
			target("t-default", map[string]any{"approval": map[string]any{}}),
			target("t-no-policy", nil),
		},
		"accesssessions.access.openova.io": {
			session("s-mixed", finding("sudo-10", false), finding("sudo-20", true)),
			session("s-open", finding("sudo-30", false), finding("sudo-40", false)),
			session("s-closed", finding("sudo-50", true)),
			session("s-unreviewed"),
		},
	}
}

// accessGrant is an AccessGrant as kubectl reads it.
func accessGrant(name, phase string, suspended any, from, to string) map[string]any {
	spec := map[string]any{"window": map[string]any{"notBefore": from, "notAfter": to}}
	if suspended != nil {
		spec["suspended"] = suspended
	}
	return map[string]any{"metadata": map[string]any{"name": name, "namespace": "acme"}, "spec": spec, "status": map[string]any{"phase": phase}}
}

// accessCountsAPI answers the posture of cluster c1 and route R18 of c2 and
// c1, c2 first with counts no region holds; fault breaks one rule of the check.
type accessCountsAPI struct {
	sync.Mutex
	t        *testing.T
	fault    string
	heldFrom int // fault late: the read of R18 from which the cache holds the second grant
	counts   int // reads of R18
}

func (a *accessCountsAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.Lock()
	defer a.Unlock()
	counted := func(n int) map[string]any { return map[string]any{"state": "counted", "count": n, "reason": ""} }
	switch {
	case strings.HasSuffix(r.URL.Path, "/compliance/posture"):
		cluster := "c1"
		if a.fault == "posture names no cluster" {
			cluster = ""
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"cluster": cluster, "overall": 80, "axes": []any{}})
	case strings.HasSuffix(r.URL.Path, "/compliance/clusters"):
		a.counts++
		if a.fault == "refused" || a.fault == "R18 refused once" && a.counts == 2 { // once: the first read of step 2
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"internal"}`)
			return
		}
		c1 := map[string]any{"grantsActive": counted(2), "targetsNoApproval": counted(1), "findingsUndisposed": counted(3)}
		switch a.fault {
		case "late":
			if a.counts < a.heldFrom {
				c1["grantsActive"] = counted(1)
			}
		case "suspended counted":
			c1["grantsActive"] = counted(3)
		case "default counted":
			c1["targetsNoApproval"] = counted(2)
		case "disposed counted":
			c1["findingsUndisposed"] = counted(5)
		case "not known":
			c1["targetsNoApproval"] = map[string]any{"state": "not-known", "count": nil, "reason": "The cache of this region has not listed: accesstarget"}
		case "not installed":
			c1["grantsActive"] = map[string]any{"state": "not-installed", "count": nil, "reason": "accessgrant is not installed in this region"}
		case "not known with the count": // a number beside a signal not counted is no count
			c1["grantsActive"] = map[string]any{"state": "not-known", "count": 2, "reason": "The cache of this region has not listed: accessgrant"}
		case "no objects":
			c1 = map[string]any{"grantsActive": counted(0), "targetsNoApproval": counted(0), "findingsUndisposed": counted(0)}
		case "no session signal":
			delete(c1, "findingsUndisposed")
		}
		c2 := map[string]any{"grantsActive": counted(9), "targetsNoApproval": counted(9), "findingsUndisposed": counted(9)}
		items := []any{map[string]any{"cluster": "c2", "access": c2}, map[string]any{"cluster": "c1", "access": c1}}
		switch a.fault {
		case "older":
			items = []any{map[string]any{"cluster": "c2"}, map[string]any{"cluster": "c1"}}
		case "no cluster":
			items = items[:1]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "breakGlass": map[string]any{}})
	default:
		a.t.Errorf("the check called %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestAccessCountsCheck(t *testing.T) {
	const grants, targets = "accessgrants.access.openova.io", "accesstargets.access.openova.io"
	const short, long = 50 * time.Millisecond, 2 * time.Second
	for _, tc := range []struct {
		name, fault string
		heldFrom    int           // fault late: the read of R18 from which the counts agree
		wait        time.Duration // the wait of the check on the test clock; its poll is 10 ms
		want        string        // a part of the reason; empty: PASS
		reads       int           // when not 0, the reads of R18, exactly
		minReads    int           // when not 0, the reads of R18 at least
		again       string        // when not empty, a part of a reason step 2 records as read again
	}{
		{name: "counted", wait: 0, reads: 2},
		// The read model holds a grant late: read again until the wait ends.
		{name: "late", fault: "late", heldFrom: 3, wait: long, reads: 3, again: `the signal grantsActive answers counted 1 ""`},
		{name: "late, no wait", fault: "late", heldFrom: 3, wait: 0, reads: 2,
			want: `the signal grantsActive answers counted 1 ""; the ` + grants + " count 2"},
		// Three reads in the wait: a pause longer than the poll field ends the
		// wait of one second after the second.
		{name: "late by three reads", fault: "late", heldFrom: 4, wait: time.Second, reads: 4},
		{name: "R18 refused once", fault: "R18 refused once", wait: long, reads: 3, again: "HTTP 500"},
		{name: "kubectl refused once", fault: "kubectl refused once", wait: long, reads: 3, again: "connection refused"},
		// A kind its Blueprint has not installed yet is read again: one
		// unserved kind does not end the wait.
		{name: "served late", fault: "served late", wait: long, reads: 3, again: "region region-a does not serve " + targets},
		{name: "not served", fault: "not served", wait: short, minReads: 3, want: "region region-a does not serve " + targets},
		// A region that serves the kinds and holds no object ends the wait at once.
		{name: "no objects", fault: "no objects", wait: long, reads: 2,
			want: "nothing was measured: region region-a has no AccessGrant, AccessTarget or AccessSession object"},
		{name: "refused", fault: "refused", wait: short, want: "GET /api/v1/sovereigns/dep/compliance/clusters: HTTP 500"},
		{name: "posture names no cluster", fault: "posture names no cluster", wait: short, want: "the Sovereign posture names no cluster"},
		{name: "older", fault: "older", wait: short, want: "R18 answers no access signal grantsActive for cluster c1"},
		{name: "no session signal", fault: "no session signal", wait: short, want: "R18 answers no access signal findingsUndisposed for cluster c1"},
		{name: "no cluster", fault: "no cluster", wait: short, want: "R18 lists no cluster c1"},
		{name: "suspended counted", fault: "suspended counted", wait: short, want: `the signal grantsActive answers counted 3 ""; the ` + grants + " count 2"},
		{name: "default counted", fault: "default counted", wait: short, want: `the signal targetsNoApproval answers counted 2 ""; the ` + targets + " count 1"},
		{name: "disposed counted", fault: "disposed counted", wait: short, want: `the signal findingsUndisposed answers counted 5 ""; the accesssessions.access.openova.io count 3`},
		{name: "not known", fault: "not known", wait: short, want: `the signal targetsNoApproval answers not-known null "The cache of this region has not listed: accesstarget"`},
		{name: "not installed", fault: "not installed", wait: short, want: `the signal grantsActive answers not-installed null "accessgrant is not installed in this region"; the ` + grants + " count 2"},
		{name: "not known with the count", fault: "not known with the count", wait: short, want: `the signal grantsActive answers not-known 2 "The cache of this region has not listed: accessgrant"; the ` + grants + " count 2"},
		{name: "kubectl refused", fault: "kubectl refused", wait: short, want: "[region-a] the " + grants + ": connection refused"},
		{name: "not JSON", fault: "not JSON", wait: short, want: "[region-a] the " + targets + " are not JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fault := tc.fault
			a := &accessCountsAPI{t: t, fault: fault, heldFrom: tc.heldFrom}
			// The wait runs on a test clock that only its pauses advance: no
			// outcome depends on real time or on how loaded the machine is.
			clock, pauses := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC), 0
			sleep := func(_ context.Context, d time.Duration) error {
				if pauses++; pauses > 1000 {
					return errors.New("the check paused 1000 times: its wait does not end")
				}
				clock = clock.Add(d)
				return nil
			}
			var calls []string
			kubectl := func(region kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
				calls = append(calls, region.ID+": "+strings.Join(args, " "))
				resource := args[1]
				switch {
				case fault == "kubectl refused", fault == "kubectl refused once" && len(calls) == 1:
					return nil, errors.New("connection refused")
				case resource == targets && (fault == "not served" || fault == "served late" && len(calls) <= 2):
					return nil, errors.New(`[region-a] kubectl get ` + targets + ` -A -o json: exit status 1: error: ` + notServed + ` "accesstargets"`)
				case fault == "not JSON" && resource == targets:
					return []byte("error"), nil
				case fault == "no objects":
					return []byte(`{"items":[]}`), nil
				}
				return json.Marshal(map[string]any{"items": accessObjects(clock)[resource]})
			}
			srv := httptest.NewServer(a)
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(accessCountsID, StateExpectedFail)}},
				[]Check{accessCountsCheck{kubectl: kubectl, wait: tc.wait, poll: 10 * time.Millisecond, now: func() time.Time { return clock }, sleep: sleep}}, cc, true)
			res := r.run.Checks[0]
			if (tc.want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, tc.want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, tc.want)
			}
			// The check only reads, and only in the first region, the region the API runs in.
			for _, c := range calls {
				if !strings.HasPrefix(c, "region-a: get access") || !strings.HasSuffix(c, ".access.openova.io -A -o json") {
					t.Errorf("kubectl call %q; want only reads of the access kinds in region-a", c)
				}
			}
			if tc.reads != 0 && a.counts != tc.reads || a.counts < tc.minReads {
				t.Errorf("the check read R18 %d times; want %d (at least %d)", a.counts, tc.reads, tc.minReads)
			}
			if tc.again == "" {
				return
			}
			step := r.run.Steps[len(r.run.Steps)-1]
			again, _ := step.Evidence["readAgain"].([]string)
			if !strings.Contains(strings.Join(again, "\n"), tc.again) || step.Evidence["reads"] != tc.reads-1 {
				t.Errorf("step 2 records reads %v, read again %q; want %d reads and a reason that holds %q", step.Evidence["reads"], again, tc.reads-1, tc.again)
			}
		})
	}
}

// A grant is active from its notBefore and no longer at its notAfter, as route
// R18 counts it.
func TestAccessCountOfTheWindowEdges(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	for name, tc := range map[string]struct {
		from, to string
		want     int
	}{
		"opens now":          {at(0), at(time.Hour), 1},
		"closes now":         {at(-time.Hour), at(0), 0},
		"opens a second on":  {at(time.Second), at(time.Hour), 0},
		"closes a second on": {at(-time.Hour), at(time.Second), 1},
	} {
		if got := accessCountOf("grantsActive", kube.Object(accessGrant(name, "Active", nil, tc.from, tc.to)), now); got != tc.want {
			t.Errorf("%s: a grant from %s to %s counts %d at %s; want %d", name, tc.from, tc.to, got, at(0), tc.want)
		}
	}
}
