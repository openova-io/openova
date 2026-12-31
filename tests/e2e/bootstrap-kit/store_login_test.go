package bootstrapkit

// The login of the object store (slot 18). Where a pack has no store of its
// cloud, the Secret object-storage points every reader at this one, so the
// store must hold the login of that Secret and the bucket it names: with a key
// of its own it answers each of them "InvalidAccessKeyId". Where the cloud
// brings the store, this one must not take the cloud's key.

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"gopkg.in/yaml.v3"
)

const storeLoginKey = "SEAWEEDFS_LOGIN_SECRET"

// slotStoreLogin are the entries of spec.valuesFrom of slot 18.
func slotStoreLogin(t *testing.T, tree fstest.MapFS) []any {
	t.Helper()
	docs, err := ppReadDocs(tree, sdSlot)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if stID(d) == "HelmRelease flux-system/bp-seaweedfs" {
			list, _ := ppGet(d, "spec", "valuesFrom").([]any)
			return list
		}
	}
	t.Fatal("slot 18 has no release bp-seaweedfs")
	return nil
}

func TestStoreLogin_TheStoreTakesTheLoginOfItsReaders(t *testing.T) {
	tree := ppRead(t)
	entry := func(key, path string) any {
		return map[string]any{"kind": "Secret", "name": "${" + storeLoginKey + ":=seaweedfs-login}",
			"valuesKey": key, "targetPath": path, "optional": true}
	}
	want := []any{
		entry("s3-access-key", "seaweedfs.s3.credentials.admin.accessKey"),
		entry("s3-secret-key", "seaweedfs.s3.credentials.admin.secretKey"),
		entry("s3-bucket", "seaweedfs.s3.createBuckets[0].name"),
	}
	if got := slotStoreLogin(t, tree); !reflect.DeepEqual(got, want) {
		t.Errorf("slot 18 reads\n%v\nwant\n%v", got, want)
	}

	// The keys are the ones the platform writes, in the Secret the module of a
	// pack without a store names.
	docs, err := ppReadDocs(tree, "clusters/_template/bootstrap-secrets/object-storage.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || stID(docs[0]) != "Secret flux-system/object-storage" {
		t.Fatalf("the platform's Secret of the object store is not flux-system/object-storage")
	}
	for _, key := range []string{"s3-access-key", "s3-secret-key", "s3-bucket"} {
		if ppGet(docs[0], "data", key) == nil {
			t.Errorf("the Secret object-storage has no key %s", key)
		}
	}

	// No pack names the Secret as long as the store has no key per purpose
	// (slot 18).
	for _, name := range stPacks(tree) {
		if v, set := porRead(t, name).data[storeLoginKey]; set {
			t.Errorf("%s: the overlay sets %s to %q", name, storeLoginKey, v)
		}
		module, err := filepath.Glob(filepath.Join(repoRoot(t), "infra", "providers", name, "*.tf"))
		if err != nil || len(module) == 0 {
			t.Fatalf("%s: module files %v, %v", name, module, err)
		}
		for _, file := range module {
			b, err := os.ReadFile(file) //nolint:gosec // a file of this repository
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(string(b), "\n") {
				if code, _, _ := strings.Cut(line, "#"); strings.Contains(code, storeLoginKey) {
					t.Errorf("%s writes %s: %s", file, storeLoginKey, strings.TrimSpace(line))
				}
			}
		}
	}
}

// The rendered store with a login given holds that login, once, and a Job that
// makes the bucket; without one it makes its own key and no Job.
func TestStoreLogin_RenderedStoreHoldsTheLogin(t *testing.T) {
	helmBin := sdHelm(t)
	chart := filepath.Join(repoRoot(t), filepath.FromSlash(sdChart))
	ftbChartDeps(t, helmBin, chart)
	render := func(login map[string]any) string {
		values := sdSlotValues(t, map[string]string{"CLOUD_STORAGE_DRIVER": "csi.example.test"})
		if login != nil {
			values["seaweedfs"] = map[string]any{"s3": login}
		}
		b, err := yaml.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(f, b, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(helmBin, "template", "seaweedfs", chart, "--namespace", "seaweedfs", "-f", f).CombinedOutput() //nolint:gosec // helm on PATH or HELM_BIN, arguments fixed by the test
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, out)
		}
		return string(out)
	}

	const access, secret, bucket = "the-access-key", "the-secret-key", "the-bucket"
	given := render(map[string]any{
		"credentials":   map[string]any{"admin": map[string]any{"accessKey": access, "secretKey": secret}},
		"createBuckets": []any{map[string]any{"name": bucket}},
	})
	for _, want := range []string{
		"admin_access_key_id: " + access + "\n", "admin_secret_access_key: " + secret + "\n",
		`"credentials":[{"accessKey":"` + access + `","secretKey":"` + secret + `"}],"actions":["Admin","Read","Write"]`,
		"s3.bucket.create --name " + bucket, "name: \"seaweedfs-bucket-hook\"", "memory: 256Mi",
	} {
		if !strings.Contains(given, want) {
			t.Errorf("the store with a login given does not hold %q", want)
		}
	}
	if own := render(nil); strings.Contains(own, "bucket-hook") || !strings.Contains(own, "admin_access_key_id: ") {
		t.Error("the store without a login makes a bucket, or no key of its own")
	}
}
