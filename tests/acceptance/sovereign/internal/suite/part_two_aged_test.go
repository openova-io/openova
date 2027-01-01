package suite

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// agedWorld is a world whose manifest has INF-G11 as the installation runs it. Both
// of its regions have a node, a finished scan and a report.
func agedWorld(t *testing.T) *partTwoWorld {
	t.Helper()
	w := newPartTwoWorld(t)
	real := registry[infG11ID]
	worldNeedsAge(t, w, infG11ID, 30*time.Hour)
	delete(registry, infG11ID)
	RegisterCheck(real)
	for _, c := range w.clusters {
		for kind, row := range map[string]obj{
			g11Machines: fakeMachine("cp-1", "node"),
			g11Runs:     fakeMachineRun("nodes-a", "scan", "Succeeded", "2026-11-30T02:40:00Z"),
			g11Reports:  fakeVulnReport("cp-1", "pass", "2026-11-30T06:00:00Z"),
		} {
			row["cluster"] = c
			w.rows[kind] = append(w.rows[kind], row)
		}
	}
	w.editPartial(func(p map[string]any) { p["part_two_from"] = at(w.clk) })
	w.seal()
	return w
}

// aged runs part two and returns the record and its result of INF-G11.
func (w *partTwoWorld) aged() (*Run, CheckResult, string) {
	w.t.Helper()
	run, out, err := w.run()
	if err != nil {
		w.t.Fatal(err)
	}
	i := slices.IndexFunc(run.Checks, func(c CheckResult) bool { return c.ID == infG11ID })
	if i < 0 {
		w.t.Fatalf("the record has no %s: %+v", infG11ID, run.Checks)
	}
	return run, run.Checks[i], out
}

func agedSteps(run *Run) []*Step {
	return slices.DeleteFunc(slices.Clone(run.Steps), func(s *Step) bool { return s.Journey != infG11ID })
}

// A reading that got no answer is made once more, and the second one is the result.
// An answer that is wrong stands at once, and there is no third reading.
func TestAgedCheckIsReadOnceMore(t *testing.T) {
	stale := func(w *partTwoWorld) {
		row := fakeVulnReport("cp-1", "warn", "2026-11-30T06:00:00Z")
		row["cluster"] = "home"
		w.rows[g11Reports][0] = row
	}
	for name, c := range map[string]struct {
		change func(w *partTwoWorld)
		is     string
		lists  int  // how often the runs of the machines were listed
		again  bool // the steps say why the first reading was not judged
	}{
		"answered":                 {func(*partTwoWorld) {}, Pass, 1, false},
		"one read without answer":  {func(w *partTwoWorld) { w.dropped[g11Runs] = 1 }, Pass, 2, true},
		"two reads without answer": {func(w *partTwoWorld) { w.dropped[g11Runs] = 9 }, Fail, 2, true},
		"a wrong answer":           {stale, Fail, 1, false},
		"then a wrong answer":      {func(w *partTwoWorld) { stale(w); w.dropped[g11Runs] = 1 }, Fail, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			w := agedWorld(t)
			c.change(w)
			run, got, out := w.aged()
			if got.Status != c.is || run.Result != c.is || w.lists[g11Runs] != c.lists {
				t.Fatalf("check %+v, record %s, %d readings; want %s after %d", got, run.Result, w.lists[g11Runs], c.is, c.lists)
			}
			steps := agedSteps(run)
			if len(steps) != 2 || steps[0].ID != infG11ID+".P1" || steps[1].ID != infG11ID+".P2" {
				t.Fatalf("the record holds %d steps of the check, want one of each region", len(steps))
			}
			for _, s := range steps {
				if why, _ := s.Evidence["first_reading"].(string); strings.Contains(why, "was closed") != c.again {
					t.Errorf("%s says of the first reading %q", s.ID, why)
				}
			}
			if strings.Contains(out, infG11ID+" is read once more") != c.again {
				t.Errorf("the output does not fit: %s", out)
			}
		})
	}
}

// The region that only carries workloads is in the console's lists without a control
// plane. The record of part one names it, so it is not judged. A cluster that no
// record names still fails.
func TestAgedCheckBesideAWorkloadRegion(t *testing.T) {
	for name, known := range map[string]bool{"recorded by part one": true, "nobody knows it": false} {
		t.Run(name, func(t *testing.T) {
			w := agedWorld(t)
			w.clusters = append(w.clusters, worldDep+"-rw")
			if known {
				w.editPartial(func(p map[string]any) {
					p["subject"] = map[string]any{workloadRegionKey: map[string]any{"region": "rw", "class": "gpu"}}
				})
				w.seal()
			}
			run, _, err := w.run()
			if err != nil {
				t.Fatal(err)
			}
			if (run.Result == Pass) != known {
				t.Fatalf("the record is %s; checks %+v", run.Result, run.Checks)
			}
			if !known {
				return
			}
			if w.step(run, "every region").Evidence["region_without_a_control_plane"] != "rw" {
				t.Error("no step names the region that is not judged")
			}
			for _, s := range agedSteps(run) {
				if s.Evidence["not_judged"] != "region rw only carries workloads" {
					t.Errorf("%s says %v", s.ID, s.Evidence["not_judged"])
				}
			}
		})
	}
	// The cluster of the workload region never takes the place of a lost one.
	if _, err := clustersOfRegions("dep", []string{"ra", "rb"}, []string{"home", "dep-rw"}, "rw"); err == nil {
		t.Error("region rb is lost and nobody says so")
	}
}

