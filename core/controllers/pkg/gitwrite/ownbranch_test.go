package gitwrite_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

func ownBranchChange(branch string, files ...gitwrite.FileChange) gitwrite.Change {
	ch := change(files...)
	ch.Mode, ch.Repo.Branch = gitwrite.ModeOwnBranch, branch
	return ch
}

// The first commit creates the branch from main; the next one reuses it; main
// is never written, and compare-and-swap holds on the branch.
func TestOwnBranchModeCreatesItsBranchOnce(t *testing.T) {
	d, c := setup(t, robotTokens{}, 0)
	d.Put("openova", "sovereign-regions", "main", p("a.yaml"), []byte("a: 1\n"))
	head := d.Head("openova", "sovereign-regions", "main")
	first := upsert(p("l.yaml"), "l: 1\n")
	first.IfMatch = gitwrite.AbsentSHA
	res, err := c.Commit(context.Background(), ownBranchChange("leases", first))
	if err != nil || !res.Committed {
		t.Fatalf("first commit: %+v %v", res, err)
	}
	second := upsert(p("l.yaml"), "l: 2\n")
	second.IfMatch = res.Files[0].BlobSHA
	if res, err = c.Commit(context.Background(), ownBranchChange("leases", second)); err != nil || !res.Committed {
		t.Fatalf("second commit: %+v %v", res, err)
	}
	if _, err = c.Commit(context.Background(), ownBranchChange("leases", first)); !gitwrite.IsConflict(err) {
		t.Fatalf("a create over an existing file: %v, want a conflict", err)
	}
	if n := d.Calls("new-branch"); n != 1 {
		t.Errorf("the branch was created %d times", n)
	}
	files := d.Files("openova", "sovereign-regions", "leases")
	if string(files[p("l.yaml")]) != "l: 2\n" || string(files[p("a.yaml")]) != "a: 1\n" {
		t.Errorf("files of the branch = %q", files)
	}
	if d.Head("openova", "sovereign-regions", "main") != head {
		t.Error("main moved")
	}
}

// Two regions may create the branch at once: the refusal of the second is not
// an error, and its commit goes on.
func TestOwnBranchModeKeepsABranchCreatedAtOnce(t *testing.T) {
	d, c := setup(t, robotTokens{}, 0)
	d.Intercept = func(_, kind string) int {
		if kind == "new-branch" {
			return http.StatusConflict
		}
		return 0
	}
	if res, err := c.Commit(context.Background(), ownBranchChange("leases", upsert(p("l.yaml"), "l: 1\n"))); err != nil || !res.Committed {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestOwnBranchModeNeedsABranchOtherThanMain(t *testing.T) {
	d, c := setup(t, robotTokens{}, 0)
	for _, b := range []string{"", "main"} {
		if _, err := c.Commit(context.Background(), ownBranchChange(b, upsert(p("l.yaml"), "l: 1\n"))); !errors.Is(err, gitwrite.ErrInvalid) {
			t.Errorf("branch %q: %v, want ErrInvalid", b, err)
		}
	}
	if n := d.Calls(""); n != 0 {
		t.Errorf("%d calls made", n)
	}
}
