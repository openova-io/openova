package binding

import (
	"context"
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/core/controllers/pkg/orgruntime"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// runtimeCache shows the HelmReleases of flux-system it names.
type runtimeCache struct {
	noCache
	releases map[string]bool
}

func (c runtimeCache) Get(_, kind, namespace, name string) *unstructured.Unstructured {
	if kind != "helmrelease" || namespace != orgruntime.KitNamespace || !c.releases[name] {
		return nil
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{"kind": "HelmRelease"}}
}

// runtimeDeps is the Sovereign over w whose cache shows releases; putOrganization gives acme the identity id.
func runtimeDeps(w *fake.Writer, releases ...string) intent.Deps {
	c := runtimeCache{releases: map[string]bool{}}
	for _, r := range releases {
		c.releases[r] = true
	}
	return intent.Deps{Git: w, Cache: c, FQDN: sharedFQDN}
}

func putOrganization(w *fake.Writer, id string) {
	w.Put(intent.OfferRepo, intent.OrganizationPath(sharedFQDN, "acme"),
		[]byte(fmt.Sprintf("kind: Organization\nmetadata:\n  name: acme\n  annotations:\n    %s: %s\n", intent.OrganizationIDAnnotation, id)))
}

func order(t *testing.T, d intent.Deps) bool {
	t.Helper()
	before := len(d.Git.(*fake.Writer).Commits())
	done, wrote, err := OrderRuntimeBackup(context.Background(), func(context.Context, string) (intent.Deps, error) { return d, nil }, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if made := len(d.Git.(*fake.Writer).Commits()) > before; made != wrote {
		t.Errorf("it says that it wrote: %v, and a commit was made: %v", wrote, made)
	}
	return done
}

// held answers alias -> binding path of acme's section in every region; the regions hold the same.
func held(t *testing.T, w *fake.Writer) map[string]string {
	t.Helper()
	var first map[string]string
	for i, region := range sharedRegions {
		out := map[string]string{}
		section, _ := sections(t, w, region, selfHosted.Module)["acme"].(map[string]interface{})
		list, _ := section["acme"].([]interface{})
		for _, e := range list {
			m := e.(map[string]interface{})
			out[text(m["alias"])] = text(m["binding"].(map[string]interface{})["path"])
		}
		if i == 0 {
			first = out
		} else if fmt.Sprint(out) != fmt.Sprint(first) {
			t.Fatalf("region %s holds %v, the first region %v", region, out, first)
		}
	}
	return first
}

// TestOrderRuntimeBackup — the backup of the agent runtime's database has its Context in every region once both
// releases stand, at the path the Organization controller reads, and a second run commits nothing.
func TestOrderRuntimeBackup(t *testing.T) {
	w := newSharedTest(t)
	putOrganization(w, "first")
	for _, releases := range [][]string{nil, {orgruntime.Release}, {orgruntime.ObjectStore}} {
		if order(t, runtimeDeps(w, releases...)) {
			t.Errorf("with the releases %v alone it is ordered", releases)
		}
	}
	d := runtimeDeps(w, orgruntime.Release, orgruntime.ObjectStore)
	if !order(t, d) {
		t.Fatal("not ordered")
	}
	want := orgruntime.BackupPath("acme", "first")
	if got := held(t, w); len(got) != 1 || got[orgruntime.BackupAlias] != want {
		t.Fatalf("the section holds %v, want %s alone", got, want)
	}
	section := sections(t, w, "r-a", selfHosted.Module)["acme"].(map[string]interface{})
	entry := section["acme"].([]interface{})[0].(map[string]interface{})
	if err := CheckContext(selfHosted.Blueprint, entry); err != nil {
		t.Errorf("the chart refuses the Context: %v", err)
	}
	commits := len(w.Commits())
	if !order(t, d) || len(w.Commits()) != commits {
		t.Errorf("the second run made %d commits", len(w.Commits())-commits)
	}
}

// TestRuntimeBackupStays — a write for an Application keeps the backup of the agent runtime, also when the cache
// does not show the releases, and when it runs dry; the Organization made again under the name gets its own.
func TestRuntimeBackupStays(t *testing.T) {
	w := newSharedTest(t)
	putOrganization(w, "first")
	d := runtimeDeps(w, orgruntime.Release, orgruntime.ObjectStore)
	order(t, d)
	first := orgruntime.BackupPath("acme", "first")
	site := identified(sharedApp("site", "media", selfHosted.Blueprint, "e1"), "first")
	putRecord(t, w, "acme", site)
	for name, deps := range map[string]intent.Deps{"cache with the releases": d, "cache without them": runtimeDeps(w)} {
		if r := WriteSectionsOf(context.Background(), deps, nil, "acme", []*unstructured.Unstructured{site}, nil, "", sharedAuthor); r != nil {
			t.Fatalf("%s: %v", name, r)
		}
		if got := held(t, w); got[orgruntime.BackupAlias] != first || got["media"] == "" {
			t.Errorf("%s: the section holds %v", name, got)
		}
	}
	docs, _, _, err := DryProject(context.Background(), w, sharedFQDN, "acme", []capability.Placement{selfHosted}, []*unstructured.Unstructured{site})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(docs[selfHosted.Module]["acme"].(map[string]interface{})["acme"].([]interface{})); n != 2 {
		t.Errorf("the dry run holds %d Contexts, want 2", n)
	}

	putOrganization(w, "second")
	own := identified(sharedApp("site", "media", selfHosted.Blueprint, "e2"), "second")
	putRecord(t, w, "acme", own)
	if r := WriteSectionsOf(context.Background(), runtimeDeps(w), nil, "acme", []*unstructured.Unstructured{own}, nil, "", sharedAuthor); r != nil {
		t.Fatal(r)
	}
	if got := held(t, w); got[orgruntime.BackupAlias] != "" {
		t.Errorf("the next Organization of the name holds the backup of the one before: %v", got)
	}
	order(t, d)
	if got := held(t, w); got[orgruntime.BackupAlias] != orgruntime.BackupPath("acme", "second") {
		t.Errorf("the next Organization of the name has no backup of its own: %v", got)
	}
}

// TestRuntimeBackupAliasIsReserved — no Application has the alias of the platform's own binding, whatever its age.
func TestRuntimeBackupAliasIsReserved(t *testing.T) {
	own, err := runtimeBackup("acme", "first")
	if err != nil {
		t.Fatal(err)
	}
	app := SharedBindings([]*unstructured.Unstructured{sharedApp("site", orgruntime.BackupAlias, selfHosted.Blueprint, "e1")})
	ok, refused := Trusted("acme", append(app, own))
	if len(ok) != 1 || !ok[0].platform || len(refused) != 1 || refused[0].Application != "site" {
		t.Errorf("kept %v, refused %v", ok, refused)
	}
}

// TestRuntimeBackupGoesWithTheOrganization — the removal of the Organization takes the Context with the others.
func TestRuntimeBackupGoesWithTheOrganization(t *testing.T) {
	w := newSharedTest(t)
	putOrganization(w, "first")
	d := runtimeDeps(w, orgruntime.Release, orgruntime.ObjectStore)
	order(t, d)
	if r := RemoveSections(context.Background(), d, nil, "acme", nil, sharedAuthor); r != nil {
		t.Fatal(r)
	}
	if got := held(t, w); len(got) != 0 {
		t.Errorf("the section of the removed Organization holds %v", got)
	}
}
