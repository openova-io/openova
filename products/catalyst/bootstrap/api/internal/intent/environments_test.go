package intent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// envDir is the folder of the Environment files of the test Sovereign.
const envDir = "clusters/example.invalid/intent/environments"

// readyOrganization is Organization slug as the organization-controller
// reports it: the condition Ready with status and reason, and its vCluster on
// host cluster hostCluster.
func readyOrganization(slug, status, reason, hostCluster string) *unstructured.Unstructured {
	o := organization(slug)
	o.Object["status"] = map[string]interface{}{
		"vcluster":   map[string]interface{}{"name": slug, "hostCluster": hostCluster, "phase": "Ready"},
		"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": status, "reason": reason}},
	}
	return o
}

// envFileOf reads and parses the committed file of Environment name.
func envFileOf(t *testing.T, f *flux, name string) *unstructured.Unstructured {
	t.Helper()
	b, _, err := f.Read(context.Background(), orgScope, OfferRepo, envDir+"/"+name+".yaml")
	if err != nil {
		t.Fatalf("read the file of Environment %s: %v", name, err)
	}
	obj, ok := parseFile(b)
	if !ok {
		t.Fatalf("the file of Environment %s holds no object", name)
	}
	return obj
}

// putEnvFile writes the file of an Environment as another writer would.
func putEnvFile(t *testing.T, f *flux, obj *unstructured.Unstructured) {
	t.Helper()
	b, err := Serialize(obj)
	if err != nil {
		t.Fatal(err)
	}
	f.Put(OfferRepo, envDir+"/"+obj.GetName()+".yaml", b)
}

// liveEnvironment is an Environment of Organization org as a writer of the
// cluster left it: an owner reference, status and server fields.
func liveEnvironment(name, org string) *unstructured.Unstructured {
	e := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "catalyst.openova.io/v1", "kind": "Environment",
		"metadata": map[string]interface{}{
			"name": name, "uid": "uid-" + name, "resourceVersion": "7", "generation": int64(3),
			"labels":          map[string]interface{}{"openova.io/organization": org, "app.kubernetes.io/managed-by": "catalyst"},
			"annotations":     map[string]interface{}{"kubectl.kubernetes.io/last-applied-configuration": "{}", "note": "kept"},
			"ownerReferences": []interface{}{map[string]interface{}{"apiVersion": "orgs.openova.io/v1", "kind": "Organization", "name": org, "uid": "uid-" + org, "controller": true}},
			"managedFields":   []interface{}{map[string]interface{}{"manager": "organization-controller"}},
		},
		"spec": map[string]interface{}{"organizationRef": org, "envType": "prod", "placement": "single-region",
			"regions": []interface{}{map[string]interface{}{"provider": "huawei", "region": "mee", "hostCluster": "example.invalid"}}},
		"status": map[string]interface{}{"phase": "Ready"},
	}}
	return e
}

func TestEnvironmentPath(t *testing.T) {
	if got := EnvironmentPath("t1.omani.works", "acme-prod"); got != "clusters/t1.omani.works/intent/environments/acme-prod.yaml" {
		t.Fatalf("EnvironmentPath: %s", got)
	}
	if got := EnvironmentsDir("t1.omani.works"); got != "clusters/t1.omani.works/intent/environments" {
		t.Fatalf("EnvironmentsDir: %s", got)
	}
}

// The vCluster is ready as the organization-controller reports it: Ready
// True, or False with the reason ProvisioningIncomplete; any other state,
// and an Organization without the condition, is not ready.
func TestVClusterReadyReadsTheConditionReady(t *testing.T) {
	for _, c := range []struct {
		status, reason string
		want           bool
	}{{"True", "Reconciled", true}, {"False", "ProvisioningIncomplete", true}, {"False", "VClusterPending", false}, {"Unknown", "", false}} {
		if got := VClusterReady(readyOrganization("acme", c.status, c.reason, "example.invalid")); got != c.want {
			t.Fatalf("VClusterReady with Ready %s/%s = %v; want %v", c.status, c.reason, got, c.want)
		}
	}
	if VClusterReady(organization("acme")) || VClusterReady(nil) {
		t.Fatal("an Organization without the condition Ready is ready; want not ready")
	}
}

