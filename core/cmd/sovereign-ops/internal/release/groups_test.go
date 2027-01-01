package release

import (
	"context"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
)

// twoClouds is a Sovereign whose second region runs on another cloud, with the
// states of both runs in the custody bundle and taken over by the pivot.
func twoClouds(t *testing.T) *fixture {
	f := newFixture(t, "supplied")
	f.own.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = regionsFix("aws")
	f.peer.data[bootPath] = map[string]string{"aws-access-key-id": "aws-ak"}
	f.withFiles("terraform.tfstate", "tofu-state/provisioner-access/terraform.tfstate", "dep-1~r1/terraform.tfstate", "dep-1~r1/tofu-state/u/terraform.tfstate")
	f.tookOver("u")
	return f
}

// The release names each cloud the parent let go of, in what it says and in the
// status; a run that finds the report stored says the same. A Sovereign on one
// cloud has no such record.
func TestTheReleaseNamesEveryCloudItReleased(t *testing.T) {
	f := twoClouds(t)
	ev, err := run(context.Background(), f.cfg, f.d)
	if err != nil {
		t.Fatal(err)
	}
	said := strings.Join(ev, "\n")
	if strings.Count(said, "cloud group r1 (aws), whose state the Sovereign holds at serial 3") != 2 || f.status()[keyClouds] != "huawei,r1=aws" {
		t.Errorf("the evidence %q and the status %q do not name the second cloud", said, f.status()[keyClouds])
	}
	if _, owed := f.status()[ownerwait.KeyPivotOwed]; owed {
		t.Error("the pivot is owed although it took over every cloud")
	}
	f.status()["custodyHolder"], f.status()["release.release-call"], f.status()[keyClouds] = "", "", ""
	if _, err := run(context.Background(), f.cfg, f.d); err != nil || f.calls != 1 || f.status()[keyClouds] != "huawei,r1=aws" {
		t.Errorf("from the stored report: %v, %d calls, status %q", err, f.calls, f.status()[keyClouds])
	}
	f = newFixture(t, "supplied")
	if _, err := run(context.Background(), f.cfg, f.d); err != nil {
		t.Fatal(err)
	}
	if _, held := f.status()[keyClouds]; held {
		t.Errorf("a Sovereign on one cloud records %q", f.status()[keyClouds])
	}
}

// The parent erases the state of every cloud, so it is not asked while one is
// not in the Sovereign's own bucket and planned there. The error names the
// group, and the step is not done.
func TestNoReleaseCallBeforeEveryCloudIsTakenOver(t *testing.T) {
	for name, prep := range map[string]func(f *fixture){
		"never taken over": func(f *fixture) { delete(f.status(), pivot.KeyCloudGroups) },
		"another provider": func(f *fixture) {
			f.status()[pivot.KeyCloudGroups] = `[{"group":"r1","provider":"hetzner","units":[]}]`
		},
		"no record of the push":    func(f *fixture) { delete(f.status(), "pivot.cloud.r1.stateSerial") },
		"no plan":                  func(f *fixture) { delete(f.status(), "pivot.cloud.r1.planSerial") },
		"a plan on another serial": func(f *fixture) { f.status()["pivot.cloud.r1.planSerial"] = "2" },
		"another lineage pushed":   func(f *fixture) { f.status()["pivot.cloud.r1.stateLineage"] = "lin-2" },
		"an older state pushed": func(f *fixture) {
			f.status()["pivot.cloud.r1.stateSerial"], f.status()["pivot.cloud.r1.planSerial"] = "2", "2"
		},
		"another lineage of a unit":    func(f *fixture) { f.status()["pivot.cloud.r1.unit.u.stateLineage"] = "lin-2" },
		"a unit the pivot did not see": func(f *fixture) { f.status()[pivot.KeyCloudGroups] = `[{"group":"r1","provider":"aws","units":[]}]` },
	} {
		f := twoClouds(t)
		prep(f)
		_, err := run(context.Background(), f.cfg, f.d)
		if err == nil || !strings.Contains(err.Error(), "r1") || !strings.Contains(err.Error(), "is not asked to erase its copy") || f.calls != 0 || f.status()["release.release-call"] == "done" {
			t.Errorf("%s: %v, %d calls of the parent", name, err, f.calls)
		}
		if f.status()[ownerwait.KeyPivotOwed] != "true" {
			t.Errorf("%s: the engine is not told to run the pivot again", name)
		}
	}
	// After the call the record is asked for again: a step is not done without it.
	f := twoClouds(t)
	if _, err := run(context.Background(), f.cfg, f.d); err != nil {
		t.Fatal(err)
	}
	delete(f.status(), pivot.KeyCloudGroups)
	for _, step := range []string{"release-call", "custody-proof"} {
		f.status()["custodyHolder"], f.status()["release."+step], f.status()[ownerwait.KeyPivotOwed] = "", "", ""
		if _, err := run(context.Background(), f.cfg, f.d); err == nil || !strings.HasPrefix(err.Error(), step+": ") || !strings.Contains(err.Error(), "cloud group r1 (aws)") {
			t.Errorf("%s without the pivot's record: %v", step, err)
		}
		if f.status()[ownerwait.KeyPivotOwed] != "true" {
			t.Errorf("%s: the engine is not told to run the pivot again", step)
		}
		f.status()["release.release-call"] = "done"
	}
}

// The Job of parent-release runs more than one Pod, and the owner may enter a
// key between two of them. No plan has passed with that key, so the parent is
// not asked to erase, and the request stands for the pivot to run again.
func TestNoReleaseWithAKeyNoPlanHasPassedWith(t *testing.T) {
	f := newFixture(t, "supplied")
	f.status()[pivot.KeyPlanKey] = cloudkey.Fingerprint("huawei", map[string]string{"access_key": "own-ak", "secret_key": "own-sk"})
	f.identity.refuse = map[string]bool{"own-ak": true}
	if _, err := run(context.Background(), f.cfg, f.d); err == nil || f.calls != 0 || f.status()[ownerwait.KeyRequest] == "" {
		t.Fatalf("the refused key: %v, %d calls", err, f.calls)
	}
	entered := map[string]string{"access_key": "new-ak", "secret_key": "new-sk"}
	f.store.data[pivot.OwnKeyPath("huawei")] = map[string]interface{}{"credentials": map[string]interface{}{"access_key": "new-ak", "secret_key": "new-sk"}, "mode": "supplied"}
	_, err := run(context.Background(), f.cfg, f.d)
	if err == nil || !strings.Contains(err.Error(), "holds another key than the one the plan of ownership-pivot passed with") || f.calls != 0 || f.status()[ownerwait.KeyRequest] == "" {
		t.Errorf("a key no plan was made with: %v, %d calls of the parent, request %q", err, f.calls, f.status()[ownerwait.KeyRequest])
	}
	// The pivot has planned with it.
	f.status()[pivot.KeyPlanKey] = cloudkey.Fingerprint("huawei", entered)
	if _, err := run(context.Background(), f.cfg, f.d); err != nil || f.calls != 1 || f.status()[ownerwait.KeyRequest] != "" {
		t.Errorf("after the plan: %v, %d calls, request %q", err, f.calls, f.status()[ownerwait.KeyRequest])
	}
}
