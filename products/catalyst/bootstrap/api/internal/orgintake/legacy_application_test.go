package orgintake

import (
	"context"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// legacyRepo is a gitwrite.Writer over the files of one repository, each
// with its blob SHA; it records the changes committed.
type legacyRepo struct {
	files   map[string]legacyFile
	commits []gitwrite.Change
}

func (r *legacyRepo) Read(_ context.Context, _ gitwrite.Scope, _ gitwrite.Repo, p string) ([]byte, string, error) {
	f, ok := r.files[p]
	if !ok {
		return nil, "", gitwrite.ErrNotFound
	}
	return f.content, f.sha, nil
}

func (r *legacyRepo) Commit(_ context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	r.commits = append(r.commits, c)
	return gitwrite.Result{Commit: "c1", Committed: true}, nil
}

func (r *legacyRepo) List(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]gitwrite.Entry, error) {
	return nil, nil
}

// TestRemoveLegacy_EachFileCarriesTheSHAItWasRead — the removal is one
// commit, and every file it deletes or rewrites carries the blob SHA it was
// read with, so a change made meanwhile fails the commit instead of being
// overwritten.
func TestRemoveLegacy_EachFileCarriesTheSHAItWasRead(t *testing.T) {
	repo := &legacyRepo{files: map[string]legacyFile{
		legacyApp:        {[]byte("kind: Deployment\n"), "sha-app"},
		legacyDB:         {[]byte("kind: StatefulSet\n"), "sha-db"},
		legacyAppsIndex:  {[]byte("resources:\n- app-wordpress.yaml\n- db-mysql.yaml\n"), "sha-apps-index"},
		legacyRoute:      {[]byte("kind: HTTPRoute\n"), "sha-route"},
		legacyRouteIndex: {[]byte("resources:\n- app-wordpress-hostroute.yaml\n"), "sha-route-index"},
	}}
	present, out, err := removeLegacy(context.Background(), intent.Deps{Git: repo}, "zeta")
	if err != nil || !present || out.Commit != "c1" {
		t.Fatalf("removeLegacy: present %v, outcome %+v, error %v; want present, commit c1", present, out, err)
	}
	if len(repo.commits) != 1 {
		t.Fatalf("%d commits, want one", len(repo.commits))
	}
	files := repo.commits[0].Files
	if len(files) != 5 {
		t.Fatalf("the commit changes %d files, want the five: %+v", len(files), files)
	}
	for _, f := range files {
		if want := repo.files[f.Path].sha; f.IfMatch != want || want == "" {
			t.Errorf("%s (%s): IfMatch %q, want the SHA it was read with %q", f.Path, f.Op, f.IfMatch, want)
		}
	}
}
