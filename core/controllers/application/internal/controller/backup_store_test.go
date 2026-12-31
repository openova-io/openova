package controller

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
)

const backupNote = "the backup of database shop-db goes to a bucket inside this cluster"

// backupParameters are the parameters the install route records for a product
// whose Blueprint orders a bucket for the backup of its database shop-db.
func backupParameters(path string) map[string]interface{} {
	return map[string]interface{}{"bindings": map[string]interface{}{"backup": map[string]interface{}{
		"capability": "object-storage", "contract": "v1", "backupOf": "shop-db", "path": path, "notice": backupNote,
	}}}
}

const shopBackupPath = "mounted/data/acme/backup/binding-backup/e3"

func hotStandbyWith(params map[string]interface{}) *unstructured.Unstructured {
	app := hotStandbyApp("mgmt-A", "mgmt-B")
	app.Object["spec"].(map[string]interface{})["parameters"] = params
	return app
}

// The committed file of every region holds, beside the release, one
// ExternalSecret that writes the login of the bucket; the release names that
// Secret, takes the bucket and its address from it and holds none of the three.
func TestReconcile_BackupStoreRidesWithTheRelease(t *testing.T) {
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, hotStandbyWith(backupParameters(shopBackupPath)),
		makeMultiRegionEnv("acme-prod", "acme", "prod"), makeOrg("acme"),
		makeBlueprintNoTopology("bp-grafana", "1.0.6", "primary+standby"))
	reconcileFromCluster(t, r, "acme", "obs")

	for region, release := range map[string]string{testRegionA: "obs-mgmt-a", testRegionB: "obs-mgmt-b"} {
		var hr, es *unstructured.Unstructured
		for _, o := range regionFileObjs(t, fg, "acme", region, "obs") {
			switch o.GetKind() {
			case "HelmRelease":
				hr = o
			case "ExternalSecret":
				if es != nil {
					t.Fatalf("%s: a second ExternalSecret %s", region, o.GetName())
				}
				es = o
			}
		}
		if hr == nil || es == nil {
			t.Fatalf("%s: release %v, ExternalSecret %v; want both", region, hr != nil, es != nil)
		}
		secret := release + "-backup-store"
		backup, _, _ := unstructured.NestedMap(hr.Object, "spec", "values", "backup")
		if want := map[string]interface{}{"region": region, "objectStore": map[string]interface{}{"secretName": secret}}; !reflect.DeepEqual(backup, want) {
			t.Errorf("%s: values.backup = %v, want %v", region, backup, want)
		}
		from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
		if want := []interface{}{
			map[string]interface{}{"kind": "Secret", "name": secret, "valuesKey": "bucket", "targetPath": "backup.objectStore.bucket"},
			map[string]interface{}{"kind": "Secret", "name": secret, "valuesKey": "endpoint", "targetPath": "backup.objectStore.endpoint"},
		}; !reflect.DeepEqual(from, want) {
			t.Errorf("%s: valuesFrom = %v, want %v", region, from, want)
		}

		var want map[string]interface{}
		if err := yaml.Unmarshal([]byte(strings.ReplaceAll(`
refreshInterval: 1h
secretStoreRef: {kind: SecretStore, name: openbao-backup}
target:
  name: NAME
  creationPolicy: Owner
  template:
    engineVersion: v2
    metadata:
      labels: {reconcile.fluxcd.io/watch: Enabled, cnpg.io/reload: "true"}
      annotations: {secrets.openova.io/register-id: organization-database-backup-store}
data:
- {secretKey: s3-access-key, remoteRef: {key: acme/backup/binding-backup/e3, property: access-key-id}}
- {secretKey: s3-secret-key, remoteRef: {key: acme/backup/binding-backup/e3, property: secret-access-key}}
- {secretKey: s3-region, remoteRef: {key: acme/backup/binding-backup/e3, property: region}}
- {secretKey: bucket, remoteRef: {key: acme/backup/binding-backup/e3, property: bucket}}
- {secretKey: endpoint, remoteRef: {key: acme/backup/binding-backup/e3, property: endpoint}}
`, "NAME", secret)), &want); err != nil {
			t.Fatal(err)
		}
		if es.GetName() != secret || es.GetNamespace() != "acme" || !reflect.DeepEqual(es.Object["spec"], want) {
			t.Errorf("%s: ExternalSecret %s/%s:\n got %v\nwant %v", region, es.GetNamespace(), es.GetName(), es.Object["spec"], want)
		}
		if es.GetLabels()[topo.LabelRegion] != region {
			t.Errorf("%s: the ExternalSecret carries the region %q", region, es.GetLabels()[topo.LabelRegion])
		}
	}
}

