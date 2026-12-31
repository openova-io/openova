package audit

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// refuser is a Publisher that refuses while down is set, and always refuses
// the ids in never.
type refuser struct {
	mu    sync.Mutex
	down  bool
	never map[string]bool
	sent  []string
	tries int
}

func (p *refuser) Publish(_ context.Context, ev Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tries++
	if p.down || p.never[ev.ID] {
		return errors.New("refused")
	}
	p.sent = append(p.sent, ev.ID)
	return nil
}

// gauge is the value that /metrics serves.
func gauge(t *testing.T) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == "catalyst_audit_records_waiting" {
			return f.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatal("the metric catalyst_audit_records_waiting is not served")
	return 0
}

func event(id string) Event { return Event{ID: id, AuditType: AuditTypeRBACGrantCreated} }

func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestAConfirmedEventLeavesNoFile(t *testing.T) {
	dir, pub := filepath.Join(t.TempDir(), "made"), &refuser{}
	b := NewBus(BusConfig{Publisher: pub, OutboxDir: dir})
	b.Publish(context.Background(), event("a/../b")) // an id cannot leave the folder
	if got := files(t, dir); len(got) != 0 || b.Waiting() != 0 || len(pub.sent) != 1 {
		t.Errorf("files %v, waiting %d, sent %v", got, b.Waiting(), pub.sent)
	}
}

func TestARefusedEventWaitsAndIsCounted(t *testing.T) {
	dir, pub := t.TempDir(), &refuser{down: true}
	b := NewBus(BusConfig{Publisher: pub, OutboxDir: dir})
	b.Publish(context.Background(), event("a"))
	b.Publish(context.Background(), event("b"))
	if pub.tries != 1 {
		t.Errorf("%d tries: an event behind a waiting one must not wait for the stream", pub.tries)
	}
	if got := gauge(t); got != 2 || b.Waiting() != 2 || len(files(t, dir)) != 2 {
		t.Errorf("gauge %v, waiting %d, files %v", got, b.Waiting(), files(t, dir))
	}
	// One refused event holds up no other one.
	pub.down, pub.never = false, map[string]bool{"a": true}
	if err := b.sendWaiting(context.Background()); err == nil || !strings.Contains(err.Error(), "event a") {
		t.Errorf("the refusal is not returned: %v", err)
	}
	if got := gauge(t); got != 1 || len(pub.sent) != 1 || pub.sent[0] != "b" {
		t.Errorf("gauge %v, sent %v", got, pub.sent)
	}
	pub.never = nil
	if err := b.sendWaiting(context.Background()); err != nil || gauge(t) != 0 || len(files(t, dir)) != 0 {
		t.Errorf("err %v, gauge %v, files %v", err, gauge(t), files(t, dir))
	}
}

func TestTheSenderIsWokenByARefusal(t *testing.T) {
	pub := &refuser{never: map[string]bool{}}
	b := NewBus(BusConfig{Publisher: pub, OutboxDir: t.TempDir()})
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { b.RunSender(ctx); close(ended) }()
	pub.mu.Lock()
	pub.down = true
	pub.mu.Unlock()
	b.Publish(ctx, event("a"))
	pub.mu.Lock()
	pub.down = false
	pub.mu.Unlock()
	for deadline := time.Now().Add(20 * time.Second); b.Waiting() > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the event still waits")
		}
	}
	cancel()
	<-ended
	NewBus(BusConfig{}).RunSender(context.Background()) // returns at once
}

func TestAnUnusableFolderHoldsTheEventInMemory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outbox")
	if err := os.WriteFile(dir, nil, 0o600); err != nil { // a file where the folder belongs
		t.Fatal(err)
	}
	var logged bytes.Buffer
	pub := &refuser{down: true}
	b := NewBus(BusConfig{Publisher: pub, OutboxDir: dir, Log: slog.New(slog.NewJSONHandler(&logged, nil))})
	b.Publish(context.Background(), event("a"))
	if b.Waiting() != 1 || gauge(t) != 2 || !strings.Contains(logged.String(), "cannot be stored") {
		t.Fatalf("waiting %d, gauge %v (the event and the folder), log %s", b.Waiting(), gauge(t), logged.String())
	}
	// The folder returns: the next pass writes the event.
	if err := errors.Join(os.Remove(dir), os.Mkdir(dir, 0o700)); err != nil {
		t.Fatal(err)
	}
	_ = b.sendWaiting(context.Background())
	if got := files(t, dir); len(got) != 1 || got[0] != "a.json" {
		t.Errorf("files %v", got)
	}
}

func TestAnUnendedWriteIsReadWhenItIsWholeAndCountedWhenItIsNot(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"whole.json.part": `{"id":"whole","auditType":"rbac-grant-created"}`,
		"torn.json.part":  `{"id":"torn","aud`,
		"other.txt":       "not ours",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pub := &refuser{}
	b := NewBus(BusConfig{Publisher: pub, OutboxDir: dir})
	if got := gauge(t); got != 2 || b.Waiting() != 1 {
		t.Errorf("gauge %v, waiting %d, want 2 and 1", got, b.Waiting())
	}
	if err := b.sendWaiting(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := files(t, dir); len(pub.sent) != 1 || strings.Join(got, " ") != "other.txt torn.json.part" || gauge(t) != 1 {
		t.Errorf("sent %v, files %v, gauge %v", pub.sent, got, gauge(t))
	}
}

// The reader sees an event once, also when the stream holds it twice or
// holds it while it still waits.
func TestLoadListsAnEventOnce(t *testing.T) {
	b := NewBus(BusConfig{Publisher: &refuser{down: true}, OutboxDir: t.TempDir()})
	b.outbox.keep(event("a"))
	b.outbox.keep(event("b"))
	if n := b.Load([]Event{event("a"), event("a")}); n != 2 {
		t.Errorf("Load appended %d events, want 2", n)
	}
	if got := b.List("", nil, 10); len(got) != 2 {
		t.Errorf("the listing holds %+v", got)
	}
}
