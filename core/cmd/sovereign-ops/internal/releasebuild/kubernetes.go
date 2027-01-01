package releasebuild

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"sigs.k8s.io/yaml"
)

// k3sRe is a k3s release; its first group is the Kubernetes version of it.
var k3sRe = regexp.MustCompile(`^(v[0-9]+\.[0-9]+\.[0-9]+)\+k3s[0-9]+$`)

// readK3s reads the k3s that the nodes of a Sovereign get from
// nodeContentManifest, the one place that states it, and the Kubernetes version
// of it. A tree without one is an error: helm would then render for the version
// it was built with, which no Sovereign runs.
func readK3s(tree string) (k3s, kube string, err error) {
	b, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(nodeContentManifest))) // #nosec G304 -- a file of the source tree
	if err != nil {
		return "", "", fmt.Errorf("the k3s version of a node: %w", err)
	}
	var m struct {
		K3sVersion string `json:"k3sVersion"`
	}
	if err := yaml.Unmarshal(b, &m); err != nil {
		return "", "", fmt.Errorf("%s: %w", nodeContentManifest, err)
	}
	v := k3sRe.FindStringSubmatch(m.K3sVersion)
	if v == nil {
		return "", "", fmt.Errorf("%s: k3sVersion must be a k3s release such as v1.31.4+k3s1, not %q", nodeContentManifest, m.K3sVersion)
	}
	return v[0], v[1], nil
}

// setK3s makes each value set of tree name the k3s of readK3s, whatever its
// files say, and returns the Kubernetes version of it: the kit is read, the
// charts are rendered and the release is described for the nodes a Sovereign
// gets.
func setK3s(tree string, sets []map[string]string) (string, error) {
	k3s, kube, err := readK3s(tree)
	if err != nil {
		return "", err
	}
	for _, vars := range sets {
		vars["K3S_VERSION"] = k3s
	}
	return kube, nil
}
