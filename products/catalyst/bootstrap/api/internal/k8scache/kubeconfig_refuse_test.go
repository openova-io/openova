package k8scache

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigrules"
)

const storedKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user:
    token: inline
`

// A stored kubeconfig that reads a file is left out at start-up and refused by
// AddCluster; the good file beside it still loads.
func TestStoredKubeconfigThatNamesAFileIsNotLoaded(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.yaml")
	for path, doc := range map[string]string{
		filepath.Join(dir, "good.yaml"): storedKubeconfig,
		bad:                             strings.Replace(storedKubeconfig, "token: inline", "tokenFile: /some/file", 1),
	} {
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	refs, err := LoadClustersFromDir(quietLogger(), dir)
	if err != nil {
		t.Fatalf("LoadClustersFromDir: %v", err)
	}
	if len(refs) != 1 || refs[0].ID != "good" {
		t.Fatalf("clusters = %+v, want only good", refs)
	}

	f, err := NewFactory(Config{Logger: quietLogger()})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	defer f.Stop()
	if err := f.AddCluster(ClusterRef{ID: "bad", KubeconfigPath: bad}); !errors.Is(err, kubeconfigrules.ErrRefused) {
		t.Fatalf("AddCluster error = %v, want ErrRefused", err)
	}
	if containsClusterID(f.Clusters(), "bad") {
		t.Fatal("the refused cluster is registered")
	}
}
