package binding

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const sharedFQDN = "t1.omani.works"

var (
	sharedRegions = []string{"r-a", "r-b"}
	selfHosted    = capability.Placement{Blueprint: "bp-object-bucket", Namespace: "seaweedfs", SharedInstance: "bp-object-bucket", Module: "object-bucket"}
	managed       = capability.Placement{Blueprint: "bp-object-bucket-managed", Namespace: "catalyst-infra", SharedInstance: "bp-object-bucket-managed", Module: "object-bucket-managed", InstanceInModule: true, ChartRepository: "bp-flux"}
	sharedAuthor  = gitwrite.Identity{Name: "Ada", Email: "ada@acme.omani.homes"}
)

// newSharedTest is the fake fleet repository with two region folders.
func newSharedTest(t *testing.T) *fake.Writer {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	for _, r := range sharedRegions {
		w.Put(compliance.FleetRepo, "clusters/"+sharedFQDN+"/regions/"+r+"/orgs/acme.yaml", []byte("kind: Organization\n"))
	}
	for _, o := range []string{"acme", "bravo"} { // the Organizations' files: OrgReader answers them alive
		w.Put(intent.OfferRepo, intent.OrganizationPath(sharedFQDN, o), []byte("kind: Organization\nmetadata:\n  name: "+o+"\n"))
	}
	return w
}

// sharedApp is Application name of Organization acme, bound under alias to implementation's shared instance at
// epoch e with a Context the chart renders.
func sharedApp(name, alias, implementation, e string) *unstructured.Unstructured {
	return withContext(name, alias, implementation, func(c map[string]interface{}) {
		c["binding"] = map[string]interface{}{"path": "mounted/data/acme/shared/binding-" + alias + "/" + e}
	})
}

// withContext is sharedApp at epoch e1 with its Context changed by edit.
func withContext(name, alias, implementation string, edit func(map[string]interface{})) *unstructured.Unstructured {
	c := map[string]interface{}{"name": name, "capability": "object-storage", "contract": "v1", "alias": alias,
		"binding":  map[string]interface{}{"path": "mounted/data/acme/shared/binding-" + alias + "/e1"},
		"consumer": map[string]interface{}{"namespace": "acme"}}
	edit(c)
	p, _, _ := unstructured.NestedString(c, "binding", "path")
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]interface{}{"name": name, "namespace": "acme"},
		"spec": map[string]interface{}{"parameters": map[string]interface{}{"bindings": map[string]interface{}{
			alias: map[string]interface{}{"capability": "object-storage", "implementation": implementation, "path": p, "context": c},
		}}},
	}}
}

// failingFleet is a Writer whose commits to the fleet repository fail: the second commit of the route.
type failingFleet struct{ *fake.Writer }

func (f failingFleet) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if c.Repo == compliance.FleetRepo {
		return gitwrite.Result{}, errors.New("gitea answered 503")
	}
	return f.Writer.Commit(ctx, c)
}

// sections reads the organizationContexts of module's file in region.
func sections(t *testing.T, w gitwrite.Writer, region, module string) map[string]interface{} {
	t.Helper()
	raw, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(sharedFQDN, []string{module}, sharedRegions),
		compliance.FleetRepo, regionFile(sharedFQDN, region, module, ContextsFile))
	if err != nil {
		t.Fatalf("read %s of %s: %v", ContextsFile, region, err)
	}
	doc, err := readContexts(raw)
	if err != nil {
		t.Fatal(err)
	}
	return doc.sections
}

func project(t *testing.T, w gitwrite.Writer, ps []capability.Placement, apps ...*unstructured.Unstructured) (gitwrite.Result, error) {
	t.Helper()
	return Project(context.Background(), w, sharedFQDN, "acme", ps, map[string]string{managed.Blueprint: "1.4.0"}, Fixed(apps), sharedAuthor)
}

