package kubeversion

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOf(t *testing.T) {
	for _, c := range []struct{ name, text, want string }{
		{"the version", "contentVersion: v1.31.4-k3s1-2\nk3sVersion: v1.31.4+k3s1\n\nfetchImage: x\n", "v1.31.4"},
		{"no line", "contentVersion: v1.31.4-k3s1-2\n", ""},
		{"no K3s release", "k3sVersion: v1.31.4\n", ""},
		{"no version", "k3sVersion: latest\n", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, Manifest)
			if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(c.text), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := Of(root)
			if got != c.want || (err == nil) != (c.want != "") {
				t.Errorf("Of = %q, %v; want %q", got, err, c.want)
			}
		})
	}
	if got, err := Of(t.TempDir()); err == nil {
		t.Errorf("Of of a tree without the file = %q, want an error", got)
	}
}
