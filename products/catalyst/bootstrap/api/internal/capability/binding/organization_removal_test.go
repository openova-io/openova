package binding

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// deletedAt marks an object for deletion.
var deletedAt = metav1.NewTime(time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC))

// removalSim is the fleet and Organization repositories with the live Organizations: a deleted record takes its
// Organization away, as the engines do, unless hold keeps it (its finalizers run). onRecord, when set, runs once
// with the commit that deletes a record: a call that interleaves with the removal. regions is what the shared
// instances of every region hold, by kind.
type removalSim struct {
	*fake.Writer
	live        map[string]*unstructured.Unstructured
	hold        bool
	onRecord    func()
	failFleet   bool
	regions     map[string][]*unstructured.Unstructured
	unreachable error
	// gone is a robot whose token is missing or refused, with the error of the commit library for it; own gives the
	// dependencies the API's own access to the Git server, which reads every repository (intent.Deps.OwnGit).
	gone map[string]error
	own  bool
}

// The errors of the commit library for a robot gone: its token is not in the store, or the Git server refuses it.
var (
	errTokenMissing = fmt.Errorf("gitwrite: token of the robot: %w", intent.ErrNoRobotToken)
	errTokenRefused = fmt.Errorf("gitwrite: list: %w", &gitea.HTTPError{Method: http.MethodGet, URL: "/repos/acme/catalyst-tenant", Status: http.StatusUnauthorized})
)

func (s *removalSim) robotGone(org string, err error) {
	if s.gone == nil {
		s.gone = map[string]error{}
	}
	if err == nil {
		delete(s.gone, gitwrite.OrgIntent(org).Robot)
		return
	}
	s.gone[gitwrite.OrgIntent(org).Robot] = err
}

func (s *removalSim) List(ctx context.Context, sc gitwrite.Scope, r gitwrite.Repo, dir string) ([]gitwrite.Entry, error) {
	if err := s.gone[sc.Robot]; err != nil {
		return nil, err
	}
	return s.Writer.List(ctx, sc, r, dir)
}

func (s *removalSim) Read(ctx context.Context, sc gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	if err := s.gone[sc.Robot]; err != nil {
		return nil, "", err
	}
	return s.Writer.Read(ctx, sc, r, path)
}

func newRemovalSim(t *testing.T, apps ...*unstructured.Unstructured) *removalSim {
	t.Helper()
	w, _ := removalEnv(t, apps...)
	return &removalSim{Writer: w, live: map[string]*unstructured.Unstructured{"acme": liveOrg("acme", "t-1")}}
}

// liveOrg is the live Organization name of tenant.
func liveOrg(name, tenant string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "orgs.openova.io/v1", "kind": "Organization"}}
	o.SetName(name)
	o.SetLabels(map[string]string{tenantIDLabel: tenant})
	return o
}

func (s *removalSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if err := s.gone[c.Scope.Robot]; err != nil {
		return gitwrite.Result{}, err
	}
	for _, f := range c.Files {
		if s.failFleet && strings.HasSuffix(f.Path, "/"+ContextsFile) {
			return gitwrite.Result{}, errors.New("gitea answered 503")
		}
	}
	res, err := s.Writer.Commit(ctx, c)
	for _, f := range c.Files {
		if err == nil && f.Op == gitwrite.OpDelete && f.Path == intent.OrganizationPath(sharedFQDN, "acme") {
			if !s.hold {
				delete(s.live, "acme")
			}
			if run := s.onRecord; run != nil {
				s.onRecord = nil
				run()
			}
		}
	}
	return res, err
}

func (s *removalSim) Get(_, kind, _, name string) *unstructured.Unstructured {
	if kind != "organization" {
		return nil
	}
	return s.live[name]
}

func (s *removalSim) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return make(chan intent.CacheEvent), func() {}
}

func (s *removalSim) deps() intent.Deps {
	var own intent.RepoLister
	if s.own {
		own = s.Writer
	}
	return intent.Deps{Git: s, Cache: s, ClusterID: "sim", FQDN: sharedFQDN, SyncWait: time.Millisecond, OwnGit: own,
		Everywhere: func(kind, ns string) ([]*unstructured.Unstructured, error) {
			if s.unreachable != nil {
				return nil, s.unreachable
			}
			var out []*unstructured.Unstructured
			for _, o := range s.regions[kind] {
				if o.GetNamespace() == ns {
					out = append(out, o)
				}
			}
			return out, nil
		}}
}

