package bringup

import (
	"context"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The kit files that make the copies of the object storage's key pair.
const (
	storageManifest  = "../../../../../clusters/_template/bootstrap-secrets/object-storage.yaml"
	registrySlot     = "../../../../../clusters/_template/bootstrap-kit/19-harbor.yaml"
	backupSlot       = "../../../../../clusters/_template/bootstrap-kit/34-velero.yaml"
	providerManifest = "../../../../../clusters/_template/infrastructure/providers/base/provider-opentofu.yaml"
)

// TestStorageCopiesAreTheKits: the list names the copies the kit makes and no
// other. Every absent copy holds a revoke back, so a name the kit does not make
// would hold it back for ever, and one missing here would not be waited for.
func TestStorageCopiesAreTheKits(t *testing.T) {
	read := func(b []byte, err error) string {
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	manifest := read(os.ReadFile(storageManifest))
	var src struct {
		Metadata struct {
			Name        string            `json:"name"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := yaml.Unmarshal([]byte(manifest), &src); err != nil || src.Metadata.Name != storageName {
		t.Fatalf("%s: %q, %v", storageManifest, src.Metadata.Name, err)
	}
	want := []string{"harbor/harbor-objectstorage-credentials", "velero/velero-objectstorage-credentials"}
	for _, ns := range strings.Split(src.Metadata.Annotations["reflector.v1.k8s.emberstack.com/reflection-auto-namespaces"], ",") {
		want = append(want, strings.TrimSpace(ns)+"/"+storageName)
	}
	var got []string
	for _, c := range storageCopies {
		got = append(got, c.Namespace+"/"+c.Secret)
	}
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("the list names %q, the kit makes %q", got, want)
	}
	for file, body := range map[string]string{registrySlot: read(os.ReadFile(registrySlot)), backupSlot: read(os.ReadFile(backupSlot))} {
		ns, name := "harbor", "harbor-objectstorage-credentials"
		if file == backupSlot {
			ns, name = "velero", "velero-objectstorage-credentials"
		}
		if !strings.Contains(body, "\n  targetNamespace: "+ns+"\n") || !strings.Contains(body, "\n      credentialsSecretName: "+name+"\n") {
			t.Errorf("%s does not make the Secret %s/%s", file, ns, name)
		}
	}
	// The provider pod is rolled by the name of its copy. The kit key
	// STATE_BACKEND_SECRET names another Secret only where the platform's store is
	// the kit's own; the pack of a cloud never writes it.
	if !strings.Contains(read(os.ReadFile(providerManifest)), "\n        secret.reloader.stakater.com/reload: ${STATE_BACKEND_SECRET:="+storageName+"}\n") {
		t.Errorf("%s does not roll the provider pod with %s", providerManifest, storageName)
	}
}

// TestAnAbsentCopyIsNotOnTheNewKey: with every copy on the new key each consumer
// carries it; without one of them that consumer does not, and says why.
func TestAnAbsentCopyIsNotOnTheNewKey(t *testing.T) {
	ctx := context.Background()
	pair := map[string]string{StorageAccessKey: "new-ak", StorageSecretKey: "new-sk"}
	region := func() *fakeAPI {
		api := newAPI()
		api.secret(storageNamespace, storageName, map[string]string{"s3-access-key": "new-ak", "s3-secret-key": "new-sk"}, t0)
		for _, c := range storageCopies {
			data := map[string]string{c.Fields[StorageAccessKey]: "new-ak", c.Fields[StorageSecretKey]: "new-sk"}
			if c.INIKey != "" {
				data = map[string]string{c.INIKey: "[default]\n" + c.Fields[StorageAccessKey] + "=new-ak\n" + c.Fields[StorageSecretKey] + "=new-sk\n"}
			}
			api.secret(c.Namespace, c.Secret, data, t0)
		}
		return api
	}
	for _, c := range ObjectStorageConsumers([]Region{{Name: "a", API: region()}}) {
		if ok, err := c.Carries(ctx, Fingerprint(pair)); !ok || err != nil {
			t.Errorf("%s: %v, %v", c.Name(), ok, err)
		}
	}
	for i, gone := range storageCopies {
		api := region()
		id := gone.Namespace + "/" + gone.Secret
		delete(api.secrets, id)
		ok, err := ObjectStorageConsumers([]Region{{Name: "a", API: api}})[i+1].Carries(ctx, Fingerprint(pair))
		if ok || err == nil || !strings.Contains(err.Error(), id+" does not exist") {
			t.Errorf("without %s: carries %v, %v", id, ok, err)
		}
		// The namespace itself is absent: a region that never ran the slot of
		// a primaryOnly copy, and nothing else, is on no old key.
		api.gone = map[string]int{gone.Namespace: http.StatusNotFound}
		ok, err = ObjectStorageConsumers([]Region{{Name: "a", API: api}})[i+1].Carries(ctx, Fingerprint(pair))
		if ok != gone.primaryOnly || (err == nil) != gone.primaryOnly {
			t.Errorf("without namespace %s: carries %v, %v", gone.Namespace, ok, err)
		}
		// A refused read is no absence.
		api.gone[gone.Namespace] = http.StatusForbidden
		if ok, err = ObjectStorageConsumers([]Region{{Name: "a", API: api}})[i+1].Carries(ctx, Fingerprint(pair)); ok || err == nil {
			t.Errorf("namespace %s refused: carries %v, %v", gone.Namespace, ok, err)
		}
	}
}
