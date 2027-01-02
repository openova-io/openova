package intent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// blueprint is a Blueprint object of the cache with this configSchema.
func blueprint(name string, configSchema map[string]interface{}) *unstructured.Unstructured {
	bp := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "catalyst.openova.io/v1", "kind": "Blueprint",
		"metadata": map[string]interface{}{"name": name},
		"spec":     map[string]interface{}{"version": "1.3.0"},
	}}
	if configSchema != nil {
		_ = unstructured.SetNestedMap(bp.Object, configSchema, "spec", "configSchema")
	}
	return bp
}

// replicasAtMost is a configSchema of the sample's settings that allows
// spec.parameters.replicas up to max.
func replicasAtMost(max int) map[string]interface{} {
	return map[string]interface{}{"type": "object", "properties": map[string]interface{}{
		"domain": map[string]interface{}{}, "adminEmail": map[string]interface{}{},
		"postgres": map[string]interface{}{"additionalProperties": true},
		"context":  map[string]interface{}{"additionalProperties": true},
		"replicas": map[string]interface{}{"type": "integer", "maximum": int64(max)}}}
}

// newAppTest is newTest with Blueprint bp-wordpress of configSchema in the
// cache; without one the Blueprint takes every setting.
func newAppTest(t *testing.T, configSchema map[string]interface{}) (*flux, *fakeCache, Deps) {
	t.Helper()
	f, c, d := newTest(t)
	if configSchema == nil {
		configSchema = map[string]interface{}{"type": "object", "additionalProperties": true}
	}
	c.set(blueprint("bp-wordpress", configSchema))
	return f, c, d
}

// fileOf reads and parses the committed file of Application name of acme.
func fileOf(t *testing.T, f *flux, name string) (*unstructured.Unstructured, string) {
	t.Helper()
	b, sha, err := f.Read(context.Background(), testScope, testRepo, ApplicationPath(name))
	if err != nil {
		t.Fatalf("read %s: %v", ApplicationPath(name), err)
	}
	obj, ok := parseFile(b)
	if !ok {
		t.Fatalf("%s holds no object", ApplicationPath(name))
	}
	return obj, sha
}

func putFile(t *testing.T, f *flux, obj *unstructured.Unstructured) {
	t.Helper()
	b, err := Serialize(obj)
	if err != nil {
		t.Fatal(err)
	}
	f.Put(testRepo, ApplicationPath(obj.GetName()), b)
}

// replicas is spec.parameters.replicas as text: a file read back holds the
// number as YAML decodes it, a float64.
func replicas(obj *unstructured.Unstructured) string {
	v, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "parameters", "replicas")
	return fmt.Sprint(v)
}

func TestCreateApplicationsCommitsTheApplicationAndItsBackingInOneCommit(t *testing.T) {
	f, c, d := newAppTest(t, replicasAtMost(5))
	site, db := app(t, "site"), app(t, "site-postgres")
	out, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{site, db}, testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	commits := f.Commits()
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{"intent/applications/site.yaml", "intent/applications/site-postgres.yaml"}) {
		t.Fatalf("commits: %+v; want one commit of both files", commits)
	}
	if commits[0].Repo.Owner != "acme" || commits[0].Repo.Name != "catalyst-tenant" || commits[0].Author != testUser ||
		!strings.HasPrefix(commits[0].Message, "Create Application site\n") || !strings.Contains(commits[0].Message, "Requested-Via: api") {
		t.Fatalf("commit: %+v", commits[0])
	}
	if !out.Applied || out.State != "" || out.Noop {
		t.Fatalf("outcome: %+v; want applied", out)
	}
	for _, name := range []string{"site", "site-postgres"} {
		live := c.Get(testCluster, "application", "acme", name)
		if live == nil || live.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
			t.Fatalf("Application %s in the cache: %v; want the change %s", name, live, out.ChangeID)
		}
		file, _ := fileOf(t, f, name)
		if file.GetLabels()[ManagedByLabel] != ManagedByValue {
			t.Fatalf("file of %s: labels %v", name, file.GetLabels())
		}
	}
	if got := Object(d, out); got == nil || got.GetName() != "site" {
		t.Fatalf("Object: %v; want Application site", got)
	}
}

