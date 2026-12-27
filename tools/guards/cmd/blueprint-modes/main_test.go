package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const good = `apiVersion: catalyst.openova.io/v1alpha1
kind: Blueprint
metadata:
  name: bp-example
spec:
  card:
    description: |
      A text block with a word: that looks like a key
      and a line that does not.
  placementSchema:
    modes: [single-region, active-hotstandby] # the older names
    default: single-region
  topology:
    supported:
    - active-hot-standby
    - "singleton"
    defaults:
      multi-region: active-hot-standby
      single-region: singleton
    perTopology:
      singleton:
        placement:
          clusters: [A]
`

// runOn writes one blueprint.yaml into a Git tree of its own and runs the guard on it.
func runOn(t *testing.T, text string) (int, string) {
	t.Helper()
	root := t.TempDir()
	initTree := exec.Command("git", "init", "-q")
	initTree.Dir = root
	if out, err := initTree.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if text != "" {
		dir := filepath.Join(root, "platform", "example")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "blueprint.yaml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	code := run([]string{"-root", root}, &out, &out)
	return code, out.String()
}

func TestGuard(t *testing.T) {
	replace := func(pairs ...string) string {
		for i := 0; i < len(pairs); i += 2 {
			if !strings.Contains(good, pairs[i]) {
				t.Fatalf("the good Blueprint has no %q", pairs[i])
			}
		}
		return strings.NewReplacer(pairs...).Replace(good)
	}
	oneRegion := "modes: [single-region]"
	cases := []struct {
		name, text string
		code       int
		want       []string
	}{
		{"both statements agree, in either dialect", good, 0, []string{"1 Blueprints"}},
		{"the default for several regions is not allowed", replace("modes: [single-region, active-hotstandby]", oneRegion), 1,
			[]string{"default-not-allowed: topology.defaults.multi-region is active-hot-standby", "supported-not-allowed"}},
		{"without placementSchema only singleton is allowed", replace("  placementSchema:\n    modes: [single-region, active-hotstandby] # the older names\n    default: single-region\n", ""), 1,
			[]string{"default-not-allowed", "(allowed: singleton)"}},
		{"the default for one region is not allowed", replace("single-region: singleton", "single-region: active-active"), 1,
			[]string{"default-not-allowed: topology.defaults.single-region", "default-not-supported"}},
		{"a default the topology does not support", replace("    - active-hot-standby\n", ""), 1,
			[]string{"default-not-supported: topology.defaults.multi-region"}},
		{"defaults on one line are read too", replace("    defaults:\n      multi-region: active-hot-standby\n      single-region: singleton\n", "    defaults: {single-region: singleton, multi-region: active-active}\n"), 1,
			[]string{"default-not-allowed: topology.defaults.multi-region is active-active"}},
		{"the preset is not allowed", replace("default: single-region", "default: active-active"), 1,
			[]string{"preset-not-allowed: placementSchema.default is active-active"}},
		{"a topology it cannot read is no pass", replace("    supported:\n    - active-hot-standby\n    - \"singleton\"\n", "    supported: *modes\n"), 2,
			[]string{"no list on one line"}},
		{"a topology on one line is no pass", "spec:\n  topology: {supported: [singleton]}\n", 2, []string{"stands on one line"}},
		{"no Blueprint is no pass", "", 2, []string{"nothing was checked"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out := runOn(t, c.text)
			if code != c.code {
				t.Fatalf("exit %d, want %d\n%s", code, c.code, out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in\n%s", w, out)
				}
			}
		})
	}
}
