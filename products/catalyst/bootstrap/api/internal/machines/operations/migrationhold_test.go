package operations

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// phaseEvent is the message the migration product publishes when machine vm of migration
// enters phase to; server is the server it landed on, named only from Landed on.
func phaseEvent(t *testing.T, migration, vm, to, server string) []byte {
	t.Helper()
	data := map[string]interface{}{"migration": migration, "plan": "app-tier-1", "vmId": vm, "vmName": "app01",
		"from": "Validating", "to": to, "at": "2026-12-05T21:14:09Z", "rehearsal": false}
	if server != "" {
		data["serverId"] = server
	}
	ce, err := natsbus.NewCloudEvent(MigrationSubject, "vm-migration", "acme", data)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(ce)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// heldOn is a known hold that holds machine vm1 of migration m1, landed on server.
func heldOn(t *testing.T, server string) *MigrationHold {
	t.Helper()
	h := &MigrationHold{}
	if err := h.Apply(phaseEvent(t, "m1", "vm1", phaseLanded, server)); err != nil {
		t.Fatal(err)
	}
	h.known(0, true)
	return h
}

// A machine is held from Landed until a terminal phase of its migration, through the phases
// between, rehearsal or not; only the provider identifiers of its server match.
func TestMigrationHoldFromLandedToATerminalPhase(t *testing.T) {
	held := func(h *MigrationHold, providerID string) bool {
		t.Helper()
		ok, err := h.Held(providerID)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	for _, terminal := range []string{"Accepted", "RolledBack", "Failed", "Canceled"} {
		t.Run(terminal, func(t *testing.T) {
			h := &MigrationHold{}
			h.known(0, true)
			for _, c := range []struct {
				to, server string
				held       bool
			}{
				{"Syncing", "", false},
				{"Validating", "", false},
				{phaseLanded, "srv-1", true},
				{"RollingBack", "", true},
				{terminal, "", false},
			} {
				if err := h.Apply(phaseEvent(t, "m1", "vm1", c.to, c.server)); err != nil {
					t.Fatalf("%s: %v", c.to, err)
				}
				if held(h, "pack:srv-1") != c.held {
					t.Fatalf("after %s the machine is held: %v; want %v", c.to, !c.held, c.held)
				}
			}
		})
	}

	h := heldOn(t, "srv-1")
	for providerID, want := range map[string]bool{"srv-1": true, "pack:srv-1": true, "openstack:///srv-1": true, "srv-10": false, "pack:srv-10": false, "pack:xsrv-1": false, "openstack:///xsrv-1": false, "srv-2": false, "": false} {
		if held(h, providerID) != want {
			t.Errorf("provider identifier %q is held: %v; want %v", providerID, !want, want)
		}
	}
	// A rehearsal lands the machine as well; a second machine is held on its own.
	body := phaseEvent(t, "m1", "vm2", phaseLanded, "srv-2")
	body = []byte(strings.Replace(string(body), `"rehearsal":false`, `"rehearsal":true`, 1))
	if err := h.Apply(body); err != nil || !held(h, "srv-2") || !held(h, "srv-1") {
		t.Fatalf("a rehearsal: %v; srv-2 held %v, srv-1 held %v", err, held(h, "srv-2"), held(h, "srv-1"))
	}
	if err := h.Apply(phaseEvent(t, "m1", "vm2", "Accepted", "")); err != nil || held(h, "srv-2") || !held(h, "srv-1") {
		t.Fatalf("vm2 accepted: %v; srv-2 held %v, srv-1 held %v", err, held(h, "srv-2"), held(h, "srv-1"))
	}
	// The same machine in a second migration is held on its own as well.
	if err := h.Apply(phaseEvent(t, "m2", "vm1", phaseLanded, "srv-3")); err != nil || !held(h, "srv-3") || !held(h, "srv-1") {
		t.Fatalf("vm1 landed in m2: %v; srv-3 held %v, srv-1 held %v", err, held(h, "srv-3"), held(h, "srv-1"))
	}
	if err := h.Apply(phaseEvent(t, "m2", "vm1", "Failed", "")); err != nil || held(h, "srv-3") || !held(h, "srv-1") {
		t.Fatalf("vm1 failed in m2: %v; srv-3 held %v, srv-1 held %v", err, held(h, "srv-3"), held(h, "srv-1"))
	}
}

// An event the hold cannot read is an error and changes nothing.
func TestMigrationHoldRefusesAnEventItCannotRead(t *testing.T) {
	other, err := natsbus.NewCloudEvent("catalyst.migration.plan_changed.v1", "vm-migration", "acme", map[string]interface{}{"migration": "m1", "vmId": "vm2", "to": phaseLanded, "serverId": "srv-2"})
	if err != nil {
		t.Fatal(err)
	}
	otherBody, _ := json.Marshal(other)
	malformed, _ := natsbus.NewCloudEvent(MigrationSubject, "vm-migration", "acme", "x")
	malformedBody, _ := json.Marshal(malformed)
	for name, body := range map[string][]byte{
		"not JSON":              []byte("{"),
		"another specversion":   []byte(strings.Replace(string(phaseEvent(t, "m1", "vm2", phaseLanded, "srv-2")), `"specversion":"1.0"`, `"specversion":"0.3"`, 1)),
		"another event type":    otherBody,
		"data of another shape": malformedBody,
		"no migration":          phaseEvent(t, "", "vm2", phaseLanded, "srv-2"),
		"no machine":            phaseEvent(t, "m1", "", phaseLanded, "srv-2"),
		"landed on no server":   phaseEvent(t, "m1", "vm2", phaseLanded, ""),
	} {
		h := heldOn(t, "srv-1")
		if err := h.Apply(body); err == nil {
			t.Errorf("%s: no error", name)
		}
		if ok, _ := h.Held("srv-2"); ok {
			t.Errorf("%s: srv-2 is held", name)
		}
		if ok, _ := h.Held("srv-1"); !ok {
			t.Errorf("%s: srv-1 is released", name)
		}
	}
}

// No hold holds nothing; a hold that has not read the stream yet knows nothing, and says so.
func TestMigrationHoldNotKnown(t *testing.T) {
	var none *MigrationHold
	if ok, err := none.Held("srv-1"); ok || err != nil {
		t.Fatalf("no hold: %v, %v", ok, err)
	}
	h := &MigrationHold{}
	if err := h.Apply(phaseEvent(t, "m1", "vm1", phaseLanded, "srv-1")); err != nil {
		t.Fatal(err)
	}
	h.known(0, false)
	if ok, err := h.Held("srv-1"); ok || !errors.Is(err, ErrMigrationHoldNotSynced) {
		t.Fatalf("a hold not read yet: %v, %v", ok, err)
	}
	// A machine without a provider identifier names no server: it is never held, and never
	// waits on a hold not read yet.
	if ok, err := h.Held(""); ok || err != nil {
		t.Fatalf("no provider identifier, a hold not read yet: %v, %v", ok, err)
	}
	h.known(0, true)
	if ok, err := h.Held("srv-1"); !ok || err != nil {
		t.Fatalf("a read hold: %v, %v", ok, err)
	}
	if h.NeedLeaderElection() {
		t.Error("only the elected leader would know the machines under migration")
	}
}

// phaseMsg is message seq of the stream, with pending messages after it, carrying body.
type phaseMsg struct {
	jetstream.Msg
	body         []byte
	seq, pending uint64
}

func (m phaseMsg) Data() []byte { return m.body }

func (m phaseMsg) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Stream: m.seq}, NumPending: m.pending}, nil
}