func (s *removalSim) remove(tenant string) (Removed, error) {
	return RemoveOrganization(context.Background(), s.deps(), nil, Removal{Org: "acme", Tenant: tenant, Author: sharedAuthor, Via: gitwrite.ViaAPI})
}

// record reports whether acme's record is in Git.
func (s *removalSim) record(t *testing.T) bool {
	t.Helper()
	_, _, err := s.Read(context.Background(), gitwrite.FleetIntent(sharedFQDN), intent.OfferRepo, intent.OrganizationPath(sharedFQDN, "acme"))
	if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// files are acme's Application files.
func (s *removalSim) files(t *testing.T) []string {
	t.Helper()
	out, err := intent.ApplicationFiles(context.Background(), s.deps(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// marked fails unless every region's document of module holds the mark of a removed Organization under org.
func marked(t *testing.T, w gitwrite.Writer, module, org string) {
	t.Helper()
	for _, r := range sharedRegions {
		sec, ok := sections(t, w, r, module)[org]
		if m, _ := sec.(map[string]interface{}); !ok || m == nil || len(m) != 0 {
			t.Fatalf("region %s of module %s holds %v (found %v) for %s; want the empty map, on which the chart takes its data away", r, module, sec, ok, org)
		}
	}
}

// installed is an object of kind that the release of module made in namespace.
func installed(kind, namespace, name, module string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": kind}}
	o.SetNamespace(namespace)
	o.SetName(name)
	o.SetAnnotations(map[string]string{"meta.helm.sh/release-name": module})
	return o
}

// ledger is the ConfigMap on which the self-hosted object store's chart lists whose buckets it holds.
func ledger(namespaces string) *unstructured.Unstructured {
	o := installed("ConfigMap", selfHosted.Namespace, selfHosted.Module+"-contexts", selfHosted.Module)
	a := o.GetAnnotations()
	a[contextNamespacesAnnotation] = namespaces
	o.SetAnnotations(a)
	return o
}

// TestRemoveOrganization_WhatItOwnsGoesBeforeItsRecord — at the commit that deletes the record, every section is the
// mark of a removed Organization and no Application file is left; an install that lands in between leaves neither a
// file nor a section; the mark of the binding paths stays, so no path is handed out twice.
func TestRemoveOrganization_WhatItOwnsGoesBeforeItsRecord(t *testing.T) {
	site, vault := sharedApp("site", "objects", selfHosted.Blueprint, "e1"), sharedApp("vault", "files", managed.Blueprint, "e1")
	s := newRemovalSim(t, site, vault)
	s.Put(intent.TenantRepo("acme"), intent.EpochsPath, []byte("epochs\n"))
	ran := false
	s.onRecord = func() {
		ran = true
		marked(t, s, selfHosted.Module, "acme")
		marked(t, s, managed.Module, "acme")
		if f := s.files(t); len(f) != 0 {
			t.Errorf("the record is deleted while the Application files %v stand", f)
		}
		putRecord(t, s.Writer, "acme", site)
		if _, err := project(t, s.Writer, []capability.Placement{selfHosted}, site); err != nil {
			t.Error(err)
		}
	}
	out, err := s.remove("t-1")
	if err != nil || !ran || !out.RecordGone || out.Outcome.Noop || len(out.Standing) != 0 {
		t.Fatalf("the removal: %+v, %v (record deleted %v); want it done", out, err, ran)
	}
	marked(t, s, selfHosted.Module, "acme")
	marked(t, s, managed.Module, "acme")
	if f := s.files(t); len(f) != 0 || s.record(t) {
		t.Fatalf("after the removal the files %v and the record (%v) stand", f, s.record(t))
	}
	if _, _, err := s.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), intent.EpochsPath); err != nil {
		t.Fatalf("the mark of the binding paths: %v; want it kept", err)
	}
	if !holds(t, s, selfHosted.Module, "bravo") {
		t.Fatal("the removal of acme took bravo's section")
	}
	n := len(s.Commits())
	if out, err := s.remove("t-1"); err != nil || len(out.Standing) != 0 || len(s.Commits()) != n {
		t.Fatalf("the same removal again: %+v, %v, %d new commits; want done and none", out, err, len(s.Commits())-n)
	}
}

// TestRemoveOrganization_AFailedStepIsRepeatable — a fleet repository that refuses the first step leaves record and
// files as they are; one that refuses the last step says so after the record is gone; the same call finishes both.
func TestRemoveOrganization_AFailedStepIsRepeatable(t *testing.T) {
	site := sharedApp("site", "objects", selfHosted.Blueprint, "e1")
	for _, c := range []struct {
		name       string
		late       bool
		recordGone bool
	}{{"first step", false, false}, {"last step", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			s := newRemovalSim(t, site)
			if s.failFleet = !c.late; c.late {
				s.onRecord = func() {
					if _, err := project(t, s.Writer, []capability.Placement{selfHosted}, site); err != nil {
						t.Error(err)
					}
					s.failFleet = true
				}
			}
			out, err := s.remove("")
			var ref *Refusal
			if !errors.As(err, &ref) || ref.Status != http.StatusServiceUnavailable || out.RecordGone != c.recordGone || s.record(t) == c.recordGone {
				t.Fatalf("%+v, %v, record in Git %v; want a 503 and the record gone %v", out, err, s.record(t), c.recordGone)
			}
			if !c.late && (len(s.files(t)) != 1 || !inPlace(t, s, selfHosted.Module, site)) {
				t.Fatal("a refused first step changed the Organization")
			}
			w := httptest.NewRecorder()
			if WriteRemoval(w, err); w.Code != http.StatusServiceUnavailable {
				t.Fatalf("the route answers %d; want 503", w.Code)
			}
			s.failFleet = false
			if out, err := s.remove(""); err != nil || len(out.Standing) != 0 || s.record(t) {
				t.Fatalf("the same call again: %+v, %v", out, err)
			}
			marked(t, s, selfHosted.Module, "acme")
		})
	}
}

// TestRemoveOrganization_AnotherTenantsOrganizationStays — the removal of a tenant whose Organization is gone leaves
// the later Organization of the name, another tenant's, alone.
func TestRemoveOrganization_AnotherTenantsOrganizationStays(t *testing.T) {
	site := sharedApp("site", "objects", selfHosted.Blueprint, "e1")
	s := newRemovalSim(t, site)
	record, err := intent.Serialize(liveOrg("acme", "t-2"))
	if err != nil {
		t.Fatal(err)
	}
	s.Put(intent.OfferRepo, intent.OrganizationPath(sharedFQDN, "acme"), record)
	n := len(s.Commits())
	out, err := s.remove("t-1")
	if err != nil || !out.Outcome.Noop || !out.RecordGone || !out.Another || len(out.Standing) != 0 {
		t.Fatalf("%+v, %v; want nothing to do", out, err)
	}
	if len(s.Commits()) != n || !s.record(t) || len(s.files(t)) != 1 || !inPlace(t, s, selfHosted.Module, site) {
		t.Fatal("the removal of tenant t-1 changed the Organization of tenant t-2")
	}
}

// TestOfAnotherRecord — only two ids that differ are two records.
func TestOfAnotherRecord(t *testing.T) {
	for _, c := range []struct {
		label, tenant string
		want          bool
	}{{"t-2", "t-1", true}, {"t-1", "t-1", false}, {"", "t-1", false}, {"t-1", "", false}, {"", "", false}} {
		if got := OfAnotherRecord(c.label, c.tenant); got != c.want {
			t.Errorf("label %q, caller %q: %v, want %v", c.label, c.tenant, got, c.want)
		}
	}
}

// TestRemoveOrganization_NamesWhatStillStands — the removal is not done while the Organization is taken away or a
// shared instance of any region still holds a bucket or a database of it, and it says which. Until then no
// Organization of the name is ordered (NameFree); after it the name is free.
func TestRemoveOrganization_NamesWhatStillStands(t *testing.T) {
	s := newRemovalSim(t, sharedApp("site", "objects", selfHosted.Blueprint, "e1"))
	pg := pgPlacement(t)
	server := installed("PostgresInstance", pg.Namespace, "server", pg.Module)
	_ = unstructured.SetNestedSlice(server.Object, []interface{}{
		map[string]interface{}{"name": "b_db", "bindingPath": "mounted/data/bravo/shared/binding-db/e1"},
		map[string]interface{}{"name": "a_db", "bindingPath": "mounted/data/acme/shared/binding-db/e1"}}, "status", "databases")
	bucket := installed("ObjectBucket", managed.Namespace, "a-bucket", managed.Module)
	bucket.SetLabels(map[string]string{contextNamespaceLabel: "acme"})
	bucket.SetDeletionTimestamp(&deletedAt)
	other := installed("ObjectBucket", managed.Namespace, "b-bucket", managed.Module)
	other.SetLabels(map[string]string{contextNamespaceLabel: "bravo"})
	s.hold = true
	s.regions = map[string][]*unstructured.Unstructured{
		"configmap":        {ledger("acme,bravo")},
		"postgresinstance": {server},
		"objectbucket":     {bucket, other},
	}
	out, err := s.remove("")
	want := []string{
		"its storage in the shared " + selfHosted.SharedInstance,
		"the Organization itself, while its regions are cleared",
		"the bucket a-bucket (the cloud deletes it once it holds no object)",
		"the database a_db",
	}
	if err != nil || !out.RecordGone || !reflect.DeepEqual(out.Standing, want) {
		t.Fatalf("standing %q, %v; want %q", out.Standing, err, want)
	}
	// The database's module had no section: the removal gives it the mark all the same.
	marked(t, s, pg.Module, "acme")

	free := func() *Refusal { return NameFree(context.Background(), s.deps(), nil, "acme") }
	s.live["acme"].SetDeletionTimestamp(&deletedAt)
	steps := []struct {
		name string
		gone func()
	}{
		{"everything", func() {}},
		{"all but the Organization", func() { delete(s.live, "acme") }},
		{"the bucket and the storage", func() { s.regions["postgresinstance"] = nil }},
		{"the storage", func() { s.regions["objectbucket"] = []*unstructured.Unstructured{other} }},
	}
	for _, st := range steps {
		st.gone()
		r := free()
		if r == nil || r.Status != http.StatusConflict || r.Code != OrganizationRemoving || !strings.Contains(r.Message, "choose another name") {
			t.Fatalf("while %s stands an order of the name gets %+v; want 409 %s", st.name, r, OrganizationRemoving)
		}
		if strings.Contains(r.Message, "a-bucket") || strings.Contains(r.Message, "a_db") {
			t.Fatalf("the customer's text names the internals: %s", r.Message)
		}
	}
	s.regions["configmap"] = []*unstructured.Unstructured{ledger("bravo")}
	if r := free(); r != nil {
		t.Fatalf("nothing stands and the name is refused: %+v", r)
	}
	if out, err := s.remove(""); err != nil || len(out.Standing) != 0 {
		t.Fatalf("the same removal at the end: %+v, %v; want done", out, err)
	}
}

// TestNameFree_WhatIsNotKnownIsNotFree — a region that does not answer refuses the name of an Organization that was
// removed, not a first order; a list that names nobody is not an empty list; an Organization that runs keeps its name.
func TestNameFree_WhatIsNotKnownIsNotFree(t *testing.T) {
	s := newRemovalSim(t, sharedApp("site", "objects", selfHosted.Blueprint, "e1"))
	ctx := context.Background()
	if r := NameFree(ctx, s.deps(), nil, "acme"); r != nil {
		t.Fatalf("a name with its record: %+v; want the create to decide", r)
	}
	if _, err := s.remove(""); err != nil {
		t.Fatal(err)
	}
	s.unreachable = errors.New("region b does not answer")
	if r := NameFree(ctx, s.deps(), nil, "acme"); r == nil || r.Status != http.StatusServiceUnavailable {
		t.Fatalf("a removed Organization's name with a silent region: %+v; want 503", r)
	}
	if _, err := s.remove(""); err == nil {
		t.Fatal("the removal says done while a region does not answer")
	}
	if r := NameFree(ctx, s.deps(), nil, "newco"); r != nil {
		t.Fatalf("a first order with a silent region: %+v; want it accepted", r)
	}
	s.unreachable = nil
	unnamed := ledger("")
	unnamed.SetAnnotations(nil)
	s.regions = map[string][]*unstructured.Unstructured{"configmap": {unnamed}}
	if r := NameFree(ctx, s.deps(), nil, "acme"); r == nil || r.Status != http.StatusServiceUnavailable {
		t.Fatalf("a shared instance that does not say whose data it holds: %+v; want 503", r)
	}
	s.live["runs"] = liveOrg("runs", "t-9")
	if r := NameFree(ctx, s.deps(), nil, "runs"); r == nil || r.Status != http.StatusConflict || r.Code != "organization-exists" {
		t.Fatalf("the name of an Organization that runs: %+v; want 409 organization-exists", r)
	}
}

// plainSim is acme alive with no Application and no section of a shared Context.
func plainSim(t *testing.T) *removalSim {
	t.Helper()
	return &removalSim{Writer: newSharedTest(t), live: map[string]*unstructured.Unstructured{"acme": liveOrg("acme", "t-1")}}
}

// plainApp is Application name of acme that binds nothing shared.
func plainApp(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]interface{}{"name": name, "namespace": "acme"},
		"spec":     map[string]interface{}{"blueprint": "bp-wordpress"}}}
}

