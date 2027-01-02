package binding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// checkAdd reads org's mark and Applications, as AddConsumer does on each pass, and checks the add of consumer.
func checkAdd(t *testing.T, d intent.Deps, idx capability.Index, org string, consumer *unstructured.Unstructured) *Refusal {
	t.Helper()
	ctx := context.Background()
	m, err := intent.ReadMark(ctx, d, org)
	if err != nil {
		t.Fatal(err)
	}
	apps, err := intent.Applications(ctx, d, org)
	if err != nil {
		t.Fatal(err)
	}
	return CheckAdd(ctx, d, idx, org, m, apps, consumer)
}

// The whole document of a shared instance renders: of a contested binding path the older record keeps it, and a
// Context beyond the chart's maximum is left out, never one already placed nor another Organization's.

// pgPlacement is bp-postgres-managed as the index the binary embeds declares it: one binding path per consumer,
// at most 64 Contexts per instance.
func pgPlacement(t *testing.T) capability.Placement {
	t.Helper()
	idx, err := embeddedIndex()
	if err != nil {
		t.Fatal(err)
	}
	p, ok := idx.Placement("postgres", "bp-postgres-managed")
	if !ok || p.Contexts == nil || p.Contexts.MaxContexts != 64 || !p.Contexts.OneBindingPerStem {
		t.Fatalf("bp-postgres-managed placement: %+v %v", p, ok)
	}
	return p
}

// pgApp is Application name of Organization org bound to bp-postgres-managed under alias at epoch e.
func pgApp(org, name, alias string, e int) *unstructured.Unstructured {
	path := fmt.Sprintf("mounted/data/%s/shared/binding-%s/e%d", org, alias, e)
	c := map[string]interface{}{"name": name, "capability": "postgres", "contract": "v1", "alias": alias,
		"binding": map[string]interface{}{"path": path}, "consumer": map[string]interface{}{"namespace": org}}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]interface{}{"name": name, "namespace": org},
		"spec": map[string]interface{}{"parameters": map[string]interface{}{"bindings": map[string]interface{}{
			alias: map[string]interface{}{"capability": "postgres", "implementation": "bp-postgres-managed", "path": path, "context": c},
		}}},
	}}
}

// pgApps is n Applications <prefix><i> of org, each under its own alias, at epochs from+i.
func pgApps(org, prefix string, n, from int) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for i := 0; i < n; i++ {
		out = append(out, pgApp(org, fmt.Sprintf("%s%02d", prefix, i), fmt.Sprintf("db%02d", i), from+i))
	}
	return out
}

func projectPG(t *testing.T, w gitwrite.Writer, p capability.Placement, org string, apps []*unstructured.Unstructured) error {
	t.Helper()
	_, err := Project(context.Background(), w, sharedFQDN, org, []capability.Placement{p}, map[string]string{p.Blueprint: "1.0.0"}, Fixed(apps), sharedAuthor)
	return err
}

// pgDocument reads the document of region r, checks it renders and answers its Contexts by key.
func pgDocument(t *testing.T, w gitwrite.Writer, p capability.Placement, r string) map[string]bool {
	t.Helper()
	sec := sections(t, w, r, p.Module)
	if err := CheckDocument(p.Blueprint, p.Namespace, nil, sec); err != nil {
		t.Fatalf("region %s: the projected document does not render: %v", r, err)
	}
	keys := map[string]bool{}
	for _, s := range sec {
		for _, l := range s.(map[string]interface{}) {
			for _, e := range l.([]interface{}) {
				keys[entryKey(e.(map[string]interface{}))] = true
			}
		}
	}
	return keys
}

func leftOf(t *testing.T, err error) []string {
	t.Helper()
	var full *FullError
	if !errors.As(err, &full) {
		t.Fatalf("Project answered %v; want the Contexts it left out", err)
	}
	var out []string
	for _, r := range full.Left {
		out = append(out, r.Application)
	}
	return out
}

