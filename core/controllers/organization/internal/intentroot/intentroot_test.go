package intentroot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

const (
	fqdn     = "t1.omani.works"
	changeID = "01JCDZ7K9M3Q4T5V6W7X8Y9Z0A"
	path     = "clusters/t1.omani.works/intent/intent-root.yaml"
)

var repo = gitwrite.Repo{Owner: "openova", Name: "sovereign-regions"}

// wantFile is the placeholder of 4.2.4 with the change id above, written
// out by hand.
const wantFile = `apiVersion: v1
kind: ConfigMap
metadata:
  annotations:
    catalyst.openova.io/change-id: 01JCDZ7K9M3Q4T5V6W7X8Y9Z0A
  labels:
    app.kubernetes.io/managed-by: flux
  name: intent-root
  namespace: flux-system
`

// stub is a Writer whose first len(errs) commits fail with errs in order;
// later commits go to next. onCommit runs before each commit.
type stub struct {
	gitwrite.Writer
	next     gitwrite.Writer
	errs     []error
	calls    int
	onCommit func(call int)
}

func (s *stub) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	s.calls++
	if s.onCommit != nil {
		s.onCommit(s.calls)
	}
	if s.calls <= len(s.errs) {
		return gitwrite.Result{}, s.errs[s.calls-1]
	}
	if s.next == nil {
		return gitwrite.Result{}, errors.New("stub: no writer after the listed errors")
	}
	return s.next.Commit(ctx, c)
}

// errorSink is a logr.LogSink that counts the error lines.
type errorSink struct{ errors int }

func (s *errorSink) Init(logr.RuntimeInfo)          {}
func (s *errorSink) Enabled(int) bool               { return true }
func (s *errorSink) Info(int, string, ...any)       {}
func (s *errorSink) Error(error, string, ...any)    { s.errors++ }
func (s *errorSink) WithValues(...any) logr.LogSink { return s }
func (s *errorSink) WithName(string) logr.LogSink   { return s }

