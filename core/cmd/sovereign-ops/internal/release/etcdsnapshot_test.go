package release

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

// snapshotStatus is the key of the status ConfigMap with the warning.
const snapshotStatus = "etcdSnapshots.warning"

// snapshotWords are what a person must read before the bootstrap key is gone:
// the nodes, the file, what the deletion ends, and what restores it.
var snapshotWords = []string{"region r1: r1-cp1; region r2: r2-cp1, r2-cp2", "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml",
	"once the key is deleted, the etcd snapshots stay on the nodes' own disks and none reaches the bucket",
	"put the key pair of secret/catalyst/cloud/huawei/sovereign into etcd-s3-access-key and etcd-s3-secret-key",
	"restart k3s, take a snapshot by hand with k3s etcd-snapshot save and see it arrive under etcd/<region>/ in the bucket; only then record the node with: kubectl annotate node <node> --overwrite catalyst.openova.io/etcd-snapshot-key="}

func lacks(s string) string {
	for _, w := range snapshotWords {
		if !strings.Contains(s, w) {
			return w
		}
	}
	return ""
}

// firstBootNodes are the nodes as first boot leaves them: no mark, or the mark
// of a key pair other than the own key's.
func (f *fixture) firstBootNodes() {
	f.own.firstBoot, f.peer.firstBoot = true, true
	f.own.cpNodes = map[string]string{"r1-cp1": ""}
	f.peer.cpNodes = map[string]string{"r2-cp2": "the-fingerprint-of-another-pair", "r2-cp1": ""}
}

// TestSuppliedKeyWarnsOfTheEtcdSnapshots: in mode supplied the hand-over does
// not refuse, but the message that the bootstrap key may be deleted, the status
// ConfigMap and the evidence of the step say that the deletion ends the upload
// of the etcd snapshots, on which nodes, and what restores it. Once the nodes
// are marked, the warning goes.
func TestSuppliedKeyWarnsOfTheEtcdSnapshots(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "supplied")
	f.firstBootNodes()
	_, err := run(ctx, f.cfg, f.d)
	if !errors.Is(err, rotation.ErrOldCredentialStillValid) {
		t.Fatalf("run: %v", err)
	}
	if w := lacks(err.Error()); w != "" || strings.Contains(err.Error(), "may now be deleted") {
		t.Errorf("the message to the person lacks %q or says the key may be deleted: %v", w, err)
	}
	if w := lacks(f.status()[snapshotStatus]); w != "" {
		t.Errorf("the status ConfigMap lacks %q: %q", w, f.status()[snapshotStatus])
	}
	if strings.Contains(err.Error(), "own-sk") || strings.Contains(f.status()[snapshotStatus], "own-sk") {
		t.Errorf("the warning holds the key")
	}

	// The person deleted the key: the hand-over finishes, and both still say it.
	f.identity.revoked = true
	ev, err := run(ctx, f.cfg, f.d)
	if err != nil {
		t.Fatalf("a hand-over in mode supplied must finish: %v", err)
	}
	if w := lacks(strings.Join(ev, "\n")); w != "" {
		t.Errorf("the evidence lacks %q: %q", w, ev)
	}
	if w := lacks(f.status()[snapshotStatus]); w != "" {
		t.Errorf("the finished hand-over's status lacks %q: %q", w, f.status()[snapshotStatus])
	}

	// Nodes whose file was rewritten and marked: no warning, and a stale one goes.
	f = newFixture(t, "supplied")
	f.own.cms[statusKey][snapshotStatus] = "stale"
	_, err = run(ctx, f.cfg, f.d)
	if !errors.Is(err, rotation.ErrOldCredentialStillValid) || strings.Contains(err.Error(), "etcd") || !strings.Contains(err.Error(), "may now be deleted") {
		t.Errorf("every node marked: %v", err)
	}
	if s, ok := f.status()[snapshotStatus]; ok {
		t.Errorf("the status keeps the warning %q", s)
	}
}

// TestMintedKeyIsNotRevokedUnderTheEtcdSnapshots: in mode minted no person
// stands between the step and the loss: the bootstrap key is not revoked while
// a control-plane node still uploads its snapshots with it. The next run, with
// every node marked, revokes it.
func TestMintedKeyIsNotRevokedUnderTheEtcdSnapshots(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	f.firstBootNodes()
	_, err := run(ctx, f.cfg, f.d)
	if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "the bootstrap key is not revoked and stays valid: ") {
		t.Fatalf("run: %v", err)
	}
	if w := lacks(err.Error()); w != "" {
		t.Errorf("the refusal lacks %q: %v", w, err)
	}
	if w := lacks(f.status()[snapshotStatus]); w != "" {
		t.Errorf("the status lacks %q: %q", w, f.status()[snapshotStatus])
	}
	if f.identity.revoked || strings.Contains(strings.Join(f.identity.calls, " "), "revoke") || f.calls != 0 {
		t.Fatalf("the key was revoked or the parent released: %v, %d", f.identity.calls, f.calls)
	}
	own := bringup.Fingerprint(map[string]string{bringup.StorageAccessKey: "own-ak", bringup.StorageSecretKey: "own-sk"})
	for _, c := range []*fakeCluster{f.own, f.peer} {
		for n := range c.cpNodes {
			c.cpNodes[n] = own
		}
	}
	if _, err := run(ctx, f.cfg, f.d); err != nil || !f.identity.revoked {
		t.Fatalf("every node marked: %v, %v", err, f.identity.calls)
	}

	// A region whose nodes are not known holds the revoke back as well.
	f = newFixture(t, "minted")
	f.peer.firstBoot, f.peer.cpNodes = true, nil
	if _, err := run(ctx, f.cfg, f.d); err == nil || !strings.Contains(err.Error(), "region r2: the API lists no control-plane node") || f.identity.revoked {
		t.Fatalf("no node listed: %v", err)
	}
}

// TestNoSnapshotWarningWhereTheBucketHasItsOwnKey: the object storage does not
// sign with the cloud key, so the nodes keep a key pair that works.
func TestNoSnapshotWarningWhereTheBucketHasItsOwnKey(t *testing.T) {
	f := newFixture(t, "minted")
	f.firstBootNodes()
	f.own.cms[statusKey]["pivot.objectStorageFields"] = "{}"
	ev, err := run(context.Background(), f.cfg, f.d)
	if err != nil || !f.identity.revoked || strings.Contains(strings.Join(ev, "\n"), "etcd") || f.status()[snapshotStatus] != "" {
		t.Fatalf("run: %v; %q; status %v", err, ev, f.status())
	}
}
