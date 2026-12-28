package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// RemovalStore is the recordings' bucket with the right to delete a version,
// which the store refuses while the version's lock holds. The Remover alone
// holds it: the ingest, the seal and the broker have a recording.Store.
type RemovalStore interface {
	recording.Store
	ListVersions(ctx context.Context, prefix string) ([]recording.Object, error)
	Delete(ctx context.Context, key, versionID string) error
}

// removedBy names the controller in the entry of a removed recording.
const removedBy = "access-controller"

// removeRetry is the wait after a removal that failed, for example at an
// object whose lock still holds.
const removeRetry = 10 * time.Minute

// Remover removes each recording once its keeping time has ended, and leaves
// an entry (ACC-643). It works off the reminders the reconciler stores before
// a recording begins, so it needs neither the session nor its target. It
// lists them at its start, when the next one is due and after a removal, and
// sleeps in between.
//
// Every step can be repeated, and the reminder goes last, so a restart at any
// point begins the same removal again. In this order: the entry that the
// removal began; the objects of the recording and its frame index, every
// version, the manifest last; the entry that it is removed, only after two
// lists sealRetry apart had none of them, as a list of a store that restarts
// may be empty and show no error; the event; the reminder.
type Remover struct {
	Store  RemovalStore
	Now    func() time.Time
	Events events.Sender
	Source string

	mu   sync.Mutex
	next time.Time     // when the loop looks again; zero: at an Expect
	wake chan struct{} // of one place; made by the loop

	seen  []string                 // the reminders of the list before
	empty map[string]*emptyListing // by the recording's prefix
}

// emptyListing is what was seen since a list first had nothing of a recording.
type emptyListing struct {
	since time.Time
	began bool // the entry that the removal began was read
}

// NeedLeaderElection is true: one replica removes.
func (r *Remover) NeedLeaderElection() bool { return true }