// TestProjectTwoContextsOfOneAliasKeepTheOlder — the reviewer's same-binding-path case: two Applications of acme
// bind the alias database, site at e1 and blog at e2, listed newest first. The older record, site's, keeps the
// path; blog's is refused and shown with the reason, and the document renders.
func TestProjectTwoContextsOfOneAliasKeepTheOlder(t *testing.T) {
	p := pgPlacement(t)
	w := newSharedTest(t)
	apps := []*unstructured.Unstructured{pgApp("acme", "blog", "database", 2), pgApp("acme", "site", "database", 1)}
	if err := projectPG(t, w, p, "acme", apps); err != nil {
		t.Fatal(err)
	}
	for _, r := range sharedRegions {
		if got := pgDocument(t, w, p, r); len(got) != 1 || !got["acme/site/database"] {
			t.Fatalf("region %s holds %v; want only site's Context, the older", r, got)
		}
	}
	_, refused := Trusted("acme", SharedBindings(apps))
	if len(refused) != 1 || refused[0].Application != "blog" || !strings.Contains(refused[0].Reason, "whose record is older") {
		t.Fatalf("refused %+v; want blog's Context, with the older record named", refused)
	}
	// The order of the files never decides: the other order keeps site too, and an equal key keeps the lower epoch.
	if ok, _ := Trusted("acme", SharedBindings([]*unstructured.Unstructured{apps[1], apps[0]})); len(ok) != 1 || ok[0].Application != "site" {
		t.Fatalf("kept %+v; want site's", ok)
	}
	twice := []*unstructured.Unstructured{pgApp("acme", "site", "database", 7), pgApp("acme", "site", "database", 3)}
	ok, refused := Trusted("acme", SharedBindings(twice))
	if len(ok) != 1 || epochOf(ok[0]) != 3 || len(refused) != 1 || !strings.Contains(refused[0].Reason, "listed twice") {
		t.Fatalf("kept %+v refused %+v; want the record at e3", ok, refused)
	}
}

// TestProjectBeyondTheMaximumKeepsThePlacedContexts — the reviewer's 33 + 32 case: bravo places 32 Contexts, then
// acme projects 33. The instance holds 64, so acme's newest is left out (a *FullError) and the document renders
// with 64. A Context already placed keeps its place against a new one, older or not, and acme's Contexts never
// push bravo's out: bravo's next one is the one left out.
func TestProjectBeyondTheMaximumKeepsThePlacedContexts(t *testing.T) {
	p := pgPlacement(t)
	w := newSharedTest(t)
	if err := projectPG(t, w, p, "bravo", pgApps("bravo", "b", 32, 1)); err != nil {
		t.Fatal(err)
	}
	acme := pgApps("acme", "a", 33, 2)
	if left := leftOf(t, projectPG(t, w, p, "acme", acme)); len(left) != 1 || left[0] != "a32" {
		t.Fatalf("left out %v; want acme's newest, a32", left)
	}
	for _, r := range sharedRegions {
		if got := pgDocument(t, w, p, r); len(got) != 64 || got["acme/a32/db32"] || !got["bravo/b31/db31"] {
			t.Fatalf("region %s holds %d Contexts; want 64 without a32 and with every one of bravo's", r, len(got))
		}
	}
	older := append([]*unstructured.Unstructured{pgApp("acme", "early", "first", 1)}, acme[:32]...)
	if left := leftOf(t, projectPG(t, w, p, "acme", older)); len(left) != 1 || left[0] != "early" {
		t.Fatalf("left out %v; want the new Context, not a placed one", left)
	}
	if left := leftOf(t, projectPG(t, w, p, "bravo", pgApps("bravo", "b", 33, 1))); len(left) != 1 || left[0] != "b32" {
		t.Fatalf("left out %v; want bravo's new Context", left)
	}
	for _, r := range sharedRegions {
		if got := pgDocument(t, w, p, r); len(got) != 64 || !got["acme/a31/db31"] {
			t.Fatalf("region %s holds %d Contexts; want acme's 32 kept", r, len(got))
		}
	}
	bs, _ := Trusted("acme", SharedBindings(acme))
	left, err := LeftOut(context.Background(), w, sharedFQDN, "acme", p, bs)
	if err != nil || len(left) != 1 || left[0].Application != "a32" || !strings.Contains(left[0].Reason, "the most it holds") {
		t.Fatalf("LeftOut %+v %v; want a32 shown as refused", left, err)
	}
	// A removal makes room: without a00 the next projection places a32, the Context it had left out.
	if err := projectPG(t, w, p, "acme", acme[1:]); err != nil {
		t.Fatal(err)
	}
	for _, r := range sharedRegions {
		if got := pgDocument(t, w, p, r); len(got) != 64 || got["acme/a00/db00"] || !got["acme/a32/db32"] {
			t.Fatalf("region %s holds %d Contexts; want a32 placed in a00's room", r, len(got))
		}
	}
}

