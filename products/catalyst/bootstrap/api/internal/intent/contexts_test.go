package intent

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// handWritten is an Application file written by hand, not through this package: provider archive-objects,
// whose Context names the binding path of alias objects of acme at epoch e1.
const handWritten = `apiVersion: apps.openova.io/v1
kind: Application
metadata:
  name: archive-objects
  namespace: acme
spec:
  environmentRef: acme-prod
  blueprintRef:
    name: bp-wordpress
    version: 1.3.0
  placement: single-region
  regions:
    - hz-fsn-rtz-prod
  parameters:
    buckets:
      - name: archive
        alias: objects
        binding:
          path: mounted/data/acme/shared/binding-objects/e1
`

// refusedForPath asserts a refusal of a shared binding path: ErrPathTaken, HTTP 409 binding-path-taken, a
// sentence naming both Applications and the path, and no commit.
func refusedForPath(t *testing.T, f *flux, err error, apps ...string) {
	t.Helper()
	if !errors.Is(err, ErrPathTaken) || len(f.Commits()) != 0 {
		t.Fatalf("%v, %d commits; want ErrPathTaken and no commit", err, len(f.Commits()))
	}
	status, body := Refusal(err)
	msg, _ := body["message"].(string)
	if status != http.StatusConflict || body["error"] != "binding-path-taken" {
		t.Fatalf("answer %d %v; want 409 binding-path-taken", status, body["error"])
	}
	for _, want := range append(apps, bound("objects", "e1"), "two Contexts never share a binding path") {
		if !strings.Contains(msg, want) {
			t.Fatalf("message %q does not name %q", msg, want)
		}
	}
}

// TestCreateApplicationsRefusesAContextOnAPathAnotherContextNames — a hand-written provider names e1 (it was
// not handed out by the install route): a create whose provider names e1 too is refused, and nothing is
// committed.
func TestCreateApplicationsRefusesAContextOnAPathAnotherContextNames(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	f.Put(testRepo, ApplicationPath("archive-objects"), []byte(handWritten))
	_, err := CreateApplications(context.Background(), d, "acme",
		[]*unstructured.Unstructured{consumerOf(t, "site"), holder(t, "site-objects", "objects", "e1")}, testUser, gitwrite.ViaAPI)
	refusedForPath(t, f, err, "site-objects", "archive-objects")
}

// setPath is an edit that points the one Context of an Application at path p.
func setPath(p string) func(*unstructured.Unstructured) error {
	return func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedSlice(o.Object, []interface{}{map[string]interface{}{"capability": "object-storage",
			"alias": "objects", "binding": map[string]interface{}{"path": p}}}, "spec", "parameters", "buckets")
	}
}

// lostRace asserts the loser of two writers of one binding path: ErrPathTaken answered 409
// binding-path-taken, the winner's one commit, and the path at the winner only.
func lostRace(t *testing.T, f *flux, err error, winner, loser, loserPath string) {
	t.Helper()
	if status, body := Refusal(err); !errors.Is(err, ErrPathTaken) || status != http.StatusConflict || body["error"] != "binding-path-taken" {
		t.Fatalf("the loser answered %v (%d %v); want ErrPathTaken, 409 binding-path-taken", err, status, body["error"])
	}
	if n := len(f.Commits()); n != 1 {
		t.Fatalf("%d commits; want the winner's one", n)
	}
	if w, l := contextPath(t, f, winner), contextPath(t, f, loser); w != bound("objects", "e7") || l != loserPath {
		t.Fatalf("%s names %s, %s names %s; want e7 at %s only", winner, w, loser, l, winner)
	}
}

// TestUpdateApplicationsThatRaceForOnePathHaveOneWinner — two updates claim e7: the second commits between the
// first's read of the tree and its commit. The first's commit conflicts on the mark, reads the tree again and
// is refused: one path, one holder.
func TestUpdateApplicationsThatRaceForOnePathHaveOneWinner(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	putFile(t, f, holder(t, "a-objects", "objects", "e2"))
	putFile(t, f, holder(t, "b-objects", "objects", "e3"))
	ctx, calls := context.Background(), 0
	_, err := UpdateApplication(ctx, d, "acme", "a-objects", "", func(o *unstructured.Unstructured) error {
		if calls++; calls == 1 {
			if _, err := UpdateApplication(ctx, d, "acme", "b-objects", "", setPath(bound("objects", "e7")), testUser, gitwrite.ViaAPI); err != nil {
				t.Fatalf("the winner: %v", err)
			}
		}
		return setPath(bound("objects", "e7"))(o)
	}, testUser, gitwrite.ViaAPI)
	lostRace(t, f, err, "b-objects", "a-objects", bound("objects", "e2"))
}

