package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

// TestGiteaStore_WritesThroughTheCommitLibrary: GiteaStore writes the lease
// and the region files of an Organization repository and of the Sovereign
// region repo through gitwrite, one commit per write, committed by the
// robot of Continuum with Requested-Via controller, and keeps compare-and-swap.
func TestGiteaStore_WritesThroughTheCommitLibrary(t *testing.T) {
	ctx := context.Background()
	w := fake.New()
	defer w.Close()
	store := GiteaStore{Writer: w}
	for _, r := range []gitwrite.Repo{{Owner: "acme", Name: "catalyst-tenant"}, {Owner: "openova", Name: "sovereign-regions"}} {
		w.Put(r, "README.md", []byte("made with a first commit\n"))
	}

	for _, tc := range []struct {
		name string
		repo Repo
		path string
	}{
		{"org region file", Repo{Owner: "acme", Name: "catalyst-tenant", Branch: "main"}, "regions/r1/apps/wp.yaml"},
		{"org lease", Repo{Owner: "acme", Name: "catalyst-tenant", Branch: "main"}, "continuum/transitions/g1.yaml"},
		{"fleet region file", Repo{Owner: "openova", Name: "sovereign-regions", Branch: "main", Path: "clusters/s.example.org", Folder: "platform"}, "clusters/s.example.org/regions/r1/platform/wp.yaml"},
		{"fleet lease", Repo{Owner: "openova", Name: "sovereign-regions", Branch: "main", Path: "clusters/s.example.org/", Folder: "platform"}, "clusters/s.example.org/continuum/transitions/g1.yaml"},
	} {
		if _, _, found, err := store.Read(ctx, tc.repo, tc.path); err != nil || found {
			t.Fatalf("%s: read before the write: found=%v err=%v", tc.name, found, err)
		}
		if err := store.Write(ctx, tc.repo, tc.path, []byte("v1\n"), "", "continuum(r1): "+tc.name); err != nil {
			t.Fatalf("%s: create: %v", tc.name, err)
		}
		data, sha, found, err := store.Read(ctx, tc.repo, tc.path)
		if err != nil || !found || string(data) != "v1\n" || sha == "" {
			t.Fatalf("%s: read after the create: %q %q %v %v", tc.name, data, sha, found, err)
		}
		if err := store.Write(ctx, tc.repo, tc.path, []byte("other\n"), "", "create again"); !errors.Is(err, ErrConflict) {
			t.Errorf("%s: a create over an existing file must lose the compare-and-swap, got %v", tc.name, err)
		}
		if err := store.Write(ctx, tc.repo, tc.path, []byte("v2\n"), sha, "update"); err != nil {
			t.Fatalf("%s: update with the read SHA: %v", tc.name, err)
		}
		if err := store.Write(ctx, tc.repo, tc.path, []byte("v3\n"), sha, "stale update"); !errors.Is(err, ErrConflict) {
			t.Errorf("%s: an update with a stale SHA must lose the compare-and-swap, got %v", tc.name, err)
		}
		if data, _, _, _ := store.Read(ctx, tc.repo, tc.path); string(data) != "v2\n" {
			t.Errorf("%s: content after the refused writes = %q, want v2", tc.name, data)
		}
	}

	commits := w.Commits()
	if len(commits) != 8 {
		t.Fatalf("commits = %d, want 8 (a create and an update per file)", len(commits))
	}
	for _, c := range commits {
		if c.Committer.Name != gitwrite.ContinuumRobot || len(c.Paths) != 1 || !strings.Contains(c.Message, "\nRequested-Via: controller") {
			t.Errorf("commit %+v: want one file, committer %s, Requested-Via controller", c, gitwrite.ContinuumRobot)
		}
	}
}

