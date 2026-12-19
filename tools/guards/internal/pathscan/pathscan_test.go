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
