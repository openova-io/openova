package intent

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

func setTier(name string) func(*unstructured.Unstructured) error {
	return func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, "openova:tier-"+name, "spec", "tierRoleRef")
	}
}

// recordEnded makes d record whose sessions end and how many commits lay in
// Git at that time.
func recordEnded(d *Deps, f *flux) (ended *[]string, commits *[]int) {
	ended, commits = &[]string{}, &[]int{}
	d.EndSessions = func(_ context.Context, person string) (func(context.Context, bool), error) {
		return func(ctx context.Context, made bool) {
			if !made {
				return
			}
			if ctx.Err() != nil {
				person += " on a request that is over"
			}
			*ended, *commits = append(*ended, person), append(*commits, len(commitSummaries(f)))
		}, nil
	}
	return ended, commits
}

// A changed or revoked grant ends the sessions of its person, once and after
// the commit; a new grant and a change that changes no right end none.
func TestAChangedOrRevokedGrantEndsThePersonsSessions(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	ended, commits := recordEnded(&d, f)
	if _, err := CreateAccess(ctx, d, grant("rbac-alice", "alice", "admin"), testUser, gitwrite.ViaAPI); err != nil || len(*ended) != 0 {
		t.Fatalf("CreateAccess: %v, ended %q; a new right ends nothing", err, *ended)
	}
	if _, err := UpdateAccess(ctx, d, "rbac-alice", setTier("admin"), testUser, gitwrite.ViaAPI); err != nil || len(*ended) != 0 {
		t.Fatalf("UpdateAccess to the same tier: %v, ended %q; want nothing ended", err, *ended)
	}
	before := len(commitSummaries(f))
	if _, err := UpdateAccess(ctx, d, "rbac-alice", setTier("viewer"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if _, err := DeleteAccess(ctx, d, "rbac-alice", testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*ended, []string{"alice", "alice"}) || !reflect.DeepEqual(*commits, []int{before + 1, before + 2}) {
		t.Errorf("ended %q at commits %v; want alice twice, each after its commit (%d, %d)", *ended, *commits, before+1, before+2)
	}
}

// commitGit is a Git whose commits fail with err or, with cancel, whose caller
// goes away once the commit is made.
type commitGit struct {
	gitwrite.Writer
	err    error
	lost   error // the commit is made, its answer is lost
	blind  bool  // and the file cannot be read afterwards
	cancel context.CancelFunc
}

func (g *commitGit) Read(ctx context.Context, scope gitwrite.Scope, repo gitwrite.Repo, path string) ([]byte, string, error) {
	if g.blind && g.lost == nil {
		return nil, "", errors.New("git is down")
	}
	return g.Writer.Read(ctx, scope, repo, path)
}

func (g *commitGit) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if g.err != nil {
		return gitwrite.Result{}, g.err
	}
	res, err := g.Writer.Commit(ctx, c)
	if g.cancel != nil {
		g.cancel()
	}
	if lost := g.lost; lost != nil {
		g.lost = nil
		return gitwrite.Result{}, lost
	}
	return res, err
}

// A change that Git refuses leaves the right as it is, so the person stays
// signed in.
func TestAFailedCommitEndsNoSession(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	if _, err := CreateAccess(ctx, d, grant("rbac-alice", "alice", "admin"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	ended, _ := recordEnded(&d, f)
	before := len(commitSummaries(f))
	d.Git = &commitGit{Writer: f, err: errors.New("git is down")}
	if _, err := UpdateAccess(ctx, d, "rbac-alice", setTier("viewer"), testUser, gitwrite.ViaAPI); err == nil {
		t.Error("UpdateAccess with Git down: no error")
	}
	if _, err := DeleteAccess(ctx, d, "rbac-alice", testUser, gitwrite.ViaAPI); err == nil {
		t.Error("DeleteAccess with Git down: no error")
	}
	if n := len(commitSummaries(f)) - before; n != 0 || len(*ended) != 0 {
		t.Errorf("%d commits, ended %q; want neither", n, *ended)
	}
}

// The caller goes away once the commit is made: the grant is changed, so the
// sessions end all the same.
func TestACommittedChangeEndsTheSessionsWithoutItsCaller(t *testing.T) {
	f, _, d := newTest(t)
	if _, err := CreateAccess(context.Background(), d, grant("rbac-alice", "alice", "admin"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	ended, _ := recordEnded(&d, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.Git = &commitGit{Writer: f, cancel: cancel}
	if _, err := UpdateAccess(ctx, d, "rbac-alice", setTier("viewer"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*ended, []string{"alice"}) {
		t.Errorf("ended %q; want alice", *ended)
	}
}

// While nothing can write down that the sessions end, the grant stays as it is:
// a removal that leaves the sessions alive is never reported as done.
func TestAGrantStaysWhileItsSessionsCannotBeEnded(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	if _, err := CreateAccess(ctx, d, grant("rbac-alice", "alice", "admin"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	before := len(commitSummaries(f))
	d.EndSessions = func(context.Context, string) (func(context.Context, bool), error) {
		return nil, errors.New("no room left")
	}
	if _, err := UpdateAccess(ctx, d, "rbac-alice", setTier("viewer"), testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotReady) {
		t.Errorf("UpdateAccess: %v; want ErrNotReady", err)
	}
	if _, err := DeleteAccess(ctx, d, "rbac-alice", testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotReady) {
		t.Errorf("DeleteAccess: %v; want ErrNotReady", err)
	}
	if n := len(commitSummaries(f)) - before; n != 0 {
		t.Errorf("%d commits; want none", n)
	}
}

// A commit that was made and whose answer got lost ends the sessions: at once
// when Git shows it, and by itself (nothing is settled) when Git cannot say.
func TestALostAnswerOfACommitEndsTheSessions(t *testing.T) {
	for name, tc := range map[string]struct {
		blind   bool
		settled []bool
	}{"Git shows it": {false, []bool{true}}, "Git cannot say": {true, nil}} {
		t.Run(name, func(t *testing.T) {
			f, _, d := newTest(t)
			ctx := context.Background()
			if _, err := CreateAccess(ctx, d, grant("rbac-alice", "alice", "admin"), testUser, gitwrite.ViaAPI); err != nil {
				t.Fatal(err)
			}
			var settled []bool
			d.EndSessions = func(context.Context, string) (func(context.Context, bool), error) {
				return func(_ context.Context, made bool) { settled = append(settled, made) }, nil
			}
			d.Git = &commitGit{Writer: f, lost: errors.New("connection reset"), blind: tc.blind}
			if _, err := DeleteAccess(ctx, d, "rbac-alice", testUser, gitwrite.ViaAPI); err == nil {
				t.Error("DeleteAccess: no error for a lost answer")
			}
			if !reflect.DeepEqual(settled, tc.settled) {
				t.Errorf("settled %v; want %v", settled, tc.settled)
			}
		})
	}
}