// The Environment of an Organization is the object the organization-controller
// created until CTL-182 (environment_ensure.go), without the owner reference.
func TestOrganizationEnvironmentIsTheObjectTheControllerCreated(t *testing.T) {
	// The host cluster is the Sovereign's FQDN: the region is mee, the
	// provider the Sovereign's, the host cluster named explicitly.
	env := OrganizationEnvironment(readyOrganization("acme", "True", "", "omantel.biz"), " Huawei ")
	want := map[string]interface{}{"organizationRef": "acme", "envType": "prod", "placement": "single-region",
		"regions": []interface{}{map[string]interface{}{"provider": "huawei", "region": "mee", "hostCluster": "omantel.biz"}}}
	if env.GetName() != "acme-prod" || env.GetAPIVersion() != "catalyst.openova.io/v1" || env.GetKind() != "Environment" || !reflect.DeepEqual(env.Object["spec"], want) {
		t.Fatalf("Environment %s %s/%s spec %v; want acme-prod with spec %v", env.GetAPIVersion(), env.GetKind(), env.GetName(), env.Object["spec"], want)
	}
	wantLabels := map[string]string{"openova.io/organization": "acme", "openova.io/sovereign": "example.invalid", "openova.io/managed-by": "organization-controller"}
	if !reflect.DeepEqual(env.GetLabels(), wantLabels) || len(env.GetOwnerReferences()) != 0 || env.GetNamespace() != "" {
		t.Fatalf("labels %v owners %v namespace %q; want %v, no owner, cluster-scoped", env.GetLabels(), env.GetOwnerReferences(), env.GetNamespace(), wantLabels)
	}

	// A canonical {provider}-{region}-{bb}-{envType} host cluster gives the
	// provider and the region; no building block is written.
	env = OrganizationEnvironment(readyOrganization("acme", "True", "", "hz-fsn-rtz-prod"), "huawei")
	if r := env.Object["spec"].(map[string]interface{})["regions"].([]interface{})[0]; !reflect.DeepEqual(r, map[string]interface{}{"provider": "hz", "region": "fsn", "hostCluster": "hz-fsn-rtz-prod"}) {
		t.Fatalf("region of a canonical host cluster: %v; want provider hz, region fsn", r)
	}

	// No provider, or one the CRD refuses, is left out, never guessed.
	for _, p := range []string{"", "Bad_Provider!"} {
		env = OrganizationEnvironment(readyOrganization("acme", "True", "", "omantel.biz"), p)
		if r := env.Object["spec"].(map[string]interface{})["regions"].([]interface{})[0].(map[string]interface{}); r["provider"] != nil || r["region"] != "mee" {
			t.Fatalf("provider %q: region %v; want no provider and region mee", p, r)
		}
	}

	// The Organization's default environment type when the CRD admits it,
	// prod otherwise.
	o := readyOrganization("acme", "True", "", "omantel.biz")
	o.Object["spec"].(map[string]interface{})["defaultEnvironmentType"] = " DEV "
	if env = OrganizationEnvironment(o, "huawei"); env.GetName() != "acme-dev" || env.Object["spec"].(map[string]interface{})["envType"] != "dev" {
		t.Fatalf("defaultEnvironmentType DEV: %s %v; want acme-dev", env.GetName(), env.Object["spec"])
	}
	o.Object["spec"].(map[string]interface{})["defaultEnvironmentType"] = "staging"
	if env = OrganizationEnvironment(o, "huawei"); env.GetName() != "acme-prod" {
		t.Fatalf("defaultEnvironmentType staging: %s; want acme-prod", env.GetName())
	}
	delete(o.Object["spec"].(map[string]interface{}), "slug")
	if env = OrganizationEnvironment(o, "huawei"); env != nil {
		t.Fatalf("an Organization without a slug: %v; want nil", env)
	}
}