func inPlace(t *testing.T, w gitwrite.Writer, module string, app *unstructured.Unstructured) bool {
	t.Helper()
	ok, err := InPlace(context.Background(), w, sharedFQDN, "acme", module, SharedBindings([]*unstructured.Unstructured{app})[0])
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// TestProjectWritesTheSectionIntoEveryRegionInOneCommit — the Organization's section of the implementation's
// ConfigMap goes into every region's folder through the region-platform scope, in one commit of the fleet
// repository; slot 63 installs the self-hosted instance, so no HelmRelease is written for it.
func TestProjectWritesTheSectionIntoEveryRegionInOneCommit(t *testing.T) {
	w := newSharedTest(t)
	site := sharedApp("site", "objects", selfHosted.Blueprint, "e1")
	if inPlace(t, w, selfHosted.Module, site) {
		t.Fatal("the section is in place before any commit")
	}
	if _, err := project(t, w, []capability.Placement{selfHosted}, site); err != nil {
		t.Fatal(err)
	}
	cs := w.Commits()
	if len(cs) != 1 || cs[0].Repo != compliance.FleetRepo || !strings.Contains(cs[0].Message, ProjectSummary) {
		t.Fatalf("commits %+v; want one commit of the fleet repository", cs)
	}
	for _, r := range sharedRegions {
		want := regionFile(sharedFQDN, r, selfHosted.Module, ContextsFile)
		found := false
		for _, p := range cs[0].Paths {
			found = found || p == want
			if strings.HasSuffix(p, InstanceFile) {
				t.Fatalf("the commit writes %s; slot 63 installs the self-hosted instance", p)
			}
		}
		if !found {
			t.Fatalf("the commit writes %v; want %s", cs[0].Paths, want)
		}
		sec, _ := sections(t, w, r, selfHosted.Module)["acme"].(map[string]interface{})
		if list, _ := sec["acme"].([]interface{}); len(list) != 1 {
			t.Fatalf("region %s holds section %v; want the one Context under acme", r, sec)
		}
	}
	if !inPlace(t, w, selfHosted.Module, site) {
		t.Fatal("the section is not in place after the commit")
	}
}

// TestProjectReplacesOnlyThisOrganizationsSection — the section is rebuilt whole from the Organization's
// Applications: a Context no Application holds any more leaves it, another Organization's section stays.
func TestProjectReplacesOnlyThisOrganizationsSection(t *testing.T) {
	w := newSharedTest(t)
	before := `organizationContexts: {acme: {acme-old: [{alias: gone}]}, bravo: {bravo: [{name: shop, capability: object-storage, contract: v1,
  alias: kept, binding: {path: mounted/data/bravo/shared/binding-kept/e1}, consumer: {namespace: bravo}}]}}` + "\n"
	content, err := compliance.Serialize(contextsObject(selfHosted, before), "c-before")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range sharedRegions {
		w.Put(compliance.FleetRepo, regionFile(sharedFQDN, r, selfHosted.Module, ContextsFile), content)
	}
	if _, err := project(t, w, []capability.Placement{selfHosted}, sharedApp("site", "objects", selfHosted.Blueprint, "e2")); err != nil {
		t.Fatal(err)
	}
	for _, r := range sharedRegions {
		s := sections(t, w, r, selfHosted.Module)
		acme, _ := s["acme"].(map[string]interface{})
		if _, stale := acme["acme-old"]; stale || acme["acme"] == nil {
			t.Fatalf("region %s: acme's section is %v; want only acme", r, acme)
		}
		if bravo, _ := s["bravo"].(map[string]interface{}); bravo["bravo"] == nil {
			t.Fatalf("region %s: bravo's section is %v; want it kept", r, s["bravo"])
		}
		raw, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(sharedFQDN, []string{selfHosted.Module}, sharedRegions),
			compliance.FleetRepo, regionFile(sharedFQDN, r, selfHosted.Module, ContextsFile))
		if err != nil {
			t.Fatal(err)
		}
		doc, err := readContexts(raw)
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid([]byte(doc.values)) {
			t.Fatalf("region %s: the values document is not JSON, which the gate's checks read without a YAML parser: %q", r, doc.values)
		}
	}
}