// Expect tells the loop of a new reminder, due at an instant.
func (r *Remover) Expect(due time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.wake == nil || !r.next.IsZero() && !due.Before(r.next) {
		return // not started, and its first list has it; or it looks before
	}
	r.next = due
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Start removes until ctx ends.
func (r *Remover) Start(ctx context.Context) error {
	r.mu.Lock()
	r.wake = make(chan struct{}, 1)
	r.mu.Unlock()
	for {
		// A reminder stored while the pass runs may be missing in its list:
		// Expect then finds next zero, or later, and corrects it below.
		r.mu.Lock()
		r.next = time.Time{}
		r.mu.Unlock()
		next := r.pass(ctx)
		r.mu.Lock()
		if !next.IsZero() && (r.next.IsZero() || next.Before(r.next)) {
			r.next = next
		}
		r.mu.Unlock()
		if !r.sleep(ctx) {
			return nil
		}
	}
}

// sleep waits until next, which an Expect may bring forward; false: ctx ended.
func (r *Remover) sleep(ctx context.Context) bool {
	for {
		r.mu.Lock()
		next := r.next
		r.mu.Unlock()
		var due <-chan time.Time
		if !next.IsZero() {
			t := time.NewTimer(next.Sub(r.Now()))
			defer t.Stop()
			due = t.C
		}
		select {
		case <-ctx.Done():
			return false
		case <-due:
			return true
		case <-r.wake:
		}
	}
}

// pass carries every due removal one step on and gives the instant of the
// next pass, zero when no reminder is left.
func (r *Remover) pass(ctx context.Context) time.Time {
	logger, now := log.FromContext(ctx).WithName("recording-remover"), r.Now()
	objs, err := r.Store.List(ctx, recording.DueRoot)
	if err != nil {
		logger.Error(err, "the reminders of the recordings were not listed")
		return now.Add(sealRetry)
	}
	keys := make([]string, 0, len(objs))
	var next time.Time
	at := func(t time.Time) {
		if next.IsZero() || t.Before(next) {
			next = t
		}
	}
	for _, o := range objs {
		keys = append(keys, o.Key)
		due, prefix, err := recording.ParseDueKey(o.Key)
		if err != nil {
			logger.Error(err, "an object among the reminders is left alone")
			continue
		}
		if due.After(now) {
			at(due)
			continue
		}
		again, err := r.remove(ctx, o.Key, prefix, now)
		if err != nil {
			logger.Error(err, "the recording is not removed yet", "prefix", prefix, "tryAgainIn", removeRetry.String())
			again = now.Add(removeRetry)
		}
		if !again.IsZero() {
			at(again)
		}
	}
	// A list of a store that restarts may be short and show no error, so it
	// counts only once the next list has the same reminders.
	if !slices.Equal(keys, r.seen) {
		at(now.Add(sealRetry))
	}
	r.seen = keys
	return next
}

// remove carries the removal of one recording as far as it can and gives the
// instant to go on, zero once it has ended.
func (r *Remover) remove(ctx context.Context, dueKey, prefix string, now time.Time) (time.Time, error) {
	var rem recording.Reminder
	if found, err := recording.ReadJSON(ctx, r.Store, dueKey, &rem); err != nil || !found || rem.Prefix != prefix {
		return time.Time{}, errors.Join(err, fmt.Errorf("the reminder %s was not read (listed: %t, for %q)", dueKey, found, rem.Prefix))
	}
	// The manifest states the keeping time as counted from the seal. Where that
	// ends later, the whole recording stays, also the chunks no lock holds.
	var m recording.Manifest
	sealed, err := recording.ReadJSON(ctx, r.Store, prefix+recording.ManifestKey, &m)
	if err != nil {
		return time.Time{}, err
	}
	if sealed {
		until, err := time.Parse(time.RFC3339, m.RetainUntil)
		if err != nil {
			return time.Time{}, fmt.Errorf("the manifest of %s states no keeping time: %w", prefix, err)
		}
		if until.After(now) {
			return until, nil
		}
	}
	due, _, err := recording.ParseDueKey(dueKey)
	if err != nil {
		return time.Time{}, err
	}
	var left []recording.Object
	for _, p := range []string{prefix, recording.FrameRoot + prefix} {
		vs, err := r.Store.ListVersions(ctx, p)
		if err != nil {
			return time.Time{}, err
		}
		left = append(left, vs...)
	}
	if !sealed && slices.ContainsFunc(left, func(o recording.Object) bool { return o.Key == prefix+recording.ManifestKey }) {
		return time.Time{}, fmt.Errorf("the manifest of %s is there and was not read", prefix)
	}
	var entry recording.Removal
	began, err := recording.ReadJSON(ctx, r.Store, recording.BeganKey(prefix), &entry)
	if err != nil {
		return time.Time{}, err
	}
	if len(left) > 0 {
		delete(r.empty, prefix)
		if !began {
			entry = recording.Removal{Reminder: rem, RetainUntil: events.Time(due), RemovedBy: removedBy,
				Reason: recording.ReasonKeepingTimeEnded, BeganAt: events.Time(now)}
			if sealed {
				entry.RetainUntil = m.RetainUntil
			}
			if err := r.keep(ctx, recording.BeganKey(prefix), entry, now); err != nil {
				return time.Time{}, err
			}
		}
		return now.Add(sealRetry), r.delete(ctx, prefix, left)
	}
	seen := r.empty[prefix]
	if seen == nil {
		seen = &emptyListing{since: now}
		if r.empty == nil {
			r.empty = map[string]*emptyListing{}
		}
		r.empty[prefix] = seen
	}
	seen.began = seen.began || began
	if now.Sub(seen.since) < sealRetry {
		return seen.since.Add(sealRetry), nil
	}
	if seen.began {
		if !began {
			return time.Time{}, fmt.Errorf("the entry %s was listed before and is not now", recording.BeganKey(prefix))
		}
		if err := r.record(ctx, prefix, entry, now); err != nil {
			return time.Time{}, err
		}
	} // else nothing was recorded, so nothing was removed and no entry says so
	vs, err := r.Store.ListVersions(ctx, dueKey)
	if err != nil {
		return time.Time{}, err
	}
	if err := r.delete(ctx, prefix, vs); err != nil {
		return time.Time{}, err
	}
	delete(r.empty, prefix)
	return time.Time{}, nil
}

// delete deletes the versions, the manifest's last and its signature's before
// it, and stops at the first the store refuses: while a manifest is there, it
// states the keeping time to every reader.
func (r *Remover) delete(ctx context.Context, prefix string, vs []recording.Object) error {
	rank := func(o recording.Object) int {
		return slices.Index([]string{prefix + recording.SignatureKey, prefix + recording.ManifestKey}, o.Key)
	}
	slices.SortStableFunc(vs, func(a, b recording.Object) int { return rank(a) - rank(b) })
	for _, o := range vs {
		if err := r.Store.Delete(ctx, o.Key, o.VersionID); err != nil {
			return fmt.Errorf("delete %s version %s: %w", o.Key, o.VersionID, err)
		}
	}
	return nil
}

// record writes the entry that the recording is removed and sends its event.
// A repeated call finds the entry and sends the same event again, with the
// same id.
func (r *Remover) record(ctx context.Context, prefix string, entry recording.Removal, now time.Time) error {
	var done recording.Removal
	found, err := recording.ReadJSON(ctx, r.Store, recording.RemovedKey(prefix), &done)
	if err != nil {
		return err
	}
	if !found {
		done = entry
		done.RemovedAt = events.Time(now)
		if err := r.keep(ctx, recording.RemovedKey(prefix), done, now); err != nil {
			return err
		}
	}
	ce, err := events.Envelope(events.SubjectRecordingRemoved, r.Source, events.RecordingRemoved{SessionUID: done.SessionUID, Namespace: done.Namespace,
		Session: done.Session, Prefix: prefix, RetainUntil: done.RetainUntil, RemovedAt: done.RemovedAt, RemovedBy: done.RemovedBy, Reason: done.Reason})
	if err != nil {
		return err
	}
	ce.ID = done.SessionUID + "/removed"
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := r.Events.SendCloudEvent(sendCtx, ce); err != nil {
		return fmt.Errorf("send %s: %w", events.SubjectRecordingRemoved, err)
	}
	return nil
}

// keep stores an entry, locked as long as the recording was kept; nothing
// removes it after that.
func (r *Remover) keep(ctx context.Context, key string, entry recording.Removal, now time.Time) error {
	return recording.PutJSON(ctx, r.Store, key, entry, now.Add(time.Duration(entry.KeepDays)*24*time.Hour))
}
