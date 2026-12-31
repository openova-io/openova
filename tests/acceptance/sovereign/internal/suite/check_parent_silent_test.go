package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The world of check SOV-G08: the hand-over at 12:00, the custody report the
// parent gave, and the access log of catalyst-api. As the kit installs two
// regions, the second one runs no API of its own.
var parentSilentHandover = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

type parentSilentWorld struct {
	custody *ParentCustody
	now     time.Time
	apis    map[string]bool   // region id -> it has a Deployment of catalyst-api
	logs    map[string]string // region id -> output of kubectl logs
	fail    map[string]error  // region id -> error of kubectl logs
	failGet error             // of the read of a Deployment that is not in apis
	asked   []string          // the kubectl calls, one line each
}

func parentSilentCustodyOf(id string, loops *int) *ParentCustody {
	c := &ParentCustody{DeploymentID: id, HandoverCompletedAt: parentSilentHandover.Format(time.RFC3339),
		GeneratedAt: parentSilentHandover.Add(time.Hour).Format(time.RFC3339)}
	c.Holds.StandingLoops = loops
	return c
}

func parentSilentInt(n int) *int { return &n }

// parentSilentLog writes the access log of a catalyst-api: a probe every
// minute from minute `from` to minute `to` after the hand-over, and the
// extra lines at their minute.
func parentSilentLog(from, to int, extra map[int]string) string {
	var b strings.Builder
	for m := from; m <= to; m++ {
		at := parentSilentHandover.Add(time.Duration(m) * time.Minute)
		fmt.Fprintf(&b, "%s %s INFO http method=GET path=/healthz proto=HTTP/1.1 status=200 bytes=2 elapsedMs=0 remote=10.42.0.1:5000\n",
			at.Format(time.RFC3339Nano), at.Format("2006/01/02 15:04:05"))
		if line, ok := extra[m]; ok {
			fmt.Fprintf(&b, "%s %s\n", at.Add(time.Second).Format(time.RFC3339Nano), line)
		}
	}
	return b.String()
}

func parentSilentDefault() *parentSilentWorld {
	quiet := parentSilentLog(30, 45, map[int]string{33: "2026/12/06 12:33:01 INFO informer synced kind=Application"})
	return &parentSilentWorld{
		custody: parentSilentCustodyOf("dep-1", parentSilentInt(0)),
		now:     parentSilentHandover.Add(46 * time.Minute),
		apis:    map[string]bool{"region-a": true},
		logs:    map[string]string{"region-a": quiet},
	}
}

func (w *parentSilentWorld) kubectl(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	w.asked = append(w.asked, r.ID+" "+strings.Join(args, " "))
	if strings.Contains(strings.Join(args, " "), "get deployment catalyst-api") {
		if w.apis[r.ID] {
			return []byte("deployment.apps/catalyst-api\n"), nil
		}
		return nil, w.failGet
	}
	if err := w.fail[r.ID]; err != nil {
		return nil, err
	}
	return []byte(w.logs[r.ID]), nil
}

func (w *parentSilentWorld) run(t *testing.T) *runner {
	t.Helper()
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}},
		Deploy: &DeploymentInfo{ID: "dep-1", ParentCustody: w.custody}}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(parentSilentID, StateExpectedFail)}},
		[]Check{parentSilentCheck{kubectl: w.kubectl, now: func() time.Time { return w.now }}}, cc, true)
	return r
}

const parentRoute = "/api/v1/sovereign/secondary-kubeconfig"

// signedLine is what catalyst-api writes for a signed call of the parent.
func signedLine(route string, status int, outcome string) string {
	return fmt.Sprintf(`{"time":"2026-12-06T12:40:01Z","level":"INFO","msg":"signed call of the parent","caller":"parent","route":%q,"status":%d,"outcome":%q}`, route, status, outcome)
}

// keyNotReadLine is what catalyst-api writes for a call that came while the
// parent's key could not be read.
const keyNotReadLine = `{"time":"2026-12-06T12:40:01Z","level":"WARN","msg":"hand-over call refused","purpose":"handover-jobs-import","path":"/api/v1/internal/jobs/import","status":503,"error":"parent-key-unavailable","reason":"no file"}`

