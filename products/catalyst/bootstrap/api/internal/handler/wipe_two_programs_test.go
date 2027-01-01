// wipe_two_programs_test.go: two programs on the same records never remove one
// installation at the same time (SOV-738). Each Handler here has a store of its
// own on one folder, as two replicas have.
package handler

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/removal"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

func inAMinute(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(60 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within a minute: %s", what)
		}
	}
}

// gate holds a wipe until open is called, at the latest when the test ends: a
// test that fails never leaves one standing.
func gate(t *testing.T) (opened <-chan struct{}, open func()) {
	ch := make(chan struct{})
	open = sync.OnceFunc(func() { close(ch) })
	t.Cleanup(open)
	return ch, open
}

// heldAs is the deployment as h holds it now, nil when it holds none.
func heldAs(h *Handler, id string) *Deployment {
	v, _ := h.deployments.Load(id)
	dep, _ := v.(*Deployment)
	return dep
}

func wipeErrorOf(dep *Deployment) string {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	return dep.Error
}

// wipedOnDisk says whether the record of id in dir is the one a wipe leaves that
// ended well.
func wipedOnDisk(t *testing.T, dir, id string) bool {
	t.Helper()
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.Load(id)
	return err == nil && rec.Status == "wiped"
}

func withParentsAccess(dep *Deployment) {
	dep.Request.Credentials, dep.Request.CredentialsByProvider = nil, nil
}

// Two programs start on a record whose wipe an earlier one broke off, while a
// third one still holds the removal.
func TestWipeOfTwoPrograms_ExactlyOneGoesOnAfterTheRemovalWasGivenBack(t *testing.T) {
	twoCloudFiles(t, parentsAccessToBoth)
	const id = "dep-two-programs"
	storeDir := wipeOfRestartedDuring(t, id, s5A, withParentsAccess)
	st, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	giveBack, err := removal.Lock(st, id)
	if err != nil {
		t.Fatal(err)
	}
	giveBack = sync.OnceFunc(giveBack)
	t.Cleanup(giveBack)
	one, _, _ := restarted(t, storeDir, id)
	two, _, _ := restarted(t, storeDir, id)
	var running atomic.Int32
	reached := make(chan struct{}, 2)
	released, release := gate(t)
	s5During(s5B, func() { running.Add(1); reached <- struct{}{}; <-released })
	StartRestored(one)
	StartRestored(two)

	for _, h := range []*Handler{one, two} {
		inAMinute(t, "each program says for what it waits", func() bool {
			return strings.HasPrefix(wipeErrorOf(heldAs(h, id)), "the wipe waits: ")
		})
	}
	time.Sleep(200 * time.Millisecond) // long enough for a program that does not wait
	if n := running.Load(); n != 0 {
		t.Fatalf("%d programs went on while another one removes the installation", n)
	}
	giveBack()
	select {
	case <-reached:
	case <-time.After(60 * time.Second):
		t.Fatal("no program went on with the wipe")
	}
	time.Sleep(200 * time.Millisecond)
	if n := running.Load(); n != 1 {
		t.Fatalf("%d programs remove the installation at the same time", n)
	}
	rec, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(eventText(rec.Events), "the wipe goes on; before that, the wipe waits: ") {
		t.Errorf("the record does not say that the wipe waited: %+v", rec.Events)
	}
	waiting := 0
	for _, h := range []*Handler{one, two} {
		if w := callWipeDeployment(h, id, "", `{}`); w.Code != http.StatusConflict {
			t.Errorf("a request during the wipe answered %d: %s", w.Code, w.Body)
		}
		if strings.HasPrefix(wipeErrorOf(heldAs(h, id)), "the wipe waits: ") {
			waiting++
		}
	}
	if waiting != 1 {
		t.Errorf("%d programs wait, want the other one", waiting)
	}
	release()
	inAMinute(t, "the record says wiped", func() bool { return wipedOnDisk(t, storeDir, id) })
	for _, h := range []*Handler{one, two} {
		inAMinute(t, "each program knows that the wipe ended", func() bool {
			dep := heldAs(h, id)
			dep.mu.Lock()
			defer dep.mu.Unlock()
			return dep.Status == "wiped" && !dep.wipeInFlight
		})
	}
	if got, want := s5Providers(s5Calls("wipe")), []string{s5B, s5A}; !reflect.DeepEqual(got, want) {
		t.Errorf("wiped %v, want %v", got, want)
	}
}

func eventText(events []provisioner.Event) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString(ev.Message + "\n")
	}
	return b.String()
}

