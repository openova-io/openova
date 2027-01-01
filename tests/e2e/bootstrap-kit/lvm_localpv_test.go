package bootstrapkit

// The storage driver of the provider pack given-server: LVM LocalPV on the
// machine's own disks, wrapped as bp-lvm-localpv. The render holds the upstream
// chart its values pin, images by digest only, no front door, and the one
// default class on the volume group the machine's preparation makes. Slot 55f
// is listed by the overlay of given-server only; that is held by
// provider_pack_cld144_test.go.

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	lvmChartDir = "platform/lvm-localpv/chart"
	lvmRelease  = "lvm-localpv"
	lvmUpstream = "lvm-localpv-1.10.1.tgz"
	lvmSlot     = "clusters/_template/bootstrap-kit/55f-bp-lvm-localpv.yaml"
)

// lvmRender renders the Blueprint with a values file, the chart's dependency
// built first.
func lvmRender(t *testing.T, values string) []map[string]any {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	dir := filepath.Join(repoRoot(t), lvmChartDir)
	ensureChartDeps(t, helmBin, dir)
	docs, err := n184Render(helmBin, dir, lvmRelease, "kube-system", values)
	if err != nil {
		t.Fatalf("%s: helm template with %s: %v", lvmChartDir, filepath.Base(values), err)
	}
	return docs
}

// lvmSlotValues writes the values slot 55f sets, the pack's keys substituted
// as Flux's post-build substitution does, into a file of the test.
func lvmSlotValues(t *testing.T, vars map[string]string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(lvmSlot))) //nolint:gosec // a file of this repository, named by the test
	if err != nil {
		t.Fatal(err)
	}
	text, err := hccSubstitute(string(raw), vars)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := hccDecode(text)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Spec.ReleaseName != lvmRelease || rel.Spec.TargetNamespace != "kube-system" {
		t.Errorf("slot 55f: releaseName %q in %q, want %s in kube-system (the release the volumes of a running machine belong to)", rel.Spec.ReleaseName, rel.Spec.TargetNamespace, lvmRelease)
	}
	vals, err := yaml.Marshal(rel.Spec.Values)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "slot-55f-values.yaml")
	if err := os.WriteFile(file, vals, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// TestLvmLocalpvUpstreamByDigestImagesByDigestNoFrontDoor holds: the upstream
// chart archive is the one whose digest the values pin, every image is by
// digest, and no Service of type NodePort or LoadBalancer is rendered.
func TestLvmLocalpvUpstreamByDigestImagesByDigestNoFrontDoor(t *testing.T) {
	dir := filepath.Join(repoRoot(t), lvmChartDir)
	docs := lvmRender(t, filepath.Join(dir, "ci", "nodeport-render-values.yaml"))
	archive, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "charts", lvmUpstream)))
	if err != nil {
		t.Fatalf("the upstream chart archive: %v", err)
	}
	sum := sha256.Sum256(archive)
	values, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "values.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(values), "sha256:"+hex.EncodeToString(sum[:])) {
		t.Errorf("values.yaml does not pin the digest of %s (sha256:%s)", lvmUpstream, hex.EncodeToString(sum[:]))
	}
	containers := awsContainers(docs)
	if len(containers) == 0 {
		t.Error("the enabled render has no container")
	}
	for _, ct := range containers {
		image, _ := ct["image"].(string)
		if !strings.Contains(image, "@sha256:") {
			t.Errorf("container %v has image %q, not by digest", ct["name"], image)
		}
	}
	for _, d := range docs {
		if d["kind"] != "Service" {
			continue
		}
		spec, _ := d["spec"].(map[string]any)
		if typ, _ := spec["type"].(string); typ == "NodePort" || typ == "LoadBalancer" {
			meta, _ := d["metadata"].(map[string]any)
			t.Errorf("Service %v is of type %s", meta["name"], typ)
		}
	}
}

// TestLvmLocalpvOffUntilItsSlotTurnsItOn holds that the chart's own values
// render nothing: only slot 55f, which the overlay of given-server alone lists,
// turns the driver and its class on.
func TestLvmLocalpvOffUntilItsSlotTurnsItOn(t *testing.T) {
	docs := lvmRender(t, filepath.Join(repoRoot(t), lvmChartDir, "values.yaml"))
	for _, d := range docs {
		meta, _ := d["metadata"].(map[string]any)
		t.Errorf("the render with the chart's own values holds %v %v", d["kind"], meta["name"])
	}
}

// TestLvmLocalpvSlotGivesTheDefaultClassOnTheVolumeGroup holds the class slot
// 55f installs, with the name the pack's module writes as the default storage
// class: the one default class, on the volume group kube-data, thin, ext4,
// expandable, bound only when the first consumer is scheduled (a volume lies on
// the disks of the node its Pod runs on).
func TestLvmLocalpvSlotGivesTheDefaultClassOnTheVolumeGroup(t *testing.T) {
	docs := lvmRender(t, lvmSlotValues(t, map[string]string{"SOVEREIGN_CNPG_STORAGE_CLASS": "lvm-data"}))
	want := map[string]any{"storage": "lvm", "volgroup": "kube-data", "fsType": "ext4", "thinProvision": "yes"}
	defaults := 0
	for _, d := range docs {
		if d["kind"] != "StorageClass" {
			continue
		}
		meta, _ := d["metadata"].(map[string]any)
		ann, _ := meta["annotations"].(map[string]any)
		if ann["storageclass.kubernetes.io/is-default-class"] != "true" {
			continue
		}
		defaults++
		if meta["name"] != "lvm-data" {
			t.Errorf("the default class is %v, want lvm-data", meta["name"])
		}
		if d["provisioner"] != "local.csi.openebs.io" {
			t.Errorf("default class %v: provisioner %v, want local.csi.openebs.io", meta["name"], d["provisioner"])
		}
		params, _ := d["parameters"].(map[string]any)
		for k, v := range want {
			if params[k] != v {
				t.Errorf("default class %v: parameter %s is %v, want %v", meta["name"], k, params[k], v)
			}
		}
		if d["volumeBindingMode"] != "WaitForFirstConsumer" || d["allowVolumeExpansion"] != true || d["reclaimPolicy"] != "Delete" {
			t.Errorf("default class %v: volumeBindingMode %v, allowVolumeExpansion %v, reclaimPolicy %v; want WaitForFirstConsumer, true, Delete",
				meta["name"], d["volumeBindingMode"], d["allowVolumeExpansion"], d["reclaimPolicy"])
		}
	}
	if defaults != 1 {
		t.Errorf("the render with the values of slot 55f holds %d default storage classes, want exactly 1", defaults)
	}
	if len(awsContainers(docs)) == 0 {
		t.Error("the render with the values of slot 55f has no container: the driver is off")
	}
}
