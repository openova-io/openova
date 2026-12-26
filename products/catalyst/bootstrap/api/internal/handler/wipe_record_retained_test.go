package handler

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// reportOf is the last wipe report as a caller of the API reads it.
func reportOf(t *testing.T, dep *Deployment) map[string]any {
	t.Helper()
	dep.mu.Lock()
	raw, err := json.Marshal(dep.lastWipeReport)
	dep.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// A wipe whose destroy failed keeps the record, its regions and its pool name
// and says that the wipe can be asked again; the second request destroys from
// the kept directories, and only then record and name go. The pair shape: one
// failed group is enough, whichever it is.
func TestWipe_FailedDestroyKeepsTheRecordForASecondWipe(t *testing.T) {
	for _, tc := range []struct {
		name, fails string
		two         bool
	}{
		{"one group", s5A, false},
		{"pair, the last group fails", s5B, true},
		{"pair, the home group fails", s5A, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s5Reset(tc.fails)
			root := t.TempDir()
			t.Setenv("CATALYST_TOFU_WORKDIR", root)
			st, err := store.New(storeDirForBackgroundWriters(t))
			if err != nil {
				t.Fatal(err)
			}
			pool := &fakePDM{}
			h := NewWithStoreAndKubeconfigsDir(silentLogger(), pool, st, t.TempDir())
			dep := s5Dep("0a1b2c3d4e5f6a7b", tc.two)
			dep.Request.SovereignDomainMode = "pool"
			dep.pdmPoolDomain, dep.pdmSubdomain = "pool.example", dep.ID
			s5Seed(t, filepath.Join(root, dep.ID), `{"a":1}`)
			if tc.two {
				s5Seed(t, filepath.Join(root, dep.ID+"~r1"), `{"b":1}`)
			}
			h.deployments.Store(dep.ID, dep)
			h.persistDeployment(dep)

			if w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody); w.Code != 202 {
				t.Fatalf("first wipe: status %d: %s", w.Code, w.Body.String())
			}
			waitForWipeDone(t, dep, 60*time.Second)

			report := reportOf(t, dep)
			next, _ := report["nextStep"].(string)
			if report["tofuDestroyed"] != false || report["recordRetained"] != true || !strings.Contains(next, "POST /api/v1/deployments/"+dep.ID+"/wipe") {
				t.Errorf("report %v: want no destroy, the kept record and how to ask again", report)
			}
			if _, ok := h.deployments.Load(dep.ID); !ok {
				t.Fatal("the API no longer knows the deployment after a failed destroy")
			}
			rec, err := st.Load(dep.ID)
			if err != nil {
				t.Fatalf("the stored record is gone after a failed destroy: %v", err)
			}
			if rec.Status != "failed" || len(rec.Request.Regions) != 2 || rec.Request.Regions[0].CloudRegion != "ra" || rec.Request.Regions[1].CloudRegion != "rb" {
				t.Errorf("stored record: status %q, regions %+v", rec.Status, rec.Request.Regions)
			}
			if got := pool.snapshotReleases(); len(got) != 0 {
				t.Errorf("the pool name was released with objects standing: %v", got)
			}

			s5Reset()
			dep.mu.Lock()
			dep.lastWipeReport = nil
			dep.mu.Unlock()
			if w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody); w.Code != 202 {
				t.Fatalf("second wipe: status %d: %s", w.Code, w.Body.String())
			}
			waitForWipeDone(t, dep, 60*time.Second)
			want := []string{s5A}
			if tc.two {
				want = []string{s5B, s5A}
			}
			if got := s5Providers(s5Calls("wipe")); !reflect.DeepEqual(got, want) {
				t.Errorf("the second wipe destroyed %v, want %v", got, want)
			}
			report = reportOf(t, dep)
			if report["tofuDestroyed"] != true || report["recordRetained"] != nil || report["nextStep"] != nil {
				t.Errorf("second report %v", report)
			}
			if report["localCleaned"] != true {
				t.Errorf("localCleaned = %v after the destroy", report["localCleaned"])
			}
			if rec, err := st.Load(dep.ID); err == nil && rec.Status != "wiped" {
				t.Errorf("stored status %q after the destroy, want wiped", rec.Status)
			}
			if got := pool.snapshotReleases(); len(got) != 1 {
				t.Errorf("pool releases %v, want one", got)
			}
		})
	}
}

// Each group's adapter is told the regions the record names for that group.
func TestWipe_EachGroupIsToldItsRecordedRegions(t *testing.T) {
	s5Reset()
	root := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	dep := s5Dep("dep-recorded", true)
	s5Seed(t, filepath.Join(root, dep.ID), `{"a":1}`)
	s5Seed(t, filepath.Join(root, dep.ID+"~r1"), `{"b":1}`)
	s5Wipe(t, dep)
	calls := s5Calls("wipe")
	if len(calls) != 2 {
		t.Fatalf("wipes: %v", s5Providers(calls))
	}
	for i, want := range []struct{ region, dir string }{{"rb", dep.ID + "~r1"}, {"ra", dep.ID}} {
		got := calls[i].Recorded
		if len(got.Regions) != 1 || got.Regions[0].CloudRegion != want.region || got.Workdir != want.dir || got.Total != 2 {
			t.Errorf("%s: recorded place %+v, want region %s in %s of 2", calls[i].Provider, got, want.region, want.dir)
		}
	}
}
