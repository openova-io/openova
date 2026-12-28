package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	recordSuffix = ".json"
	// partSuffix marks a record whose write did not end.
	partSuffix = ".part"

	// The sender's pause after a pass that left a record waiting: it
	// doubles from the first value up to the last one.
	senderFirstPause = 2 * time.Second
	senderLastPause  = time.Minute

	// senderPassLimit ends a pass this long after its first refusal. A
	// single record that the stream refuses holds up no other one, and a
	// stream that does not answer is not asked once per waiting record.
	senderPassLimit = 10 * time.Second
)

// errBehindOthers is the log line's error of an event that was kept without
// an attempt to send it, because earlier ones still wait.
var errBehindOthers = errors.New("kept: earlier records still wait for the stream")

// recordsWaiting is read by the alert AuditRecordWaiting
// (clusters/_template/sovereign-region/observability/audit-record-waiting.yaml).
var recordsWaiting = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "catalyst_audit_records_waiting",
	Help: "Audit records that the message stream has not confirmed yet; they are kept and sent again.",
})

// outbox holds each published event until the stream has confirmed it: one
// file per event, named by its id, so an event outlives the process. An
// event that cannot be written to the folder is held in memory and written
// at the sender's next pass. One process owns the folder.
type outbox struct {
	dir  string
	log  *slog.Logger
	wake chan struct{} // capacity 1: something waits

	mu         sync.Mutex
	waiting    []waitingEvent // oldest first
	unreadable int            // files of the folder that hold no event; the folder itself when the start could not read it
}

type waitingEvent struct {
	ev     Event
	stored bool // the folder holds it
}

// openOutbox reads the events that an earlier process left in dir. A folder
// that cannot be used is logged; the events are then held in memory.
func openOutbox(dir string, log *slog.Logger) *outbox {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	o := &outbox{dir: dir, log: log, wake: make(chan struct{}, 1)}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Error("audit: the folder of waiting records cannot be made", "dir", dir, "err", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Error("audit: the folder of waiting records cannot be read", "dir", dir, "err", err)
		o.unreadable++ // records may lie there unseen: the gauge says so until the next start
	}
	for _, e := range entries {
		part := strings.HasSuffix(e.Name(), partSuffix)
		if e.IsDir() || !part && !strings.HasSuffix(e.Name(), recordSuffix) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		raw, err := os.ReadFile(filepath.Clean(path))
		var ev Event
		if err == nil {
			err = json.Unmarshal(raw, &ev)
		}
		if err == nil && (ev.ID == "" || ev.AuditType == "") {
			err = errors.New("no id or no audit type")
		}
		if err != nil {
			// The file stays for a person to read, and the gauge counts it.
			log.Error("audit: a waiting record cannot be read", "file", path, "err", err)
			o.unreadable++
			continue
		}
		if part { // whole after all: only its rename is missing
			if err := os.Rename(path, o.path(ev.ID)); err != nil {
				log.Error("audit: a waiting record cannot be renamed", "file", path, "err", err)
			}
		}
		o.waiting = append(o.waiting, waitingEvent{ev: ev, stored: true})
	}
	sort.SliceStable(o.waiting, func(i, j int) bool {
		return o.waiting[i].ev.Timestamp.Before(o.waiting[j].ev.Timestamp)
	})
	o.count()
	return o
}

// path is the file of an event. The id is escaped: a caller may set its own.
func (o *outbox) path(id string) string {
	return filepath.Join(o.dir, url.PathEscape(id)+recordSuffix)
}

// count sets the gauge. The caller holds mu, or is the only user.
func (o *outbox) count() { recordsWaiting.Set(float64(len(o.waiting) + o.unreadable)) }

// keep holds ev until clear. It returns true when no other event waits.
func (o *outbox) keep(ev Event) (alone bool) {
	err := o.store(ev)
	if err != nil {
		o.log.Error("audit: a record cannot be stored; it is held in memory", "event", ev.ID, "err", err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.waiting = append(o.waiting, waitingEvent{ev: ev, stored: err == nil})
	o.count()
	return len(o.waiting) == 1
}

// store writes the file of ev and returns after the disk holds it.
func (o *outbox) store(ev Event) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	path := o.path(ev.ID)
	f, err := os.OpenFile(filepath.Clean(path+partSuffix), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(path+partSuffix, path)
	}
	if err != nil {
		_ = os.Remove(path + partSuffix) // the memory holds the event
		return err
	}
	d, err := os.Open(o.dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// clear drops the event that the stream has confirmed. A file that cannot
// be removed is sent once more after a restart, with the same id.
func (o *outbox) clear(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := os.Remove(o.path(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		o.log.Error("audit: a confirmed record cannot be removed", "event", id, "err", err)
	}
	left := make([]waitingEvent, 0, len(o.waiting))
	for _, w := range o.waiting {
		if w.ev.ID != id {
			left = append(left, w)
		}
	}
	o.waiting = left
	o.count()
}

// events returns what waits, oldest first.
func (o *outbox) events() []Event {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]Event, 0, len(o.waiting))
	for _, w := range o.waiting {
		out = append(out, w.ev)
	}
	return out
}

// storeAgain writes the events that only the memory holds.
func (o *outbox) storeAgain() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := range o.waiting {
		if w := &o.waiting[i]; !w.stored {
			w.stored = o.store(w.ev) == nil
		}
	}
}

// signal wakes the sender. It never blocks.
func (o *outbox) signal() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// Waiting returns how many events the stream has not confirmed yet.
func (b *Bus) Waiting() int {
	if b.outbox == nil {
		return 0
	}
	return len(b.outbox.events())
}

// RunSender sends the waiting events until ctx ends: first those that an
// earlier process left, then each one that Publish could not send. While
// the stream refuses, it tries again after a pause that grows up to
// senderLastPause. main.go runs exactly one.
func (b *Bus) RunSender(ctx context.Context) {
	if b.outbox == nil {
		return
	}
	pause := senderFirstPause
	for {
		if err := b.sendWaiting(ctx); err != nil {
			b.outbox.log.Error("audit: records wait for the stream",
				"waiting", b.Waiting(), "nextTry", pause.String(), "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
			pause = min(2*pause, senderLastPause)
			continue
		}
		pause = senderFirstPause
		select {
		case <-ctx.Done():
			return
		case <-b.outbox.wake:
		}
	}
}

// sendWaiting tries each waiting event once, oldest first, and returns the
// first refusal.
func (b *Bus) sendWaiting(ctx context.Context) error {
	b.outbox.storeAgain()
	var refusal error
	var since time.Time
	sent := 0
	for _, ev := range b.outbox.events() {
		if ctx.Err() != nil || refusal != nil && time.Since(since) > senderPassLimit {
			break
		}
		if err := b.publisher.Publish(ctx, ev); err != nil {
			if refusal == nil {
				refusal, since = fmt.Errorf("event %s: %w", ev.ID, err), time.Now()
			}
			continue
		}
		b.outbox.clear(ev.ID)
		sent++
	}
	if sent > 0 {
		b.outbox.log.Info("audit: waiting records reached the stream", "sent", sent)
	}
	return refusal
}
