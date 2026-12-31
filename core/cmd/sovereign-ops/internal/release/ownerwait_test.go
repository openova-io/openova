package release

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
)

// TestNobodyIsAskedInModeSupplied: the first key still works, every node of the
// first boot uploads its snapshots with it, and an earlier release left its
// wait: the hand-over passes, ends no key, moves no driver and says no wait.
func TestNobodyIsAskedInModeSupplied(t *testing.T) {
	for name, own := range map[string]map[string]interface{}{
		"on the first key": {"access_key": "boot-ak", "secret_key": "boot-sk"},
		"on another key":   {"access_key": "own-ak", "secret_key": "own-sk"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "supplied")
			f.firstBootNodes()
			f.store.data[pivot.OwnKeyPath("huawei")] = map[string]interface{}{"credentials": own}
			f.status()[ownerwait.KeyWait], f.status()[ownerwait.KeyStep] = `{"step":"parent-release"}`, "parent-release"
			ev, err := run(context.Background(), f.cfg, f.d)
			if err != nil || f.calls != 1 {
				t.Fatalf("run: %v, %d calls of the parent", err, f.calls)
			}
			st := f.status()
			for _, k := range []string{ownerwait.KeyWait, ownerwait.KeyStep, ownerwait.KeyRequest, ownerwait.KeyBootstrapDeadAt, "rotation.lastSucceededAt", keyPropagatedAt} {
				if st[k] != "" {
					t.Errorf("%s = %q", k, st[k])
				}
			}
			if got := strings.Join(f.identity.calls, ","); got != "probe" || strings.Contains(strings.Join(*f.log, "|"), "update") {
				t.Errorf("provider-identity %s, log %q", got, *f.log)
			}
			for _, c := range []*fakeCluster{f.own, f.peer} {
				if c.data[bootPath]["huawei-ak"] != "boot-ak" || c.driversOn() != "boot" {
					t.Errorf("region %s was moved: %v", c.name, c.data[bootPath])
				}
			}
			want := ""
			if name == "on another key" {
				want = pivot.CloudKeyReplacing
				if !strings.Contains(strings.Join(ev, "\n"), "nothing is ended") {
					t.Errorf("evidence %q", ev)
				}
			}
			if st[pivot.KeyCloudKeyState] != want || st["custodyHolder"] != "self" {
				t.Errorf("state %q, want %q", st[pivot.KeyCloudKeyState], want)
			}
		})
	}
}