// The Environment of an Organization is committed once its vCluster is
// ready, by the controller, with IfMatch absent, and never again: not while
// its file exists, not when the object runs.
func TestCommitOrganizationEnvironmentCommitsTheFileOnceTheVClusterIsReady(t *testing.T) {
	f, c, d := newTest(t)
	f.off = true
	pending := readyOrganization("acme", "False", "VClusterPending", "omantel.biz")
	if name, err := CommitOrganizationEnvironment(context.Background(), d, pending, "huawei"); err != nil || name != "" || len(f.Commits()) != 0 {
		t.Fatalf("a pending vCluster: %q %v, %d commits; want nothing committed", name, err, len(f.Commits()))
	}
	ready := readyOrganization("acme", "False", "ProvisioningIncomplete", "omantel.biz")
	name, err := CommitOrganizationEnvironment(context.Background(), d, ready, "huawei")
	if err != nil || name != "acme-prod" {
		t.Fatalf("a ready vCluster: %q %v; want acme-prod committed", name, err)
	}
	commits := f.Commits()
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{envDir + "/acme-prod.yaml"}) || commits[0].Repo.Name != "sovereign-regions" ||
		!strings.HasPrefix(commits[0].Message, "Create Environment acme-prod\n") || !strings.Contains(commits[0].Message, "Requested-Via: controller") {
		t.Fatalf("commits %+v; want one commit of %s/acme-prod.yaml by the controller", commits, envDir)
	}
	file := envFileOf(t, f, "acme-prod")
	wantSpec := map[string]interface{}{"organizationRef": "acme", "envType": "prod", "placement": "single-region",
		"regions": []interface{}{map[string]interface{}{"provider": "huawei", "region": "mee", "hostCluster": "omantel.biz"}}}
	if file.GetLabels()[ManagedByLabel] != ManagedByValue || file.GetAnnotations()[ChangeIDAnnotation] == "" || len(file.GetOwnerReferences()) != 0 ||
		file.Object["status"] != nil || !reflect.DeepEqual(file.Object["spec"], wantSpec) {
		t.Fatalf("the file %v; want the Environment of acme, labelled for Flux, with a change id, no owner reference", file.Object)
	}

	// The file exists: nothing is committed, the file stays as it is.
	before := envFileOf(t, f, "acme-prod")
	if name, err := CommitOrganizationEnvironment(context.Background(), d, readyOrganization("acme", "True", "", "other.invalid"), "huawei"); err != nil || name != "" || len(f.Commits()) != 1 {
		t.Fatalf("a second call: %q %v, %d commits; want nothing committed", name, err, len(f.Commits()))
	}
	if after := envFileOf(t, f, "acme-prod"); !reflect.DeepEqual(after.Object, before.Object) {
		t.Fatalf("the file was rewritten: %v; want %v", after.Object, before.Object)
	}

	// The object runs without a file: nothing is committed (the adoption
	// records it).
	c.set(liveEnvironment("beta-prod", "beta"))
	if name, err := CommitOrganizationEnvironment(context.Background(), d, readyOrganization("beta", "True", "", "omantel.biz"), "huawei"); err != nil || name != "" || len(f.Commits()) != 1 {
		t.Fatalf("a running Environment: %q %v, %d commits; want nothing committed", name, err, len(f.Commits()))
	}

	// An Organization marked for deletion gets no Environment.
	gone := readyOrganization("gamma", "True", "", "omantel.biz")
	now := metav1.Now()
	gone.SetDeletionTimestamp(&now)
	if name, err := CommitOrganizationEnvironment(context.Background(), d, gone, "huawei"); err != nil || name != "" || len(f.Commits()) != 1 {
		t.Fatalf("an Organization marked for deletion: %q %v, %d commits; want nothing committed", name, err, len(f.Commits()))
	}
}

