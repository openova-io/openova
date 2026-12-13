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

// sharedConsumerOf is Application name bound, under alias, to the one shared instance of an implementation in a
// fixed namespace: the binding holds the Context of path p, as the install route writes it.
func sharedConsumerOf(t *testing.T, name, alias, p string) *unstructured.Unstructured {
	t.Helper()
	o := app(t, name)
	_ = unstructured.SetNestedMap(o.Object, map[string]interface{}{
		"capability": "object-storage", "implementation": "bp-object-bucket", "path": p,
		"context": map[string]interface{}{"capability": "object-storage", "alias": alias,
			"binding":  map[string]interface{}{"path": p},
			"consumer": map[string]interface{}{"namespace": "acme-prod"}},
	}, "spec", "parameters", "bindings", alias)
	return o
}

// TestContextPathsCountsTheContextOfASharedInstanceConsumer — a consumer of a shared instance holds its Context
// in its own file, so the Organization's repository records the decision there and the Context is counted.
func TestContextPathsCountsTheContextOfASharedInstanceConsumer(t *testing.T) {
	got := contextPaths(sharedConsumerOf(t, "site", "objects", bound("objects", "e1")))
	if len(got) != 1 || got[0].field != "spec.parameters.bindings.objects.context" || got[0].path != bound("objects", "e1") ||
		got[0].capability != "object-storage" {
		t.Fatalf("contextPaths = %+v; want the one Context at spec.parameters.bindings.objects.context", got)
	}
}

// TestCreateApplicationsRefusesASharedInstanceConsumerOnAPathAnotherContextNames — the duplicate rule holds for
// the Context a shared-instance consumer holds: a hand-written provider names e1, a consumer naming e1 too is
// refused and nothing is committed.
func TestCreateApplicationsRefusesASharedInstanceConsumerOnAPathAnotherContextNames(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	f.Put(testRepo, ApplicationPath("archive-objects"), []byte(handWritten))
	_, err := CreateApplications(context.Background(), d, "acme",
		[]*unstructured.Unstructured{sharedConsumerOf(t, "site", "objects", bound("objects", "e1"))}, testUser, gitwrite.ViaAPI)
	refusedForPath(t, f, err, "site", "archive-objects")
}