// left are acme's Application files as its repository holds them, read past every robot.
func (s *removalSim) left(t *testing.T) []string {
	t.Helper()
	d := s.deps()
	d.Git, d.OwnGit = s.Writer, nil
	out, err := intent.ApplicationFiles(context.Background(), d, "acme")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRemoveOrganization_ARobotGoneWhileTheRecordStandsIsAStepNotDone — SVC-666: the repository outlives its robot.
// A robot whose token is missing or refused at the delete of the files, while the record stands, answers 503 and
// keeps the record and the files, with the API's own access to the Git server or without it: the record is never
// deleted over files that stand. Once the robot is back the same call finishes.
func TestRemoveOrganization_ARobotGoneWhileTheRecordStandsIsAStepNotDone(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		own  bool
	}{{"token missing", errTokenMissing, true}, {"token refused", errTokenRefused, true}, {"token missing, no own access", errTokenMissing, false}} {
		t.Run(c.name, func(t *testing.T) {
			s := plainSim(t)
			putRecord(t, s.Writer, "acme", plainApp("blog"))
			s.own = c.own
			s.robotGone("acme", c.err)
			out, err := s.remove("t-1")
			var ref *Refusal
			if !errors.As(err, &ref) || ref.Status != http.StatusServiceUnavailable || ref.Code != OrganizationRemoving || out.RecordGone || !s.record(t) {
				t.Fatalf("%+v, %v, record in Git %v; want a 503 %s and the record kept", out, err, s.record(t), OrganizationRemoving)
			}
			if f := s.left(t); len(f) != 1 {
				t.Fatalf("the files %v after a refused step; want the one file kept", f)
			}
			s.robotGone("acme", nil)
			if out, err := s.remove("t-1"); err != nil || len(out.Standing) != 0 || s.record(t) || len(s.left(t)) != 0 {
				t.Fatalf("the same call with the robot back: %+v, %v, record in Git %v, files %v; want done", out, err, s.record(t), s.left(t))
			}
		})
	}
}

