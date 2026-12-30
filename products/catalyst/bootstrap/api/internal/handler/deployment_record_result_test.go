package handler

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// TestToRecord_RecordOwnsItsResult: recordEventAndPersist and persistDeployment take the
// record under dep.mu and store.Save encodes it after dep.mu is released, while the Phase-1
// watch goes on writing dep.Result under dep.mu (markPhase1Done). A record that shares the
// live Result is read and written at once: under go test -race that is reported on every
// run, whatever the timing, and the saved record carries the later write's values.
func TestToRecord_RecordOwnsItsResult(t *testing.T) {
	started := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	finished := started // the live Result's own time, so the write below leaves started alone
	dep := &Deployment{ID: "own", Status: "phase1-watching", Result: &provisioner.Result{
		SovereignFQDN:                 "own.example",
		Phase1Substate:                "watcher-watching",
		ComponentStates:               map[string]string{"keycloak": "installing"},
		Phase1FinishedAt:              &finished,
		Regions:                       []provisioner.RegionHealth{{Region: "a", Primary: true, HRReady: 1}},
		SecondaryFluxCRDAbsentRegions: []string{"b"},
	}}
	dep.mu.Lock()
	rec := dep.toRecord()
	dep.mu.Unlock()

	wrote := make(chan struct{})
	go func() { // the watch's writes, under dep.mu: whole fields and elements in place
		defer close(wrote)
		dep.mu.Lock()
		defer dep.mu.Unlock()
		dep.Result.Phase1Substate = ""
		dep.Result.SecondaryDegraded = true
		dep.Result.ComponentStates["keycloak"] = "installed"
		*dep.Result.Phase1FinishedAt = started.Add(time.Minute)
		dep.Result.Regions[0].HRReady = 9
		dep.Result.SecondaryFluxCRDAbsentRegions[0] = "c"
	}()
	raw, err := json.Marshal(rec) // store.Save's read, outside dep.mu
	<-wrote
	if err != nil {
		t.Fatalf("encode the record: %v", err)
	}

	if rec.Result == dep.Result {
		t.Fatal("the record shares the live Result")
	}
	got := rec.Result
	if got.Phase1Substate != "watcher-watching" || got.SecondaryDegraded ||
		got.ComponentStates["keycloak"] != "installing" || !got.Phase1FinishedAt.Equal(started) ||
		got.Regions[0].HRReady != 1 || got.SecondaryFluxCRDAbsentRegions[0] != "b" {
		t.Errorf("the record changed with the live Result after toRecord: %+v", *got)
	}
	for _, want := range []string{`"phase1Substate":"watcher-watching"`, `"keycloak":"installing"`, `"hrReady":1`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the encoded record lacks %s: %s", want, raw)
		}
	}
}

// TestState_OwnsItsResult: GetDeployment, the stream's done event and the events endpoint
// encode the map State() returns after State() released dep.mu, while the Phase-1 watch goes
// on writing dep.Result under dep.mu. The map must hold copies: the result, the lifted
// componentStates and materializedRegions, and the regions served from the Phase-1 snapshot.
// A map that holds the live Result is reported by go test -race on every run.
func TestState_OwnsItsResult(t *testing.T) {
	finished := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	dep := &Deployment{ID: "state", Status: "ready", StartedAt: finished, Result: &provisioner.Result{
		Phase1Substate:      "watcher-watching",
		ComponentStates:     map[string]string{"keycloak": "installing"},
		Phase1FinishedAt:    &finished,
		MaterializedRegions: []string{"region-a"},
		Regions:             []provisioner.RegionHealth{{Region: "a", Primary: true, HRReady: 1}},
	}}
	state := dep.State() // State takes and releases dep.mu itself

	wrote := make(chan struct{})
	go func() { // the watch's writes, under dep.mu: whole fields and elements in place
		defer close(wrote)
		dep.mu.Lock()
		defer dep.mu.Unlock()
		dep.Result.Phase1Substate = ""
		dep.Result.ComponentStates["keycloak"] = "installed"
		*dep.Result.Phase1FinishedAt = finished.Add(time.Minute)
		dep.Result.MaterializedRegions[0] = "region-z"
		dep.Result.Regions[0].HRReady = 9
	}()
	raw, err := json.Marshal(state) // writeJSON's and mustJSON's read, outside dep.mu
	<-wrote
	if err != nil {
		t.Fatalf("encode the state: %v", err)
	}

	if got, _ := state["result"].(*provisioner.Result); got == nil || got == dep.Result {
		t.Fatalf("State() hands out the live Result (or none): %T", state["result"])
	}
	for _, want := range []string{`"phase1Substate":"watcher-watching"`, `"keycloak":"installing"`,
		`"materializedRegions":["region-a"]`, `"hrReady":1`, `"phase1FinishedAt":"2026-12-17T09:00:00Z"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the encoded state lacks %s: %s", want, raw)
		}
	}
	for _, later := range []string{`"installed"`, `"region-z"`, `"hrReady":9`, `09:01:00Z`} {
		if strings.Contains(string(raw), later) {
			t.Errorf("the encoded state carries the later write %s: %s", later, raw)
		}
	}
}

// TestLoaderInputFor_ResultIsACopy: the infrastructure loader reads LoaderInput.Result after
// loaderInputFor released dep.mu, so the input must own its Result: a later write to the
// deployment's Result, under dep.mu, must not show in it.
func TestLoaderInputFor_ResultIsACopy(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "") // no in-cluster client; no KubeconfigPath, so no client at all
	dep := &Deployment{ID: "loader", Status: "ready", Result: &provisioner.Result{
		SovereignFQDN:   "loader.example",
		ComponentStates: map[string]string{"keycloak": "installing"},
		Regions:         []provisioner.RegionHealth{{Region: "a", Primary: true, HRReady: 1}},
	}}
	in := (&Handler{}).loaderInputFor(dep)
	if in.Result == nil || in.Result == dep.Result {
		t.Fatal("the loader input shares the live Result (or has none)")
	}
	dep.mu.Lock()
	dep.Result.SovereignFQDN = "later.example"
	dep.Result.ComponentStates["keycloak"] = "installed"
	dep.Result.Regions[0].HRReady = 9
	dep.mu.Unlock()
	if got := in.Result; got.SovereignFQDN != "loader.example" ||
		got.ComponentStates["keycloak"] != "installing" || got.Regions[0].HRReady != 1 {
		t.Errorf("the loader input changed with the live Result: %+v", *got)
	}
}
