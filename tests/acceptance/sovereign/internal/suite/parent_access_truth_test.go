package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The world of the truth check of part one: two regions before the parent
// release, the API in the first one alone as the kit installs it, and the installation's report about them. The pull Secrets come from
// the fake kubectl (region a: none of the origin; region b: one of it).
const (
	truthOut = "parent-access-truth"
	truthIn  = "parent-access-truth-login"
)

func init() {
	local, origin := independencePullSecret("harbor.t99.example.test"), independencePullSecret(independenceVars()["ORIGIN_REGISTRY_HOST"].(string))
	independenceScenario(truthOut, independenceStatusData(), independenceVars(), local, local)
	independenceScenario(truthIn, independenceStatusData(), independenceVars(), local, origin)
}

type truthWorld struct {
	now      time.Time
	started  time.Time
	accounts map[string]string
	peer     string // the name of the hand-over account's first login, as kubectl gives it
	inputs   string
	apis     map[string]bool   // the regions with a Deployment of catalyst-api
	status   map[string]string // more of the cutover's record
	logs     map[string]string
	report   map[string]any
	sleeps   int
	heal     func(*truthWorld) // what the first sleep changes
}

func newTruthWorld() *truthWorld {
	now := time.Now().UTC().Truncate(time.Second)
	w := &truthWorld{now: now, started: now.Add(-time.Hour), inputs: unitInputs(`{"provisioner_cidrs":["198.51.100.7/32"]}`)}
	line := func(ago time.Duration, path, status string) string {
		return now.Add(-ago).Format(time.RFC3339Nano) + " x INFO http method=GET path=" + path + " proto=HTTP/1.1 status=" + status + " bytes=2\n"
	}
	signed := func(ago time.Duration, status int, outcome string) string {
		return now.Add(-ago).Format(time.RFC3339Nano) + " " + signedLine(parentRoute, status, outcome) + "\n"
	}
	// Of the parent are the two signed calls; the 405, the 201 and the 503 in the
	// access lines are anybody's.
	log := line(50*time.Minute, "/healthz", "200") + line(45*time.Minute, parentRoute, "405") + line(44*time.Minute, parentRoute, "201") + line(43*time.Minute, parentRoute, "503") +
		signed(40*time.Minute, 200, "let-in") + signed(30*time.Minute, 503, "not-served") + line(time.Minute, "/healthz", "200")
	w.logs, w.apis = map[string]string{}, map[string]bool{"region-a": true}
	w.accounts = map[string]string{}
	w.peer = "secret/handover-peer-token\n"
	regions := []any{}
	for _, r := range fakeRegionIDs() {
		w.accounts[r], w.logs[r] = "serviceaccount/parent-bootstrap\n", log
		e := map[string]any{"region": r, "account": map[string]any{"state": "in", "readAt": at(now)},
			"pullSecrets": map[string]any{"state": "out", "readAt": at(now), "count": 0, "names": []string{}},
			"requests": map[string]any{"state": "in", "readAt": at(now), "since": at(w.started), "released": false,
				"coveredFrom": at(now.Add(-50 * time.Minute)), "coveredTo": at(now), "count": 2, "accepted": 1}}
		regions = append(regions, e)
	}
	regions[1].(map[string]any)["requests"] = truthNoAPI(w)
	regions[1].(map[string]any)["handoverAccount"] = map[string]any{"state": "in", "readAt": at(now)}
	regions[0].(map[string]any)["addresses"] = map[string]any{"state": "in", "readAt": at(now), "units": map[string]int{"provisioner-access": 1}}
	w.report = map[string]any{"state": "in", "readAt": at(now), "ageSeconds": 5, "notRead": []string{}, "regions": regions,
		"egressHold": map[string]any{"seconds": 900, "readAt": at(now)}}
	return w
}

// truthNoAPI is what the report says of the requests in a region without an API.
func truthNoAPI(w *truthWorld) map[string]any {
	return map[string]any{"state": "no-api", "why": "it runs no API of its own", "readAt": at(w.now), "since": at(w.started), "released": false, "count": 0, "accepted": 0}
}

func fakeRegionIDs() []string { return []string{"region-a", "region-b"} }

func (w *truthWorld) fact(i int, name string) map[string]any {
	return w.report["regions"].([]any)[i].(map[string]any)[name].(map[string]any)
}

func (w *truthWorld) kubectl(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	switch {
	case strings.Contains(line, "provisioner-access-inputs"):
		return []byte(w.inputs), nil
	case strings.Contains(line, "configmap"):
		data := map[string]string{"cutoverStartedAt": at(w.started), bootstrapUnitsKey: `["provisioner-access"]`}
		maps.Copy(data, w.status)
		return json.Marshal(map[string]any{"items": []any{map[string]any{"data": data}}})
	case strings.Contains(line, "get deployment catalyst-api"):
		if w.apis[r.ID] {
			return []byte("deployment.apps/catalyst-api\n"), nil
		}
		return nil, nil
	case strings.Contains(line, "serviceaccount"):
		return []byte(w.accounts[r.ID]), nil
	case strings.Contains(line, "secret"):
		if r.ID != "region-b" || line != "-n kube-system get secret handover-peer-token --ignore-not-found -o name" {
			return nil, errors.New("another read of a Secret: " + line)
		}
		return []byte(w.peer), nil
	}
	return []byte(w.logs[r.ID]), nil
}

