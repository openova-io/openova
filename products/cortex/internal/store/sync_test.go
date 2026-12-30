package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// The sync runs against PostgreSQL. Each subtest of TestSyncRunTable is one row of the table of
// the states of a sync run against its events, numbered as the table: the state before, the
// event, what the hub holds after and what a person sees on the sources list. A failed,
// incomplete or timed-out fetch is unknown, never empty: only row 8 removes documents.

const syncSource = "repo"

var syncDefs = []SourceDefinition{{
	ID: syncSource, Title: "Handbook", Digest: "g1", Readers: []string{"group:staff"}, Managers: []string{"user:keeper"},
	Connector: "git", Chunk: chunk512, Config: []byte(`{"url": "https://git.example.org/handbook.git", "ref": "main"}`),
}}

// otherDefs leave the git source out: applying them removes it.
var otherDefs = []SourceDefinition{{ID: "notes", Title: "Notes", Digest: "n1", Readers: []string{"group:staff"}, Connector: "upload", Chunk: chunk512}}

type syncFixture struct{ *fixture }

// reset applies the git source alone and clears the runs, jobs and documents: a row starts with
// no run.
func (s syncFixture) reset(t *testing.T) {
	t.Helper()
	if err := s.index.ApplyDefinitions(s.ctx, syncDefs); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DELETE FROM sync_run`, `DELETE FROM job`, `DELETE FROM document`,
		`UPDATE source SET state = 'idle', last_error = NULL, last_sync_at = NULL`} {
		if _, err := s.index.pool.Exec(s.ctx, q); err != nil {
			t.Fatal(err)
		}
	}
}

// start requests a run as the query process does and returns the run id and its start job.
func (s syncFixture) start(t *testing.T) (string, string) {
	t.Helper()
	jobID, err := s.query.StartSync(s.ctx, syncSource)
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.query.Job(s.ctx, jobID)
	var item SyncItem
	if err != nil || j.Kind != "sync" || j.State != "queued" || j.SourceID != syncSource || json.Unmarshal(j.Item, &item) != nil || item.Step != "start" {
		t.Fatalf("the start job = %+v (%s), %v", j, j.Item, err)
	}
	return item.RunID, jobID
}

// running requests a run and sets it running with a deadline of within.
func (s syncFixture) running(t *testing.T, within time.Duration) string {
	t.Helper()
	run, _ := s.start(t)
	if ok, err := s.index.BeginRun(s.ctx, run, "handbook-fetch-1", within); err != nil || !ok {
		t.Fatalf("BeginRun = %v, %v", ok, err)
	}
	return run
}

// count returns the integer that q selects.
func (s syncFixture) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.index.pool.QueryRow(s.ctx, q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// state returns the state of the run.
func (s syncFixture) state(t *testing.T, run string) string {
	t.Helper()
	r, err := s.index.SyncRun(s.ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	return r.State
}

// seen returns the git source as a reader sees it on the sources list.
func (s syncFixture) seen(t *testing.T) SourceStatus {
	t.Helper()
	list, err := s.query.Sources(s.ctx, []string{"group:staff"})
	if err != nil || len(list) != 1 || list[0].ID != syncSource {
		t.Fatalf("Sources = %+v, %v", list, err)
	}
	return list[0]
}

// failedWith fails unless a reader sees the source in error with a last error holding reason.
func (s syncFixture) failedWith(t *testing.T, reason string) {
	t.Helper()
	if src := s.seen(t); src.State != "error" || src.LastError == nil || !strings.Contains(*src.LastError, reason) {
		t.Errorf("the source = %+v (%v), want error with %q", src, src.LastError, reason)
	}
}

// see posts the item path with the content hash sum to the run, at most limit items.
func (s syncFixture) see(run, path, sum string, limit int) (bool, error) {
	return s.index.SeeItem(s.ctx, run, path, sum, limit, Job{Kind: "index", Item: []byte(`{"path": "` + path + `"}`)})
}

// document inserts a document of the git source for the item path with the content hash sum.
func (s syncFixture) document(t *testing.T, id, path, sum string) {
	t.Helper()
	if _, err := s.index.pool.Exec(s.ctx, `INSERT INTO document (id, source_id, external_id, title, uri, content_sha256, object_key, state, updated_at)
VALUES ($1::uuid, $2, $3, $3, 'https://git.example.org/' || $3, $4, 'obj-' || $3, 'indexed', now())`, id, syncSource, path, sum); err != nil {
		t.Fatal(err)
	}
}

const (
	keptDoc = "00000000-0000-0000-0000-0000000000b1" // a.md, seen again by the run
	goneDoc = "00000000-0000-0000-0000-0000000000b2" // b.md, no longer in the remote
)

// twoDocuments gives the source a.md and b.md.
func (s syncFixture) twoDocuments(t *testing.T) {
	t.Helper()
	s.document(t, keptDoc, "a.md", "sa")
	s.document(t, goneDoc, "b.md", "sb")
}

const (
	deleteJobs = `SELECT count(*) FROM job WHERE kind = 'delete'`
	indexJobs  = `SELECT count(*) FROM job WHERE kind = 'index' AND state = 'queued' AND source_id = 'repo'`
	documents  = `SELECT count(*) FROM document WHERE source_id = 'repo'`
)

// TestSyncStartRefusesACredentialThatIsNotASecretName: a source whose credential is a path,
// names another namespace or holds a second line opens no run; a secret name opens one.
func TestSyncStartRefusesACredentialThatIsNotASecretName(t *testing.T) {
	s := syncFixture{setup(t)}
	for _, name := range []string{"../x", "Other-Org/x", "a\nb", "docs-reader"} {
		s.reset(t)
		if _, err := s.index.pool.Exec(s.ctx, `UPDATE source SET connector_config = jsonb_set(connector_config, '{credential}', to_jsonb($1::text)) WHERE id = $2`,
			name, syncSource); err != nil {
			t.Fatal(err)
		}
		_, err := s.query.StartSync(s.ctx, syncSource)
		runs := s.count(t, `SELECT count(*) FROM sync_run`)
		switch {
		case name == "docs-reader" && (err != nil || runs != 1):
			t.Errorf("the credential %q: %v, %d runs; want one run", name, err, runs)
		case name != "docs-reader" && (!errors.Is(err, ErrBadCredential) || runs != 0):
			t.Errorf("the credential %q: %v, %d runs; want ErrBadCredential and no run", name, err, runs)
		}
	}
}

// TestSyncStartRefusesASourceThatDoesNotFetch: an upload source opens no run; a web source opens
// one, as a git source does.
func TestSyncStartRefusesASourceThatDoesNotFetch(t *testing.T) {
	s := syncFixture{setup(t)}
	for _, connector := range []string{"upload", "web"} {
		s.reset(t)
		if _, err := s.index.pool.Exec(s.ctx, `UPDATE source SET connector = $1 WHERE id = $2`, connector, syncSource); err != nil {
			t.Fatal(err)
		}
		_, err := s.query.StartSync(s.ctx, syncSource)
		runs := s.count(t, `SELECT count(*) FROM sync_run`)
		switch {
		case connector == "web" && (err != nil || runs != 1):
			t.Errorf("a web source: %v, %d runs; want one run", err, runs)
		case connector == "upload" && (!errors.Is(err, ErrNotFetched) || runs != 0):
			t.Errorf("an upload source: %v, %d runs; want ErrNotFetched and no run", err, runs)
		}
	}
}

// TestSeeItemHoldsItsLimitUnderConcurrency: posts of one run at the same moment never record
// more items than the limit: the run's row is taken FOR UPDATE, so they take their turns.
func TestSeeItemHoldsItsLimitUnderConcurrency(t *testing.T) {
	s := syncFixture{setup(t)}
	const limit, posts = 5, 24
	for round := 0; round < 5; round++ {
		s.reset(t)
		run := s.running(t, time.Hour)
		gate := make(chan struct{})
		var wg sync.WaitGroup
		var mu sync.Mutex
		admitted, full := 0, 0
		for i := 0; i < posts; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-gate
				fresh, err := s.see(run, fmt.Sprintf("f%d.md", i), "s", limit)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case fresh && err == nil:
					admitted++
				case errors.Is(err, ErrRunFull):
					full++
				default:
					t.Errorf("SeeItem = %v, %v", fresh, err)
				}
			}()
		}
		close(gate)
		wg.Wait()
		if n := s.count(t, `SELECT count(*) FROM sync_seen WHERE run_id = $1::uuid`, run); admitted != limit || full != posts-limit || n != limit {
			t.Fatalf("round %d: %d admitted, %d full, %d seen; want %d admitted and %d seen", round, admitted, full, n, limit, limit)
		}
	}
}

func TestSyncRunTable(t *testing.T) {
	s := syncFixture{setup(t)}

	t.Run("1", func(t *testing.T) { // none, start: run requested, one sync job queued
		s.reset(t)
		run, _ := s.start(t)
		r, err := s.index.SyncRun(s.ctx, run)
		if err != nil || r.State != "requested" || r.SourceID != syncSource || r.Connector != "git" || !strings.Contains(string(r.Config), "handbook.git") || !r.Deadline.IsZero() {
			t.Errorf("SyncRun = %+v, %v", r, err)
		}
		if n := s.count(t, `SELECT count(*) FROM job WHERE kind = 'sync' AND state = 'queued'`); n != 1 {
			t.Errorf("%d sync jobs, want 1", n)
		}
		if src := s.seen(t); src.State != "idle" {
			t.Errorf("the source = %+v, want idle until the index process takes the job", src)
		}
		if _, err := s.query.StartSync(s.ctx, "absent"); !errors.Is(err, ErrNotFound) {
			t.Errorf("StartSync of an absent source: %v, want ErrNotFound", err)
		}
	})

	t.Run("2", func(t *testing.T) { // requested, the index process takes the job: running, check due at the deadline
		s.reset(t)
		run := s.running(t, time.Hour)
		r, err := s.index.SyncRun(s.ctx, run)
		if err != nil || r.State != "running" || r.JobName != "handbook-fetch-1" || time.Until(r.Deadline) < 50*time.Minute || time.Until(r.Deadline) > time.Hour {
			t.Errorf("SyncRun = %+v, %v", r, err)
		}
		if n := s.count(t, `SELECT count(*) FROM job j JOIN sync_run r ON r.id::text = j.item->>'runId'
  WHERE j.kind = 'sync' AND j.item->>'step' = 'check' AND j.not_before = r.deadline AND r.id = $1::uuid`, run); n != 1 {
			t.Errorf("%d check jobs due at the deadline, want 1", n)
		}
		if src := s.seen(t); src.State != "syncing" {
			t.Errorf("the source = %+v, want syncing", src)
		}
		if ok, err := s.index.BeginRun(s.ctx, run, "handbook-fetch-2", time.Hour); ok || err != nil {
			t.Errorf("a second BeginRun = %v, %v; want false", ok, err)
		}
	})

	t.Run("3", func(t *testing.T) { // requested, the Job posts: refused, nothing changes
		s.reset(t)
		run, _ := s.start(t)
		if _, err := s.see(run, "a.md", "sa", 10); !errors.Is(err, ErrRunClosed) {
			t.Errorf("SeeItem on a requested run: %v, want ErrRunClosed", err)
		}
		if st, err := s.index.CompleteRun(s.ctx, run, 0); st != "requested" || err != nil {
			t.Errorf("CompleteRun on a requested run = %q, %v", st, err)
		}
		if ok, err := s.index.EndRun(s.ctx, run, "failed", "x"); ok || err != nil {
			t.Errorf("EndRun on a requested run = %v, %v", ok, err)
		}
		if st := s.state(t, run); st != "requested" || s.count(t, `SELECT count(*) FROM sync_seen`) != 0 || s.seen(t).State != "idle" {
			t.Errorf("the run is %s after the refused posts", st)
		}
	})

	t.Run("4", func(t *testing.T) { // requested, a second start: refused
		s.reset(t)
		s.start(t)
		if _, err := s.query.StartSync(s.ctx, syncSource); !errors.Is(err, ErrSyncRunning) {
			t.Errorf("a second StartSync: %v, want ErrSyncRunning", err)
		}
		if n := s.count(t, `SELECT count(*) FROM sync_run`); n != 1 {
			t.Errorf("%d runs, want 1", n)
		}
	})

	t.Run("5", func(t *testing.T) { // requested, the source is removed: the run goes with it
		s.reset(t)
		run, _ := s.start(t)
		if err := s.index.ApplyDefinitions(s.ctx, otherDefs); err != nil {
			t.Fatal(err)
		}
		if _, err := s.index.SyncRun(s.ctx, run); !errors.Is(err, ErrNotFound) {
			t.Errorf("SyncRun of a removed source's run: %v, want ErrNotFound", err)
		}
		if ok, err := s.index.BeginRun(s.ctx, run, "handbook-fetch-1", time.Hour); ok || err != nil {
			t.Errorf("BeginRun of a removed source's run = %v, %v; want false", ok, err)
		}
	})

	t.Run("6", func(t *testing.T) { // running, the Job posts an item: seen once, one index job; bounded
		s.reset(t)
		s.document(t, keptDoc, "a.md", "sa")
		run := s.running(t, time.Hour)
		if fresh, err := s.see(run, "c.md", "sc", 2); !fresh || err != nil {
			t.Fatalf("SeeItem of a new item = %v, %v", fresh, err)
		}
		if fresh, err := s.see(run, "a.md", "sa", 2); fresh || err != nil {
			t.Errorf("SeeItem of an unchanged item = %v, %v; want false, nothing queued", fresh, err)
		}
		if n := s.count(t, indexJobs); n != 1 {
			t.Errorf("%d index jobs, want 1", n)
		}
		if _, err := s.see(run, "d.md", "sd", 2); !errors.Is(err, ErrRunFull) {
			t.Errorf("a third item past the bound of 2: %v, want ErrRunFull", err)
		}
		if n := s.count(t, `SELECT count(*) FROM sync_seen WHERE run_id = $1::uuid`, run); n != 2 {
			t.Errorf("%d seen items, want 2", n)
		}
	})

	t.Run("7", func(t *testing.T) { // running, the same item twice: one seen row, one index job
		s.reset(t)
		run := s.running(t, time.Hour)
		for i, want := range []bool{true, false} {
			if fresh, err := s.see(run, "c.md", "sc", 10); fresh != want || err != nil {
				t.Errorf("post %d of the item = %v, %v; want %v", i+1, fresh, err, want)
			}
		}
		if n, m := s.count(t, `SELECT count(*) FROM sync_seen`), s.count(t, indexJobs); n != 1 || m != 1 {
			t.Errorf("%d seen rows and %d index jobs, want 1 and 1", n, m)
		}
	})

	t.Run("8", func(t *testing.T) { // running, complete with the count seen: posted, the unseen removed
		s.reset(t)
		s.twoDocuments(t)
		run := s.running(t, time.Hour)
		if _, err := s.see(run, "a.md", "sa", 10); err != nil {
			t.Fatal(err)
		}
		if st, err := s.index.CompleteRun(s.ctx, run, 1); st != "posted" || err != nil {
			t.Fatalf("CompleteRun = %q, %v", st, err)
		}
		if n := s.count(t, `SELECT count(*) FROM job WHERE kind = 'delete' AND document_id = $1::uuid AND item->>'object' = 'obj-b.md'`, goneDoc); n != 1 || s.count(t, deleteJobs) != 1 {
			t.Errorf("%d delete jobs for b.md of %d, want the one", n, s.count(t, deleteJobs))
		}
		if r, err := s.index.SyncRun(s.ctx, run); err != nil || r.State != "posted" || r.Items != 1 {
			t.Errorf("SyncRun = %+v, %v", r, err)
		}
		if src := s.seen(t); src.State != "idle" || src.LastSyncAt == nil || src.LastError != nil {
			t.Errorf("the source = %+v, want idle with a last sync", src)
		}
		if n := s.count(t, `SELECT count(*) FROM sync_seen`); n != 0 {
			t.Errorf("%d seen rows kept after the run ended", n)
		}
	})

	t.Run("9", func(t *testing.T) { // running, complete with another count: failed incomplete, nothing removed
		s.reset(t)
		s.twoDocuments(t)
		run := s.running(t, time.Hour)
		if _, err := s.see(run, "a.md", "sa", 10); err != nil {
			t.Fatal(err)
		}
		if st, err := s.index.CompleteRun(s.ctx, run, 2); st != "failed" || err != nil {
			t.Fatalf("CompleteRun with a count of 2 = %q, %v", st, err)
		}
		if n := s.count(t, deleteJobs); n != 0 {
			t.Errorf("an incomplete run queued %d delete jobs", n)
		}
		s.failedWith(t, "incomplete")
		if src := s.seen(t); src.LastSyncAt != nil {
			t.Errorf("an incomplete run set the last sync %v", src.LastSyncAt)
		}
	})

	t.Run("10", func(t *testing.T) { // running, the Job posts failed: failed, nothing removed
		s.reset(t)
		s.twoDocuments(t)
		run := s.running(t, time.Hour)
		const reason = "refused by rule 3: the address is not public"
		if ok, err := s.index.EndRun(s.ctx, run, "failed", reason); !ok || err != nil {
			t.Fatalf("EndRun = %v, %v", ok, err)
		}
		if st, n, d := s.state(t, run), s.count(t, deleteJobs), s.count(t, documents); st != "failed" || n != 0 || d != 2 {
			t.Errorf("after a failed post: run %s, %d delete jobs, %d documents; want failed, 0, 2", st, n, d)
		}
		s.failedWith(t, reason)
		if _, err := s.index.EndRun(s.ctx, run, "posted", ""); err == nil {
			t.Error("EndRun with the state posted passed")
		}
	})

	t.Run("11", func(t *testing.T) { // running, the Job never posts: timed_out at the deadline, nothing removed
		s.reset(t)
		s.twoDocuments(t)
		run := s.running(t, time.Hour)
		if ok, err := s.index.EndRun(s.ctx, run, "timed_out", "late"); ok || err != nil {
			t.Errorf("EndRun timed_out before the deadline = %v, %v; want false", ok, err)
		}
		if _, err := s.index.pool.Exec(s.ctx, `UPDATE sync_run SET deadline = now() - interval '1 second' WHERE id = $1::uuid`, run); err != nil {
			t.Fatal(err)
		}
		const reason = "the fetch did not report before its deadline"
		if ok, err := s.index.EndRun(s.ctx, run, "timed_out", reason); !ok || err != nil {
			t.Fatalf("EndRun timed_out after the deadline = %v, %v", ok, err)
		}
		if st, n, d := s.state(t, run), s.count(t, deleteJobs), s.count(t, documents); st != "timed_out" || n != 0 || d != 2 {
			t.Errorf("after the deadline: run %s, %d delete jobs, %d documents; want timed_out, 0, 2", st, n, d)
		}
		s.failedWith(t, reason)
	})

	t.Run("12", func(t *testing.T) { // running, a second start: refused
		s.reset(t)
		s.running(t, time.Hour)
		if _, err := s.query.StartSync(s.ctx, syncSource); !errors.Is(err, ErrSyncRunning) {
			t.Errorf("StartSync beside a running run: %v, want ErrSyncRunning", err)
		}
	})

	t.Run("13", func(t *testing.T) { // running, the source is removed: later posts find no run
		s.reset(t)
		run := s.running(t, time.Hour)
		if err := s.index.ApplyDefinitions(s.ctx, otherDefs); err != nil {
			t.Fatal(err)
		}
		if _, err := s.see(run, "a.md", "sa", 10); !errors.Is(err, ErrRunClosed) {
			t.Errorf("SeeItem after the removal: %v, want ErrRunClosed", err)
		}
		if _, err := s.index.CompleteRun(s.ctx, run, 0); !errors.Is(err, ErrNotFound) {
			t.Errorf("CompleteRun after the removal: %v, want ErrNotFound", err)
		}
		for _, state := range []string{"failed", "timed_out"} {
			if ok, err := s.index.EndRun(s.ctx, run, state, "x"); ok || err != nil {
				t.Errorf("EndRun %s after the removal = %v, %v", state, ok, err)
			}
		}
	})

	t.Run("14", func(t *testing.T) { // posted, complete again: a duplicate post equals one post
		s.reset(t)
		s.twoDocuments(t)
		run := s.running(t, time.Hour)
		if _, err := s.see(run, "a.md", "sa", 10); err != nil {
			t.Fatal(err)
		}
		if st, err := s.index.CompleteRun(s.ctx, run, 1); st != "posted" || err != nil {
			t.Fatalf("CompleteRun = %q, %v", st, err)
		}
		at := s.seen(t).LastSyncAt
		for _, count := range []int{1, 0} {
			if st, err := s.index.CompleteRun(s.ctx, run, count); st != "posted" || err != nil {
				t.Errorf("CompleteRun %d again = %q, %v", count, st, err)
			}
		}
		if n, again := s.count(t, deleteJobs), s.seen(t).LastSyncAt; n != 1 || at == nil || again == nil || !again.Equal(*at) {
			t.Errorf("after the repeated posts: %d delete jobs, last sync %v then %v", n, at, again)
		}
	})

	t.Run("15", func(t *testing.T) { // posted, failed or timed_out, start: a new run requested
		s.reset(t)
		posted := s.running(t, time.Hour)
		if st, err := s.index.CompleteRun(s.ctx, posted, 0); st != "posted" || err != nil {
			t.Fatalf("CompleteRun = %q, %v", st, err)
		}
		failed := s.running(t, time.Hour)
		if ok, err := s.index.EndRun(s.ctx, failed, "failed", "x"); !ok || err != nil {
			t.Fatalf("EndRun = %v, %v", ok, err)
		}
		late := s.running(t, 0)
		if ok, err := s.index.EndRun(s.ctx, late, "timed_out", "y"); !ok || err != nil {
			t.Fatalf("EndRun timed_out = %v, %v", ok, err)
		}
		fresh, _ := s.start(t)
		for run, want := range map[string]string{posted: "posted", failed: "failed", late: "timed_out", fresh: "requested"} {
			if st := s.state(t, run); st != want {
				t.Errorf("run %s is %s, want %s", run, st, want)
			}
		}
	})

	t.Run("16", func(t *testing.T) { // failed or timed_out, a late post: unchanged
		s.reset(t)
		failed := s.running(t, time.Hour)
		if ok, err := s.index.EndRun(s.ctx, failed, "failed", "first"); !ok || err != nil {
			t.Fatalf("EndRun = %v, %v", ok, err)
		}
		late := s.running(t, 0)
		if ok, err := s.index.EndRun(s.ctx, late, "timed_out", "second"); !ok || err != nil {
			t.Fatalf("EndRun timed_out = %v, %v", ok, err)
		}
		for run, want := range map[string]string{failed: "failed", late: "timed_out"} {
			if _, err := s.see(run, "a.md", "sa", 10); !errors.Is(err, ErrRunClosed) {
				t.Errorf("SeeItem on a %s run: %v, want ErrRunClosed", want, err)
			}
			if st, err := s.index.CompleteRun(s.ctx, run, 0); st != want || err != nil {
				t.Errorf("CompleteRun on a %s run = %q, %v", want, st, err)
			}
			if ok, err := s.index.EndRun(s.ctx, run, "failed", "again"); ok || err != nil {
				t.Errorf("EndRun failed on a %s run = %v, %v", want, ok, err)
			}
		}
		s.failedWith(t, "second")
		if n := s.count(t, deleteJobs); n != 0 {
			t.Errorf("the late posts queued %d delete jobs", n)
		}
	})
}
