// Package fake provides an in-memory gitwrite.Writer for tests.
//
// fake.New() runs the real gitwrite client against an in-memory Gitea that
// answers its HTTP requests inside the test process, without a socket, so
// its behaviour is the library's own: the field checks, the path policy, the Secret
// refusal, compare-and-swap, the no-op and the commit message. Every
// repository and branch exists and starts empty. The committer of a
// commit is the robot of its scope, with the e-mail domain
// "robots.fake.invalid". A Change in gitwrite.ModePullRequest commits to
// its branch and opens a pull request, which the fake never merges.
package fake

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/internal/giteadouble"
)

// RobotDomain is the e-mail domain of the robot identities of the fake.
const RobotDomain = "robots.fake.invalid"

// baseURL is the Gitea URL the client of the fake is given. No request to
// it leaves the process: the transport answers it from the double.
const baseURL = "http://gitea.fake.invalid"

// errClosed is the answer to a request made after Close; the client
// reports it as an unreachable Gitea, as it did a closed listener.
var errClosed = errors.New("gitwrite/fake: the Writer is closed")

// Commit is one commit the fake made.
type Commit struct {
	Repo      gitwrite.Repo
	SHA       string
	Message   string
	Author    gitwrite.Identity
	Committer gitwrite.Identity
	Paths     []string // the paths the commit changed, in the order of the Change
}

// Writer is the in-memory gitwrite.Writer.
type Writer struct {
	double *giteadouble.Server
	client *gitwrite.Client
	closed atomic.Bool
}

var _ gitwrite.Writer = (*Writer)(nil)

// robotTokens gives every robot a token of its own, so that the
// committer is the robot of the scope.
type robotTokens struct{}

func (robotTokens) Token(_ context.Context, robot string) (string, error) {
	return "fake-" + robot, nil
}

// New returns an empty Writer. Call Close when the test ends.
func New() *Writer {
	w := &Writer{double: giteadouble.New()}
	c, err := gitwrite.New(gitwrite.Config{BaseURL: baseURL, Tokens: robotTokens{}, RobotDomain: RobotDomain, Transport: inProcess{w: w}})
	if err != nil {
		panic("gitwrite/fake: " + err.Error())
	}
	w.client = c
	return w
}

// Close ends the Writer: every later Commit, Read or List fails as an
// unreachable Gitea does, with gitwrite.ErrUnavailable.
func (w *Writer) Close() {
	w.closed.Store(true)
}

// inProcess is the http.RoundTripper of the client of a Writer. It hands
// each request to the in-memory Gitea and returns its answer, so a call
// costs no listener, connection or goroutine. A request whose context has
// ended, or one made after Close, fails before it reaches the double.
type inProcess struct{ w *Writer }

func (t inProcess) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer func() { _ = req.Body.Close() }()
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if t.w.closed.Load() {
		return nil, errClosed
	}
	in := req.Clone(req.Context())
	if in.Body == nil {
		in.Body = http.NoBody
	}
	rec := httptest.NewRecorder()
	t.w.double.ServeHTTP(rec, in)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

// Commit applies all files in one commit or none.
func (w *Writer) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	return w.client.Commit(ctx, c)
}

// Read returns a file and its blob SHA. A missing file returns gitwrite.ErrNotFound.
func (w *Writer) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	return w.client.Read(ctx, s, r, path)
}

// LastCommit returns the commit that last changed the file at path: a
// commit made through Commit, or the head a Put moved to.
func (w *Writer) LastCommit(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, path string) (string, error) {
	return w.client.LastCommit(ctx, s, r, path)
}

// List returns the entries directly under dir. A missing dir returns an empty slice.
func (w *Writer) List(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, dir string) ([]gitwrite.Entry, error) {
	return w.client.List(ctx, s, r, dir)
}

// Put writes a file without a commit of the library, as test set-up or
// as another writer. It is not listed by Commits.
func (w *Writer) Put(r gitwrite.Repo, path string, content []byte) {
	w.double.Put(r.Owner, r.Name, branchOf(r), path, content)
}

// Commits returns the commits made through Commit, oldest first.
func (w *Writer) Commits() []Commit {
	var out []Commit
	for _, c := range w.double.Commits() {
		out = append(out, Commit{
			Repo:      gitwrite.Repo{Owner: c.Owner, Name: c.Repo, Branch: c.Branch},
			SHA:       c.SHA,
			Message:   c.Message,
			Author:    gitwrite.Identity{Name: c.AuthorName, Email: c.AuthorEmail},
			Committer: gitwrite.Identity{Name: c.CommitterName, Email: c.CommitterEmail},
			Paths:     c.Paths,
		})
	}
	return out
}

func branchOf(r gitwrite.Repo) string {
	if r.Branch == "" {
		return "main"
	}
	return r.Branch
}