// A forgotten hold drops what its ended reading still delivers, and is known again only by the
// next reading once it reached the newest phase, or the last one pending.
func TestMigrationHoldDropsAnEndedReading(t *testing.T) {
	h := &MigrationHold{}
	h.known(0, true)
	h.forget()
	landed := phaseMsg{body: phaseEvent(t, "m1", "vm1", phaseLanded, "srv-1"), seq: 3}
	if err := h.take(0, 3, landed); err != nil {
		t.Fatal(err)
	}
	h.known(0, true)
	if _, err := h.Held("srv-1"); !errors.Is(err, ErrMigrationHoldNotSynced) {
		t.Fatalf("after an ended reading: %v", err)
	}
	h.known(1, true)
	if ok, err := h.Held("srv-1"); ok || err != nil {
		t.Fatalf("the ended reading's event is applied: %v, %v", ok, err)
	}

	h.forget()
	for _, c := range []struct {
		msg   phaseMsg
		known bool
	}{
		{phaseMsg{body: phaseEvent(t, "m1", "vm1", phaseLanded, "srv-1"), seq: 2, pending: 1}, false},
		{phaseMsg{body: []byte("{"), seq: 3, pending: 1}, false},
		{phaseMsg{body: phaseEvent(t, "m1", "vm2", phaseLanded, "srv-2"), seq: 4, pending: 1}, true},
	} {
		if err := h.take(2, 4, c.msg); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Held("srv-1"); (err == nil) != c.known {
			t.Fatalf("after message %d the hold is known: %v; want %v", c.msg.seq, err == nil, c.known)
		}
	}
	if !heldBy(h, "srv-1") || !heldBy(h, "srv-2") {
		t.Fatal("the reading did not apply its events")
	}
	// The newest phase aged out of the stream: the last pending message is the end.
	h.forget()
	if err := h.take(3, 9, phaseMsg{body: phaseEvent(t, "m1", "vm1", phaseLanded, "srv-1"), seq: 5}); err != nil {
		t.Fatal(err)
	}
	if !heldBy(h, "srv-1") {
		t.Fatal("the last pending message did not end the reading")
	}
}