// A live Application with no file (chart-seeded, or held by a finalizer)
// keeps its name too: 409 application-exists, as AlreadyExists was.
func TestCreateApplicationsRefusesAnApplicationThatHasAFile(t *testing.T) {
	f, c, d := newAppTest(t, nil)
	putFile(t, f, app(t, "site"))
	_, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{app(t, "site")}, testUser, gitwrite.ViaAPI)
	var conflict *gitwrite.ConflictError
	if !errors.As(err, &conflict) || conflict.Path != "intent/applications/site.yaml" {
		t.Fatalf("err %v; want a conflict on the file of site", err)
	}
	c.set(app(t, "running"))
	if _, err = CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{app(t, "running")}, testUser, gitwrite.ViaAPI); !errors.Is(err, ErrExists) {
		t.Fatalf("err %v; want ErrExists for a live Application without a file", err)
	}
	if status, body := Refusal(err); status != http.StatusConflict || body["error"] != "application-exists" {
		t.Fatalf("refusal %d %v; want 409 application-exists", status, body)
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
}

// A backing Application that has a file, or runs without one (site-cache),
// is kept as it is, as the API server's AlreadyExists kept it.
func TestCreateApplicationsKeepsABackingApplicationThatHasAFile(t *testing.T) {
	f, c, d := newAppTest(t, replicasAtMost(5))
	db := app(t, "site-postgres")
	_ = unstructured.SetNestedField(db.Object, int64(4), "spec", "parameters", "replicas")
	putFile(t, f, db)
	c.set(app(t, "site-cache"))
	_, before := fileOf(t, f, "site-postgres")
	_, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{app(t, "site"), app(t, "site-postgres"), app(t, "site-cache")}, testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	if commits := f.Commits(); len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{"intent/applications/site.yaml"}) {
		t.Fatalf("commits: %+v; want one commit of site only", commits)
	}
	kept, after := fileOf(t, f, "site-postgres")
	if after != before || replicas(kept) != "4" {
		t.Fatalf("the file of site-postgres moved: blob %s -> %s, replicas %s; want it kept", before, after, replicas(kept))
	}
}

func TestCreateApplicationsChecksParametersAgainstTheBlueprintBeforeTheCommit(t *testing.T) {
	f, _, d := newAppTest(t, replicasAtMost(1)) // the sample asks for 2 replicas
	_, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{app(t, "site")}, testUser, gitwrite.ViaAPI)
	var schema *SchemaError
	if !errors.As(err, &schema) || len(schema.Errors) != 1 || schema.Errors[0].Field != "spec.parameters.replicas" {
		t.Fatalf("err %v; want one schema error on spec.parameters.replicas", err)
	}
	status, body := Refusal(err)
	fields, _ := body["fields"].([]map[string]string)
	if status != http.StatusUnprocessableEntity || body["error"] != "schema-invalid" || len(fields) != 1 || fields[0]["path"] != "spec.parameters.replicas" {
		t.Fatalf("refusal: %d %v", status, body)
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
}

func TestCreateApplicationsRefusesABlueprintTheCacheDoesNotHold(t *testing.T) {
	f, _, d := newTest(t)
	_, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{app(t, "site")}, testUser, gitwrite.ViaAPI)
	var schema *SchemaError
	if !errors.As(err, &schema) || len(schema.Errors) != 1 || schema.Errors[0].Field != "spec.blueprintRef.name" || schema.Errors[0].Type != "FieldValueNotFound" {
		t.Fatalf("err %v; want spec.blueprintRef.name not found", err)
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
}

func TestCreateApplicationsReportsAMalformedConfigSchema(t *testing.T) {
	f, _, d := newAppTest(t, map[string]interface{}{"type": "no-such-type"})
	_, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{app(t, "site")}, testUser, gitwrite.ViaAPI)
	if status, body := Refusal(err); !errors.Is(err, ErrBlueprintSchema) || status != http.StatusBadGateway || body["error"] != "blueprint-schema-malformed" {
		t.Fatalf("err %v -> %d %v; want blueprint-schema-malformed", err, status, body)
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
}

func TestUpdateApplicationEditsTheFile(t *testing.T) {
	f, c, d := newAppTest(t, replicasAtMost(5))
	putFile(t, f, app(t, "site"))
	_, sha := fileOf(t, f, "site")
	set3 := func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, int64(3), "spec", "parameters", "replicas")
	}
	out, err := UpdateApplication(context.Background(), d, "acme", "site", sha, set3, testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	file, _ := fileOf(t, f, "site")
	live := c.Get(testCluster, "application", "acme", "site")
	if replicas(file) != "3" || !out.Applied || live == nil || replicas(live) != "3" {
		t.Fatalf("file replicas %s, outcome %+v, live %v; want 3 everywhere", replicas(file), out, live)
	}
	if msg := f.Commits()[0].Message; !strings.HasPrefix(msg, "Update Application site\n") {
		t.Fatalf("message %q", msg)
	}
}

