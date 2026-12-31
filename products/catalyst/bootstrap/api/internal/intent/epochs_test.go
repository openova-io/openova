package intent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// pending is the path the install route writes for the binding alias of capability object-storage in acme.
func pending(alias string) string {
	return "mounted/data/acme/shared/binding-" + alias + "/" + PendingEpoch("object-storage")
}

// bound is the binding path of alias at epoch e.
func bound(alias, e string) string { return "mounted/data/acme/shared/binding-" + alias + "/" + e }

// consumerOf is Application name binding each alias at its pending path.
func consumerOf(t *testing.T, name string, aliases ...string) *unstructured.Unstructured {
	t.Helper()
	o := app(t, name)
	for _, a := range aliases {
		_ = unstructured.SetNestedField(o.Object, pending(a), "spec", "parameters", "bindings", a, "path")
	}
	return o
}

// providerOf is Application name holding the Context of alias at its pending path.
func providerOf(t *testing.T, name, alias string) *unstructured.Unstructured {
	t.Helper()
	o := app(t, name)
	_ = unstructured.SetNestedSlice(o.Object, []interface{}{map[string]interface{}{
		"alias": alias, "binding": map[string]interface{}{"path": pending(alias)}}}, "spec", "parameters", "buckets")
	return o
}

func bindingPath(t *testing.T, f *flux, name, alias string) string {
	t.Helper()
	file, _ := fileOf(t, f, name)
	p, _, _ := unstructured.NestedString(file.Object, "spec", "parameters", "bindings", alias, "path")
	return p
}

func contextPath(t *testing.T, f *flux, name string) string {
	t.Helper()
	file, _ := fileOf(t, f, name)
	buckets, _, _ := unstructured.NestedSlice(file.Object, "spec", "parameters", "buckets")
	if len(buckets) != 1 {
		t.Fatalf("%s holds %d Contexts, want 1", name, len(buckets))
	}
	p, _, _ := unstructured.NestedString(buckets[0].(map[string]interface{}), "binding", "path")
	return p
}

func mark(t *testing.T, f *flux) string {
	t.Helper()
	b, _, err := f.Read(context.Background(), testScope, testRepo, EpochsPath)
	if err != nil {
		t.Fatalf("read %s: %v", EpochsPath, err)
	}
	return string(b)
}

