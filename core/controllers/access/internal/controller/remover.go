package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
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

// lookAgain is the longest the Remover sleeps, whatever the last list said and
// whatever an Expect says: a list that lacked a reminder and showed no error
// delays a removal by a day at most, never until the next session begins.
const lookAgain = 24 * time.Hour

// Remover removes each recording once its keeping time has ended, and leaves
// an entry (ACC-643). It works off the reminders the reconciler stores before
// a recording begins, so a recording ends also when its session or its target
// is gone. It lists them at its start, when the next one is due, after a
// removal and once in lookAgain, and sleeps in between.
//
// The keeping time ends when the signed manifest says so. A recording without
// one is kept as long from the instant its session states as the seal's; and
// where no session is left that could state one, until the reminder is due,
// a day and the keeping time after the session's creation (keptUntil).
//
// Every step can be repeated, and the reminder goes last, so a restart at any
// point begins the same removal again. In this order: the intent, which claims
// nothing; the objects of the recording and its frame index, every version,
// the manifest last, and after the first of them the entry that the removal
// began; the entry that it is removed, only after two lists sealRetry apart
// had none of them, as a list of a store that restarts may be empty and show
// no error; the event; the reminder. The reminder of a recording of which the
// store lists nothing and no intent stays, and is looked at once in lookAgain.
type Remover struct {
	Store    RemovalStore
	Sessions client.Reader // the live sessions, never a cache that may lag
	Now      func() time.Time
	Events   events.Sender
	Source   string

	mu   sync.Mutex
	next time.Time     // when the loop looks again; zero while a pass runs
	wake chan struct{} // of one place; made by the loop

	listed bool                     // whether seen is a list's answer
	seen   []string                 // the reminders of the list before
	empty  map[string]*emptyListing // by the recording's prefix
}

// emptyListing is what was seen since a list first had nothing of a recording.
type emptyListing struct {
	since    time.Time
	intended bool // the intent was read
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
		if r.next.IsZero() || next.Before(r.next) {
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
		t := time.NewTimer(next.Sub(r.Now()))
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
			return true
		case <-r.wake:
			t.Stop()
		}
	}
}

