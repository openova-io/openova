package pivot

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
)

// The cloud values of a region of another provider than the primary's: its
// own pack's map, filled from its own Secrets, never the primary's key.
const (
	peerAccessFix = "peer-access-fixture"
	peerSecretFix = "peer-secret-fixture"
	awsValuesFix  = "values:\n  - input: object_storage_access_key\n    readers: [cluster-autoscaler/cloud-credential]\n  - input: object_storage_secret_key\n    readers: [machine-ops/cloud-credential]\n"
)

// mixedWorld is a Sovereign whose own region runs huawei and whose peer region
// runs aws: the aws pack of the fetched tree has the map awsMap ("" leaves it
// out), and the peer region's Secret flux-system/object-storage holds its own
// bucket key pair. The custody bundle holds the aws run in a folder of its own.
func mixedWorld(w *world, awsMap string) {
	w.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = regionsFix("huawei", "aws")
	w.packs = map[string]map[string]string{"aws": {"main.tf": "# the aws pack\n", "variables.tf": packFile(w.t, "aws", "variables.tf"), "profile.yaml": awsProfile(w.t)}}
	w.addCustody(map[string][]byte{awsFolder + "terraform.tfstate": stateDoc(awsLineage, 5, 2), awsFolder + varsName: awsTfvars()})
	if awsMap != "" {
		w.packs["aws"]["workspaces/cloud-values.yaml"] = awsMap
	}
	clock := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	w.up = map[string]*upRegion{selfFix: newUpRegion(selfFix, &clock, &w.upLog), peerID: newUpRegion(peerID, &clock, &w.upLog)}
	w.up[peerID].setSeed(peerAccessFix, peerSecretFix)
}

// TestRegionValuesOfTheirOwnProvider: the hand-over writes each region's cloud
// values from that region's own provider. The aws region gets the aws
// region's own values, never the huawei key of the primary.
func TestRegionValuesOfTheirOwnProvider(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	mixedWorld(w, awsValuesFix)
	ev, err := w.run()
	must(t, err)
	if len(ev) != 5 || !strings.Contains(ev[3], "cloud values in 2 regions: 4 written, 0 in place") {
		t.Errorf("evidence %q", ev)
	}
	for path, v := range map[string]string{
		cloudvalues.ReaderPath("cluster-autoscaler/cloud-credential"): ownKeyFix["access_key"],
		cloudvalues.ReaderPath("machine-ops/cloud-credential"):        ownKeyFix["secret_key"],
	} {
		if got, _ := w.kv[path][cloudvalues.Key].(string); got != v {
			t.Errorf("the huawei region's %s does not hold the huawei key's value", path)
		}
	}
	for path, v := range map[string]string{
		cloudvalues.ReaderPath("cluster-autoscaler/cloud-credential"): peerAccessFix,
		cloudvalues.ReaderPath("machine-ops/cloud-credential"):        peerSecretFix,
	} {
		got, _ := w.peer[path][cloudvalues.Key].(string)
		if got == ownKeyFix["access_key"] || got == ownKeyFix["secret_key"] {
			t.Errorf("the aws region's %s holds the huawei key of the primary", path)
		} else if got != v {
			t.Errorf("the aws region's %s holds %q, not its own bucket key", path, got)
		}
	}

	// The same values in place in both regions are not written again, and the
	// check of a later run finds them.
	again := newWorld(t, "huawei", "supplied")
	again.setOwnKey(ownKeyFix)
	mixedWorld(again, awsValuesFix)
	for path, kv := range w.kv {
		if strings.HasPrefix(path, "openova/apps/") {
			again.kv[path] = kv
		}
	}
	for path, kv := range w.peer {
		again.peer[path] = kv
	}
	ev, err = again.run()
	must(t, err)
	if len(ev) != 5 || !strings.Contains(ev[3], "cloud values in 2 regions: 0 written, 4 in place") {
		t.Errorf("a run over the values in place: evidence %q", ev)
	}
}

// TestRegionValuesForeignPackWithoutMap: a region whose own pack has no map of
// cloud values gets none, and the evidence names it; it never gets the
// primary's map filled with the primary's key.
func TestRegionValuesForeignPackWithoutMap(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	mixedWorld(w, "")
	ev, err := w.run()
	must(t, err)
	if len(w.peer) != 0 {
		t.Errorf("the aws region, whose pack has no map, holds %d values: %v", len(w.peer), w.peer)
	}
	if len(ev) != 5 || !strings.Contains(ev[3], "region "+peerID+" runs aws, whose pack has no map of cloud values") ||
		!strings.Contains(ev[3], "cloud values in 1 regions: 2 written, 0 in place") {
		t.Errorf("evidence %q", ev)
	}
}

// TestRegionValuesRefused: a region the kit names no provider of, or whose own
// bucket key pair is not in its Secret, stops the run before a value is
// written to it.
func TestRegionValuesRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		prep func(*world)
		want string
	}{
		{"a region without a provider", func(w *world) {
			w.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = `[{"cloudRegion":"` + selfFix + `","provider":"huawei"},{"cloudRegion":"` + peerID + `"}]`
		}, "names no provider of region " + peerID},
		{"the own region of another provider", func(w *world) {
			w.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = regionsFix("aws", "huawei")
		}, "SOVEREIGN_REGIONS_JSON names provider aws for the own region " + selfFix},
		{"a provider that is not a pack", func(w *world) {
			w.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = regionsFix("huawei", "../aws")
		}, "is not the name of a provider pack"},
		{"no bucket key in the region", func(w *world) {
			mixedWorld(w, awsValuesFix)
			delete(w.up[peerID].data[bucketCopy], "s3-secret-key")
		}, "region " + peerID + ": the Secret " + bucketCopy + " holds no s3-secret-key"},
		{"an input the region's pack does not write", func(w *world) {
			mixedWorld(w, "values:\n  - input: aws_secret_key\n    readers: [machine-ops/cloud-credential]\n")
		}, "the input aws_secret_key of the aws map is neither a bucket value nor a key of the Secret flux-system/cloud-credentials"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			w.setOwnKey(ownKeyFix)
			c.prep(w)
			_, err := w.run()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if len(w.peer) != 0 {
				t.Errorf("the peer region holds %d values after a refusal", len(w.peer))
			}
		})
	}
}