// TestProjectWritesTheManagedInstanceOnceWithoutDependsOn — a managed implementation's instance is a
// flux-system HelmRelease written into the module only while none is there, reading the Contexts through an
// optional valuesFrom, with no dependsOn.
func TestProjectWritesTheManagedInstanceOnceWithoutDependsOn(t *testing.T) {
	w := newSharedTest(t)
	if _, err := project(t, w, []capability.Placement{managed}, sharedApp("site", "objects", managed.Blueprint, "e1")); err != nil {
		t.Fatal(err)
	}
	raw, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(sharedFQDN, []string{managed.Module}, sharedRegions),
		compliance.FleetRepo, regionFile(sharedFQDN, sharedRegions[1], managed.Module, InstanceFile))
	if err != nil {
		t.Fatalf("no HelmRelease in the second region: %v", err)
	}
	var hr map[string]interface{}
	if err := yaml.Unmarshal(raw, &hr); err != nil {
		t.Fatal(err)
	}
	spec, _ := hr["spec"].(map[string]interface{})
	vf, _ := spec["valuesFrom"].([]interface{})
	ref, _ := vf[0].(map[string]interface{})
	if hr["kind"] != "HelmRelease" || spec["dependsOn"] != nil || spec["targetNamespace"] != managed.Namespace ||
		ref["name"] != ContextsConfigMap(managed) || ref["optional"] != true {
		t.Fatalf("HelmRelease spec %v; want the managed instance reading %s, optional, with no dependsOn", spec, ContextsConfigMap(managed))
	}
	chart, _ := spec["chart"].(map[string]interface{})
	chartSpec, _ := chart["spec"].(map[string]interface{})
	if src, _ := chartSpec["sourceRef"].(map[string]interface{}); src["kind"] != "HelmRepository" || src["name"] != managed.ChartRepository {
		t.Fatalf("chart source %v; want the HelmRepository %s the contract file names", chartSpec["sourceRef"], managed.ChartRepository)
	}
	if _, err := project(t, w, []capability.Placement{managed},
		sharedApp("site", "objects", managed.Blueprint, "e1"), sharedApp("wiki", "objects", managed.Blueprint, "e2")); err != nil {
		t.Fatal(err)
	}
	cs := w.Commits()
	for _, p := range cs[len(cs)-1].Paths {
		if strings.HasSuffix(p, InstanceFile) {
			t.Fatalf("the second commit writes %s again", p)
		}
	}
}

// staleInstance answers the managed instance's file as absent, as a call that read it before another call wrote it.
type staleInstance struct{ *fake.Writer }

func (s staleInstance) Read(ctx context.Context, sc gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	if strings.HasSuffix(path, InstanceFile) {
		return nil, "", gitwrite.ErrNotFound
	}
	return s.Writer.Read(ctx, sc, r, path)
}

// instanceFiles is the managed instance's HelmRelease of every region, in region order.
func instanceFiles(t *testing.T, w gitwrite.Writer) string {
	t.Helper()
	var out []string
	for _, region := range sharedRegions {
		raw, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(sharedFQDN, []string{managed.Module}, sharedRegions),
			compliance.FleetRepo, regionFile(sharedFQDN, region, managed.Module, InstanceFile))
		if err != nil {
			t.Fatalf("no HelmRelease in region %s: %v", region, err)
		}
		out = append(out, string(raw))
	}
	return strings.Join(out, "\n---\n")
}

// TestProjectNeverRewritesAnExistingManagedInstance — two consumers of one managed implementation: the HelmRelease
// is written once; a second call that read it as absent is refused whole, and a later call, even at another
// catalogue version, changes only the Contexts document, never the HelmRelease or the values set in it since.
func TestProjectNeverRewritesAnExistingManagedInstance(t *testing.T) {
	w := newSharedTest(t)
	site := sharedApp("site", "objects", managed.Blueprint, "e1")
	wiki := sharedApp("wiki", "objects", managed.Blueprint, "e2")
	if _, err := project(t, w, []capability.Placement{managed}, site); err != nil {
		t.Fatal(err)
	}
	for _, region := range sharedRegions {
		path := regionFile(sharedFQDN, region, managed.Module, InstanceFile)
		raw, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(sharedFQDN, []string{managed.Module}, sharedRegions), compliance.FleetRepo, path)
		if err != nil {
			t.Fatal(err)
		}
		w.Put(compliance.FleetRepo, path, append(raw, []byte("# the values a sovereign-admin set since: replicas 5\n")...))
	}
	first := instanceFiles(t, w)
	if _, err := project(t, staleInstance{w}, []capability.Placement{managed}, site, wiki); err == nil {
		t.Fatal("a call that read the HelmRelease as absent wrote over the existing one")
	}
	if instanceFiles(t, w) != first || inPlace(t, w, managed.Module, wiki) {
		t.Fatal("the refused call changed the HelmRelease or wrote wiki's Context")
	}
	if _, err := Project(context.Background(), w, sharedFQDN, "acme", []capability.Placement{managed},
		map[string]string{managed.Blueprint: "1.5.0"}, Fixed([]*unstructured.Unstructured{site, wiki}), sharedAuthor); err != nil {
		t.Fatal(err)
	}
	if instanceFiles(t, w) != first {
		t.Fatal("the second consumer's call rewrote or reset the managed instance's HelmRelease")
	}
	cs := w.Commits()
	for _, p := range cs[len(cs)-1].Paths {
		if !strings.HasSuffix(p, "/"+ContextsFile) {
			t.Fatalf("the second consumer's commit writes %s; only the Contexts document changes", p)
		}
	}
	if !inPlace(t, w, managed.Module, site) || !inPlace(t, w, managed.Module, wiki) {
		t.Fatal("the Contexts document does not hold both consumers")
	}
}

