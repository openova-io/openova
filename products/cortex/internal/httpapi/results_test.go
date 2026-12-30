package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/openova-io/openova/products/cortex/internal/auth"
	"github.com/openova-io/openova/products/cortex/internal/ingest"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

// runFake keeps sync runs as the store does: an item is recorded once per run, a run holds at
// most limit items, a complete run of all its items is posted and one of fewer is failed, and
// only a running run takes a post.
type runFake struct {
	runs  map[string]*store.SyncRun
	seen  map[string]map[string]string // run -> external id -> sum
	jobs  []store.Job
	ended map[string]string // run -> reason
}

func (m *runFake) SyncRun(_ context.Context, id string) (store.SyncRun, error) {
	r, ok := m.runs[id]
	if !ok {
		return store.SyncRun{}, store.ErrNotFound
	}
	return *r, nil
}
func (m *runFake) SeeItem(_ context.Context, id, ext, sum string, limit int, job store.Job) (bool, error) {
	if m.runs[id].State != "running" {
		return false, store.ErrRunClosed
	}
	if m.seen[id] == nil {
		m.seen[id] = map[string]string{}
	}
	if _, ok := m.seen[id][ext]; ok {
		return false, nil
	}
	if len(m.seen[id]) >= limit {
		return false, store.ErrRunFull
	}
	m.seen[id][ext] = sum
	m.jobs = append(m.jobs, job)
	return true, nil
}
func (m *runFake) CompleteRun(_ context.Context, id string, count int) (string, error) {
	if count != len(m.seen[id]) {
		m.runs[id].State = "failed"
		return "failed", nil
	}
	m.runs[id].State = "posted"
	return "posted", nil
}
func (m *runFake) EndRun(_ context.Context, id, state, reason string) (bool, error) {
	if m.runs[id].State != "running" {
		return false, nil
	}
	m.runs[id].State, m.ended[id] = state, reason
	return true, nil
}

const (
	fetchSA  = "system:serviceaccount:org-acme:cortex-fetch"
	fetchJob = "cortex-fetch-ab12cd34"
	runID    = "00000000-0000-4000-8000-0000000000a1"
)

type resultsFixture struct {
	*fixture
	x    *Results
	runs *runFake
	logs *bytes.Buffer
}

func newResultsFixture(t *testing.T, maxItems int) *resultsFixture {
	t.Helper()
	f := newFixture(t)
	set, _ := json.Marshal(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k1",
		"n": b64(f.key.N.Bytes()), "e": b64(big.NewInt(int64(f.key.E)).Bytes())}}})
	checker, err := auth.New(auth.Config{Issuer: issuer, Keys: func(context.Context) ([]byte, error) { return set, nil }})
	if err != nil {
		t.Fatal(err)
	}
	runs := &runFake{runs: map[string]*store.SyncRun{runID: {ID: runID, SourceID: "repo", State: "running", JobName: fetchJob, Connector: "git"}},
		seen: map[string]map[string]string{}, ended: map[string]string{}}
	logs := &bytes.Buffer{}
	return &resultsFixture{fixture: f, runs: runs, logs: logs, x: &Results{Auth: checker, Runs: runs, Objects: f.objects,
		Subject: fetchSA, MaxItems: maxItems, MaxItemBytes: 1 << 10, Log: slog.New(slog.NewJSONHandler(logs, nil))}}
}

// fetchToken is a projected token of the fetch service account; more overrides its claims.
func (r *resultsFixture) fetchToken(t *testing.T, more map[string]any) string {
	claims := map[string]any{"aud": []string{FetchAudience}, "sub": fetchSA, "groups": nil,
		"kubernetes.io": map[string]any{"namespace": "org-acme", "pod": map[string]string{"name": fetchJob + "-x7k2q"}}}
	for k, v := range more {
		claims[k] = v
	}
	return r.token(t, claims)
}

func (r *resultsFixture) post(t *testing.T, token string, body any) (int, string) {
	t.Helper()
	b, _ := json.Marshal(body)
	w := r.call(t, r.x.Handler(), http.MethodPost, ResultsPath, token, string(b))
	return w.Code, strings.TrimSpace(w.Body.String())
}

func item(p, content string) map[string]any {
	return map[string]any{"run": runID, "item": map[string]any{"path": p, "content": []byte(content)}}
}

// closingRuns reads its run as running, but the run closes before an item is recorded.
type closingRuns struct{ *runFake }

func (closingRuns) SeeItem(context.Context, string, string, string, int, store.Job) (bool, error) {
	return false, store.ErrRunClosed
}

