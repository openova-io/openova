package agentproject

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
)

var repository = filepath.Join("..", "..", "..", "..", "..", "..")

// publishedAll are the Blueprints of this repository, by the path of their folder.
func publishedAll(t *testing.T) map[string]*unstructured.Unstructured {
	t.Helper()
	out := map[string]*unstructured.Unstructured{}
	for _, dir := range []string{"platform", "products"} {
		paths, err := filepath.Glob(filepath.Join(repository, dir, "*", "blueprint.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			out[filepath.Dir(path)] = published(t, path)
		}
	}
	if len(out) < 50 {
		t.Fatalf("read %d Blueprints, want the repository's", len(out))
	}
	return out
}

// installOf is an install at the version a rig offers, installAt at another.
func installOf(blueprint, name, extra string) string {
	return installAt(blueprint, "1.0.0", name, extra)
}

func installAt(blueprint, version, name, extra string) string {
	return `{"blueprintRef":{"name":"` + blueprint + `","version":"` + version + `"},"name":"` + name + `"` + extra + `}`
}

// TestAnAgentInstallsOnlyWhatSaysSo: of the published Blueprints a limited
// agent installs bp-postgres alone, and bp-project-stage once its card is
// listed. A chart that renders
// the Organization's namespace (bp-axon, bp-model-gateway), roles and
// definitions of the whole installation (bp-crossplane-claims), a store of all
// Organizations (bp-external-secrets-stores) or a name of its own is refused
// before anything is written, with no parameter given.
func TestAnAgentInstallsOnlyWhatSaysSo(t *testing.T) {
	seen := map[string]bool{}
	all := publishedAll(t)
	all["the staging, listed"] = listedStage(t)
	for _, bp := range all {
		seen[bp.GetName()] = true
		card, _, _ := unstructured.NestedString(bp.Object, "spec", "visibility")
		r := newRig(t)
		r.live["blueprint//"+bp.GetName()] = bp
		code, out := r.call(agentFor("shop"), http.MethodPost, installPath, installAt(bp.GetName(), versionOf(bp), "tool", ""))
		switch {
		case bp.GetName() == "bp-postgres", bp.GetName() == stageBlueprint && card == "listed":
			if code != http.StatusOK || r.calls != 1 {
				t.Errorf("%s: %d %v, want it to reach the route", bp.GetName(), code, out)
			}
		case bp.GetName() == "bp-agenity":
			if code != http.StatusForbidden || out["error"] != "workspace-refused" || r.calls != 0 {
				t.Errorf("%s: %d %v, %d runs", bp.GetName(), code, out, r.calls)
			}
		case code != http.StatusForbidden || out["error"] != "blueprint-refused" || r.calls != 0:
			t.Errorf("%s: %d %v, the route ran %d times; want 403 blueprint-refused", bp.GetName(), code, out, r.calls)
		}
	}
	for _, name := range []string{"bp-postgres", "bp-axon", "bp-model-gateway", "bp-crossplane-claims", "bp-external-secrets-stores", "bp-wordpress-tenant", stageBlueprint} {
		if !seen[name] {
			t.Errorf("%s was not read", name)
		}
	}
}

// TestBlueprintRefusal: the mark alone opens nothing, and a refusal says why
// and what the agent may install.
func TestBlueprintRefusal(t *testing.T) {
	for _, c := range []struct {
		name string
		set  map[string]any // fields of the spec of a marked Blueprint
		want string
	}{
		{"no mark", map[string]any{InstallableField: nil}, "does not say"},
		{"closed", map[string]any{InstallableField: false}, "does not say"},
		{"a mark that is a text", map[string]any{InstallableField: "true"}, "does not say"},
		{"unlisted", map[string]any{"visibility": "unlisted"}, "not listed"},
		{"private", map[string]any{"visibility": "private"}, "not listed"},
		{"no visibility", map[string]any{"visibility": nil}, "not listed"},
		{"the platform's", map[string]any{"class": "platform-component"}, "platform component"},
		{"deprecated", map[string]any{"lifecycle": "deprecated"}, "deprecated"},
	} {
		r := newRig(t)
		bp := r.live["blueprint//bp-wordpress"].DeepCopy()
		bp.SetName("bp-other")
		for k, v := range c.set {
			_ = unstructured.SetNestedField(bp.Object, v, "spec", k)
		}
		r.live["blueprint//bp-other"] = bp
		code, out := r.call(agentFor("shop"), http.MethodPost, installPath, installOf("bp-other", "web", ""))
		if code != http.StatusForbidden || out["error"] != "blueprint-refused" || !strings.Contains(out["detail"], c.want) || !strings.Contains(out["detail"], "installs only bp-wordpress 1.0.0;") || r.calls != 0 {
			t.Errorf("%s: %d %v, %d runs", c.name, code, out, r.calls)
		}
	}
}

// TestVersionOfTheBlueprintInTheCluster: the catalog serves other versions of a
// Blueprint, each with a chart of its own; the mark, the schema and the
// databases that were read are those of the one version in the cluster. So an
// agent installs that one and moves to that one, and a refusal names it. A
// version that stands in the file is no change.
func TestVersionOfTheBlueprintInTheCluster(t *testing.T) {
	for _, version := range []string{"0.2.31", "2.0.0", "v1.0.0", " 1.0.0", "latest", ""} {
		r := newRig(t)
		code, out := r.call(agentFor("shop"), http.MethodPost, installPath, installAt("bp-wordpress", version, "web", ""))
		if code != http.StatusForbidden || out["error"] != "blueprint-refused" || !strings.Contains(out["detail"], `which is "1.0.0"`) || !strings.Contains(out["detail"], "installs only bp-wordpress 1.0.0;") || r.calls != 0 {
			t.Errorf("install at %q: %d %v, the route ran %d times; want 403 blueprint-refused with 1.0.0", version, code, out, r.calls)
		}
	}
	for _, c := range []struct {
		name, blueprint, body, want string // want is part of the refusal, "" when it passes
	}{
		{"to an older version", "bp-wordpress", `{"version":"0.9.0"}`, `which is "1.1.0"`},
		{"to a newer one", "bp-wordpress", `{"version":"2.0.0","parameters":{"replicas":2}}`, `which is "1.1.0"`},
		{"to that of the cluster", "bp-wordpress", `{"version":"1.1.0"}`, ""},
		{"to the one it has", "bp-wordpress", `{"version":"1.0.0","parameters":{"replicas":2}}`, ""},
		{"no version", "bp-wordpress", `{"parameters":{"replicas":2}}`, ""},
		// A person gave the project an Application whose Blueprint has no mark.
		{"an unmarked one to another version", "bp-plain", `{"version":"1.2.0"}`, `which is "1.1.0"`},
		{"an unmarked one to that of the cluster", "bp-plain", `{"version":"1.1.0"}`, ""},
		{"one whose Blueprint is gone", "bp-none", `{"version":"1.1.0"}`, `"bp-none" is not in the catalog`},
	} {
		r := newRig(t)
		now := r.live["blueprint//bp-wordpress"]
		_ = unstructured.SetNestedField(now.Object, "1.1.0", "spec", "version")
		plain := now.DeepCopy()
		plain.SetName("bp-plain")
		unstructured.RemoveNestedField(plain.Object, "spec", InstallableField)
		r.live["blueprint//bp-plain"] = plain
		older := now.DeepCopy()
		_ = unstructured.SetNestedField(older.Object, "1.0.0", "spec", "version")
		r.catalog = serving(older)
		mine := app("web", c.blueprint, shopMark, nil) // at 1.0.0
		r.put(t, mine, mine)
		r.live["helmrelease/acme/web"] = release("web", "web", "web")
		code, out := r.call(agentFor("shop"), http.MethodPut, installPath+"/web?namespace=acme", c.body)
		if c.want == "" {
			if code != http.StatusOK || r.calls != 1 {
				t.Errorf("a change %s: %d %v, want it to reach the route", c.name, code, out)
			}
		} else if code != http.StatusForbidden || out["error"] != "blueprint-refused" || !strings.Contains(out["detail"], c.want) || r.calls != 0 {
			t.Errorf("a change %s: %d %v, the route ran %d times; want 403 blueprint-refused with %s", c.name, code, out, r.calls, c.want)
		}
	}
}

// TestInstallableBlueprints: a published Blueprint that says an agent may
// install it is one an agent can install, gives each Application its own
// address, and has the test of its chart that proves the mark. The catalog in
// the cluster says the same as the Blueprint. A new mark is named here.
func TestInstallableBlueprints(t *testing.T) {
	seed, err := os.ReadFile(filepath.Clean(filepath.Join(repository, "products", "catalyst", "chart", "templates", "catalog-seed", "blueprints.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	inSeed := map[string]string{}
	name := regexp.MustCompile(`(?m)^  name: (\S+)$`)
	for _, doc := range strings.Split(string(seed), "\n---") {
		if m := name.FindStringSubmatch(doc); m != nil {
			inSeed[m[1]] += doc
		}
	}
	var marks []string
	for dir, bp := range publishedAll(t) {
		field, says, _ := unstructured.NestedFieldNoCopy(bp.Object, "spec", InstallableField)
		if doc, seeded := inSeed[bp.GetName()]; seeded && strings.Contains(doc, "\n  "+InstallableField+": true\n") != (field == true) {
			t.Errorf("%s: the catalog seed and the Blueprint do not say the same of %s", bp.GetName(), InstallableField)
		}
		if !says {
			continue
		}
		marks = append(marks, bp.GetName())
		if bp.GetName() == stageBlueprint {
			bp = listedStage(t)
		}
		if why := whyNotInstallable(bp.GetName(), bp); why != "" {
			t.Errorf("%s is marked and still refused: %s", bp.GetName(), why)
		}
		if several, _, _ := unstructured.NestedBool(bp.Object, "spec", "multiInstance", "enabled"); !several {
			t.Errorf("%s: an Organization has one Application of it, so an agent would take it from the other projects", bp.GetName())
		}
		endpoints, _, _ := unstructured.NestedSlice(bp.Object, "spec", "endpoints")
		for _, e := range endpoints {
			endpoint, _ := e.(map[string]any)
			host, _ := endpoint["hostnameTemplate"].(string)
			// A staging may be called chat or mail: its address says that it is one.
			if bp.GetName() == stageBlueprint && host == "{{.AppName}}-stage.{{.OrgDomain}}" {
				continue
			}
			if bp.GetName() == stageBlueprint || !strings.HasPrefix(host, "{{.AppName}}.") {
				t.Errorf("%s: the address %q is not the Application's own", bp.GetName(), host)
			}
		}
		proof, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "chart", "tests", "agent-installable.sh")))
		if err != nil || !strings.Contains(string(proof), "scripts/check-agent-installable.sh") {
			t.Errorf("%s: no test of its chart runs scripts/check-agent-installable.sh: %v", bp.GetName(), err)
		}
	}
	slices.Sort(marks)
	if want := []string{"bp-postgres", stageBlueprint}; !slices.Equal(marks, want) {
		t.Errorf("marked are %v, want %v", marks, want)
	}
}

// TestNoPublishedParameterIsAnAddress: an agent takes no public address, such
// as mail or console, by a parameter: of no published Blueprint can it set a
// text, nor anything called after a host. The image and the port of a staging are
// the exception (TestAStagingTakesAnImageByItsDigest).
func TestNoPublishedParameterIsAnAddress(t *testing.T) {
	address := regexp.MustCompile(`(?i)host|domain|url|fqdn|address|gateway|route`)
	for _, bp := range publishedAll(t) {
		schema, _, _ := unstructured.NestedMap(bp.Object, "spec", "configSchema")
		for _, at := range settable(schema, nil) {
			if bp.GetName() == stageBlueprint && (strings.HasPrefix(at, "image (") || strings.HasPrefix(at, "port (")) {
				continue
			}
			// The first step of these is the name of an upstream chart.
			if strings.Contains(at, "any value") || address.MatchString(strings.TrimPrefix(at, "stunner-gateway-operator.")) {
				t.Errorf("%s: an agent may set %s", bp.GetName(), at)
			}
		}
	}
	r := newRig(t)
	postgres := published(t, platformFile("postgres"))
	r.live["blueprint//bp-postgres"] = postgres
	for _, parameters := range []string{`{"host":"mail.acme.example"}`, `{"gateway":{"host":"console.acme.example"}}`, `{"ingress":{"hosts":["mail"]}}`} {
		if code, out := r.call(agentFor("shop"), http.MethodPost, installPath, installAt("bp-postgres", versionOf(postgres), "web", `,"parameters":`+parameters)); code != http.StatusForbidden || out["error"] != "parameter-refused" {
			t.Errorf("%s: %d %v", parameters, code, out)
		}
	}
	if r.calls != 0 {
		t.Errorf("the route ran %d times", r.calls)
	}
}

// TestEnabledIsNotAnAgents: enabled=false makes a release render nothing, so
// Helm deletes what it held, a database with its data. No agent changes it, at
// any place, whatever the schema says; where it stands it stays.
func TestEnabledIsNotAnAgents(t *testing.T) {
	for _, dir := range []string{"postgres", "vllm", "bge", "speech"} {
		bp := published(t, platformFile(dir))
		mine := app("web", bp.GetName(), shopMark, map[string]any{"enabled": true})
		for body, want := range map[string]int{`{"enabled":false}`: 403, `{}`: 403, `{"enabled":true}`: 200} {
			r := newRig(t)
			r.offer(bp)
			r.put(t, mine, mine)
			code, out := r.call(agentFor("shop"), http.MethodPut, installPath+"/web?namespace=acme", `{"parameters":`+body+`}`)
			if code != want || want == 403 && (out["error"] != "parameter-refused" || r.calls != 0) {
				t.Errorf("%s %s: %d %v, %d runs; want %d", bp.GetName(), body, code, out, r.calls, want)
			}
		}
	}
	schema := decoded(t, `{"properties":{"Enabled":{"type":"boolean","`+SettableKey+`":true},"backup":{"properties":{"enabled":{"type":"boolean"},"replicas":{"type":"integer"}}}}}`)
	if got := strings.Join(settable(schema, nil), "; "); got != "backup.replicas (integer)" {
		t.Errorf("settable: %s", got)
	}
	for _, parameters := range []string{`{"Enabled":true}`, `{"backup":{"enabled":true}}`} {
		if parameterRefusal(schema, decoded(t, parameters), nil) == "" {
			t.Errorf("%s passes", parameters)
		}
	}
	for _, name := range []string{"postgres", "wordpress-tenant"} { // the class rule is the platform's own
		if refusal := instances.ClassLifecycleRefusal(name, "application", "supported", false); refusal != nil {
			t.Errorf("%s: %v", name, refusal)
		}
	}
}