// seedPG writes apps into org's repository, as the route's first commit does, and projects them, as its second
// commit does.
func seedPG(t *testing.T, w *fake.Writer, p capability.Placement, org string, apps []*unstructured.Unstructured) error {
	t.Helper()
	for _, a := range apps {
		putRecord(t, w, org, a)
	}
	return projectPG(t, w, p, org, apps)
}

// putRecord writes the Application file of a into org's repository: the route's first commit.
func putRecord(t *testing.T, w *fake.Writer, org string, a *unstructured.Unstructured) {
	t.Helper()
	raw, err := yaml.Marshal(a.Object)
	if err != nil {
		t.Fatal(err)
	}
	w.Put(intent.TenantRepo(org), intent.ApplicationPath(a.GetName()), raw)
}

// TestCheckRoomRefusesANewContextOfAFullInstanceBeforeAnyCommit — the check before an add is the projection run
// dry (CheckAdd): an add the release has no room for answers 409 shared-instance-full before the route's first
// commit, so nothing is written; a Context already in the document passes, and a release with room passes.
func TestCheckRoomRefusesANewContextOfAFullInstanceBeforeAnyCommit(t *testing.T) {
	p := pgPlacement(t)
	w := newSharedTest(t)
	d := intent.Deps{Git: w, FQDN: sharedFQDN}
	idx, err := embeddedIndex()
	if err != nil {
		t.Fatal(err)
	}
	if r := checkAdd(t, d, idx, "acme", pgApp("acme", "first", "database", 1)); r != nil {
		t.Fatalf("an empty release refused: %v", r)
	}
	if err := seedPG(t, w, p, "bravo", pgApps("bravo", "b", 32, 1)); err != nil {
		t.Fatal(err)
	}
	if err := seedPG(t, w, p, "acme", pgApps("acme", "a", 32, 1)); err != nil {
		t.Fatal(err)
	}
	count := &racing{Writer: w, first: func(context.Context) {}}
	d.Git = count
	r := checkAdd(t, d, idx, "acme", pgApp("acme", "late", "late", 40))
	if r == nil || r.Status != 409 || r.Code != SharedInstanceFull || !strings.Contains(r.Message, "nothing is written") {
		t.Fatalf("a 65th Context: %+v; want 409 %s", r, SharedInstanceFull)
	}
	if count.commits != 0 {
		t.Fatalf("CheckAdd committed %d times", count.commits)
	}
	if r := checkAdd(t, d, idx, "acme", pgApp("acme", "a05", "db05", 6)); r != nil {
		t.Fatalf("a Context already placed: %v", r)
	}
}

