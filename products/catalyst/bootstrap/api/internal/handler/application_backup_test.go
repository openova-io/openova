package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capabilityapi"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// databaseRequire is the entry by which a Blueprint orders the backup of the database its chart brings.
func databaseRequire() map[string]interface{} {
	return map[string]interface{}{"capability": "object-storage", "contract": "v1", "alias": "backup", "backupOf": "shop-db", "optional": true}
}

// orderedBackup is the binding of the one backup in the file of Application name, nil where the file has none.
func orderedBackup(t *testing.T, sim *fluxSim, name string) map[string]interface{} {
	t.Helper()
	b, _, _ := unstructured.NestedMap(sim.fileOf(t, "acme", name).Object, "spec", "parameters", "bindings", "backup")
	return b
}

// wantBackup checks that b is the binding of shop-db's backup at epoch, and that its Context stands in the section
// of both regions.
func wantBackup(t *testing.T, sim *fluxSim, name, epoch string) {
	t.Helper()
	b := orderedBackup(t, sim, name)
	path := "mounted/data/acme/backup/binding-backup/" + epoch
	if b["path"] != path || b["backupOf"] != "shop-db" || b["implementation"] != "bp-object-bucket" || b["mountPath"] != nil {
		t.Fatalf("%s: the binding of the backup = %#v, want shop-db's at %s, which no Pod mounts", name, b, path)
	}
	entry, _ := b["context"].(map[string]interface{})
	if !reflect.DeepEqual(entry["binding"], map[string]interface{}{"path": path}) {
		t.Fatalf("%s: the Context writes its login to %v, the binding reads %s", name, entry["binding"], path)
	}
	bs := binding.SharedBindings([]*unstructured.Unstructured{sim.fileOf(t, "acme", name)})
	if len(bs) != 1 {
		t.Fatalf("%s holds the shared bindings %+v, want one", name, bs)
	}
	if ok, err := binding.InPlace(context.Background(), sim, sharedSimFQDN, "acme", "object-bucket", bs[0]); err != nil || !ok {
		t.Fatalf("%s: the bucket of the backup stands in the regions' sections: %v (%v)", name, ok, err)
	}
}

