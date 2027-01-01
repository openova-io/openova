package release

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
)

const secondCloud = "cloud group r1 (aws)"

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// Before the parent erases anything the release asks every cloud of the
// Sovereign two things: is the parent's access closed, and is the Sovereign's
// key accepted. A cloud that says no, or says nothing, holds the release with
// its name and the reason, and the parent is not called.
func TestEveryCloudIsAskedBeforeTheParentErases(t *testing.T) {
	for name, c := range map[string]struct {
		prep      func(f *fixture)
		step, why string
		transient bool
		status    string // the key of the status that says who goes on
	}{
		"the second cloud stays open": {func(f *fixture) { f.identity.stays = map[string]bool{"aws": true} },
			"access-revoke", "still open for the parent after its rules were removed: the filter of aws lets 192.0.2.10/32 reach port 6443", false, ""},
		"the second cloud does not close": {func(f *fixture) { f.identity.silent = map[string]string{"aws": "parent-access-close"} },
			"access-revoke", "whether the parent's access is closed is not known", true, ""},
		"the second cloud does not say what is open": {func(f *fixture) { f.identity.silent = map[string]string{"aws": "parent-access-read"} },
			"access-revoke", "whether the parent's access is closed is not known", true, ""},
		"the second cloud refuses the key": {func(f *fixture) { f.identity.refuse = map[string]bool{"aws-own-ak": true} },
			"credential-revoke", "refuses the Sovereign's own key", false, ownerwait.KeyRequest},
		"the second cloud is silent on the key": {func(f *fixture) { f.identity.silent = map[string]string{"aws": "probe"} },
			"credential-revoke", "does not say whether it accepts the Sovereign's key", true, ""},
		"a key no plan has passed with": {func(f *fixture) {
			f.store.data[pivot.OwnKeyPath("aws")] = map[string]interface{}{"credentials": map[string]interface{}{"aws_access_key": "new-ak", "aws_secret_key": "new-sk"}}
		}, "credential-revoke", "another key than the one the plan of ownership-pivot passed with", false, ownerwait.KeyPivotOwed},
		"no key of the second cloud": {func(f *fixture) { delete(f.store.data, pivot.OwnKeyPath("aws")) },
			"credential-revoke", "is not in OpenBao", false, ownerwait.KeyPivotOwed},
	} {
		t.Run(name, func(t *testing.T) {
			f := twoClouds(t)
			c.prep(f)
			_, err := run(context.Background(), f.cfg, f.d)
			if err == nil || !strings.HasPrefix(err.Error(), c.step+": ") || !strings.Contains(err.Error(), secondCloud) || !strings.Contains(err.Error(), c.why) {
				t.Fatalf("the release is not held at %s with the cloud's name and %q: %v", c.step, c.why, err)
			}
			if f.calls != 0 || f.status()["release."+c.step] == "done" || f.status()["custodyHolder"] == "self" {
				t.Errorf("%d calls of the parent, status %v", f.calls, f.status())
			}
			if errors.Is(err, ops.ErrTransient) != c.transient {
				t.Errorf("transient %v: %v", !c.transient, err)
			}
			for _, key := range []string{ownerwait.KeyRequest, ownerwait.KeyPivotOwed} {
				if (f.status()[key] != "") != (key == c.status) {
					t.Errorf("status %s = %q", key, f.status()[key])
				}
			}
			if strings.Contains(err.Error(), "aws-own-sk") {
				t.Errorf("the error holds the key: %v", err)
			}
		})
	}
}

// A refused key of the second cloud asks for a key of that cloud, not of the
// first one.
func TestARefusedKeyOfTheSecondCloudAsksForOneOfThatCloud(t *testing.T) {
	f := twoClouds(t)
	f.identity.refuse = map[string]bool{"aws-own-ak": true}
	_, _ = run(context.Background(), f.cfg, f.d)
	if got := f.status()[ownerwait.KeyRequest]; got != `{"fields":["aws_access_key","aws_secret_key"],"provider":"aws"}` {
		t.Errorf("the request: %q", got)
	}
}

