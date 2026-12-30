package lifecycle

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// plDefinition is the definition a pool file is judged by when Flux applies it.
const plDefinition = "platform/crossplane-claims/chart/templates/xrds/nodepool.yaml"

var (
	plFlavorCondition = regexp.MustCompile(`(?s)variable "flavor" \{.*?\n\s*condition\s*=\s*([^\n]+)\n`)
	plFlavorRegex     = regexp.MustCompile(`^can\(regex\(("\^.*\$"), var\.flavor\)\)$`)
	plFlavorList      = regexp.MustCompile(`^contains\(\[(.*)\], var\.flavor\)$`)
)

// plModuleFlavorRule is the rule of the variable flavor of a pack's module: a
// pattern without its anchors, or the list of flavors.
func plModuleFlavorRule(t *testing.T, pack string) (pattern string, list []string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(plRepoRoot + "infra/providers/" + pack + "/day2/nodepool/variables.tf"))
	if err != nil {
		t.Fatal(err)
	}
	m := plFlavorCondition.FindSubmatch(raw)
	if m == nil {
		t.Fatalf("%s: the module's variable flavor has no condition", pack)
	}
	condition := strings.TrimSpace(string(m[1]))
	if p := plFlavorRegex.FindStringSubmatch(condition); p != nil {
		s, err := strconv.Unquote(p[1])
		if err != nil {
			t.Fatalf("%s: %s: %v", pack, p[1], err)
		}
		return strings.TrimSuffix(strings.TrimPrefix(s, "^"), "$"), nil
	}
	if p := plFlavorList.FindStringSubmatch(condition); p != nil {
		for _, q := range strings.Split(p[1], ",") {
			s, err := strconv.Unquote(strings.TrimSpace(q))
			if err != nil {
				t.Fatalf("%s: %s: %v", pack, q, err)
			}
			list = append(list, s)
		}
		return "", list
	}
	t.Fatalf("%s: this test does not know the form of the module's condition %q", pack, condition)
	return "", nil
}

// plDefinitionFlavor is the pattern and the length bound of spec.flavor in the
// definition NodePool.
func plDefinitionFlavor(t *testing.T) (string, int) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(plRepoRoot + plDefinition))
	if err != nil {
		t.Fatal(err)
	}
	var def struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema plSchema `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	// The lines of the chart's templating name the default Composition only.
	var plain []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.Contains(line, "{{") {
			plain = append(plain, line)
		}
	}
	if err := yaml.Unmarshal([]byte(strings.Join(plain, "\n")), &def); err != nil {
		t.Fatal(err)
	}
	if len(def.Spec.Versions) != 1 {
		t.Fatalf("the definition has %d versions, want 1", len(def.Spec.Versions))
	}
	f := def.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["flavor"]
	return f.Pattern, f.MaxLength
}

// plSchema is a node of an OpenAPI schema, as far as plDefinitionFlavor reads
// it.
type plSchema struct {
	Pattern    string              `json:"pattern"`
	MaxLength  int                 `json:"maxLength"`
	Properties map[string]plSchema `json:"properties"`
}

// TestPoolFlavorIsOneRule: the source of the rule is the variable flavor of
// each pack's module. The pool route's limits repeat it per pack, and the
// definition NodePool accepts what one of the modules accepts and nothing
// else: its pattern is their rules joined with "|".
func TestPoolFlavorIsOneRule(t *testing.T) {
	modules, err := filepath.Glob(plRepoRoot + "infra/providers/*/day2/nodepool/variables.tf")
	if err != nil || len(modules) == 0 {
		t.Fatalf("no pack has a node pool module (%v)", err)
	}
	profiles, err := cloudprofile.Load(plRepoRoot + "infra/providers")
	if err != nil {
		t.Fatal(err)
	}
	pattern, maxLength := plDefinitionFlavor(t)
	if maxLength != providers.MaxNodePoolFlavorLength {
		t.Errorf("the definition admits a flavor of %d characters, the pool route %d", maxLength, providers.MaxNodePoolFlavorLength)
	}
	definition, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatal(err)
	}

	var union []string
	for _, file := range modules { // in the order of the packs' names
		pack := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(file))))
		template, ok, err := providers.As[providers.NodePoolTemplate](pack)
		if !ok || err != nil {
			t.Errorf("%s: the pack has a node pool module and states no limits for the pool route (%v)", pack, err)
			continue
		}
		limits := template.NodePoolLimits()
		modulePattern, list := plModuleFlavorRule(t, pack)
		if list != nil {
			if !slices.Equal(limits.Flavors, list) {
				t.Errorf("%s: the pool route offers %q, the module %q", pack, limits.Flavors, list)
			}
			for _, f := range list {
				union = append(union, regexp.QuoteMeta(f))
			}
		} else {
			if len(limits.Flavors) > 0 || limits.FlavorPattern == nil || limits.FlavorPattern.String() != "^"+modulePattern+"$" {
				t.Errorf("%s: the pool route's rule is %q %v, the module's is ^%s$", pack, limits.Flavors, limits.FlavorPattern, modulePattern)
			}
			union = append(union, modulePattern)
		}

		// Every worker size the pack's own profile offers can be a pool.
		profile := profiles[pack]
		if profile == nil {
			t.Errorf("%s: the pack has no profile", pack)
			continue
		}
		workers := 0
		for _, f := range profile.Spec.Compute.Flavors {
			if !slices.Contains(f.Roles, "worker") {
				continue
			}
			workers++
			if !limits.AcceptsFlavor(f.Name) || !definition.MatchString(f.Name) {
				t.Errorf("%s: the profile offers the worker size %s; the pool route accepts it: %v, the definition: %v",
					pack, f.Name, limits.AcceptsFlavor(f.Name), definition.MatchString(f.Name))
			}
		}
		// A profile may list no size at all; one that lists some has a worker's.
		if workers == 0 && len(profile.Spec.Compute.Flavors) > 0 {
			t.Errorf("%s: the profile lists sizes and none for a worker", pack)
		}
	}
	if want := "^(" + strings.Join(union, "|") + ")$"; pattern != want {
		t.Errorf("the definition's pattern of flavor (%s) is\n  %s\nthe packs' modules accept\n  %s", plDefinition, pattern, want)
	}

	// The union stays a safe name: a flavor reaches a module as a variable's
	// value, and no character of it opens a path, a shell word or an
	// interpolation.
	for _, f := range []string{"m7i-flex.large", "c7i-flex.large", "u-6tb1.metal", "m7n.xlarge.8", "small", "medium"} {
		if !definition.MatchString(f) {
			t.Errorf("the definition refuses %q", f)
		}
	}
	for _, f := range []string{"", "-m7i.large", "m7i-flex", "m7i_flex.large", "M7i-flex.large", "m7i-flex.large\n", "m7i flex.large",
		"m7i..large", ".large", "m7i-flex.", "../m7i.large", "m7i/flex.large", "$(id).large", "${x}.large", "%{x}.large", "m7i;id.large", `m7i\flex.large`} {
		if definition.MatchString(f) {
			t.Errorf("the definition accepts %q", f)
		}
	}
}