func read(t *testing.T, w *fake.Writer) string {
	t.Helper()
	content, _, err := w.Read(context.Background(), gitwrite.FleetIntent(fqdn), repo, path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(content)
}

func TestEnsureCommitsThePlaceholder(t *testing.T) {
	w := fake.New()
	defer w.Close()
	if err := ensure(context.Background(), w, repo, fqdn, changeID); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if got := read(t, w); got != wantFile {
		t.Fatalf("file %s:\n%s\nwant:\n%s", path, got, wantFile)
	}
	commits := w.Commits()
	if len(commits) != 1 {
		t.Fatalf("%d commits, want 1", len(commits))
	}
	c := commits[0]
	if len(c.Paths) != 1 || c.Paths[0] != path {
		t.Errorf("commit paths %v, want [%s]", c.Paths, path)
	}
	if c.Repo.Owner != "openova" || c.Repo.Name != "sovereign-regions" || c.Repo.Branch != "main" {
		t.Errorf("commit repo %+v, want openova/sovereign-regions branch main", c.Repo)
	}
	if c.Committer.Name != "catalyst-fleet-bot" {
		t.Errorf("committer %q, want catalyst-fleet-bot (scope fleet-intent)", c.Committer.Name)
	}
	wantMessage := "intent: add the placeholder of the fleet intent path\n\n" +
		"Change-Id: 01JCDZ7K9M3Q4T5V6W7X8Y9Z0A\nRequested-By: catalyst-fleet-bot\nRequested-Via: controller"
	if c.Message != wantMessage {
		t.Errorf("message %q, want %q", c.Message, wantMessage)
	}
}

func TestEnsureAnnotatesTheChangeIDOfItsCommit(t *testing.T) {
	w := fake.New()
	defer w.Close()
	if err := Ensure(context.Background(), w, repo, fqdn); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	var obj struct {
		Data     map[string]string `json:"data"`
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := yaml.Unmarshal([]byte(read(t, w)), &obj); err != nil {
		t.Fatalf("the placeholder is not YAML: %v", err)
	}
	if obj.Data != nil {
		t.Errorf("the placeholder has data %v, want none", obj.Data)
	}
	id := obj.Metadata.Annotations["catalyst.openova.io/change-id"]
	if len(id) != 26 {
		t.Fatalf("change-id annotation %q is not a 26-character ULID", id)
	}
	commits := w.Commits()
	if len(commits) != 1 || !strings.Contains(commits[0].Message, "\nChange-Id: "+id+"\n") {
		t.Fatalf("the commit does not carry the annotated change id %s: %+v", id, commits)
	}
}

func TestEnsureKeepsAnExistingPlaceholder(t *testing.T) {
	w := fake.New()
	defer w.Close()
	existing := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: intent-root\n  namespace: flux-system\n"
	w.Put(repo, path, []byte(existing))
	if err := Ensure(context.Background(), w, repo, fqdn); err != nil {
		t.Fatalf("Ensure with the file present: %v", err)
	}
	if n := len(w.Commits()); n != 0 {
		t.Errorf("%d commits, want 0: an existing placeholder is never rewritten", n)
	}
	if got := read(t, w); got != existing {
		t.Errorf("the existing file changed to:\n%s", got)
	}
}

func TestEnsureTwiceCommitsOnce(t *testing.T) {
	w := fake.New()
	defer w.Close()
	for i := 0; i < 2; i++ {
		if err := Ensure(context.Background(), w, repo, fqdn); err != nil {
			t.Fatalf("Ensure call %d: %v", i+1, err)
		}
	}
	if n := len(w.Commits()); n != 1 {
		t.Errorf("%d commits after two calls, want 1", n)
	}
}

func TestEnsureRefusesAnFQDNThatIsNotOneName(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "t1.omani.works/regions"} {
		s := &stub{}
		err := Ensure(context.Background(), s, repo, bad)
		if !errors.Is(err, gitwrite.ErrInvalid) {
			t.Errorf("FQDN %q: error %v, want gitwrite.ErrInvalid", bad, err)
		}
		if s.calls != 0 {
			t.Errorf("FQDN %q: %d commits tried, want 0", bad, s.calls)
		}
	}
}

func TestEnsureReturnsEveryOtherError(t *testing.T) {
	for _, want := range []error{gitwrite.ErrUnavailable, gitwrite.ErrNotFound, gitwrite.ErrForbiddenPath} {
		s := &stub{errs: []error{want}}
		if err := Ensure(context.Background(), s, repo, fqdn); !errors.Is(err, want) {
			t.Errorf("commit error %v: Ensure returned %v", want, err)
		}
	}
}

var fast = Retry{First: time.Millisecond, Max: 2 * time.Millisecond}

func TestEnsureRetryingTriesAgainUntilTheCommitLands(t *testing.T) {
	w := fake.New()
	defer w.Close()
	s := &stub{next: w, errs: []error{gitwrite.ErrUnavailable, gitwrite.ErrNotFound}}
	log := &errorSink{}
	if err := EnsureRetrying(context.Background(), s, repo, fqdn, fast, logr.New(log)); err != nil {
		t.Fatalf("EnsureRetrying: %v", err)
	}
	if s.calls != 3 {
		t.Errorf("%d tries, want 3", s.calls)
	}
	if log.errors != 2 {
		t.Errorf("%d error lines, want 2: one for each failed try", log.errors)
	}
	if n := len(w.Commits()); n != 1 {
		t.Errorf("%d commits, want 1", n)
	}
	if got := read(t, w); !strings.Contains(got, "name: intent-root\n") {
		t.Errorf("the placeholder is not in the repository:\n%s", got)
	}
}

func TestEnsureRetryingStopsOnAnErrorNoTryCanChange(t *testing.T) {
	for _, want := range []error{gitwrite.ErrInvalid, gitwrite.ErrForbiddenPath, gitwrite.ErrSecretContent} {
		s := &stub{errs: []error{want, want, want}}
		// The deadline ends a retry loop that does not stop, with an error that is not want.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := EnsureRetrying(ctx, s, repo, fqdn, fast, logr.Discard())
		cancel()
		if !errors.Is(err, want) {
			t.Errorf("commit error %v: EnsureRetrying returned %v", want, err)
		}
		if s.calls != 1 {
			t.Errorf("commit error %v: %d tries, want 1", want, s.calls)
		}
	}
}

func TestEnsureRetryingStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &stub{errs: []error{gitwrite.ErrUnavailable, gitwrite.ErrUnavailable, gitwrite.ErrUnavailable}}
	s.onCommit = func(call int) {
		if call == 2 {
			cancel()
		}
	}
	log := &errorSink{}
	err := EnsureRetrying(ctx, s, repo, fqdn, fast, logr.New(log))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureRetrying returned %v, want context.Canceled", err)
	}
	if s.calls != 2 {
		t.Errorf("%d tries, want 2", s.calls)
	}
	if log.errors != 1 {
		t.Errorf("%d error lines, want 1: the try that fails after the context ended is not logged", log.errors)
	}
}

func TestEnsureRetryingRefusesAWrongRetry(t *testing.T) {
	for _, r := range []Retry{{}, {First: time.Second, Max: time.Millisecond}, {First: -time.Second, Max: time.Second}} {
		s := &stub{}
		if err := EnsureRetrying(context.Background(), s, repo, fqdn, r, logr.Discard()); !errors.Is(err, gitwrite.ErrInvalid) {
			t.Errorf("retry %+v: error %v, want gitwrite.ErrInvalid", r, err)
		}
		if s.calls != 0 {
			t.Errorf("retry %+v: %d tries, want 0", r, s.calls)
		}
	}
}