// TestCreateApplicationsGivesEveryBindingAnEpochNeverHandedOutBefore — the first bindings of an Organization
// take epochs 1 and 2 and the mark is committed with them; a later create takes the next one; a mark that
// says epochs up to 4 were handed out (their Applications removed since) gives 5, never one of them again.
func TestCreateApplicationsGivesEveryBindingAnEpochNeverHandedOutBefore(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	ctx := context.Background()
	site, provider := consumerOf(t, "site", "objects", "archive"), providerOf(t, "site-objects", "objects")
	if _, err := CreateApplications(ctx, d, "acme", []*unstructured.Unstructured{site, provider}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	commits := f.Commits()
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{"intent/applications/site.yaml", "intent/applications/site-objects.yaml", EpochsPath}) {
		t.Fatalf("commits %+v; want one commit of both Applications and the mark", commits)
	}
	if a, o := bindingPath(t, f, "site", "archive"), bindingPath(t, f, "site", "objects"); a != bound("archive", "e1") || o != bound("objects", "e2") {
		t.Fatalf("site binds archive at %s and objects at %s; want e1 and e2", a, o)
	}
	if p := contextPath(t, f, "site-objects"); p != bound("objects", "e2") {
		t.Fatalf("the provider's Context names %s; want the consumer's path %s", p, bound("objects", "e2"))
	}
	if m := mark(t, f); m != "# commits 1\nobject-storage 2\n" {
		t.Fatalf("mark %q; want object-storage 2", m)
	}
	if p, _, _ := unstructured.NestedString(site.Object, "spec", "parameters", "bindings", "objects", "path"); p != pending("objects") {
		t.Fatalf("the caller's object was changed: %s", p)
	}

	if _, err := CreateApplications(ctx, d, "acme", []*unstructured.Unstructured{consumerOf(t, "blog", "objects")}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if p := bindingPath(t, f, "blog", "objects"); p != bound("objects", "e3") || mark(t, f) != "# commits 2\nobject-storage 3\n" {
		t.Fatalf("blog binds objects at %s, mark %q; want e3 and 3", p, mark(t, f))
	}

	f.Put(testRepo, EpochsPath, []byte("object-storage 4\npostgres 2\n"))
	if _, err := CreateApplications(ctx, d, "acme", []*unstructured.Unstructured{consumerOf(t, "wiki", "objects")}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if p := bindingPath(t, f, "wiki", "objects"); p != bound("objects", "e5") || mark(t, f) != "# commits 1\nobject-storage 5\npostgres 2\n" {
		t.Fatalf("wiki binds objects at %s, mark %q; want e5 and the postgres line kept", p, mark(t, f))
	}
}

// TestCreateApplicationsTakesTheNextEpochWhenTheMarkMoved — another create raised the mark after this one
// read it: the commit's precondition on the mark fails, the create reads the mark again and takes the epoch
// above it, in the new Application and in the reused one's Context alike.
func TestCreateApplicationsTakesTheNextEpochWhenTheMarkMoved(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	putFile(t, f, app(t, "shared-objects"))
	f.Put(testRepo, EpochsPath, []byte("object-storage 6\n"))
	edits := 0
	edit := ApplicationEdit{Name: "shared-objects", Mutate: func(o *unstructured.Unstructured) error {
		if edits++; edits == 1 {
			f.Put(testRepo, EpochsPath, []byte("object-storage 7\n"))
		}
		return unstructured.SetNestedSlice(o.Object, []interface{}{map[string]interface{}{
			"alias": "objects", "binding": map[string]interface{}{"path": pending("objects")}}}, "spec", "parameters", "buckets")
	}}
	if _, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{consumerOf(t, "site", "objects")}, testUser, gitwrite.ViaAPI, edit); err != nil {
		t.Fatal(err)
	}
	if len(f.Commits()) != 1 || edits != 2 {
		t.Fatalf("%d commits after %d edits; want one commit, made again after the mark moved", len(f.Commits()), edits)
	}
	if b, c := bindingPath(t, f, "site", "objects"), contextPath(t, f, "shared-objects"); b != bound("objects", "e8") || c != b {
		t.Fatalf("site binds %s, the Context names %s; want both e8", b, c)
	}
	if m := mark(t, f); m != "# commits 1\nobject-storage 8\n" {
		t.Fatalf("mark %q; want object-storage 8", m)
	}
}

// TestCreateApplicationsRefusesAMarkItCannotRead — a mark that cannot be read could hand out an epoch twice.
func TestCreateApplicationsRefusesAMarkItCannotRead(t *testing.T) {
	for _, body := range []string{"object-storage x\n", "object-storage 0\n", "object-storage\n", "object-storage -2\n", "object-storage 2 3\n",
		"# commits x\n", "# commits 0\n", "#commits 3\n", "# count 3\n", "# commits\n", "# commits 1 2\n"} {
		f, _, d := newAppTest(t, nil)
		f.Put(testRepo, EpochsPath, []byte(body))
		_, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{consumerOf(t, "site", "objects")}, testUser, gitwrite.ViaAPI)
		if !errors.Is(err, ErrInvalid) || len(f.Commits()) != 0 {
			t.Fatalf("mark %q: %v, %d commits; want ErrInvalid and no commit", body, err, len(f.Commits()))
		}
	}
}

// TestUpdateApplicationMovesBothSidesOfABindingInOneCommit — SEC-622: an update that names a new binding writes the
// consumer and the provider with the same epoch in one commit; when the mark moved under it, both take the next one.
func TestUpdateApplicationMovesBothSidesOfABindingInOneCommit(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	putFile(t, f, app(t, "site"))
	putFile(t, f, app(t, "shared-objects"))
	f.Put(testRepo, EpochsPath, []byte("object-storage 6\n"))
	edits := 0
	edit := ApplicationEdit{Name: "shared-objects", Mutate: func(o *unstructured.Unstructured) error {
		if edits++; edits == 1 {
			f.Put(testRepo, EpochsPath, []byte("object-storage 7\n"))
		}
		return unstructured.SetNestedSlice(o.Object, []interface{}{map[string]interface{}{
			"alias": "objects", "binding": map[string]interface{}{"path": pending("objects")}}}, "spec", "parameters", "buckets")
	}}
	bind := func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, pending("objects"), "spec", "parameters", "bindings", "objects", "path")
	}
	if _, err := UpdateApplication(context.Background(), d, "acme", "site", "", bind, testUser, gitwrite.ViaAPI, edit); err != nil {
		t.Fatal(err)
	}
	if len(f.Commits()) != 1 || edits != 2 {
		t.Fatalf("%d commits after %d edits; want one commit, made again after the mark moved", len(f.Commits()), edits)
	}
	if b, c := bindingPath(t, f, "site", "objects"), contextPath(t, f, "shared-objects"); b != bound("objects", "e8") || c != b {
		t.Fatalf("site binds %s, the Context names %s; want both e8", b, c)
	}
	if m := mark(t, f); m != "# commits 1\nobject-storage 8\n" {
		t.Fatalf("mark %q; want object-storage 8", m)
	}
}

