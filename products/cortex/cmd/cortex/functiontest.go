package main

// The function test of the chart, run by helm test:
//
//	cortex function-test --database-dir <folder> --originals-dir <folder> --embed-alias <alias>
//	    --embed-dimensions <64..4096> --definitions-file <file> --pass-line <text> --fail-line <text>
//	    [--model-gateway-url <address>] [--model-key-file <file>] [--wait 240s]
//
// It proves that the hub finds what it indexed. As a principal of its own,
// agent:cortex/function-test-<random>, it uploads a short text to the first upload source of
// the definitions, waits for the index process to index it, searches that source for the text
// and expects exactly that document back. Then it queues the delete job of the document, as
// DELETE /v1/documents/{id} does, and waits for it, whether the search passed or not.
//
// It connects with the role cortex_query, as the query process does, and never migrates: the
// processes it tests do that. It waits for them (the source applied by the definitions loader,
// each job done) for at most --wait in all; the chart sets it 60 seconds under the pod's
// deadline. The delete job has deleteWait of its own after that.
//
// It writes one line: --pass-line or --fail-line followed by what it found. It never writes the
// text it searched or a database address. With no upload source declared it passes and says so.
//
// Exit codes: 0 passed; 1 failed; 2 a wrong flag.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/openova-io/openova/products/cortex/internal/definitions"
	"github.com/openova-io/openova/products/cortex/internal/gateway"
	"github.com/openova-io/openova/products/cortex/internal/ingest"
	"github.com/openova-io/openova/products/cortex/internal/search"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

// deleteWait is how long the function test waits for the delete job of its document.
const deleteWait = 30 * time.Second

// openQueryRole opens the store as cortex_query without migrating it.
func openQueryRole(ctx context.Context, url string, dimensions int) (database, error) {
	return store.Open(ctx, url, store.RoleQuery, dimensions)
}

// functionTest is one run of the function test against the store db and the bucket objects.
type functionTest struct {
	db        database
	objects   ingest.Objects
	embedder  search.Embedder
	source    string        // the id of the upload source it writes to
	principal string        // the only reader of its document
	poll      time.Duration // the pause between two reads of a job or the source
}

func runFunctionTest(ctx context.Context, args []string, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("cortex function-test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbDir := fs.String("database-dir", "", "folder of the database binding (contract postgres v1)")
	originals := fs.String("originals-dir", "", "folder of the originals bucket's binding")
	embedAlias := fs.String("embed-alias", "", "gateway alias for embeddings")
	dims := fs.Int("embed-dimensions", 0, "vector length of the embedding alias, 64 to 4096")
	gatewayURL := fs.String("model-gateway-url", gateway.DefaultBaseURL, "address of the model gateway")
	keyFile := fs.String("model-key-file", gateway.DefaultKeyFile, "file that holds the virtual key of the gateway")
	defsFile := fs.String("definitions-file", "", "the definitions document, the ConfigMap mounted as a file")
	wait := fs.Duration("wait", 240*time.Second, "how long it waits for the processes it tests, 1s to 1h")
	passLine := fs.String("pass-line", "", "what the line of a pass starts with")
	failLine := fs.String("fail-line", "", "what the line of a failure starts with")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	say := func(code int, line, format string, a ...any) int {
		_, _ = fmt.Fprintln(stderr, line+fmt.Sprintf(format, a...))
		return code
	}
	switch {
	case fs.NArg() != 0:
		return say(2, *failLine, "unexpected arguments %q", fs.Args())
	case *dbDir == "" || *originals == "" || *embedAlias == "" || *defsFile == "" || *passLine == "" || *failLine == "":
		return say(2, *failLine, "--database-dir, --originals-dir, --embed-alias, --definitions-file, --pass-line and --fail-line are required")
	case *dims < 64 || *dims > 4096:
		return say(2, *failLine, "--embed-dimensions %d is not between 64 and 4096", *dims)
	case *wait < time.Second || *wait > time.Hour:
		return say(2, *failLine, "--wait %s is not between 1s and 1h", *wait)
	}
	doc, err := os.ReadFile(*defsFile)
	if err != nil {
		return say(1, *failLine, "the definitions cannot be read: %v", err)
	}
	defs, err := definitions.Parse(doc)
	if err != nil {
		return say(1, *failLine, "%v", err)
	}
	source := ""
	for _, def := range defs {
		if def.Connector == "upload" {
			source = def.ID
			break
		}
	}
	if source == "" {
		return say(0, *passLine, "no upload source is declared, so there is nothing to index and search")
	}
	dbURL, err := store.ConnString(*dbDir, "cortex-function-test")
	if err != nil {
		return say(1, *failLine, "%v", err)
	}
	gw, err := gateway.New(*gatewayURL, *keyFile, &http.Client{Timeout: 30 * time.Second})
	if err != nil {
		return say(1, *failLine, "%v", err)
	}
	bucket, err := openBucket(d, *originals)
	if err != nil {
		return say(1, *failLine, "the originals bucket cannot be opened: %v", err)
	}
	open := d.openStore
	if open == nil {
		open = openQueryRole
	}
	db, err := open(ctx, dbURL, *dims)
	if err != nil {
		return say(1, *failLine, "%v", err)
	}
	defer db.Close()
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	poll := d.poll
	if poll == 0 {
		poll = time.Second
	}
	t := &functionTest{db: db, objects: bucket, embedder: gw.Embedder(*embedAlias, *dims), source: source,
		principal: "agent:cortex/function-test-" + hex.EncodeToString(nonce), poll: poll}
	limit, cancel := context.WithTimeout(ctx, *wait)
	defer cancel()
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), *wait+deleteWait)
	defer stop()
	documentID, err := t.run(limit, cleanup)
	if err != nil {
		return say(1, *failLine, "source %s: %v", source, err)
	}
	return say(0, *passLine, "source %s: document %s was indexed, found by its text alone and deleted", source, documentID)
}

