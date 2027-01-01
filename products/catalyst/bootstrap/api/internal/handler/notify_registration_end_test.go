package handler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// calls gives "METHOD /path" of every request the stub got, in order.
func (s *noticeStub) calls() string {
	var out []string
	for _, r := range s.requests() {
		out = append(out, r.method+" "+r.path)
	}
	return strings.Join(out, ", ")
}

// endOfRecord names the ways a record ends beside the wipe.
var endOfRecord = map[string]func(t *testing.T, h *Handler, id string){
	"record-only delete": func(t *testing.T, h *Handler, id string) {
		val, _ := h.deployments.Load(id)
		dep := val.(*Deployment)
		dep.mu.Lock()
		dep.Status = "failed"
		dep.mu.Unlock()
		w := httptest.NewRecorder()
		routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/"+id, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("delete: %d %s", w.Code, w.Body)
		}
	},
	"reap": func(t *testing.T, h *Handler, id string) {
		if err := reapNow(h, id, "test", t.TempDir()); err != nil {
			t.Fatal(err)
		}
	},
	"release with an own mail service": func(t *testing.T, h *Handler, id string) {
		releaseWith(t, h, id, lifecycle.MailServiceOwn)
	},
}

// watchEnded waits until the watch that the PUT started has read its
// kubeconfig and ended; without the file, which goes with the record, it would
// go on looking for it.
func watchEnded(h *Handler) { h.phase1WatchWG.Wait() }

func releaseWith(t *testing.T, h *Handler, id, mailService string) {
	t.Helper()
	val, _ := h.deployments.Load(id)
	dep := val.(*Deployment)
	dep.mu.Lock()
	rec := dep.toRecord()
	dep.mu.Unlock()
	rec.Custody.MailService = mailService
	if err := Custody(h).Release(id, lifecycle.Tombstone(rec, time.Now(), 7, relLineage)); err != nil {
		t.Fatal(err)
	}
	// The strike writes the record after the removal: not into a folder the test has removed.
	t.Cleanup(func() {
		waitForNotify(t, "the caller is struck", func() bool {
			rec, err := h.store.Load(id)
			return err == nil && !slices.Contains(rec.Custody.Owed(), store.RemoveCaller)
		})
	})
}

// TestRegistrationEndsWithTheRecord: whichever way the record goes, the
// registration at the notification service goes with it.
func TestRegistrationEndsWithTheRecord(t *testing.T) {
	for name, end := range endOfRecord {
		t.Run(name, func(t *testing.T) {
			stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
			h, _, id, bearer := makePutFixture(t, "phase1-watching")
			withNotifySeams(t, nil)
			putKubeconfigOK(t, h, id, bearer, "")
			waitForRegistrations(t)

			watchEnded(h)
			end(t, h, id)
			want := "PUT /v1/callers/" + id + ", DELETE /v1/callers/" + id
			waitForNotify(t, want, func() bool { return stub.calls() == want })
		})
	}
}

// TestLateRegistrationWritesNothing: the keys of the child are still being
// read when its record ends. The registration that has them afterwards does
// not write, also not where the release left the older one in place.
func TestLateRegistrationWritesNothing(t *testing.T) {
	ends := map[string]func(t *testing.T, h *Handler, id string){
		"release that stays with the parent": func(t *testing.T, h *Handler, id string) {
			releaseWith(t, h, id, lifecycle.MailServiceParent)
		},
	}
	for name, end := range endOfRecord {
		ends[name] = end
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
			h, _, id, bearer := makePutFixture(t, "phase1-watching")
			reading, goOn := make(chan struct{}, 10), make(chan struct{})
			withNotifySeams(t, func(path string) ([]byte, error) {
				reading <- struct{}{}
				select {
				case <-goOn:
				case <-time.After(20 * time.Second):
				}
				return keyDocument(path), nil
			})
			putKubeconfigOK(t, h, id, bearer, "")
			<-reading

			watchEnded(h)
			end(t, h, id)
			want := ""
			if endOfRecord[name] != nil {
				want = "DELETE /v1/callers/" + id
			}
			waitForNotify(t, "the removal", func() bool { return stub.calls() == want })
			close(goOn)
			waitForRegistrations(t)
			if got := stub.calls(); got != want {
				t.Errorf("calls %q, want %q", got, want)
			}
		})
	}
}

// TestRemovalWaitsForTheRegistrationUnderWay: the service has the registration
// and has not answered when the record goes. The removal comes after it: before
// it, the registration could be written last.
func TestRemovalWaitsForTheRegistrationUnderWay(t *testing.T) {
	hold := make(chan struct{})
	stub := startNoticeStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			select {
			case <-hold:
			case <-time.After(10 * time.Second):
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	h, _, id, bearer := makePutFixture(t, "phase1-watching")
	withNotifySeams(t, nil)
	put, del := "PUT /v1/callers/"+id, "DELETE /v1/callers/"+id
	putKubeconfigOK(t, h, id, bearer, "")
	waitForNotify(t, "the registration", func() bool { return stub.calls() == put })

	watchEnded(h)
	endOfRecord["record-only delete"](t, h, id)
	time.Sleep(100 * time.Millisecond)
	if got := stub.calls(); got != put {
		t.Errorf("calls before the registration is answered: %q, want %q", got, put)
	}
	close(hold)
	waitForNotify(t, "the removal", func() bool { return stub.calls() == put+", "+del })
	waitForRegistrations(t)
}

// TestReleaseEndsOrKeepsTheRegistration: the choice of the mail service that
// comes with the release decides (ADR-0044 N9), and the tombstone holds it.
func TestReleaseEndsOrKeepsTheRegistration(t *testing.T) {
	for _, c := range []struct {
		name, query, choice string
		code                int
		removed             bool
	}{
		{"own", "?mailService=own", "own", http.StatusOK, true},
		{"parent", "?mailService=parent", "parent", http.StatusOK, false},
		{"not told", "", "", http.StatusOK, false},
		{"unknown", "?mailService=other", "", http.StatusBadRequest, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
			withNotifySeams(t, nil)
			f := newRelFixture(t)
			got := call(f.router(), http.MethodPost, "/api/v1/handover/finalise/"+relID+c.query, f.send(t), releaseBody(7))
			if got.Code != c.code {
				t.Fatalf("release: status %d: %s", got.Code, got.Body)
			}
			if c.removed {
				waitForNotify(t, "the removal", func() bool { return stub.calls() == "DELETE /v1/callers/"+relID })
				waitForNotify(t, "the note is struck", noteStruck(t, f))
			} else {
				time.Sleep(100 * time.Millisecond)
				if calls := stub.calls(); calls != "" {
					t.Errorf("the registration was touched: %q", calls)
				}
			}
			rec, err := f.st.Load(relID)
			if err != nil {
				t.Fatal(err)
			}
			if c.code != http.StatusOK {
				if lifecycle.IsTombstone(rec) {
					t.Error("a refused release made the record a tombstone")
				}
				if _, err := os.Stat(f.files[0]); err != nil {
					t.Errorf("a refused release removed a file: %v", err)
				}
				return
			}
			if !lifecycle.IsTombstone(rec) || rec.Custody.MailService != c.choice {
				t.Errorf("tombstone %v with the choice %q, want %q", lifecycle.IsTombstone(rec), rec.Custody.MailService, c.choice)
			}
			told := !strings.Contains(f.logs.String(), "did not say which mail service")
			if told != (c.choice != "") {
				t.Errorf("the log says the choice is missing: %v", !told)
			}
		})
	}
}
