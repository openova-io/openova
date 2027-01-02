package releasebuild

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
	"sigs.k8s.io/yaml"
)

// kitOnly are the settings the kit gives a component whose Blueprint does not
// offer them, because an Organization may install that Blueprint too (or, for
// openova-mcp, an Organization's workspace brings it): what the platform alone
// decides stays out of the list an installer reads. A name that no value set of
// the kit sets any more is red here.
var kitOnly = map[string][]string{
	"bp-capability-images": {"fill", "pullSecret"},
	"bp-cluster-autoscaler-hcloud": {
		"clusterAutoscalerHcloud.workerCloudInit.registryPerRegion", "clusterAutoscalerHcloud.workerRegistryLogin",
	},
	"bp-harbor": {"crossRegion.fill"},
	// global holds the stage of OpenBao's listener, where the bus writes the passwords of its
	// accounts: it follows the installation, and an installer does not choose it.
	"bp-nats-jetstream": {"functionTest", "global", "nack", "nats"},
	"bp-openova-mcp":    {"global", "multiRegion"},
	// openova holds secrets.dbPasswordChange, the word that changes the passwords of the platform's
	// own databases, one word for the whole installation: an installer has no such switch.
	"bp-postgres": {
		"bootstrapOwned", "secretRegions", "retireGate", "instance.monitoring",
		"openova",
		"topology.autoPromote", "topology.crossRegion", "topology.demoted", "topology.failback",
		"topology.networkPolicy", "topology.replica", "topology.side",
	},
	"bp-vllm": {"fullnameOverride", "image"},
}

// blueprintOfTree is a Blueprint of the repository and the values of its chart.
type blueprintOfTree struct {
	spec, chart map[string]any
}

type kitValues struct {
	file, blueprint string
	values          map[string]any
}

// kitValueSets are the values of each HelmRelease of the kit that installs a
// Blueprint, and of each patch of one, after Flux's substitution with each
// value set of the build.
func kitValueSets(t *testing.T) []kitValues {
	t.Helper()
	sets, err := readValueSets(realTree, defaultValueSets)
	if err != nil {
		t.Fatal(err)
	}
	names, err := files(realTree, kitDir, func(n string) bool { return strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".yml") })
	if err != nil || len(names) == 0 {
		t.Fatalf("%d files, %v", len(names), err)
	}
	type helmRelease struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec struct {
			Chart struct {
				Spec struct {
					Chart string `json:"chart"`
				} `json:"spec"`
			} `json:"chart"`
			Values     map[string]any `json:"values"`
			ValuesFrom []struct {
				ValuesKey  string `json:"valuesKey"`
				TargetPath string `json:"targetPath"`
			} `json:"valuesFrom"`
		} `json:"spec"`
	}
	type read struct {
		file string
		helmRelease
	}
	given := configMapValues(t, names)
	var all []read
	known := map[string]bool{}    // most documents read the same with every value set
	charts := map[string]string{} // a patch names its release, not the chart
	for _, vars := range sets {
		for _, name := range names {
			b, err := os.ReadFile(filepath.Join(realTree, filepath.FromSlash(name)))
			if err != nil {
				t.Fatal(err)
			}
			for _, doc := range splitDocs([]byte(stripCommentLines(string(b)))) {
				if !strings.Contains(string(doc), "HelmRelease") {
					continue
				}
				if !substitutionDisabled(doc) {
					text, err := substitute(string(doc), vars)
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					doc = []byte(text)
				}
				if known[name+"\n"+string(doc)] {
					continue
				}
				known[name+"\n"+string(doc)] = true
				var kind struct {
					Kind string `json:"kind"`
				}
				if err := yaml.Unmarshal(doc, &kind); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if kind.Kind != "HelmRelease" {
					continue
				}
				var r helmRelease
				if err := yaml.Unmarshal(doc, &r); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				for _, from := range r.Spec.ValuesFrom {
					if from.TargetPath != "" {
						r.Spec.Values = validate.Merge(r.Spec.Values, atTarget(from.TargetPath, given[from.ValuesKey]))
					}
				}
				if c := r.Spec.Chart.Spec.Chart; c != "" {
					charts[r.Metadata.Name] = c
				}
				all = append(all, read{name, r})
			}
		}
	}
	var out []kitValues
	for _, r := range all {
		if c := charts[r.Metadata.Name]; c != "" && len(r.Spec.Values) > 0 {
			out = append(out, kitValues{r.file, c, r.Spec.Values})
		}
	}
	return out
}

// configMapValues are the single values the kit's ConfigMaps hold, by their key.
// A ConfigMap the installation writes is not among them.
func configMapValues(t *testing.T, names []string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(realTree, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range splitDocs([]byte(stripCommentLines(string(b)))) {
			var m struct {
				Kind string            `json:"kind"`
				Data map[string]string `json:"data"`
			}
			if strings.Contains(string(doc), "kind: ConfigMap") && yaml.Unmarshal(doc, &m) == nil && m.Kind == "ConfigMap" {
				maps.Copy(out, m.Data)
			}
		}
	}
	return out
}