// TestRotationLeavesForeignRegions: a rotation of the huawei key writes the
// new key into the huawei regions alone: the aws region's bootstrap Secret
// and its cloud values are its own provider's, and the rotation leaves them.
func TestRotationLeavesForeignRegions(t *testing.T) {
	w, id, clock := newRotWorld(t, "minted")
	mixedWorld(w, awsValuesFix)
	ev, code, err := w.rotate(id, clock, "credential-rotation-a")
	if err != nil || code != 0 {
		t.Fatalf("exit code %d, error %v", code, err)
	}
	if !strings.Contains(strings.Join(ev, "\n"), "region "+peerID+" runs aws") {
		t.Errorf("the evidence does not name the region of another provider: %q", ev)
	}
	for _, l := range w.upLog {
		if l == peerID+" update" {
			t.Errorf("the rotation wrote the huawei key into the bootstrap Secret of the aws region: %v", w.upLog)
		}
	}
	if got := w.up[peerID].data[bringUpSecret]["huawei-ak"]; got != bootKey["access_key"] {
		t.Errorf("the aws region's bootstrap Secret holds %q", got)
	}
	// The same for the object storage: the huawei region's signs with the
	// rotated key, the aws region's has a pair of its own.
	if ak := newKeyFix["access_key"]; w.up[selfFix].storageOn() != ak+" "+ak+" "+ak {
		t.Errorf("the huawei region's object storage holds %s, not the new key", w.up[selfFix].storageOn())
	}
	if ak := peerAccessFix; w.up[peerID].storageOn() != ak+" "+ak+" "+ak || strings.Contains(strings.Join(w.upLog, "|"), peerID+" seed") {
		t.Errorf("the rotation touched the aws region's object storage: it holds %s; %v", w.up[peerID].storageOn(), w.upLog)
	}
	if got := w.up[selfFix].data[bringUpSecret]["huawei-ak"]; got != newKeyFix["access_key"] {
		t.Errorf("the huawei region's bootstrap Secret holds %q, not the new key", got)
	}
	for path, kv := range w.peer {
		if s, _ := kv[cloudvalues.Key].(string); s == newKeyFix["access_key"] || s == newKeyFix["secret_key"] {
			t.Errorf("the rotation wrote the huawei key to the aws region's %s", path)
		}
	}
	if s, _ := w.kv[cloudvalues.ReaderPath("machine-ops/cloud-credential")][cloudvalues.Key].(string); s != newKeyFix["secret_key"] {
		t.Errorf("the huawei region's reader does not carry the new key")
	}
}

// TestObjectStorageFields: which key a pack's object storage signs with, as the
// packs of the repository write it: huawei's with the account's key, hetzner's
// with a pair the owner supplies beside the token, aws's with one its module
// creates for the bucket alone.
func TestObjectStorageFields(t *testing.T) {
	for prov, want := range map[string]map[string]string{
		"huawei":  {bringup.StorageAccessKey: "access_key", bringup.StorageSecretKey: "secret_key"},
		"hetzner": {bringup.StorageAccessKey: "object_storage_access_key", bringup.StorageSecretKey: "object_storage_secret_key"},
		"aws":     {}, "local": {}, "given-server": {},
	} {
		got, err := packObjectStorageFields(filepath.Join(repoRoot, "infra", "providers", prov), prov)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v %v, want %v", prov, got, err, want)
		}
	}
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "profile.yaml"), []byte("spec: {credentials: {fields: [{key: access_key}, {key: secret_key}]}}\n"), 0o600))
	for tf, want := range map[string]string{
		"object_storage_access_key = var.p_access_key\nobject_storage_secret_key = x.y.secret\n":         "takes one part of the object storage's key pair",
		"object_storage_access_key = var.p_access_key\n  object_storage_access_key = var.p_secret_key\n": "gives the object storage's access-key as var.p_access_key and as var.p_secret_key",
	} {
		must(t, os.WriteFile(filepath.Join(dir, "main.tf"), []byte(tf), 0o600))
		if _, err := packObjectStorageFields(dir, "p"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", tf, err, want)
		}
	}
	// The record parent-release reads.
	st := map[string]string{KeyObjectStorageFields: `{"access-key":"a","secret-key":"s"}`}
	if f, err := ObjectStorageFields(st); err != nil || ObjectStoragePair(f, map[string]string{"a": "1", "s": "2"})[bringup.StorageSecretKey] != "2" || ObjectStoragePair(f, map[string]string{"a": "1"}) != nil {
		t.Errorf("the record: %v %v", f, err)
	}
	for _, raw := range []string{"", "[]", "null", `{"access-key":"a"}`} {
		if _, err := ObjectStorageFields(map[string]string{KeyObjectStorageFields: raw}); err == nil {
			t.Errorf("the record %q is taken", raw)
		}
	}
	if f, err := ObjectStorageFields(map[string]string{KeyObjectStorageFields: "{}"}); err != nil || ObjectStoragePair(f, map[string]string{"a": "1"}) != nil {
		t.Errorf("a pack with a pair of its own: %v %v", f, err)
	}
}