// TestCheckAddRefusesAContextNoWriterWouldServe: site holds the binding of the alias database; blog, a second
// Application of acme under the same alias at a later epoch, would be recorded and left out of the document, so it
// would wait for its binding without end. The add answers 409 with the reason and nothing is committed. Another
// alias is added, and a record that is refused already does not stop the add of another Application.
func TestCheckAddRefusesAContextNoWriterWouldServe(t *testing.T) {
	p := pgPlacement(t)
	w := newSharedTest(t)
	idx, err := embeddedIndex()
	if err != nil {
		t.Fatal(err)
	}
	if err := seedPG(t, w, p, "acme", []*unstructured.Unstructured{pgApp("acme", "site", "database", 1)}); err != nil {
		t.Fatal(err)
	}
	count := &racing{Writer: w, first: func(context.Context) {}}
	d := intent.Deps{Git: count, FQDN: sharedFQDN}
	r := checkAdd(t, d, idx, "acme", pgApp("acme", "blog", "database", 2))
	if r == nil || r.Status != 409 || r.Code != SharedContextRefused || !strings.Contains(r.Message, "of site, whose record is older") {
		t.Fatalf("a second consumer of the alias database: %+v; want 409 %s naming site", r, SharedContextRefused)
	}
	if count.commits != 0 {
		t.Fatalf("CheckAdd committed %d times", count.commits)
	}
	if r := checkAdd(t, d, idx, "acme", pgApp("acme", "blog", "reports", 2)); r != nil {
		t.Fatalf("another alias: %v", r)
	}
	putRecord(t, w, "acme", pgApp("acme", "old", "database", 3))
	if r := checkAdd(t, d, idx, "acme", pgApp("acme", "blog", "reports", 4)); r != nil {
		t.Fatalf("the refused record of old stops the add of blog: %v", r)
	}
}

// TestCheckAddTheReviewersProbeCountsTheOrganizationsWaitingContexts — the reviewer's probe: bravo places 32,
// acme commits 33 and a32 waits (left out), bravo drops to 31 so the document holds 63, and acme adds late at e40.
// The dry run projects acme's repository as it is plus late: a32, the older record, takes the 64th place and late
// is left out, so the add answers 409 shared-instance-full before any commit: no record, no section.
func TestCheckAddTheReviewersProbeCountsTheOrganizationsWaitingContexts(t *testing.T) {
	ctx := context.Background()
	p := pgPlacement(t)
	w := newSharedTest(t)
	idx, err := embeddedIndex()
	if err != nil {
		t.Fatal(err)
	}
	if err := seedPG(t, w, p, "bravo", pgApps("bravo", "b", 32, 1)); err != nil {
		t.Fatal(err)
	}
	acme := pgApps("acme", "a", 33, 2)
	if left := leftOf(t, seedPG(t, w, p, "acme", acme)); len(left) != 1 || left[0] != "a32" {
		t.Fatalf("left out %v; want a32 waiting", left)
	}
	if err := projectPG(t, w, p, "bravo", pgApps("bravo", "b", 31, 1)); err != nil {
		t.Fatal(err)
	}
	late := pgApp("acme", "late", "late", 40)
	if _, left, _, err := DryProject(ctx, w, sharedFQDN, "acme", []capability.Placement{p}, append(acme, late)); err != nil ||
		len(left) != 1 || left[0].Application != "late" {
		t.Fatalf("the dry run leaves out %+v (%v); want late, a32 being older", left, err)
	}
	count := &racing{Writer: w, first: func(context.Context) {}}
	r := checkAdd(t, intent.Deps{Git: count, FQDN: sharedFQDN}, idx, "acme", late)
	if r == nil || r.Status != 409 || r.Code != SharedInstanceFull || !strings.Contains(r.Message, "nothing is written") {
		t.Fatalf("an add beyond the maximum with a32 waiting: %+v; want 409 %s", r, SharedInstanceFull)
	}
	if count.commits != 0 {
		t.Fatalf("CheckAdd committed %d times", count.commits)
	}
	if _, _, err := w.Read(ctx, gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), intent.ApplicationPath("late")); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("the record of late: %v; want none", err)
	}
	for _, rg := range sharedRegions {
		if got := pgDocument(t, w, p, rg); len(got) != 63 || got["acme/late/late"] || got["acme/a32/db32"] {
			t.Fatalf("region %s holds %d Contexts; want the 63 as they were", rg, len(got))
		}
	}
}

