package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/cortex/internal/ingest"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

const (
	passLine = "FUNCTION-TEST pass bp-cortex "
	failLine = "FUNCTION-TEST fail bp-cortex "
	// oneUpload declares the upload source hr.
	oneUpload = "models: {chat: {alias: agent-fast}}\nsources: [{id: hr, title: HR, connector: {type: upload}, access: {readers: [], managers: ['group:a']}}]\n"
)

// ftDB is a store whose answers a case scripts. Each list of states is read one entry per call;
// its last entry repeats.
type ftDB struct {
	store.Store
	mu         sync.Mutex
	connector  []string // what Source reports
	sourceErr  error
	enqueueErr map[string]error    // by job kind
	states     map[string][]string // the states of a job, by its kind
	attempts   int
	hits       string // own, none, two, other or elsewhere: what a search finds
	searchErr  error
	jobs       []store.Job // queued, in order; job-<n> is jobs[n-1]
	reads      map[string]int
	searchedBy []string
	closed     bool
}

func next(list []string, n int) string {
	if len(list) == 0 {
		return ""
	}
	return list[min(n, len(list)-1)]
}

func (f *ftDB) Ping(context.Context) error { return nil }
func (f *ftDB) Close()                     { f.closed = true }

func (f *ftDB) Source(_ context.Context, _ []string, id string) (store.SourceAccess, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads["source"]++
	if f.sourceErr != nil {
		return store.SourceAccess{}, fmt.Errorf("%w: source %s", f.sourceErr, id)
	}
	return store.SourceAccess{Connector: next(f.connector, f.reads["source"]-1)}, nil
}

func (f *ftDB) Enqueue(_ context.Context, j store.Job) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enqueueErr[j.Kind]; err != nil {
		return "", err
	}
	f.jobs = append(f.jobs, j)
	return fmt.Sprintf("job-%d", len(f.jobs)), nil
}

func (f *ftDB) Job(_ context.Context, id string) (store.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int
	if _, err := fmt.Sscanf(id, "job-%d", &n); err != nil || n < 1 || n > len(f.jobs) {
		return store.Job{}, fmt.Errorf("%w: job %s", store.ErrNotFound, id)
	}
	j := f.jobs[n-1]
	j.ID = id
	j.State = next(f.states[j.Kind], f.reads[id])
	f.reads[id]++
	j.Attempts = f.attempts
	return j, nil
}

// document is the id of the queued index job's document.
func (f *ftDB) document() string {
	for _, j := range f.jobs {
		if j.Kind == "index" {
			return j.DocumentID
		}
	}
	return ""
}

func (f *ftDB) ReadableSources(context.Context, []string) ([]string, error) {
	return []string{"hr"}, nil
}

func (f *ftDB) Search(_ context.Context, principals, sources []string, vector []float32, _ int) ([]store.Hit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(sources) != 1 || sources[0] != "hr" || len(vector) != 64 {
		return nil, fmt.Errorf("searched %v with %d values", sources, len(vector))
	}
	f.searchedBy = principals
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	own := store.Hit{ChunkID: 1, DocumentID: f.document(), SourceID: "hr"}
	other := store.Hit{ChunkID: 2, DocumentID: "other", SourceID: "hr"}
	return map[string][]store.Hit{"own": {own}, "two": {own, other}, "other": {other},
		"elsewhere": {{ChunkID: 3, DocumentID: f.document(), SourceID: "it"}}}[f.hits], nil
}

func (f *ftDB) Documents(_ context.Context, _ []string, ids []string) ([]store.Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	docs := make([]store.Document, len(ids))
	for i, id := range ids {
		source := "hr"
		if f.hits == "elsewhere" {
			source = "it"
		}
		docs[i] = store.Document{ID: id, SourceID: source}
	}
	return docs, nil
}

// ftObjects records what is put.
type ftObjects struct {
	ingest.Objects
	putErr error
	keys   []string
	texts  []string
}

func (o *ftObjects) Put(_ context.Context, key string, content io.Reader, _ int64, _ string) error {
	if o.putErr != nil {
		return o.putErr
	}
	b, err := io.ReadAll(content)
	o.keys, o.texts = append(o.keys, key), append(o.texts, string(b))
	return err
}

// vectors embeds every text as 64 values.
type vectors struct{}

func (vectors) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = make([]float32, 64)
	}
	return out, nil
}

