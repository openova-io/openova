package catalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestImageStateFollowsTheBlueprintFiles: the cards inside this program and the
// objects the chart seeds say "not built" of exactly the Blueprints whose file
// says so.
func TestImageStateFollowsTheBlueprintFiles(t *testing.T) {
	root := "../../../../../../"
	type object struct {
		Metadata struct {
			Name        string            `json:"name"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	read := func(raw []byte) (o object, notBuilt bool) {
		if err := yaml.Unmarshal(raw, &o); err != nil {
			return o, false
		}
		return o, o.Metadata.Annotations[ImageStateAnnotation] == ImageStateNotBuilt
	}
	want := map[string]bool{}
	for _, dir := range []string{"platform", "products"} {
		files, err := filepath.Glob(root + dir + "/*/blueprint.yaml")
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: %d files, %v", dir, len(files), err)
		}
		for _, f := range files {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if o, notBuilt := read(raw); notBuilt {
				want[o.Metadata.Name] = true
			}
		}
	}
	for name := range want {
		if b, ok := BlueprintByID(name); !ok || !b.NotBuilt() {
			t.Errorf("%s: its file says not built, its card does not (present: %v)", name, ok)
		}
	}
	cards, err := AllBlueprints()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range cards {
		if b.NotBuilt() && !want[b.ID] {
			t.Errorf("%s: its card says not built, its file does not", b.ID)
		}
	}
	seed, err := os.ReadFile(root + "products/catalyst/chart/templates/catalog-seed/blueprints.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// The seed is a Helm template: of each object only its metadata is read.
	seeded := 0
	for _, doc := range strings.Split(string(seed), "\n---\n") {
		at := strings.Index(doc, "\nmetadata:\n")
		if at < 0 {
			continue
		}
		head, _, _ := strings.Cut(doc[at+1:], "\nspec:\n")
		o, notBuilt := read([]byte(strings.NewReplacer("{{", "", "}}", "").Replace(head)))
		if seeded++; o.Metadata.Name == "" || notBuilt != want[o.Metadata.Name] {
			t.Errorf("seed object %q: not built = %v, its file says %v", o.Metadata.Name, notBuilt, want[o.Metadata.Name])
		}
	}
	if seeded < 50 {
		t.Errorf("read %d seed objects only", seeded)
	}
}
