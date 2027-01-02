package handler

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const (
	envStopStore = "TEST_REMOVAL_STORE"
	envStopAt    = "TEST_REMOVAL_STOP"
	envStopHow   = "TEST_REMOVAL_HOW"
	stopExit     = 42
)

// removals of a child, the wipe left out: that one has its own destroy to finish.
var childRemovals = map[string]func(h *Handler, id string) error{
	"delete": func(h *Handler, id string) error {
		routerForDelete(h).ServeHTTP(httptest.NewRecorder(), adminRequest(http.MethodDelete, "/api/v1/deployments/"+id, nil))
		return nil
	},
	"reap": func(h *Handler, id string) error { return reapNow(h, id, "test", os.Getenv("TEST_REMOVAL_TOFU")) },
}

// twoChildren lays the records and the files of child1 and child2 down and gives the two folders.
// Their Phase-1 watch has ended, without Flux: a restart resumes no watch for them and links no regions.
func twoChildren(t *testing.T) (records, kubeconfigs string) {
	t.Helper()
	records, kubeconfigs = storeDirForBackgroundWriters(t), t.TempDir()
	t.Setenv("SOVEREIGN_FQDN", parentFQDN)
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", kubeconfigs)
	st, err := store.New(records)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"child1", "child2"} {
		dep := recordOf(id, id+".pool.example.test")
		ended := time.Now()
		dep.Status, dep.FinishedAt, dep.Request.SovereignDomainMode = "failed", ended, "pool"
		dep.Result = &provisioner.Result{Phase1FinishedAt: &ended, Phase1Outcome: helmwatch.OutcomeFluxCRDsAbsent}
		if err := st.Save(dep.toRecord()); err != nil {
			t.Fatal(err)
		}
		for _, name := range childFiles(id) {
			body := validKubeconfigYAML
			if strings.HasSuffix(name, ".log") {
				body = "first boot"
			}
			if err := os.WriteFile(filepath.Join(kubeconfigs, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return records, kubeconfigs
}

func childFiles(id string) []string {
	return []string{id + ".yaml", id + "-region-b-1.yaml", id + "-region-b-1.peer", id + "-region-b-1.nodeip", id + "-cloudinit.log"}
}

func apiOver(t *testing.T, records, kubeconfigs string, log *slog.Logger, client *fakePDM) *Handler {
	t.Helper()
	st, err := store.New(records)
	if err != nil {
		t.Fatal(err)
	}
	return NewWithStoreAndKubeconfigsDir(log, client, st, kubeconfigs)
}

func namesUnder(t *testing.T, dir string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// onlyChild2IsLeft: nothing of child1 but its first-boot log, and everything of child2.
func onlyChild2IsLeft(t *testing.T, h *Handler, records, kubeconfigs string) {
	t.Helper()
	sameSet(t, "files", namesUnder(t, kubeconfigs), append(childFiles("child2"), "child1-cloudinit.log"))
	var recs []string
	for _, n := range namesUnder(t, records) {
		if strings.HasSuffix(n, ".json") {
			recs = append(recs, n)
		}
	}
	sameSet(t, "records", recs, []string{"child2.json"})
	sameSet(t, "notes", namesUnder(t, filepath.Join(records, "removals")), nil)
	if _, held := h.deployments.Load("child1"); held {
		t.Error("child1 is still held")
	}
	if got := childDeployments(h); !slices.Contains(got, "child2") {
		t.Errorf("children: %v", got)
	}
}

// block puts a folder that is not empty in place of a file: also root cannot remove it as a file.
func block(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "full"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func unblock(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

// TestAStoppedRemovalIsFinished ends the process in the middle of a removal, at
// each step, starts the program again on the same folders and finds the right
// gone, nothing of the child left and the other child untouched.
func TestAStoppedRemovalIsFinished(t *testing.T) {
	type step struct {
		at      string
		blocked func(records, kubeconfigs string) string // what cannot be removed at that step
	}
	steps := map[string]step{
		"the service does not answer": {at: "right"},
		"a file is left": {at: "files", blocked: func(_, kubeconfigs string) string {
			return filepath.Join(kubeconfigs, "child1-region-b-1.yaml")
		}},
		"the record is left": {at: "record", blocked: func(records, _ string) string { return filepath.Join(records, "child1.json") }},
		"before the files":   {at: "pool"},
	}
	for how := range childRemovals {
		for name, s := range steps {
			if how == "reap" && s.at == "pool" {
				continue // the janitor gives no pool name back
			}
			t.Run(how+", "+name, func(t *testing.T) {
				var status atomic.Int32
				status.Store(http.StatusInternalServerError)
				stub := startNoticeStub(t, func(_ int, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(int(status.Load())) })
				records, kubeconfigs := twoChildren(t)
				record, err := os.ReadFile(filepath.Join(records, "child1.json")) //nolint:gosec // a file of the test folder
				if err != nil {
					t.Fatal(err)
				}
				blocked := ""
				if s.blocked != nil && s.at == "files" {
					blocked = s.blocked(records, kubeconfigs)
					block(t, blocked)
				}
				t.Setenv(envStopStore, records)
				t.Setenv(envStopAt, s.at)
				t.Setenv(envStopHow, how)
				t.Setenv("TEST_REMOVAL_TOFU", t.TempDir())
				out, err := exec.Command(os.Args[0], "-test.run=^TestStopsInARemoval$", "-test.timeout=60s").CombinedOutput() //nolint:gosec // this test program itself
				if code := exitCode(err); code != stopExit {
					t.Fatalf("the first process ended with %d (%v), not at the step:\n%s", code, err, out)
				}
				if blocked != "" {
					unblock(t, blocked)
				}
				if s.at == "record" { // the first process had it blocked in place of the file
					unblock(t, s.blocked(records, kubeconfigs))
					if err := os.WriteFile(s.blocked(records, kubeconfigs), record, 0o600); err != nil {
						t.Fatal(err)
					}
				}

				before := len(stub.requests())
				status.Store(http.StatusNoContent)
				withNotifySeams(t, nil)
				h := apiOver(t, records, kubeconfigs, silentLogger(), &fakePDM{})
				if s.at != "right" && !slices.Contains(childDeployments(h), "child1") {
					t.Error("after the restart the child is not known as a child, its clusters would count as the parent's")
				}
				StartNotificationCallers(h)
				waitForRegistrations(t)

				var calls []string
				for _, r := range stub.requests()[before:] {
					calls = append(calls, r.method+" "+r.path)
				}
				sameSet(t, "calls after the restart", calls, []string{"DELETE /v1/callers/child1", "PUT /v1/callers/child2"})
				onlyChild2IsLeft(t, h, records, kubeconfigs)
			})
		}
	}
}

func chiRequest(method, id string) *http.Request {
	params := chi.NewRouteContext()
	params.URLParams.Add("id", id)
	r := adminRequest(method, "/", nil)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, params))
}

func exitCode(err error) int {
	if ended, ok := err.(*exec.ExitError); ok { //nolint:errorlint // Run returns it unwrapped
		return ended.ExitCode()
	}
	return 0
}

// TestStopsInARemoval is the first process of TestAStoppedRemovalIsFinished.
func TestStopsInARemoval(t *testing.T) {
	records, at := os.Getenv(envStopStore), os.Getenv(envStopAt)
	if records == "" {
		t.Skip("runs only as the process that TestAStoppedRemovalIsFinished stops")
	}
	withNotifySeams(t, nil)
	stop := func() { os.Exit(stopExit) }
	lines := map[string][]string{
		"files":  {"delete-deployment: kubeconfig delete failed", "[JANITOR] reap step failed"},
		"record": {"delete-deployment: store delete failed", "[JANITOR] reap step failed"},
	}[at]
	pool := &fakePDM{}
	if at == "pool" {
		pool.release = func(context.Context, string, string) error { stop(); return nil }
	}
	h := apiOver(t, records, os.Getenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR"), slog.New(stopsAt{slog.NewTextHandler(io.Discard, nil), lines, stop}), pool)
	if at == "record" {
		block(t, filepath.Join(records, "child1.json"))
	}
	if err := childRemovals[os.Getenv(envStopHow)](h, "child1"); err != nil {
		t.Fatal(err)
	}
	if at == "right" {
		stop()
	}
}

type stopsAt struct {
	slog.Handler
	lines []string
	stop  func()
}

func (s stopsAt) Handle(_ context.Context, r slog.Record) error {
	if slices.Contains(s.lines, r.Message) {
		s.stop()
	}
	return nil
}

// TestARemovalThatFailsGoesOn: while a file cannot be removed the answer is no
// success, the child stays a child and gets no right back; the parent then
// finishes by itself, or a second request does.
func TestARemovalThatFailsGoesOn(t *testing.T) {
	for name, again := range map[string]bool{"by itself": false, "by a second request": true} {
		t.Run(name, func(t *testing.T) {
			stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
			records, kubeconfigs := twoChildren(t)
			withNotifySeams(t, nil)
			if again {
				notifycallers.RetryDelay = func(int) time.Duration { return time.Minute }
			}
			var tries atomic.Int32
			h := apiOver(t, records, kubeconfigs, slog.New(onLog{slog.NewTextHandler(io.Discard, nil),
				"delete-deployment: kubeconfig delete failed", func() { tries.Add(1) }}), &fakePDM{})
			blocked := filepath.Join(kubeconfigs, "child1-region-b-1.yaml")
			block(t, blocked)

			w := httptest.NewRecorder()
			routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/child1", nil))
			if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), `"storeDeleted":true`) {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			if _, err := h.store.Load("child1"); err != nil {
				t.Errorf("the record went before the files: %v", err)
			}
			if !slices.Contains(childDeployments(h), "child1") {
				t.Error("the child's clusters count as the parent's own")
			}
			if w := registerCaller(h, "child1", true); w.Code != http.StatusConflict {
				t.Errorf("a child whose removal has begun is registered: %d %s", w.Code, w.Body)
			}
			for what, call := range map[string]http.HandlerFunc{"a kubeconfig is taken": h.PutKubeconfig, "the retry starts": h.RetryPhase} {
				w := httptest.NewRecorder()
				call(w, chiRequest(http.MethodPut, "child1"))
				if w.Code != http.StatusNotFound {
					t.Errorf("%s for a child whose removal has begun: %d %s", what, w.Code, w.Body)
				}
			}
			waitForNotify(t, "the parent's own second try", func() bool { return tries.Load() > 1 })
			unblock(t, blocked)
			if again { // the parent's third try is a minute off, or was first: 404
				w := httptest.NewRecorder()
				routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/child1", nil))
				if w.Code != http.StatusOK && w.Code != http.StatusNotFound {
					t.Errorf("the second request: %d %s", w.Code, w.Body)
				}
			}
			waitForRegistrations(t)
			for _, r := range stub.requests() {
				if r.method != http.MethodDelete || r.path != "/v1/callers/child1" {
					t.Errorf("called %s %s", r.method, r.path)
				}
			}
			if len(stub.requests()) == 0 {
				t.Error("the right was not taken away")
			}
			onlyChild2IsLeft(t, h, records, kubeconfigs)
		})
	}
}

// TestARemovalThatCannotBeNotedRemovesNothing: without the note an interruption would leave the right for ever.
func TestARemovalThatCannotBeNotedRemovesNothing(t *testing.T) {
	stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
	records, kubeconfigs := twoChildren(t)
	withNotifySeams(t, nil)
	h := apiOver(t, records, kubeconfigs, silentLogger(), &fakePDM{})
	if err := os.WriteFile(filepath.Join(records, "removals"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/child1", nil))
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "nothing was deleted") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if err := reapNow(h, "child1", "test", t.TempDir()); err == nil {
		t.Error("the janitor reaped it")
	}
	sameSet(t, "files", namesUnder(t, kubeconfigs), append(childFiles("child1"), childFiles("child2")...))
	if _, err := h.store.Load("child1"); err != nil {
		t.Error(err)
	}
	if n := len(stub.requests()); n != 0 {
		t.Errorf("%d calls", n)
	}
}

// TestAWipeThatStoppedBeforeTheRightEndsIt: the mark of the wipe is saved
// before the right is taken; a restart in between takes it and registers the
// child, whose kubeconfig is still there, never again.
func TestAWipeThatStoppedBeforeTheRightEndsIt(t *testing.T) {
	stub := startNoticeStub(t, noticeAnswer(http.StatusNoContent, ""))
	records, kubeconfigs := twoChildren(t)
	st, err := store.New(records)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.Load("child1")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rec.WipeAskedAt = &now
	if err := st.Save(rec); err != nil {
		t.Fatal(err)
	}
	withNotifySeams(t, nil)
	h := apiOver(t, records, kubeconfigs, silentLogger(), &fakePDM{})
	StartNotificationCallers(h)
	waitForRegistrations(t)
	sameSet(t, "calls", strings.Split(stub.calls(), ", "), []string{"DELETE /v1/callers/child1", "PUT /v1/callers/child2"})
	if w := registerCaller(h, "child1", true); w.Code != http.StatusConflict {
		t.Errorf("registered by hand after the wipe began: %d", w.Code)
	}
	if _, err := h.store.Load("child1"); err != nil {
		t.Errorf("an unfinished wipe needs its record: %v", err)
	}
}

// TestADeleteDuringAWipeIsRefused: the wipe needs the record, which names what it still has to destroy.
func TestADeleteDuringAWipeIsRefused(t *testing.T) {
	h := &Handler{log: silentLogger()}
	dep := newDepForDelete("busy", "wiping", "", nil)
	dep.wipeInFlight = true
	h.deployments.Store(dep.ID, dep)
	w := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/busy", nil))
	if w.Code != http.StatusConflict || !holdsRecord(h, dep) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// TestAPoolNameTakenAgainStays: the name of a removed child may belong to another one by now.
func TestAPoolNameTakenAgainStays(t *testing.T) {
	released := false
	h := NewWithPDM(silentLogger(), &fakePDM{release: func(context.Context, string, string) error { released = true; return nil }})
	for id, status := range map[string]string{"old": "failed", "new": "ready"} {
		h.deployments.Store(id, &Deployment{ID: id, Status: status,
			Request: provisioner.Request{SovereignFQDN: "one.pool.example.test", SovereignDomainMode: "pool"}})
	}
	w := httptest.NewRecorder()
	routerForDelete(h).ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/old", nil))
	if w.Code != http.StatusOK || released {
		t.Errorf("%d, released %t: %s", w.Code, released, w.Body)
	}
}
