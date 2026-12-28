package controller

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/recording/recordingtest"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

const (
	keptDays   = 30
	keptPrefix = "org/acme/2026/11/20/" + sessUID + "/"
)

var (
	keptUntil = t0.Add(time.Hour + keptDays*24*time.Hour) // of a session of an hour
	keptDue   = recording.ChunkLock(t0, keptDays)
)

// removerRig is a Remover over a store that holds one sealed recording of two
// chunks and its frame index, each under the lock its writer gives it.
type removerRig struct {
	now time.Time
	st  *recordingtest.Store
	ev  *sender
	r   *Remover
}

func newRemoverRig(t *testing.T) *removerRig {
	t.Helper()
	g := &removerRig{now: t0, ev: &sender{}}
	g.st = &recordingtest.Store{Now: func() time.Time { return g.now }}
	g.restart()
	g.remind(t)
	for key, lock := range map[string]time.Time{"typescript-0/00000001.chunk": keptDue, "typescript-0/00000002.chunk": keptDue} {
		g.put(t, keptPrefix+key, "$ ls\r\n", lock)
	}
	m, err := json.Marshal(recording.Manifest{SessionUID: sessUID, Subject: "jane", RetainUntil: events.Time(keptUntil)})
	if err != nil {
		t.Fatal(err)
	}
	g.put(t, keptPrefix+recording.ManifestKey, string(m), keptUntil)
	g.put(t, keptPrefix+recording.SignatureKey, "vault:v1:x", keptUntil)
	g.put(t, recording.FrameRoot+keptPrefix+"index.json", "{}", keptUntil)
	return g
}

func (g *removerRig) put(t *testing.T, key, body string, lock time.Time) {
	t.Helper()
	if err := g.st.Put(context.Background(), key, []byte(body), nil, lock); err != nil {
		t.Fatal(err)
	}
}

func (g *removerRig) remind(t *testing.T) {
	t.Helper()
	if err := recording.Remind(context.Background(), g.st, keptDue, recording.Reminder{Prefix: keptPrefix, SessionUID: sessUID, Namespace: "acme",
		Session: "s-1", Organization: "acme", Target: "shell", ReviewerGroups: []string{"acme-auditors"}, KeepDays: keptDays}); err != nil {
		t.Fatal(err)
	}
}

// restart is a new process: it has the store and nothing in memory.
func (g *removerRig) restart() {
	g.r = &Remover{Store: g.st, Now: func() time.Time { return g.now }, Events: g.ev, Source: "test"}
}

// pass is one pass at the present instant, and how long until the next.
func (g *removerRig) pass() time.Duration {
	if next := g.r.pass(context.Background()); !next.IsZero() {
		return next.Sub(g.now)
	}
	return -1
}

// run passes until nothing is due any more, or n times.
func (g *removerRig) run(n int) {
	for range n {
		d := g.pass()
		if d < 0 {
			return
		}
		g.now = g.now.Add(d)
	}
}

// held are the keys of the recording, its frame index included.
func (g *removerRig) held() []string {
	return slices.DeleteFunc(g.st.Keys(), func(k string) bool {
		return !strings.HasPrefix(strings.TrimPrefix(k, recording.FrameRoot), keptPrefix)
	})
}

func (g *removerRig) entry(t *testing.T, key string) *recording.Removal {
	t.Helper()
	var e recording.Removal
	if found, err := recording.ReadJSON(context.Background(), g.st, key, &e); err != nil {
		t.Fatal(err)
	} else if !found {
		return nil
	}
	return &e
}

// ended fails unless the recording is gone whole, its entry says so, its
// event was sent and no reminder is left.
func (g *removerRig) ended(t *testing.T) {
	t.Helper()
	if want := []string{recording.BeganKey(keptPrefix), recording.RemovedKey(keptPrefix)}; !slices.Equal(g.st.Keys(), want) {
		t.Fatalf("the store holds %v, want the entry %v alone", g.st.Keys(), want)
	}
	if e := g.entry(t, recording.RemovedKey(keptPrefix)); e.RemovedAt == "" || e.Reason != recording.ReasonKeepingTimeEnded || e.RemovedBy != removedBy {
		t.Fatalf("the entry %+v", e)
	}
	if len(g.ev.got) == 0 || slices.ContainsFunc(g.ev.got, func(ce natsbus.CloudEvent) bool { return ce.ID != sessUID+"/removed" }) {
		t.Fatalf("the events %+v", g.ev.got)
	}
}