func newFTDB() *ftDB {
	return &ftDB{connector: []string{"upload"}, states: map[string][]string{"index": {"done"}, "delete": {"done"}},
		hits: "own", reads: map[string]int{}, enqueueErr: map[string]error{}}
}

// TestFunctionTestRun runs the test against each state the processes it tests can be in. In
// want, {doc} stands for the id of the uploaded document and {object} for the key it was put
// under.
func TestFunctionTestRun(t *testing.T) {
	gone := errors.New("the connection is gone")
	for _, c := range []struct {
		name   string
		set    func(f *ftDB, o *ftObjects)
		want   string // the error; empty: none
		delete bool   // the delete job is queued
	}{
		{"passes", func(*ftDB, *ftObjects) {}, "", true},
		{"waits for the source", func(f *ftDB, _ *ftObjects) { f.connector = []string{"", "", "upload"} }, "", true},
		{"waits for a retried index job", func(f *ftDB, _ *ftObjects) {
			f.states["index"] = []string{"queued", "failed", "running", "done"}
		}, "", true},
		{"source never applied", func(f *ftDB, _ *ftObjects) { f.connector = []string{""} },
			`source hr is not applied in time (connector "")`, false},
		{"source cannot be read", func(f *ftDB, _ *ftObjects) { f.sourceErr = store.ErrNotFound },
			"source hr is not applied in time (store: not found: source hr)", false},
		{"original cannot be stored", func(_ *ftDB, o *ftObjects) { o.putErr = gone },
			"the upload failed: the connection is gone", false},
		{"index job cannot be queued", func(f *ftDB, _ *ftObjects) { f.enqueueErr["index"] = gone },
			"the upload failed: the connection is gone", false},
		{"index job dead", func(f *ftDB, _ *ftObjects) { f.states["index"] = []string{"running", "dead"}; f.attempts = 5 },
			"the index job job-1 is dead after 5 attempts", true},
		{"index job never done", func(f *ftDB, _ *ftObjects) { f.states["index"] = []string{"queued", "running"} },
			"the index job job-1 is not done in time (state running)", true},
		{"nothing found", func(f *ftDB, _ *ftObjects) { f.hits = "none" },
			"the search found [], not document {doc} alone", true},
		{"found with another document", func(f *ftDB, _ *ftObjects) { f.hits = "two" },
			"the search found [hr/{doc} hr/other], not document {doc} alone", true},
		{"found another document", func(f *ftDB, _ *ftObjects) { f.hits = "other" },
			"the search found [hr/other], not document {doc} alone", true},
		{"found in another source", func(f *ftDB, _ *ftObjects) { f.hits = "elsewhere" },
			"the search found [it/{doc}], not document {doc} alone", true},
		{"search fails", func(f *ftDB, _ *ftObjects) { f.searchErr = gone },
			"the search failed: the connection is gone", true},
		{"delete job cannot be queued", func(f *ftDB, _ *ftObjects) { f.enqueueErr["delete"] = gone },
			"the delete job of document {doc} cannot be queued: the connection is gone", false},
		{"delete job dead", func(f *ftDB, _ *ftObjects) { f.states["delete"] = []string{"dead"}; f.attempts = 1 },
			"the delete job job-2 is dead after 1 attempts", true},
		{"delete job never done", func(f *ftDB, _ *ftObjects) { f.states["delete"] = []string{"queued"} },
			"the delete job job-2 is not done in time (state queued)", true},
		{"nothing found and delete job dead", func(f *ftDB, _ *ftObjects) {
			f.hits, f.states["delete"], f.attempts = "none", []string{"dead"}, 2
		}, "the search found [], not document {doc} alone; the delete job job-2 is dead after 2 attempts", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			db, objects := newFTDB(), &ftObjects{}
			c.set(db, objects)
			ft := &functionTest{db: db, objects: objects, embedder: vectors{}, source: "hr", principal: "agent:cortex/function-test-ab12", poll: 5 * time.Millisecond}
			limit, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			cleanup, stop := context.WithTimeout(context.Background(), 600*time.Millisecond)
			defer stop()
			doc, err := ft.run(limit, cleanup)
			if doc != db.document() {
				t.Errorf("returned document %q, the index job's is %q", doc, db.document())
			}
			if c.want == "" && err != nil || c.want != "" && (err == nil || err.Error() != strings.ReplaceAll(c.want, "{doc}", doc)) {
				t.Fatalf("error %v, want %q (document %s)", err, c.want, doc)
			}
			var deletes []store.Job
			for _, j := range db.jobs {
				if j.Kind == "delete" {
					deletes = append(deletes, j)
				}
			}
			if !c.delete {
				if len(deletes) != 0 {
					t.Fatalf("queued %+v, want no delete job", deletes)
				}
				return
			}
			if len(deletes) != 1 || deletes[0].SourceID != "hr" || deletes[0].DocumentID != doc || doc == "" || len(objects.keys) != 1 {
				t.Fatalf("delete jobs %+v for document %q after the puts %q", deletes, doc, objects.keys)
			}
			var item map[string]string
			if err := json.Unmarshal(deletes[0].Item, &item); err != nil || len(item) != 1 || item["object"] != objects.keys[0] {
				t.Fatalf("the delete job's item %s (%v), want the object %q", deletes[0].Item, err, objects.keys[0])
			}
			var indexed ingest.Item
			if err := json.Unmarshal(db.jobs[0].Item, &indexed); err != nil || strings.Join(indexed.Readers, ",") != ft.principal {
				t.Fatalf("the document's readers are %q (%v), want only %s", indexed.Readers, err, ft.principal)
			}
			if objects.texts[0] != "cortex function test "+ft.principal {
				t.Fatalf("uploaded %q", objects.texts[0])
			}
			if db.searchedBy != nil && strings.Join(db.searchedBy, ",") != ft.principal {
				t.Fatalf("searched as %q, want only %s", db.searchedBy, ft.principal)
			}
		})
	}
}