// TestSuppliedChecksWhatEveryRegionHolds: the own key or the first one, and no
// third; a region of another cloud is not asked.
func TestSuppliedChecksWhatEveryRegionHolds(t *testing.T) {
	f := newFixture(t, "supplied")
	f.peer.data[bootPath] = map[string]string{"huawei-ak": "own-ak", "huawei-sk": "own-sk"}
	if _, err := run(context.Background(), f.cfg, f.d); err != nil {
		t.Fatalf("one region on each key: %v", err)
	}
	for name, held := range map[string]map[string]string{
		"a third key":      {"huawei-ak": "x-ak", "huawei-sk": "x-sk"},
		"a mix of the two": {"huawei-ak": "own-ak", "huawei-sk": "boot-sk"},
		"half a key":       {"huawei-ak": "boot-ak"},
	} {
		f = newFixture(t, "supplied")
		f.peer.data[bootPath] = held
		_, err := run(context.Background(), f.cfg, f.d)
		if err == nil || !strings.Contains(err.Error(), "region r2") || f.calls != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	f = newFixture(t, "supplied")
	f.own.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = regionsFix("aws")
	f.peer.data[bootPath] = map[string]string{"aws-access-key-id": "aws-ak"}
	f.withFiles("terraform.tfstate", "dep-1~r1/terraform.tfstate")
	f.tookOver()
	if _, err := run(context.Background(), f.cfg, f.d); err != nil {
		t.Errorf("a region of another cloud: %v", err)
	}
}

// commitSHA is the name of a commit, which every run makes anew.
var commitSHA = regexp.MustCompile(`\b[0-9a-f]{40}\b`)

// TestTheReleaseNeedsNoKeyInTheArchive: the cloud is asked with the keys the
// Sovereign holds, and the archive gives only the settings of the call. The
// release says and does the same whether its variables hold the first key or none.
func TestTheReleaseNeedsNoKeyInTheArchive(t *testing.T) {
	var said, probes []string
	for _, key := range []map[string]string{nil, {"huawei_access_key": "boot-ak", "huawei_secret_key": "boot-sk", "huawei_project_id": "p-1"}} {
		f := newFixture(t, "supplied")
		var files map[string]string
		if err := json.Unmarshal([]byte(f.store.data[custodyPath]["files"].(string)), &files); err != nil {
			t.Fatal(err)
		}
		raw, err := base64.StdEncoding.DecodeString(files[varsName])
		if err != nil {
			t.Fatal(err)
		}
		var vars map[string]interface{}
		if err := json.Unmarshal(raw, &vars); err != nil {
			t.Fatal(err)
		}
		if vars["huawei_access_key"] != nil {
			t.Fatal("the fixture's variables hold a key, so the test compares nothing")
		}
		for k, v := range key {
			vars[k] = v
		}
		raw, _ = json.Marshal(vars)
		files[varsName] = base64.StdEncoding.EncodeToString(raw)
		raw, _ = json.Marshal(files)
		f.store.data[custodyPath]["files"] = string(raw)
		ev, err := run(context.Background(), f.cfg, f.d)
		if err != nil || f.calls != 1 || f.status()["custodyHolder"] != "self" {
			t.Fatalf("with %d names of a key: %v, %d calls of the parent", len(key), err, f.calls)
		}
		said, probes = append(said, commitSHA.ReplaceAllString(strings.Join(ev, "\n"), "<commit>")), append(probes, fmt.Sprint(f.identity.probes))
	}
	if said[0] != said[1] || probes[0] != probes[1] {
		t.Errorf("the release differs between the two archives:\n%s\n%s\n%s\n%s", said[0], said[1], probes[0], probes[1])
	}
}

// TestSuppliedNeedsAPlanWithTheOwnKey: the plan is the one judge of what a key
// may do, and the parent erases its copies after this step.
func TestSuppliedNeedsAPlanWithTheOwnKey(t *testing.T) {
	f := newFixture(t, "supplied")
	delete(f.status(), "pivot.plan-gate")
	_, err := run(context.Background(), f.cfg, f.d)
	if err == nil || !strings.Contains(err.Error(), "has not passed a plan") || f.calls != 0 || f.status()[subKey("credential-revoke")] != "" {
		t.Errorf("%v, %d calls of the parent, status %v", err, f.calls, f.status())
	}
}

// TestADeadOwnKeyOpensTheRouteForAnother: the engine runs ownership-pivot again
// while the request stands, and the console shows the form with it.
func TestADeadOwnKeyOpensTheRouteForAnother(t *testing.T) {
	f := newFixture(t, "supplied")
	f.identity.refuse = map[string]bool{"own-ak": true}
	if _, err := run(context.Background(), f.cfg, f.d); err == nil || f.calls != 0 {
		t.Fatalf("%v, %d calls of the parent", err, f.calls)
	}
	if got := f.status()[ownerwait.KeyRequest]; got != `{"fields":["access_key","secret_key"],"provider":"huawei"}` {
		t.Errorf("the request: %q", got)
	}
}

// TestTheReleaseNamesEveryFurtherState: the body speaks of the first cloud. The
// parent erases the states of the others too and compares what the query says
// of them; a state without a serial cannot be compared.
func TestTheReleaseNamesEveryFurtherState(t *testing.T) {
	f := newFixture(t, "supplied")
	f.own.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = regionsFix("aws")
	f.peer.data[bootPath] = map[string]string{"aws-access-key-id": "aws-ak"}
	f.withFiles("terraform.tfstate", "tofu-state/u/terraform.tfstate", "dep-1~r1/terraform.tfstate", "dep-1~r1/tofu-state/u/terraform.tfstate")
	f.tookOver("u")
	if _, err := run(context.Background(), f.cfg, f.d); err != nil {
		t.Fatal(err)
	}
	q, err := url.ParseQuery(f.query)
	if want := []string{"r1/tofu-state/u:3:lin-1", "r1:3:lin-1"}; err != nil || !slices.Equal(q["heldState"], want) {
		t.Errorf("the query names %q, want %q", q["heldState"], want)
	}
	f = newFixture(t, "supplied")
	f.own.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = regionsFix("aws")
	f.store.data[custodyPath]["files"] = `{"tofu.auto.tfvars.json":"` + f.firstCloudVars() + `","terraform.tfstate":"eyJzZXJpYWwiOjMsImxpbmVhZ2UiOiJsaW4tMSJ9","dep-1~r1/terraform.tfstate":"eyJsaW5lYWdlIjoibGluLTEifQ=="}`
	if _, err := run(context.Background(), f.cfg, f.d); err == nil || !strings.Contains(err.Error(), "dep-1~r1/terraform.tfstate is no state") || f.calls != 0 {
		t.Errorf("a state without a serial: %v", err)
	}
}

// TestNoReleaseCallWithoutEveryState: the parent erases the working directory
// of every cloud, so it is not called while the custody bundle lacks one.
func TestNoReleaseCallWithoutEveryState(t *testing.T) {
	for name, files := range map[string][]string{
		"no second cloud's state": {"terraform.tfstate", "dep-1~r1/tofu.auto.tfvars.json", "tofu-state/provisioner-access/terraform.tfstate"},
		"no first cloud's state":  {"dep-1~r1/terraform.tfstate"},
		"another deployment's":    {"terraform.tfstate", "dep-2~r1/terraform.tfstate"},
	} {
		f := newFixture(t, "supplied")
		f.own.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = regionsFix("aws")
		f.withFiles(files...)
		_, err := run(context.Background(), f.cfg, f.d)
		if err == nil || !strings.Contains(err.Error(), "the custody bundle does not hold a state for each of the Sovereign's 2 clouds") || f.calls != 0 {
			t.Errorf("%s: %v, %d calls of the parent", name, err, f.calls)
		}
	}
	f := newFixture(t, "supplied")
	f.store.data[custodyPath]["files"] = `{"tofu.auto.tfvars.json":"` + f.firstCloudVars() + `","terraform.tfstate":"e30="}`
	if _, err := run(context.Background(), f.cfg, f.d); err == nil || !strings.Contains(err.Error(), "is no state") || f.calls != 0 {
		t.Errorf("an empty state: %v, %d calls of the parent", err, f.calls)
	}
	f = newFixture(t, "supplied")
	f.store.data[custodyPath]["files"] = `{"terraform.tfstate":"e30="}`
	if _, err := run(context.Background(), f.cfg, f.d); err == nil || !strings.Contains(err.Error(), "holds no file "+varsName) || f.calls != 0 {
		t.Errorf("no variables of the first cloud: %v, %d calls of the parent", err, f.calls)
	}
}

// TestAKeyTheParentGoesOnKnowingIsMarkedShared: only the parent's plain word
// for both questions leaves the mark as it is. The mark goes where the first
// key is kept and into the lasting list, also when the run ended between the
// report and the mark.
func TestAKeyTheParentGoesOnKnowingIsMarkedShared(t *testing.T) {
	ctx := context.Background()
	boot := map[string]interface{}{"access_key": "boot-ak", "secret_key": "boot-sk"}
	first := map[string]string{"access_key": "boot-ak", "secret_key": "boot-sk"}
	alone := func() map[string]interface{} {
		rec := map[string]interface{}{"credentials": boot, "origin": "creation", "storedAt": "2026-12-17T09:00:00Z"}
		pivot.MarkShared(rec, "huawei", first, false)
		return rec
	}
	listed := func(f *fixture, creds map[string]string) bool {
		return pivot.Listed(f.store.data[pivot.SharedListPath("huawei")], "huawei", creds)
	}
	for name, c := range map[string]struct {
		same, known interface{}
		shared      bool
	}{
		"nothing said at the creation":   {map[string]bool{"huawei": false}, map[string]bool{"huawei": false}, true},
		"the Sovereign's alone":          {map[string]bool{"huawei": false}, map[string]bool{"huawei": false}, false},
		"the parent's own":               {map[string]bool{"huawei": true}, map[string]bool{"huawei": false}, true},
		"another installation's":         {map[string]bool{"huawei": false}, map[string]bool{"huawei": true}, true},
		"an older parent":                {nil, nil, true},
		"one question is not answered":   {map[string]bool{"huawei": false}, nil, true},
		"the answer is of another cloud": {map[string]bool{"aws": false}, map[string]bool{"aws": false}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "supplied")
			f.reply = mutate(t, func(m map[string]interface{}) {
				if c.same != nil {
					m["operatorCredentialSame"] = c.same
				}
				if c.known != nil {
					m["credentialKnownElsewhere"] = c.known
				}
			})
			f.store.data[pivot.OwnKeyPath("huawei")] = alone()
			f.store.data[pivot.SharedListPath("huawei")] = map[string]interface{}{"fingerprints": []interface{}{"of-another-key"}}
			if name != "nothing said at the creation" {
				vars := f.own.cms["flux-system/sovereign-variables"]
				vars["CLOUD_CREDENTIAL_SHARED"], vars["CLOUD_CREDENTIAL_FINGERPRINT"] = "false", cloudkey.Fingerprint("huawei", first)
			}
			if _, err := run(ctx, f.cfg, f.d); err != nil {
				t.Fatal(err)
			}
			if listed(f, first) != c.shared || !strings.Contains(fmt.Sprint(f.store.data[pivot.SharedListPath("huawei")]), "of-another-key") {
				t.Errorf("the list %v, want the key in it: %v", f.store.data[pivot.SharedListPath("huawei")], c.shared)
			}
			rec := f.store.data[pivot.OwnKeyPath("huawei")]
			if pivot.Shared(rec, "huawei", first) != c.shared || rec["origin"] != "creation" || (f.status()[pivot.KeyCloudKeyShared] == "true") != c.shared {
				t.Errorf("record shared %v, status %q, want %v", rec["shared"], f.status()[pivot.KeyCloudKeyShared], c.shared)
			}
			if !c.shared {
				return
			}
			// The report was stored and the run ended before the mark.
			f.store.data[pivot.OwnKeyPath("huawei")] = alone()
			delete(f.store.data, pivot.SharedListPath("huawei"))
			for _, k := range []string{subKey("release-call"), subKey("custody-proof"), "custodyHolder"} {
				delete(f.status(), k)
			}
			if _, err := run(ctx, f.cfg, f.d); err != nil || f.calls != 1 || !listed(f, first) || !pivot.Shared(f.store.data[pivot.OwnKeyPath("huawei")], "huawei", first) {
				t.Errorf("the stored report leaves the mark: %v, %d calls", err, f.calls)
			}
		})
	}
	// The Sovereign runs on another key: the mark goes beside the first one.
	f := newFixture(t, "supplied")
	if _, err := run(ctx, f.cfg, f.d); err != nil {
		t.Fatal(err)
	}
	if !listed(f, first) || !listed(f, map[string]string{"access_key": "own-ak", "secret_key": "own-sk"}) {
		t.Error("a key without a mark is not in the list")
	}
	rec := f.store.data[pivot.BootRecordPath("huawei")]
	if rec["shared"] != true || rec["state"] != "stored" || f.store.data[pivot.OwnKeyPath("huawei")]["shared"] != nil || f.status()[pivot.KeyCloudKeyShared] != "" {
		t.Errorf("the first key's record: shared %v, state %v; the own one's %v", rec["shared"], rec["state"], f.store.data[pivot.OwnKeyPath("huawei")]["shared"])
	}
}

// TestMintedModeNeverWaitsForTheOwner: the hand-over revokes the key itself,
// so a key that still works after that is a failure.
func TestMintedModeNeverWaitsForTheOwner(t *testing.T) {
	f := newFixture(t, "minted")
	f.identity.accepted = true
	f.identity.revoked = true
	if _, err := run(context.Background(), f.cfg, f.d); !errors.Is(err, rotation.ErrOldCredentialStillValid) {
		t.Fatalf("run: %v", err)
	}
	if f.status()[ownerwait.KeyWait] != "" {
		t.Errorf("wait %q", f.status()[ownerwait.KeyWait])
	}
}
