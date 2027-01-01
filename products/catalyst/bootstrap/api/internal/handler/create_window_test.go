// What another request does to a record while the create that made it waits, and
// a wipe taken up after a restart that meets a removal in another process.
package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/removal"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// The row of a create stands while its name is reserved. A delete takes it, and
// the create starts nothing; a retry or a wipe is refused, for nothing is made yet.
func TestCreate_StopsWhenItsRowWasTakenWhileTheNameIsReserved(t *testing.T) {
	for _, c := range []struct {
		name       string
		take       func(t *testing.T, h *Handler, id string) int // the other request
		nameTaken  bool
		takeCode   int
		createCode int
		built      bool // the clouds stand
		record     bool // the row and the record stand
		released   bool // the name went back
	}{
		{name: "nothing", createCode: http.StatusCreated, built: true, record: true},
		{name: "nothing, name taken", nameTaken: true, createCode: http.StatusConflict},
		{name: "delete", take: deleteCode, takeCode: http.StatusOK, createCode: http.StatusConflict, released: true},
		{name: "retry", take: retryCode, takeCode: http.StatusConflict, createCode: http.StatusCreated, built: true, record: true},
		{name: "retry, name taken", take: retryCode, nameTaken: true, takeCode: http.StatusConflict, createCode: http.StatusConflict},
		{name: "wipe", take: wipeCode, takeCode: http.StatusConflict, createCode: http.StatusCreated, built: true, record: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := newTwoCloudInstall(t)
			t.Setenv("DYNADOT_MANAGED_DOMAINS", "example.com")
			pdm.ResetManagedDomains()
			st, err := store.New(in.storeDir)
			if err != nil {
				t.Fatal(err)
			}
			fake := &fakePDM{}
			h := NewWithStore(silentLogger(), fake, st)
			var dep *Deployment
			releases := 0 // before the name was reserved
			fake.reserve = func(_ context.Context, pool, sub, by string) (*pdm.Reservation, error) {
				name := &pdm.Reservation{PoolDomain: pool, Subdomain: sub, ReservationToken: "x"}
				if dep != nil {
					return name, nil
				}
				dep = loaded(t, h, strings.TrimPrefix(by, "catalyst-api/deployment-"))
				if c.take != nil {
					if code := c.take(t, h, dep.ID); code != c.takeCode {
						t.Errorf("the other request answered %d, want %d", code, c.takeCode)
					}
				}
				if c.nameTaken {
					return nil, pdm.ErrConflict
				}
				releases = len(fake.snapshotReleases())
				return name, nil
			}
			body := strings.Replace(twoCloudCreate, `"sovereignDomainMode":"byo"`, `"sovereignDomainMode":"pool","sovereignPoolDomain":"example.com"`, 1)
			if w := create(h, body); w.Code != c.createCode {
				t.Errorf("the create answered %d %s, want %d", w.Code, w.Body, c.createCode)
			}
			if dep == nil {
				t.Fatal("no name was reserved")
			}
			retriesEnded(t, h)
			if applied := in.applied(t); (len(applied) > 0) != c.built || len(applied) > 2 {
				t.Errorf("clouds applied: %v; want built %v, each once", applied, c.built)
			}
			_, diskErr := st.Load(dep.ID)
			if c.record && (diskErr != nil || !holdsRecord(h, dep)) || !c.record && diskErr == nil {
				status, text := stateOf(dep)
				t.Errorf("record on disk: %v, row held %v; want %v; %s %s", diskErr, holdsRecord(h, dep), c.record, status, text)
			}
			if !c.built && in.vault.entry(dep.ID) != "" {
				t.Error("the store still holds the keys of a deployment that has ended")
			}
			if c.released && len(fake.snapshotReleases()) == releases {
				t.Error("the reserved name was not given back")
			}
		})
	}
}

func deleteCode(_ *testing.T, h *Handler, id string) int { return deleteAnswer(h, id).Code }

func retryCode(t *testing.T, h *Handler, id string) int {
	w, _ := postRetryPhase(t, h, id, "tofu-apply")
	return w.Code
}

