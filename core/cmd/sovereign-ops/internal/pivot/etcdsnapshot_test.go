package pivot

import (
	"context"
	"strings"
	"testing"
)

// snapshotStatus is the key of the status ConfigMap with the warning.
const snapshotStatus = "etcdSnapshots.warning"

// lacksSnapshots names the first thing s does not say of the etcd snapshots:
// the nodes, the file, what the end of the old key ends, and what restores it.
func lacksSnapshots(s string) string {
	for _, w := range []string{"region " + selfFix + ": cp-a; region " + peerID + ": cp-b, cp-c", "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml",
		"once the key is deleted, the etcd snapshots stay on the nodes' own disks and none reaches the bucket",
		"put the key pair of secret/catalyst/cloud/huawei/sovereign into etcd-s3-access-key and etcd-s3-secret-key",
		"restart k3s, take a snapshot by hand with k3s etcd-snapshot save and see it arrive under etcd/<region>/ in the bucket; only then record the node with: kubectl annotate node <node> --overwrite catalyst.openova.io/etcd-snapshot-key=" + pairMark(newKeyFix)} {
		if !strings.Contains(s, w) {
			return w
		}
	}
	return ""
}

// firstBootNodes makes the regions of w, their nodes as first boot leaves them.
func firstBootNodes(w *world) {
	_, _ = w.upRegions(&w.upLog)(context.Background(), nil, kit{self: selfFix, regions: []string{selfFix, peerID}})
	w.up[selfFix].firstBoot, w.up[peerID].firstBoot = true, true
	w.up[selfFix].cpNodes = map[string]string{"cp-a": ""}
	w.up[peerID].cpNodes = map[string]string{"cp-c": pairMark(ownKeyFix), "cp-b": ""}
}

// TestSuppliedRotationWarnsOfTheEtcdSnapshots: a rotation to a key the owner
// supplies finishes, and its evidence, the status ConfigMap and the message
// that the cloud still takes the old key say which nodes stop uploading their
// etcd snapshots when the old key is deleted, and what restores the upload.
func TestSuppliedRotationWarnsOfTheEtcdSnapshots(t *testing.T) {
	w, id, clock := newRotWorld(t, "supplied")
	firstBootNodes(w)
	must(t, w.put(context.Background(), w.ownPath()+"-next", map[string]interface{}{"credentials": newKeyFix}))
	id.probeCode, id.probe = 0, `{"accepted":true}`
	_, code, err := w.rotate(id, clock, "credential-rotation-a")
	if code != 75 || !strings.Contains(err.Error(), "OldCredentialStillValid") {
		t.Fatalf("the old key is not deleted yet: exit code %d, %v", code, err)
	}
	for what, s := range map[string]string{"message": err.Error(), "status": w.status()[snapshotStatus], "status of the rotation": w.status()[keyRotationError]} {
		if l := lacksSnapshots(s); l != "" || strings.Contains(s, newKeyFix["secret_key"]) {
			t.Errorf("the %s lacks %q or holds the key: %q", what, l, s)
		}
	}

	id.probeCode, id.probe = 3, ""
	ev, code, err := w.rotate(id, clock, "credential-rotation-a")
	if code != 0 {
		t.Fatalf("a rotation in mode supplied must finish: %v", err)
	}
	if l := lacksSnapshots(strings.Join(ev, "\n")); l != "" {
		t.Errorf("the evidence lacks %q: %q", l, ev)
	}
	if l := lacksSnapshots(w.status()[snapshotStatus]); l != "" {
		t.Errorf("the status lacks %q: %v", l, w.status())
	}
}

// TestMintedRotationKeepsTheKeyOfTheEtcdSnapshots: a rotation that mints its key
// does not revoke the old one while a control-plane node still uploads its
// etcd snapshots with it, and names the nodes; once each is marked, the next
// run resumes the rotation, revokes the old key and clears the warning.
func TestMintedRotationKeepsTheKeyOfTheEtcdSnapshots(t *testing.T) {
	w, id, clock := newRotWorld(t, "minted")
	firstBootNodes(w)
	_, code, err := w.rotate(id, clock, "credential-rotation-a")
	if code != 75 || !strings.Contains(err.Error(), "the old key is not revoked and stays valid: ") || strings.Contains(strings.Join(id.calls, " "), "revoke") {
		t.Fatalf("exit code %d, %v, calls %v", code, err, id.calls)
	}
	if l := lacksSnapshots(err.Error()); l != "" {
		t.Errorf("the refusal lacks %q: %v", l, err)
	}
	if l := lacksSnapshots(w.status()[snapshotStatus]); l != "" {
		t.Errorf("the status lacks %q: %v", l, w.status())
	}
	for _, u := range w.up {
		for n := range u.cpNodes {
			u.cpNodes[n] = pairMark(newKeyFix)
		}
	}
	ev, code, err := w.rotate(id, clock, "credential-rotation-b")
	if code != 0 || strings.Count(strings.Join(id.calls, " "), "revoke") != 1 || strings.Count(strings.Join(id.calls, " "), "rotate") != 1 {
		t.Fatalf("every node marked: exit code %d, %v, calls %v", code, err, id.calls)
	}
	if s := w.status()[snapshotStatus]; s != "" || strings.Contains(strings.Join(ev, "\n"), "etcd") {
		t.Errorf("the warning stays: %q, %q", s, ev)
	}
}
