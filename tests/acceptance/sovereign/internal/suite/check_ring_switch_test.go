package suite

import (
	"encoding/json"
	"strings"
	"testing"
)

// ringSwitchVars is the ConfigMap list of flux-system with sovereign-variables
// holding RINGS_DISABLED_JSON = value, or no such key when value is "-". A
// ConfigMap listed before it holds the key with another value, so a check that
// read any ConfigMap but sovereign-variables would not pass.
func ringSwitchVars(value string) string {
	d := obj{"SOVEREIGN_FQDN": "t99.example.test"}
	if value != "-" {
		d["RINGS_DISABLED_JSON"] = value
	}
	return kubeList(obj{"metadata": kubeMeta("flux-system", "kit-defaults"), "data": obj{"RINGS_DISABLED_JSON": `["operations"]`}},
		obj{"metadata": obj{"namespace": "flux-system", "name": "sovereign-variables"}, "data": d})
}

const ringSwitchTestDelete = "$patch: delete\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: any\n"

// ringSwitchKitList is the Kustomization list of flux-system: bootstrap-kit
// with patches of its own, among them six near the form of a ring patch that
// name no ring (a delete patch of one named release, a target kind that is not
// HelmRelease, a selector of more than the ring, a set with a space, a set
// not closed, a set that excludes), and the ring patches given.
func ringSwitchKitList(rings ...obj) string {
	del := ringSwitchTestDelete
	patches := []obj{
		{"target": obj{"kind": "Deployment", "name": "other"}, "patch": "- op: add\n  path: /x\n  value: 1\n"},
		{"target": obj{"kind": "HelmRelease", "labelSelector": "catalyst.openova.io/ring=operations"}, "patch": "$patch: delete\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: bp-one\n"},
		{"target": obj{"kind": "Deployment", "labelSelector": "catalyst.openova.io/ring=operations"}, "patch": del},
		{"target": obj{"kind": "HelmRelease", "labelSelector": "catalyst.openova.io/ring=operations,app=x"}, "patch": del},
		{"target": obj{"kind": "HelmRelease", "labelSelector": "catalyst.openova.io/ring in (operations, access)"}, "patch": del},
		{"target": obj{"kind": "HelmRelease", "labelSelector": "catalyst.openova.io/ring in (operations"}, "patch": del},
		{"target": obj{"kind": "HelmRelease", "labelSelector": "catalyst.openova.io/ring notin (operations)"}, "patch": del},
	}
	patches = append(patches, rings...)
	return kubeList(obj{"metadata": kubeMeta("flux-system", "bootstrap-kit"), "spec": obj{"patches": patches}},
		obj{"metadata": kubeMeta("flux-system", "sovereign-root")})
}

// ringSwitchKits is ringSwitchKitList with the one delete patch rings.Patches
// writes since SOV-153 for the rings named, none when none is named.
func ringSwitchKits(rings ...string) string {
	if len(rings) == 0 {
		return ringSwitchKitList()
	}
	return ringSwitchKitList(obj{"target": obj{"kind": "HelmRelease", "labelSelector": "catalyst.openova.io/ring in (" + strings.Join(rings, ",") + ")"}, "patch": ringSwitchTestDelete})
}

// ringSwitchKitsPerRing is ringSwitchKitList with one delete patch per ring
// named, the form a kit written before SOV-153 holds.
func ringSwitchKitsPerRing(rings ...string) string {
	var patches []obj
	for _, r := range rings {
		patches = append(patches, obj{"target": obj{"kind": "HelmRelease", "labelSelector": "catalyst.openova.io/ring=" + r}, "patch": ringSwitchTestDelete})
	}
	return ringSwitchKitList(patches...)
}

// ringSwitchReleases is the HelmRelease list of every namespace: one release
// per ring named, labelled with it, and one without the label.
func ringSwitchReleases(rings ...string) string {
	items := []obj{{"metadata": kubeMeta("flux-system", "unlabelled")}}
	for _, r := range rings {
		meta := kubeMeta("flux-system", "bp-"+r)
		meta["labels"] = obj{"catalyst.openova.io/ring": r}
		items = append(items, obj{"metadata": meta})
	}
	return kubeList(items...)
}

