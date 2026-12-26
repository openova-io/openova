package release

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

const updated = " update " + bootPath

// TestCredentialRevokeRollsBringUpBeforeRevoke: in both modes, the bootstrap
// key is recorded, the bootstrap Secret of every region gets the own key, and
// the cloud is asked to revoke or probe the bootstrap key only once the
// drivers of every region run on the own key. Without the Store and
// Propagate stages the first cloud call finds the drivers on the bootstrap
// key, and this test fails.
func TestCredentialRevokeRollsBringUpBeforeRevoke(t *testing.T) {
	for mode, first := range map[string]string{"minted": "revoke", "supplied": "probe"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, mode)
			if mode == "supplied" {
				// The owner deleted the bootstrap key once told it may.
				f.identity.revoked = true
			}
			if _, err := run(context.Background(), f.cfg, f.d); err != nil {
				t.Fatalf("run: %v", err)
			}
			log := *f.log
			// The object storage of both regions gets the own key as well, before
			// the bootstrap key it held is revoked.
			if len(log) < 6 || log[3] != "r1 update "+seedPath || log[4] != "r2 update "+seedPath {
				t.Fatalf("the object storage does not get the own key before the cloud calls: %q", log)
			}
			log = append(append([]string{}, log[:3]...), log[5:]...)
			if len(log) < 4 || log[0] != "probe (r1 boot, r2 boot)" || log[1] != "r1"+updated || log[2] != "r2"+updated || log[3] != first+" (r1 own, r2 own)" {
				t.Fatalf("the order of the own key's probe, the writes and the cloud calls: %q", log)
			}
			for _, l := range log[3:] {
				if strings.Contains(l, "update") || !strings.HasSuffix(l, "(r1 own, r2 own)") {
					t.Fatalf("after the first cloud call: %q", log)
				}
			}
			rec := f.store.data[pivot.BootRecordPath("huawei")]
			if creds, _ := rec["credentials"].(map[string]interface{}); creds["access_key"] != "boot-ak" || creds["secret_key"] != "boot-sk" || rec["state"] != "stored" {
				t.Fatalf("the record of the bootstrap key: %v", rec)
			}
			for _, c := range []*fakeCluster{f.own, f.peer} {
				if got := c.data[bootPath]; !reflect.DeepEqual(got, map[string]string{"huawei-ak": "own-ak", "huawei-sk": "own-sk", "huawei-project-id": "p-1"}) {
					t.Fatalf("region %s: the bootstrap Secret holds %v", c.name, got)
				}
			}
			for _, c := range []*fakeCluster{f.own, f.peer} {
				if c.data[storagePath]["s3-access-key"] != "own-ak" || !strings.Contains(c.data[veleroPath]["cloud"], "aws_secret_access_key=own-sk\n") {
					t.Fatalf("region %s: the object storage and the backups hold %v %v", c.name, c.data[storagePath], c.data[veleroPath])
				}
			}
			if f.status()[keyPropagatedAt] == "" {
				t.Fatalf("status %v", f.status())
			}
			// Every probe after the own key's, also custody-proof's, is of the
			// bootstrap key, read from its record.
			for _, p := range f.identity.probes[1:] {
				if !reflect.DeepEqual(p, map[string]string{"access_key": "boot-ak", "secret_key": "boot-sk"}) {
					t.Fatalf("probe key %v", p)
				}
			}
		})
	}
}