func (w *truthWorld) run(t *testing.T, id, scenario string, console bool) *runner {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != cutoverStatusAPI {
			t.Errorf("unexpected call of %s", r.URL.Path)
		}
		worldAnswer(rw, http.StatusOK, map[string]any{"state": "tethered", "parentAccess": w.report})
	}))
	defer srv.Close()
	cc := &CheckContext{}
	if console {
		cc.API = api.New(srv.URL, "session")
	}
	return runCheck(t, scenario, accessTruthCheck{id: id, holds: parentHoldsNothingCheck{kubectl: w.kubectl},
		proof:  independenceProofCheck{vars: bornLocalVariables},
		silent: parentSilentCheck{kubectl: w.kubectl, now: func() time.Time { return w.now }},
		sleep: func(ctx context.Context, _ time.Duration) error {
			w.sleeps++
			if w.heal != nil {
				w.heal(w)
				w.heal = nil
			}
			return ctx.Err()
		}}, cc)
}

// A report that says what the clusters say passes, before the release and with
// the login of the origin registry still there.
func TestAccessTruthPassesATrueReport(t *testing.T) {
	for id, steps := range map[string]int{parentHoldsNothingID: 4, independenceProofID: 3, parentSilentID: 2} {
		w := newTruthWorld()
		r := w.run(t, id, truthOut, true)
		if got := failedSteps(r); len(got) > 0 || len(r.run.Steps) != steps || r.run.Checks[0].Status != Pass || w.sleeps > 0 {
			t.Errorf("%s: failed %q, %d steps, %s, %d waits; want %d steps passed at once", id, got, len(r.run.Steps), r.run.Checks[0].Status, w.sleeps, steps)
		}
	}
	w := newTruthWorld()
	p := w.fact(1, "pullSecrets")
	p["state"], p["count"], p["names"] = "in", 1, []string{"ghcr-pull"}
	if got := failedSteps(w.run(t, independenceProofID, truthIn, true)); len(got) > 0 {
		t.Errorf("a login that is told of fails: %q", got)
	}
}

// Each fact told wrong, not told or told long ago fails its own step.
func TestAccessTruthFindsEachDifference(t *testing.T) {
	set := func(i int, name string, kv ...any) func(*truthWorld) {
		return func(w *truthWorld) {
			for n := 0; n+1 < len(kv); n += 2 {
				w.fact(i, name)[kv[n].(string)] = kv[n+1]
			}
		}
	}
	cases := map[string]struct {
		id, scenario, why string
		change            func(*truthWorld)
	}{
		"says out, the account is there":         {parentHoldsNothingID, truthOut, `the report says "out"`, set(1, "account", "state", "out")},
		"says in, the account is gone":           {parentHoldsNothingID, truthOut, `the cluster says "out"`, func(w *truthWorld) { w.accounts["region-b"] = "" }},
		"says out, the hand-over login is there": {parentHoldsNothingID, truthOut, `the report says "out"`, set(1, "handoverAccount", "state", "out")},
		"says in, the hand-over login is gone":   {parentHoldsNothingID, truthOut, `the cluster says "out"`, func(w *truthWorld) { w.peer = "" }},
		"nothing on the hand-over account": {parentHoldsNothingID, truthOut, "says nothing about the hand-over account", func(w *truthWorld) {
			delete(w.report["regions"].([]any)[1].(map[string]any), "handoverAccount")
		}},
		"a call on record too early":        {parentSilentID, truthOut, "before the parent was released", set(0, "requests", "called", map[string]any{"since": "x", "last": "x", "count": 1, "accepted": 0})},
		"a proof before the release":        {parentSilentID, truthOut, "before the parent was released", set(0, "requests", "proof", map[string]any{"since": "x", "until": "x", "count": 0})},
		"says out, the address is there":    {parentHoldsNothingID, truthOut, `the report says "out"`, set(0, "addresses", "state", "out")},
		"counts other addresses":            {parentHoldsNothingID, truthOut, "counts the addresses", set(0, "addresses", "units", map[string]int{"provisioner-access": 2})},
		"a region not read":                 {parentHoldsNothingID, truthOut, `the report says "not-read"`, set(1, "account", "state", "not-read")},
		"an old fact":                       {parentHoldsNothingID, truthOut, "longer than", set(1, "account", "readAt", "2026-01-01T00:00:00Z")},
		"a region left out":                 {parentHoldsNothingID, truthOut, "does not speak of region region-b", func(w *truthWorld) { w.report["regions"] = w.report["regions"].([]any)[:1] }},
		"no report":                         {parentSilentID, truthOut, "gives no report", func(w *truthWorld) { w.report = nil }},
		"says out, the login is there":      {independenceProofID, truthIn, `the report says "out"`, func(*truthWorld) {}},
		"names another Secret":              {independenceProofID, truthIn, "the cluster holds [ghcr-pull]", set(1, "pullSecrets", "state", "in", "count", 1, "names", []string{"other"})},
		"another length of the hold":        {independenceProofID, truthOut, `the report says 600 seconds`, func(w *truthWorld) { w.report["egressHold"].(map[string]any)["seconds"] = 600 }},
		"the length not read":               {independenceProofID, truthOut, "did not read the length", func(w *truthWorld) { w.report["egressHold"].(map[string]any)["notRead"] = "x" }},
		"says out before the release":       {parentSilentID, truthOut, `the report says "out"`, set(0, "requests", "state", "out")},
		"says released before the release":  {parentSilentID, truthOut, "with the parent released: true", set(0, "requests", "released", true)},
		"hides a request that was taken":    {parentSilentID, truthOut, "the log holds 2, 1 taken", set(0, "requests", "count", 1, "accepted", 0)},
		"makes up a request":                {parentSilentID, truthOut, "counts 3 request(s)", set(0, "requests", "count", 3)},
		"does not say what the log covered": {parentSilentID, truthOut, "what the log held", set(0, "requests", "coveredTo", "")},
		"the log is gone":                   {parentSilentID, truthOut, "no longer holds", func(w *truthWorld) { w.logs["region-a"] = "" }},
		"says no API, the cluster has one":  {parentSilentID, truthOut, `the report says "no-api" (it runs no API of its own); the cluster has a Deployment of the API: true`, func(w *truthWorld) { w.apis["region-b"] = true }},
		"says in where no API is":           {parentSilentID, truthOut, "the cluster has a Deployment of the API: false", set(1, "requests", "state", "in")},
		"counts requests where no API is":   {parentSilentID, truthOut, "1 request(s) at an API that is not there", set(1, "requests", "count", 1)},
		"an old word on no API":             {parentSilentID, truthOut, "longer than", set(1, "requests", "readAt", "2026-01-01T00:00:00Z")},
		"names no region with an API": {parentSilentID, truthOut, "names no region that runs an API", func(w *truthWorld) {
			w.apis = nil
			w.report["regions"].([]any)[0].(map[string]any)["requests"] = truthNoAPI(w)
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newTruthWorld()
			c.change(w)
			r := w.run(t, c.id, c.scenario, true)
			got := failedSteps(r)
			if len(got) == 0 || !strings.Contains(got[len(got)-1], c.why) || r.run.Checks[0].Status == Pass {
				t.Errorf("failed steps %q, check %s; want one with %q", got, r.run.Checks[0].Status, c.why)
			}
			if w.sleeps < accessTruthTries-1 {
				t.Errorf("failed after %d waits", w.sleeps)
			}
		})
	}
}