// gatewayStub answers POST /v1/embeddings with 64 values for each text and records the aliases
// and keys it was called with.
func gatewayStub(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" || json.NewDecoder(r.Body).Decode(&in) != nil {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		seen = append(seen, in.Model+" "+r.Header.Get("Authorization"))
		data := make([]map[string]any, len(in.Input))
		for i := range in.Input {
			data[i] = map[string]any{"index": i, "embedding": make([]float32, 64)}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func ftFlags(t *testing.T, gateway, definitions string, more ...string) []string {
	t.Helper()
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("sk-virtual\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return append([]string{"function-test", "--database-dir", dbDir(t), "--originals-dir", t.TempDir(),
		"--embed-alias", "embed-default", "--embed-dimensions", "64", "--definitions-file", dbFile(t, definitions),
		"--model-gateway-url", gateway + "/v1", "--model-key-file", key, "--wait", "1s",
		"--pass-line", passLine, "--fail-line", failLine}, more...)
}

// TestFunctionTestReports runs the command and reads the one line it writes.
func TestFunctionTestReports(t *testing.T) {
	for _, c := range []struct {
		name string
		hits string
		code int
		want string // the line; {doc} is the uploaded document
	}{
		{"pass", "own", 0, passLine + "source hr: document {doc} was indexed, found by its text alone and deleted\n"},
		{"failure", "none", 1, failLine + "source hr: the search found [], not document {doc} alone\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, seen := gatewayStub(t)
			db, objects := newFTDB(), &ftObjects{}
			db.hits = c.hits
			var opened string
			var out bytes.Buffer
			code := run(context.Background(), ftFlags(t, srv.URL, oneUpload), &out, deps{poll: 5 * time.Millisecond,
				openBucket: func(string) (ingest.Objects, error) { return objects, nil },
				openStore: func(_ context.Context, u string, dims int) (database, error) {
					opened = fmt.Sprint(u, " ", dims)
					return db, nil
				}})
			want := strings.ReplaceAll(c.want, "{doc}", db.document())
			if code != c.code || out.String() != want || db.document() == "" {
				t.Fatalf("exit %d, wrote %q; want %d, %q", code, out.String(), c.code, want)
			}
			if opened != dbURL("cortex-function-test")+" 64" || !db.closed {
				t.Fatalf("opened %q, closed %v", opened, db.closed)
			}
			if strings.Join(*seen, ";") != "embed-default Bearer sk-virtual" {
				t.Fatalf("the gateway was called as %q", *seen)
			}
			if strings.Contains(out.String(), objects.texts[0]) {
				t.Fatal("the searched text was written")
			}
		})
	}
}