// holder is provider Application name whose Context names capability object-storage at bound(alias, e), as
// the install route writes it.
func holder(t *testing.T, name, alias, e string) *unstructured.Unstructured {
	t.Helper()
	o := app(t, name)
	_ = unstructured.SetNestedSlice(o.Object, []interface{}{map[string]interface{}{"capability": "object-storage",
		"alias": alias, "binding": map[string]interface{}{"path": bound(alias, e)}}}, "spec", "parameters", "buckets")
	return o
}

// TestCreateApplicationsNeverHandsOutAHeldEpochWhenTheMarkIsLostOrLowered — Contexts of the tree hold epochs 1
// to 3 of object-storage; the mark is deleted, emptied, has its line removed or lowered: the next binding takes
// e4, above every epoch of the tree, never a held one; the commit's mark says 4 and a log line names the
// repair. A Context that names no capability counts for every capability.
func TestCreateApplicationsNeverHandsOutAHeldEpochWhenTheMarkIsLostOrLowered(t *testing.T) {
	for name, body := range map[string]*string{"deleted": nil, "emptied": ptr(""), "line removed": ptr("postgres 2\n"),
		"lowered": ptr("object-storage 1\n"), "lowered with the count": ptr("# commits 9\nobject-storage 2\n")} {
		f, _, d := newAppTest(t, nil)
		for i, e := range []string{"e1", "e2", "e3"} {
			putFile(t, f, holder(t, "objects-"+e, []string{"objects", "archive", "media"}[i], e))
		}
		if body != nil {
			f.Put(testRepo, EpochsPath, []byte(*body))
		}
		var logs bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		_, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{consumerOf(t, "wiki", "objects")}, testUser, gitwrite.ViaAPI)
		slog.SetDefault(old)
		if err != nil {
			t.Fatalf("mark %s: %v", name, err)
		}
		if p := bindingPath(t, f, "wiki", "objects"); p != bound("objects", "e4") {
			t.Fatalf("mark %s: wiki binds %s; want e4, above every epoch the tree holds", name, p)
		}
		if m := mark(t, f); !strings.Contains(m, "object-storage 4\n") {
			t.Fatalf("mark %s: the commit wrote %q; want object-storage 4", name, m)
		}
		if !strings.Contains(logs.String(), "this commit repairs it") || !strings.Contains(logs.String(), "object-storage") {
			t.Fatalf("mark %s: log %q; want the repair named", name, logs.String())
		}
	}

	f, _, d := newAppTest(t, nil)
	f.Put(testRepo, ApplicationPath("archive-objects"), []byte(handWritten))
	if _, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{consumerOf(t, "wiki", "objects")}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if p := bindingPath(t, f, "wiki", "objects"); p != bound("objects", "e2") {
		t.Fatalf("wiki binds %s; want e2, above the e1 a Context without a capability holds", p)
	}
}

func ptr(s string) *string { return &s }

func TestPendingCapability(t *testing.T) {
	for in, want := range map[string]string{
		pending("objects"):                          "object-storage",
		"mounted/data/acme/shared/binding-x/e1":     "",
		"mounted/data/acme/shared/binding-x/e{}":    "",
		"other/acme/shared/binding-x/e{postgres}":   "",
		"mounted/data/acme/shared/binding-x/e{pg":   "",
		"mounted/data/acme/shared/binding-x/e{pg}x": "",
	} {
		if got, ok := pendingCapability(in); got != want || ok != (want != "") {
			t.Fatalf("pendingCapability(%q) = %q %v; want %q", in, got, ok, want)
		}
	}
}