// atTarget is the value a valuesFrom entry sets at its targetPath, where
// `name[0]` is an entry of a list. Flux reads it as `helm --set` does: true and
// false are no text. A value the kit does not hold stands as a text.
func atTarget(path, given string) map[string]any {
	steps := strings.Split(strings.ReplaceAll(path, `\.`, "\x00"), ".")
	var value any = "text"
	if given == "true" || given == "false" {
		value = given == "true"
	}
	for _, step := range slices.Backward(steps) {
		name, rest, _ := strings.Cut(step, "[")
		for range strings.Count(rest, "]") {
			value = []any{value}
		}
		value = map[string]any{strings.ReplaceAll(name, "\x00", "."): value}
	}
	return value.(map[string]any)
}

// without returns the values without the one at steps; lists stay as they are.
func without(values map[string]any, steps []string) map[string]any {
	out := maps.Clone(values)
	if below, ok := out[steps[0]].(map[string]any); ok && len(steps) > 1 {
		out[steps[0]] = without(below, steps[1:])
	} else if len(steps) == 1 {
		delete(out, steps[0])
	}
	return out
}

func blueprintSpecs(t *testing.T) map[string]blueprintOfTree {
	t.Helper()
	out := map[string]blueprintOfTree{}
	for _, top := range []string{"platform", "products"} {
		names, err := files(realTree, top, func(n string) bool { return n == "blueprint.yaml" })
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			b, err := os.ReadFile(filepath.Join(realTree, filepath.FromSlash(name)))
			if err != nil {
				t.Fatal(err)
			}
			for _, doc := range splitDocs(b) {
				var bp struct {
					Kind     string `json:"kind"`
					Metadata struct {
						Name string `json:"name"`
					} `json:"metadata"`
					Spec map[string]any `json:"spec"`
				}
				if err := yaml.Unmarshal(doc, &bp); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if bp.Kind == "Blueprint" {
					var chart map[string]any
					b, err := os.ReadFile(filepath.Join(realTree, filepath.Dir(filepath.FromSlash(name)), "chart", "values.yaml"))
					if err == nil {
						err = yaml.Unmarshal(b, &chart)
					}
					if err != nil && !os.IsNotExist(err) {
						t.Fatalf("%s: %v", name, err)
					}
					out[bp.Metadata.Name] = blueprintOfTree{bp.Spec, chart}
				}
			}
		}
	}
	return out
}

// Every setting of the kit is one its Blueprint names, one the platform writes
// itself, or one of kitOnly; and each that it names has a value the Blueprint
// takes. What the kit leaves out, the chart's own values give.
func TestEveryValueSetOfTheKitIsAccepted(t *testing.T) {
	specs := blueprintSpecs(t)
	used := map[string]bool{}
	seen := map[string]bool{}
	judged := 0
	say := func(format string, a ...any) {
		if line := fmt.Sprintf(format, a...); !seen[line] {
			seen[line] = true
			t.Error(line)
		}
	}
	for _, k := range kitValueSets(t) {
		bp, ok := specs[k.blueprint]
		if !ok {
			continue // a chart of another maker
		}
		judged++
		spec := bp.spec
		schema, _ := spec["configSchema"].(map[string]any)
		for _, path := range validate.Unnamed(schema, k.values, validate.PlatformParameters(k.blueprint, spec)) {
			own := false
			for _, allowed := range kitOnly[k.blueprint] {
				if validate.AtOrBelow(path, allowed) {
					own, used[k.blueprint+" "+allowed] = true, true
				}
			}
			if !own {
				say("%s: %s does not name %s", k.file, k.blueprint, path)
			}
		}
		all := validate.Merge(bp.chart, k.values)
		for _, path := range validate.Unnamed(schema, all) {
			all = without(all, strings.Split(path, "."))
		}
		rep, err := validate.Parameters(schema, all)
		if err != nil {
			t.Fatalf("%s: %v", k.blueprint, err)
		}
		if !rep.Valid {
			say("%s: %s refuses a value: %s", k.file, k.blueprint, strings.Join(rep.Errors, "; "))
		}
	}
	t.Logf("%d different value sets were judged", judged)
	if judged < 100 {
		t.Errorf("only %d value sets were read", judged)
	}
	for blueprint, paths := range kitOnly {
		sort.Strings(paths)
		for _, path := range paths {
			if !used[blueprint+" "+path] {
				t.Errorf("kitOnly: no value set of the kit sets %s of %s", path, blueprint)
			}
		}
	}
}

// A setting nobody offers is found in every value set of the kit, beside the
// settings it has and inside each object that does not say it is open.
func TestAnUnknownSettingOfTheKitIsFound(t *testing.T) {
	specs := blueprintSpecs(t)
	for _, k := range kitValueSets(t) {
		bp, ok := specs[k.blueprint]
		if !ok {
			continue
		}
		spec := bp.spec
		schema, _ := spec["configSchema"].(map[string]any)
		with := validate.Merge(k.values, map[string]any{"notOffered": "x"})
		if u := validate.Unnamed(schema, with, validate.PlatformParameters(k.blueprint, spec)); !slices.Contains(u, "notOffered") {
			t.Errorf("%s: %s takes a setting it does not name: %v", k.file, k.blueprint, u)
		}
	}
}