// heldBy reports whether a known hold holds providerID.
func heldBy(h *MigrationHold, providerID string) bool {
	ok, err := h.Held(providerID)
	return ok && err == nil
}

// A scan gives no Job to a machine under migration and goes on with the next machine; while
// the hold is not known the run fails its reconcile and starts nothing, but still records the
// Jobs that ended.
func TestScanSkipsAMachineUnderMigration(t *testing.T) {
	withProvider := func(u *unstructured.Unstructured, providerID string) *unstructured.Unstructured {
		if err := unstructured.SetNestedField(u.Object, providerID, "status", "providerId"); err != nil {
			t.Fatal(err)
		}
		return u
	}
	objects := func() *world {
		return newWorld(t, nil, nodesPolicy("inventory"), withProvider(machineObject("cp-1", "22.04", false), "pack:srv-1"),
			withProvider(machineObject("cp-2", "22.04", false), "pack:srv-10"), runObject("r1"))
	}

	w := objects()
	w.runs.Settings.Migration = heldOn(t, "srv-1")
	run, _ := w.step("r1")
	cp1 := target(run, "cp-1")
	if cp1.Outcome != string(runresult.Refused) || cp1.Message != MessageMigrationInProgress || cp1.FinishedAt == nil || cp1.JobName != "" {
		t.Fatalf("the machine under migration: %+v", cp1)
	}
	if jobs := w.jobs(); len(jobs) != 1 || pinnedNode(jobs[0].Spec.Template.Spec) != "cp-2" || target(run, "cp-2").Outcome != "" {
		t.Fatalf("%d Jobs; the other machine %+v", len(jobs), target(run, "cp-2"))
	}

	w = objects()
	w.runs.Settings.Migration = &MigrationHold{}
	if _, err := w.runs.Reconcile(context.Background(), key("r1")); !errors.Is(err, ErrMigrationHoldNotSynced) {
		t.Fatalf("a hold not read yet: %v", err)
	}
	if run := readRun(t, w, "r1"); len(w.jobs()) != 0 || run.Status.Counts[string(runresult.Refused)] != 0 {
		t.Fatalf("a hold not read yet: %d Jobs, targets %+v", len(w.jobs()), run.Status.Targets)
	}
	w.runs.Settings.Migration.known(0, true)
	if run, _ := w.step("r1"); len(w.jobs()) != 1 || target(run, "cp-1").Outcome != "" {
		t.Fatalf("a read hold with no machine: %d Jobs, targets %+v", len(w.jobs()), run.Status.Targets)
	}

	// The Job of cp-1 ends while the hold is not known (a restarted controller): its result
	// is still recorded, and cp-2 still gets no Job.
	w.end("r1", "cp-1", "", map[string]string{"inventory": inventoryDone(t, "r1", "cp-1")})
	w.runs.Settings.Migration = &MigrationHold{}
	if _, err := w.runs.Reconcile(context.Background(), key("r1")); !errors.Is(err, ErrMigrationHoldNotSynced) {
		t.Fatalf("a hold not known with an ended Job: %v", err)
	}
	run = readRun(t, w, "r1")
	cp1, cp2 := target(run, "cp-1"), target(run, "cp-2")
	if cp1.Outcome != string(runresult.Succeeded) || cp1.FinishedAt == nil || len(cp1.Evidence) != 1 || cp1.Evidence[0] != "catalyst-infra/cp-1/r1/sbom.cdx.json" {
		t.Fatalf("the ended Job was not recorded: %+v", cp1)
	}
	if len(w.jobs()) != 1 || cp2.Outcome != "" || cp2.JobName != "" || run.Status.Phase != v1alpha1.RunRunning {
		t.Fatalf("a hold not known with an ended Job: %d Jobs, run %s, cp-2 %+v", len(w.jobs()), run.Status.Phase, cp2)
	}

	// A facts run and an enrol run go through the same start as a scan: each refuses its
	// machine under migration and gives it no Job.
	held := vmObject("vm-1", map[string]interface{}{"providerId": "pack:srv-1"})
	for _, c := range []struct {
		kind  string
		world func(*testing.T) *world
		run   string
	}{
		{v1alpha1.RunKindFacts, func(t *testing.T) *world { return factsWorld(t, nil, held.DeepCopy(), factsRun("f1")) }, "f1"},
		{v1alpha1.RunKindEnrol, func(t *testing.T) *world {
			ew, _ := enrolWorld(t, held.DeepCopy(), enrolRun("enrol-1", "vm-1"))
			return ew
		}, "enrol-1"},
	} {
		t.Run("a "+c.kind+" run", func(t *testing.T) {
			kw := c.world(t)
			kw.runs.Settings.Migration = heldOn(t, "srv-1")
			run := kw.startFacts(c.run)
			if vm := target(run, "vm-1"); vm.Outcome != string(runresult.Refused) || vm.Message != MessageMigrationInProgress || vm.JobName != "" || len(kw.jobs()) != 0 {
				t.Fatalf("the %s run gave the machine under migration %+v and %d Jobs", c.kind, vm, len(kw.jobs()))
			}
		})
	}
}

