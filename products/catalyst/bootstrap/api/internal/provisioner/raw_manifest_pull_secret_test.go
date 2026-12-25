// raw_manifest_pull_secret_test.go: every Pod that a plain manifest of
// clusters/_template runs from a first-party image names the pull Secret.
//
// A first-party image is ghcr.io/openova-io/<path>. A node may hold no login
// for the registry that serves it: the workers of a pack without a node
// registry map have none at any time (cloudinit_embedded_registry_test.go,
// packsWithoutRegistryMap), and after the cutover no node has one for the
// Sovereign's own registry. The Pod then has only its own credential, the
// Secret ghcr-pull, which clusters/_template/bootstrap-secrets/ghcr-pull.yaml
// creates in flux-system and bp-reflector copies into the other namespaces. A
// Pod that names no pull Secret stays in ImagePullBackOff there.
//
// tools/guards/cmd/pull-credentials holds the same rule for what the charts of
// the kit render. It reads Helm releases only, so it never sees a plain
// manifest that a Flux Kustomization applies.
package provisioner

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	firstPartyImage = "ghcr.io/openova-io/"
	pullSecretName  = "ghcr-pull"
)

type rawPodSpec struct {
	ImagePullSecrets []struct {
		Name string `yaml:"name"`
	} `yaml:"imagePullSecrets"`
	InitContainers []rawContainer `yaml:"initContainers"`
	Containers     []rawContainer `yaml:"containers"`
}

type rawContainer struct {
	Image string `yaml:"image"`
}

type rawWorkload struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		rawPodSpec `yaml:",inline"`
		Template   struct {
			Spec rawPodSpec `yaml:"spec"`
		} `yaml:"template"`
		JobTemplate struct {
			Spec struct {
				Template struct {
					Spec rawPodSpec `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		} `yaml:"jobTemplate"`
	} `yaml:"spec"`
}

// podSpec returns the Pod spec of a workload; ok is false for another kind.
func (w rawWorkload) podSpec() (spec rawPodSpec, ok bool) {
	switch w.Kind {
	case "Pod":
		return w.Spec.rawPodSpec, true
	case "CronJob":
		return w.Spec.JobTemplate.Spec.Template.Spec, true
	case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job":
		return w.Spec.Template.Spec, true
	}
	return rawPodSpec{}, false
}

// pullsWithoutSecret returns the first first-party image that spec runs
// without naming the pull Secret, or "", and whether it runs one at all.
func (s rawPodSpec) pullsWithoutSecret() (image string, firstParty bool) {
	for _, c := range append(append([]rawContainer{}, s.InitContainers...), s.Containers...) {
		if strings.HasPrefix(c.Image, firstPartyImage) {
			image, firstParty = c.Image, true
			break
		}
	}
	for _, p := range s.ImagePullSecrets {
		if p.Name == pullSecretName {
			return "", firstParty
		}
	}
	return image, firstParty
}

func TestRawManifests_FirstPartyPodsNameThePullSecret(t *testing.T) {
	root := filepath.Clean(filepath.Join(modulePath(t), "..", "..", ".."))
	judged := 0
	err := filepath.WalkDir(filepath.Join(root, "clusters", "_template"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".yaml" {
			return err
		}
		raw, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return err
		}
		if !bytes.Contains(raw, []byte(firstPartyImage)) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		for {
			var node yaml.Node
			if err := dec.Decode(&node); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				t.Errorf("%s holds a first-party image and is not YAML: %v", rel, err)
				return nil
			}
			var kind struct {
				Kind string `yaml:"kind"`
			}
			if err := node.Decode(&kind); err != nil {
				continue // not an object, so not a workload
			}
			if _, ok := (rawWorkload{Kind: kind.Kind}).podSpec(); !ok {
				continue
			}
			var w rawWorkload
			if err := node.Decode(&w); err != nil {
				t.Errorf("%s: %s: %v", rel, kind.Kind, err)
				continue
			}
			spec, _ := w.podSpec()
			image, firstParty := spec.pullsWithoutSecret()
			if firstParty {
				judged++
			}
			if image != "" {
				t.Errorf("%s: %s %s runs %s and names no imagePullSecrets %s: a node without a login for the registry is refused the image", rel, w.Kind, w.Metadata.Name, image, pullSecretName)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if judged == 0 {
		t.Fatal("no plain manifest of clusters/_template runs a first-party image: nothing was judged")
	}
}