// TestSignedParentCallReadsTheLinesOfTheAPI: this module cannot import the
// API's reader, so both are held to one file of lines, and the API's writer too.
func TestSignedParentCallReadsTheLinesOfTheAPI(t *testing.T) {
	raw, err := os.ReadFile("../../../../../products/catalyst/bootstrap/api/internal/parentcall/testdata/signed-call-lines.json")
	if err != nil {
		t.Fatal(err)
	}
	var lines struct {
		Calls []struct {
			Name, Line, Route, Outcome string
			At                         time.Time
			Status                     int
		}
		Unknown []struct {
			Name, Line string
			At         time.Time
		}
		NoCalls []struct{ Name, Line string } `json:"no_calls"`
	}
	if err := json.Unmarshal(raw, &lines); err != nil || len(lines.Calls) < 3 || len(lines.NoCalls) < 11 || len(lines.Unknown) == 0 {
		t.Fatalf("%v; %d calls and %d other lines", err, len(lines.Calls), len(lines.NoCalls))
	}
	for _, l := range lines.Calls {
		p, ok := signedParentCall([]byte(l.Line))
		if !ok || !p.at.Equal(l.At) || p.letIn != (l.Outcome == "let-in") || !strings.HasSuffix(p.line, fmt.Sprintf(" %s %d %s", l.Route, l.Status, l.Outcome)) {
			t.Errorf("%s: %+v %t", l.Name, p, ok)
		}
		if _, ok := unknownCall([]byte(l.Line)); ok {
			t.Errorf("%s: the caller of a signed call is not known", l.Name)
		}
	}
	for _, l := range lines.Unknown {
		if at, ok := unknownCall([]byte(l.Line)); !ok || !at.Equal(l.At) {
			t.Errorf("%s: %s %t", l.Name, at, ok)
		}
		if p, ok := signedParentCall([]byte(l.Line)); ok {
			t.Errorf("%s is taken for a call of the parent: %+v", l.Name, p)
		}
	}
	for _, l := range lines.NoCalls {
		if _, ok := unknownCall([]byte(l.Line)); ok {
			t.Errorf("%s is taken for a call that nobody can tell the caller of", l.Name)
		}
		if p, ok := signedParentCall([]byte(l.Line)); ok {
			t.Errorf("%s is taken for a call of the parent: %+v", l.Name, p)
		}
	}
}