// An Environment its schema refuses (no provider) is a *SchemaError and
// commits nothing.
func TestCommitOrganizationEnvironmentRefusesWhatTheSchemaRefuses(t *testing.T) {
	f, _, d := newTest(t)
	_, err := CommitOrganizationEnvironment(context.Background(), d, readyOrganization("acme", "True", "", "omantel.biz"), "")
	var se *SchemaError
	if !errors.As(err, &se) || se.Kind != "Environment" || se.Name != "acme-prod" || len(f.Commits()) != 0 {
		t.Fatalf("no provider: %v, %d commits; want a *SchemaError of Environment acme-prod and no commit", err, len(f.Commits()))
	}
}

// controlPlane is a control-plane Organization and Environment as
// handler.ControlPlaneIntent computes them.
func controlPlane() (*unstructured.Unstructured, *unstructured.Unstructured) {
	org := organization("sov-example")
	org.SetLabels(map[string]string{PlatformScopeLabel: "platform"})
	env := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "catalyst.openova.io/v1", "kind": "Environment",
		"spec": map[string]interface{}{"organizationRef": "sov-example", "envType": "prod", "placement": "single-region",
			"regions": []interface{}{map[string]interface{}{"provider": "huawei", "region": "mee", "buildingBlock": "rtz"}}},
	}}
	env.SetName("sov-example-cp")
	env.SetLabels(map[string]string{PlatformScopeLabel: "platform"})
	return org, env
}

// The control-plane Organization and Environment are committed in one
// commit, each only when its file is absent; a present file is left as it is.
func TestCommitControlPlaneCommitsEachAbsentFile(t *testing.T) {
	f, _, d := newTest(t)
	org, env := controlPlane()
	names, err := CommitControlPlane(context.Background(), d, org, env)
	if err != nil || !reflect.DeepEqual(names, []string{"sov-example", "sov-example-cp"}) {
		t.Fatalf("names %v, err %v; want both committed", names, err)
	}
	commits := f.Commits()
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{orgDir + "/sov-example.yaml", envDir + "/sov-example-cp.yaml"}) ||
		!strings.HasPrefix(commits[0].Message, "Commit the control-plane Organization and Environment\n") || !strings.Contains(commits[0].Message, "Requested-Via: controller") {
		t.Fatalf("commits %+v; want one commit of both files by the controller", commits)
	}
	if file := envFileOf(t, f, "sov-example-cp"); !reflect.DeepEqual(file.Object["spec"], env.Object["spec"]) || file.GetLabels()[ManagedByLabel] != ManagedByValue {
		t.Fatalf("the Environment file %v; want the spec of the control-plane Environment, labelled for Flux", file.Object)
	}

	// Both files exist: nothing is committed.
	if names, err := CommitControlPlane(context.Background(), d, org, env); err != nil || len(names) != 0 || len(f.Commits()) != 1 {
		t.Fatalf("a second call: %v %v, %d commits; want nothing committed", names, err, len(f.Commits()))
	}

	// Only the Organization file exists: only the Environment is committed.
	f2, _, d2 := newTest(t)
	putOrgFile(t, f2, org)
	if names, err := CommitControlPlane(context.Background(), d2, org, env); err != nil || !reflect.DeepEqual(names, []string{"sov-example-cp"}) ||
		len(f2.Commits()) != 1 || !reflect.DeepEqual(f2.Commits()[0].Paths, []string{envDir + "/sov-example-cp.yaml"}) {
		t.Fatalf("with the Organization file: %v %v %+v; want only the Environment committed", names, err, f2.Commits())
	}

	// An owner reference is refused before any call to Git.
	env.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "orgs.openova.io/v1", Kind: "Organization", Name: "sov-example", UID: "u"}})
	f3, _, d3 := newTest(t)
	if _, err := CommitControlPlane(context.Background(), d3, org, env); !errors.Is(err, ErrInvalid) || len(f3.Commits()) != 0 {
		t.Fatalf("an owner reference: %v, %d commits; want ErrInvalid and no commit", err, len(f3.Commits()))
	}
}

