package handler

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/retrycall"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// olderRecord is the stored record of an installation with one region that an
// older release created: it has no retryCalls and no field added since.
const olderRecord = `{"id":"dep-older","status":"ready","startedAt":"2026-09-01T10:00:00Z","finishedAt":"2026-09-01T10:40:00Z",
"request":{"orgName":"Example","orgEmail":"owner@t99.omani.works","sovereignFQDN":"t99.omani.works","provider":"huawei","region":"region-a","workerCount":3},
"result":{"sovereignFQDN":"t99.omani.works","handoverFiredAt":"2026-09-01T10:41:00Z"}}`

// safeLog is a log a test reads while the engine writes it.
type safeLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *safeLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}
func (l *safeLog) count(words string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.buf.String(), words)
}

// olderInstallation is a parent, and the store it uses, that started with olderRecord.
func olderInstallation(t *testing.T) (*Handler, *store.Store, *Deployment, *safeLog) {
	t.Helper()
	t.Setenv("SOVEREIGN_FQDN", "") // this engine is the parent
	t.Setenv("CATALYST_OTECH_FQDN", "t99.omani.works")
	t.Setenv("CATALYST_HANDOVER_EXPORT_BUDGET_SECONDS", "1")
	t.Setenv("CATALYST_HANDOVER_EXPORT_MAX_BACKOFF_SECONDS", "1")
	dir := t.TempDir()
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dep-older.json"), []byte(olderRecord), 0o600); err != nil {
		t.Fatal(err)
	}
	log := &safeLog{}
	parent := NewWithStore(slog.New(slog.NewTextHandler(log, nil)), &fakePDM{}, st)
	val, ok := parent.deployments.Load("dep-older")
	if !ok {
		t.Fatal("the parent did not load the older record")
	}
	return parent, st, val.(*Deployment), log
}

func retryAStep(parent *Handler, dep *Deployment) {
	RecordRetryCall(parent, dep, "", retrycall.RouteRepublishDNS, "DNS records of t99.omani.works", httptest.NewRequest(http.MethodPost, "/", nil))
}

// TestRetryCalls_OlderInstallationTakesThem: the call for an installation of an
// older release with one region succeeds when its Sovereign can take it.
func TestRetryCalls_OlderInstallationTakesThem(t *testing.T) {
	parent, st, dep, _ := olderInstallation(t)
	child := NewWithPDM(silentLogger(), &fakePDM{})
	childSt := retryCallStore(t, child)
	importRecord(t, child, mustLoad(t, st, dep.ID), "") // the hand-over, before lists existed
	var down atomic.Bool
	sovereignStub(t, child, &down)

	retryAStep(parent, dep)
	waitForRetryCalls(t, "the parent to save the confirmation", func() bool { return mustLoad(t, st, dep.ID).RetryCallsSent == 1 })
	if got, _ := reloadedRetryCalls(t, childSt, dep.ID); len(got) != 1 {
		t.Fatalf("the Sovereign saved %+v, want the one call", got)
	}
}

// TestRetryCalls_ARefusingSovereignEndsTheSending: a Sovereign that answers with
// an error of its own gets one budget of attempts, then the parent stops and
// its log gives the Sovereign's reason; the next retry call sends the list again.
func TestRetryCalls_ARefusingSovereignEndsTheSending(t *testing.T) {
	parent, st, dep, log := olderInstallation(t)
	child := NewWithPDM(silentLogger(), &fakePDM{})
	dir := filepath.Join(t.TempDir(), "gone")
	broken, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil { // the Sovereign cannot save a record
		t.Fatal(err)
	}
	child.store = broken
	var down atomic.Bool
	posts := sovereignStub(t, child, &down)

	const ended = "the Sovereign does not take them"
	retryAStep(parent, dep)
	waitForRetryCalls(t, "the end of the sending", func() bool { return log.count(ended) == 1 })
	if log.count("status=500 reason=\"save-failed: ") != 1 {
		t.Fatalf("the log does not give the Sovereign's reason:\n%s", log.buf.String())
	}
	n := posts(dep.ID)
	time.Sleep(2500 * time.Millisecond) // more than two budgets
	if again := posts(dep.ID); again != n {
		t.Fatalf("the parent went on sending after the refusal: %d posts, then %d", n, again)
	}
	if sent := mustLoad(t, st, dep.ID).RetryCallsSent; sent != 0 {
		t.Fatalf("the parent counts %d refused calls as confirmed", sent)
	}

	retryCallStore(t, child) // repaired
	retryAStep(parent, dep)
	waitForRetryCalls(t, "both calls to be confirmed", func() bool { return mustLoad(t, st, dep.ID).RetryCallsSent == 2 })
}