// A patch run gives no Job to a machine under migration.
func TestPatchSkipsAMachineUnderMigration(t *testing.T) {
	objects := append(patchObjects(nil), vmObject("vm1", map[string]interface{}{"os": map[string]interface{}{"family": "ubuntu", "version": "22.04"}, "providerId": "pack:srv-1"}),
		patchRun("p1", nil, nil))
	w := factsWorld(t, nil, objects...)
	w.runs.Settings.Migration = &MigrationHold{}
	if _, err := (&PatchRunReconciler{RunReconciler: w.runs}).Reconcile(context.Background(), key("p1")); !errors.Is(err, ErrMigrationHoldNotSynced) || len(w.jobs()) != 0 {
		t.Fatalf("a hold not read yet: %v, %d Jobs", err, len(w.jobs()))
	}

	w = factsWorld(t, nil, objects...)
	w.runs.Settings.Migration = heldOn(t, "srv-1")
	reconcileRun(t, w, ns, "p1")
	run := readRun(t, w, "p1")
	if len(run.Status.Targets) != 1 || run.Status.Targets[0].Outcome != string(runresult.Refused) || run.Status.Targets[0].Message != MessageMigrationInProgress || len(w.jobs()) != 0 {
		t.Fatalf("the run is %s with %+v and %d Jobs", run.Status.Phase, run.Status.Targets, len(w.jobs()))
	}

	t.Run("a refused machine costs no other its turn", func(t *testing.T) {
		// maxParallel is 1 and vm1 is picked first: refused, it holds no slot, so vm2 gets its
		// Job in the same reconcile.
		w := factsWorld(t, nil, append(patchObjects(nil, "vm2"), heldVM(), patchRun("p2", nil, nil))...)
		w.runs.Settings.Migration = heldOn(t, "srv-1")
		reconcileRun(t, w, ns, "p2")
		run := readRun(t, w, "p2")
		vm1, vm2 := target(run, "vm1"), target(run, "vm2")
		if vm1.Outcome != string(runresult.Refused) || vm1.Message != MessageMigrationInProgress || vm2.JobName == "" || vm2.Outcome != "" || len(w.jobs()) != 1 {
			t.Fatalf("vm1 %+v, vm2 %+v, %d Jobs", vm1, vm2, len(w.jobs()))
		}
	})

	// A held target is left out of the ring's success percentage: it neither passes nor fails
	// the ring, and the status says how many were held.
	status := map[string]interface{}{"cycle": "c1", "currentRing": "r1", "lastRunName": "r1-run"}
	t.Run("a held machine is not counted", func(t *testing.T) {
		run := patchRun("r1-run", map[string]interface{}{"ring": "r1"}, map[string]interface{}{"phase": v1alpha1.RunPartiallyFailed, "targets": []interface{}{
			map[string]interface{}{"machine": ns + "/vm1", "outcome": string(runresult.Refused), "message": MessageMigrationInProgress},
			map[string]interface{}{"machine": ns + "/vm2", "outcome": string(runresult.Succeeded)},
		}})
		w := factsWorld(t, nil, append(patchObjects(map[string]interface{}{"status": status}), run)...)
		p := reconcilePolicy(t, w, ns, "monthly")
		c := meta.FindStatusCondition(p.Status.Conditions, ConditionStalled)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonRingPassed || !strings.Contains(c.Message, "1 held under migration ("+MessageMigrationInProgress+"), not counted") {
			t.Fatalf("the ring with one held and one patched machine: %+v", c)
		}
		w.now = t0.Add(90 * time.Minute)
		reconcilePolicy(t, w, ns, "monthly")
		if rings := ringsOf(runsIn(t, w, ns)); !rings["r2"] {
			t.Fatalf("ring r2 did not start after the soak: runs of rings %v", rings)
		}
	})

	// Every machine of the ring is under migration: the ring waits, no soak and no next ring,
	// and runs again at the window's next opening; a cancelled run still ends the cycle.
	allHeld := func(t *testing.T) *world {
		w := factsWorld(t, nil, append(patchObjects(map[string]interface{}{"status": status}), heldVM(), patchRun("r1-run", map[string]interface{}{"ring": "r1"}, nil))...)
		w.runs.Settings.Migration = heldOn(t, "srv-1")
		for i := 0; i < 3 && !patchFinal(readRun(t, w, "r1-run").Status.Phase); i++ {
			reconcileRun(t, w, ns, "r1-run")
		}
		if run := readRun(t, w, "r1-run"); !patchFinal(run.Status.Phase) || heldTargets(run.Status.Targets) != 1 || len(run.Status.Targets) != 1 {
			t.Fatalf("the run of the held ring is %s with %+v", run.Status.Phase, run.Status.Targets)
		}
		return w
	}
	t.Run("a ring whose every machine is held waits", func(t *testing.T) {
		w := allHeld(t)
		for _, clock := range []time.Time{t0, t0.Add(90 * time.Minute)} {
			w.now = clock
			p := reconcilePolicy(t, w, ns, "monthly")
			c := meta.FindStatusCondition(p.Status.Conditions, ConditionStalled)
			runs := runsIn(t, w, ns)
			if c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonRingHeld || p.Status.CurrentRing != "r1" || p.Status.RingFinishedAt != nil || len(runs) != 1 {
				t.Fatalf("at %s: %+v, ring %q, %d runs", clock.Format(time.Kitchen), c, p.Status.CurrentRing, len(runs))
			}
		}
		w.now = t0.Add(23*time.Hour + 30*time.Minute)
		reconcilePolicy(t, w, ns, "monthly")
		runs := runsIn(t, w, ns)
		if rings := ringsOf(runs); len(runs) != 2 || rings["r2"] || !rings["r1"] {
			t.Fatalf("at the next opening: %d runs of rings %v", len(runs), rings)
		}
	})
	t.Run("a cancelled run of a held ring ends the cycle", func(t *testing.T) {
		run := patchRun("r1-run", map[string]interface{}{"ring": "r1"}, map[string]interface{}{"phase": v1alpha1.RunCancelled, "targets": []interface{}{
			map[string]interface{}{"machine": ns + "/vm1", "outcome": string(runresult.Refused), "message": MessageMigrationInProgress},
		}})
		w := factsWorld(t, nil, append(patchObjects(map[string]interface{}{"status": status}), run)...)
		p := reconcilePolicy(t, w, ns, "monthly")
		if c := meta.FindStatusCondition(p.Status.Conditions, ConditionStalled); c == nil || c.Reason != ReasonRunCancelled || p.Status.CurrentRing != "" {
			t.Fatalf("a cancelled held ring: %+v, ring %q", c, p.Status.CurrentRing)
		}
	})
}