// TestAsCommittedIsThePathTheCommitWrites — the dry run before an add checks the record as the commit writes it:
// on a repository whose mark hands out object-storage 4, AsCommitted gives the pending binding path of a shared
// consumer e5, leaves its argument pending, and CreateApplications of that same pending record commits e5.
func TestAsCommittedIsThePathTheCommitWrites(t *testing.T) {
	ctx := context.Background()
	f, _, d := newAppTest(t, nil)
	f.Put(testRepo, EpochsPath, []byte("# commits 3\nobject-storage 4\n"))
	pending := bound("objects", PendingEpoch("object-storage"))
	consumer := sharedConsumerOf(t, "site", "objects", pending)
	pathOf := func(o *unstructured.Unstructured) string {
		p, _, _ := unstructured.NestedString(o.Object, "spec", "parameters", "bindings", "objects", "context", "binding", "path")
		return p
	}
	m, err := ReadMark(ctx, d, "acme")
	if err != nil {
		t.Fatal(err)
	}
	dry := m.AsCommitted(consumer)
	if got := pathOf(dry); got != bound("objects", "e5") {
		t.Fatalf("the dry run's path is %s; want %s", got, bound("objects", "e5"))
	}
	if got := pathOf(consumer); got != pending {
		t.Fatalf("AsCommitted changed its argument to %s", got)
	}
	if _, err := CreateApplications(ctx, d, "acme", []*unstructured.Unstructured{consumer}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	b, _, err := f.Read(ctx, testScope, testRepo, ApplicationPath("site"))
	if err != nil {
		t.Fatal(err)
	}
	o, ok := parseFile(b)
	if !ok || pathOf(o) != pathOf(dry) {
		t.Fatalf("the commit writes %q; want the dry run's %s", pathOf(o), pathOf(dry))
	}
}

// TestSameRecordComparesTheWholeRecord — the same request is the same record, whole: the record a request would
// write, its pending binding path and its minted instance id taken as the stored record holds them, equals the
// stored record; the values, the isolation level, the Blueprint's version or one binding differing alone is another
// request, and so is a field the comparison of the Blueprint's name and the bindings alone never looked at (the
// health check, a label): the comparison is the canonical form the commit writes, not a list of fields.
func TestSameRecordComparesTheWholeRecord(t *testing.T) {
	ctx := context.Background()
	f, _, d := newAppTest(t, nil)
	f.Put(testRepo, EpochsPath, []byte("# commits 3\nobject-storage 4\n"))
	request := func(id string) *unstructured.Unstructured {
		o := sharedConsumerOf(t, "site", "objects", bound("objects", PendingEpoch("object-storage")))
		_ = unstructured.SetNestedField(o.Object, id, "spec", "instanceId")
		_ = unstructured.SetNestedField(o.Object, "namespace", "spec", "isolationLevel")
		labels := o.GetLabels()
		labels["catalyst.openova.io/instance"] = id
		o.SetLabels(labels)
		return o
	}
	if _, err := CreateApplications(ctx, d, "acme", []*unstructured.Unstructured{request("a1b2c3d4")}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	apps, err := Applications(ctx, d, "acme")
	if err != nil || len(apps) != 1 {
		t.Fatalf("Applications = %d, %v; want the one record", len(apps), err)
	}
	stored := apps[0]
	if p, _, _ := unstructured.NestedString(stored.Object, "spec", "parameters", "bindings", "objects", "context", "binding", "path"); p != bound("objects", "e5") {
		t.Fatalf("the stored path is %s; want %s", p, bound("objects", "e5"))
	}
	set := func(v interface{}, fields ...string) func(*unstructured.Unstructured) {
		return func(o *unstructured.Unstructured) { _ = unstructured.SetNestedField(o.Object, v, fields...) }
	}
	for _, c := range []struct {
		name   string
		id     string
		change func(*unstructured.Unstructured)
		same   bool
	}{
		{"the same request", "a1b2c3d4", nil, true},
		{"the same request with its own minted instance id", "e5f6a7b8", nil, true},
		{"the values alone", "a1b2c3d4", set(int64(3), "spec", "parameters", "replicas"), false},
		{"the isolation level alone", "a1b2c3d4", set("vcluster", "spec", "isolationLevel"), false},
		{"the Blueprint's version alone", "a1b2c3d4", set("1.3.1", "spec", "blueprintRef", "version"), false},
		{"one binding alone", "a1b2c3d4", set("acme-dev", "spec", "parameters", "bindings", "objects", "context", "consumer", "namespace"), false},
		{"the health check, which the name and the bindings never compared", "a1b2c3d4", set("/ready", "spec", "healthCheck", "path"), false},
		{"a label, which the name and the bindings never compared", "a1b2c3d4", set("acme-dev", "metadata", "labels", "openova.io/environment"), false},
	} {
		o := request(c.id)
		if c.change != nil {
			c.change(o)
		}
		if got := SameRecord(Deps{}, stored, o); got != c.same {
			t.Errorf("%s: SameRecord = %v; want %v", c.name, got, c.same)
		}
	}
}

// TestCreateApplicationsWritesTheMarkForASharedInstanceConsumer — the commit of a shared-instance consumer
// carries the mark: the next epoch is 1 + the highest one of any Context, the consumer's Context included.
func TestCreateApplicationsWritesTheMarkForASharedInstanceConsumer(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	if _, err := CreateApplications(context.Background(), d, "acme",
		[]*unstructured.Unstructured{sharedConsumerOf(t, "site", "objects", bound("objects", "e7"))}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	cs := f.Commits()
	if len(cs) != 1 {
		t.Fatalf("%d commits; want one", len(cs))
	}
	marked := false
	for _, p := range cs[0].Paths {
		marked = marked || p == EpochsPath
	}
	if !marked {
		t.Fatalf("the commit writes %v; want the mark %s among them", cs[0].Paths, EpochsPath)
	}
}