// TestResultsRefusedItemIsNotStored: the run records an item before it is stored, so an item it
// refuses, past its limit or after it closed, leaves no object in the originals bucket.
func TestResultsRefusedItemIsNotStored(t *testing.T) {
	r := newResultsFixture(t, 1)
	tok := r.fetchToken(t, nil)
	if code, body := r.post(t, tok, item("a.md", "first")); code != http.StatusNoContent || len(r.objects) != 1 {
		t.Fatalf("the first item: %d %s, %d objects", code, body, len(r.objects))
	}
	if code, _ := r.post(t, tok, item("b.md", "second")); code != http.StatusForbidden || len(r.objects) != 1 {
		t.Errorf("the item past the limit: %d, %d objects; want 403 and the first object alone", code, len(r.objects))
	}
	c := newResultsFixture(t, 10)
	c.x.Runs = closingRuns{c.runs}
	if code, _ := c.post(t, c.fetchToken(t, nil), item("a.md", "late")); code != http.StatusForbidden || len(c.objects) != 0 {
		t.Errorf("the item of a run that closed: %d, %d objects; want 403 and no object", code, len(c.objects))
	}
}

var uuidForm = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// TestResultsKnowTheirCaller: a post is taken only with the fetch service account's token for
// the internal audience, from a pod of the run's own Job, for a running run. Every other caller
// meets the same opaque 403; the check is logged without the token or the body, and counted.
func TestResultsKnowTheirCaller(t *testing.T) {
	r := newResultsFixture(t, 10)
	const marker = "body-text-3c9e"
	refused := map[string]struct {
		token string
		body  any
	}{
		"no token":                   {"", item("a.md", marker)},
		"the user audience":          {r.fetchToken(t, map[string]any{"aud": "cortex"}), item("a.md", marker)},
		"a user token":               {r.token(t, nil), item("a.md", marker)},
		"another Organization's job": {r.fetchToken(t, map[string]any{"sub": "system:serviceaccount:org-other:cortex-fetch"}), item("a.md", marker)},
		"another service account":    {r.fetchToken(t, map[string]any{"sub": "system:serviceaccount:org-acme:default"}), item("a.md", marker)},
		"another Job's pod": {r.fetchToken(t, map[string]any{"kubernetes.io": map[string]any{"pod": map[string]string{"name": "cortex-fetch-ffffffff-x7k2q"}}}),
			item("a.md", marker)},
		"a pod named longer": {r.fetchToken(t, map[string]any{"kubernetes.io": map[string]any{"pod": map[string]string{"name": fetchJob + "-x7k2q-z"}}}),
			item("a.md", marker)},
		"no pod":        {r.fetchToken(t, map[string]any{"kubernetes.io": map[string]any{}}), item("a.md", marker)},
		"another run":   {r.fetchToken(t, nil), map[string]any{"run": "00000000-0000-4000-8000-0000000000ff", "item": map[string]any{"path": "a.md", "content": []byte(marker)}}},
		"two kinds":     {r.fetchToken(t, nil), map[string]any{"run": runID, "complete": map[string]int{"count": 0}, "failed": map[string]string{"reason": marker}}},
		"no kind":       {r.fetchToken(t, nil), map[string]any{"run": runID}},
		"an extra key":  {r.fetchToken(t, nil), map[string]any{"run": runID, "complete": map[string]int{"count": 0}, "exec": marker}},
		"a large body":  {r.fetchToken(t, nil), item("a.md", strings.Repeat("x", 80<<10)+marker)},
		"not an object": {r.fetchToken(t, nil), []string{marker}},
	}
	for what, c := range refused {
		code, body := r.post(t, c.token, c.body)
		if code != http.StatusForbidden || body != `{"error":"refused"}` {
			t.Errorf("%s: %d %s, want the opaque 403", what, code, body)
		}
	}
	if len(r.runs.jobs) != 0 || len(r.objects) != 0 || r.runs.runs[runID].State != "running" {
		t.Fatalf("a refused post changed something: jobs %v objects %d state %s", r.runs.jobs, len(r.objects), r.runs.runs[runID].State)
	}
	logged := r.logs.String()
	if strings.Contains(logged, marker) || strings.Contains(logged, r.fetchToken(t, nil)[:40]) || strings.Count(logged, `"check":`) != len(refused) {
		t.Errorf("the log of the refusals: %s", logged)
	}
	var m bytes.Buffer
	r.x.WriteMetrics(&m)
	for _, line := range []string{`reason="token"} 3`, `reason="subject"} 2`, `reason="pod"} 3`, `reason="run"} 1`, `reason="body"} 5`} {
		if !strings.Contains(m.String(), "cortex_fetch_results_refused_total{"+line) {
			t.Errorf("the counters lack %s: %s", line, m.String())
		}
	}
}

