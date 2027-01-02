package inventory

import (
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/source"
)

// chartDir is the chart that installs the inventory controller and its CRDs.
const chartDir = "../../../../../../../platform/machine-operations/chart"

// crdSchema reads the openAPIV3Schema of a CRD file of the chart.
func crdSchema(t *testing.T, file string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(chartDir, "crds", file)) //nolint:gosec // a CRD file of this repository
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema map[string]any `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(b, &crd); err != nil {
		t.Fatalf("crds/%s does not parse: %v", file, err)
	}
	if len(crd.Spec.Versions) != 1 {
		t.Fatalf("crds/%s has %d versions, want 1", file, len(crd.Spec.Versions))
	}
	return crd.Spec.Versions[0].Schema.OpenAPIV3Schema
}

// at walks a schema down the properties of each name.
func at(t *testing.T, schema map[string]any, names ...string) map[string]any {
	t.Helper()
	cur := schema
	for _, n := range names {
		props, _ := cur["properties"].(map[string]any)
		next, ok := props[n].(map[string]any)
		if !ok {
			t.Fatalf("the schema has no property %v", names)
		}
		cur = next
	}
	return cur
}

// TestChartHypervisorSchema holds the CRDs to what the reconciler reads and
// writes: the enum is exactly the types SourceFor builds, spec.hypervisor
// requires its provider, and Machine status keeps the parent a sighting carries.
func TestChartHypervisorSchema(t *testing.T) {
	ms := crdSchema(t, "machinesources.yaml")
	enum := at(t, ms, "spec", "type")["enum"]
	want := []any{v1alpha1.SourceTypeNodes, v1alpha1.SourceTypeDeclared, v1alpha1.SourceTypeCloudAccount, v1alpha1.SourceTypeHypervisor}
	if !reflect.DeepEqual(enum, want) {
		t.Errorf("spec.type enum = %v, want %v", enum, want)
	}
	hv := at(t, ms, "spec", "hypervisor")
	if !reflect.DeepEqual(hv["required"], []any{"provider"}) {
		t.Errorf("spec.hypervisor requires %v, want [provider]", hv["required"])
	}
	if p := at(t, ms, "spec", "hypervisor", "provider"); p["type"] != "string" {
		t.Errorf("spec.hypervisor.provider is %v, want a string", p["type"])
	}
	var rules []string
	for _, r := range at(t, ms, "spec")["x-kubernetes-validations"].([]any) {
		rules = append(rules, r.(map[string]any)["rule"].(string))
	}
	for _, r := range []string{
		"self.type != 'hypervisor' || (has(self.hypervisor) && self.hypervisor.provider != '')",
		"self.type == 'hypervisor' || !has(self.hypervisor)",
	} {
		found := false
		for _, have := range rules {
			found = found || have == r
		}
		if !found {
			t.Errorf("spec has no rule %q; it has %q", r, rules)
		}
	}
	if p := at(t, crdSchema(t, "machines.yaml"), "status", "parent"); p["type"] != "string" {
		t.Errorf("Machine status.parent is %v, want a string", p["type"])
	}
}

// TestChartHypervisorFieldBounds holds spec.hypervisor.provider to the name of
// a SourceProvider (a DNS subdomain of at most 253 characters) and
// status.parent to the same bound.
func TestChartHypervisorFieldBounds(t *testing.T) {
	p := at(t, crdSchema(t, "machinesources.yaml"), "spec", "hypervisor", "provider")
	if p["minLength"] != float64(1) || p["maxLength"] != float64(253) {
		t.Errorf("spec.hypervisor.provider length %v..%v, want 1..253", p["minLength"], p["maxLength"])
	}
	pattern, _ := p["pattern"].(string)
	re, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("spec.hypervisor.provider pattern %q: %v", pattern, err)
	}
	for name, ok := range map[string]bool{
		"vcenter-a": true, "a": true, "vc.dc-1.example": true, "0vc": true,
		"": false, "VCenter": false, "-vc": false, "vc-": false, "vc.": false, "vc_a": false, "other/../x": false,
	} {
		if re.MatchString(name) != ok {
			t.Errorf("provider %q matches %v, want %v", name, !ok, ok)
		}
	}
	if q := at(t, crdSchema(t, "machines.yaml"), "status", "parent"); q["maxLength"] != float64(253) {
		t.Errorf("Machine status.parent maxLength %v, want 253", q["maxLength"])
	}
}

// TestChartInventoryMountsTheMigrationToken holds the inventory Deployment to
// the file the source hypervisor reads: a projected token of audience
// vm-migration, mounted read-only where source.MigrationTokenFile points, with
// or without the cloud-account source.
func TestChartInventoryMountsTheMigrationToken(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Fatalf("helm renders the chart whose Deployment the inventory runs in: %v", err)
	}
	// The chart's library is a dependency: built once, when charts/ holds none.
	if built, _ := filepath.Glob(filepath.Join(chartDir, "charts", "*.tgz")); len(built) == 0 {
		build := exec.Command("bash", "../../../../../../../scripts/helm-dep.sh", "build", chartDir) //nolint:gosec // the script of this repository
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("building the chart's dependencies: %v\n%s", err, out)
		}
	}
	cloudAccount := []string{"--set", "sources.cloudAccount.enabled=true", "--set", "provider.inventory=true",
		"--set", "sources.cloudAccount.provider=huawei", "--set", "sources.cloudAccount.cloudRegion=me-east-215-a",
		"--set", "sources.cloudAccount.credentialFile=credentials", "--set", "openbao.address=https://openbao.example"}
	for _, extra := range [][]string{nil, cloudAccount} {
		args := append([]string{"template", "mo", chartDir, "--namespace", "machine-ops", "--skip-tests",
			"--set", "enabled=true", "--set", "image=registry.example/catalyst-api:test",
			"--set", "runner.image=registry.example/machine-runner:test",
			"--set", "evidence.endpoint=https://objects.example", "--set", "evidence.region=example-1"}, extra...)
		// Only standard output is the render: helm writes its warnings (an
		// unreadable kubeconfig, say) to standard error.
		out, err := exec.Command(helm, args...).Output() //nolint:gosec // the chart of this repository
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				out = exit.Stderr
			}
			t.Fatalf("helm template %v: %v\n%s", extra, err, out)
		}
		var dep *appsv1.Deployment
		for _, part := range regexp.MustCompile(`(?m)^---\s*$`).Split(string(out), -1) {
			var d appsv1.Deployment
			if err := yaml.Unmarshal([]byte(part), &d); err != nil {
				t.Fatalf("the render does not parse: %v", err)
			}
			if d.Kind == "Deployment" && d.Name == "machine-controller-inventory" {
				dep = &d
			}
		}
		if dep == nil {
			t.Fatalf("%v: no Deployment machine-controller-inventory", extra)
		}
		var mount string
		for _, m := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
			if m.Name == "vm-migration-token" {
				if !m.ReadOnly {
					t.Errorf("%v: the token is mounted writable", extra)
				}
				mount = m.MountPath
			}
		}
		var audience, file string
		cloud := false
		for _, v := range dep.Spec.Template.Spec.Volumes {
			cloud = cloud || v.Name == "cloud-credential"
			if v.Name != "vm-migration-token" || v.Projected == nil || len(v.Projected.Sources) != 1 {
				continue
			}
			if tok := v.Projected.Sources[0].ServiceAccountToken; tok != nil {
				audience, file = tok.Audience, tok.Path
				if tok.ExpirationSeconds == nil || *tok.ExpirationSeconds != 3600 {
					t.Errorf("%v: the token expires after %v seconds, want 3600", extra, tok.ExpirationSeconds)
				}
			}
		}
		if audience != "vm-migration" || path.Join(mount, file) != source.MigrationTokenFile {
			t.Errorf("%v: the token is audience %q at %q, want vm-migration at %s",
				extra, audience, path.Join(mount, file), source.MigrationTokenFile)
		}
		if cloud != (extra != nil) {
			t.Errorf("%v: the cloud key is mounted: %v", extra, cloud)
		}
	}
}