// heldVM is virtual machine vm1 on server srv-1, whose operating system is known.
func heldVM() *unstructured.Unstructured {
	return vmObject("vm1", map[string]interface{}{"os": map[string]interface{}{"family": "ubuntu", "version": "22.04"}, "providerId": "pack:srv-1"})
}

// ringsOf reports the rings the runs patch.
func ringsOf(runs []*v1alpha1.MachineRun) map[string]bool {
	out := map[string]bool{}
	for _, r := range runs {
		out[r.Spec.Ring] = true
	}
	return out
}

// A test run gives no Job and no network policy to a machine under migration.
func TestTestRunSkipsAMachineUnderMigration(t *testing.T) {
	objects := []*unstructured.Unstructured{nightly("UTC"), testScopeObject(nil, nil),
		vmObject("vm-1", map[string]interface{}{"os": map[string]interface{}{"family": "ubuntu", "version": "22.04"}, "providerId": "srv-1"}), testRun("t1", true)}
	fresh := func() *world {
		return testWorld(t, nil, objects[0].DeepCopy(), objects[1].DeepCopy(), objects[2].DeepCopy(), objects[3].DeepCopy())
	}
	w := fresh()
	w.runs.Settings.Migration = &MigrationHold{}
	if _, err := (&TestRunReconciler{RunReconciler: w.runs}).Reconcile(context.Background(), key("t1")); !errors.Is(err, ErrMigrationHoldNotSynced) || len(w.jobs()) != 0 || len(w.policyNames()) != 0 {
		t.Fatalf("a hold not read yet: %v, %d Jobs, policies %v", err, len(w.jobs()), w.policyNames())
	}

	w = fresh()
	w.runs.Settings.Migration = heldOn(t, "srv-1")
	w.testStep("t1")
	run := readRun(t, w, "t1")
	if len(run.Status.Targets) != 1 || run.Status.Targets[0].Outcome != string(runresult.Refused) || run.Status.Targets[0].Message != MessageMigrationInProgress || !testFinal(run.Status.Phase) {
		t.Fatalf("the run is %s with %+v", run.Status.Phase, run.Status.Targets)
	}
	if len(w.jobs()) != 0 || len(w.policyNames()) != 0 {
		t.Errorf("a machine under migration got %d Jobs and the policies %v", len(w.jobs()), w.policyNames())
	}

	t.Run("a refused machine costs no other its turn", func(t *testing.T) {
		// A test run starts every waiting target in one pass: the held vm-1 is refused and
		// vm-2 gets its Job in the same reconcile.
		w := testWorld(t, nil, objects[0].DeepCopy(), objects[1].DeepCopy(), objects[2].DeepCopy(), osMachine("vm-2"),
			testRun("t2", true, ns+"/vm-1", ns+"/vm-2"))
		w.runs.Settings.Migration = heldOn(t, "srv-1")
		w.testStep("t2")
		run := readRun(t, w, "t2")
		vm1, vm2 := target(run, "vm-1"), target(run, "vm-2")
		if vm1.Outcome != string(runresult.Refused) || vm1.Message != MessageMigrationInProgress || vm2.JobName == "" || vm2.Outcome != "" || len(w.jobs()) != 1 {
			t.Fatalf("vm-1 %+v, vm-2 %+v, %d Jobs", vm1, vm2, len(w.jobs()))
		}
	})
}