func TestUpdateApplicationRefusesAnOldIfMatch(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	putFile(t, f, app(t, "site"))
	_, sha := fileOf(t, f, "site")
	calls := 0
	_, err := UpdateApplication(context.Background(), d, "acme", "site", "0000000000000000000000000000000000000000", func(*unstructured.Unstructured) error {
		calls++
		return nil
	}, testUser, gitwrite.ViaAPI)
	status, body := Refusal(err)
	if !gitwrite.IsConflict(err) || status != http.StatusConflict || body["error"] != "conflict" || body["currentRevision"] != sha || calls != 1 {
		t.Fatalf("err %v -> %d %v after %d edits; want one edit and a conflict naming the current revision", err, status, body, calls)
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
}

// moveFile changes the file of site behind the route's back on the first
// times calls of the edit, so the commit finds the file moved.
func moveFile(t *testing.T, f *flux, times int, calls *int) func(*unstructured.Unstructured) error {
	return func(o *unstructured.Unstructured) error {
		*calls++
		if *calls <= times {
			other := app(t, "site")
			_ = unstructured.SetNestedField(other.Object, int64(10+*calls), "spec", "parameters", "replicas")
			putFile(t, f, other)
		}
		return unstructured.SetNestedField(o.Object, int64(1), "spec", "parameters", "minReplicas")
	}
}

func TestUpdateApplicationRetriesAConflictThreeTimesWithoutIfMatch(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	putFile(t, f, app(t, "site"))
	calls := 0
	if _, err := UpdateApplication(context.Background(), d, "acme", "site", "", moveFile(t, f, 3, &calls), testUser, gitwrite.ViaAPI); err != nil || calls != 4 {
		t.Fatalf("err %v after %d edits; want the fourth edit committed", err, calls)
	}
	file, _ := fileOf(t, f, "site")
	if replicas(file) != "13" {
		t.Fatalf("replicas %s; want 13, the file as the third move left it", replicas(file))
	}
	calls = 0
	_, err := UpdateApplication(context.Background(), d, "acme", "site", "", moveFile(t, f, 4, &calls), testUser, gitwrite.ViaAPI)
	if !gitwrite.IsConflict(err) || calls != 4 {
		t.Fatalf("err %v after %d edits; want a conflict after four edits", err, calls)
	}
}

func TestUpdateApplicationOfAMissingFileIsNotFound(t *testing.T) {
	_, _, d := newAppTest(t, nil)
	_, err := UpdateApplication(context.Background(), d, "acme", "site", "", func(*unstructured.Unstructured) error { return nil }, testUser, gitwrite.ViaAPI)
	if status, body := Refusal(err); !errors.Is(err, gitwrite.ErrNotFound) || status != http.StatusNotFound || body["error"] != "not-found" {
		t.Fatalf("err %v -> %d %v; want 404 not-found", err, status, body)
	}
}

func TestUpdateApplicationChecksTheEditedParameters(t *testing.T) {
	f, _, d := newAppTest(t, replicasAtMost(3))
	site := app(t, "site")
	putFile(t, f, site)
	_, err := UpdateApplication(context.Background(), d, "acme", "site", "", func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, int64(9), "spec", "parameters", "replicas")
	}, testUser, gitwrite.ViaAPI)
	var schema *SchemaError
	if !errors.As(err, &schema) || schema.Errors[0].Field != "spec.parameters.replicas" {
		t.Fatalf("err %v; want a schema error on spec.parameters.replicas", err)
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
}

func TestDeleteApplicationDeletesTheFile(t *testing.T) {
	f, c, d := newAppTest(t, nil)
	site := app(t, "site")
	putFile(t, f, site)
	f.paths[ApplicationPath("site")] = [3]string{"application", "acme", "site"}
	c.set(site)
	out, err := DeleteApplication(context.Background(), d, "acme", "site", testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Read(context.Background(), testScope, testRepo, ApplicationPath("site")); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("the file is still there: %v", err)
	}
	if !out.Applied || c.Get(testCluster, "application", "acme", "site") != nil || Object(d, out) != nil {
		t.Fatalf("outcome %+v; want applied and the object gone", out)
	}
}