// TestCreateApplicationsRacingAnUpdateForOnePathHaveOneWinner — a create whose provider names e7 commits while
// an update that claims e7 is between its read and its commit: the update is refused.
func TestCreateApplicationsRacingAnUpdateForOnePathHaveOneWinner(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	putFile(t, f, holder(t, "a-objects", "objects", "e2"))
	ctx, calls := context.Background(), 0
	_, err := UpdateApplication(ctx, d, "acme", "a-objects", "", func(o *unstructured.Unstructured) error {
		if calls++; calls == 1 {
			if _, err := CreateApplications(ctx, d, "acme", []*unstructured.Unstructured{holder(t, "new-objects", "objects", "e7")}, testUser, gitwrite.ViaAPI); err != nil {
				t.Fatalf("the create: %v", err)
			}
		}
		return setPath(bound("objects", "e7"))(o)
	}, testUser, gitwrite.ViaAPI)
	lostRace(t, f, err, "new-objects", "a-objects", bound("objects", "e2"))
}

// TestAdoptApplicationsRefusesAContextOnAPathAnotherContextNames — a live Application without a file whose
// Context names the path the hand-written provider names is not adopted; one on a free path is adopted with the
// mark.
func TestAdoptApplicationsRefusesAContextOnAPathAnotherContextNames(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	f.Put(testRepo, ApplicationPath("archive-objects"), []byte(handWritten))
	_, err := AdoptApplications(context.Background(), d, "acme", []*unstructured.Unstructured{holder(t, "orphan-objects", "objects", "e1")})
	refusedForPath(t, f, err, "orphan-objects", "archive-objects")

	if _, err := AdoptApplications(context.Background(), d, "acme", []*unstructured.Unstructured{holder(t, "orphan-objects", "objects", "e2")}); err != nil {
		t.Fatal(err)
	}
	if c := f.Commits(); len(c) != 1 || len(c[0].Paths) != 2 || c[0].Paths[1] != EpochsPath {
		t.Fatalf("commits %+v; want one commit of the file and the mark", c)
	}
}

// TestCreateApplicationsRefusesTwoContextsOfOneCommitOnOnePath — two providers of one create name one path.
func TestCreateApplicationsRefusesTwoContextsOfOneCommitOnOnePath(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	a, b := providerOf(t, "first-objects", "objects"), providerOf(t, "second-objects", "objects")
	for _, o := range []*unstructured.Unstructured{a, b} {
		_ = unstructured.SetNestedSlice(o.Object, []interface{}{map[string]interface{}{
			"alias": "objects", "binding": map[string]interface{}{"path": bound("objects", "e1")}}}, "spec", "parameters", "buckets")
	}
	_, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{consumerOf(t, "site"), a, b}, testUser, gitwrite.ViaAPI)
	refusedForPath(t, f, err, "first-objects", "second-objects")
}

// TestUpdateApplicationRefusesAContextOnAPathAnotherContextNames — an edit that points a Context at the path
// the hand-written provider names is refused; an edit that leaves the paths apart is committed.
func TestUpdateApplicationRefusesAContextOnAPathAnotherContextNames(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	f.Put(testRepo, ApplicationPath("archive-objects"), []byte(handWritten))
	other := providerOf(t, "site-objects", "objects")
	_ = setPath(bound("objects", "e2"))(other)
	putFile(t, f, other)
	_, err := UpdateApplication(context.Background(), d, "acme", "site-objects", "", setPath(bound("objects", "e1")), testUser, gitwrite.ViaAPI)
	refusedForPath(t, f, err, "site-objects", "archive-objects")

	if _, err := UpdateApplication(context.Background(), d, "acme", "site-objects", "", setPath(bound("objects", "e3")), testUser, gitwrite.ViaAPI); err != nil || len(f.Commits()) != 1 {
		t.Fatalf("an edit to a path of its own: %v, %d commits; want one commit", err, len(f.Commits()))
	}
}

// TestContextPathsNamesContextsNotTheConsumersBindings — a consumer reads the path its provider's Context
// names; that is one writer and one reader, not two Contexts.
func TestContextPathsNamesContextsNotTheConsumersBindings(t *testing.T) {
	if got := contextPaths(consumerOf(t, "site", "objects")); len(got) != 0 {
		t.Fatalf("a consumer names Contexts %v; want none", got)
	}
	got := contextPaths(providerOf(t, "site-objects", "objects"))
	if len(got) != 1 || got[0].field != "spec.parameters.buckets[0]" || got[0].path != pending("objects") {
		t.Fatalf("contextPaths = %+v; want the one Context at spec.parameters.buckets[0]", got)
	}
}