// TestNoRevokeWhileAReaderLags: a region whose reader is not rendered again
// holds the step at Propagate until the deadline: the step fails as one that
// is run again, names the region and the reader, calls no cloud, and keeps
// the record. The bootstrap key stays valid.
func TestNoRevokeWhileAReaderLags(t *testing.T) {
	f := newFixture(t, "minted")
	f.peer.frozen = true
	_, err := run(context.Background(), f.cfg, f.d)
	if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "credential-revoke: propagate: ") ||
		!strings.Contains(err.Error(), "the bootstrap key stays valid and nothing is revoked: after 10m0s, 12 of 32 consumers") ||
		!strings.Contains(err.Error(), "region r2: Secret kube-system/routes and the workloads that read it (holds another key)") {
		t.Fatalf("run: %v", err)
	}
	if strings.Join(f.identity.calls, ",") != "probe" || f.identity.revoked || f.calls != 0 {
		t.Fatalf("the cloud was called for more than the own key's probe, or the parent was called: %v, %d", f.identity.calls, f.calls)
	}
	if f.store.data[pivot.BootRecordPath("huawei")] == nil || f.status()[subKey("credential-revoke")] != "" || f.status()[keyPropagatedAt] != "" {
		t.Fatalf("record %v, status %v", f.store.data[pivot.BootRecordPath("huawei")], f.status())
	}
	// A rendered Secret with the own key whose Pods did not roll lags as well.
	f = newFixture(t, "minted")
	f.peer.frozen = true
	f.peer.data["kube-system/routes"] = map[string]string{"HW_AK": "own-ak", "HW_SK": "own-sk"}
	f.peer.changed["kube-system/routes"] = *f.peer.clock
	_, err = run(context.Background(), f.cfg, f.d)
	if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "Deployment kube-system/routes has 1 of 1 Pods that started before the Secret routes changed") || f.identity.revoked {
		t.Fatalf("not rolled: %v, %v", err, f.identity.calls)
	}
	// Once the region renders and rolls, the next run revokes.
	f.peer.frozen = false
	f.peer.renderStorage()
	f.peer.data[bootPath]["huawei-ak"] = "x"
	if _, err := run(context.Background(), f.cfg, f.d); err != nil || !f.identity.revoked {
		t.Fatalf("the next run: %v %v", err, f.identity.calls)
	}
}

// TestBootKeyReadFromRecordAfterOverwrite: the reproductions of the naive
// repair. With the own key in the bootstrap Secret and the bootstrap key in
// its record, credential-revoke, its check and custody-proof probe the
// bootstrap key in both modes. Without the record, a run refuses before any
// cloud call instead of probing the own key.
func TestBootKeyReadFromRecordAfterOverwrite(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"minted", "supplied"} {
		f := newFixture(t, mode)
		if mode == "supplied" {
			f.identity.revoked = true
		}
		for _, c := range []*fakeCluster{f.own, f.peer} {
			c.data[bootPath] = map[string]string{"huawei-ak": "own-ak", "huawei-sk": "own-sk", "huawei-project-id": "p-1"}
		}
		f.store.data[pivot.BootRecordPath("huawei")] = map[string]interface{}{"credentials": map[string]interface{}{"access_key": "boot-ak", "secret_key": "boot-sk"}, "state": "stored"}
		if _, err := run(ctx, f.cfg, f.d); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if len(f.identity.probes) < 2 {
			t.Fatalf("%s: probes %v", mode, f.identity.probes)
		}
		for _, p := range f.identity.probes[1:] {
			if p["access_key"] != "boot-ak" {
				t.Fatalf("%s: probe of %v", mode, p)
			}
		}
		r := f.releaser(t)
		if ok, _, err := r.credentialHolds(ctx); err != nil || !ok {
			t.Fatalf("%s: credentialHolds %v %v", mode, ok, err)
		}
	}
	// One equal part is enough: revoking the bootstrap key would end that part
	// of the own key too. The own key of the fixture names no project.
	for name, boot := range map[string]map[string]string{
		"no record":           {"huawei-ak": "own-ak", "huawei-sk": "own-sk", "huawei-project-id": "p-1"},
		"the access key only": {"huawei-ak": "own-ak", "huawei-sk": "boot-sk", "huawei-project-id": "p-1"},
		"the secret key only": {"huawei-ak": "boot-ak", "huawei-sk": "own-sk", "huawei-project-id": "p-1"},
	} {
		f := newFixture(t, "supplied")
		f.own.data[bootPath] = boot
		_, err := run(ctx, f.cfg, f.d)
		if err == nil || !strings.Contains(err.Error(), "the Sovereign's own cloud key is the bootstrap key") || len(f.identity.calls) != 0 {
			t.Fatalf("%s: %v, %v", name, err, f.identity.calls)
		}
	}
}