// TestResultsStoreAndEnd: an item is stored and queued once however often it is posted; an item
// the rules refuse is answered and not stored; the end of a whole fetch posts the run, of a
// partial one fails it; a run that ended takes no more posts.
func TestResultsStoreAndEnd(t *testing.T) {
	r := newResultsFixture(t, 10)
	tok := r.fetchToken(t, nil)
	for i := 0; i < 2; i++ {
		if code, body := r.post(t, tok, item("docs/guide.md", "# Guide\n")); code != http.StatusNoContent {
			t.Fatalf("post %d of an item: %d %s", i+1, code, body)
		}
	}
	if len(r.runs.jobs) != 1 || len(r.objects) != 1 {
		t.Fatalf("a duplicate post counted twice: jobs %d objects %d", len(r.runs.jobs), len(r.objects))
	}
	job := r.runs.jobs[0]
	var it ingest.Item
	if err := json.Unmarshal(job.Item, &it); err != nil || job.Kind != "index" || !uuidForm.MatchString(job.DocumentID) ||
		job.DocumentID != DocumentID("repo", "git:docs/guide.md") || it.ExternalID != "git:docs/guide.md" || it.Title != "guide.md" ||
		it.Object != job.DocumentID+"/"+it.SHA256 || r.objects[it.Object] != "# Guide\n" || it.MediaType != "text/plain" {
		t.Fatalf("the queued job: %+v %+v", job, it)
	}
	if DocumentID("other", "git:docs/guide.md") == job.DocumentID {
		t.Error("two sources share a document id")
	}
	// A page of a web run is named by its own connector.
	w := newResultsFixture(t, 10)
	w.runs.runs[runID].Connector = "web"
	if code, body := w.post(t, w.fetchToken(t, nil), item("docs.example.com/guide", "Guide")); code != http.StatusNoContent || len(w.runs.jobs) != 1 {
		t.Fatalf("a page of a web run: %d %s", code, body)
	}
	var page ingest.Item
	if err := json.Unmarshal(w.runs.jobs[0].Item, &page); err != nil || page.ExternalID != "web:docs.example.com/guide" ||
		w.runs.jobs[0].DocumentID != DocumentID("repo", "web:docs.example.com/guide") || page.Title != "guide" {
		t.Fatalf("the queued page: %+v %+v", w.runs.jobs[0], page)
	}
	// Text that begins like markup is text: the page of the element <div> is taken, not skipped.
	if code, body := w.post(t, w.fetchToken(t, nil), item("docs.example.com/div", "<div>: The Content Division element - HTML | MDN\n")); code != http.StatusNoContent ||
		len(w.runs.jobs) != 2 {
		t.Fatalf("a page whose text begins with <div>: %d %s", code, body)
	}
	// A web run is held to the web rule: a NUL byte or bytes that are not UTF-8 are not text.
	for what, content := range map[string]string{"a NUL byte": "a\x00b\n", "not UTF-8": "caf\xe9\n"} {
		if code, body := w.post(t, w.fetchToken(t, nil), item("docs.example.com/bad", content)); code != http.StatusUnprocessableEntity ||
			!strings.Contains(body, `"not-text"`) || len(w.runs.jobs) != 2 {
			t.Errorf("%s on a web run: %d %s", what, code, body)
		}
	}
	for what, c := range map[string]struct {
		body any
		code string
	}{
		"a path out of the tree": {item("../etc/passwd", "x"), `"bad-path"`},
		"an absolute path":       {item("/etc/passwd", "x"), `"bad-path"`},
		"a binary file":          {item("a.bin", "\x00\x01\x02"), `"not-text"`},
		"binary after markup":    {item("a.htm", "<p>\x00\x01\x02"), `"not-text"`},
		// A git run keeps the git rule: an .html file and the text of a page are not text there.
		"an html file of a git run": {item("page.html", "<html><body><p>Guide</p></body></html>\n"), `"not-text"`},
		"page text on a git run":    {item("div.txt", "<div>: The Content Division element - HTML | MDN\n"), `"not-text"`},
		"a file over the bound":     {item("big.md", strings.Repeat("x", 1<<10+1)), `"too-large"`},
	} {
		if code, body := r.post(t, tok, c.body); code != http.StatusUnprocessableEntity || !strings.Contains(body, c.code) {
			t.Errorf("%s: %d %s", what, code, body)
		}
	}
	if len(r.runs.jobs) != 1 || len(r.objects) != 1 {
		t.Fatalf("a refused item was stored: jobs %d objects %d", len(r.runs.jobs), len(r.objects))
	}
	if code, body := r.post(t, tok, map[string]any{"run": runID, "complete": map[string]int{"count": 1}}); code != http.StatusNoContent {
		t.Fatalf("the end of a whole fetch: %d %s", code, body)
	}
	if code, _ := r.post(t, tok, map[string]any{"run": runID, "complete": map[string]int{"count": 1}}); code != http.StatusNoContent {
		t.Errorf("the end posted again: %d", code)
	}
	if code, _ := r.post(t, tok, item("late.md", "late")); code != http.StatusForbidden || len(r.runs.jobs) != 1 {
		t.Errorf("a posted run took an item: %d", code)
	}

	p := newResultsFixture(t, 10)
	tok = p.fetchToken(t, nil)
	_, _ = p.post(t, tok, item("a.md", "a"))
	if code, body := p.post(t, tok, map[string]any{"run": runID, "complete": map[string]int{"count": 2}}); code != http.StatusConflict || !strings.Contains(body, `"incomplete"`) ||
		p.runs.runs[runID].State != "failed" {
		t.Errorf("the end of a partial fetch: %d %s %s", code, body, p.runs.runs[runID].State)
	}
	if code, _ := p.post(t, tok, map[string]any{"run": runID, "complete": map[string]int{"count": 1}}); code != http.StatusForbidden {
		t.Errorf("a failed run was completed by a replay: %d", code)
	}
}