// What held at an earlier step may have changed when the parent is asked: each
// cloud is asked for the key once more right before the call, and the first
// one with it. The access is read again by the proof after it.
func TestACloudThatChangesItsAnswerHoldsTheRelease(t *testing.T) {
	ctx := context.Background()
	for provider, name := range map[string]string{"aws": secondCloud, "huawei": "the first cloud (huawei)"} {
		f := twoClouds(t)
		r := f.releaser(t)
		if _, _, err := r.keysRevoke(ctx); err != nil {
			t.Fatal(err)
		}
		f.identity.refuse = map[string]bool{map[string]string{"aws": "aws-own-ak", "huawei": "own-ak"}[provider]: true}
		var refused *ownerwait.KeyRefused
		if _, _, err := r.releaseCall(ctx); !errors.As(err, &refused) || refused.Provider != provider || !strings.Contains(err.Error(), name) || f.calls != 0 {
			t.Errorf("%s: %v, %d calls of the parent", provider, err, f.calls)
		}
	}
	f := twoClouds(t)
	if _, err := run(ctx, f.cfg, f.d); err != nil {
		t.Fatal(err)
	}
	f.status()["custodyHolder"], f.status()["release.custody-proof"] = "", ""
	f.identity.closed["aws"] = false
	r := f.releaser(t)
	if _, _, err := r.custodyProof(ctx); err == nil || !strings.Contains(err.Error(), secondCloud+" is still open for the parent") {
		t.Errorf("the custody proof passes with an open cloud: %v", err)
	}
	f.identity.silent = map[string]string{"aws": "parent-access-read"}
	if _, _, err := r.custodyProof(ctx); err == nil || !strings.Contains(err.Error(), secondCloud) {
		t.Errorf("the custody proof passes with a silent cloud: %v", err)
	}
}

// Both clouds are closed and read back, each with its own key and regions, for
// the parent's range alone, and what the Sovereign keeps of the second cloud
// opens nothing any more. A cloud that shows its change late is read again.
func TestTheAccessOfTheParentIsClosedOnEveryCloud(t *testing.T) {
	f := twoClouds(t)
	f.identity.slow = map[string]int{"aws": 2}
	ev, err := run(context.Background(), f.cfg, f.d)
	if err != nil || f.calls != 1 {
		t.Fatalf("%v, %d calls of the parent", err, f.calls)
	}
	said := strings.Join(ev, "\n")
	if strings.Count(said, "the first cloud (huawei) is read as closed and "+secondCloud+" is read as closed") != 2 ||
		!strings.Contains(said, "the first cloud (huawei) accepts the Sovereign's own key; "+secondCloud+" accepts the Sovereign's own key") {
		t.Errorf("the evidence does not name both clouds: %q", said)
	}
	for provider, want := range map[string]string{
		"huawei": `{"credentials":{"access_key":"own-ak","cloud_api_domain":"cloud.example.test","cloud_api_insecure_tls":"true","region":"cloud-region-1","secret_key":"own-sk"},"deploymentId":"dep-1","regions":[{"cloudRegion":"cloud-region-1","code":"r1"}],"sources":["192.0.2.10/32"],"sovereignFqdn":"t1.omani.works"}`,
		"aws":    `{"credentials":{"aws_access_key":"aws-own-ak","aws_secret_key":"aws-own-sk"},"deploymentId":"dep-1","regions":[{"cloudRegion":"eu-central-1","code":"r2"}],"sources":["192.0.2.10/32"],"sovereignFqdn":"t1.omani.works"}`,
	} {
		if in := slices.Compact(slices.Clone(f.identity.access[provider])); len(in) != 1 || in[0] != want {
			t.Errorf("%s was asked with %q, want %s", provider, in, want)
		}
	}
	closed := strings.Replace(peerVars, `["192.0.2.10/32"]`, `[]`, 1)
	for _, name := range []string{"sovereign-base-r1", "sovereign-base-r1-u"} {
		rec := f.store.data[pivot.GroupInputsPath(name)]
		if rec["variables"] != closed || rec["deploymentId"] != "dep-1" {
			t.Errorf("the variables kept of %s: %v", name, rec)
		}
	}
	if f.status()["pivot.cloud.r1.accessClosed"] != "true" || f.status()["pivot.accessClosed"] != "true" {
		t.Errorf("the status does not say that the clouds are closed: %v", f.status())
	}
	// Released: a later run reads both again, and closes one that is open.
	f.identity.each = nil
	f.identity.closed["aws"] = false
	if ev, err = run(context.Background(), f.cfg, f.d); err != nil || f.calls != 1 || !f.identity.closed["aws"] {
		t.Errorf("a later run: %v, %d calls, evidence %q", err, f.calls, ev)
	}
}