func wipeCode(_ *testing.T, h *Handler, id string) int {
	return callWipeDeployment(h, id, "", `{}`).Code
}

// A delete judges the record, then waits for the keys' lock while a retry seals
// under it and fails again: the keys are the retry's, so the delete ends nothing.
func TestDelete_LeavesTheKeysOfARecordThatMovedSinceItWasJudged(t *testing.T) {
	h, dep, st, _, vault := sealedFailure(t, "0a1b2c3d4e5f6c04")
	held := &waitingVault{memVault: vault, in: make(chan struct{}), goOn: make(chan struct{})}
	provisioner.SetKeyVault(held)
	sealed := make(chan error, 1)
	go func() { sealed <- keepKeys(h, dep, dep.Request, true) }() // holds the keys' lock
	<-held.in

	// The delete holds the removal's file from after its judgement until its end.
	answer := make(chan *httptest.ResponseRecorder, 1)
	go func() { answer <- deleteAnswer(h, dep.ID) }()
	deadline := time.Now().Add(30 * time.Second)
	for ; ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(filepath.Join(st.Dir(), "."+dep.ID+".removal")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the delete never took the removal")
		}
	}
	dep.mu.Lock()
	dep.FinishedAt = time.Now()
	dep.mu.Unlock()
	close(held.goOn)
	if err := <-sealed; err != nil {
		t.Fatal(err)
	}
	if w := <-answer; w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), provisioner.ErrKeysInUse.Error()) {
		t.Errorf("the delete answered %d %s; want 409 and that the keys are in use", w.Code, w.Body)
	}
	if vault.entry(dep.ID) == "" || !dep.keys.Marked() || !holdsRecord(h, dep) {
		t.Errorf("entry %v, mark %v, held %v; want all kept", vault.entry(dep.ID) != "", dep.keys.Marked(), holdsRecord(h, dep))
	}
}

// waitingVault holds the first Seal until goOn is closed.
type waitingVault struct {
	*memVault
	in, goOn chan struct{}
}

func (v *waitingVault) Seal(ctx context.Context, id string, value []byte) error {
	close(v.in)
	<-v.goOn
	return v.memVault.Seal(ctx, id, value)
}

// While another process removes the record, a wipe taken up at the start
// destroys nothing and leaves the record as it was; after that it goes on.
func TestWipeTakenUpAfterARestart_RunsBesideNoOtherRemoval(t *testing.T) {
	s5Reset()
	t.Setenv("CATALYST_TOFU_WORKDIR", storeDirForBackgroundWriters(t))
	twoCloudFiles(t, nil)
	useVault(t, newMemVault())
	st, err := store.New(storeDirForBackgroundWriters(t))
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithStore(silentLogger(), &fakePDM{}, st)
	dep := s5Dep("0a1b2c3d4e5f6c05", true)
	dep.Status = "wiping"
	h.deployments.Store(dep.ID, dep)
	if err := keepKeys(h, dep, dep.Request, true); err != nil { // saves the record too
		t.Fatal(err)
	}
	release, err := removal.Lock(st, dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	goOnWithKeptKeys(h, dep, "")
	if status, _ := stateOf(dep); status != "wiping" || len(s5Calls("wipe")) != 0 {
		t.Errorf("beside another removal: status %q, clouds wiped %v; want wiping, none", status, s5Providers(s5Calls("wipe")))
	}
	release()
	// It goes on by itself, from what the other one left: the record as it is on disk.
	cur := dep
	for end := time.Now().Add(time.Minute); cur == dep || inFlight(cur); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the wipe did not go on")
		}
		if v, ok := h.deployments.Load(dep.ID); ok {
			cur = v.(*Deployment)
		}
	}
	if status, text := stateOf(cur); status != "wiped" || !slices.Equal(s5Providers(s5Calls("wipe")), []string{s5B, s5A}) {
		t.Errorf("alone: status %q, %q, clouds wiped %v; want wiped, both", status, text, s5Providers(s5Calls("wipe")))
	}
}

// inFlight reports whether the wipe of dep has still to begin or to end.
func inFlight(dep *Deployment) bool {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	return dep.wipeInFlight || dep.Status == "wiping"
}