// Adoption records the live Environments that have no file, as they run and
// without owner reference, in one commit by the controller; one with a file
// and one marked for deletion are left out.
func TestAdoptEnvironmentsRecordsWhatRunsWithoutOwnerReference(t *testing.T) {
	f, _, d := newTest(t)
	putEnvFile(t, f, liveEnvironment("beta-prod", "beta"))
	marked := liveEnvironment("gamma-prod", "gamma")
	now := metav1.Now()
	marked.SetDeletionTimestamp(&now)
	live := []*unstructured.Unstructured{liveEnvironment("acme-prod", "acme"), liveEnvironment("beta-prod", "beta"), marked}
	adopted, err := AdoptEnvironments(context.Background(), d, live)
	if err != nil || !reflect.DeepEqual(adopted, []string{"acme-prod"}) {
		t.Fatalf("adopted %v, err %v; want acme-prod", adopted, err)
	}
	commits := f.Commits()
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{envDir + "/acme-prod.yaml"}) ||
		!strings.HasPrefix(commits[0].Message, "Adopt existing Environments\n") || !strings.Contains(commits[0].Message, "Requested-Via: controller") {
		t.Fatalf("commits %+v; want one adoption commit of acme-prod", commits)
	}
	file := envFileOf(t, f, "acme-prod")
	md := file.Object["metadata"].(map[string]interface{})
	for _, k := range []string{"ownerReferences", "uid", "resourceVersion", "generation", "managedFields"} {
		if md[k] != nil {
			t.Fatalf("the adopted file holds metadata.%s: %v", k, md)
		}
	}
	if file.Object["status"] != nil || !reflect.DeepEqual(file.Object["spec"], liveEnvironment("acme-prod", "acme").Object["spec"]) ||
		file.GetAnnotations()["note"] != "kept" || file.GetAnnotations()["kubectl.kubernetes.io/last-applied-configuration"] != "" ||
		file.GetLabels()[ManagedByLabel] != ManagedByValue || file.GetLabels()["openova.io/organization"] != "acme" {
		t.Fatalf("the adopted file %v; want the live spec, labels and annotations, no status", file.Object)
	}
	if adopted, err := AdoptEnvironments(context.Background(), d, live[:1]); err != nil || len(adopted) != 0 || len(f.Commits()) != 1 {
		t.Fatalf("a second adoption: %v %v; want nothing", adopted, err)
	}
}

// The commit that deletes the file of an Organization deletes the files of
// its Environments, and only those: an Environment of Organization acme-corp,
// whose name also begins with "acme-", stays.
func TestDeleteOrganizationDeletesTheFilesOfItsEnvironments(t *testing.T) {
	f, _, d := newTest(t)
	putOrgFile(t, f, organization("acme"))
	putEnvFile(t, f, liveEnvironment("acme-prod", "acme"))
	putEnvFile(t, f, liveEnvironment("acme-dev", "acme"))
	putEnvFile(t, f, liveEnvironment("acme-corp-prod", "acme-corp"))
	putEnvFile(t, f, liveEnvironment("beta-prod", "beta"))
	if _, err := DeleteOrganization(context.Background(), d, "acme", testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	commits := f.Commits()
	want := []string{orgDir + "/acme.yaml", envDir + "/acme-dev.yaml", envDir + "/acme-prod.yaml"}
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, want) {
		t.Fatalf("commits %+v; want one commit of %v", commits, want)
	}
	for _, name := range []string{"acme-prod", "acme-dev"} {
		if _, _, err := f.Read(context.Background(), orgScope, OfferRepo, envDir+"/"+name+".yaml"); !errors.Is(err, gitwrite.ErrNotFound) {
			t.Fatalf("the file of %s after the delete: %v; want it gone", name, err)
		}
	}
	for _, name := range []string{"acme-corp-prod", "beta-prod"} {
		envFileOf(t, f, name)
	}
}