// logbook keeps the lines a logger wrote; next waits for the next one that has every part.
type logbook struct {
	mu      sync.Mutex
	lines   []string
	read    int
	changed chan struct{}
}

func (b *logbook) write(prefix, args string) {
	b.mu.Lock()
	b.lines = append(b.lines, prefix+" "+args)
	b.mu.Unlock()
	select {
	case b.changed <- struct{}{}:
	default:
	}
}

func (b *logbook) next(t *testing.T, parts ...string) {
	t.Helper()
	limit := time.After(30 * time.Second)
	for {
		b.mu.Lock()
		for ; b.read < len(b.lines); b.read++ {
			line, all := b.lines[b.read], true
			for _, p := range parts {
				all = all && strings.Contains(line, p)
			}
			if all {
				b.read++
				b.mu.Unlock()
				return
			}
		}
		lines := strings.Join(b.lines, "\n")
		b.mu.Unlock()
		select {
		case <-b.changed:
		case <-limit:
			t.Fatalf("no line with %q within 30 s; the log:\n%s", parts, lines)
		}
	}
}

// jetStreamServer runs nats-server v2.10.16 (the server of the chart, built once with go
// install) with JetStream in a folder of the test, and returns its URL and the functions that
// kill it and start it again on the same port and folder. A start returns once the server
// logged "Server is ready".
func jetStreamServer(t *testing.T) (string, func(), func()) {
	t.Helper()
	bin := filepath.Join(os.TempDir(), "machine-ops-nats-server-2.10.16", "nats-server")
	if _, err := os.Stat(bin); err != nil {
		cmd := exec.Command("go", "install", "github.com/nats-io/nats-server/v2@v2.10.16")
		cmd.Dir, cmd.Env = os.TempDir(), append(os.Environ(), "GOBIN="+filepath.Dir(bin), "GOFLAGS=", "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go install nats-server: %v\n%s", err, out)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url, port := "nats://"+l.Addr().String(), fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	store := t.TempDir()
	var srv *exec.Cmd
	start := func() {
		srv = &exec.Cmd{Path: bin, Args: []string{bin, "-a", "127.0.0.1", "-p", port, "-js", "-sd", store}}
		logs, err := srv.StderrPipe()
		if err != nil || srv.Start() != nil {
			t.Fatal("cannot start nats-server")
		}
		ready := make(chan struct{})
		go func() {
			for s := bufio.NewScanner(logs); s.Scan(); {
				if strings.HasSuffix(s.Text(), "Server is ready") {
					close(ready)
				}
			}
		}()
		select {
		case <-ready:
		case <-time.After(10 * time.Second):
			t.Fatal("nats-server did not listen within 10 s")
		}
	}
	kill := func() { _ = srv.Process.Kill(); _ = srv.Wait() }
	start()
	t.Cleanup(func() { kill() })
	return url, kill, start
}

// publishOn creates stream CATALYST_ORG on the server at url if it is not there and publishes
// the bodies on the subject.
func publishOn(t *testing.T, url, subject string, bodies ...[]byte) {
	t.Helper()
	ctx := context.Background()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{Name: natsbus.StreamCatalystOrg, Subjects: []string{"catalyst.>"}, Storage: jetstream.FileStorage}); err != nil {
		t.Fatal(err)
	}
	for _, body := range bodies {
		if _, err := js.Publish(ctx, subject, body); err != nil {
			t.Fatal(err)
		}
	}
}