// The finalizer holds a deleted Application longer than the sync wait: the
// delete is applied as soon as the cache shows the object marked for deletion.
func TestDeleteApplicationIsAppliedOnceTheObjectIsMarkedForDeletion(t *testing.T) {
	f, c, d := newAppTest(t, nil)
	site := app(t, "site")
	putFile(t, f, site)
	_ = unstructured.SetNestedField(site.Object, "2026-12-02T08:00:00Z", "metadata", "deletionTimestamp")
	c.set(site) // as Flux leaves it once it deleted it
	start := time.Now()
	out, err := DeleteApplication(context.Background(), d, "acme", "site", testUser, gitwrite.ViaAPI)
	if took := time.Since(start); err != nil || !out.Applied || out.State != "" || took > d.SyncWait/2 || len(f.Commits()) != 1 {
		t.Fatalf("outcome %+v, err %v after %v; want applied well within the sync wait %v", out, err, took, d.SyncWait)
	}
}

func TestAdoptApplicationsCommitsTheMissingFilesOnce(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	has := app(t, "has-file")
	putFile(t, f, has)
	chart := app(t, "chart-seeded")
	chart.SetLabels(map[string]string{BootstrapOwnedLabel: "true"})
	spine := app(t, "spine-labelled") // the platform's own: SpineLabel, or spec.bootstrap
	spine.SetLabels(map[string]string{SpineLabel: "true"})
	boot := app(t, "spine-bootstrap")
	_ = unstructured.SetNestedField(boot.Object, true, "spec", "bootstrap")
	other := app(t, "other-org")
	other.SetNamespace("globex")
	// Adoption records what runs and judges nothing: bad fails its schema
	// and is adopted all the same; the schema judges a change.
	bad := app(t, "bad")
	_ = unstructured.SetNestedField(bad.Object, "not-a-list", "spec", "regions")
	missing := app(t, "missing")
	missing.SetFinalizers([]string{"apps.openova.io/uninstall"})
	missing.Object["status"] = map[string]interface{}{"phase": "Ready"}
	live := []*unstructured.Unstructured{missing, has, chart, spine, boot, other, bad}
	adopted, err := AdoptApplications(context.Background(), d, "acme", live)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(adopted, []string{"missing", "bad"}) {
		t.Fatalf("adopted %v; want missing and bad", adopted)
	}
	commits := f.Commits()
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{"intent/applications/missing.yaml", "intent/applications/bad.yaml"}) ||
		!strings.HasPrefix(commits[0].Message, "Adopt existing Applications\n") || !strings.Contains(commits[0].Message, "Requested-Via: controller") {
		t.Fatalf("commits %+v; want one adoption commit of missing.yaml and bad.yaml", commits)
	}
	file, _ := fileOf(t, f, "missing")
	fileSpec, _ := json.Marshal(file.Object["spec"])
	liveSpec, _ := json.Marshal(missing.Object["spec"])
	if file.GetFinalizers() != nil || file.Object["status"] != nil || string(fileSpec) != string(liveSpec) {
		t.Fatalf("file of missing: finalizers %v, status %v, spec %s; want none, none and the live spec %s", file.GetFinalizers(), file.Object["status"], fileSpec, liveSpec)
	}
	again, err := AdoptApplications(context.Background(), d, "acme", live)
	if err != nil || len(again) != 0 || len(f.Commits()) != 1 {
		t.Fatalf("second adoption: %v %v, %d commits; want nothing adopted and no commit", again, err, len(f.Commits()))
	}
}