// TestDryProjectIsTheProjectionOfTheCommittedDocuments — the dry run and the write are one function: for every
// case of the committed projected.json of each implementation with Context rules, the document DryProject answers
// for the case's last projection, on the repository the earlier ones wrote, is the committed document of that
// case, and the dry run commits nothing.
func TestDryProjectIsTheProjectionOfTheCommittedDocuments(t *testing.T) {
	ctx := context.Background()
	idx, err := embeddedIndex()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]casesFile{}
	for _, path := range contextCases {
		f := readCases(t, path)
		c, _ := f.Base["capability"].(string)
		files[c] = f
	}
	for impl, capName := range ruled(t) {
		p, ok := idx.Placement(capName, impl)
		f, has := files[capName]
		if !ok || !has {
			t.Fatalf("%s: no placement or no shared file of %s", impl, capName)
		}
		raw, err := os.ReadFile(filepath.Join(chartDir(impl), "tests", ProjectedFile)) // #nosec G304 -- a fixed path of the repository
		if err != nil {
			t.Fatal(err)
		}
		var committed struct {
			Documents []struct {
				Case                 string      `json:"case"`
				OrganizationContexts interface{} `json:"organizationContexts"`
			} `json:"documents"`
		}
		if err := json.Unmarshal(raw, &committed); err != nil {
			t.Fatal(err)
		}
		names, runs := sharedCases(f)
		if len(committed.Documents) != len(runs) {
			t.Fatalf("%s: %d committed documents, %d cases", impl, len(committed.Documents), len(runs))
		}
		appsOf := func(pr projection) []*unstructured.Unstructured {
			var apps []*unstructured.Unstructured
			for i, c := range pr.contexts {
				apps = append(apps, caseApp(pr.org, capName, p.Blueprint, i, c))
			}
			return apps
		}
		for i, run := range runs {
			if len(run) == 0 {
				continue // a document case with no Organization: there is no add to run dry
			}
			w := newSharedTest(t)
			for _, pr := range run[:len(run)-1] {
				_, err := Project(ctx, w, sharedFQDN, pr.org, []capability.Placement{p}, map[string]string{p.Blueprint: "1.0.0"}, Fixed(appsOf(pr)), sharedAuthor)
				var full *FullError
				if err != nil && !errors.As(err, &full) {
					t.Fatalf("Project of %s: %v", pr.org, err)
				}
			}
			last := run[len(run)-1]
			count := &racing{Writer: w, first: func(context.Context) {}}
			docs, _, _, err := DryProject(ctx, count, sharedFQDN, last.org, []capability.Placement{p}, appsOf(last))
			if err != nil || count.commits != 0 {
				t.Fatalf("%s, %s: the dry run: %v, %d commits", impl, names[i], err, count.commits)
			}
			dry := docs[p.Module]
			if dry == nil {
				dry = map[string]interface{}{}
			}
			b, err := json.Marshal(dry)
			if err != nil {
				t.Fatal(err)
			}
			var got interface{}
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			if committed.Documents[i].Case != names[i] || !reflect.DeepEqual(got, committed.Documents[i].OrganizationContexts) {
				t.Errorf("%s, %s: the dry run answers %s, not the committed document", impl, names[i], b)
			}
		}
	}
}

// noCache is an empty informer cache: the repeated-call path reads only the Organization's repository.
type noCache struct{}

func (noCache) Get(string, string, string, string) *unstructured.Unstructured { return nil }

func (noCache) Watch(string, string) (<-chan intent.CacheEvent, func()) { return nil, func() {} }

// racing is a Writer whose first commit lets another add land first: the second of two concurrent adds.
type racing struct {
	gitwrite.Writer
	first   func(context.Context)
	commits int
}

func (r *racing) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if r.commits++; r.commits == 1 {
		r.first(ctx)
	}
	return r.Writer.Commit(ctx, c)
}