// TestRemover_NobodyRemovesBeforeTheKeepingTimeEnds: until the keeping time
// has ended the store refuses the delete of every object of the recording and
// its reminder to everybody, and the Remover asks for none.
func TestRemover_NobodyRemovesBeforeTheKeepingTimeEnds(t *testing.T) {
	g := newRemoverRig(t)
	before := g.st.Keys()
	g.now = keptUntil.Add(-time.Second)
	for _, k := range before {
		for _, v := range g.st.Versions(k) {
			if err := g.st.Delete(context.Background(), k, v.ID); err == nil || !strings.Contains(err.Error(), "is locked until") {
				t.Errorf("%s was deleted before its time: %v", k, err)
			}
		}
	}
	g.pass()
	g.now = keptDue.Add(-time.Second)
	if d := g.pass(); d != time.Second || !slices.Equal(g.st.Keys(), before) || len(g.ev.got) != 0 {
		t.Fatalf("before it is due: again in %s, the store holds %v", d, g.st.Keys())
	}
}

// TestRemover_ManifestStatesALaterEnd: a recording whose manifest states a
// later end than its reminder stays whole until then, although the locks of
// its chunks have ended.
func TestRemover_ManifestStatesALaterEnd(t *testing.T) {
	g := newRemoverRig(t)
	g.st.Remove(keptPrefix + recording.ManifestKey)
	later := keptDue.Add(48 * time.Hour)
	g.put(t, keptPrefix+recording.ManifestKey, `{"retainUntil":"`+events.Time(later)+`"}`, later)
	g.now = keptDue
	before := g.st.Keys()
	g.pass()
	g.now = later.Add(-time.Second)
	if d := g.pass(); d != time.Second || !slices.Equal(g.st.Keys(), before) {
		t.Fatalf("before the later end: again in %s, the store holds %v", d, g.st.Keys())
	}
	g.run(9)
	g.ended(t)
}

// TestRemover_RemovesWhole: once it is due, every version of every object goes,
// delete markers and second versions too. The entry says it was removed only
// after two lists found nothing; it names no person.
func TestRemover_RemovesWhole(t *testing.T) {
	g := newRemoverRig(t)
	g.st.MarkDeleted(keptPrefix + "typescript-0/00000001.chunk")
	g.put(t, keptPrefix+"typescript-0/00000002.chunk", "again", keptDue)
	other := "org/acme/2026/11/20/7c0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a22/typescript-0/00000001.chunk"
	g.put(t, other, "another recording", keptDue)
	g.now = keptDue
	if d := g.pass(); d != sealRetry || len(g.held()) != 0 || g.entry(t, recording.BeganKey(keptPrefix)) == nil || g.entry(t, recording.RemovedKey(keptPrefix)) != nil {
		t.Fatalf("the first pass: again in %s, held %v", d, g.held())
	}
	g.now = g.now.Add(sealRetry)
	if d := g.pass(); d != sealRetry || g.entry(t, recording.RemovedKey(keptPrefix)) != nil || len(g.ev.got) != 0 {
		t.Fatalf("one empty list is not a removal: again in %s, events %v", d, g.ev.got)
	}
	g.now = g.now.Add(sealRetry)
	g.pass()
	if len(g.st.Versions(other)) != 1 {
		t.Fatal("another recording was touched")
	}
	g.st.Remove(other)
	g.ended(t)
	want := &recording.Removal{Reminder: recording.Reminder{Prefix: keptPrefix, SessionUID: sessUID, Namespace: "acme", Session: "s-1", Organization: "acme",
		Target: "shell", ReviewerGroups: []string{"acme-auditors"}, KeepDays: keptDays}, RetainUntil: events.Time(keptUntil), RemovedBy: "access-controller",
		Reason: "keeping-time-ended", BeganAt: events.Time(keptDue), RemovedAt: events.Time(keptDue.Add(2 * sealRetry))}
	if e := g.entry(t, recording.RemovedKey(keptPrefix)); !reflect.DeepEqual(e, want) {
		t.Errorf("the entry\n got %+v\nwant %+v", e, want)
	}
	if body := string(g.st.Versions(recording.RemovedKey(keptPrefix))[0].Body); strings.Contains(body, "jane") {
		t.Errorf("the entry names the person: %s", body)
	}
	var data map[string]any
	_ = json.Unmarshal(g.ev.got[0].Data, &data)
	if want := map[string]any{"sessionUID": sessUID, "namespace": "acme", "session": "s-1", "prefix": keptPrefix, "retainUntil": events.Time(keptUntil),
		"removedAt": want.RemovedAt, "removedBy": "access-controller", "reason": "keeping-time-ended"}; len(g.ev.got) != 1 || !reflect.DeepEqual(data, want) {
		t.Errorf("recording_removed\n got %v\nwant %v", data, want)
	}
}

