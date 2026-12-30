package pathscan

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

func tree() *Tree {
	return NewTree(fstest.MapFS{
		"platform/a/chart/tests/t.sh":       {Data: []byte("x")},
		"platform/a/chart/tests/lib.sh":     {Data: []byte("x")},
		"platform/b/chart/values.yaml":      {Data: []byte("x")},
		"platform/b/chart/templates/x.yaml": {Data: []byte("x")},
		"core/pkg/x/x.go":                   {Data: []byte("x")},
	})
}

func shown(rs []Read) string {
	s := make([]string, 0, len(rs))
	for _, r := range rs {
		d := ""
		if r.Dir {
			d = "/"
		}
		s = append(s, fmt.Sprintf("%d:%s%s", r.Line, r.Path, d))
	}
	return strings.Join(s, " ")
}

func TestScanOfAScript(t *testing.T) {
	src := strings.Join([]string{
		"#!/usr/bin/env bash",
		`helm template "$REPO/platform/b/chart" > /dev/null`,  // a folder after a variable
		`# cat platform/b/chart/values.yaml`,                  // a comment reads nothing
		`echo "see platform/b/chart/values.yaml"`,             // nor does an echo
		`grep -q x platform/b/chart/values.yaml # it is read`, // the comment after it is cut
		`. "$(dirname "$0")/lib.sh"`,                          // from the script's folder
		`ls platform/b/chart/templates/*.yaml`,                // a glob names nothing
		`cat platform/a/chart/tests/t.sh`,                     // the file itself is no read
		`cat core/pkg/x/y.go`,                                 // not in the tree
		`go vet ./core/pkg/x/x.go`,                            // ./ from the root, failing the base
		`cat "$REPO/core/pkg/x/x.go"`,                         // named twice: there twice
	}, "\n")
	got := shown(tree().Scan("platform/a/chart/tests/t.sh", src, "#"))
	want := "2:platform/b/chart/ 5:platform/b/chart/values.yaml 6:platform/a/chart/tests/lib.sh 10:core/pkg/x/x.go 11:core/pkg/x/x.go"
	if got != want {
		t.Errorf("Scan:\n got %s\nwant %s", got, want)
	}
}

// The line of every function-test-render.sh: the walk up from the chart
// folder names nothing (trimmed, it read the Blueprint folder platform/a);
// the script after pwd is the read.
func TestAWalkUpFromAVariableNamesNothing(t *testing.T) {
	tr := NewTree(fstest.MapFS{
		"platform/a/chart/tests/t.sh": {Data: []byte("x")},
		"platform/a/README.md":        {Data: []byte("x")},
		"scripts/check.py":            {Data: []byte("x")},
	})
	src := strings.Join([]string{
		`CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"`,
		`CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check.py"`,
		`cd "$(dirname "$0")/../.."`,
	}, "\n")
	if got, want := shown(tr.Scan("platform/a/chart/tests/t.sh", src, "#")), "2:scripts/check.py"; got != want {
		t.Errorf("Scan:\n got %s\nwant %s", got, want)
	}
}

// A read written from the chart folder: "$CHART_DIR/../blueprint.yaml" names
// the Blueprint's file (the postgres and chargeback tests read so).
func TestAWalkUpFromTheChartFolderIsRead(t *testing.T) {
	tr := NewTree(fstest.MapFS{
		"platform/a/chart/tests/t.sh": {Data: []byte("x")},
		"platform/a/blueprint.yaml":   {Data: []byte("x")},
		"platform/a/README.md":        {Data: []byte("x")},
		"platform/ops/x.go":           {Data: []byte("x")},
	})
	src := strings.Join([]string{
		`BP_YAML="$CHART_DIR/../blueprint.yaml"`,
		`readme="$chart_dir/../README.md"`,
		`sed -n 1p "$HERE/../../../ops/x.go"`,
	}, "\n")
	got := shown(tr.Scan("platform/a/chart/tests/t.sh", src, "#"))
	if want := "1:platform/a/blueprint.yaml 2:platform/a/README.md 3:platform/ops/x.go"; got != want {
		t.Errorf("Scan:\n got %s\nwant %s", got, want)
	}
}

func TestCandidates(t *testing.T) {
	for in, want := range map[string]string{
		`see core/pkg/x/x.go.`:          "core/pkg/x/x.go",
		`a core/pkg/x/x.go, b`:          "core/pkg/x/x.go",
		`go test ./core/pkg/x/...`:      "./core/pkg/x",
		`cd "$CHART_DIR/../../.."`:      "",
		`cd "$HERE/../../ops/x.go"`:     "/../../ops/x.go",
		`ls "$X/../.."`:                 "",
		`ls core/pkg/..`:                "core/pkg/..",
		`see core/pkg/x/x.go... and so`: "core/pkg/x/x.go",
	} {
		if got := strings.Join(Candidates(in), " "); got != want {
			t.Errorf("Candidates(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestScanOfGoSource(t *testing.T) {
	src := "package x\n\nconst v = \"platform/b/chart/values.yaml\" // platform/b/chart/templates/x.yaml\n// core/pkg/x/x.go\n"
	got := shown(tree().Scan("core/pkg/x/x_test.go", src, "//"))
	if want := "3:platform/b/chart/values.yaml"; got != want {
		t.Errorf("Scan of Go:\n got %s\nwant %s", got, want)
	}
}

func TestResolve(t *testing.T) {
	tr := tree()
	for _, c := range []struct {
		cand    string
		bases   []string
		wantDir bool
		want    string
	}{
		{"platform/b/chart/values.yaml", nil, false, "platform/b/chart/values.yaml"},
		{"/platform/b/chart", nil, false, "platform/b/chart"},
		{"platform", nil, false, ""},          // one segment, not after a variable
		{"/platform", nil, false, "platform"}, // one segment after a variable
		{"platform", nil, true, "platform"},   // a folder to enter
		{"chart/values.yaml", []string{"platform/b"}, false, "platform/b/chart/values.yaml"},
		{"../values.yaml", []string{"platform/b/chart/templates"}, false, "platform/b/chart/values.yaml"},
		{"../../x", nil, false, ""},
		{"platform/b/chart/values.yaml", nil, true, ""}, // a file where a folder is wanted
	} {
		got, ok := tr.Resolve(c.cand, c.bases, c.wantDir)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("Resolve(%q, %q, %v) = %q, %v; want %q", c.cand, c.bases, c.wantDir, got, ok, c.want)
		}
	}
}

func TestFilesAndStat(t *testing.T) {
	tr := tree()
	if got := strings.Join(tr.Files("platform/b"), " "); got != "platform/b/chart/templates/x.yaml platform/b/chart/values.yaml" {
		t.Errorf("Files: %s", got)
	}
	if ok, dir := tr.Stat("platform/b/chart"); !ok || !dir {
		t.Errorf("Stat of a folder: %v %v", ok, dir)
	}
	if ok, _ := tr.Stat("."); ok {
		t.Errorf("the root is no path of the tree")
	}
}
