package bootstrapkit

// The servers of the object store (slot 18) never share a node. The rule is the
// default of the vendored chart. A null over it in our chart's values takes it
// away: Helm 3 always, Helm 4, which the kit's Flux runs, as soon as the
// installer gives any value under `seaweedfs:`, and slot 18 gives some. A render
// with one Helm does not show what the other does, so this test needs a Helm 4:
// HELM4_BIN names it, and .github/workflows/test-bootstrap-kit.yaml installs it.

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// storeServersApart are the StatefulSets of a render whose Pods must not share
// a node with one of their own kind.
func storeServersApart(t *testing.T, helmBin string, values map[string]any) []string {
	t.Helper()
	b, err := yaml.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(repoRoot(t), filepath.FromSlash(sdChart))
	out, err := exec.Command(helmBin, "template", "seaweedfs", chart, "--namespace", "seaweedfs", "-f", f).Output() //nolint:gosec // HELM4_BIN, arguments fixed by the test
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	docs, err := ppDocs(out)
	if err != nil {
		t.Fatal(err)
	}
	apart := []string{}
	for _, d := range docs {
		if d["kind"] != "StatefulSet" {
			continue
		}
		own, _ := ppGet(d, "spec", "template", "metadata", "labels").(map[string]any)
		rules, _ := ppGet(d, "spec", "template", "spec", "affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution").([]any)
		for _, r := range rules {
			rule, _ := r.(map[string]any)
			want, _ := ppGet(rule, "labelSelector", "matchLabels").(map[string]any)
			matches := len(want) > 0 && rule["topologyKey"] == "kubernetes.io/hostname"
			for k, v := range want {
				matches = matches && own[k] == v
			}
			if matches {
				name, _ := ppGet(d, "metadata", "name").(string)
				apart = append(apart, name)
				break
			}
		}
	}
	return apart
}

func TestStoreServers_NeverTwoOnOneNodeWithTheHelmOfFlux(t *testing.T) {
	helm4 := os.Getenv("HELM4_BIN")
	if helm4 == "" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal("HELM4_BIN is not set: the round must render slot 18 with the Helm of the kit's Flux")
		}
		t.Skip("NOT RUN: HELM4_BIN names no Helm 4, and Helm 3 cannot show this fault")
	}
	version, err := exec.Command(helm4, "version", "--template", "{{.Version}}").Output() //nolint:gosec // HELM4_BIN
	if err != nil || !strings.HasPrefix(string(version), "v4.") {
		t.Fatalf("HELM4_BIN is not a Helm 4: %q, %v", version, err)
	}
	ftbChartDeps(t, sdHelm(t), filepath.Join(repoRoot(t), filepath.FromSlash(sdChart)))

	want := []string{"seaweedfs-filer", "seaweedfs-master", "seaweedfs-volume"}
	for name, keys := range map[string]map[string]string{
		"the slot's defaults":            {},
		"a pack's own number of servers": {volumeServersKey: "1", volumesPerServerKey: "30"},
	} {
		keys["CLOUD_STORAGE_DRIVER"] = "csi.example.test"
		values := sdSlotValues(t, keys)
		if got := storeServersApart(t, helm4, values); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: with the values of slot 18 and Helm %s the rule \"never two on one node\" stands on %v, want %v: %s/values.yaml may write no null over it", name, version, got, want, sdChart)
		}
		// The login a pack may name reaches the chart as one more value.
		store, _ := values["seaweedfs"].(map[string]any)
		store["s3"] = map[string]any{"credentials": map[string]any{"admin": map[string]any{"accessKey": "a", "secretKey": "b"}}}
		if got := storeServersApart(t, helm4, values); !reflect.DeepEqual(got, want) {
			t.Errorf("%s, with a login: the rule stands on %v, want %v", name, got, want)
		}
		// The render can see the fault: a null takes the rule away.
		store["volume"].(map[string]any)["affinity"] = nil
		if got := storeServersApart(t, helm4, values); !reflect.DeepEqual(got, want[:2]) {
			t.Errorf("%s: with a null over the volume servers' rule it stands on %v, want %v: this test cannot show the fault it was written for", name, got, want[:2])
		}
	}
}