// run uploads a text to the source, checks that a search finds it and deletes it again. It returns
// the id of the document; the delete is queued whenever the upload was.
func (t *functionTest) run(ctx, cleanup context.Context) (string, error) {
	if err := t.await(ctx, "source "+t.source+" is not applied", func() (bool, string, error) {
		s, err := t.db.Source(ctx, []string{t.principal}, t.source)
		if err != nil {
			return false, "", err
		}
		return s.Connector == "upload", fmt.Sprintf("connector %q", s.Connector), nil
	}); err != nil {
		return "", err
	}
	text := "cortex function test " + t.principal
	sum := sha256.Sum256([]byte(text))
	intake := &ingest.Intake{Objects: t.objects, Queue: t.db}
	documentID, jobID, err := intake.Upload(ctx, t.source, "function-test.txt", strings.NewReader(text), int64(len(text)), []string{t.principal})
	if err != nil {
		return "", fmt.Errorf("the upload failed: %w", err)
	}
	err = t.check(ctx, documentID, jobID, text)
	// The key of the original is the one Intake gives it: the document id and the content's digest.
	if derr := t.remove(cleanup, documentID, documentID+"/"+hex.EncodeToString(sum[:])); derr != nil {
		if err == nil {
			return documentID, derr
		}
		return documentID, fmt.Errorf("%w; %w", err, derr)
	}
	return documentID, err
}

// check waits for the index job and searches the source as the document's only reader.
func (t *functionTest) check(ctx context.Context, documentID, jobID, text string) error {
	if err := t.awaitJob(ctx, "index", jobID); err != nil {
		return err
	}
	svc := &search.Service{Store: t.db, Embedder: t.embedder}
	results, err := svc.Search(ctx, []string{t.principal}, search.Request{Query: text, Sources: []string{t.source}})
	if err != nil {
		return fmt.Errorf("the search failed: %w", err)
	}
	if len(results) != 1 || results[0].DocumentID != documentID || results[0].SourceID != t.source {
		found := make([]string, len(results))
		for i, r := range results {
			found[i] = r.SourceID + "/" + r.DocumentID
		}
		return fmt.Errorf("the search found [%s], not document %s alone", strings.Join(found, " "), documentID)
	}
	return nil
}

// remove queues the delete job of the document and waits for it.
func (t *functionTest) remove(ctx context.Context, documentID, object string) error {
	item, _ := json.Marshal(map[string]string{"object": object})
	jobID, err := t.db.Enqueue(ctx, store.Job{Kind: "delete", SourceID: t.source, DocumentID: documentID, Item: item})
	if err != nil {
		return fmt.Errorf("the delete job of document %s cannot be queued: %w", documentID, err)
	}
	return t.awaitJob(ctx, "delete", jobID)
}

// awaitJob waits until the job is done. A failed job is retried by the index process; a dead one
// is not, so it ends the wait.
func (t *functionTest) awaitJob(ctx context.Context, kind, id string) error {
	var dead error
	err := t.await(ctx, "the "+kind+" job "+id+" is not done", func() (bool, string, error) {
		j, err := t.db.Job(ctx, id)
		switch {
		case err != nil:
			return false, "", err
		case j.State == "dead":
			dead = fmt.Errorf("the %s job %s is dead after %d attempts", kind, id, j.Attempts)
			return true, "", nil
		}
		return j.State == "done", "state " + j.State, nil
	})
	if dead != nil {
		return dead
	}
	return err
}

// await calls probe every poll until it reports true or ctx ends; the error then names the last
// thing probe saw.
func (t *functionTest) await(ctx context.Context, what string, probe func() (bool, string, error)) error {
	var last string
	for {
		ok, seen, err := probe()
		switch {
		case err != nil:
			last = err.Error()
		case ok:
			return nil
		default:
			last = seen
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s in time (%s)", what, last)
		case <-time.After(t.poll):
		}
	}
}
