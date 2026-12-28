package gitops

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// localRegistryRelease is the vCluster release of an Organization after the
// cutover, without the template's comments. The chart test perorg-registry-lint.sh of
// platform/self-sovereign-cutover gives this same file to the lint of the
// cutover's last step, so what the lint accepts is what Render writes.
const localRegistryRelease = "testdata/vcluster-local-registry.yaml"

// liveShapedInputs is an Organization as the controller hands it to Render
// before the cutover.
func liveShapedInputs() Inputs {
	return Inputs{
		Slug:                  "acme",
		DisplayName:           "ACME",
		Tier:                  "org",
		PlanSlug:              "m",
		SovereignFQDN:         "sovereign.example",
		HostCluster:           "sovereign.example",
		VClusterChartVersion:  "0.33.*",
		VClusterImageRegistry: defaultVClusterImageRegistry,

		OpenBaoListenerStage: "tls",
	}
}

func TestRender_LocalRegistryLeavesNoOriginHost(t *testing.T) {
	in := liveShapedInputs()
	in.VClusterImageRegistry = "registry.sovereign.example"
	out, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range out {
		if strings.Contains(string(body), defaultVClusterImageRegistry) {
			t.Errorf("%s names %s although the caller named the Sovereign's own registry", path, defaultVClusterImageRegistry)
		}
	}
	want, err := os.ReadFile(localRegistryRelease)
	if err != nil {
		t.Fatal(err)
	}
	var release map[string]any
	if err := yaml.Unmarshal(out["vcluster/vcluster.yaml"], &release); err != nil {
		t.Fatal(err)
	}
	got, err := yaml.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("vcluster/vcluster.yaml is not %s; write what is rendered into it:\n%s", localRegistryRelease, got)
	}
}

// TestRender_NoRegistryNamedIsTheOrigins: a Sovereign before its cutover pulls
// the vCluster images through the origin's proxies; its own registry holds
// none yet.
func TestRender_NoRegistryNamedIsTheOrigins(t *testing.T) {
	in := liveShapedInputs()
	in.VClusterImageRegistry = " "
	out, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}
	vcl := string(out["vcluster/vcluster.yaml"])
	for _, want := range []string{
		"registry: " + defaultVClusterImageRegistry,
		"image: " + defaultVClusterImageRegistry + "/proxy-dockerhub/coredns/coredns:1.11.3",
		"repository: proxy-ghcr/loft-sh/kubernetes",
		"repository: proxy-ghcr/loft-sh/vcluster-oss",
	} {
		if !strings.Contains(vcl, want) {
			t.Errorf("the release lacks %q:\n%s", want, vcl)
		}
	}
}
