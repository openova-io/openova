package rings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestParse(t *testing.T) {
	for raw, want := range map[string][]string{
		"":                  nil,
		" [] ":              nil,
		`["ai"]`:            {"ai"},
		`["commerce","ai"]`: {"commerce", "ai"},
	} {
		got, err := Parse(raw)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("Parse(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for raw, want := range map[string]string{
		`ai`:                     "not a JSON list",
		`{"ai":true}`:            "not a JSON list",
		`null`:                   "not a JSON list",
		` null `:                 "not a JSON list",
		`["foundation"]`:         "is required",
		`["provider"]`:           "is required",
		`["nope"]`:               "not a ring of the kit",
		`[""]`:                   "not a ring of the kit",
		`["ai","commerce","ai"]`: "named twice",
	} {
		if _, err := Parse(raw); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) error = %v; want one naming %q", raw, err, want)
		}
	}
}

func TestEncode(t *testing.T) {
	for want, list := range map[string][]string{
		"[]":                {},
		`["ai","commerce"]`: {"commerce", "ai"},
	} {
		if got := Encode(list); got != want {
			t.Errorf("Encode(%v) = %s; want %s", list, got, want)
		}
	}
	if got := Encode(nil); got != "[]" {
		t.Errorf("Encode(nil) = %s; want []", got)
	}
	in := []string{"operations", "access"}
	Encode(in)
	if in[0] != "operations" {
		t.Errorf("Encode sorted its argument in place: %v", in)
	}
}

// TestPatchesForm holds the one form the disabled rings take: one delete patch
// on their HelmReleases, selected by a set-based selector on the kit's ring
// label, the rings sorted (SOV-153).
func TestPatchesForm(t *testing.T) {
	got := Patches([]string{"commerce", "ai"})
	want := []interface{}{
		map[string]interface{}{
			"target": map[string]interface{}{"kind": "HelmRelease", "labelSelector": "catalyst.openova.io/ring in (ai,commerce)"},
			"patch":  "$patch: delete\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: any\n",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Patches = %#v; want %#v", got, want)
	}
	if got := Patches(nil); len(got) != 0 {
		t.Errorf("Patches(nil) = %v; want none", got)
	}
	if got := Patches([]string{"access"})[0].(map[string]interface{})["target"].(map[string]interface{})["labelSelector"]; got != "catalyst.openova.io/ring in (access)" {
		t.Errorf("the selector of one ring = %q; want the set-based form", got)
	}
}

// TestApplyReplacesTheFormOfOnePatchPerRing: a Kustomization written before
// SOV-153 holds one delete patch per ring; Apply replaces all of them with the
// one set-based patch, in the place of the first.
func TestApplyReplacesTheFormOfOnePatchPerRing(t *testing.T) {
	legacy := func(r string) interface{} {
		return map[string]interface{}{"target": map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + "=" + r}, "patch": deletePatch}
	}
	other := map[string]interface{}{"target": map[string]interface{}{"kind": "Deployment"}, "patch": "x"}
	k := kustomization(legacy("ai"), other, legacy("commerce"))
	if err := Apply(k, []string{"commerce", "ai"}); err != nil {
		t.Fatal(err)
	}
	want := append(Patches([]string{"ai", "commerce"}), other)
	if got := k["spec"].(map[string]interface{})["patches"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("patches after Apply on the old form = %#v; want %#v", got, want)
	}
}

func kustomization(patches ...interface{}) map[string]interface{} {
	spec := map[string]interface{}{"path": "./kit", "prune": true}
	if patches != nil {
		spec["patches"] = patches
	}
	return map[string]interface{}{"kind": "Kustomization", "spec": spec}
}

func TestApply(t *testing.T) {
	other := map[string]interface{}{"target": map[string]interface{}{"kind": "Deployment"}, "patch": "x"}
	k := kustomization(other, Patches([]string{"operations"})[0])
	if err := Apply(k, []string{"commerce", "ai"}); err != nil {
		t.Fatal(err)
	}
	want := append([]interface{}{other}, Patches([]string{"ai", "commerce"})...)
	if got := k["spec"].(map[string]interface{})["patches"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("patches after Apply = %#v; want %#v", got, want)
	}

	k = kustomization(Patches([]string{"ai"})...)
	if err := Apply(k, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := k["spec"].(map[string]interface{})["patches"]; ok {
		t.Fatalf("spec.patches kept after every ring was switched on: %v", k)
	}

	k = kustomization(other)
	if err := Apply(k, nil); err != nil {
		t.Fatal(err)
	}
	if got := k["spec"].(map[string]interface{})["patches"]; !reflect.DeepEqual(got, []interface{}{other}) {
		t.Fatalf("a patch that is not a ring's was changed: %v", got)
	}

	// Patches that differ from the ring form in one part are not a ring's:
	// Apply keeps every one of them as it is.
	patch := func(target map[string]interface{}, body string) interface{} {
		return map[string]interface{}{"target": target, "patch": body}
	}
	near := []interface{}{
		patch(map[string]interface{}{"kind": "HelmRelease", "name": "bp-x"}, "keep"),
		patch(map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + "=access"}, "old"),
		patch(map[string]interface{}{"kind": "Deployment", "labelSelector": Label + "=access"}, deletePatch),
		patch(map[string]interface{}{"labelSelector": Label + "=access"}, deletePatch),
		patch(map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + "=access,app=x"}, deletePatch),
		patch(map[string]interface{}{"kind": "HelmRelease", "name": "bp-x", "labelSelector": Label + "=access"}, deletePatch),
		patch(map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + "=foundation"}, deletePatch),
		map[string]interface{}{"target": map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + "=access"}, "patch": deletePatch, "options": "x"},
		patch(map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + " in (access,foundation)"}, deletePatch),
		patch(map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + " in (access, ai)"}, deletePatch),
		patch(map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + " in (access,access)"}, deletePatch),
		patch(map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + " in ()"}, deletePatch),
		patch(map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + " in (access"}, deletePatch),
		patch(map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + " notin (access)"}, deletePatch),
		patch(map[string]interface{}{"kind": "HelmRelease", "labelSelector": Label + " in (access)"}, "old"),
	}
	k = kustomization(slices.Clone(near)...)
	if err := Apply(k, []string{"access"}); err != nil {
		t.Fatal(err)
	}
	want = append(slices.Clone(near), Patches([]string{"access"})...)
	if got := k["spec"].(map[string]interface{})["patches"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("patches near the ring form after Apply = %#v; want %#v", got, want)
	}

	// The ring patches keep their place, so applying the list a Kustomization
	// holds changes nothing, and a new list takes the place of the old.
	other2 := patch(map[string]interface{}{"kind": "Deployment", "name": "y"}, "y")
	k = kustomization(Patches([]string{"ai"})[0], other)
	if err := Apply(k, []string{"ai"}); err != nil {
		t.Fatal(err)
	}
	if got, want := k["spec"].(map[string]interface{})["patches"], []interface{}{Patches([]string{"ai"})[0], other}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the same list again moved the patches: %#v; want %#v", got, want)
	}
	k = kustomization(other, Patches([]string{"ai"})[0], other2, Patches([]string{"operations"})[0])
	if err := Apply(k, []string{"commerce", "access"}); err != nil {
		t.Fatal(err)
	}
	want = append(append([]interface{}{other}, Patches([]string{"access", "commerce"})...), other2)
	if got := k["spec"].(map[string]interface{})["patches"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("a new list: patches %#v; want %#v", got, want)
	}
}

func TestApplyRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		k    map[string]interface{}
		list []string
		want string
	}{
		"no spec":         {map[string]interface{}{"kind": "Kustomization"}, []string{"ai"}, "no spec"},
		"patches no list": {map[string]interface{}{"spec": map[string]interface{}{"patches": "x"}}, []string{"ai"}, "not a list"},
		"required ring":   {kustomization(), []string{"foundation"}, "is required"},
		"unknown ring":    {kustomization(), []string{"web"}, "not a ring"},
	} {
		before, _ := json.Marshal(tc.k)
		err := Apply(tc.k, tc.list)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Apply error = %v; want one naming %q", name, err, tc.want)
		}
		if after, _ := json.Marshal(tc.k); string(after) != string(before) {
			t.Errorf("%s: a refused Apply changed the object: %s -> %s", name, before, after)
		}
	}
}

// templateRingList is the expression of the shared control-plane template that
// lists the disabled rings; the first boot sorts them, as Patches does.
const templateRingList = `${join(",", sort(jsondecode(lookup(variables, "RINGS_DISABLED_JSON", "[]"))))}`

// TestTemplateRingPatch holds the delete patch the first boot writes on the
// kit (infra/providers/_shared/cloudinit-control-plane.tftpl) to the text
// Patches writes, the text the seed repository and the console commit: the
// list under /spec/patches, its ring list put in, equals Patches of the rings.
func TestTemplateRingPatch(t *testing.T) {
	b, err := os.ReadFile("../../../../../infra/providers/_shared/cloudinit-control-plane.tftpl")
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
	text := strings.Join(block, "\n") + "\n"
	if strings.Count(text, templateRingList) != 1 {
		t.Fatalf("the value under /spec/patches must name the rings once as %s:\n%s", templateRingList, text)
	}
	indent := len(block[0]) - len(strings.TrimLeft(block[0], " "))
	var dedented []string
	for _, l := range strings.Split(text, "\n") {
		if len(l) >= indent && strings.TrimSpace(l[:indent]) == "" {
			l = l[indent:]
		}
		dedented = append(dedented, l)
	}
	for _, disabled := range [][]string{{"access"}, {"commerce", "ai"}, {"operations", "ai", "observability", "security-scanning", "commerce", "access"}} {
		sorted := slices.Clone(disabled)
		sort.Strings(sorted)
		rendered := strings.ReplaceAll(strings.Join(dedented, "\n"), templateRingList, strings.Join(sorted, ","))
		var got []interface{}
		if err := yaml.Unmarshal([]byte(rendered), &got); err != nil {
			t.Fatalf("the value under /spec/patches is not YAML: %v\n%s", err, rendered)
		}
		if want := Patches(disabled); !reflect.DeepEqual(got, want) {
			t.Errorf("rings %v: the template writes %#v; Patches writes %#v", disabled, got, want)
		}
	}
}

// TestRingsMatchTheKit holds the ring list to the labels the kit's files
// carry: a ring added to or removed from the kit must be added or removed here.
func TestRingsMatchTheKit(t *testing.T) {
	files, err := filepath.Glob("../../../../../clusters/_template/bootstrap-kit/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no kit file found: %v", err)
	}
	label := regexp.MustCompile(`(?m)^\s*catalyst\.openova\.io/ring:\s*"?([a-z-]+)"?\s*$`)
	found := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range label.FindAllStringSubmatch(string(b), -1) {
			found[m[1]] = true
		}
	}
	var kit []string
	for r := range found {
		kit = append(kit, r)
	}
	sort.Strings(kit)
	all := append(slices.Clone(Required), Switchable...)
	sort.Strings(all)
	if !reflect.DeepEqual(kit, all) {
		t.Fatalf("the kit's rings are %v; this package knows %v", kit, all)
	}
}
