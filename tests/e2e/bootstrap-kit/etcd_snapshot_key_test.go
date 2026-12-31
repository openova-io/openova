package bootstrapkit

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A control-plane node uploads its etcd snapshots with the key pair that first boot
// gave it. Where that pair is a credential of the cloud, a new cloud key must reach every
// node (ADR-0060, decision 3), so the pack switches the Plan etcd-snapshot-key on; where
// the pair is one of the pack's own, nothing ever replaces it with the cloud key, and the
// Plan stays off. sovereign-ops reads the same two lines of main.tf.
func TestEtcdSnapshotKeyPlanFollowsThePacksStorageKey(t *testing.T) {
	root, tree := repoRoot(t), ppRead(t)
	storage := regexp.MustCompile(`(?m)^\s*object_storage_(?:access|secret)_key\s*=\s*var\.([a-z0-9_]+)\s*$`)
	packs, err := filepath.Glob(filepath.Join(root, "infra", "providers", "*", "profile.yaml"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("no provider packs: %v", err)
	}
	switched := 0
	for _, profile := range packs {
		dir := filepath.Dir(profile)
		pack := filepath.Base(dir)
		var p struct {
			Spec struct {
				Credentials struct {
					Fields []struct {
						Key string `yaml:"key"`
					} `yaml:"fields"`
				} `yaml:"credentials"`
			} `yaml:"spec"`
		}
		raw, err := os.ReadFile(filepath.Clean(profile))
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(raw, &p); err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		tf, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "main.tf")))
		if err != nil {
			t.Fatal(err)
		}
		cloudKey := false
		for _, m := range storage.FindAllStringSubmatch(string(tf), -1) {
			for _, f := range p.Spec.Credentials.Fields {
				cloudKey = cloudKey || slices.Contains([]string{m[1], strings.TrimPrefix(m[1], pack+"_")}, f.Key)
			}
		}

		enabled := false
		doc := ppProviders + "/" + pack + "/values/provider-values-bp-system-upgrade-controller.yaml"
		if f, ok := tree[doc]; ok {
			var cm struct {
				Data map[string]string `yaml:"data"`
			}
			var values struct {
				Key struct {
					Enabled bool `yaml:"enabled"`
				} `yaml:"etcdSnapshotKey"`
			}
			if err := yaml.Unmarshal(f.Data, &cm); err != nil {
				t.Fatalf("%s: %v", doc, err)
			}
			if err := yaml.Unmarshal([]byte(cm.Data["values.yaml"]), &values); err != nil {
				t.Fatalf("%s: %v", doc, err)
			}
			enabled = values.Key.Enabled
		}
		if enabled != cloudKey {
			t.Errorf("pack %s: the etcd snapshots sign with a credential of the cloud: %v, and %s switches the Plan etcd-snapshot-key on: %v", pack, cloudKey, doc, enabled)
		}
		if enabled {
			switched++
		}
	}
	if switched == 0 {
		t.Error("no pack switches the Plan on: this test read nothing")
	}

	// The slot's own values win over the pack's document, so it must not hold the switch.
	slot, err := os.ReadFile(filepath.Clean(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "04a-bp-system-upgrade-controller.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`(?m)^\s*etcdSnapshotKey:`).Match(slot) {
		t.Error("slot 04a sets etcdSnapshotKey, which hides the pack's document")
	}
}