// While one program wipes, the other one refuses a wipe, a delete and a
// clean-up; after the wipe failed it reads the record again and wipes.
func TestWipeOfAnotherProgram_IsLeftAlone(t *testing.T) {
	twoCloudFiles(t, parentsAccessToBoth)
	s5Reset(s5B)
	const id = "dep-of-another-program"
	dir, root := storeDirForBackgroundWriters(t), storeDirForBackgroundWriters(t)
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	s5Seed(t, filepath.Join(root, id), `{"a":1}`)
	s5Seed(t, filepath.Join(root, id+"~r1"), `{"b":1}`)
	program := func() *Handler {
		st, err := store.New(dir)
		if err != nil {
			t.Fatal(err)
		}
		return NewWithStore(silentLogger(), &fakePDM{}, st)
	}
	one := program()
	dep := s5Dep(id, true)
	withParentsAccess(dep)
	dep.Status = "failed"
	one.deployments.Store(id, dep)
	one.persistDeployment(dep)
	two := program()

	reached := make(chan struct{})
	released, release := gate(t)
	s5During(s5B, func() { close(reached); <-released })
	if w := callWipeDeployment(one, id, "", `{}`); w.Code != http.StatusAccepted {
		t.Fatalf("the wipe answered %d: %s", w.Code, w.Body)
	}
	<-reached
	if w := callWipeDeployment(two, id, "", `{}`); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "wipe already in progress") {
		t.Errorf("a wipe of the other program answered %d: %s", w.Code, w.Body)
	}
	if w := deleteAnswer(two, id); w.Code != http.StatusConflict {
		t.Errorf("a delete at the other program answered %d: %s", w.Code, w.Body)
	}
	if err := reapNow(two, id, "failed-too-long", root); err == nil {
		t.Error("the other program's clean-up removed the record of a running wipe")
	}
	two.persistDeployment(heldAs(two, id)) // an old copy
	release()
	waitForWipeDone(t, dep, 60*time.Second)

	s5Reset()
	if w := callWipeDeployment(two, id, "", `{}`); w.Code != http.StatusConflict {
		t.Errorf("a wipe from an old copy of the record answered %d: %s", w.Code, w.Body)
	}
	now := heldAs(two, id)
	if text := wipeErrorOf(now); !strings.HasPrefix(text, wipeNotComplete) {
		t.Fatalf("the other program did not read what the wipe left: %q", text)
	}
	if w := callWipeDeployment(two, id, "", `{}`); w.Code != http.StatusAccepted {
		t.Fatalf("the second request answered %d: %s", w.Code, w.Body)
	}
	waitForWipeDone(t, now, 60*time.Second)
	if got, want := s5Providers(s5Calls("wipe")), []string{s5B, s5A}; !reflect.DeepEqual(got, want) {
		t.Errorf("wiped %v, want %v", got, want)
	}
	inAMinute(t, "the record says wiped", func() bool { return wipedOnDisk(t, dir, id) })
	one.persistDeployment(dep) // the first program still has its copy, a failed wipe
	if !wipedOnDisk(t, dir, id) {
		t.Error("an old copy was written over the wiped record")
	}
}

// Another program holds the removal and has not written the record yet: what this one knows of it is not saved,
// and a removal of its own that is asked again takes nothing away before the other one ended.
func TestSave_LeavesARecordToTheProgramThatRemovesIt(t *testing.T) {
	const id = "dep-being-removed"
	dir := storeDirForBackgroundWriters(t)
	var stores [2]*store.Store
	for i := range stores {
		st, err := store.New(dir)
		if err != nil {
			t.Fatal(err)
		}
		stores[i] = st
	}
	h := NewWithStore(silentLogger(), &fakePDM{}, stores[0])
	dep := s5Dep(id, true)
	dep.Status = "failed"
	h.deployments.Store(id, dep)
	if err := saveDeployment(h, dep); err != nil {
		t.Fatal(err)
	}
	release, err := removal.Lock(stores[1], id)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveDeployment(h, dep); !errors.Is(err, removal.ErrRuns) {
		t.Errorf("saved over a removal of another program: %v", err)
	}
	if err := finishRemoval(h, id)(); !errors.Is(err, removal.ErrRuns) {
		t.Errorf("removed beside a removal of another program: %v", err)
	}
	if _, err := stores[1].Load(id); err != nil {
		t.Errorf("the record of a running removal is gone: %v", err)
	}
	release()
	if err := saveDeployment(h, dep); err != nil {
		t.Errorf("not saved after that removal: %v", err)
	}
	if err := finishRemoval(h, id)(); err != nil {
		t.Errorf("not removed after that removal: %v", err)
	}
	if _, err := stores[1].Load(id); err == nil {
		t.Error("the record stays after its removal")
	}
}