// A cloud on which the creation opened nothing for the parent is not called
// for it, and neither is one whose only range is the sovereign-admin's.
func TestNothingOpenedIsNothingToClose(t *testing.T) {
	for _, ranges := range []string{`[]`, `["198.51.100.0/24"]`} {
		f := twoClouds(t)
		var files map[string]string
		if err := json.Unmarshal([]byte(f.store.data[custodyPath]["files"].(string)), &files); err != nil {
			t.Fatal(err)
		}
		for name := range files {
			if strings.Contains(name, "~r1/") && strings.HasSuffix(name, varsName) {
				files[name] = b64(strings.Replace(peerVars, `["192.0.2.10/32"]`, ranges, 1))
			}
		}
		b, _ := json.Marshal(files)
		f.store.data[custodyPath]["files"] = string(b)
		ev, err := run(context.Background(), f.cfg, f.d)
		if err != nil || f.identity.access["aws"] != nil || f.identity.access["huawei"] == nil || !strings.Contains(strings.Join(ev, "\n"), secondCloud+" had nothing open") {
			t.Errorf("%s: %v, calls %q", ranges, err, f.identity.each)
		}
	}
}

// Without the variables of a run nobody can say what it opened, so the release
// is held.
func TestAnUnknownOpeningHoldsTheRelease(t *testing.T) {
	for name, change := range map[string]func(files map[string]string){
		"no variables of the cloud": func(m map[string]string) { delete(m, "dep-1~r1/"+varsName) },
		"no variables of a unit":    func(m map[string]string) { delete(m, "dep-1~r1/tofu-state/u/"+varsName) },
		"a list that is none":       func(m map[string]string) { m["dep-1~r1/"+varsName] = b64(`{"provisioner_cidrs":"192.0.2.10/32"}`) },
		"a value that is no range":  func(m map[string]string) { m["dep-1~r1/"+varsName] = b64(`{"provisioner_cidrs":["x"]}`) },
		"no regions":                func(m map[string]string) { m["dep-1~r1/"+varsName] = b64(`{"provisioner_cidrs":["192.0.2.10/32"]}`) },
	} {
		f := twoClouds(t)
		var files map[string]string
		if err := json.Unmarshal([]byte(f.store.data[custodyPath]["files"].(string)), &files); err != nil {
			t.Fatal(err)
		}
		change(files)
		b, _ := json.Marshal(files)
		f.store.data[custodyPath]["files"] = string(b)
		if _, err := run(context.Background(), f.cfg, f.d); err == nil || !strings.Contains(err.Error(), secondCloud) || f.calls != 0 {
			t.Errorf("%s: %v, %d calls of the parent", name, err, f.calls)
		}
	}
}

// A Sovereign on one cloud is asked nothing new.
func TestOneCloudIsReleasedAsBefore(t *testing.T) {
	f := newFixture(t, "supplied")
	if _, err := run(context.Background(), f.cfg, f.d); err != nil || f.calls != 1 {
		t.Fatalf("%v, %d calls of the parent", err, f.calls)
	}
	if !slices.Equal(f.identity.each, []string{"probe huawei"}) || f.status()["pivot.accessClosed"] != "" {
		t.Errorf("the calls %q, status %v", f.identity.each, f.status())
	}
}
