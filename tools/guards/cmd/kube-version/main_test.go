package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tools/guards/internal/kubeversion"
)

const pack = "infra/providers/p/variables.tf"

// flagName keeps this file free of what the guard refuses.
const flagName = "--kube-" + "version"

func packText(k3s string) string {
	return "variable \"k3s_version\" {\n  type        = string\n  description = \"K3s.\"\n  default     = \"" + k3s + "\"\n}\n"
}

func run(t *testing.T, change, allowed map[string]string) (string, int) {
	t.Helper()
	files := map[string]string{
		kubeversion.Manifest: "k3sVersion: v1.31.4+k3s1\n",
		pack:                 packText("v1.31.4+k3s1"),
	}
	maps.Copy(files, change)
	root := t.TempDir()
	var names []string
	for f, text := range files {
		if text == "" {
			continue
		}
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		names = append(names, f)
	}
	slices.Sort(names)
	lines, code := judge(root, names, allowed)
	return strings.Join(lines, "\n"), code
}

func TestJudge(t *testing.T) {
	const byHand = "a render names Kubernetes v1.31.4 by hand"
	for _, c := range []struct {
		name, file, text string
		code             int
		want             string
	}{
		{"a clean tree", "a.sh", "helm template a . " + flagName + " \"$KUBE\"\n", 0, "(v1.31.4)"},
		{"in a shell", "a.sh", "#!/bin/sh\nhelm template a . " + flagName + " v1.31.4\n", 1, "a.sh:2: " + byHand},
		{"without a v", "a.sh", "helm template a . " + flagName + " 1.31\n", 1, "names Kubernetes 1.31 by hand"},
		{"with an equals sign", "a.sh", "helm template a . " + flagName + "=\"v1.31.4\"\n", 1, byHand},
		{"on the next line", "a.sh", "helm template a . " + flagName + " \\\n  v1.31.4\n", 1, "a.sh:1: " + byHand},
		{"in a list in Go", "a.go", "x := []string{\"" + flagName + "\", \"v1.31.4\"}\n", 1, byHand},
		{"in a list in Python", "a.py", "x = ['" + flagName + "', 'v1.31.4']\n", 1, byHand},
		{"in a list in YAML", "a.yaml", "args:\n  - " + flagName + "\n  - v1.31.4\n", 1, "a.yaml:2: " + byHand},
		{"in a comment", "a.sh", "  # " + flagName + " v1.31.4\n", 0, ""},
		{"in a document", "docs/a.txt", flagName + " v1.31.4\n", 0, ""},
		{"in a Markdown file", "a/README.md", flagName + " v1.31.4\n", 0, ""},
		{"a pack with another K3s", pack, packText("v1.30.1+k3s1"), 1, pack + ":4: a node of this pack gets K3s v1.30.1+k3s1"},
		{"no pack", pack, "", 2, "no default of k3s_version"},
		{"no version of a node", kubeversion.Manifest, "", 2, "the K3s version of a node"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, code := run(t, map[string]string{c.file: c.text}, nil)
			if code != c.code || !strings.Contains(got, c.want) {
				t.Errorf("exit %d, want %d with %q:\n%s", code, c.code, c.want, got)
			}
		})
	}
}

func TestAllowed(t *testing.T) {
	entry := map[string]string{"a.sh": "it proves a limit"}
	if got, code := run(t, map[string]string{"a.sh": flagName + " v1.31.0\n"}, entry); code != 0 {
		t.Errorf("an allowed file: exit %d:\n%s", code, got)
	}
	if got, code := run(t, map[string]string{"a.sh": "true\n"}, entry); code != 1 || !strings.Contains(got, "remove its entry") {
		t.Errorf("an entry without use: exit %d, want 1:\n%s", code, got)
	}
}

// The tree itself, with the entries of the guard.
func TestTheTree(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	files, err := listFiles(root)
	if err != nil {
		t.Skipf("no Git work tree: %v", err)
	}
	if lines, code := judge(root, files, allowed); code != 0 {
		t.Errorf("exit %d:\n%s", code, strings.Join(lines, "\n"))
	}
}
