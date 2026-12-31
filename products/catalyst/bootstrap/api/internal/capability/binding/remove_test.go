package binding

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// removalEnv is the fleet repository of newSharedTest whose documents hold the sections of acme's apps (each
// projected into the placement of its implementation) and bravo's section of the self-hosted module; acme's
// repository holds the files of apps.
func removalEnv(t *testing.T, apps ...*unstructured.Unstructured) (*fake.Writer, intent.Deps) {
	t.Helper()
	w := newSharedTest(t)
	for _, a := range apps {
		raw, err := yaml.Marshal(a.Object)
		if err != nil {
			t.Fatal(err)
		}
		w.Put(intent.TenantRepo("acme"), intent.ApplicationPath(a.GetName()), raw)
	}
	if _, err := project(t, w, []capability.Placement{selfHosted, managed}, apps...); err != nil {
		t.Fatal(err)
	}
	shop := withContext("shop", "objects", selfHosted.Blueprint, func(c map[string]interface{}) {
		c["consumer"] = map[string]interface{}{"namespace": "bravo"}
		c["binding"] = map[string]interface{}{"path": "mounted/data/bravo/shared/binding-objects/e1"}
	})
	if _, err := Project(context.Background(), w, sharedFQDN, "bravo", []capability.Placement{selfHosted}, nil,
		Fixed([]*unstructured.Unstructured{shop}), sharedAuthor); err != nil {
		t.Fatal(err)
	}
	return w, intent.Deps{Git: w, FQDN: sharedFQDN}
}

// holds reports whether every region's document of module holds a section of org.
func holds(t *testing.T, w gitwrite.Writer, module, org string) bool {
	t.Helper()
	for _, r := range sharedRegions {
		if _, ok := sections(t, w, r, module)[org]; !ok {
			return false
		}
	}
	return true
}

// TestRemoveSections_AnApplicationsRemovalKeepsTheOthers — the section is rebuilt without the removed Application
// and keeps every other one of the Organization.
func TestRemoveSections_AnApplicationsRemovalKeepsTheOthers(t *testing.T) {
	site, blog := sharedApp("site", "objects", selfHosted.Blueprint, "e1"), sharedApp("blog", "files", selfHosted.Blueprint, "e1")
	w, d := removalEnv(t, site, blog)
	if r := RemoveSections(context.Background(), d, nil, "acme", []string{"site"}, sharedAuthor); r != nil {
		t.Fatalf("refusal %+v", r)
	}
	if inPlace(t, w, selfHosted.Module, site) || !inPlace(t, w, selfHosted.Module, blog) {
		t.Fatal("the removal did not take site alone out of acme's section")
	}
}

// TestRemoveSections_TheLastRemovalDeletesTheSection — once the Organization's last binding of a document goes,
// its key goes with it; another Organization's section stays.
func TestRemoveSections_TheLastRemovalDeletesTheSection(t *testing.T) {
	w, d := removalEnv(t, sharedApp("site", "objects", selfHosted.Blueprint, "e1"))
	if r := RemoveSections(context.Background(), d, nil, "acme", []string{"site"}, sharedAuthor); r != nil {
		t.Fatalf("refusal %+v", r)
	}
	for _, r := range sharedRegions {
		sec := sections(t, w, r, selfHosted.Module)
		if _, ok := sec["acme"]; ok {
			t.Fatalf("region %s still holds acme's section after its last Application went: %v", r, sec)
		}
		if _, ok := sec["bravo"]; !ok {
			t.Fatalf("region %s lost bravo's section: %v", r, sec)
		}
	}
}

// TestRemoveSections_AnOrganizationsRemovalMarksEverySection — gone nil is the Organization's removal: in every shared
// document that holds its section the mark of a removed Organization takes its place, in one commit.
func TestRemoveSections_AnOrganizationsRemovalMarksEverySection(t *testing.T) {
	w, d := removalEnv(t, sharedApp("site", "objects", selfHosted.Blueprint, "e1"), sharedApp("vault", "files", managed.Blueprint, "e1"))
	if !holds(t, w, selfHosted.Module, "acme") || !holds(t, w, managed.Module, "acme") {
		t.Fatal("the fixture holds no section of acme in both modules")
	}
	before := len(w.Commits())
	if r := RemoveSections(context.Background(), d, nil, "acme", nil, sharedAuthor); r != nil {
		t.Fatalf("refusal %+v", r)
	}
	if n := len(w.Commits()) - before; n != 1 {
		t.Fatalf("%d commits; want one", n)
	}
	marked(t, w, selfHosted.Module, "acme")
	marked(t, w, managed.Module, "acme")
	if !holds(t, w, selfHosted.Module, "bravo") {
		t.Fatal("the removal of acme took bravo's section")
	}
}

// TestRemoveSections_ASectionOfALaterRegionAloneIsRemoved — the first region's document no longer holds acme's
// section, a later region's still does: the Organization's removal takes it out of that region too.
func TestRemoveSections_ASectionOfALaterRegionAloneIsRemoved(t *testing.T) {
	w, d := removalEnv(t, sharedApp("site", "objects", selfHosted.Blueprint, "e1"))
	first := sections(t, w, sharedRegions[0], selfHosted.Module)
	delete(first, "acme")
	values, err := yaml.Marshal(map[string]interface{}{ContextsKey: first})
	if err != nil {
		t.Fatal(err)
	}
	content, err := compliance.Serialize(contextsObject(selfHosted, string(values)), "c-first")
	if err != nil {
		t.Fatal(err)
	}
	w.Put(compliance.FleetRepo, regionFile(sharedFQDN, sharedRegions[0], selfHosted.Module, ContextsFile), content)
	last := sharedRegions[len(sharedRegions)-1]
	if _, ok := sections(t, w, last, selfHosted.Module)["acme"]; !ok {
		t.Fatal("the fixture holds no section of acme in the last region")
	}
	if r := RemoveSections(context.Background(), d, nil, "acme", nil, sharedAuthor); r != nil {
		t.Fatalf("refusal %+v", r)
	}
	marked(t, w, selfHosted.Module, "acme")
	if !holds(t, w, selfHosted.Module, "bravo") {
		t.Fatal("the removal of acme took bravo's section")
	}
}

