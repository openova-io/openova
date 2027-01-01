// Package kubeversion reads the Kubernetes version of a Sovereign from the one file that names
// the K3s of a node: k3sVersion of infra/node-content/manifest.yaml. A guard that renders a chart
// gives it to Helm, whose own built-in version is no Sovereign's.
package kubeversion

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

// Manifest is the file, relative to the root of a tree.
const Manifest = "infra/node-content/manifest.yaml"

var line = regexp.MustCompile(`(?m)^k3sVersion: ((v[0-9]+\.[0-9]+\.[0-9]+)\+k3s[0-9]+)$`)

// K3s returns the K3s release of a node (v1.31.4+k3s1) and its Kubernetes version (v1.31.4).
func K3s(root string) (k3s, kube string, err error) {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(Manifest))) // #nosec G304 -- a fixed file of the tree under judgement
	if err != nil {
		return "", "", fmt.Errorf("the K3s version of a node: %w", err)
	}
	m := line.FindSubmatch(b)
	if m == nil {
		return "", "", fmt.Errorf("%s names no k3sVersion such as v1.31.4+k3s1", Manifest)
	}
	return string(m[1]), string(m[2]), nil
}

// Of returns the Kubernetes version a render of the tree names.
func Of(root string) (string, error) {
	_, kube, err := K3s(root)
	return kube, err
}