// Without a backup the file of an Application is what it was: an installed one
// is not touched by the first pass of this controller.
func TestWithBackupStores_LeavesOtherReleasesByteForByte(t *testing.T) {
	file := []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {name: shop, namespace: acme}\n" +
		"spec: {values: {backup: {objectStore: {bucket: own}}, bindings: {objects: {path: mounted/data/acme/shared/binding-objects/e1}}}}\n")
	out, err := withBackupStores(map[string][]byte{"r-a": file})
	if err != nil || string(out["r-a"]) != string(file) {
		t.Fatalf("%v\n%s", err, out["r-a"])
	}
}

// An object store of the order's own never wins over the ordered bucket: an
// inline value beats valuesFrom, so any part of it that stayed would send the
// archive elsewhere. What else the order says of its backup stays.
func TestBackupStoreReplacesAnObjectStoreOfTheOrder(t *testing.T) {
	values := backupParameters(shopBackupPath)
	values["backup"] = map[string]interface{}{"schedule": "0 0 3 * * *", "objectStore": map[string]interface{}{
		"bucket": "own", "endpoint": "https://s3.example", "secretName": "own-login",
	}}
	hr := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": "shop", "namespace": "acme"},
		"spec":     map[string]interface{}{"values": values}}}
	if _, err := topo.BackupStore(hr, "r-a"); err != nil {
		t.Fatal(err)
	}
	got, _, _ := unstructured.NestedMap(hr.Object, "spec", "values", "backup")
	want := map[string]interface{}{"schedule": "0 0 3 * * *", "region": "r-a",
		"objectStore": map[string]interface{}{"secretName": "shop-backup-store"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("values.backup = %v, want %v", got, want)
	}
}

// What is not a path of this release's own backup, or a release that has no
// place for the Secret, stops the render: nothing is delivered half.
func TestBackupStoreRefuses(t *testing.T) {
	release := func(edit func(hr map[string]interface{})) *unstructured.Unstructured {
		hr := map[string]interface{}{"kind": "HelmRelease",
			"metadata": map[string]interface{}{"name": "shop", "namespace": "acme"},
			"spec":     map[string]interface{}{"values": backupParameters(shopBackupPath)}}
		if edit != nil {
			edit(hr)
		}
		return &unstructured.Unstructured{Object: hr}
	}
	spec := func(hr map[string]interface{}) map[string]interface{} { return hr["spec"].(map[string]interface{}) }
	path := func(p string) func(map[string]interface{}) {
		return func(hr map[string]interface{}) { spec(hr)["values"] = backupParameters(p) }
	}
	if es, err := topo.BackupStore(release(nil), "r-a"); err != nil || es == nil {
		t.Fatalf("the release as it is: %v, %v", es, err)
	}
	for name, c := range map[string]struct {
		edit func(map[string]interface{})
		want string
	}{
		"another Organization's path": {path("mounted/data/bravo/backup/binding-backup/e1"), "is not mounted/data/acme/backup"},
		"the tier the Pods read":      {path("mounted/data/acme/shared/binding-backup/e1"), "is not mounted/data/acme/backup"},
		"another alias":               {path("mounted/data/acme/backup/binding-other/e1"), "binding-backup/e<N>"},
		"a path that goes on":         {path(shopBackupPath + "/x"), "binding-backup/e<N>"},
		"no epoch yet":                {path("mounted/data/acme/backup/binding-backup/e{object-storage}"), "binding-backup/e<N>"},
		"two backups": {func(hr map[string]interface{}) {
			b := spec(hr)["values"].(map[string]interface{})["bindings"].(map[string]interface{})
			b["second"] = b["backup"]
		}, "both hold the backup"},
		"a virtual cluster": {func(hr map[string]interface{}) {
			spec(hr)["kubeConfig"] = map[string]interface{}{"secretRef": map[string]interface{}{"name": "x"}}
		}, "does not run in the namespace"},
	} {
		if _, err := topo.BackupStore(release(c.edit), "r-a"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// The status of the Application says where its backup lies when that is inside
// the cluster of the database.
func TestBackupNotice(t *testing.T) {
	if got := backupNotice(hotStandbyWith(backupParameters(shopBackupPath))); got != "; "+backupNote {
		t.Errorf("notice = %q", got)
	}
	if got := backupNotice(hotStandbyWith(sharedParameters())); got != "" {
		t.Errorf("notice without a backup = %q", got)
	}
}