// TestProjectAFailedCommitHealsOnTheNextCall — the fleet commit fails and nothing is in place; the next call
// rebuilds the section from the same Applications and writes it.
func TestProjectAFailedCommitHealsOnTheNextCall(t *testing.T) {
	w := newSharedTest(t)
	site := sharedApp("site", "objects", selfHosted.Blueprint, "e1")
	if _, err := project(t, failingFleet{w}, []capability.Placement{selfHosted}, site); err == nil {
		t.Fatal("the fleet commit failed and Project answered no error")
	}
	if len(w.Commits()) != 0 || inPlace(t, w, selfHosted.Module, site) {
		t.Fatal("a failed commit left a section")
	}
	if _, err := project(t, w, []capability.Placement{selfHosted}, site); err != nil {
		t.Fatal(err)
	}
	if !inPlace(t, w, selfHosted.Module, site) {
		t.Fatal("the next call did not write the section")
	}
}

// TestProjectAnUnchangedCallCommitsNothing — the route is idempotent: a second call with the same Applications
// rebuilds the same section, keeps its change identifier, and makes no commit.
func TestProjectAnUnchangedCallCommitsNothing(t *testing.T) {
	w := newSharedTest(t)
	site := sharedApp("site", "objects", selfHosted.Blueprint, "e1")
	for i := 0; i < 2; i++ {
		if _, err := project(t, w, []capability.Placement{selfHosted}, site); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(w.Commits()); n != 1 {
		t.Fatalf("%d commits; want one", n)
	}
}

// interleaved is a Writer whose first commit lets Organization bravo's projection land first, so acme's commit
// meets a file that changed after acme read it.
type interleaved struct {
	*fake.Writer
	t       *testing.T
	commits int
}

func (i *interleaved) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	i.commits++
	if i.commits == 1 {
		shop := withContext("shop", "objects", selfHosted.Blueprint, func(c map[string]interface{}) {
			c["consumer"] = map[string]interface{}{"namespace": "bravo"}
			c["binding"] = map[string]interface{}{"path": "mounted/data/bravo/shared/binding-objects/e1"}
		})
		if _, err := Project(ctx, i.Writer, sharedFQDN, "bravo", []capability.Placement{selfHosted}, nil,
			Fixed([]*unstructured.Unstructured{shop}), sharedAuthor); err != nil {
			i.t.Fatalf("bravo's projection: %v", err)
		}
	}
	return i.Writer.Commit(ctx, c)
}

// TestProjectRetriesACommitThatMeetsAnotherOrganizations — two Organizations project into the same file at once:
// acme's commit meets bravo's, is refused by its compare-and-swap value, and is read, rebuilt and made again, so
// both sections are in every region.
func TestProjectRetriesACommitThatMeetsAnotherOrganizations(t *testing.T) {
	w := newSharedTest(t)
	i := &interleaved{Writer: w, t: t}
	if _, err := project(t, i, []capability.Placement{selfHosted}, sharedApp("site", "objects", selfHosted.Blueprint, "e1")); err != nil {
		t.Fatalf("acme's projection after bravo's: %v", err)
	}
	if i.commits != 2 {
		t.Fatalf("acme committed %d times; want the refused commit and its retry", i.commits)
	}
	for _, r := range sharedRegions {
		sec := sections(t, w, r, selfHosted.Module)
		if _, ok := sec["acme"]; !ok {
			t.Fatalf("region %s lost acme's section: %v", r, sec)
		}
		if _, ok := sec["bravo"]; !ok {
			t.Fatalf("region %s lost bravo's section: %v", r, sec)
		}
	}
}

// conflicting is a Writer whose every commit meets a conflict.
type conflicting struct {
	*fake.Writer
	commits int
}

func (c *conflicting) Commit(context.Context, gitwrite.Change) (gitwrite.Result, error) {
	c.commits++
	return gitwrite.Result{}, &gitwrite.ConflictError{Path: "clusters/" + sharedFQDN, Want: "a", Current: "b"}
}

