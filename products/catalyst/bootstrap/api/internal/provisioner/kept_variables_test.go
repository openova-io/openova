package provisioner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// keptDouble is a registered adapter that declares providers.KeptVariables,
// as the adapter of a cloud whose credentials come from the credential files
// does. "plain" (port_double_test.go) declares no optional capability.
type keptDouble struct{ portDouble }

func (keptDouble) RegionVariable() string { return "kept_region" }

func init() {
	providers.RegisterProvider("kept", keptDouble{portDouble{name: "kept"}})
}

// TestKeptVariables_DecidesByCapability: Destroy keeps the provision-time
// variables file of an adapter that declares KeptVariables, and reads the
// region from the variable that adapter names; an adapter without the
// capability, an unknown name and an empty name have their file written again.
func TestKeptVariables_DecidesByCapability(t *testing.T) {
	kept, ok := keptVariables(" KEPT ")
	if !ok || kept.RegionVariable() != "kept_region" {
		t.Fatalf("keptVariables(kept) = %v, %v; want the adapter and true", kept, ok)
	}
	for _, name := range []string{"plain", "no-such-cloud", ""} {
		if _, ok := keptVariables(name); ok {
			t.Errorf("keptVariables(%q) = true; want false: the file is written again", name)
		}
	}

	path := filepath.Join(t.TempDir(), "tofu.auto.tfvars.json")
	body := `{"kept_region":"eu-test-3","regions":[{"code":"zone-tag-a","role":"primary"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := addCloudRegionIfMissing(path, Request{Provider: "kept"}, kept.RegionVariable()); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	var vars struct {
		Regions []map[string]any `json:"regions"`
	}
	if err := json.Unmarshal(raw, &vars); err != nil {
		t.Fatal(err)
	}
	if len(vars.Regions) != 1 || !reflect.DeepEqual(vars.Regions[0]["cloud_region"], "eu-test-3") {
		t.Fatalf("regions = %v, want one entry with cloud_region eu-test-3 from the adapter's RegionVariable", vars.Regions)
	}
}