// startHold runs the hold until the end of the test, logging into book, and fails the test
// if the hold does not end, without an error, within 30 s of the end. The hooks set the hold's
// test hooks before it starts.
func startHold(t *testing.T, url string, book *logbook, hooks ...func(*MigrationHold)) *MigrationHold {
	t.Helper()
	h := &MigrationHold{URL: url, Log: funcr.New(book.write, funcr.Options{Verbosity: 1}), Retry: 10 * time.Millisecond}
	for _, hook := range hooks {
		hook(h)
	}
	reading, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Start(reading) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the hold ended with %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("the hold did not end within 30 s of its context")
		}
	})
	return h
}

// The hold reads stream CATALYST_ORG from its first event, follows the new ones, forgets
// everything when the connection is lost, and reads the stream again once the server is back.
func TestMigrationHoldReadsTheStream(t *testing.T) {
	url, kill, start := jetStreamServer(t)
	publish := func(bodies ...[]byte) { t.Helper(); publishOn(t, url, MigrationSubject, bodies...) }
	other, _ := natsbus.NewCloudEvent("catalyst.migration.plan_changed.v1", "vm-migration", "acme", map[string]interface{}{"migration": "m1"})
	otherBody, _ := json.Marshal(other)
	publish(phaseEvent(t, "m1", "vm-a", phaseLanded, "srv-a"), phaseEvent(t, "m1", "vm-b", phaseLanded, "srv-b"),
		phaseEvent(t, "m1", "vm-b", "Accepted", ""), otherBody)

	book := &logbook{changed: make(chan struct{}, 1)}
	h := startHold(t, url, book)
	held := func(providerID string) bool {
		t.Helper()
		ok, err := h.Held(providerID)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	book.next(t, "an event of a migration phase is skipped")
	book.next(t, "the migration phases are read", `"held"=1`)
	if !held("pack:srv-a") || held("pack:srv-b") {
		t.Fatalf("after the stream: srv-a held %v, srv-b held %v", held("pack:srv-a"), held("pack:srv-b"))
	}

	publish(phaseEvent(t, "m2", "vm-c", phaseLanded, "srv-c"), phaseEvent(t, "m1", "vm-a", "Accepted", ""))
	book.next(t, "a migration phase is read", `"sequence"=6`)
	if held("pack:srv-a") || !held("pack:srv-c") {
		t.Fatalf("after the new events: srv-a held %v, srv-c held %v", held("pack:srv-a"), held("pack:srv-c"))
	}

	kill()
	book.next(t, "reading the migration phases; no Job starts until they are read again")
	if _, err := h.Held("pack:srv-c"); !errors.Is(err, ErrMigrationHoldNotSynced) {
		t.Fatalf("with the server gone: %v", err)
	}

	start()
	book.next(t, "the migration phases are read", `"held"=1`)
	if held("pack:srv-a") || !held("pack:srv-c") {
		t.Fatalf("after the server is back: srv-a held %v, srv-c held %v", held("pack:srv-a"), held("pack:srv-c"))
	}
}

// A stream that holds no migration phase is read at once: no machine is held.
func TestMigrationHoldReadsAStreamWithoutAPhase(t *testing.T) {
	url, _, _ := jetStreamServer(t)
	other, _ := natsbus.NewCloudEvent("catalyst.migration.plan_changed.v1", "vm-migration", "acme", map[string]interface{}{"migration": "m1"})
	otherBody, _ := json.Marshal(other)
	publishOn(t, url, "catalyst.migration.plan_changed.v1", otherBody)
	book := &logbook{changed: make(chan struct{}, 1)}
	h := startHold(t, url, book)
	book.next(t, "the migration phases are read", `"held"=0`)
	if held, err := h.Held("pack:srv-1"); held || err != nil {
		t.Fatalf("srv-1 held %v, %v", held, err)
	}

	t.Run("the newest phase ages out before it is delivered", func(t *testing.T) {
		// The only phase is looked up, then leaves the stream before the consumer delivers it:
		// no delivery marks the hold known, so the next look finds the subject empty and does.
		url, _, _ := jetStreamServer(t)
		publishOn(t, url, MigrationSubject, phaseEvent(t, "m1", "vm-a", phaseLanded, "srv-a"))
		tick := make(chan time.Time, 1)
		tick <- time.Time{}
		book := &logbook{changed: make(chan struct{}, 1)}
		h := startHold(t, url, book, func(h *MigrationHold) {
			h.recheck = func() <-chan time.Time { return tick }
			h.lookedUp = func(newest uint64) {
				if newest != 0 {
					ageOut(t, url, newest)
				}
			}
		})
		book.next(t, "the migration phases are read", `"held"=0`)
		if held, err := h.Held("pack:srv-a"); held || err != nil {
			t.Fatalf("srv-a held %v, %v", held, err)
		}
	})
}

// ageOut removes message seq from stream CATALYST_ORG, as the stream's retention does. It runs
// on the hold's goroutine, so it reports with Error.
func ageOut(t *testing.T, url string, seq uint64) {
	nc, err := nats.Connect(url)
	if err != nil {
		t.Error(err)
		return
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Error(err)
		return
	}
	stream, err := js.Stream(context.Background(), natsbus.StreamCatalystOrg)
	if err != nil {
		t.Error(err)
		return
	}
	if err := stream.DeleteMsg(context.Background(), seq); err != nil {
		t.Error(err)
	}
}

// Only the subject of the phases is read: a phase event under another subject holds nothing.
func TestMigrationHoldReadsOnlyItsSubject(t *testing.T) {
	url, _, _ := jetStreamServer(t)
	publishOn(t, url, "catalyst.migration.plan_changed.v1", phaseEvent(t, "m1", "vm-a", phaseLanded, "srv-a"))
	publishOn(t, url, MigrationSubject, phaseEvent(t, "m1", "vm-b", phaseLanded, "srv-b"))
	book := &logbook{changed: make(chan struct{}, 1)}
	h := startHold(t, url, book)
	book.next(t, "the migration phases are read", `"held"=1`)
	if a, err := h.Held("pack:srv-a"); a || err != nil {
		t.Fatalf("srv-a held %v, %v", a, err)
	}
	if b, err := h.Held("pack:srv-b"); !b || err != nil {
		t.Fatalf("srv-b held %v, %v", b, err)
	}
}

// The data of the event the migration product publishes is the one the hold reads. The product
// is another Go module and its events package is internal, so the test cannot import it: it
// parses the product's events.go and takes the field names from the json tags of PhaseData.
func TestMigrationHoldReadsTheEventOfTheMigrationProduct(t *testing.T) {
	path := filepath.Join("..", "..", "..", "..", "..", "..", "..", "products", "vm-migration", "internal", "events", "events.go")
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	product := map[string]string{} // the json name of each field of PhaseData, by its Go name
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.TypeSpec)
		if !ok || spec.Name.Name != "PhaseData" {
			return true
		}
		fields, ok := spec.Type.(*ast.StructType)
		if !ok {
			t.Fatalf("PhaseData in %s is no struct", path)
		}
		for _, f := range fields.Fields.List {
			if f.Tag == nil {
				continue
			}
			tag, err := strconv.Unquote(f.Tag.Value)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range f.Names {
				product[name.Name] = jsonName(reflect.StructTag(tag))
			}
		}
		return false
	})
	if len(product) == 0 {
		t.Fatalf("no PhaseData with json tags in %s", path)
	}
	want := phaseChange{Migration: "app-tier-1-run1", VMID: "vm-4711", To: phaseLanded, ServerID: "srv-0f3a"}
	data := map[string]string{}
	v := reflect.ValueOf(want)
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		if name, ok := product[f.Name]; !ok || name != jsonName(f.Tag) {
			t.Fatalf("field %s is %q in the hold and %q in PhaseData of the migration product", f.Name, jsonName(f.Tag), name)
		}
		data[product[f.Name]] = v.Field(i).String()
	}
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	var p phaseChange
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatal(err)
	}
	if p != want {
		t.Fatalf("read %+v from %s", p, body)
	}
}

// jsonName is the name a json tag gives its field.
func jsonName(tag reflect.StructTag) string {
	name, _, _ := strings.Cut(tag.Get("json"), ",")
	return name
}