func TestParentSilentCheck(t *testing.T) {
	letIn := signedLine(parentRoute, 201, "let-in")
	access := func(method string, status int) string {
		return fmt.Sprintf("2026/12/06 12:40:01 INFO http method=%s path=%s proto=HTTP/1.1 status=%d bytes=30 elapsedMs=12 remote=198.51.100.7:4431", method, parentRoute, status)
	}
	for _, c := range []struct {
		name   string
		change func(w *parentSilentWorld)
		want   []string // the errors of the failed steps, in order; none = PASS
	}{
		{"the parent is silent", func(*parentSilentWorld) {}, nil},
		{"an export of the hand-over itself is not judged", func(w *parentSilentWorld) {
			w.logs["region-a"] = parentSilentLog(0, 45, map[int]string{2: letIn})
		}, nil},
		{"the run was not given the report", func(w *parentSilentWorld) { w.custody = nil }, []string{
			"the run was not given the parent's custody report (--parent-custody)",
			"the time of the hand-over is not known (step SOV-G08.1)", "the time of the hand-over is not known (step SOV-G08.1)"}},
		{"the report is of another deployment", func(w *parentSilentWorld) { w.custody.DeploymentID = "dep-2" }, []string{
			`the custody report is of deployment "dep-2", not of "dep-1"`,
			"the time of the hand-over is not known", "the time of the hand-over is not known"}},
		{"the report names no hand-over", func(w *parentSilentWorld) { w.custody.HandoverCompletedAt = "" }, []string{
			`the custody report names no time of the hand-over: ""`,
			"the time of the hand-over is not known", "the time of the hand-over is not known"}},
		{"the report was made before the hand-over", func(w *parentSilentWorld) {
			w.custody.GeneratedAt = parentSilentHandover.Add(-time.Minute).Format(time.RFC3339)
		}, []string{"the custody report was not made after the hand-over",
			"the time of the hand-over is not known", "the time of the hand-over is not known"}},
		{"the report does not count the loops", func(w *parentSilentWorld) { w.custody.Holds.StandingLoops = nil }, []string{
			"the custody report does not count the parent's standing loops (holds.standingLoops)",
			"the time of the hand-over is not known", "the time of the hand-over is not known"}},
		{"the parent still runs a loop", func(w *parentSilentWorld) { w.custody.Holds.StandingLoops = parentSilentInt(1) }, []string{
			"the parent still runs 1 standing loop(s) for the Sovereign after its hand-over",
			"the time of the hand-over is not known", "the time of the hand-over is not known"}},
		{"the run is too early", func(w *parentSilentWorld) { w.now = parentSilentHandover.Add(39 * time.Minute) }, []string{
			"the hand-over was at 2026-12-06T12:00:00Z: the parent's silence can be observed from 2026-12-06T12:40:00Z on",
			"the hand-over was at 2026-12-06T12:00:00Z: the parent's silence can be observed from 2026-12-06T12:40:00Z on"}},
		{"a request of the parent after the hand-over", func(w *parentSilentWorld) {
			w.logs["region-a"] = parentSilentLog(30, 45, map[int]string{40: letIn})
		}, []string{"1 request(s) of the parent reached the Sovereign after its hand-over, the first: 2026-12-06T12:40:01Z /api/v1/sovereign/secondary-kubeconfig 201 let-in"}},
		{"a refused call and one that was not served are calls too", func(w *parentSilentWorld) {
			w.logs["region-a"] = parentSilentLog(30, 45, map[int]string{31: signedLine(parentRoute, 401, "refused"), 32: signedLine(parentRoute, 503, "not-served")})
		}, []string{"2 request(s) of the parent reached the Sovereign after its hand-over, the first: 2026-12-06T12:31:01Z /api/v1/sovereign/secondary-kubeconfig 401 refused"}},
		{"what others send to the parent's routes is not the parent's", func(w *parentSilentWorld) {
			w.logs["region-a"] = parentSilentLog(30, 45, map[int]string{31: access("GET", 405), 32: access("POST", 401), 33: access("POST", 503), 34: access("POST", 201)})
		}, nil},
		{"the parent's key could not be read when a call came", func(w *parentSilentWorld) {
			w.logs["region-a"] = parentSilentLog(30, 45, map[int]string{40: keyNotReadLine})
		}, []string{"1 call(s) came while the parent's key could not be read, the first at 2026-12-06T12:40:01Z: whose they were is not known"}},
		{"such a call during the exports is not judged", func(w *parentSilentWorld) {
			w.logs["region-a"] = parentSilentLog(0, 45, map[int]string{2: keyNotReadLine})
		}, nil},
		{"both regions run an API, and both are silent", func(w *parentSilentWorld) {
			w.apis["region-b"], w.logs["region-b"] = true, w.logs["region-a"]
		}, nil},
		{"the API of the second region is down", func(w *parentSilentWorld) {
			w.apis["region-b"], w.fail = true, map[string]error{"region-b": errors.New("no pod of catalyst-api runs")}
		}, []string{"the access log of catalyst-api cannot be read: no pod of catalyst-api runs"}},
		{"no region runs an API", func(w *parentSilentWorld) { w.apis = nil }, []string{
			"no region runs an API of its own, so nothing was observed", "no region runs an API of its own, so nothing was observed"}},
		{"whether the second region runs an API is not known", func(w *parentSilentWorld) { w.failGet = errors.New("no answer") }, []string{
			"whether region region-b runs an API of its own cannot be read: no answer"}},
		{"the log holds no access line", func(w *parentSilentWorld) {
			w.logs["region-a"] = "2026-12-06T12:31:00Z 2026/12/06 12:31:00 INFO informer synced kind=Application\n"
		}, []string{"the log of catalyst-api holds no access-log line since 2026-12-06T12:30:00Z, so nothing was observed"}},
		{"the log covers too little", func(w *parentSilentWorld) { w.logs["region-a"] = parentSilentLog(40, 45, nil) }, []string{
			"the log of catalyst-api covers 5m0s since 2026-12-06T12:40:00Z, less than 10m0s"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := parentSilentDefault()
			c.change(w)
			r := w.run(t)
			got := failedSteps(r)
			if len(got) != len(c.want) {
				t.Fatalf("failed steps %q, want %d starting %q", got, len(c.want), c.want)
			}
			for i := range got {
				if !strings.HasPrefix(got[i], c.want[i]) {
					t.Errorf("failed step %d: %q, want it to start with %q", i, got[i], c.want[i])
				}
			}
			if status := r.run.Checks[0].Status; (len(c.want) == 0) != (status == Pass) {
				t.Errorf("check status %s with %d failed steps", status, len(got))
			}
		})
	}
}

