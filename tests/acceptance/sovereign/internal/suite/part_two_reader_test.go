package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

type echoCode struct {
	next http.RoundTripper
	w    *partTwoWorld
}

func (e echoCode) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := e.next.RoundTrip(r)
	if err != nil || !strings.HasSuffix(r.URL.Path, "/pin/issue") || r.URL.Hostname() == "console.parent.test" {
		return res, err
	}
	var doc map[string]any
	if err := json.NewDecoder(res.Body).Decode(&doc); err != nil {
		return nil, err
	}
	e.w.mu.Lock()
	doc["pin"] = strconv.Itoa(730000 + e.w.n)
	e.w.mu.Unlock()
	raw, _ := json.Marshal(doc)
	res.Body = io.NopCloser(bytes.NewReader(raw))
	return res, nil
}

func readerReport(t *testing.T, run *Run, err error) {
	t.Helper()
	if err != nil {
		t.Logf("error: %v", err)
	}
	if run == nil {
		return
	}
	t.Logf("result %s", run.Result)
	for _, c := range run.Checks {
		t.Logf("check %s %s", c.ID, c.Status)
	}
	for _, s := range run.Steps {
		if s.Journey == "D0" {
			t.Logf("%s %s %s %v", s.ID, s.Status, s.Error, s.Evidence)
		}
	}
}

// 1: the console hands out the code to whoever asks.
func TestReaderCodeInTheAnswer(t *testing.T) {
	w := newPartTwoWorld(t)
	d := w.deps()
	d.http = &http.Client{Transport: echoCode{d.http.Transport, w}}
	run, err := executePartTwo(context.Background(), w.cfg, io.Discard, d)
	readerReport(t, run, err)
	if run != nil && run.Result == Pass || run != nil && w.step(run, "owner").Status == Pass {
		t.Error("a console that answers with the sign-in code passes the owner's sign-in")
	}
}

// 2: all releases but one per region are gone.
func TestReaderReleasesGone(t *testing.T) {
	w := newPartTwoWorld(t)
	raw, err := os.ReadFile(w.cfg.Partial)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	art := doc["artifacts"].(map[string]any)
	charts := art["charts"].([]any)
	for _, r := range []string{"ra", "rb"} {
		for i := 0; i < 59; i++ {
			charts = append(charts, map[string]any{"region": r, "namespace": "flux-system", "release": "gone" + strconv.Itoa(i), "chart": "c", "version": "1.0.0", "pinned": ""})
		}
	}
	art["charts"] = charts
	w.file(w.cfg.Partial, doc)
	w.seal()
	run, _, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range run.Checks {
		t.Logf("check %s %s", c.ID, c.Status)
	}
	if s := w.step(run, "every region still runs"); s.Status == Pass {
		t.Errorf("59 of 60 releases of each region are gone and %s passes", s.ID)
	}
}