// CMP-G27 counts the regions beside the first one: the workload region is not one of
// those the run judges, so it does not hide a lost one.
func TestEfficiencyBesideAWorkloadRegion(t *testing.T) {
	for name, c := range map[string]struct {
		regions []kube.Region
		is      string
	}{
		"beside every region":  {[]kube.Region{{ID: "region-a"}}, Pass},
		"beside a lost region": {[]kube.Region{{ID: "region-a"}, {ID: "region-b"}}, Fail},
	} {
		cc := effConsole(t, "multi workload", nil)
		cc.Regions, cc.Workload = c.regions, &WorkloadRegion{Region: kube.Region{ID: "rw"}}
		r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
		check := efficiencyCheck{wait: 200 * time.Millisecond, now: func() time.Time { return effNow }}
		r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(effID, StateRequired)}}, []Check{check}, cc, true)
		if got := r.run.Checks[0]; got.Status != c.is {
			t.Errorf("%s: %+v, want %s", name, got, c.is)
		}
	}
}

// effConsole is the console of TestEfficiencyCheck. drop, when it is there, says which
// request gets no answer.
func effConsole(t *testing.T, fault string, drop func(*http.Request) bool) *CheckContext {
	t.Helper()
	a := &effAPI{t: t, fault: fault, pushed: make(chan string, 8), signOn: effSignOn{t: t, store: effMimir{down: fault == "store down"}}}
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	console := api.New("https://console."+effDomain, effSession)
	console.HTTP.Transport = droppingServer{oneServer{strings.TrimPrefix(srv.URL, "http://")}, drop}
	return &CheckContext{API: console, Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
}

type droppingServer struct {
	next http.RoundTripper
	drop func(*http.Request) bool
}

func (d droppingServer) RoundTrip(r *http.Request) (*http.Response, error) {
	if d.drop != nil && d.drop(r) {
		return nil, errors.New("the connection was closed")
	}
	return d.next.RoundTrip(r)
}

// Every read of CMP-G27 that gets no answer is told apart from a wrong answer, so
// that part two reads the check once more for it and for nothing else.
func TestEfficiencyTellsAnUnreadAnswer(t *testing.T) {
	at := func(part string) func(*http.Request) bool {
		return func(r *http.Request) bool { return strings.Contains(r.URL.String(), part) }
	}
	for name, c := range map[string]struct {
		fault  string
		drop   func(*http.Request) bool
		unread bool
	}{
		"the stream":           {"", at("/stream"), true},
		"the posture":          {"", at("/posture"), true},
		"a list":               {"", at("/k8s/pod"), true},
		"the posture of one":   {"", at("scope=workload"), true},
		"the start at Grafana": {"", at("/login/generic_oauth"), true},
		"the user of Grafana":  {"", at("/api/user"), true},
		"the store":            {"", at("/query_range"), true},
		"the store is down":    {"store down", nil, true},
		"a wrong value":        {"wrong value", nil, false},
		"no axis":              {"no axis", nil, false},
		"a refused posture":    {"posture refused", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := &partTwo{r: &runner{out: io.Discard, run: &Run{Mode: "run"}}, steps: map[string]int{}}
			rec := &partTwoRecorder{p: p, check: effID}
			check := efficiencyCheck{wait: 200 * time.Millisecond, now: func() time.Time { return effNow }}
			if err := check.Run(context.Background(), effConsole(t, c.fault, c.drop), rec); err != nil {
				t.Fatal(err)
			}
			if len(rec.failed) == 0 {
				t.Fatal("no step failed")
			}
			if why := rec.cameThrough(); (why != nil) != c.unread {
				t.Errorf("read again: %t, want %t; the steps failed with %v", why != nil, c.unread, rec.failed)
			}
		})
	}
}

// A check that part two skipped is not a pass: it is SKIP and the record fails.
func TestAgedCheckThatIsSkippedFailsTheRecord(t *testing.T) {
	w := agedWorld(t)
	delete(registry, infG11ID)
	RegisterCheck(agedFake{fakeCheck{id: infG11ID, run: func(_ *CheckContext, rec StepRecorder) error {
		rec.Skip(infG11ID+".1", "the scan", "nobody asked")
		return nil
	}}, 30 * time.Hour})
	run, got, _ := w.aged()
	if got.Status != Skip || run.Result != Fail {
		t.Errorf("check %+v, record %s; want SKIP and FAIL", got, run.Result)
	}
}

// A result that the record of part one holds of a check that only part two judges is
// older than what it stands for. Part two refuses it before it asks for a mail.
func TestAgedCheckOfAnOlderRecordIsRefused(t *testing.T) {
	w := agedWorld(t)
	w.editPartial(func(p map[string]any) {
		p["checks"] = append(p["checks"].([]any), map[string]any{"id": infG11ID, "status": Pass, "state_at_run": StateRequired})
	})
	w.seal()
	run, _, err := w.run()
	if !errors.Is(err, ErrJoin) || !strings.Contains(err.Error(), infG11ID) || run != nil || len(w.records()) != 0 || len(w.mail) != 0 {
		t.Errorf("error %v, %d records, %d mails; want a refusal that names %s before anything", err, len(w.records()), len(w.mail), infG11ID)
	}
}

// The file of the mailbox names the folder that is read: a folder that nobody named
// would end as "no mail arrived", which reads like a fault of the installation.
func TestOwnerMailboxNamesItsFolder(t *testing.T) {
	for name, folder := range map[string]any{"none": nil, "empty": " "} {
		w := newPartTwoWorld(t)
		file := map[string]any{"address": worldOwner, "imap": "imap.test:993", "password": worldPassword}
		if folder != nil {
			file["folder"] = folder
		}
		w.file(w.cfg.OwnerMailbox, file)
		run, _, err := w.run()
		if err == nil || !strings.Contains(err.Error(), "does not name the folder") || run != nil || w.n != 0 {
			t.Errorf("%s: error %v after %d calls for a code; want the refusal before the first", name, err, w.n)
		}
	}
}