// TestRemover_RestartAnywhere: a process that ends after any number of deletes,
// or after any pass, is followed by one that ends the removal, and at no
// instant does the entry say "removed" while the store holds a part.
func TestRemover_RestartAnywhere(t *testing.T) {
	for deletes := range 6 {
		g := newRemoverRig(t)
		g.now = keptDue
		g.r.Store = &endsAfter{Store: g.st, left: deletes}
		for range 12 {
			g.pass()
			if g.entry(t, recording.RemovedKey(keptPrefix)) != nil && len(g.held()) != 0 {
				t.Fatalf("ended after %d deletes: removed is claimed while the store holds %v", deletes, g.held())
			}
			if len(g.held()) != 0 && !slices.Contains(g.held(), keptPrefix+recording.ManifestKey) {
				t.Fatalf("ended after %d deletes: the manifest went before %v", deletes, g.held())
			}
			g.now = g.now.Add(removeRetry)
			if _, first := g.r.Store.(*endsAfter); first {
				g.restart()
			}
		}
		g.ended(t)
	}
}

// endsAfter is a store that answers a number of deletes and then no more.
type endsAfter struct {
	*recordingtest.Store
	left int
}

func (e *endsAfter) Delete(ctx context.Context, key, version string) error {
	if e.left == 0 {
		return errors.New("the process ended")
	}
	e.left--
	return e.Store.Delete(ctx, key, version)
}

// TestRemover_EveryPassARestart: also a process that lives for one pass only
// claims nothing it has not seen, and one that lives for two ends the removal.
func TestRemover_EveryPassARestart(t *testing.T) {
	g := newRemoverRig(t)
	g.now = keptDue
	for range 5 {
		g.pass()
		g.now = g.now.Add(sealRetry)
		g.restart()
	}
	if g.entry(t, recording.RemovedKey(keptPrefix)) != nil || len(g.ev.got) != 0 {
		t.Fatal("removed is claimed after one empty list")
	}
	g.run(9)
	g.ended(t)
}

// TestRemover_AStoreThatAnswersWrong: a refused delete, a store that is away
// and an empty or short list without an error claim no removal and lose no
// reminder; once the store answers, the removal ends.
func TestRemover_AStoreThatAnswersWrong(t *testing.T) {
	without := func(part string) func([]recording.Object) []recording.Object {
		return func(objs []recording.Object) []recording.Object {
			return slices.DeleteFunc(objs, func(o recording.Object) bool { return strings.Contains(o.Key, part) })
		}
	}
	for name, wrong := range map[string]func(*recordingtest.Store){
		"a delete refused": func(s *recordingtest.Store) { s.Kept = errors.New("AccessDenied") },
		"away":             func(s *recordingtest.Store) { s.Fail = errors.New("dial tcp: i/o timeout") },
		"an empty list":    func(s *recordingtest.Store) { s.Listed = without("") },
		"no recordings, only what is beside them": func(s *recordingtest.Store) {
			s.Listed = func(objs []recording.Object) []recording.Object {
				return slices.DeleteFunc(objs, func(o recording.Object) bool {
					return strings.HasPrefix(o.Key, keptPrefix) || strings.HasPrefix(o.Key, recording.FrameRoot)
				})
			}
		},
	} {
		g := newRemoverRig(t)
		g.now = keptDue
		wrong(g.st)
		g.pass()
		if g.ev.got != nil {
			t.Fatalf("%s: sent %v", name, g.ev.got)
		}
		g.st.Kept, g.st.Fail, g.st.Listed = nil, nil, nil
		if g.entry(t, recording.RemovedKey(keptPrefix)) != nil || len(g.held()) != 5 || !slices.Contains(g.st.Keys(), recording.DueKey(keptDue, keptPrefix)) {
			t.Fatalf("%s: the store holds %v", name, g.st.Keys())
		}
		g.now = g.now.Add(removeRetry)
		g.run(9)
		g.ended(t)
	}
}

