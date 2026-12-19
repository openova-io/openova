package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// tree returns a file system with one workflow whose jobs.j.steps are the given lines.
func tree(steps string) fstest.MapFS {
	text := "name: x\non: push\njobs:\n  j:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v4\n" + steps +
		"      - name: after\n        run: echo done\n"
	return fstest.MapFS{".github/workflows/w.yaml": {Data: []byte(text)}}
}

func check(t *testing.T, fsys fstest.MapFS) (int, []Finding) {
	t.Helper()
	steps, _, found, err := Check(fsys)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	return steps, found
}

func TestPassingShapes(t *testing.T) {
	for name, steps := range map[string]string{
		"dash on uses":      "      - uses: actions/setup-go@v5\n        with:\n          go-version: '1.23'\n          cache: false\n",
		"name before uses":  "      - name: Set up Go\n        uses: actions/setup-go@v5\n        with:\n          cache: false\n          go-version-file: go.mod\n",
		"with before uses":  "      - name: Set up Go\n        with:\n          cache: false\n        uses: actions/setup-go@v5\n",
		"quoted false":      "      - uses: \"actions/setup-go@v5\"\n        with:\n          cache: 'false'\n",
		"capital False":     "      - uses: actions/setup-go@40f1582b # v5\n        with:\n          cache: False # never archive\n",
		"block value first": "      - uses: actions/setup-go@v5\n        with:\n          go-version: |\n            1.23\n          cache: \"FALSE\"\n",
		"comment between":   "      - name: Set up Go\n        # cache off: see the guard\n        uses: actions/setup-go@v5\n\n        with:\n          cache: false\n",
	} {
		n, found := check(t, tree(steps))
		if n != 1 || len(found) != 0 {
			t.Errorf("%s: want 1 step and no finding, got %d steps and %v", name, n, found)
		}
	}
}

func TestEveryRuleFails(t *testing.T) {
	for name, c := range map[string]struct{ rule, steps, text string }{
		"C1 no with":           {"C1", "      - uses: actions/setup-go@v5\n", "no with:"},
		"C1 no cache":          {"C1", "      - uses: actions/setup-go@v5\n        with:\n          go-version-file: go.mod\n          cache-dependency-path: go.sum\n", "holds no cache:"},
		"C1 cache true":        {"C1", "      - name: Set up Go\n        uses: actions/setup-go@v5\n        with:\n          cache: true\n", "cache: true"},
		"C1 expression":        {"C1", "      - uses: actions/setup-go@v5\n        with:\n          cache: ${{ inputs.cache }}\n", "cache: ${{ inputs.cache }}"},
		"C1 nested cache only": {"C1", "      - uses: actions/setup-go@v5\n        with:\n          go-version: |\n            cache: false\n", "holds no cache:"},
		"C1 flow with":         {"C1", "      - uses: actions/setup-go@v5\n        with: { cache: false }\n", "on one line"},
		"C1 cache of the next": {"C1", "      - uses: actions/setup-go@v5\n      - uses: actions/cache@v4\n        with:\n          cache: false\n", "no with:"},
		"C2 flow step":         {"C2", "      - { uses: actions/setup-go@v5, with: { cache: false } }\n", "cannot read"},
	} {
		_, found := check(t, tree(c.steps))
		if len(found) != 1 || found[0].Rule != c.rule || !strings.Contains(found[0].Text, c.text) {
			t.Errorf("%s: want one %s finding that says %q, got %v", name, c.rule, c.text, found)
		}
	}
}

func TestCommentIsNotAStep(t *testing.T) {
	n, found := check(t, tree("      # uses: actions/setup-go@v5\n"))
	if n != 0 || len(found) != 0 {
		t.Errorf("a comment: want no step and no finding, got %d steps and %v", n, found)
	}
}

func TestLocalActionIsRead(t *testing.T) {
	fsys := fstest.MapFS{".github/actions/go/action.yml": {Data: []byte("runs:\n  using: composite\n  steps:\n    - uses: actions/setup-go@v5\n")}}
	n, found := check(t, fsys)
	if n != 1 || len(found) != 1 || found[0].Rule != "C1" {
		t.Errorf("a local action: want one C1 finding, got %d steps and %v", n, found)
	}
}

// write puts the workflow of tree(steps) under a new root folder and returns its path.
func write(t *testing.T, steps string) string {
	t.Helper()
	root := t.TempDir()
	for p, f := range tree(steps) {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, f.Data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestRunExitCodes(t *testing.T) {
	for name, c := range map[string]struct {
		steps string
		code  int
		say   string
	}{
		"pass":        {"      - uses: actions/setup-go@v5\n        with:\n          cache: false\n", 0, "OK, 1 steps"},
		"finding":     {"      - uses: actions/setup-go@v5\n        with:\n          go-version: '1.23'\n", 1, "FAIL C1 .github/workflows/w.yaml:8"},
		"C3 no steps": {"", 2, "nothing was measured"},
	} {
		var out, errw bytes.Buffer
		code := run([]string{"-root", write(t, c.steps)}, &out, &errw)
		if code != c.code || !strings.Contains(out.String()+errw.String(), c.say) {
			t.Errorf("%s: want exit %d and %q, got %d and %q %q", name, c.code, c.say, code, out.String(), errw.String())
		}
	}
	var out, errw bytes.Buffer
	if code := run([]string{"-root", filepath.Join(t.TempDir(), "none")}, &out, &errw); code != 2 {
		t.Errorf("a root that does not exist: want exit 2, got %d", code)
	}
}