// The timed clean-up, with the leave to destroy, meets a failed deployment whose
// wipe was ordered, and the record of the Sovereign it runs on.
func TestJanitor_LeavesADeploymentToItsOwnWipe(t *testing.T) {
	const own = "own.example.com"
	for _, c := range []struct {
		name   string
		alive  bool
		change func(*Deployment)
	}{
		{"an ordered wipe, servers left", true, func(dep *Deployment) { dep.wipeOrder = &store.WipeOrder{TakenUp: 1} }},
		{"an ordered wipe, no server left", false, func(dep *Deployment) { dep.wipeOrder = &store.WipeOrder{} }},
		{"its own Sovereign, servers left", true, func(dep *Deployment) { dep.Request.SovereignFQDN = "Own.example.com" }},
		{"its own Sovereign, no server seen", false, func(dep *Deployment) { dep.Request.SovereignFQDN = own }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "true")
			f := makeFailedReapFixture(t, "f00dfeed00000738", "failed")
			t.Setenv("SOVEREIGN_FQDN", own)
			c.change(heldAs(f.h, f.id))
			alive, destroyed := c.alive, 0
			f.h.janitorFailedInfraProbe = func(context.Context, *Deployment, string) (bool, error) { return alive, nil }
			f.h.janitorFailedDestroy = func(context.Context, *Deployment, string) error {
				destroyed++
				alive = false
				return nil
			}
			f.runPass()
			if destroyed != 0 {
				t.Error("the clean-up destroyed it")
			}
			if !f.recordPresent() || !f.tofuStatePresent(t) || !f.kubeconfigsPresent(t) {
				t.Error("the clean-up removed its record or its files")
			}
			if err := reapNow(f.h, f.id, "failed-too-long", f.work); err == nil {
				t.Error("it was reaped")
			}
		})
	}
}

// A start takes up only a wipe that was running: not one that ended as failed and
// keeps its order, not that of its own Sovereign, not one whose name is taken.
func TestStart_DoesNotTakeUpEveryOrderedWipe(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		saved        func(*store.Record)
		before       func(t *testing.T, id string)
		beside       bool
	}{
		{name: "the wipe ended as failed", saved: func(rec *store.Record) { rec.Status, rec.Error = "failed", "wipe not complete: before" }, reason: "wipe not complete: before"},
		{name: "its own Sovereign", before: func(t *testing.T, id string) { t.Setenv("SOVEREIGN_FQDN", id+".omani.works") }, reason: "never wipes itself"},
		{name: "the name is taken", beside: true, reason: "is also that of deployment the-other"},
	} {
		t.Run(c.name, func(t *testing.T) {
			twoCloudFiles(t, parentsAccessToBoth)
			const id = "dep-not-taken-up"
			storeDir := wipeOfRestartedDuring(t, id, s5A, withParentsAccess)
			if c.saved != nil {
				st, err := store.New(storeDir)
				if err != nil {
					t.Fatal(err)
				}
				rec, err := st.Load(id)
				if err != nil || rec.WipeOrder == nil {
					t.Fatalf("no ordered wipe to change: %v", err)
				}
				c.saved(&rec)
				if err := st.Save(rec); err != nil {
					t.Fatal(err)
				}
			}
			h, dep, _ := restarted(t, storeDir, id)
			if c.before != nil {
				c.before(t, id)
			}
			if c.beside {
				h.deployments.Store("the-other", &Deployment{ID: "the-other", Status: "ready", Request: dep.Request})
			}
			StartRestored(h)
			inAMinute(t, "the wipe has ended", func() bool {
				dep.mu.Lock()
				defer dep.mu.Unlock()
				return dep.Status == "failed" && !dep.wipeInFlight
			})
			if text := wipeErrorOf(dep); !strings.Contains(text, c.reason) {
				t.Errorf("the reason does not say %q: %s", c.reason, text)
			}
			if got := s5Calls("wipe"); len(got) != 0 {
				t.Errorf("the start wiped %v", s5Providers(got))
			}
			if _, err := os.Stat(filepath.Join(os.Getenv("CATALYST_TOFU_WORKDIR"), id, "terraform.tfstate")); err != nil {
				t.Errorf("the work folder is gone: %v", err)
			}
		})
	}
}
