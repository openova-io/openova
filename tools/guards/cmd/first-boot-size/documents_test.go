package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Documents the data lists wrongly are refused by name, before OpenTofu runs.
func TestTheDocumentsOfAPackAreListed(t *testing.T) {
	regions := []map[string]any{{"code": "a"}}
	for name, c := range map[string]struct {
		docs *packDocuments
		want string
	}{
		"no documents":     {nil, "lists no documents"},
		"no layouts":       {&packDocuments{Local: "x"}, "lists no documents"},
		"no local":         {&packDocuments{Layouts: []documentLayout{{Label: "one", Regions: 1}}}, "lists no documents"},
		"too many regions": {&packDocuments{Local: "x", Layouts: []documentLayout{{Label: "two", Regions: 2}}}, `layout "two" of aws has 2 regions`},
		"no regions":       {&packDocuments{Local: "x", Layouts: []documentLayout{{Label: "none"}}}, `layout "none" of aws has 0 regions`},
	} {
		tofu := func(string, ...string) ([]byte, error) { t.Fatalf("%s: OpenTofu runs", name); return nil, nil }
		if _, err := renderDocuments(repo, "aws", packWorstCase{Regions: regions, Documents: c.docs}, tofu); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	var errw bytes.Buffer
	if code := documentsWith([]string{"-root", repo, "-provider", "none", "-dir", t.TempDir()}, &bytes.Buffer{}, &errw, nil); code != 2 || !strings.Contains(errw.String(), "documents needs -dir and -provider") {
		t.Errorf("an unknown pack: exit %d, %s", code, errw.String())
	}
}

// With OpenTofu on the machine, the documents of the tree are rendered: one
// for every region of every layout, each region's own, each the render the
// pack stores.
func TestTheDocumentsOfTheTreeAreRendered(t *testing.T) {
	if _, err := exec.LookPath("tofu"); err != nil {
		t.Skip("no OpenTofu on this machine; the workflow build-sovereign-ops renders the tree")
	}
	text, err := os.ReadFile(filepath.Clean(filepath.Join(repo, providersDir, "aws", worstCaseJSON)))
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Documents packDocuments `json:"documents"`
	}
	if err := json.Unmarshal(text, &data); err != nil {
		t.Fatal(err)
	}
	want := 0
	for _, l := range data.Documents.Layouts {
		want += l.Regions
	}
	dir := t.TempDir()
	var out, errw bytes.Buffer
	if code := runDocuments([]string{"-root", repo, "-provider", "aws", "-dir", dir}, &out, &errw); code != 0 {
		t.Fatalf("exit %d\n%s", code, errw.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != want || want == 0 {
		t.Fatalf("%d documents, want the %d of the layouts:\n%s", len(lines), want, out.String())
	}
	files := map[string]bool{}
	for _, line := range lines {
		f := strings.Split(line, "\t")
		if len(f) != 3 || files[f[2]] {
			t.Fatalf("the line %q names no file of its own", line)
		}
		files[f[2]] = true
		doc, err := os.ReadFile(filepath.Clean(filepath.Join(dir, f[2])))
		if err != nil {
			t.Fatal(err)
		}
		// The region's own label among the values. The node's topology label is
		// the cloud's region, which two regions of a pair can share.
		own := `"region_canonical_label":"aws-` + f[1] + `-rtz-prod"`
		if !strings.Contains(string(doc), valuesPath) || !strings.Contains(string(doc), own) {
			t.Errorf("%s is not the image-form document of region %s", f[2], f[1])
		}
	}
}
