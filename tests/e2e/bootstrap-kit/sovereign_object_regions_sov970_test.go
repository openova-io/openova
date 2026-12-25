package bootstrapkit

// The writer of the Sovereign object runs again when the regions change
// (SOV-970, gate check SOV-G16 step 4). The Kustomization sovereign-object of
// slot 12b substitutes from the ConfigMap sovereign-variables (not optional:
// it exists from the first boot), then from the optional
// sovereign-network-registry, and sets neither the list of regions nor a key
// of the registry inline (an inline variable overrides every source and would
// pin the Job). The Job of clusters/_template/sovereign-object carries
// SOVEREIGN_CONFIGURED_REGIONS_YAML, the list the route that adds a region
// writes, in an annotation of its pod template. A new list renders another
// pod template, which a Job cannot change, so Flux (force: true) recreates the
// Job and the writer writes the new spec.regions; nothing else of the
// template moves with the list.
//
// The folder is built with kustomize with no load restriction, as Flux builds
// it; each Job is printed as kustomize prints it (resource.AsYAML, through
// JSON, so the quotes of the source are gone), substituted as the postBuild of
// Flux does, and read back with sigs.k8s.io/yaml, as kustomize-controller
// reads it. A bare JSON list would come back as a YAML list, which the API
// server refuses as an annotation.

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/api/krusty"
	kustypes "sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	sigsyaml "sigs.k8s.io/yaml"
)

const (
	soSlot       = "clusters/_template/bootstrap-kit/12b-sovereign-object.yaml"
	soFolder     = "clusters/_template/sovereign-object"
	soFixture    = "tests/fixtures/variables/today.env"
	soRegions    = "SOVEREIGN_CONFIGURED_REGIONS_YAML"
	soAnnotation = "catalyst.openova.io/configured-regions"
)

// soPostBuild is the postBuild of the Kustomization sovereign-object.
type soPostBuild struct {
	Substitute     map[string]string `json:"substitute"`
	SubstituteFrom []soSource        `json:"substituteFrom"`
}

type soSource struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Optional bool   `json:"optional"`
}

// soSlotPostBuild reads the postBuild of the one Kustomization
// sovereign-object of slot 12b.
func soSlotPostBuild(t *testing.T) soPostBuild {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(soSlot)))
	if err != nil {
		t.Fatal(err)
	}
	var found []soPostBuild
	for _, part := range regexp.MustCompile(`(?m)^---[ \t]*$`).Split(string(b), -1) {
		var d struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				PostBuild soPostBuild `json:"postBuild"`
			} `json:"spec"`
		}
		if err := sigsyaml.Unmarshal([]byte(part), &d); err != nil {
			t.Fatalf("%s: %v", soSlot, err)
		}
		if d.Kind == "Kustomization" && d.Metadata.Name == "sovereign-object" {
			found = append(found, d.Spec.PostBuild)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s holds %d Kustomizations sovereign-object, want 1", soSlot, len(found))
	}
	return found[0]
}

// soVariables is the fixture of a region's variables document.
func soVariables(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(soFixture)))
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && !strings.HasPrefix(l, "#") {
			vars[k] = v
		}
	}
	return vars
}

// soJobTemplate is the pod template of the folder's one Job as Flux applies
// it, with the sources pb names and the list of regions regions.
func soJobTemplate(t *testing.T, pb soPostBuild, regions string) map[string]any {
	t.Helper()
	vars := map[string]string{}
	for _, src := range pb.SubstituteFrom {
		switch src {
		case soSource{Kind: "ConfigMap", Name: "sovereign-variables"}:
			for k, v := range soVariables(t) {
				vars[k] = v
			}
			vars[soRegions] = regions
		case soSource{Kind: "ConfigMap", Name: "sovereign-network-registry", Optional: true}:
			vars["NETWORK_REGISTRY_REVISION"], vars["NETWORK_REGISTRY_JSON"] = "3f2a9c1b0d4e", "{}"
		default:
			t.Fatalf("slot 12b substitutes from %+v, which this test has no model of", src)
		}
	}
	for k, v := range pb.Substitute {
		vars[k] = v
	}
	opts := krusty.MakeDefaultOptions()
	opts.LoadRestrictions = kustypes.LoadRestrictionsNone
	rm, err := krusty.MakeKustomizer(opts).Run(filesys.MakeFsOnDisk(), filepath.Join(repoRoot(t), soFolder))
	if err != nil {
		t.Fatal(err)
	}
	var templates []map[string]any
	for _, res := range rm.Resources() {
		if res.GetKind() != "Job" {
			continue
		}
		y, err := res.AsYAML()
		if err != nil {
			t.Fatal(err)
		}
		var job struct {
			Spec struct {
				Template map[string]any `json:"template"`
			} `json:"spec"`
		}
		if err := sigsyaml.Unmarshal([]byte(sdSubstitute(t, string(y), vars)), &job); err != nil {
			t.Fatalf("the Job with the regions %s: %v", regions, err)
		}
		templates = append(templates, job.Spec.Template)
	}
	if len(templates) != 1 {
		t.Fatalf("%s renders %d Jobs, want 1", soFolder, len(templates))
	}
	return templates[0]
}

func TestSovereignObjectFollowsTheRegions(t *testing.T) {
	pb := soSlotPostBuild(t)
	want := []soSource{{Kind: "ConfigMap", Name: "sovereign-variables"}, {Kind: "ConfigMap", Name: "sovereign-network-registry", Optional: true}}
	if !reflect.DeepEqual(pb.SubstituteFrom, want) {
		t.Errorf("slot 12b substitutes from %+v, want %+v: the variables document, then the optional registry", pb.SubstituteFrom, want)
	}
	for _, k := range []string{soRegions, "NETWORK_REGISTRY_REVISION", "NETWORK_REGISTRY_JSON"} {
		if _, ok := pb.Substitute[k]; ok {
			t.Errorf("slot 12b sets %s inline: an inline variable overrides every source and pins the Job", k)
		}
	}
	lists := []string{`["region-a"]`, `["region-a","region-b"]`}
	var rest []map[string]any
	for _, regions := range lists {
		tpl := soJobTemplate(t, pb, regions)
		meta, _ := tpl["metadata"].(map[string]any)
		annotations, _ := meta["annotations"].(map[string]any)
		if got, ok := annotations[soAnnotation].(string); !ok || got != "regions "+regions {
			t.Errorf("the regions %s: the Job's pod template has the annotation %s = %#v, want the string %q", regions, soAnnotation, annotations[soAnnotation], "regions "+regions)
		}
		delete(annotations, soAnnotation)
		rest = append(rest, tpl)
	}
	if !reflect.DeepEqual(rest[0], rest[1]) {
		t.Errorf("more of the Job's pod template than the annotation %s moves with the list of regions:\n%v\n%v", soAnnotation, rest[0], rest[1])
	}
}