// backupFixture is intentFixture on a Sovereign whose catalogue offers the bucket in the cluster, with a Blueprint
// whose chart brings a database. offered false: no Blueprint offers a bucket.
func backupFixture(t *testing.T, offered bool, more ...interface{}) (*Handler, *dynamicfake.FakeDynamicClient, *fluxSim, string) {
	t.Helper()
	h, client, sim, base := intentFixture(t, false)
	idx, err := capability.LoadIndex([]byte(sharedTestIndex))
	if err != nil {
		t.Fatal(err)
	}
	deps := h.endpointDeps
	deps.CapabilityIndex = idx
	h.SetEndpointPrecheckDeps(deps)
	bp := sampleWordpressBlueprint()
	bp.Raw["spec"].(map[string]interface{})["requires"] = append([]interface{}{databaseRequire()}, more...)
	for _, open := range []string{"backup", "media", "database", "catalystOverlay"} {
		if err := unstructured.SetNestedMap(bp.Raw, map[string]interface{}{"type": "object"}, "spec", "configSchema", "properties", open); err != nil {
			t.Fatal(err)
		}
	}
	h.SetCatalogClient(newFakeCatalog(bp, providerCatalogEntry("bp-object-bucket"), providerCatalogEntry("bp-object-bucket-managed")))
	if offered {
		if _, err := client.Resource(blueprintCRGVR()).Create(context.Background(), providerBlueprintCR("bp-object-bucket", "in-cluster"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = sim.deps(context.Background(), "acme") // gives the live Applications their files
	for _, r := range sharedSimRegions {
		sim.Put(compliance.FleetRepo, "clusters/"+sharedSimFQDN+"/regions/"+r+"/orgs/acme.yaml", []byte("kind: Organization\n"))
	}
	putOrg(sim, "acme")
	return h, client, sim, base
}

func installNamed(name string, parameters map[string]interface{}) applicationInstallRequest {
	r := installWP
	r.Name, r.Parameters = name, map[string]interface{}{"domain": name + ".acme.com", "replicas": float64(1)}
	for k, v := range parameters {
		r.Parameters[k] = v
	}
	return r
}

// The install route orders the backup of the Application's database by itself: nobody names it in the request. Each
// Application has a bucket and a login of its own.
func TestInstallOrdersTheBackupOfTheDatabase(t *testing.T) {
	h, _, sim, base := backupFixture(t, true)
	for _, want := range []struct{ name, epoch string }{{"shop-a", "e1"}, {"shop-b", "e2"}} {
		if rec := intentRequest(h, http.MethodPost, base, installNamed(want.name, nil), nil); rec.Code != http.StatusCreated {
			t.Fatalf("install %s: %d %s", want.name, rec.Code, rec.Body.String())
		}
		wantBackup(t, sim, want.name, want.epoch)
	}
	// The same request again changes nothing, and says what it said before the order.
	before := len(sim.Commits())
	rec := intentRequest(h, http.MethodPost, base, installNamed("shop-a", nil), nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"error":"application-exists"`) || len(sim.Commits()) != before {
		t.Fatalf("the same install again: %d %s, %d new commits", rec.Code, rec.Body.String(), len(sim.Commits())-before)
	}
	wantBackup(t, sim, "shop-a", "e1")
}

// A database that has a place for its archive keeps it, and one on a Sovereign without an object store is installed
// without a backup: the order is never a reason to refuse an Application.
func TestInstallLeavesTheBackupAsItIs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		offered    bool
		parameters map[string]interface{}
	}{
		{"the values name a bucket", true, map[string]interface{}{"backup": map[string]interface{}{"objectStore": map[string]interface{}{"bucket": "mine"}}}},
		{"the website's values name one at the place before", true, map[string]interface{}{"database": map[string]interface{}{"backup": map[string]interface{}{"objectStore": map[string]interface{}{"bucket": "mine"}}}}},
		{"the workflow engine's values name one at the place before", true, map[string]interface{}{"catalystOverlay": map[string]interface{}{"cnpg": map[string]interface{}{"backup": map[string]interface{}{"objectStore": map[string]interface{}{"bucket": "mine"}}}}}},
		{"no object store is offered", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, sim, base := backupFixture(t, tc.offered)
			if rec := intentRequest(h, http.MethodPost, base, installNamed("shop", tc.parameters), nil); rec.Code != http.StatusCreated {
				t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
			}
			if b := orderedBackup(t, sim, "shop"); b != nil {
				t.Fatalf("a backup was ordered: %v", b)
			}
			if fc := fleetCommits(sim); len(fc) != 0 {
				t.Fatalf("%d commits of the fleet repository, want none", len(fc))
			}
		})
	}
}

// An entry with replicated orders the key of the Application's own part of the bucket the regions copy: beside the
// backup in the commit of the create, and for a standing Application in the commit of its next update. The bucket in
// the cluster gives it, also where the cloud offers buckets.
func TestTheKeyOfAReplicatedPartIsOrdered(t *testing.T) {
	t.Setenv(cloudprofile.ProviderEnv, "huawei")
	t.Setenv(cloudprofile.InstallationEnv, "")
	packs := binding.ProvidersDir
	binding.ProvidersDir = "../../../../../../infra/providers"
	t.Cleanup(func() { binding.ProvidersDir = packs })
	h, client, sim, base := backupFixture(t, true, map[string]interface{}{
		"capability": "object-storage", "contract": "v1", "alias": "media", "replicated": true, "optional": true})
	if _, err := client.Resource(blueprintCRGVR()).Create(context.Background(), providerBlueprintCR("bp-object-bucket-managed", "cloud-native"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	standAt(t, client, "0.1.5")
	prefersTheCloud := capabilityapi.PolicyObject(sharedSimFQDN, []capabilityapi.Choice{{Name: "object-storage",
		Offered: []string{"bp-object-bucket", "bp-object-bucket-managed"}, Default: "bp-object-bucket-managed", OrganizationChoice: "allowed"}})
	prefersTheCloud.SetName("sovereign-self")
	if _, err := client.Resource(schema.GroupVersionResource{Group: "catalyst.openova.io", Version: "v1alpha1", Resource: "sovereigns"}).
		Create(context.Background(), prefersTheCloud, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	want := func(name string) string {
		t.Helper()
		b, _, _ := unstructured.NestedMap(sim.fileOf(t, "acme", name).Object, "spec", "parameters", "bindings", "media")
		path, _ := b["path"].(string)
		entry, _ := b["context"].(map[string]interface{})
		if !strings.HasPrefix(path, "mounted/data/acme/shared/binding-media/e") || b["implementation"] != "bp-object-bucket" || b["backupOf"] != nil ||
			entry["replicated"] != true || entry["name"] != name || entry["versioning"] != nil || entry["retentionDays"] != nil {
			t.Fatalf("%s: the binding of its part = %#v", name, b)
		}
		if orderedBackup(t, sim, name)["backupOf"] != "shop-db" {
			t.Fatalf("%s: the backup is not ordered beside it", name)
		}
		for _, sb := range binding.SharedBindings([]*unstructured.Unstructured{sim.fileOf(t, "acme", name)}) {
			if sb.Path != path {
				continue
			}
			if ok, err := binding.InPlace(context.Background(), sim, sharedSimFQDN, "acme", "object-bucket", sb); err != nil || !ok {
				t.Fatalf("%s: its part stands in the regions' sections: %v (%v)", name, ok, err)
			}
			return path
		}
		t.Fatalf("%s holds no shared binding at %s", name, path)
		return ""
	}
	if rec := intentRequest(h, http.MethodPost, base, installNamed("shop", nil), nil); rec.Code != http.StatusCreated {
		t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
	}
	first := want("shop")
	for _, replicas := range []int{2, 3} {
		for _, name := range []string{"wp-prod", "shop"} {
			rec := intentRequest(h, http.MethodPut, base+"/"+name+"?namespace=acme",
				applicationUpdateRequest{Parameters: map[string]interface{}{"domain": "shop.acme.com", "replicas": replicas}}, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("update %s: %d %s", name, rec.Code, rec.Body.String())
			}
		}
	}
	if standing := want("wp-prod"); standing == first || want("shop") != first {
		t.Fatalf("the standing Application got %s, the new one holds %s and had %s", standing, want("shop"), first)
	}
}

// standAt puts the kit's release of the bucket in the cluster at version.
func standAt(t *testing.T, client *dynamicfake.FakeDynamicClient, version string) {
	t.Helper()
	hr := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": "bp-object-bucket", "namespace": "flux-system"},
		"spec":     map[string]interface{}{"chart": map[string]interface{}{"spec": map[string]interface{}{"version": version}}}}}
	hrs := client.Resource(helmReleaseGVR).Namespace("flux-system")
	_, err := hrs.Update(context.Background(), hr, metav1.UpdateOptions{})
	if apierrors.IsNotFound(err) {
		_, err = hrs.Create(context.Background(), hr, metav1.CreateOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
}

// An Application whose values put its media elsewhere keeps them there: the ordered key would not open that place, and
// the chart refuses to render the two together. Values that name the very part are no other place.
func TestAPartElsewhereIsLeftWhereItIs(t *testing.T) {
	for _, tc := range []struct {
		field, value string
		ordered      bool
	}{
		{"keyPrefix", "acme/old-name", false},
		{"bucket", "replicated-two", false},
		{"endpoint", "https://objects.example.com", false},
		{"keyPrefix", "/acme/wp-prod/", true},
		{"bucket", "replicated", true},
	} {
		t.Run(tc.field+"="+tc.value, func(t *testing.T) {
			more := map[string]interface{}{"capability": "object-storage", "contract": "v1", "alias": "media", "replicated": true, "optional": true}
			h, client, sim, base := backupFixture(t, true, more)
			standAt(t, client, "0.1.5")
			media := map[string]interface{}{"s3": map[string]interface{}{tc.field: tc.value}}
			held := func(name string) bool {
				_, held, _ := unstructured.NestedMap(sim.fileOf(t, "acme", name).Object, "spec", "parameters", "bindings", "media")
				return held
			}
			rec := intentRequest(h, http.MethodPut, base+"/wp-prod?namespace=acme", applicationUpdateRequest{
				Parameters: map[string]interface{}{"domain": "shop.acme.com", "replicas": 3, "media": media}}, nil)
			if rec.Code != http.StatusOK || held("wp-prod") != tc.ordered {
				t.Fatalf("update: %d %s, a key is ordered: %v, want %v", rec.Code, rec.Body.String(), held("wp-prod"), tc.ordered)
			}
			if tc.ordered {
				return
			}
			rec = intentRequest(h, http.MethodPost, base, installNamed("shop", map[string]interface{}{"media": media}), nil)
			if rec.Code != http.StatusCreated || held("shop") {
				t.Fatalf("install: %d %s, a key is ordered: %v, want none", rec.Code, rec.Body.String(), held("shop"))
			}
		})
	}
}

// A release of the bucket that does not know a part would make an empty bucket in its place. Until it is updated an
// Application keeps the store it has: the key is ordered by its first update after that.
func TestTheKeyOfAReplicatedPartWaitsForTheRelease(t *testing.T) {
	h, client, sim, base := backupFixture(t, true, map[string]interface{}{
		"capability": "object-storage", "contract": "v1", "alias": "media", "replicated": true, "optional": true})
	media := func(name string) map[string]interface{} {
		b, _, _ := unstructured.NestedMap(sim.fileOf(t, "acme", name).Object, "spec", "parameters", "bindings", "media")
		return b
	}
	update := func(replicas int) {
		t.Helper()
		rec := intentRequest(h, http.MethodPut, base+"/wp-prod?namespace=acme",
			applicationUpdateRequest{Parameters: map[string]interface{}{"domain": "shop.acme.com", "replicas": replicas}}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
		}
	}
	standAt(t, client, "0.1.4")
	if rec := intentRequest(h, http.MethodPost, base, installNamed("shop", nil), nil); rec.Code != http.StatusCreated {
		t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
	}
	update(2)
	for _, name := range []string{"shop", "wp-prod"} {
		if b := media(name); b != nil {
			t.Fatalf("%s: a key was ordered of a release that knows no part: %v", name, b)
		}
		if orderedBackup(t, sim, name)["backupOf"] != "shop-db" {
			t.Fatalf("%s: the backup does not wait for it", name)
		}
	}
	standAt(t, client, "0.1.5")
	update(3)
	if entry, _ := media("wp-prod")["context"].(map[string]interface{}); entry["replicated"] != true {
		t.Fatalf("the first update after the release's own orders %v", media("wp-prod"))
	}
}

// Only the store in the cluster has the bucket the regions copy. Where the cloud's buckets alone are offered, the
// Application is installed without the key, and no bucket of the cloud takes its place.
func TestTheKeyOfAReplicatedPartIsNeverTheClouds(t *testing.T) {
	t.Setenv(cloudprofile.ProviderEnv, "huawei")
	t.Setenv(cloudprofile.InstallationEnv, "")
	packs := binding.ProvidersDir
	binding.ProvidersDir = "../../../../../../infra/providers"
	t.Cleanup(func() { binding.ProvidersDir = packs })
	h, client, sim, base := backupFixture(t, false, map[string]interface{}{
		"capability": "object-storage", "contract": "v1", "alias": "media", "replicated": true, "optional": true})
	if _, err := client.Resource(blueprintCRGVR()).Create(context.Background(), providerBlueprintCR("bp-object-bucket-managed", "cloud-native"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	standAt(t, client, "0.1.5")
	if rec := intentRequest(h, http.MethodPost, base, installNamed("shop", nil), nil); rec.Code != http.StatusCreated {
		t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
	}
	if b, held, _ := unstructured.NestedMap(sim.fileOf(t, "acme", "shop").Object, "spec", "parameters", "bindings", "media"); held {
		t.Fatalf("a key was ordered: %v", b)
	}
}

// Two Applications of one commit, each with a database under the same alias, never share a bucket or a login.
func TestTwoApplicationsOfOneCommitHaveABackupEach(t *testing.T) {
	h, client, sim, _ := backupFixture(t, true)
	ctx := context.Background()
	d, err := sim.deps(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	requires := []capability.Requirement{{Capability: "object-storage", Contract: "v1", Alias: "backup", BackupOf: "shop-db", Optional: true}}
	made := func(name string) *unstructured.Unstructured {
		obj := sim.fileOf(t, "acme", "wp-prod").DeepCopy()
		obj.SetName(name)
		return obj
	}
	first, second := made("one"), made("two")
	o := backupOrders(ctx, h, client, d)
	if r := o.With(ctx, requires, func(context.Context, string) ([]capability.Requirement, error) { return requires, nil }, first, second); r != nil {
		t.Fatal(r)
	}
	if _, err := binding.AddConsumer(ctx, o.Intent, o.Deps, o.Index, "acme", []*unstructured.Unstructured{first, second}, nil, false, o.Version, o.Author, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	a, b := orderedBackup(t, sim, "one")["path"], orderedBackup(t, sim, "two")["path"]
	if a == nil || b == nil || a == b {
		t.Fatalf("the backups of two Applications are written to %v and %v", a, b)
	}
}

// An Application that was installed before its Blueprint ordered a backup gets it with its next update, in the commit
// of that update; a later update leaves it where it is.
func TestUpdateOrdersTheBackupOfAStandingDatabase(t *testing.T) {
	h, _, sim, base := backupFixture(t, true)
	put := func(replicas int) {
		t.Helper()
		rec := intentRequest(h, http.MethodPut, base+"/wp-prod?namespace=acme",
			applicationUpdateRequest{Parameters: map[string]interface{}{"domain": "shop.acme.com", "replicas": replicas}}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
		}
	}
	if b := orderedBackup(t, sim, "wp-prod"); b != nil {
		t.Fatalf("the fixture holds a backup already: %v", b)
	}
	put(3)
	wantBackup(t, sim, "wp-prod", "e1")
	first := sim.Commits()[0]
	if !slices.Contains(first.Paths, intent.ApplicationPath("wp-prod")) || !slices.Contains(first.Paths, intent.EpochsPath) {
		t.Fatalf("the update's commit holds %v, want the Application with the mark", first.Paths)
	}
	put(4)
	wantBackup(t, sim, "wp-prod", "e1")
}

// A section that could not be written is answered, not hidden: the Application stands, its bucket does not. The next
// update of the Application writes it.
func TestAnUnwrittenSectionIsAnsweredAndHealed(t *testing.T) {
	h, _, sim, base := backupFixture(t, true)
	h.SetApplicationIntent(func(ctx context.Context, org string) (intent.Deps, error) {
		d, err := sim.deps(ctx, org)
		d.Git = failingFleetSim{sim}
		return d, err
	})
	rec := intentRequest(h, http.MethodPost, base, installNamed("shop", nil), nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "shared-section-not-written") {
		t.Fatalf("install: %d %s, want 503 shared-section-not-written", rec.Code, rec.Body.String())
	}
	h.SetApplicationIntent(sim.deps)
	rec = intentRequest(h, http.MethodPut, base+"/shop?namespace=acme",
		applicationUpdateRequest{Parameters: map[string]interface{}{"domain": "shop.acme.com", "replicas": 2}}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	wantBackup(t, sim, "shop", "e1")
}

// The create route of the console orders the backup too, beside the bindings the person chose: two in one commit,
// each with an epoch of its own.
func TestCreateInstanceOrdersTheBackupOfTheDatabase(t *testing.T) {
	h, sim, _, _ := newSharedTestHandler(t)
	consumer := taking(fakeBlueprintInCatalog("bp-wordpress", []map[string]interface{}{}, true, []string{"singleton"}).byKey["bp-wordpress@1.0.0"], "replicas")
	consumer.Raw["spec"].(map[string]interface{})["requires"] = []interface{}{
		map[string]interface{}{"capability": "object-storage", "contract": "v1", "alias": "objects"}, databaseRequire()}
	h.SetCatalogClient(newFakeCatalog(consumer, providerCatalogEntry("bp-object-bucket"), providerCatalogEntry("bp-object-bucket-managed")))
	body := `{"blueprint":"bp-wordpress","org":"acme","name":"wiki","topology":"singleton","backing":[{"capability":"object-storage","alias":"objects"}]}`
	req := httptest.NewRequest(http.MethodPost, "/catalyst/v1/apps/instances", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	newTestRouter(h).ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	bs := binding.SharedBindings([]*unstructured.Unstructured{sim.fileOf(t, "acme", "wiki")})
	paths := map[string]bool{}
	for _, b := range bs {
		paths[b.Path] = true
		if ok, err := binding.InPlace(context.Background(), sim, sharedSimFQDN, "acme", "object-bucket", b); err != nil || !ok {
			t.Errorf("%s does not stand in the regions' sections (%v)", b.Path, err)
		}
	}
	if len(bs) != 2 || len(paths) != 2 {
		t.Fatalf("wiki holds %+v, want the bucket of its files and the bucket of its database", bs)
	}
	b := orderedBackup(t, sim, "wiki")
	if p, _ := b["path"].(string); !strings.HasPrefix(p, "mounted/data/acme/backup/binding-backup/e") || b["backupOf"] != "shop-db" {
		t.Fatalf("the binding of the backup = %#v", b)
	}
}

// Where the cloud offers buckets the backup goes outside the cluster. A standing shared instance that is older than the
// binding of a backup would stop the Application: the order goes to the bucket in the cluster instead.
func TestTheOrderPassesAnInstanceThatIsTooOld(t *testing.T) {
	for _, tc := range []struct{ name, version, want string }{
		{"none stands yet", "", "bp-object-bucket-managed"},
		{"too old", "0.1.1", "bp-object-bucket"},
		{"new enough", "99.0.0", "bp-object-bucket-managed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(cloudprofile.ProviderEnv, "huawei")
			t.Setenv(cloudprofile.InstallationEnv, "")
			packs := binding.ProvidersDir
			binding.ProvidersDir = "../../../../../../infra/providers"
			t.Cleanup(func() { binding.ProvidersDir = packs })
			h, client, sim, base := backupFixture(t, true)
			if _, err := client.Resource(blueprintCRGVR()).Create(context.Background(), providerBlueprintCR("bp-object-bucket-managed", "cloud-native"), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			if tc.version != "" {
				hr := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: bp-object-bucket-managed\n  namespace: catalyst-infra\nspec:\n  chart:\n    spec:\n      version: " + tc.version + "\n"
				for _, r := range sharedSimRegions {
					sim.Put(compliance.FleetRepo, fleetFile(r, "object-bucket-managed", binding.InstanceFile), []byte(hr))
				}
			}
			if rec := intentRequest(h, http.MethodPost, base, installNamed("shop", nil), nil); rec.Code != http.StatusCreated {
				t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
			}
			b := orderedBackup(t, sim, "shop")
			if b["implementation"] != tc.want {
				t.Fatalf("the backup goes to %v, want %s", b["implementation"], tc.want)
			}
			if _, said := b["notice"]; said != (tc.want == "bp-object-bucket") {
				t.Errorf("a bucket inside the cluster says so, one outside does not: %v", b["notice"])
			}
		})
	}
}