// TestStanding_TheRepositoryOutlivesItsRobot — SVC-666: a file that lands in the repository after the files were
// deleted (an install between the steps) stands once the robot is gone with the Organization. The removal names it
// and the name stays refused: read with the API's own access, 409 with the file named; without that access, 503,
// also for an Organization that shared nothing. "Cannot read" is never "nothing stands". Once the file is gone the
// name is free; a name never used has no repository and is free.
func TestStanding_TheRepositoryOutlivesItsRobot(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		own    bool
		status int
	}{{"own access", true, http.StatusConflict}, {"no own access", false, http.StatusServiceUnavailable}} {
		t.Run(c.name, func(t *testing.T) {
			s := plainSim(t)
			putRecord(t, s.Writer, "acme", plainApp("blog"))
			s.own = c.own
			s.onRecord = func() {
				putRecord(t, s.Writer, "acme", plainApp("late"))
				s.robotGone("acme", errTokenMissing)
			}
			out, err := s.remove("t-1")
			if want := []string{"the Application file " + intent.ApplicationPath("late")}; c.own && (err != nil || !out.RecordGone || !reflect.DeepEqual(out.Standing, want)) {
				t.Fatalf("the removal: %+v, %v; want %q named", out, err, want)
			}
			var ref *Refusal
			if !c.own && (!errors.As(err, &ref) || ref.Status != http.StatusServiceUnavailable || !out.RecordGone) {
				t.Fatalf("the removal without the API's own access: %+v, %v; want a 503, not done", out, err)
			}
			if r := NameFree(ctx, s.deps(), nil, "acme"); r == nil || r.Status != c.status || r.Code != OrganizationRemoving {
				t.Fatalf("an order of the name while a file stands: %+v; want %d %s", r, c.status, OrganizationRemoving)
			}
			if f := s.left(t); !reflect.DeepEqual(f, []string{intent.ApplicationPath("late")}) {
				t.Fatalf("the repository holds %v; want the late file alone", f)
			}
			// A person deletes the file.
			if _, err := s.Writer.Commit(ctx, gitwrite.Change{Scope: gitwrite.OrgIntent("acme"), Repo: intent.TenantRepo("acme"), Author: sharedAuthor,
				Via: gitwrite.ViaAPI, ChangeID: gitwrite.NewChangeID(), Summary: "delete a file left",
				Files: []gitwrite.FileChange{{Path: intent.ApplicationPath("late"), Op: gitwrite.OpDelete}}}); err != nil {
				t.Fatal(err)
			}
			if !c.own {
				return
			}
			if r := NameFree(ctx, s.deps(), nil, "acme"); r != nil {
				t.Fatalf("nothing stands and the name is refused: %+v", r)
			}
			if out, err := s.remove("t-1"); err != nil || len(out.Standing) != 0 {
				t.Fatalf("the same removal at the end: %+v, %v; want done", out, err)
			}
		})
	}
	s := plainSim(t)
	s.own = true
	s.robotGone("newco", errTokenMissing)
	if r := NameFree(ctx, s.deps(), nil, "newco"); r != nil {
		t.Fatalf("a name never used, with no robot: %+v; want it free", r)
	}
}