// TestProjectStopsAfterThreeConflicts — a file that changes under every attempt is tried three times, then the
// conflict is the answer.
func TestProjectStopsAfterThreeConflicts(t *testing.T) {
	c := &conflicting{Writer: newSharedTest(t)}
	_, err := project(t, c, []capability.Placement{selfHosted}, sharedApp("site", "objects", selfHosted.Blueprint, "e1"))
	if !gitwrite.IsConflict(err) || c.commits != 3 {
		t.Fatalf("%v after %d commits; want the conflict after 3", err, c.commits)
	}
}

// recorder is a Writer that keeps the compare-and-swap value of every file of its commits.
type recorder struct {
	*fake.Writer
	ifMatch map[string]string
}

func (r *recorder) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	for _, f := range c.Files {
		r.ifMatch[f.Path] = f.IfMatch
	}
	return r.Writer.Commit(ctx, c)
}

// TestProjectCommitsWithTheShaItRead — the commit's compare-and-swap value is the blob of the first region's file
// as Project read it, never empty.
func TestProjectCommitsWithTheShaItRead(t *testing.T) {
	w := newSharedTest(t)
	if _, err := project(t, w, []capability.Placement{selfHosted}, sharedApp("site", "objects", selfHosted.Blueprint, "e1")); err != nil {
		t.Fatal(err)
	}
	path := regionFile(sharedFQDN, "r-a", selfHosted.Module, ContextsFile)
	_, sha, err := w.Read(context.Background(), gitwrite.RegionPlatform(sharedFQDN, []string{selfHosted.Module}, sharedRegions), compliance.FleetRepo, path)
	if err != nil || sha == "" {
		t.Fatalf("read %s: %q, %v", path, sha, err)
	}
	r := &recorder{Writer: w, ifMatch: map[string]string{}}
	if _, err := project(t, r, []capability.Placement{selfHosted}, sharedApp("site", "objects", selfHosted.Blueprint, "e2")); err != nil {
		t.Fatal(err)
	}
	if got := r.ifMatch[path]; got != sha {
		t.Fatalf("the commit of %s matched %q; want the blob read, %q", path, got, sha)
	}
}

// TestProjectWritesNoDocumentTheChartRefuses — the projection checks the whole document it is about to write
// (CheckDocument): a document the chart would refuse, here because another Organization's section was changed by
// hand to a binding path outside its namespace, is not written in any region.
func TestProjectWritesNoDocumentTheChartRefuses(t *testing.T) {
	w := newSharedTest(t)
	shop := withContext("shop", "objects", selfHosted.Blueprint, func(c map[string]interface{}) {
		c["consumer"] = map[string]interface{}{"namespace": "bravo"}
		c["binding"] = map[string]interface{}{"path": "mounted/data/bravo/shared/binding-objects/e1"}
	})
	if _, err := Project(context.Background(), w, sharedFQDN, "bravo", []capability.Placement{selfHosted}, nil,
		Fixed([]*unstructured.Unstructured{shop}), sharedAuthor); err != nil {
		t.Fatal(err)
	}
	for _, r := range sharedRegions {
		path := regionFile(sharedFQDN, r, selfHosted.Module, ContextsFile)
		raw, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(sharedFQDN, []string{selfHosted.Module}, sharedRegions), compliance.FleetRepo, path)
		if err != nil {
			t.Fatal(err)
		}
		w.Put(compliance.FleetRepo, path, []byte(strings.ReplaceAll(string(raw), "mounted/data/bravo/", "mounted/data/acme/")))
	}
	before := len(w.Commits())
	_, err := project(t, w, []capability.Placement{selfHosted}, sharedApp("site", "objects", selfHosted.Blueprint, "e1"))
	if !errors.Is(err, gitwrite.ErrInvalid) || len(w.Commits()) != before {
		t.Fatalf("%v, %d commits; want ErrInvalid and no commit", err, len(w.Commits())-before)
	}
	if !strings.Contains(err.Error(), "would not render") {
		t.Fatalf("%v; want the chart's refusal of the document", err)
	}
}

// TestProjectRefusesAPlacementWithoutASharedInstance — bp-postgres lives in the consumer's namespace and has no
// section to project.
func TestProjectRefusesAPlacementWithoutASharedInstance(t *testing.T) {
	w := newSharedTest(t)
	_, err := project(t, w, []capability.Placement{{Blueprint: "bp-postgres", Namespace: capability.ConsumerNamespace}})
	if !errors.Is(err, gitwrite.ErrInvalid) || len(w.Commits()) != 0 {
		t.Fatalf("%v, %d commits; want ErrInvalid and no commit", err, len(w.Commits()))
	}
}
