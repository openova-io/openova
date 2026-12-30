package firstboot

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// layouts returns the golden layouts under testdata: each holds the values
// of one control plane and the four files today's template writes for them.
func layouts(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	if len(out) < 9 {
		t.Fatalf("want at least nine golden layouts (three clouds, three shapes), found %d", len(out))
	}
	return out
}

// TestRenderMatchesGoldens holds the program to the bytes the template
// writes today for every golden layout.
func TestRenderMatchesGoldens(t *testing.T) {
	files := 0
	for _, name := range layouts(t) {
		t.Run(name, func(t *testing.T) {
			v, err := LoadValues(filepath.Join("testdata", name, "values.json"))
			if err != nil {
				t.Fatal(err)
			}
			got, err := Render(v)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(derived) {
				t.Fatalf("rendered %d files, want %d", len(got), len(derived))
			}
			for _, f := range got {
				want, err := os.ReadFile(filepath.Join("testdata", name, filepath.Base(f.Path))) // #nosec G304 -- a golden under testdata
				if err != nil {
					t.Fatal(err)
				}
				if string(want) != string(f.Data) {
					t.Errorf("%s differs from the template's file\n--- got\n%s\n--- want\n%s", f.Path, f.Data, want)
				}
				files++
			}
		})
	}
	t.Logf("%d golden files compared", files)
}

func TestFinishRemovesCommentLinesAndChomps(t *testing.T) {
	for in, want := range map[string]string{
		"":                     "",
		"a: 1\n\n\n":           "a: 1\n",
		"# head\na: 1":         "a: 1\n",
		"  #\n  # x\nb\n#c\n":  "b\n#c\n",
		"x\n    # trailing\n":  "x\n",
		"# only\n# comments\n": "",
	} {
		if got := finish(in); got != want {
			t.Errorf("finish(%q) = %q, want %q", in, got, want)
		}
	}
}