// TestRemover_AnUnreadManifest: while the store lists the versions of a
// manifest that a read does not find, nothing is deleted.
func TestRemover_AnUnreadManifest(t *testing.T) {
	g := newRemoverRig(t)
	g.now = keptDue
	g.r.Store = &manifestUnread{Store: g.st}
	if d := g.pass(); d > removeRetry || len(g.held()) != 5 || g.entry(t, recording.BeganKey(keptPrefix)) != nil {
		t.Fatalf("again in %s, the store holds %v", d, g.st.Keys())
	}
}

type manifestUnread struct{ *recordingtest.Store }

func (m *manifestUnread) List(ctx context.Context, prefix string) ([]recording.Object, error) {
	objs, err := m.Store.List(ctx, prefix)
	return slices.DeleteFunc(objs, func(o recording.Object) bool { return strings.HasSuffix(o.Key, recording.ManifestKey) }), err
}

// TestRemover_WithoutAManifest: a recording that was never sealed goes as well,
// its entry stating the end of its locks; a session that recorded nothing
// leaves no entry and no reminder.
func TestRemover_WithoutAManifest(t *testing.T) {
	g := newRemoverRig(t)
	g.st.Remove(keptPrefix + recording.ManifestKey)
	g.st.Remove(keptPrefix + recording.SignatureKey)
	g.now = keptDue
	g.run(9)
	g.ended(t)
	if e := g.entry(t, recording.RemovedKey(keptPrefix)); e.RetainUntil != events.Time(keptDue) {
		t.Errorf("the entry states %s", e.RetainUntil)
	}

	g = newRemoverRig(t)
	for _, k := range g.held() {
		g.st.Remove(k)
	}
	g.now = keptDue
	if g.run(9); len(g.st.Keys()) != 0 || len(g.ev.got) != 0 {
		t.Errorf("nothing was recorded: the store holds %v, sent %v", g.st.Keys(), g.ev.got)
	}
}

// TestRemover_EventRefused: the event is sent again with the same id and the
// first instant until the broker takes it, and the reminder stays until then.
func TestRemover_EventRefused(t *testing.T) {
	g := newRemoverRig(t)
	g.now = keptDue
	g.ev.fail = errors.New("no responders")
	g.run(5)
	e := g.entry(t, recording.RemovedKey(keptPrefix))
	if e == nil || !slices.Contains(g.st.Keys(), recording.DueKey(keptDue, keptPrefix)) {
		t.Fatalf("the store holds %v", g.st.Keys())
	}
	g.ev.fail = nil
	g.restart()
	g.run(9)
	g.ended(t)
	if again := g.entry(t, recording.RemovedKey(keptPrefix)); !reflect.DeepEqual(again, e) || len(g.st.Versions(recording.RemovedKey(keptPrefix))) != 1 {
		t.Errorf("the entry changed: %+v, was %+v", again, e)
	}
}

// TestRemover_Loop: the loop removes what an Expect tells it of, and ends with
// its context. An Expect before the start, or on no Remover, does nothing.
func TestRemover_Loop(t *testing.T) {
	(*Remover)(nil).Expect(t0)
	st, ev := &recordingtest.Store{}, &sender{}
	r := &Remover{Store: st, Now: time.Now, Events: ev}
	r.Expect(t0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Start(ctx) }()
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not within ten seconds: %s; the store holds %v", what, st.Keys())
			}
		}
	}
	until("the loop sleeps", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.wake != nil
	})
	due := time.Now().Add(1500 * time.Millisecond).Truncate(time.Second).Add(time.Second).UTC()
	for key, body := range map[string]string{recording.DueKey(due, keptPrefix): `{"prefix":"` + keptPrefix + `","keepDays":1}`, keptPrefix + "typescript-0/00000001.chunk": "$ ls"} {
		if err := st.Put(ctx, key, []byte(body), nil, due); err != nil {
			t.Fatal(err)
		}
	}
	r.Expect(due.Add(time.Hour))
	r.Expect(due)
	until("the chunk is removed", func() bool { return len(st.Versions(keptPrefix+"typescript-0/00000001.chunk")) == 0 })
	if time.Now().Before(due) {
		t.Error("removed before it was due")
	}
	cancel()
	if err := <-done; err != nil || !r.NeedLeaderElection() {
		t.Errorf("the loop ended with %v; one replica removes: %t", err, r.NeedLeaderElection())
	}
}