// The adopt pass is the one writer that removes the retired Applications: an
// Organization signed up before AIP-181 has newapi.yaml and openclaw.yaml;
// the pass deletes both in ONE commit, by the controller, never adopts the
// live objects, and the next pass commits nothing.
func TestAdoptApplicationsRemovesTheRetiredFilesInOneCommit(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	var live []*unstructured.Unstructured
	for _, n := range RetiringApplications {
		o := app(t, n)
		putFile(t, f, o)
		live = append(live, o)
	}
	keep := app(t, "agenity")
	putFile(t, f, keep)
	live = append(live, keep)
	before := len(f.Commits())
	adopted, err := AdoptApplications(context.Background(), d, "acme", live)
	if err != nil || len(adopted) != 0 {
		t.Fatalf("adopt: %v %v; want nothing adopted", adopted, err)
	}
	commits := f.Commits()[before:]
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{"intent/applications/newapi.yaml", "intent/applications/openclaw.yaml"}) ||
		!strings.HasPrefix(commits[0].Message, "Remove the retired Applications\n") || !strings.Contains(commits[0].Message, "Requested-Via: controller") {
		t.Fatalf("commits %+v; want one removal commit of newapi.yaml and openclaw.yaml", commits)
	}
	for _, n := range RetiringApplications {
		if _, _, err := d.Git.Read(context.Background(), gitwrite.OrgIntent("acme"), TenantRepo("acme"), ApplicationPath(n)); !errors.Is(err, gitwrite.ErrNotFound) {
			t.Fatalf("%s.yaml after the pass: %v; want it removed", n, err)
		}
	}
	if _, _, err := d.Git.Read(context.Background(), gitwrite.OrgIntent("acme"), TenantRepo("acme"), ApplicationPath("agenity")); err != nil {
		t.Fatalf("agenity.yaml after the pass: %v; want it kept", err)
	}
	// Removed and live without a file: never adopted back, nothing committed.
	again, err := AdoptApplications(context.Background(), d, "acme", live)
	if err != nil || len(again) != 0 || len(f.Commits()) != before+1 {
		t.Fatalf("second pass: %v %v, %d commits; want nothing adopted and no commit", again, err, len(f.Commits())-before)
	}
}

// An Application marked for deletion has no file (the DELETE route deleted
// it) and a finalizer holds it while it uninstalls. Adopting it would commit
// the file back, and Flux would recreate the Application the user deleted.
func TestAdoptApplicationsSkipsAnApplicationBeingDeleted(t *testing.T) {
	f, _, d := newAppTest(t, nil)
	gone := app(t, "uninstalling")
	_ = unstructured.SetNestedField(gone.Object, "2026-12-02T08:00:00Z", "metadata", "deletionTimestamp")
	gone.SetFinalizers([]string{"apps.openova.io/uninstall"})
	adopted, err := AdoptApplications(context.Background(), d, "acme", []*unstructured.Unstructured{gone, app(t, "kept")})
	if err != nil || !reflect.DeepEqual(adopted, []string{"kept"}) {
		t.Fatalf("adopted %v, err %v; want only kept adopted", adopted, err)
	}
	if commits := f.Commits(); len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{"intent/applications/kept.yaml"}) {
		t.Fatalf("commits %+v; want one adoption commit of kept.yaml", commits)
	}
	if _, _, err := f.Read(context.Background(), testScope, testRepo, ApplicationPath("uninstalling")); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("the Application being deleted has a file: %v", err)
	}
}