// identified gives the record of a the identity id.
func identified(a *unstructured.Unstructured, id string) *unstructured.Unstructured {
	a.SetAnnotations(map[string]string{intent.OrganizationIDAnnotation: id})
	return a
}

// TestRestoreSections_OnlyTheOrganizationsOwnFiles — the repository of acme holds the files of an earlier Organization
// of the name, one of them bound to a managed instance that no region has. The pass places the present
// Organization's own Context alone, with its identity, and makes no instance for the others.
func TestRestoreSections_OnlyTheOrganizationsOwnFiles(t *testing.T) {
	w := newSharedTest(t)
	w.Put(intent.OfferRepo, intent.OrganizationPath(sharedFQDN, "acme"),
		[]byte(fmt.Sprintf("kind: Organization\nmetadata:\n  name: acme\n  annotations:\n    %s: second\n", intent.OrganizationIDAnnotation)))
	putRecord(t, w, "acme", identified(sharedApp("own", "own", selfHosted.Blueprint, "e2"), "second"))
	putRecord(t, w, "acme", identified(sharedApp("earlier", "objects", selfHosted.Blueprint, "e1"), "first"))
	putRecord(t, w, "acme", sharedApp("older", "older", managed.Blueprint, "e1"))
	d := intent.Deps{Git: w, Cache: noCache{}, FQDN: sharedFQDN}
	version := func(context.Context, string) (string, error) { return "1.0.0", nil }
	r := RewriteSections(context.Background(), func(context.Context, string) (intent.Deps, error) { return d, nil }, nil, "acme", version, sharedAuthor)
	if r != nil {
		t.Fatal(r)
	}
	for _, region := range sharedRegions {
		sec := fmt.Sprint(sections(t, w, region, selfHosted.Module)["acme"])
		if !strings.Contains(sec, "binding-own/e2") || !strings.Contains(sec, "organizationId:second") {
			t.Errorf("region %s: the Organization's own Context with its identity is missing: %s", region, sec)
		}
		if strings.Contains(sec, "binding-objects") {
			t.Errorf("region %s holds a Context of an earlier Organization of the name: %s", region, sec)
		}
	}
	for _, c := range w.Commits() {
		for _, p := range c.Paths {
			if strings.Contains(p, "/"+managed.Module+"/") {
				t.Errorf("a file of an earlier Organization makes %s", p)
			}
		}
	}
}