// TestFunctionTestWithoutUploadSource passes without touching the store when nothing is declared.
func TestFunctionTestWithoutUploadSource(t *testing.T) {
	var out bytes.Buffer
	code := run(context.Background(), ftFlags(t, "http://gateway.invalid", "models: {chat: {alias: agent-fast}}\nsources: []\n"), &out,
		deps{openStore: func(context.Context, string, int) (database, error) { return nil, errors.New("opened") }})
	if want := passLine + "no upload source is declared, so there is nothing to index and search\n"; code != 0 || out.String() != want {
		t.Fatalf("exit %d, wrote %q; want 0, %q", code, out.String(), want)
	}
}

// TestFunctionTestRefuses covers the flags (exit 2) and what it needs before it starts (exit 1).
func TestFunctionTestRefuses(t *testing.T) {
	srv, _ := gatewayStub(t)
	without := func(args []string, name string) []string {
		for i, a := range args {
			if a == name {
				return append(append([]string{}, args[:i]...), args[i+2:]...)
			}
		}
		t.Fatalf("no flag %s", name)
		return nil
	}
	with := func(args []string, name, value string) []string {
		out := append([]string{}, args...)
		for i, a := range out {
			if a == name {
				out[i+1] = value
				return out
			}
		}
		return append(out, name, value)
	}
	base := ftFlags(t, srv.URL, oneUpload)
	required := failLine + "--database-dir, --originals-dir, --embed-alias, --definitions-file, --pass-line and --fail-line are required\n"
	for _, c := range []struct {
		name  string
		args  []string
		store error
		code  int
		want  string // what the line starts with
	}{
		{"an argument", append(append([]string{}, base...), "extra"), nil, 2, failLine + `unexpected arguments ["extra"]` + "\n"},
		{"no database", without(base, "--database-dir"), nil, 2, required},
		{"no originals", without(base, "--originals-dir"), nil, 2, required},
		{"no alias", without(base, "--embed-alias"), nil, 2, required},
		{"no definitions", without(base, "--definitions-file"), nil, 2, required},
		{"no pass line", without(base, "--pass-line"), nil, 2, required},
		{"no fail line", without(base, "--fail-line"), nil, 2, strings.TrimPrefix(required, failLine)},
		{"63 dimensions", with(base, "--embed-dimensions", "63"), nil, 2, failLine + "--embed-dimensions 63 is not between 64 and 4096\n"},
		{"4097 dimensions", with(base, "--embed-dimensions", "4097"), nil, 2, failLine + "--embed-dimensions 4097 is not between 64 and 4096\n"},
		{"a short wait", with(base, "--wait", "999ms"), nil, 2, failLine + "--wait 999ms is not between 1s and 1h\n"},
		{"a long wait", with(base, "--wait", "61m"), nil, 2, failLine + "--wait 1h1m0s is not between 1s and 1h\n"},
		{"unknown flag", with(base, "--listen", ":8080"), nil, 2, "flag provided but not defined: -listen\n"},
		{"definitions absent", with(base, "--definitions-file", "/nonexistent/definitions.yaml"), nil, 1,
			failLine + "the definitions cannot be read: open /nonexistent/definitions.yaml: no such file or directory\n"},
		{"definitions wrong", with(base, "--definitions-file", dbFile(t, "sources: 5\n")), nil, 1, failLine + "definitions: "},
		{"database binding without host", with(base, "--database-dir", dbDir(t, "host")), nil, 1, failLine + "store: "},
		{"gateway not http", with(base, "--model-gateway-url", "ftp://gateway"), nil, 1,
			failLine + `gateway: "ftp://gateway" is not an http or https address` + "\n"},
		{"bucket", with(base, "--originals-dir", "fails"), nil, 1, failLine + "the originals bucket cannot be opened: the endpoint is not https\n"},
		{"database away", base, errors.New("the database is away"), 1, failLine + "the database is away\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			opened := false
			var out bytes.Buffer
			code := run(context.Background(), c.args, &out, deps{openBucket: bucket, poll: 5 * time.Millisecond,
				openStore: func(context.Context, string, int) (database, error) { opened = true; return nil, c.store }})
			if code != c.code || !strings.HasPrefix(out.String(), c.want) {
				t.Fatalf("exit %d, wrote %q; want %d, %q", code, out.String(), c.code, c.want)
			}
			if opened != (c.store != nil) {
				t.Fatalf("the store was opened: %v", opened)
			}
			if strings.Contains(out.String(), "pw@") {
				t.Fatalf("the database address was written: %q", out.String())
			}
		})
	}
}