// TestRemoveSections_AFailedCommitRemovesNothing — the fleet commit fails: 503 shared-section-not-written, and the
// section is as it was, so the route deletes no record.
func TestRemoveSections_AFailedCommitRemovesNothing(t *testing.T) {
	site := sharedApp("site", "objects", selfHosted.Blueprint, "e1")
	w, _ := removalEnv(t, site)
	for _, gone := range [][]string{{"site"}, nil} {
		r := RemoveSections(context.Background(), intent.Deps{Git: failingFleet{w}, FQDN: sharedFQDN}, nil, "acme", gone, sharedAuthor)
		if r == nil || r.Status != http.StatusServiceUnavailable || r.Code != "shared-section-not-written" {
			t.Fatalf("gone %v: refusal %+v, want 503 shared-section-not-written", gone, r)
		}
		if !inPlace(t, w, selfHosted.Module, site) {
			t.Fatalf("gone %v: a failed removal changed the section", gone)
		}
	}
}

// TestRebuild_TheSectionsFollowTheRepositoryAsItIs — the last step of a removal: an entry whose record is gone
// (blog's, written by a call that interleaved) leaves every region, the entry of the record that stays is kept, and
// the Organization's removal (deleted) leaves its mark alone while the other Organization's stays.
func TestRebuild_TheSectionsFollowTheRepositoryAsItIs(t *testing.T) {
	ctx := context.Background()
	site := sharedApp("site", "objects", selfHosted.Blueprint, "e1")
	blog := sharedApp("blog", "pages", selfHosted.Blueprint, "e1")
	w, d := removalEnv(t, site)
	if _, err := project(t, w, []capability.Placement{selfHosted, managed}, site, blog); err != nil {
		t.Fatal(err)
	}
	if !inPlace(t, w, selfHosted.Module, blog) {
		t.Fatal("the test's entry without a record is not written")
	}
	if r := Rebuild(ctx, d, nil, "acme", false, sharedAuthor); r != nil {
		t.Fatalf("refusal %+v", r)
	}
	if inPlace(t, w, selfHosted.Module, blog) || !inPlace(t, w, selfHosted.Module, site) {
		t.Fatalf("after the rebuild blog's entry in place %v, site's %v; want false, true",
			inPlace(t, w, selfHosted.Module, blog), inPlace(t, w, selfHosted.Module, site))
	}
	if r := Rebuild(ctx, d, nil, "acme", true, sharedAuthor); r != nil {
		t.Fatalf("refusal %+v", r)
	}
	marked(t, w, selfHosted.Module, "acme")
	if _, ok := sections(t, w, sharedRegions[0], managed.Module)["acme"]; ok {
		t.Fatal("a document that never named acme is given its mark")
	}
	if !holds(t, w, selfHosted.Module, "bravo") {
		t.Fatal("the Organization's rebuild removed bravo's section")
	}
}

// TestRemoveSections_NothingToRebuildCommitsNothing — an Application with no shared binding, an Organization with
// no section and a fleet repository with no region folder: no refusal and no commit.
func TestRemoveSections_NothingToRebuildCommitsNothing(t *testing.T) {
	w, d := removalEnv(t, sharedApp("site", "objects", selfHosted.Blueprint, "e1"))
	plain := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]interface{}{"name": "plain", "namespace": "acme"}}}
	raw, err := yaml.Marshal(plain.Object)
	if err != nil {
		t.Fatal(err)
	}
	w.Put(intent.TenantRepo("acme"), intent.ApplicationPath("plain"), raw)
	before := len(w.Commits())
	for _, c := range []struct {
		org  string
		gone []string
	}{{"acme", []string{"plain"}}, {"charlie", nil}} {
		if r := RemoveSections(context.Background(), d, nil, c.org, c.gone, sharedAuthor); r != nil {
			t.Fatalf("%s %v: refusal %+v", c.org, c.gone, r)
		}
	}
	empty := fake.New()
	t.Cleanup(empty.Close)
	if r := RemoveSections(context.Background(), intent.Deps{Git: empty, FQDN: sharedFQDN}, nil, "acme", nil, sharedAuthor); r != nil {
		t.Fatalf("no region folder: refusal %+v", r)
	}
	if n := len(w.Commits()) - before; n != 0 || len(empty.Commits()) != 0 {
		t.Fatalf("%d and %d commits; want none", n, len(empty.Commits()))
	}
}

// TestRemovalWritten_AFullDocumentIsWrittenForTheRemoval — the answers of Project that RemoveSections and Rebuild
// count as written: none; ErrOrganizationGone; a *FullError, wrapped too, because the Contexts it names were out of
// the section before the removal as well (admit places the Contexts already in the section first), so the records
// the removal removes are out of the section it wrote. Any other answer is not written and the route answers 503.
func TestRemovalWritten_AFullDocumentIsWrittenForTheRemoval(t *testing.T) {
	full := &FullError{Left: []Refused{{Reason: "the shared release is full"}}}
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, true},
		{ErrOrganizationGone, true},
		{full, true},
		{errors.Join(errors.New("the commit"), full), true},
		{errors.New("a conflict past the bounded retry"), false},
	} {
		if got := removalWritten(c.err); got != c.want {
			t.Errorf("removalWritten(%v) = %v; want %v", c.err, got, c.want)
		}
	}
}
