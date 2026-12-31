package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// TestArchiveDelivery_RestartGoesOn (SOV-661): the installation cannot take the
// archive at the hand-over. The record says what is waited for; the parent that
// starts next sends the archive again without a hand, it is confirmed once, and
// no later start sends it again.
func TestArchiveDelivery_RestartGoesOn(t *testing.T) {
	const depID, fqdn = "0123456789abcdef", "t99.example.test"
	t.Setenv("SOVEREIGN_FQDN", "")
	t.Setenv("CATALYST_HANDOVER_EXPORT_BUDGET_SECONDS", "0.2")
	t.Setenv("CATALYST_HANDOVER_EXPORT_MAX_BACKOFF_SECONDS", "0.02")
	work := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", work)
	writeFile(t, filepath.Join(work, depID, "terraform.tfstate"), `{"version":4}`)
	st, err := store.New(storeDirForBackgroundWriters(t))
	if err != nil {
		t.Fatal(err)
	}

	var sealed atomic.Bool // the installation's store takes nothing yet
	var refused, taken atomic.Int32
	sealed.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/api/v1/handover/tofu-archive":
		case sealed.Load():
			refused.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"the store is sealed"}`))
		default:
			taken.Add(1)
		}
	}))
	t.Cleanup(srv.Close)
	client := &http.Client{Timeout: 5 * time.Second, Transport: newRoundTripperToServer(srv)}
	// saved waits for the record on disk to say what want asks.
	saved := func(want func(*store.ArchiveDelivery) bool) *store.ArchiveDelivery {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			rec, err := st.Load(depID)
			if err == nil && rec.Archive != nil && want(rec.Archive) {
				return rec.Archive
			}
			if time.Now().After(deadline) {
				t.Fatalf("the record says %+v (%v); %d sends refused, %d taken", rec.Archive, err, refused.Load(), taken.Load())
			}
		}
	}
	// stop ends a parent: it holds the record no longer and writes nothing.
	stop := func(h *Handler) {
		t.Helper()
		h.deployments.Delete(depID)
		h.loops.Wake(depID)
		sov340WaitStandingEmpty(t, h, depID)
	}
	// start is a parent over the same disk in the order of cmd/api: the signer
	// comes after the records are restored, and before their work begins.
	start := func() (*Handler, *Deployment) {
		h, _ := sov340Handler(t, t.TempDir())
		h.store = st
		h.restored.Hold()
		h.restoreFromStore()
		h.SetHandoverSigner(loadTestSigner(t))
		h.SetHandoverHTTPClient(client)
		StartRestored(h)
		return h, sov340Restored(t, h, depID)
	}

	first := NewWithPDM(silentLogger(), &fakePDM{})
	first.SetHandoverSigner(loadTestSigner(t))
	first.SetHandoverHTTPClient(client)
	first.store = st
	dep := &Deployment{
		ID: depID, Status: "ready", StartedAt: time.Now(),
		eventsCh: make(chan provisioner.Event, 256), done: make(chan struct{}),
		Request:    provisioner.Request{SovereignFQDN: fqdn},
		Result:     &provisioner.Result{SovereignFQDN: fqdn},
		OwnerEmail: "owner@example.test",
	}
	first.deployments.Store(depID, dep)
	first.fireHandover(dep)
	got := saved(func(d *store.ArchiveDelivery) bool { return d.Attempts > 0 })
	if got.Settled() || !strings.Contains(got.Waiting, "the store is sealed") || refused.Load() < 2 {
		t.Fatalf("after %d refused sends the record says %+v", refused.Load(), got)
	}
	if s, _ := dep.State()["archiveDelivery"].(*store.ArchiveDelivery); s == nil || s.Waiting != got.Waiting {
		t.Errorf("the status says %+v is waited for, the record %q", s, got.Waiting)
	}
	sov340WantStanding(t, first, depID, lifecycle.ArchiveLoopName)
	stop(first)

	sealed.Store(false)
	second, dep := start()
	got = saved((*store.ArchiveDelivery).Settled)
	if got.ConfirmedAt == nil || got.Waiting != "" || got.Attempts != 2 || taken.Load() != 1 {
		t.Errorf("after %d archives taken the record says %+v, want one, confirmed in the second round", taken.Load(), got)
	}
	if rec, _ := childRecordOf(dep); rec.Archive != nil {
		t.Error("the child is sent the parent's own state of the archive")
	}
	sov340WaitStandingEmpty(t, second, depID)
	stop(second)

	third, dep := start()
	if archiveDue(dep) {
		t.Error("a confirmed archive is due again after a restart")
	}
	sov340WaitStandingEmpty(t, third, depID)
	if n := taken.Load(); n != 1 {
		t.Errorf("the installation took the archive %d times, want once", n)
	}

	// A re-mint of the hand-over token asks for it again, on purpose.
	dep.archive.Owe()
	archiveLoop(third, dep).Run()
	if n := taken.Load(); n != 2 || !dep.archive.Settled() {
		t.Errorf("an archive owed again: %d taken, settled = %t", n, dep.archive.Settled())
	}
}

// TestArchiveDelivery_HandoverRecordsIt (SOV-661): the save that records the
// hand-over records the owed archive as well, so a parent that stops right
// after it goes on when it starts again.
func TestArchiveDelivery_HandoverRecordsIt(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	st, err := store.New(storeDirForBackgroundWriters(t))
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.SetHandoverSigner(loadTestSigner(t))
	h.store = st
	dep := &Deployment{
		ID: "0123456789abcdef", Status: "ready", StartedAt: time.Now(),
		eventsCh: make(chan provisioner.Event, 256), done: make(chan struct{}),
		Request:    provisioner.Request{SovereignFQDN: "t99.example.test"},
		Result:     &provisioner.Result{SovereignFQDN: "t99.example.test"},
		OwnerEmail: "owner@example.test",
	}
	h.deployments.Store(dep.ID, dep)
	// The loop of another life holds the name, so this one sends nothing.
	if _, ok := h.loops.Start(dep.ID, lifecycle.ArchiveLoopName); !ok {
		t.Fatal("the loop already stands")
	}
	h.fireHandover(dep)
	rec, err := st.Load(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Result == nil || rec.Result.HandoverCompletedAt == nil || rec.Archive == nil || rec.Archive.Settled() || rec.Archive.Waiting == "" {
		t.Errorf("the record of the hand-over says %+v, want an archive that is still owed", rec.Archive)
	}
}

// TestArchiveDelivery_DueEnds (SOV-661): what a restart takes up, and what ends
// the sending.
func TestArchiveDelivery_DueEnds(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		prep      func(t *testing.T, h *Handler, dep *Deployment)
		owed, due bool
	}{
		"handed over, nothing on record": {func(*testing.T, *Handler, *Deployment) {}, true, true},
		"owed":                           {func(_ *testing.T, _ *Handler, dep *Deployment) { dep.archive.Owe() }, true, true},
		"confirmed": {func(_ *testing.T, _ *Handler, dep *Deployment) {
			dep.archive.Set(&store.ArchiveDelivery{ConfirmedAt: &now})
		}, false, true},
		"not handed over":      {func(_ *testing.T, _ *Handler, dep *Deployment) { dep.Result.HandoverFiredAt = nil }, false, true},
		"a wipe was asked for": {func(_ *testing.T, _ *Handler, dep *Deployment) { dep.wipeAskedAt = &now }, true, false},
		"a wipe runs":          {func(_ *testing.T, _ *Handler, dep *Deployment) { dep.wipeInFlight = true }, true, false},
		"wiped":                {func(_ *testing.T, _ *Handler, dep *Deployment) { dep.Status = "wiped" }, true, false},
		"released":             {func(_ *testing.T, _ *Handler, dep *Deployment) { dep.Status = lifecycle.StatusReleased }, true, false},
		"the record is gone":   {func(_ *testing.T, h *Handler, dep *Deployment) { h.deployments.Delete(dep.ID) }, true, false},
		"no signer":            {func(_ *testing.T, h *Handler, _ *Deployment) { h.handoverSigner = nil }, true, false},
		"this is the installation itself": {func(t *testing.T, _ *Handler, dep *Deployment) {
			t.Setenv("SOVEREIGN_FQDN", dep.Request.SovereignFQDN)
		}, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", "")
			h, _ := sov340Handler(t, t.TempDir())
			h.SetHandoverSigner(loadTestSigner(t))
			dep := &Deployment{ID: "0123456789abcdef", Status: "ready", Request: provisioner.Request{SovereignFQDN: "t99.example.test"},
				Result: &provisioner.Result{SovereignFQDN: "t99.example.test", HandoverFiredAt: &now}}
			h.deployments.Store(dep.ID, dep)
			tc.prep(t, h, dep)
			if owed, due := archiveDue(dep), archiveLoop(h, dep).Due(); owed != tc.owed || due != tc.due {
				t.Errorf("owed = %t, due = %t, want %t and %t", owed, due, tc.owed, tc.due)
			}
		})
	}
}

// TestArchiveDelivery_UnconfirmedSendKeepsTheToken (SOV-661): the Sovereign
// holds the token of an earlier send that the parent has no confirmation of. The
// parent starts again and sends once more, and the Sovereign refuses it or is not
// reached. The token it holds still releases the parent.
func TestArchiveDelivery_UnconfirmedSendKeepsTheToken(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(w http.ResponseWriter)
		ends   bool // the answer is final: the loop ends by itself
	}{
		"it refuses its parent": {func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"released-from-parent"}`))
		}, true},
		"it is not reached": {func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", "")
			t.Setenv("CATALYST_HANDOVER_EXPORT_BUDGET_SECONDS", "0.1")
			t.Setenv("CATALYST_HANDOVER_EXPORT_MAX_BACKOFF_SECONDS", "0.02")
			f := newRelFixture(t)
			f.h.SetHandoverSigner(loadTestSigner(t))
			held := "the-token-an-earlier-parent-sent"
			f.dep.custody.ReleaseTokenHash = sha256Hex(held)

			// The child takes the next token, and its answer is lost.
			var token string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body tofuArchiveRequest
				_ = json.NewDecoder(r.Body).Decode(&body)
				token = body.ReleaseToken
				w.WriteHeader(http.StatusBadGateway)
			}))
			f.h.SetHandoverTargetURL(srv.URL)
			f.h.SetHandoverHTTPClient(srv.Client())
			for range 2 {
				if err := f.h.exportTofuArchiveToChild(relID, relFQDN); err == nil {
					t.Fatal("a lost answer counts as a confirmation")
				}
			}
			srv.Close()
			if n := len(f.dep.custody.UnconfirmedReleaseTokenHashes); n != 1 {
				t.Errorf("two rounds of one parent left %d hashes, want 1", n)
			}

			// The parent starts again: it knows the record alone.
			rec, err := f.st.Load(relID)
			if err != nil {
				t.Fatal(err)
			}
			again := fromRecord(rec)
			f.h.deployments.Store(relID, again)
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { tc.answer(w) }))
			t.Cleanup(srv.Close)
			f.h.SetHandoverTargetURL(srv.URL)
			f.h.SetHandoverHTTPClient(srv.Client())
			ended := make(chan struct{})
			go func() { archiveLoop(f.h, again).Run(); close(ended) }()
			t.Cleanup(func() { f.h.deployments.Delete(relID); f.h.loops.Wake(relID); <-ended })
			var got *store.ArchiveDelivery
			for deadline := time.Now().Add(15 * time.Second); got == nil; time.Sleep(5 * time.Millisecond) {
				if got = again.archive.Get(); got == nil && time.Now().After(deadline) {
					t.Fatal("no round of sending ended")
				}
			}
			if got.ConfirmedAt != nil || got.ReleasedFromParent != tc.ends || got.Settled() != tc.ends {
				t.Errorf("the record says %+v", got)
			}
			if tc.ends {
				<-ended
			}

			// Every token the child may hold is taken; one it never got is not.
			for _, hash := range []string{sha256Hex(held), sha256Hex(token)} {
				if !slices.Contains(again.custody.ReleaseTokenHashes(), hash) {
					t.Error("a token the Sovereign may hold is no longer valid")
				}
			}
			if child, _ := childRecordOf(again); len(child.Custody.ReleaseTokenHashes()) != 0 {
				t.Error("the record for the child holds hashes of its release tokens")
			}
			const path = "/api/v1/handover/finalise/" + relID
			if r := call(f.router(), http.MethodPost, path, "another-token", releaseBody(7)); r.Code != http.StatusUnauthorized {
				t.Errorf("another token: status %d, want 401", r.Code)
			}
			// The child repeats its call on a 5xx: a loop that still stands leaves
			// the first release not complete.
			var r *httptest.ResponseRecorder
			for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				r = call(f.router(), http.MethodPost, path, token, releaseBody(7))
				if r.Code < 500 || time.Now().After(deadline) {
					break
				}
			}
			if r.Code != http.StatusOK {
				t.Fatalf("the release call answers %d: %s", r.Code, r.Body)
			}
			if tomb, err := f.st.Load(relID); err != nil || !lifecycle.IsTombstone(tomb) || len(tomb.Custody.ReleaseTokenHashes()) != 0 {
				t.Errorf("after the release the record is no tombstone without a token (%v)", err)
			}
		})
	}
}

// TestArchiveDelivery_RefusedResendKeepsTheRelease (SOV-661): the smallest form
// of the fault. A parent that starts again sends to a Sovereign that refuses it;
// the token the Sovereign holds releases the parent afterwards.
func TestArchiveDelivery_RefusedResendKeepsTheRelease(t *testing.T) {
	f := newRelFixture(t)
	const held = "the-token-the-sovereign-holds"
	f.dep.custody.ReleaseTokenHash = sha256Hex(held)
	f.recv.status, f.recv.respBody = http.StatusUnauthorized, []byte(`{"error":"released-from-parent"}`)
	f.send(t)
	if f.recv.called != 1 {
		t.Fatalf("%d archives sent, want 1", f.recv.called)
	}
	if r := call(f.router(), http.MethodPost, "/api/v1/handover/finalise/"+relID, held, releaseBody(7)); r.Code != http.StatusOK {
		t.Fatalf("the release call answers %d, want 200: %s", r.Code, r.Body)
	}
}