// A reused backing instance takes the new Application's Context in the
// consumer's commit. The edit is made on the instance's file as Git holds it
// (an edit committed but not applied yet stays) with the file's blob as the
// precondition: a file that moved is read and edited again. A create refused
// 409 or 422, or an edit of a missing file, commits nothing.
func TestCreateApplicationsCommitsTheEditOfAReusedInstanceInTheSameCommit(t *testing.T) {
	f, c, d := newAppTest(t, replicasAtMost(5))
	shared := app(t, "shared-db")
	c.set(shared) // live: the sample's replicas
	pending := shared.DeepCopy()
	_ = unstructured.SetNestedField(pending.Object, int64(4), "spec", "parameters", "replicas")
	putFile(t, f, pending) // Git: replicas 4, not applied yet
	putFile(t, f, app(t, "taken"))
	_, before := fileOf(t, f, "shared-db")
	addContext := func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, "site", "spec", "parameters", "context")
	}
	ctx, edit := context.Background(), ApplicationEdit{Name: "shared-db", Mutate: addContext}
	tooMany := app(t, "site")
	_ = unstructured.SetNestedField(tooMany.Object, int64(9), "spec", "parameters", "replicas")
	for _, tc := range []struct {
		obj    *unstructured.Unstructured
		edit   ApplicationEdit
		status int
	}{{app(t, "taken"), edit, 409}, {tooMany, edit, 422}, {app(t, "site"), ApplicationEdit{Name: "no-file", Mutate: addContext}, 404}} {
		_, err := CreateApplications(ctx, d, "acme", []*unstructured.Unstructured{tc.obj}, testUser, gitwrite.ViaAPI, tc.edit)
		if err == nil {
			t.Fatalf("create of %s with the edit of %s committed; want %d", tc.obj.GetName(), tc.edit.Name, tc.status)
		}
		if status, _ := Refusal(err); status != tc.status {
			t.Fatalf("create of %s with the edit of %s: %v -> %d; want %d", tc.obj.GetName(), tc.edit.Name, err, status, tc.status)
		}
	}
	if _, after := fileOf(t, f, "shared-db"); len(f.Commits()) != 0 || after != before {
		t.Fatalf("%d commits, the file of shared-db %s -> %s; want no commit and the file kept", len(f.Commits()), before, after)
	}
	edits := 0
	edit.Mutate = func(o *unstructured.Unstructured) error {
		if edits++; edits == 1 { // another writer changes the file after it was read
			moved := pending.DeepCopy()
			_ = unstructured.SetNestedField(moved.Object, int64(5), "spec", "parameters", "replicas")
			putFile(t, f, moved)
		}
		return addContext(o)
	}
	out, err := CreateApplications(ctx, d, "acme", []*unstructured.Unstructured{app(t, "site")}, testUser, gitwrite.ViaAPI, edit)
	if err != nil {
		t.Fatal(err)
	}
	commits := f.Commits()
	if len(commits) != 1 || commits[0].SHA != out.Commit || edits != 2 ||
		!reflect.DeepEqual(commits[0].Paths, []string{"intent/applications/site.yaml", "intent/applications/shared-db.yaml"}) {
		t.Fatalf("commits %+v after %d edits; want one commit of site and shared-db, the edit made again on the moved file", commits, edits)
	}
	file, _ := fileOf(t, f, "shared-db")
	if got, _, _ := unstructured.NestedString(file.Object, "spec", "parameters", "context"); got != "site" || replicas(file) != "5" {
		t.Fatalf("file of shared-db: context %q, replicas %s; want site and the moved 5", got, replicas(file))
	}
}

func TestRefusalMapsEveryErrorOfConvention45(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{ErrNotReady, 503, "intent-not-ready"},
		{fmt.Errorf("%w: no cache", ErrNotConfigured), 503, "intent-not-configured"},
		{fmt.Errorf("%w: Application acme/site", ErrExists), 409, "application-exists"},
		{&gitwrite.ConflictError{Path: "p", Want: "a", Current: "b"}, 409, "conflict"},
		{fmt.Errorf("wrapped: %w", gitwrite.ErrUnavailable), 503, "git-unavailable"},
		{gitwrite.ErrNotFound, 404, "not-found"},
		{errors.New("something else"), 500, "intent-failed"},
	}
	for _, tc := range cases {
		status, body := Refusal(tc.err)
		if status != tc.status || body["error"] != tc.code || body["message"] != tc.err.Error() {
			t.Errorf("%v -> %d %v; want %d %s", tc.err, status, body, tc.status, tc.code)
		}
	}
}

func TestAnswerAddsTheChangeToTheRouteBodyOrAnswers202(t *testing.T) {
	type legacy struct {
		Name string `json:"name"`
	}
	applied := Outcome{ChangeID: "C1", Commit: "abc", ETag: "blob1", Targets: []Target{{APIVersion: "apps.openova.io/v1", Kind: "Application", Namespace: "acme", Name: "site", Path: "intent/applications/site.yaml", Op: gitwrite.OpUpsert}}}
	rec := httptest.NewRecorder()
	Answer(rec, applied, testRepo, http.StatusCreated, legacy{Name: "site"})
	var got map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != 201 || got["name"] != "site" || got["changeId"] != "C1" || got["commit"] != "abc" || got["noop"] != false ||
		rec.Header().Get("Catalyst-Change-Id") != "C1" || rec.Header().Get("ETag") != `"blob1"` {
		t.Fatalf("applied: %d %v %v", rec.Code, got, rec.Header())
	}
	// Without a body: the change is not applied (State committed), or it is
	// applied and the object could not be read back. Both answer 202.
	for _, o := range []Outcome{withState(Outcome{ChangeID: "C1", Commit: "abc", Targets: applied.Targets}), applied} {
		rec = httptest.NewRecorder()
		Answer(rec, o, testRepo, http.StatusCreated, nil)
		var accepted struct {
			ChangeID, Commit, State, Repo string
			Targets                       []map[string]string
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &accepted)
		if rec.Code != 202 || accepted.ChangeID != "C1" || accepted.Commit != "abc" || accepted.State != "committed" || accepted.Repo != "acme/catalyst-tenant" ||
			len(accepted.Targets) != 1 || accepted.Targets[0]["path"] != "intent/applications/site.yaml" || accepted.Targets[0]["op"] != "upsert" {
			t.Fatalf("202: %d %s", rec.Code, rec.Body.String())
		}
	}
}