// TestProject_TheMarkGoesWithTheNextOrganizationOfTheName — the mark of a removed Organization stays until an
// Organization of the name is alive; its section then takes the mark's place.
func TestProject_TheMarkGoesWithTheNextOrganizationOfTheName(t *testing.T) {
	site := sharedApp("site", "objects", selfHosted.Blueprint, "e1")
	s := newRemovalSim(t, site)
	if _, err := s.remove(""); err != nil {
		t.Fatal(err)
	}
	marked(t, s, selfHosted.Module, "acme")
	// A write for an Organization that is not alive leaves the mark.
	if _, err := Project(context.Background(), s, sharedFQDN, "acme", []capability.Placement{selfHosted}, nil,
		OrgReader(s.deps(), "acme", nil), sharedAuthor); !errors.Is(err, ErrOrganizationGone) {
		t.Fatalf("a write for a removed Organization: %v; want ErrOrganizationGone", err)
	}
	marked(t, s, selfHosted.Module, "acme")
	next := sharedApp("site", "objects", selfHosted.Blueprint, "e2")
	if _, err := project(t, s, []capability.Placement{selfHosted}, next); err != nil {
		t.Fatal(err)
	}
	if !inPlace(t, s, selfHosted.Module, next) {
		t.Fatal("the next Organization of the name has no section")
	}
}
