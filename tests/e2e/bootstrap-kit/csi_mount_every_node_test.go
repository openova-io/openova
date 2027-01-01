package bootstrapkit

// The two DaemonSets that mount a value of OpenBao into a Pod run on every node.
//
// The nightly scan starts one Pod on each node, whatever taint the node has,
// and that Pod mounts the key of the evidence store through the Secrets Store
// CSI driver and the OpenBao provider of the same node. On a node with a taint
// the provider did not tolerate the mount failed for the whole hour of the Job
// with: provider not found: provider "openbao".

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// cmnTolerates says whether the Pod spec tolerates every taint: a toleration
// with operator Exists that names no key and no effect.
func cmnTolerates(spec any) bool {
	for _, tol := range k86List(k86Get(spec, "tolerations")) {
		if k86Str(k86Get(tol, "operator")) == "Exists" && k86Str(k86Get(tol, "key")) == "" && k86Str(k86Get(tol, "effect")) == "" {
			return true
		}
	}
	return false
}

// TestCSIMountServesEveryNode renders the two charts as the kit installs them
// on each cloud.
func TestCSIMountServesEveryNode(t *testing.T) {
	helmBin := sov153Helm(t)
	root := repoRoot(t)
	dirs := ftbChartDirs(t, root)
	want := map[string]string{
		"bp-openbao":           "openbao-csi-provider",
		"bp-secrets-store-csi": "secrets-store-csi-secrets-store-csi-driver",
	}
	seen := map[string]int{}
	for _, r := range nbpReleases(t, root) {
		name, ok := want[r.chart]
		if !ok {
			continue
		}
		where := r.name + " (" + strings.Join(r.packs, ", ") + ")"
		ftbChartDeps(t, helmBin, dirs[r.chart])
		raw, err := yaml.Marshal(r.values)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := nbpTemplate(helmBin, kubeVersion(t), dirs[r.chart], file, r)
		if err != nil {
			t.Fatalf("%s: helm template: %v", where, err)
		}
		objs, err := k86PostRender(t, nbpDocs(t, where, out), r.renders)
		if err != nil {
			t.Fatalf("%s: the postRenderers fail: %v", where, err)
		}
		for _, o := range objs {
			if o["kind"] != "DaemonSet" || k86Str(k86Get(o, "metadata", "name")) != name {
				continue
			}
			seen[r.chart] += len(r.packs)
			if !cmnTolerates(nbpPodSpec(o)) {
				t.Errorf("%s: DaemonSet %s does not tolerate every taint (tolerations %v): on a tainted node no Pod can mount a value of OpenBao", where, name, k86Get(nbpPodSpec(o), "tolerations"))
			}
		}
	}
	for chart, name := range want {
		if seen[chart] != len(nbpPacks) {
			t.Errorf("%s: DaemonSet %s was rendered for %d of %d clouds", chart, name, seen[chart], len(nbpPacks))
		}
	}
}

// TestCSIMountRuleCanFail shows which tolerations the rule accepts.
func TestCSIMountRuleCanFail(t *testing.T) {
	for _, c := range []struct {
		name, spec string
		want       bool
	}{
		{"none", `{}`, false},
		{"the edge taint alone", `{tolerations: [{key: catalyst.openova.io/edge, operator: Equal, value: "true", effect: NoSchedule}]}`, false},
		{"one effect alone", `{tolerations: [{operator: Exists, effect: NoSchedule}]}`, false},
		{"every taint", `{tolerations: [{operator: Exists}]}`, true},
	} {
		var spec map[string]any
		if err := yaml.Unmarshal([]byte(c.spec), &spec); err != nil {
			t.Fatal(err)
		}
		if got := cmnTolerates(spec); got != c.want {
			t.Errorf("%s: %t, want %t", c.name, got, c.want)
		}
	}
}