// After a release, a call that came while the parent's key could not be read is
// neither silence nor a call: only "not-read" is the truth about it.
func TestAccessTruthOfACallNobodyCanTell(t *testing.T) {
	for state, passes := range map[string]bool{"not-read": true, "out": false, "in": false} {
		w := newTruthWorld()
		released := w.now.Add(-20 * time.Minute)
		w.status = map[string]string{parentReleaseStep + "result": "success", parentReleaseStep + "finishedAt": at(released)}
		w.logs["region-a"] += w.now.Add(-10*time.Minute).Format(time.RFC3339Nano) + " " + keyNotReadLine + "\n"
		for i := range fakeRegionIDs() {
			q := w.fact(i, "requests")
			q["since"], q["released"] = at(released), true
		}
		q := w.fact(0, "requests")
		q["state"], q["count"], q["accepted"] = state, 0, 0
		got := failedSteps(w.run(t, parentSilentID, truthOut, true))
		if (len(got) == 0) != passes || !passes && !strings.Contains(got[0], "while the parent's key could not be read") {
			t.Errorf("the report says %q: failed %q", state, got)
		}
	}
}

// A difference between two reads that the next report ends is no difference.
func TestAccessTruthReadsTheNextReport(t *testing.T) {
	w := newTruthWorld()
	w.accounts["region-b"] = ""
	w.heal = func(w *truthWorld) { w.fact(1, "account")["state"] = "out" }
	if got := failedSteps(w.run(t, parentHoldsNothingID, truthOut, true)); len(got) > 0 || w.sleeps != 1 {
		t.Errorf("failed %q after %d waits", got, w.sleeps)
	}
}

func TestAccessTruthNeedsASession(t *testing.T) {
	w := newTruthWorld()
	if r := w.run(t, parentSilentID, truthOut, false); r.run.Checks[0].Status == Pass {
		t.Error("passes without a session at the console")
	}
}

// Part one judges exactly the three checks this way.
func TestAccessTruthReplacesThreeChecks(t *testing.T) {
	in := []Check{parentHoldsNothingCheck{}, independenceProofCheck{}, parentSilentCheck{}, bornLocalCheck{}}
	for _, part := range []string{"", "one", "two"} {
		for i, c := range accessTruth(part, in) {
			_, truth := c.(accessTruthCheck)
			if c.ID() != in[i].ID() || truth != (part == "one" && i < 3) {
				t.Errorf("part %q, check %s: truth check %t", part, c.ID(), truth)
			}
		}
	}
}
