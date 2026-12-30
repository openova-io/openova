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
	if run, err := joinParts(one, &two, map[string]string{"X-BOTH": runPartBoth}); !errors.Is(err, ErrJoin) || run != nil {
		t.Errorf("a check that part one never judged is taken on part two's word: %v", err)
	}
	if got := worseCheck(CheckResult{Status: "NOT-MEASURED"}, CheckResult{Status: Skip}).Status; got == Skip {
		t.Errorf("unknown and SKIP give %s", got)
	}
	if got := worseCheck(CheckResult{Status: Pass}, CheckResult{Status: "ERROR"}).Status; got == Pass {
		t.Error("PASS and an unknown status give PASS")
	}
}