// TestGiteaStore_ARepositoryWithoutAccessIsAnError: a repository the robot
// sees nothing of is an error, on the branch of the region files and on the
// lease branch, and the group's status is Blocked and names it. It does not
// read like a group whose region files are not committed yet.
func TestGiteaStore_ARepositoryWithoutAccessIsAnError(t *testing.T) {
	ctx := context.Background()
	g := fake.New()
	defer g.Close()
	store := GiteaStore{Writer: g}
	org := Repo{Owner: "acme", Name: "catalyst-tenant", Branch: "main"}
	for _, repo := range []Repo{org, org.Leases()} {
		if _, _, found, err := store.Read(ctx, repo, "regions/r1/apps/wp.yaml"); !errors.Is(err, ErrNoAccess) || found {
			t.Errorf("branch %s: found=%v err=%v, want ErrNoAccess", repo.Branch, found, err)
		}
	}

	w := newHandOverWorld(t, false, false, true)
	c := w.order[0]
	c.Store = store
	status := func() string {
		t.Helper()
		if err := c.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		list, err := c.Dyn.Resource(ContinuumGVR).Namespace("").List(ctx, metav1.ListOptions{})
		if err != nil || len(list.Items) == 0 {
			t.Fatalf("Continuums: %d, %v", len(list.Items), err)
		}
		return fmt.Sprint(list.Items[0].Object["status"])
	}
	if s := status(); !strings.Contains(s, transition.OutcomeBlocked) || !strings.Contains(s, "acme/catalyst-tenant") || strings.Contains(s, "no region files committed yet") {
		t.Errorf("status without access: %s, want Blocked with the repository's name", s)
	}
	g.Put(org.gitRepo(), "README.md", []byte("made with a first commit\n"))
	if s := status(); strings.Contains(s, "acme/catalyst-tenant") {
		t.Errorf("status with access and no region file: %s, want no word on the access", s)
	}
}

// TestGiteaStore_RefusesAPathOutsideItsRepo: a fleet path written through an
// Organization repository, a lease outside the Sovereign's folder and a
// layout root that is not clusters/<fqdn> are refused before any commit.
func TestGiteaStore_RefusesAPathOutsideItsRepo(t *testing.T) {
	ctx := context.Background()
	w := fake.New()
	defer w.Close()
	store := GiteaStore{Writer: w}
	org := Repo{Owner: "acme", Name: "catalyst-tenant"}
	fleet := Repo{Owner: "openova", Name: "sovereign-regions", Path: "clusters/s.example.org"}
	for name, tc := range map[string]struct {
		repo Repo
		path string
	}{
		"fleet path in an org repo":   {org, "clusters/s.example.org/continuum/transitions/g1.yaml"},
		"intent of the fleet":         {fleet, "clusters/s.example.org/intent/x.yaml"},
		"another Sovereign's lease":   {fleet, "clusters/t.example.org/continuum/transitions/g1.yaml"},
		"layout root is not clusters": {Repo{Owner: "openova", Name: "sovereign-regions", Path: "fleet/s.example.org"}, "fleet/s.example.org/continuum/transitions/g1.yaml"},
	} {
		if err := store.Write(ctx, tc.repo, tc.path, []byte("x\n"), "", "refused"); !errors.Is(err, gitwrite.ErrForbiddenPath) {
			t.Errorf("%s: got %v, want gitwrite.ErrForbiddenPath", name, err)
		}
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits made by refused writes", n)
	}
}

// TestGiteaStore_LongMessage: a message longer than a summary is cut to 72
// characters and kept whole in the trailer Detail.
func TestGiteaStore_LongMessage(t *testing.T) {
	w := fake.New()
	defer w.Close()
	msg := "continuum(hw-me-east-215-a-rtz-prod): topology transition wp-1 — MovePrimary: primary=hw-me-east-215-b-rtz-prod in hw-me-east-215-b-rtz-prod"
	if err := (GiteaStore{Writer: w}).Write(context.Background(), Repo{Owner: "acme", Name: "catalyst-tenant"}, "regions/r1/apps/wp.yaml", []byte("x\n"), "", msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := w.Commits()[0].Message
	first, _, _ := strings.Cut(got, "\n")
	if first != string([]rune(msg)[:72]) {
		t.Errorf("summary = %q, want the first 72 characters of the message", first)
	}
	if !strings.Contains(got, "\nDetail: "+msg) {
		t.Errorf("message %q does not keep the whole text in the trailer Detail", got)
	}
}