// 3: region rb's rows are those of a cache that stopped hours ago.
func TestReaderRowsOfAStoppedCache(t *testing.T) {
	w := newPartTwoWorld(t)
	w.rows["node"][1]["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "Unknown", "lastHeartbeatTime": at(w.clk.Add(-6 * time.Hour))}}}
	run, _, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range run.Checks {
		t.Logf("check %s %s", c.ID, c.Status)
	}
	if s := w.step(run, "answers for every region"); s.Status == Pass {
		t.Errorf("the only node of rb was last heard 6 h ago, before the release, and %s passes", s.ID)
	}
}

// 4: another installation's code mail arrives right after ours.
func TestReaderForeignMail(t *testing.T) {
	w := newPartTwoWorld(t)
	d := w.deps()
	dial, done := d.dial, false
	d.dial = func(ctx context.Context, a string) (net.Conn, error) {
		w.mu.Lock()
		if len(w.mail) > 0 && !done {
			w.mail, done = append(w.mail, "999999"), true
		}
		w.mu.Unlock()
		return dial(ctx, a)
	}
	run, err := executePartTwo(context.Background(), w.cfg, io.Discard, d)
	if run == nil {
		t.Errorf("one foreign mail ends the only part two: %v", err)
	}
}

// 5: a check of both parts that part one never judged; a status nobody knows.
func TestReaderJoin(t *testing.T) {
	w := newPartTwoWorld(t)
	one, err := loadPartial(w.cfg.Partial, w.cfg.PartialSHA256)
	if err != nil {
		t.Fatal(err)
	}
	two := *one.Run
	two.StartedAt, two.FinishedAt = one.FinishedAt.Add(time.Minute), one.FinishedAt.Add(time.Hour)
	two.Steps, two.Journeys = nil, nil
	two.Checks = []CheckResult{{ID: "X-BOTH", Status: Pass, StateAtRun: StateRequired}}
	if run, err := joinParts(one, &two, map[string]string{"X-BOTH": partBoth}); !errors.Is(err, ErrJoin) || run != nil {
		t.Errorf("a check that part one never judged is taken on part two's word: %v", err)
	}
	two.Checks = []CheckResult{}
	if run, err := joinParts(one, &two, map[string]string{"X-AGED": ""}); !errors.Is(err, ErrJoin) || run != nil || !strings.Contains(err.Error(), "X-AGED") {
		t.Errorf("a check of part two that has no result is not named: %v", err)
	}
	if got := worseCheck(CheckResult{Status: "NOT-MEASURED"}, CheckResult{Status: Skip}).Status; got == Skip {
		t.Errorf("unknown and SKIP give %s", got)
	}
	if got := worseCheck(CheckResult{Status: Pass}, CheckResult{Status: "ERROR"}).Status; got == Pass {
		t.Error("PASS and an unknown status give PASS")
	}
}

// The gate is never given the second login of a further region. SOV-G05 and the
// record pass without it, and the step that answers for it names the region, the
// account and whose word it is.
func TestPartTwoPassesWithTwoRegions(t *testing.T) {
	w := newPartTwoWorld(t)
	run, _, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range run.Steps {
		if s.Status != Pass {
			t.Errorf("%s is %s: %s", s.Name, s.Status, s.Error)
		}
	}
	for _, c := range run.Checks {
		if c.ID == parentHoldsNothingID && c.Status != Pass {
			t.Errorf("%s is %s", c.ID, c.Status)
		}
	}
	if run.Result != Pass {
		t.Errorf("the record is %s", run.Result)
	}
	w.step(run, "by the installation's own report, region rb no longer holds the first login of its hand-over account (kube-system/handover-peer)")
}

// No step fails, some required checks are not judged: the record is FAIL.
func TestReader2NotJudgedFailsTheRecord(t *testing.T) {
	w := newPartTwoWorld(t)
	// The installation could not read one fact of its own report.
	w.access = func(rep map[string]any) {
		f := rep["regions"].([]any)[1].(map[string]any)["pullSecrets"].(map[string]any)
		f["state"], f["why"] = "not-read", "no answer of the region"
	}
	run, _, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	skipped := 0
	for _, s := range run.Steps {
		if s.Status == Fail {
			t.Errorf("%s fails: %s", s.ID, s.Error)
		}
	}
	for _, c := range run.Checks {
		if c.Status == Skip {
			skipped++
		}
	}
	if skipped == 0 || run.Result != Fail {
		t.Errorf("%d checks not judged and the record is %s", skipped, run.Result)
	}
}

// errorPage answers the first request for a code with a proxy's error page.
type errorPage struct {
	next  http.RoundTripper
	calls *int
}

func (e errorPage) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/pin/issue") {
		return e.next.RoundTrip(r)
	}
	if *e.calls++; *e.calls > 1 {
		return e.next.RoundTrip(r)
	}
	page := "<html><body style=\"color: #333333\">502 Bad Gateway</body></html>"
	return &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{"Content-Type": {"text/html"}},
		Body: io.NopCloser(strings.NewReader(page)), Request: r}, nil
}

// Six digits in an error page are no code: the request is made again.
func TestReader2ErrorPageIsNoCode(t *testing.T) {
	w := newPartTwoWorld(t)
	d, calls := w.deps(), 0
	d.http = &http.Client{Transport: errorPage{d.http.Transport, &calls}}
	run, err := executePartTwo(context.Background(), w.cfg, io.Discard, d)
	if err != nil {
		t.Fatal(err)
	}
	if s := w.step(run, "owner"); calls < 2 || s.Status != Pass {
		t.Errorf("after %d requests the owner's sign-in is %s: %s", calls, s.Status, s.Error)
	}
}
