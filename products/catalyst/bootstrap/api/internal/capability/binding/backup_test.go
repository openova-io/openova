package binding

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
)

func backupOf(database, implementation string) *Resolved {
	return &Resolved{
		Requirement:    capability.Requirement{Capability: "object-storage", Contract: "v1", Alias: "backup", BackupOf: database},
		Implementation: capability.Implementation{Blueprint: "bp-bucket", Implementation: implementation},
	}
}

// TestBackupElement: the bucket of a database's backup is ordered for that database, its binding lies in the tier no
// Pod reads, the Application gets no mount path for it, and a bucket inside the cluster is said to be one.
func TestBackupElement(t *testing.T) {
	const path = "mounted/data/acme/backup/binding-backup/e{object-storage}"
	entry := ContextEntry(backupOf("shop-db", "cloud-native"), "bp-shop", "shop", "acme", "ObjectBucket")
	if got := entry["binding"]; !reflect.DeepEqual(got, map[string]interface{}{"path": path}) {
		t.Errorf("the Context's binding = %v, want %s", got, path)
	}
	if got := entry["consumer"].(map[string]interface{})["database"]; got != "shop-db" {
		t.Errorf("consumer.database = %v", got)
	}

	want := map[string]interface{}{"capability": "object-storage", "contract": "v1", "path": path, "backupOf": "shop-db"}
	outside := map[string]interface{}{}
	Add(outside, backupOf("shop-db", "cloud-native"), "acme")
	if !reflect.DeepEqual(outside["backup"], want) {
		t.Errorf("a bucket of the cloud: %v, want %v", outside["backup"], want)
	}
	inside := map[string]interface{}{}
	Add(inside, backupOf("shop-db", "in-cluster"), "acme")
	b := inside["backup"].(map[string]interface{})
	if n, _ := b["notice"].(string); !strings.Contains(n, "shop-db") || !strings.Contains(n, "inside this cluster") {
		t.Errorf("a bucket inside the cluster: notice %q", n)
	}

	r := backupOf("", "in-cluster")
	Add(inside, r, "acme")
	b = inside["backup"].(map[string]interface{})
	if b["path"] != "mounted/data/acme/shared/binding-backup/e{object-storage}" || b["mountPath"] == nil || b["notice"] != nil {
		t.Errorf("a bucket of the Application's own: %v", b)
	}
}

// TestBackupImplementation: a backup nobody chose a bucket for goes outside the cluster where one is offered, unless
// the sovereign-admin fixed the choice.
func TestBackupImplementation(t *testing.T) {
	in := capability.Implementation{Blueprint: "bp-object-bucket", Implementation: "in-cluster"}
	out := capability.Implementation{Blueprint: "bp-object-bucket-managed", Implementation: "cloud-native"}
	for _, tc := range []struct {
		offered []capability.Implementation
		choice  string
		want    string
	}{
		{[]capability.Implementation{in, out}, "allowed", out.Blueprint},
		{[]capability.Implementation{in}, "allowed", ""},
		{[]capability.Implementation{in, out}, "fixed", ""},
	} {
		if got := backupImplementation(capability.Offer{Offered: tc.offered, OrganizationChoice: tc.choice}); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc, got, tc.want)
		}
	}
}

// TestProjectBackupNeedsAnUpdatedInstance: the shared instance of the managed bucket is written once and stays on its
// chart. One whose chart refuses a backup gets every Context but the backup's, which is answered with the reason, so
// no other consumer waits; once the instance is updated the backup's Context is placed.
func TestProjectBackupNeedsAnUpdatedInstance(t *testing.T) {
	w := newSharedTest(t)
	ps := []capability.Placement{managed}
	at := func(version string, apps ...*unstructured.Unstructured) error {
		_, err := Project(context.Background(), w, sharedFQDN, "acme", ps, map[string]string{managed.Blueprint: version}, Fixed(apps), sharedAuthor)
		return err
	}
	site := sharedApp("site", "objects", managed.Blueprint, "e1")
	wiki := sharedApp("wiki", "objects", managed.Blueprint, "e2")
	shop := withContext("shop", "backup", managed.Blueprint, func(c map[string]interface{}) {
		c["binding"] = map[string]interface{}{"path": "mounted/data/acme/backup/binding-backup/e3"}
		c["consumer"] = map[string]interface{}{"namespace": "acme", "database": "shop-db"}
	})
	if err := at("0.1.1", site); err != nil {
		t.Fatal(err)
	}
	err := at("9.0.0", site, shop, wiki)
	if left := leftOf(t, err); !reflect.DeepEqual(left, []string{"shop"}) {
		t.Fatalf("left out %v, want shop alone", left)
	}
	// The reason, in the answer to the order and in what the catalogue shows of it afterwards.
	const reason = "runs a chart that writes no binding of a database's backup; update it first"
	if !strings.Contains(err.Error(), managed.SharedInstance+" "+reason) {
		t.Errorf("the answer to the order does not say why the backup is left out: %v", err)
	}
	bs, _ := Trusted("acme", SharedBindings([]*unstructured.Unstructured{site, shop, wiki}))
	shown, err := LeftOut(context.Background(), w, sharedFQDN, "acme", managed, bs)
	if err != nil || len(shown) != 1 || shown[0].Application != "shop" || shown[0].Reason != "the shared "+managed.SharedInstance+" "+reason {
		t.Errorf("LeftOut %+v %v; want shop's backup alone, with the reason", shown, err)
	}
	if !inPlace(t, w, managed.Module, site) || !inPlace(t, w, managed.Module, wiki) || inPlace(t, w, managed.Module, shop) {
		t.Fatal("the older instance does not hold exactly the two Contexts it can write")
	}

	w = newSharedTest(t)
	if err := at("0.1.2", site, shop); err != nil {
		t.Fatal(err)
	}
	if !inPlace(t, w, managed.Module, site) || !inPlace(t, w, managed.Module, shop) {
		t.Fatal("an instance of the new chart does not hold the backup's Context")
	}
	if shown, err := LeftOut(context.Background(), w, sharedFQDN, "acme", managed, bs); err != nil || len(shown) != 0 {
		t.Errorf("LeftOut %+v %v of an instance of the new chart; want none", shown, err)
	}
}
