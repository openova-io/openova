package bootstrapkit

// Every HelmRelease of the kit is one that the API server of every supported
// Sovereign accepts.
//
// A new Sovereign carries the HelmRelease definition of the Flux release that
// bp-flux installs (platform/flux/chart, the same release as cloud-init's). A
// Sovereign installed on Flux 2.4.0 keeps that release's definition until a
// person has moved it (docs/RUNBOOKS.md section 2.7.1); the kit does not move
// it. Flux applies the kit as one Kustomization with a server-side apply, which
// refuses an object with a field its definition does not know, and one refused
// object holds back the whole kit. So a HelmRelease of the kit has no field its
// definition does not declare, no value of another type, outside an enum or
// against a pattern, and lacks no required field. The slots in hrdNeedsNewerFlux
// are the only ones that the definition of Flux 2.4.0 refuses: because of them
// a Sovereign on that Flux takes no kit of this tree before it has moved.

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const hrdOlder = "testdata/helmrelease-definition-flux-2.4.0.yaml"

// hrdNeedsNewerFlux are the slots with a field that Flux 2.4.0 does not declare,
// and exactly the refusals of each, a list index left out. docs/RUNBOOKS.md
// section 2.7.1 names the same slots and fields; the two change together.
var hrdNeedsNewerFlux = map[string][]string{
	"16-cnpg.yaml":                  {"spec.healthCheckExprs: field not declared in schema"},
	"16a-bp-postgres-shared.yaml":   {"spec.healthCheckExprs: field not declared in schema"},
	"16c-bp-postgres-shared-b.yaml": {"spec.healthCheckExprs: field not declared in schema"},
	"16d-bp-postgres-shared-c.yaml": {"spec.healthCheckExprs: field not declared in schema"},
	"19-harbor.yaml":                {"spec.upgrade.strategy: field not declared in schema"},
	"27-kyverno.yaml": {
		"spec.install.strategy: field not declared in schema",
		"spec.upgrade.strategy: field not declared in schema",
	},
	"81-bp-model-gateway.yaml": {"spec.dependsOn[].readyExpr: field not declared in schema"},
}

var hrdIndex = regexp.MustCompile(`\[\d+\]`)

// hrdSpec returns the schema of spec in version v2 of a HelmRelease definition.
func hrdSpec(crd map[string]any) (map[string]any, error) {
	versions, _ := ftbDig(crd, "spec", "versions").([]any)
	for _, v := range versions {
		if ftbDig(v, "name") != "v2" || ftbDig(v, "served") != true {
			continue
		}
		if s, ok := ftbDig(v, "schema", "openAPIV3Schema", "properties", "spec").(map[string]any); ok {
			return s, nil
		}
	}
	return nil, fmt.Errorf("the definition serves no version v2 with a schema of spec")
}

// hrdOlderSpec is the definition of Flux 2.4.0.
func hrdOlderSpec(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(hrdOlder)
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]any
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatalf("%s: %v", hrdOlder, err)
	}
	s, err := hrdSpec(crd)
	if err != nil {
		t.Fatalf("%s: %v", hrdOlder, err)
	}
	return s
}

// hrdInstalledSpec is the definition the kit itself installs: the one in the
// render of bp-flux.
func hrdInstalledSpec(t *testing.T) map[string]any {
	t.Helper()
	docs, out, err := drHelm(t, "platform/flux/chart")
	if err != nil {
		t.Fatalf("render bp-flux: %v\n%s", err, out)
	}
	for _, d := range docs {
		if d["kind"] == "CustomResourceDefinition" && ftbDig(d, "metadata", "name") == "helmreleases.helm.toolkit.fluxcd.io" {
			s, err := hrdSpec(d)
			if err != nil {
				t.Fatalf("bp-flux: %v", err)
			}
			return s
		}
	}
	t.Fatal("the render of bp-flux holds no HelmRelease definition")
	return nil
}

// hrdRefusals lists what the API server refuses in v under the schema s.
func hrdRefusals(at string, s map[string]any, v any) []string {
	if s["x-kubernetes-preserve-unknown-fields"] == true && s["properties"] == nil {
		return nil
	}
	if v == nil {
		return nil // the API server drops a null
	}
	var out []string
	if enum, ok := s["enum"].([]any); ok && !slices.Contains(enum, v) {
		out = append(out, fmt.Sprintf("%s: %v is none of %v", at, v, enum))
	}
	is := false
	switch s["type"] {
	case "object":
		var m map[string]any
		if m, is = v.(map[string]any); is {
			out = append(out, hrdObject(at, s, m)...)
		}
	case "array":
		var l []any
		if l, is = v.([]any); is {
			items, _ := s["items"].(map[string]any)
			for i, e := range l {
				out = append(out, hrdRefusals(fmt.Sprintf("%s[%d]", at, i), items, e)...)
			}
		}
	case "string":
		var text string
		if text, is = v.(string); is {
			if p, ok := s["pattern"].(string); ok && !regexp.MustCompile(p).MatchString(text) {
				out = append(out, fmt.Sprintf("%s: %q does not match %s", at, text, p))
			}
		}
	case "boolean":
		_, is = v.(bool)
	case "integer":
		f, float := v.(float64)
		_, whole := v.(int)
		is = whole || float && f == math.Trunc(f)
	default:
		return append(out, fmt.Sprintf("%s: the schema has type %v, which this test does not know", at, s["type"]))
	}
	if !is {
		out = append(out, fmt.Sprintf("%s: %v is not of type %v", at, v, s["type"]))
	}
	return out
}

