package tfvarsgolden

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// httpsName is an address that a node can check: https and a DNS name, no IP
// address, no port, no path.
var httpsName = regexp.MustCompile(`^https://([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)

// TestParentRegistry_SameCheckedNameInEveryProject (SEC-646): an installation
// reads the images and charts of its parent by the same https names, whichever
// project, installation and region of the cloud it stands in; the variables
// document, from which the module writes the first-boot files, holds no address
// that exists only in one network of the cloud. The module's half is
// infra/providers/huawei/tests/parent_registry.tftest.hcl.
func TestParentRegistry_SameCheckedNameInEveryProject(t *testing.T) {
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "CATALYST_") {
			t.Setenv(name, "")
		}
	}
	other := strings.NewReplacer("golden-installation", "other-installation", "golden-cloud.example.test", "other-cloud.example.test",
		"region-1", "region-9", "192.0.2.", "198.51.100.").Replace(goldenInstallation)
	wire := func(docs ...string) {
		provisioner.WireInstallations(func(context.Context) ([][]byte, error) {
			var out [][]byte
			for _, d := range docs {
				out = append(out, []byte(d))
			}
			return out, nil
		})
	}
	wire(goldenInstallation, other)
	t.Cleanup(func() { wire(goldenInstallation) })

	elsewhere := goldenRequestHuawei()
	elsewhere.Installation = "other-installation"
	elsewhere.Credentials = map[string]string{"access_key": "test-other-access-key", "secret_key": "test-other-secret-key", "project_id": "test-other-project", "region": "region-9"}
	elsewhere.ObjectStorageRegion = "region-9"

	addresses := map[string]map[string]string{}
	for name, req := range map[string]provisioner.Request{"the parent's own project": goldenRequestHuawei(), "another project": elsewhere} {
		dir := t.TempDir()
		if err := provisioner.WriteTfvars(context.Background(), dir, req); err != nil {
			t.Fatalf("%s: WriteTfvars: %v", name, err)
		}
		raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "tofu.auto.tfvars.json")))
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			Project   string            `json:"huawei_project_id"`
			Variables map[string]string `json:"variables"`
		}
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatal(err)
		}
		if file.Project != req.Credentials["project_id"] {
			t.Fatalf("%s: the variables name project %q", name, file.Project)
		}
		got := map[string]string{}
		if err := json.Unmarshal([]byte(file.Variables["ORIGIN_PROXY_ENDPOINTS_JSON"]), &got); err != nil || len(got) == 0 {
			t.Fatalf("%s: ORIGIN_PROXY_ENDPOINTS_JSON = %q (%v)", name, file.Variables["ORIGIN_PROXY_ENDPOINTS_JSON"], err)
		}
		got["ORIGIN_REGISTRY_HOST"] = file.Variables["ORIGIN_REGISTRY_SCHEME"] + "://" + file.Variables["ORIGIN_REGISTRY_HOST"]
		for proxy, address := range got {
			if !httpsName.MatchString(address) {
				t.Errorf("%s: %s is read at %q, want https and a name", name, proxy, address)
			}
		}
		addresses[name] = got
	}
	for proxy, address := range addresses["the parent's own project"] {
		if there := addresses["another project"][proxy]; there != address {
			t.Errorf("%s is read at %q in the parent's own project and at %q in another", proxy, address, there)
		}
	}
	for provider, address := range provisioner.OriginRegistryByProvider {
		if !httpsName.MatchString(address) {
			t.Errorf("the adapter %s names the parent's registry %q, want https and a name", provider, address)
		}
	}
}