// TestResultsOfARunNotRunning: a run that has not begun or has ended takes no post, not even a
// repeated failure; each post meets the opaque 403 and changes nothing.
func TestResultsOfARunNotRunning(t *testing.T) {
	for _, run := range []store.SyncRun{
		{ID: runID, SourceID: "repo", State: "requested"},
		{ID: runID, SourceID: "repo", State: "failed", JobName: fetchJob},
		{ID: runID, SourceID: "repo", State: "timed_out", JobName: fetchJob},
	} {
		r := newResultsFixture(t, 10)
		*r.runs.runs[runID] = run
		tok := r.fetchToken(t, nil)
		for what, body := range map[string]any{
			"an item":   item("a.md", "a"),
			"the end":   map[string]any{"run": runID, "complete": map[string]int{"count": 0}},
			"a failure": map[string]any{"run": runID, "failed": map[string]string{"reason": "late"}},
		} {
			if code, got := r.post(t, tok, body); code != http.StatusForbidden || got != `{"error":"refused"}` {
				t.Errorf("%s on a %s run: %d %s, want the opaque 403", what, run.State, code, got)
			}
		}
		if r.runs.runs[runID].State != run.State || len(r.runs.jobs) != 0 || len(r.objects) != 0 || len(r.runs.ended) != 0 {
			t.Errorf("a post changed a %s run: %+v, jobs %d", run.State, r.runs.runs[runID], len(r.runs.jobs))
		}
	}
}

// TestResultsFailAndBound: a failure ends the run with a readable reason of one bounded line; a
// run that would hold more than its bound of items fails.
func TestResultsFailAndBound(t *testing.T) {
	r := newResultsFixture(t, 10)
	reason := "rule 3:\naddress\x1b[31m refused " + strings.Repeat("é", 400)
	if code, body := r.post(t, r.fetchToken(t, nil), map[string]any{"run": runID, "failed": map[string]string{"reason": reason}}); code != http.StatusNoContent {
		t.Fatalf("a failure: %d %s", code, body)
	}
	got := r.runs.ended[runID]
	if r.runs.runs[runID].State != "failed" || !strings.HasPrefix(got, "fetch: rule 3: address") || strings.ContainsAny(got, "\n\x1b") ||
		utf8.RuneCountInString(got) != len("fetch: ")+maxReason {
		t.Errorf("the reason the source shows: %q", got)
	}

	b := newResultsFixture(t, 1)
	tok := b.fetchToken(t, nil)
	_, _ = b.post(t, tok, item("a.md", "a"))
	if code, body := b.post(t, tok, item("b.md", "b")); code != http.StatusForbidden || b.runs.runs[runID].State != "failed" ||
		b.runs.ended[runID] != "fetch: more than 1 items" {
		t.Errorf("the item past the bound: %d %s %q", code, body, b.runs.ended[runID])
	}
}