func init() {
	scenario := func(change map[string]string) map[string]string {
		s := map[string]string{
			"* configmaps flux-system":                                 ringSwitchVars(`["commerce","ai"]`),
			"* kustomizations.kustomize.toolkit.fluxcd.io flux-system": ringSwitchKits("ai", "commerce"),
			"* helmreleases.helm.toolkit.fluxcd.io":                    ringSwitchReleases("foundation", "provider", "observability"),
		}
		for k, v := range change {
			s[k] = v
		}
		return s
	}
	fakeAnswers["ring-switch"] = scenario(nil)
	fakeAnswers["ring-switch-none-off"] = scenario(map[string]string{
		"* configmaps flux-system":                                 ringSwitchVars("[]"),
		"* kustomizations.kustomize.toolkit.fluxcd.io flux-system": ringSwitchKits()})
	fakeAnswers["ring-switch-per-ring"] = scenario(map[string]string{
		"* kustomizations.kustomize.toolkit.fluxcd.io flux-system": ringSwitchKitsPerRing("commerce", "ai")})
	fakeAnswers["ring-switch-no-key"] = scenario(map[string]string{"b configmaps flux-system": ringSwitchVars("-")})
	fakeAnswers["ring-switch-bad-key"] = scenario(map[string]string{"a configmaps flux-system": ringSwitchVars("commerce")})
	fakeAnswers["ring-switch-patch-missing"] = scenario(map[string]string{
		"b kustomizations.kustomize.toolkit.fluxcd.io flux-system": ringSwitchKits("ai")})
	fakeAnswers["ring-switch-patch-extra"] = scenario(map[string]string{
		"a kustomizations.kustomize.toolkit.fluxcd.io flux-system": ringSwitchKits("ai", "commerce", "operations")})
	fakeAnswers["ring-switch-no-kit"] = scenario(map[string]string{
		"a kustomizations.kustomize.toolkit.fluxcd.io flux-system": kubeList(obj{"metadata": kubeMeta("flux-system", "sovereign-root")})})
	fakeAnswers["ring-switch-still-running"] = scenario(map[string]string{
		"b helmreleases.helm.toolkit.fluxcd.io": ringSwitchReleases("foundation", "commerce")})
	fakeAnswers["ring-switch-kit-not-applied"] = scenario(map[string]string{
		"a helmreleases.helm.toolkit.fluxcd.io": kubeList(obj{"metadata": kubeMeta("flux-system", "unlabelled")})})
	fakeAnswers["ring-switch-not-served"] = scenario(map[string]string{"b helmreleases.helm.toolkit.fluxcd.io": fakeNotServed})
}

func TestRingSwitchCheck(t *testing.T) {
	if _, ok := registry[ringSwitchID]; !ok || ringSwitchID != "SOV-G18" {
		t.Fatalf("check %s is not registered", ringSwitchID)
	}
	for name, c := range map[string]struct {
		scenario string
		want     string // "" = PASS, else a part of the reason of the FAIL
	}{
		"the switched-off rings are patched out": {"ring-switch", ""},
		"no ring is switched off":                {"ring-switch-none-off", ""},
		"a kit of one patch per ring":            {"ring-switch-per-ring", ""},
		"the variables lack the key":             {"ring-switch-no-key", "region region-b: ConfigMap flux-system/sovereign-variables has no RINGS_DISABLED_JSON"},
		"the key is not a JSON list":             {"ring-switch-bad-key", `region region-a: RINGS_DISABLED_JSON of sovereign-variables is "commerce", not a JSON list of rings`},
		"a delete patch is missing":              {"ring-switch-patch-missing", "region region-b: the delete patches of bootstrap-kit name the rings [ai], RINGS_DISABLED_JSON names [ai commerce]"},
		"a ring is patched out that is on":       {"ring-switch-patch-extra", "the delete patches of bootstrap-kit name the rings [ai commerce operations]"},
		"the kit Kustomization is absent":        {"ring-switch-no-kit", "region region-a has no Kustomization flux-system/bootstrap-kit"},
		"a switched-off ring still runs":         {"ring-switch-still-running", "region region-b: HelmReleases of a ring switched off still exist: flux-system/bp-commerce (commerce)"},
		"the kit is not applied":                 {"ring-switch-kit-not-applied", "region region-a: no HelmRelease carries the label catalyst.openova.io/ring: the kit is not applied"},
		"a region does not serve HelmReleases":   {"ring-switch-not-served", `the server doesn't have a resource type "helmreleases.helm.toolkit.fluxcd.io"`},
	} {
		r := runCheck(t, c.scenario, ringSwitchCheck{}, &CheckContext{})
		got := r.run.Checks[0]
		switch {
		case c.want == "" && got.Status != Pass:
			t.Errorf("%s: want PASS, got %+v", name, got)
		case c.want != "" && (got.Status != Fail || !strings.Contains(got.Reason, c.want)):
			t.Errorf("%s: want FAIL with %q, got %+v", name, c.want, got)
		}
	}

	r := runCheck(t, "ring-switch", ringSwitchCheck{}, &CheckContext{})
	if len(r.run.Steps) != 2 || r.run.Steps[0].ID != "SOV-G18.1" || r.run.Steps[1].ID != "SOV-G18.2" {
		t.Fatalf("want the steps SOV-G18.1 and SOV-G18.2, got %+v", r.run.Steps)
	}
	b, err := json.Marshal(r.run.Steps[1].Evidence)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"disabled":["ai","commerce"]`, `"patched":["ai","commerce"]`, `"labelled":3`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("the evidence of SOV-G18.2 lacks %s: %s", want, b)
		}
	}
}
