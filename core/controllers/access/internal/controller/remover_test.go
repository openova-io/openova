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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/broker"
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
	c   client.Client // the live sessions: none, unless a test makes one
	ev  *sender
	r   *Remover
}

func newRemoverRig(t *testing.T) *removerRig {
	t.Helper()
	g := &removerRig{now: t0, ev: &sender{}, c: noSessions(t)}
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

func noSessions(t *testing.T) client.Client {
	return fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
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
	g.r = &Remover{Store: g.st, Sessions: g.c, Now: func() time.Time { return g.now }, Events: g.ev, Source: "test"}
}

// pass is one pass at the present instant, and how long until the next.
func (g *removerRig) pass() time.Duration {
	return g.r.pass(context.Background()).Sub(g.now)
}

// run passes until no reminder is left, or n times.
func (g *removerRig) run(n int) {
	for range n {
		d := g.pass()
		if !slices.ContainsFunc(g.st.Keys(), func(k string) bool { return strings.HasPrefix(k, recording.DueRoot) }) {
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
	if want := []string{recording.BeganKey(keptPrefix), recording.IntentKey(keptPrefix), recording.RemovedKey(keptPrefix)}; !slices.Equal(g.st.Keys(), want) {
		t.Fatalf("the store holds %v, want the entries %v alone", g.st.Keys(), want)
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
		if g.entry(t, recording.BeganKey(keptPrefix)) != nil || g.entry(t, recording.RemovedKey(keptPrefix)) != nil || len(g.held()) != 5 || !slices.Contains(g.st.Keys(), recording.DueKey(keptDue, keptPrefix)) {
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
	if d := g.pass(); d > removeRetry || len(g.held()) != 5 || g.entry(t, recording.IntentKey(keptPrefix)) != nil {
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
// leaves its reminder, which is looked at once a day, and no entry.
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
	g.run(5)
	if d := g.pass(); d != lookAgain || !slices.Equal(g.st.Keys(), []string{recording.DueKey(keptDue, keptPrefix)}) || len(g.ev.got) != 0 {
		t.Errorf("nothing was recorded: again in %s, the store holds %v, sent %v", d, g.st.Keys(), g.ev.got)
	}
}

// TestRemover_ListsWithoutTheRecording: a store that lists the reminder and,
// however often it is asked, nothing of its recording costs the recording its
// reminder never; once the store lists it, it is removed whole.
func TestRemover_ListsWithoutTheRecording(t *testing.T) {
	g := newRemoverRig(t)
	g.now = keptDue
	g.st.Listed = func(objs []recording.Object) []recording.Object {
		return slices.DeleteFunc(objs, func(o recording.Object) bool { return !strings.HasPrefix(o.Key, recording.DueRoot) })
	}
	g.run(5)
	g.st.Listed = nil
	if len(g.held()) != 5 || !slices.Contains(g.st.Keys(), recording.DueKey(keptDue, keptPrefix)) || len(g.ev.got) != 0 {
		t.Fatalf("the store holds %v, sent %v", g.st.Keys(), g.ev.got)
	}
	g.run(9)
	g.ended(t)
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
	r := &Remover{Store: st, Sessions: noSessions(t), Now: time.Now, Events: ev}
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

// TestRemover_OneEmptyListAtTheStart: a store that starts together with the
// controller answers its first list empty and without an error. The loop looks
// again soon, also when a new session tells it of an instant a year away.
func TestRemover_OneEmptyListAtTheStart(t *testing.T) {
	st, chunk := &recordingtest.Store{}, keptPrefix+"typescript-0/00000001.chunk"
	for key, body := range map[string]string{recording.DueKey(t0, keptPrefix): `{"prefix":"` + keptPrefix + `","keepDays":1}`, chunk: "$ ls"} {
		if err := st.Put(context.Background(), key, []byte(body), nil, t0); err != nil {
			t.Fatal(err)
		}
	}
	r := &Remover{Store: &emptyAtFirst{Store: st}, Sessions: noSessions(t), Now: time.Now, Events: &sender{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Start(ctx) }()
	next := func() time.Time {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.next
	}
	for end := time.Now().Add(10 * time.Second); next().IsZero() && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	r.Expect(time.Now().AddDate(1, 0, 1))
	if in := time.Until(next()); in > sealRetry {
		t.Errorf("after one empty list the loop looks again in %s", in)
	}
	cancel()
	<-done
	if r.pass(context.Background()); len(st.Versions(chunk)) != 0 {
		t.Error("the next look did not remove what is due")
	}
}

type emptyAtFirst struct {
	*recordingtest.Store
	asked bool
}

func (e *emptyAtFirst) List(ctx context.Context, prefix string) ([]recording.Object, error) {
	if !e.asked {
		e.asked = true
		return nil, nil
	}
	return e.Store.List(ctx, prefix)
}

// TestRemover_LooksAtLeastOnceADay: whatever the lists say, empty for as long
// as they like, the time to the next look has an end.
func TestRemover_LooksAtLeastOnceADay(t *testing.T) {
	g := newRemoverRig(t)
	g.st.Listed = func([]recording.Object) []recording.Object { return nil }
	for want := range slices.Values([]time.Duration{sealRetry, lookAgain, lookAgain}) {
		if d := g.pass(); d != want {
			t.Fatalf("an empty list: again in %s, want %s", d, want)
		}
		g.now = g.now.Add(sealRetry)
	}
	g.st.Listed = nil
	g.pass()
	if d := g.pass(); d != lookAgain {
		t.Errorf("a reminder due in %s: again in %s", keptDue.Sub(g.now), d)
	}
}

// TestRemover_NothingEarly: no manifest that is missing, unreadable or
// changed later, and no reminder that is not the recording's own, removes an
// object early or leaves an entry that a removal began.
func TestRemover_NothingEarly(t *testing.T) {
	manifests := func(bodies ...string) func(*testing.T, *removerRig) {
		return func(t *testing.T, g *removerRig) {
			g.st.Remove(keptPrefix + recording.ManifestKey)
			for _, body := range bodies {
				g.put(t, keptPrefix+recording.ManifestKey, body, keptDue.AddDate(0, 0, 2))
			}
		}
	}
	foreign := func(t *testing.T, g *removerRig) {
		if err := recording.Remind(context.Background(), g.st, t0.Add(time.Second), recording.Reminder{Prefix: keptPrefix, KeepDays: 1}); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		now  time.Time
		edit func(*testing.T, *removerRig)
	}{
		"no manifest, a second before it is due": {keptDue.Add(-time.Second), manifests()},
		"a manifest without a keeping time":      {keptDue, manifests("{}")},
		"a manifest that is not JSON":            {keptDue, manifests("x")},
		"a later manifest with an earlier end": {keptDue, manifests(`{"retainUntil":"`+events.Time(keptDue.AddDate(0, 0, 2))+`"}`,
			`{"retainUntil":"2020-01-01T00:00:00Z"}`)},
		"a second reminder that is due":                  {t0.Add(time.Hour), foreign},
		"a second reminder that is due, and no manifest": {t0.Add(time.Hour), func(t *testing.T, g *removerRig) { manifests()(t, g); foreign(t, g) }},
	} {
		t.Run(name, func(t *testing.T) {
			g := newRemoverRig(t)
			c.edit(t, g)
			g.now = c.now
			before := g.held()
			for range 4 {
				g.pass()
			}
			if !slices.Equal(g.held(), before) || g.entry(t, recording.BeganKey(keptPrefix)) != nil || len(g.ev.got) != 0 {
				t.Errorf("the store holds %v, had %v; events %v", g.st.Keys(), before, g.ev.got)
			}
		})
	}
}

// TestRemover_OnlyItsOwn: a recording whose UID begins alike, of another
// Organization, of the platform or of another day is not touched.
func TestRemover_OnlyItsOwn(t *testing.T) {
	g := newRemoverRig(t)
	others := []string{strings.TrimSuffix(keptPrefix, "/") + "0/"}
	for old, other := range map[string]string{"org/acme/": "org/acme2/", "org/acme": "platform", "/20/": "/21/"} {
		others = append(others, strings.Replace(keptPrefix, old, other, 1))
	}
	for _, o := range others {
		g.put(t, o+"typescript-0/00000001.chunk", "another recording", keptDue)
	}
	g.now = keptDue
	g.run(9)
	for _, o := range others {
		if len(g.st.Versions(o+"typescript-0/00000001.chunk")) != 1 {
			t.Errorf("%s was touched", o)
		}
		g.st.Remove(o + "typescript-0/00000001.chunk")
	}
	g.ended(t)
}

// TestRemover_AStoreThatStillRefuses: a store that refuses a delete although
// the lock has ended is asked once in removeRetry, writes no second entry and
// causes no event, and the other recordings are removed all the same.
func TestRemover_AStoreThatStillRefuses(t *testing.T) {
	g := newRemoverRig(t)
	g.put(t, keptPrefix+"typescript-0/00000000.chunk", "held", keptDue.AddDate(1, 0, 0))
	second := "org/zeta/2026/11/20/7c0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a22/"
	if err := recording.Remind(context.Background(), g.st, keptDue, recording.Reminder{Prefix: second, SessionUID: "7c0f6f0e", KeepDays: keptDays}); err != nil {
		t.Fatal(err)
	}
	g.put(t, second+"typescript-0/00000001.chunk", "x", keptDue)
	g.now = keptDue
	g.run(9)
	asked := g.now
	for range 144 {
		g.now = g.now.Add(g.pass())
	}
	if d := g.now.Sub(asked); d < 143*removeRetry {
		t.Errorf("144 passes in %s: the refusal is asked for too often", d)
	}
	if len(g.st.Versions(second+"typescript-0/00000001.chunk")) != 0 || len(g.ev.got) != 1 || g.ev.got[0].ID != "7c0f6f0e/removed" {
		t.Errorf("the other recording: the store holds %v, sent %v", g.st.Keys(), g.ev.got)
	}
	if n := len(g.st.Versions(recording.IntentKey(keptPrefix))); n != 1 || g.entry(t, recording.BeganKey(keptPrefix)) != nil || len(g.held()) != 6 {
		t.Errorf("the refused one: %d intents, the store holds %v", n, g.st.Keys())
	}
}

// unsealedRig is a session of a target with one day of keeping time whose
// controller was away until the locks of its chunk had ended, and that ends
// only then, with the Remover beside its controller.
func unsealedRig(t *testing.T) (g *sessRig, rm *Remover, chunk string) {
	t.Helper()
	g = active(t, acmeNS())
	if code := g.put("typescript-0", 1, "$ ls\r\n"); code != 204 {
		t.Fatal(code)
	}
	g.update(t, &accessv1.AccessSession{}, sessKey, func(o client.Object) { o.(*accessv1.AccessSession).Spec.RetentionDays = 1 })
	s, ctx := g.session(t), context.Background()
	prefix, due := s.Status.Recording.Prefix, recording.ChunkLock(s.CreationTimestamp.Time, 1)
	chunk = prefix + "typescript-0/00000001.chunk"
	v := g.st.Versions(chunk)[0]
	for _, k := range g.st.Keys() {
		if k == chunk || strings.HasPrefix(k, recording.DueRoot) {
			g.st.Remove(k)
		}
	}
	if err := errors.Join(g.st.Put(ctx, chunk, v.Body, v.Meta, due), recording.Remind(ctx, g.st, due,
		recording.Reminder{Prefix: prefix, SessionUID: string(s.UID), Namespace: s.Namespace, Session: s.Name, KeepDays: 1})); err != nil {
		t.Fatal(err)
	}
	g.now = due.Add(time.Minute)
	rm = &Remover{Store: g.st, Sessions: g.c, Now: func() time.Time { return g.now }, Events: &sender{}}
	if rm.pass(ctx); len(g.st.Versions(chunk)) != 1 {
		t.Fatal("the recording of a session that has not ended was removed")
	}
	g.r.Signals.Post(g.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
	for range 3 {
		if _, err := g.r.Reconcile(ctx, ctrl.Request{NamespacedName: sessKey}); err != nil {
			t.Fatal(err)
		}
	}
	if s := g.session(t); s.Status.Recording.SealedAt == nil || s.Status.Recording.State != accessv1.RecordingStreaming {
		t.Fatalf("the session is not being sealed: %+v", s.Status.Recording)
	}
	return g, rm, chunk
}

// TestRemover_UnsealedCountsFromTheSeal: an unsealed recording stays for its
// keeping time from the instant its session states as the seal's, also when
// the locks of its chunks ended before; and it can still be sealed then.
func TestRemover_UnsealedCountsFromTheSeal(t *testing.T) {
	g, rm, chunk := unsealedRig(t)
	end := g.session(t).Status.Recording.SealedAt.Add(24 * time.Hour)
	back := g.now
	for _, now := range []time.Time{g.now, end.Add(-time.Second)} {
		g.now = now
		if rm.pass(context.Background()); len(g.st.Versions(chunk)) != 1 {
			t.Fatalf("removed %s before its keeping time ended", end.Sub(now))
		}
	}
	g.now = back.Add(sealRetryMax)
	if s, h := g.closing(t), g.healthy(t); s.Status.Recording.State != accessv1.RecordingSealed {
		t.Errorf("the session says %s: %s; the recording %+v", h.Reason, h.Message, s.Status.Recording)
	}
}

// TestRemover_NeverSealedInTime: a recording that was not sealed before its
// keeping time ended is removed then, and its session says that and never that
// the recording was changed.
func TestRemover_NeverSealedInTime(t *testing.T) {
	g, rm, chunk := unsealedRig(t)
	end := g.session(t).Status.Recording.SealedAt.Add(24 * time.Hour)
	g.now = end
	for range 3 {
		g.now = rm.pass(context.Background())
	}
	if len(g.st.Versions(chunk)) != 0 {
		t.Fatalf("the store holds %v", g.st.Keys())
	}
	s, h := g.closing(t), g.healthy(t)
	if s.Status.Recording.State != accessv1.RecordingFailed || h.Reason != "KeepingTimeEnded" || !strings.Contains(h.Message, events.Time(end)) {
		t.Errorf("the session says %s: %s; the recording %+v", h.Reason, h.Message, s.Status.Recording)
	}
}

// TestRemover_WhichSessionTells: only the recording's own session tells when
// its keeping time began.
func TestRemover_WhichSessionTells(t *testing.T) {
	sealed := metav1.NewTime(keptDue)
	for name, c := range map[string]struct {
		uid  string
		rec  *accessv1.RecordingStatus
		held bool
	}{
		"streaming, no instant yet": {sessUID, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming}, true},
		"being sealed":              {sessUID, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, SealedAt: &sealed}, true},
		"failed, with no instant":   {sessUID, &accessv1.RecordingStatus{State: accessv1.RecordingFailed}, false},
		"no recording":              {sessUID, nil, false},
		"another of the same name":  {"7c0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a22", &accessv1.RecordingStatus{State: accessv1.RecordingStreaming}, false},
	} {
		t.Run(name, func(t *testing.T) {
			g := newRemoverRig(t)
			g.st.Remove(keptPrefix + recording.ManifestKey)
			g.st.Remove(keptPrefix + recording.SignatureKey)
			s := &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "s-1", UID: types.UID(c.uid)}}
			s.Status.Recording = c.rec
			if err := g.c.Create(context.Background(), s); err != nil {
				t.Fatal(err)
			}
			g.now = keptDue
			g.pass()
			if held := len(g.held()) != 0; held != c.held {
				t.Errorf("the store holds %v", g.st.Keys())
			}
		})
	}
}