// TestHalfWayRegionWrite: the write of the peer's Secret is refused after the
// own region's was made. Nothing is revoked; the next run reads the bootstrap
// key from its record, leaves the own region as it is and completes.
func TestHalfWayRegionWrite(t *testing.T) {
	f := newFixture(t, "minted")
	f.peer.failPut = 1
	_, err := run(context.Background(), f.cfg, f.d)
	if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "credential-revoke: store: region r2: ") ||
		!strings.Contains(err.Error(), "PUT /api/v1/namespaces/flux-system/secrets/cloud-credentials: another writer changed the Secret") {
		t.Fatalf("first run: %v", err)
	}
	if f.identity.revoked || f.own.data[bootPath]["huawei-ak"] != "own-ak" || f.peer.data[bootPath]["huawei-ak"] != "boot-ak" {
		t.Fatalf("after the first run: %v %v %v", f.identity.calls, f.own.data[bootPath], f.peer.data[bootPath])
	}
	if _, err := run(context.Background(), f.cfg, f.d); err != nil || !f.identity.revoked {
		t.Fatalf("second run: %v", err)
	}
	if got := strings.Join(*f.log, "|"); strings.Count(got, "r1"+updated) != 1 || strings.Count(got, "r2"+updated) != 1 {
		t.Fatalf("writes %q", got)
	}
}

// The error of verify-old-dead keeps its kind and says the drivers run on the
// own key, so a person deletes the bootstrap key only then.
func TestOldKeyStillValidSaysTheDriversMoved(t *testing.T) {
	f := newFixture(t, "supplied")
	_, err := run(context.Background(), f.cfg, f.d)
	if !errors.Is(err, rotation.ErrOldCredentialStillValid) || !strings.Contains(err.Error(), "the bring-up drivers of every region run on the own key, so the bootstrap key may now be deleted") {
		t.Fatalf("run: %v", err)
	}
	if f.status()[keyPropagatedAt] == "" {
		t.Fatalf("status %v", f.status())
	}
}

// TestCredentialRevokeLeavesARegionOfAnotherProvider: on a Sovereign of two
// clouds the own key goes into the regions of its own provider alone. The aws
// region keeps its bootstrap Secret and its object storage's own key pair, and
// the step does not wait there for drivers of the huawei pack.
func TestCredentialRevokeLeavesARegionOfAnotherProvider(t *testing.T) {
	f := newFixture(t, "minted")
	f.own.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = regionsFix("aws")
	f.peer.data[bootPath] = map[string]string{"aws-access-key-id": "aws-ak", "huawei-ak": ""}
	delete(f.peer.data, "kube-system/routes")
	f.peer.setSeed("aws-bucket-ak", "aws-bucket-sk")
	if _, err := run(context.Background(), f.cfg, f.d); err != nil {
		t.Fatalf("run: %v", err)
	}
	if strings.Contains(strings.Join(*f.log, "|"), "r2 update") || f.peer.data[storagePath]["s3-access-key"] != "aws-bucket-ak" || f.peer.data[bootPath]["huawei-ak"] != "" {
		t.Fatalf("the aws region was written: %q, %v %v", *f.log, f.peer.data[bootPath], f.peer.data[storagePath])
	}
	if f.own.data[storagePath]["s3-access-key"] != "own-ak" || !f.identity.revoked {
		t.Fatalf("the huawei region: %v, revoked %v", f.own.data[storagePath], f.identity.revoked)
	}
	f = newFixture(t, "minted")
	f.own.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = `["r1","r2"]`
	if _, err := run(context.Background(), f.cfg, f.d); err == nil || !strings.Contains(err.Error(), "names no provider of region r2") || f.identity.revoked {
		t.Fatalf("a region without a provider: %v", err)
	}
}