// TestTwoConcurrentAddsTheLaterIsLeftAsTheVisibleHalfState — the one case the dry run cannot see, forced: the
// release holds 63, acme's add of a31 and bravo's add of b32 both pass CheckAdd, acme's record is committed (the
// route's first commit), and bravo's add lands between acme's dry run and acme's second commit. acme's commit of
// the shared document meets it (compare-and-swap) and is rebuilt: a31 is left out, the document renders with 64,
// and the caller gets 409 shared-instance-full saying the Organization's file is committed; the catalogue's read
// shows a31 refused. The next call (AddConsumer) finds the committed record, the same add, and its repeated-call
// path, RewriteSections, keeps that 409 while the release is full; once a place frees it writes the section.
func TestTwoConcurrentAddsTheLaterIsLeftAsTheVisibleHalfState(t *testing.T) {
	ctx := context.Background()
	p := pgPlacement(t)
	w := newSharedTest(t)
	idx, err := embeddedIndex()
	if err != nil {
		t.Fatal(err)
	}
	bravo, acme := pgApps("bravo", "b", 32, 1), pgApps("acme", "a", 32, 1)
	if err := seedPG(t, w, p, "bravo", bravo); err != nil {
		t.Fatal(err)
	}
	if err := seedPG(t, w, p, "acme", acme[:31]); err != nil {
		t.Fatal(err)
	}
	d := intent.Deps{Git: w, FQDN: sharedFQDN}
	addB := pgApp("bravo", "b32", "db32", 40)
	for org, add := range map[string]*unstructured.Unstructured{"acme": acme[31], "bravo": addB} {
		if r := checkAdd(t, d, idx, org, add); r != nil {
			t.Fatalf("%s's add before the other's commit: %v", org, r)
		}
	}
	putRecord(t, w, "acme", acme[31])
	race := &racing{Writer: w, first: func(context.Context) {
		if err := seedPG(t, w, p, "bravo", append(append([]*unstructured.Unstructured(nil), bravo...), addB)); err != nil {
			t.Errorf("bravo's add: %v", err)
		}
	}}
	version := func(context.Context, string) (string, error) { return "1.0.0", nil }
	r := WriteSectionsOf(ctx, intent.Deps{Git: race, FQDN: sharedFQDN}, idx, "acme", acme[31:32], version, "change-1", sharedAuthor)
	if r == nil || r.Status != 409 || r.Code != SharedInstanceFull || !strings.Contains(r.Message, "the Organization's file is committed") {
		t.Fatalf("acme's second commit after bravo's: %+v; want 409 %s, the record committed", r, SharedInstanceFull)
	}
	if race.commits != 2 {
		t.Fatalf("acme committed %d times; want the refused commit and its rebuild", race.commits)
	}
	for _, rg := range sharedRegions {
		if got := pgDocument(t, w, p, rg); len(got) != 64 || !got["bravo/b32/db32"] || got["acme/a31/db31"] {
			t.Fatalf("region %s holds %d Contexts; want 64 with bravo's add", rg, len(got))
		}
	}
	bs, _ := Trusted("acme", SharedBindings(acme))
	if left, err := LeftOut(ctx, w, sharedFQDN, "acme", p, bs); err != nil || len(left) != 1 || left[0].Application != "a31" {
		t.Fatalf("LeftOut %+v %v; want acme's add shown as refused", left, err)
	}
	// The next call, as the route makes it: AddConsumer finds the committed record, the same add, and writes or
	// confirms the sections (RewriteSections), committing no record.
	next := func(context.Context, string) (intent.Deps, error) {
		return intent.Deps{Git: w, FQDN: sharedFQDN, Cache: noCache{}}, nil
	}
	again := func() error {
		nd, _ := next(ctx, "acme")
		_, err := AddConsumer(ctx, next, nd, idx, "acme", []*unstructured.Unstructured{acme[31]}, nil, false, version, sharedAuthor, gitwrite.ViaAPI)
		return err
	}
	var full *Refusal
	if err := again(); !errors.As(err, &full) || full.Status != 409 || full.Code != SharedInstanceFull ||
		!strings.Contains(full.Message, "the Organization's file is committed") {
		t.Fatalf("the next call while the release is full: %v; want 409 %s, the record committed", err, SharedInstanceFull)
	}
	if err := projectPG(t, w, p, "bravo", append(append([]*unstructured.Unstructured(nil), bravo[1:]...), addB)); err != nil {
		t.Fatal(err)
	}
	if err := again(); err != nil {
		t.Fatalf("the next call once a place is free: %v", err)
	}
	for _, rg := range sharedRegions {
		if got := pgDocument(t, w, p, rg); len(got) != 64 || !got["acme/a31/db31"] {
			t.Fatalf("region %s holds %d Contexts; want a31 placed", rg, len(got))
		}
	}
}