func hrdObject(at string, s, m map[string]any) []string {
	var out []string
	required, _ := s["required"].([]any)
	for _, r := range required {
		if _, ok := m[r.(string)]; !ok {
			out = append(out, fmt.Sprintf("%s.%s: required and missing", at, r))
		}
	}
	properties, _ := s["properties"].(map[string]any)
	additional, _ := s["additionalProperties"].(map[string]any)
	for k, v := range m {
		if p, ok := properties[k].(map[string]any); ok {
			out = append(out, hrdRefusals(at+"."+k, p, v)...)
		} else if additional != nil {
			out = append(out, hrdRefusals(at+"."+k, additional, v)...)
		} else if s["x-kubernetes-preserve-unknown-fields"] != true {
			out = append(out, fmt.Sprintf("%s.%s: field not declared in schema", at, k))
		}
	}
	slices.Sort(out)
	return out
}

// hrdKit reads the spec of every HelmRelease of the kit, by slot file and name,
// with the kit's variables substituted.
func hrdKit(t *testing.T) map[string]map[string]any {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(repoRoot(t), "clusters", "_template", "bootstrap-kit", "*.yaml"))
	out := map[string]map[string]any{}
	for _, f := range files {
		raw, err := os.ReadFile(f) //nolint:gosec // a slot file of this repository
		if err != nil {
			t.Fatal(err)
		}
		docs, err := ppDocs([]byte(ftbSubstitute(string(raw))))
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, d := range docs {
			if d["kind"] != "HelmRelease" {
				continue
			}
			spec, _ := d["spec"].(map[string]any)
			out[fmt.Sprintf("%s %v", filepath.Base(f), ftbDig(d, "metadata", "name"))] = spec
		}
	}
	if len(out) < 50 {
		t.Fatalf("the kit has %d HelmReleases; expected more than 50: the reader is broken", len(out))
	}
	for _, slot := range []string{"52-bp-guacamole.yaml bp-guacamole", "63-bp-object-bucket.yaml bp-object-bucket"} {
		if out[slot] == nil {
			t.Fatalf("%s is not among the HelmReleases read", slot)
		}
	}
	return out
}

// hrdJudge asks that the definition refuses exactly the known fields of the
// known slots and nothing else.
func hrdJudge(t *testing.T, schema map[string]any, known map[string][]string) {
	t.Helper()
	met := map[string]bool{}
	for name, spec := range hrdKit(t) {
		slot, _, _ := strings.Cut(name, " ")
		for _, r := range hrdRefusals("spec", schema, spec) {
			if k := hrdIndex.ReplaceAllString(r, "[]"); slices.Contains(known[slot], k) {
				met[slot+k] = true
				continue
			}
			t.Errorf("%s: %s", name, r)
		}
	}
	for slot, refusals := range known {
		for _, r := range refusals {
			if !met[slot+r] {
				t.Errorf("%s is no longer refused with %q: take it off the list and out of section 2.7.1 of the runbooks", slot, r)
			}
		}
	}
}

func TestHelmReleaseDefinition_Flux24TakesTheKit(t *testing.T) {
	hrdJudge(t, hrdOlderSpec(t), hrdNeedsNewerFlux)
}

func TestHelmReleaseDefinition_TheInstalledFluxTakesTheKit(t *testing.T) {
	hrdJudge(t, hrdInstalledSpec(t), nil)
}

// TestHelmReleaseDefinition_EachRuleCanFail gives slot 52 one fault at a time.
// upgrade.strategy is the difference between the two definitions: the installed
// one takes it, the one of Flux 2.4.0 refuses it.
func TestHelmReleaseDefinition_EachRuleCanFail(t *testing.T) {
	older := hrdOlderSpec(t)
	for _, c := range []struct {
		name, want string
		change     func(spec, upgrade map[string]any)
	}{
		{"a field of a later Flux", "spec.upgrade.strategy: field not declared in schema", func(_, u map[string]any) {
			u["strategy"] = map[string]any{"name": "RetryOnFailure", "retryInterval": "1m"}
		}},
		{"another type", "spec.upgrade.disableWait: yes is not of type boolean", func(_, u map[string]any) { u["disableWait"] = "yes" }},
		{"outside the enum", "spec.upgrade.crds: Replace is none of [Skip Create CreateReplace]", func(_, u map[string]any) { u["crds"] = "Replace" }},
		{"against the pattern", `spec.upgrade.timeout: "15" does not match`, func(_, u map[string]any) { u["timeout"] = "15" }},
		{"a required field", "spec.interval: required and missing", func(s, _ map[string]any) { delete(s, "interval") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			spec := hrdKit(t)["52-bp-guacamole.yaml bp-guacamole"]
			c.change(spec, spec["upgrade"].(map[string]any))
			got := hrdRefusals("spec", older, spec)
			if len(got) != 1 || !strings.HasPrefix(got[0], c.want) {
				t.Errorf("got %q, want one refusal %q", got, c.want)
			}
		})
	}
	t.Run("the installed definition takes that field", func(t *testing.T) {
		spec := hrdKit(t)["52-bp-guacamole.yaml bp-guacamole"]
		spec["upgrade"].(map[string]any)["strategy"] = map[string]any{"name": "RetryOnFailure", "retryInterval": "1m"}
		if got := hrdRefusals("spec", hrdInstalledSpec(t), spec); len(got) != 0 {
			t.Errorf("refused: %q", got)
		}
	})
}