func TestReadyRefusesMissingDependencies(t *testing.T) {
	_, _, d := newTest(t)
	ctx := context.Background()
	cases := []struct {
		deps func(context.Context, string) (Deps, error)
		want error
	}{
		{nil, ErrNotConfigured},
		{func(context.Context, string) (Deps, error) { return Deps{}, ErrNotReady }, ErrNotReady},
		{func(context.Context, string) (Deps, error) { return Deps{}, errors.New("no cache yet") }, ErrNotConfigured},
		{func(context.Context, string) (Deps, error) { return Deps{Cache: d.Cache}, nil }, ErrNotConfigured},
	}
	for i, tc := range cases {
		if _, err := Ready(ctx, tc.deps, "acme"); !errors.Is(err, tc.want) {
			t.Errorf("case %d: %v; want %v", i, err, tc.want)
		}
	}
	// The dependencies are asked for the Organization of the route, under
	// the request's context.
	type key struct{}
	if got, err := Ready(context.WithValue(ctx, key{}, "request"), func(c context.Context, org string) (Deps, error) {
		if org != "acme" || c.Value(key{}) != "request" {
			return Deps{}, ErrNotReady
		}
		return d, nil
	}, "acme"); err != nil || got.Git == nil {
		t.Fatalf("Ready: %v", err)
	}
}

// A PUT or DELETE that names a live Application with no file (one created
// outside adoption) adopts it, and waits until Flux has applied that file,
// before the route acts on it; one that has its file, or the platform's own,
// commits nothing. A file not applied within SyncWait is ErrNotReady (503).
func TestReadyAdoptsANamedApplicationThatHasNoFile(t *testing.T) {
	f, c, d := newAppTest(t, nil)
	deps := func(context.Context, string) (Deps, error) { return d, nil }
	has := app(t, "has-file")
	putFile(t, f, has)
	spine := app(t, "spine-gitea")
	spine.SetLabels(map[string]string{SpineLabel: "true"})
	if _, err := Ready(context.Background(), deps, "acme", has, spine); err != nil || len(f.Commits()) != 0 {
		t.Fatalf("Ready naming an Application with a file and a spine one: %v, %d commits; want none", err, len(f.Commits()))
	}
	if _, err := Ready(context.Background(), deps, "acme", app(t, "outside")); err != nil {
		t.Fatalf("Ready naming an Application with no file: %v", err)
	}
	commits := f.Commits()
	live := c.Get(testCluster, "application", "acme", "outside")
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{"intent/applications/outside.yaml"}) || !strings.HasPrefix(commits[0].Message, "Adopt existing Applications\n") ||
		live == nil || !strings.Contains(commits[0].Message, "Change-Id: "+live.GetAnnotations()[ChangeIDAnnotation]+"\n") {
		t.Fatalf("commits %+v, live %v; want one adoption of outside.yaml, applied before Ready returns", commits, live)
	}
	f.off, d.SyncWait = true, 100*time.Millisecond
	_, err := Ready(context.Background(), deps, "acme", app(t, "unapplied"))
	if status, body := Refusal(err); !errors.Is(err, ErrNotReady) || status != http.StatusServiceUnavailable || body["error"] != "intent-not-ready" || len(f.Commits()) != 2 {
		t.Fatalf("Ready with the adoption not applied: %v (%d %v), %d commits; want 503 intent-not-ready after its commit", err, status, body, len(f.Commits()))
	}
}

// ApplicationPath and TenantRepo name the file and the repository of contract
// C4; the file Serialize writes is read back as an Application.
func TestApplicationPathAndRepo(t *testing.T) {
	if ApplicationPath("site") != "intent/applications/site.yaml" || TenantRepo("acme") != testRepo {
		t.Fatalf("path %s, repo %+v", ApplicationPath("site"), TenantRepo("acme"))
	}
	b, err := Serialize(app(t, "site"))
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]interface{}{}
	if err := yaml.Unmarshal(b, &m); err != nil || m["kind"] != "Application" {
		t.Fatalf("%v %v", m, err)
	}
}
