// SOV-153: the first boot switches off the rings of RINGS_DISABLED_JSON with
// ONE delete patch on the kit whose target selects the HelmReleases by a
// set-based selector, catalyst.openova.io/ring in (<rings>). These tests take
// that patch from the shared control-plane template and run it through a real
// kustomize build (sigs.k8s.io/kustomize/api of this module's go.mod), the
// build the kit's Kustomization makes: the HelmReleases of the named rings go,
// every other object stays.
package bootstrapkit

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// rdpRingList is the template's expression for the disabled rings.
const rdpRingList = `${join(",", sort(jsondecode(lookup(variables, "RINGS_DISABLED_JSON", "[]"))))}`

// rdpObjects are the objects the build starts from: a HelmRelease per ring
// label, one with no label, and a ConfigMap labelled with a ring.
const rdpObjects = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: bp-cilium, namespace: flux-system, labels: {catalyst.openova.io/ring: foundation}}
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: bp-ai, namespace: flux-system, labels: {catalyst.openova.io/ring: ai}}
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: bp-commerce, namespace: flux-system, labels: {catalyst.openova.io/ring: commerce}}
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: bp-access, namespace: flux-system, labels: {catalyst.openova.io/ring: access}}
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: bp-plain, namespace: flux-system}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: ai-settings, namespace: flux-system, labels: {catalyst.openova.io/ring: ai}}
`

// rdpTemplatePatches returns the list the template adds under /spec/patches
// of the kit, its indent removed, with the ring list still to be put in.
func rdpTemplatePatches(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "providers", "_shared", "cloudinit-control-plane.tftpl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	start := slices.IndexFunc(lines, func(l string) bool { return strings.TrimSpace(l) == "path: /spec/patches" })
	if start < 0 || start+1 >= len(lines) || strings.TrimSpace(lines[start+1]) != "value:" {
		t.Fatal("the template has no add of /spec/patches followed by its value")
	}
	var block []string
	for _, l := range lines[start+2:] {
		if strings.HasPrefix(l, "%{") {
			break
		}
		block = append(block, l)
	}
	if len(block) == 0 {
		t.Fatal("the value under /spec/patches is empty")
	}
	indent := len(block[0]) - len(strings.TrimLeft(block[0], " "))
	for i, l := range block {
		if len(l) >= indent && strings.TrimSpace(l[:indent]) == "" {
			block[i] = l[indent:]
		}
	}
	text := strings.Join(block, "\n") + "\n"
	if strings.Count(text, rdpRingList) != 1 {
		t.Fatalf("the value under /spec/patches must name the rings once as %s:\n%s", rdpRingList, text)
	}
	return text
}

// rdpBuild runs kustomize over rdpObjects with the template's patches for
// the rings disabled and returns the kind/name of every object left.
func rdpBuild(t *testing.T, patches string, disabled []string) []string {
	t.Helper()
	sorted := slices.Clone(disabled)
	sort.Strings(sorted)
	fs := filesys.MakeFsInMemory()
	kustomization := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- objects.yaml\npatches:\n" +
		strings.ReplaceAll(patches, rdpRingList, strings.Join(sorted, ","))
	for name, text := range map[string]string{"/kit/kustomization.yaml": kustomization, "/kit/objects.yaml": rdpObjects} {
		if err := fs.WriteFile(name, []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	m, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(fs, "/kit")
	if err != nil {
		t.Fatalf("kustomize build of the kit with rings %v: %v\n%s", disabled, err, kustomization)
	}
	var left []string
	for _, r := range m.Resources() {
		left = append(left, r.GetKind()+"/"+r.GetName())
	}
	sort.Strings(left)
	return left
}

func TestRingDeletePatch_OnePatchRemovesTheDisabledRings(t *testing.T) {
	patches := rdpTemplatePatches(t)
	if n := strings.Count(patches, "$patch: delete"); n != 1 {
		t.Fatalf("the template writes %d delete patches on the kit; want one for every ring switched off", n)
	}
	for _, tc := range []struct {
		disabled []string
		want     []string
	}{
		{[]string{"commerce", "ai"}, []string{"ConfigMap/ai-settings", "HelmRelease/bp-access", "HelmRelease/bp-cilium", "HelmRelease/bp-plain"}},
		{[]string{"access"}, []string{"ConfigMap/ai-settings", "HelmRelease/bp-ai", "HelmRelease/bp-cilium", "HelmRelease/bp-commerce", "HelmRelease/bp-plain"}},
		{[]string{"operations", "ai", "observability", "security-scanning", "commerce", "access"}, []string{"ConfigMap/ai-settings", "HelmRelease/bp-cilium", "HelmRelease/bp-plain"}},
	} {
		if got := rdpBuild(t, patches, tc.disabled); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("rings %v switched off: the build leaves %v; want %v", tc.disabled, got, tc.want)
		}
	}
}