// TestParentSilentCheckReadsTheLogFromTheEndOfTheExports: the check asks
// each region whether it runs catalyst-api, reads the log where it does, from 30
// minutes after the hand-over on, with time stamps, and changes nothing.
func TestParentSilentCheckReadsTheLogFromTheEndOfTheExports(t *testing.T) {
	w := parentSilentDefault()
	w.run(t)
	const deployment = " -n catalyst-system get deployment catalyst-api --ignore-not-found -o name"
	want := []string{
		"region-a" + deployment,
		"region-a -n catalyst-system logs deploy/catalyst-api -c catalyst-api --timestamps --since-time=2026-12-06T12:30:00Z",
		"region-b" + deployment,
		"region-a" + deployment, // whose API answers for region-b
	}
	if strings.Join(w.asked, "\n") != strings.Join(want, "\n") {
		t.Fatalf("kubectl calls:\n%s\nwant:\n%s", strings.Join(w.asked, "\n"), strings.Join(want, "\n"))
	}
}

func TestParseParentCustody(t *testing.T) {
	if got, err := parseParentCustody(" "); got != nil || err != nil {
		t.Fatalf("no file: got %+v %v, want nil nil", got, err)
	}
	dir := t.TempDir()
	good := filepath.Join(dir, "custody.json")
	body := `{"deploymentId":"dep-1","sovereignFQDN":"t49.omani.works","state":"handed-over","holds":{"kubeconfigs":0,"standingLoops":0},"handoverCompletedAt":"2026-12-06T12:00:00Z","generatedAt":"2026-12-06T13:00:00Z"}`
	if err := os.WriteFile(good, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := parseParentCustody(good)
	if err != nil || got.DeploymentID != "dep-1" || got.HandoverCompletedAt != "2026-12-06T12:00:00Z" ||
		got.GeneratedAt != "2026-12-06T13:00:00Z" || got.Holds.StandingLoops == nil || *got.Holds.StandingLoops != 0 {
		t.Fatalf("got %+v %v", got, err)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("standingLoops: 0"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{bad, filepath.Join(dir, "absent.json")} {
		if got, err := parseParentCustody(path); got != nil || err == nil || !strings.HasPrefix(err.Error(), "--parent-custody: ") {
			t.Errorf("%s: want an error that starts with --parent-custody: , got %+v %v", path, got, err)
		}
	}
}

// TestExecuteRefusesParentCustody: a file that is no custody report stops the
// run before anything runs, as the other values of a run do.
func TestExecuteRefusesParentCustody(t *testing.T) {
	cfg := Config{Env: "x", Console: "http://127.0.0.1:9", Session: "x", KubeconfigA: "a", KubeconfigB: "b",
		RunIn: string(RunInLocal), RepoRoot: ".", ParentCustody: filepath.Join(t.TempDir(), "absent.json")}
	if _, err := Execute(context.Background(), cfg, io.Discard); err == nil || !strings.HasPrefix(err.Error(), "--parent-custody: ") {
		t.Errorf("a file that cannot be read: want the run refused, got %v", err)
	}
}