// pass carries every due removal one step on and gives the instant of the
// next pass, at most lookAgain away.
func (r *Remover) pass(ctx context.Context) time.Time {
	logger, now := log.FromContext(ctx).WithName("recording-remover"), r.Now()
	objs, err := r.Store.List(ctx, recording.DueRoot)
	if err != nil {
		logger.Error(err, "the reminders of the recordings were not listed")
		return now.Add(sealRetry)
	}
	keys := make([]string, 0, len(objs))
	next := now.Add(lookAgain)
	at := func(t time.Time) {
		if t.Before(next) {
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
	// counts only once the next list has the same reminders. The first list
	// has none before it, so an empty one is asked again too.
	if !r.listed || !slices.Equal(keys, r.seen) {
		at(now.Add(sealRetry))
	}
	r.listed, r.seen = true, keys
	return next
}

// remove carries the removal of one recording as far as it can and gives the
// instant to go on, zero once it has ended.
func (r *Remover) remove(ctx context.Context, dueKey, prefix string, now time.Time) (time.Time, error) {
	var rem recording.Reminder
	if found, err := recording.ReadJSON(ctx, r.Store, dueKey, &rem); err != nil || !found || rem.Prefix != prefix {
		return time.Time{}, errors.Join(err, fmt.Errorf("the reminder %s was not read (listed: %t, for %q)", dueKey, found, rem.Prefix))
	}
	due, _, err := recording.ParseDueKey(dueKey)
	if err != nil {
		return time.Time{}, err
	}
	// While the keeping time runs, the whole recording stays, also the chunks
	// no lock holds any more.
	until, sealed, err := r.keptUntil(ctx, rem, due)
	if err != nil || until.After(now) {
		return until, err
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
	var entry, begun recording.Removal
	intended, err := recording.ReadJSON(ctx, r.Store, recording.IntentKey(prefix), &entry)
	if err != nil {
		return time.Time{}, err
	}
	began, err := recording.ReadJSON(ctx, r.Store, recording.BeganKey(prefix), &begun)
	if err != nil {
		return time.Time{}, err
	}
	begin := func() error {
		if began {
			return nil
		}
		begun, began = entry, true
		begun.BeganAt = events.Time(now)
		return r.keep(ctx, recording.BeganKey(prefix), begun, now)
	}
	if len(left) > 0 {
		delete(r.empty, prefix)
		if !intended {
			entry = recording.Removal{Reminder: rem, RetainUntil: events.Time(until), RemovedBy: removedBy, Reason: recording.ReasonKeepingTimeEnded}
			if err := r.keep(ctx, recording.IntentKey(prefix), entry, now); err != nil {
				return time.Time{}, err
			}
		}
		return now.Add(sealRetry), r.delete(ctx, prefix, left, begin)
	}
	seen := r.empty[prefix]
	if seen == nil {
		seen = &emptyListing{since: now}
		if r.empty == nil {
			r.empty = map[string]*emptyListing{}
		}
		r.empty[prefix] = seen
	}
	seen.intended = seen.intended || intended
	if now.Sub(seen.since) < sealRetry {
		return seen.since.Add(sealRetry), nil
	}
	if !seen.intended {
		// A session that recorded nothing, or a list that lacks what the store
		// holds: nothing tells the two apart, and without its reminder the
		// recording would stay for ever.
		log.FromContext(ctx).WithName("recording-remover").Info("nothing is listed of a recording that is due, so its reminder stays",
			"prefix", prefix, "lookAgainIn", lookAgain.String())
		return now.Add(lookAgain), nil
	}
	if !intended {
		return time.Time{}, fmt.Errorf("the entry %s was listed before and is not now", recording.IntentKey(prefix))
	}
	// After a process that ended between its first delete and the entry of it,
	// nothing is left whose delete could write that entry.
	if err := begin(); err != nil {
		return time.Time{}, err
	}
	if err := r.record(ctx, prefix, begun, now); err != nil {
		return time.Time{}, err
	}
	vs, err := r.Store.ListVersions(ctx, dueKey)
	if err != nil {
		return time.Time{}, err
	}
	if err := r.delete(ctx, prefix, vs, func() error { return nil }); err != nil {
		return time.Time{}, err
	}
	delete(r.empty, prefix)
	return time.Time{}, nil
}

// keptUntil is the end of a recording's keeping time, and whether its manifest
// states it. Without a manifest the session tells: the time counts from the
// instant it states as the seal's, and while it still has a recording to seal
// and states none, no end is known and nothing is removed. Without such a
// session the reminder's instant is the end.
func (r *Remover) keptUntil(ctx context.Context, rem recording.Reminder, due time.Time) (time.Time, bool, error) {
	var m recording.Manifest
	sealed, err := recording.ReadJSON(ctx, r.Store, rem.Prefix+recording.ManifestKey, &m)
	if err != nil {
		return time.Time{}, false, err
	}
	if sealed {
		until, err := time.Parse(time.RFC3339, m.RetainUntil)
		if err != nil {
			return time.Time{}, true, fmt.Errorf("the manifest of %s states no keeping time: %w", rem.Prefix, err)
		}
		return until, true, nil
	}
	var s accessv1.AccessSession
	err = r.Sessions.Get(ctx, client.ObjectKey{Namespace: rem.Namespace, Name: rem.Session}, &s)
	if client.IgnoreNotFound(err) != nil {
		return time.Time{}, false, fmt.Errorf("the session of the unsealed recording %s was not read: %w", rem.Prefix, err)
	}
	if apierrors.IsNotFound(err) || string(s.UID) != rem.SessionUID || s.Status.Recording == nil {
		return due, false, nil
	}
	switch rec := s.Status.Recording; {
	case rec.SealedAt != nil:
		if until := rec.SealedAt.Add(time.Duration(rem.KeepDays) * 24 * time.Hour).UTC(); until.After(due) {
			return until, false, nil
		}
	case rec.State == accessv1.RecordingStreaming:
		return time.Time{}, false, fmt.Errorf("the session of %s is not closed yet, so the keeping time of its recording has not begun", rem.Prefix)
	}
	return due, false, nil
}

// delete deletes the versions, the manifest's last and its signature's before
// it, and stops at the first the store refuses: while a manifest is there, it
// states the keeping time to every reader. It calls deleted after each.
func (r *Remover) delete(ctx context.Context, prefix string, vs []recording.Object, deleted func() error) error {
	rank := func(o recording.Object) int {
		return slices.Index([]string{prefix + recording.SignatureKey, prefix + recording.ManifestKey}, o.Key)
	}
	slices.SortStableFunc(vs, func(a, b recording.Object) int { return rank(a) - rank(b) })
	for _, o := range vs {
		if err := r.Store.Delete(ctx, o.Key, o.VersionID); err != nil {
			return fmt.Errorf("delete %s version %s: %w", o.Key, o.VersionID, err)
		}
		if err := deleted(); err != nil {
			return err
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
