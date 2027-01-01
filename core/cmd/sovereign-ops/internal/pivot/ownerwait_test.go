package pivot

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
)

const (
	ownAt   = "catalyst/cloud/huawei/sovereign"
	nextAt  = ownAt + "-next"
	asideAt = ownAt + "-set-aside"
)

// noKeyIn fails when a value of either cloud key is anywhere in the status.
func noKeyIn(t *testing.T, status map[string]string) {
	t.Helper()
	for k, v := range status {
		for _, s := range []string{bootKey["access_key"], bootKey["secret_key"], ownKeyFix["access_key"], ownKeyFix["secret_key"]} {
			if strings.Contains(v, s) {
				t.Errorf("status key %s holds a value of a cloud key", k)
			}
		}
	}
}

// holds fails unless the store has the key creds at path at.
func (w *world) holds(at string, creds map[string]string) {
	w.t.Helper()
	b, err := json.Marshal(w.kv[at]["credentials"])
	must(w.t, err)
	var rec map[string]string
	must(w.t, json.Unmarshal(b, &rec))
	for k, v := range creds {
		if rec[k] != v {
			w.t.Fatalf("%s does not hold the wanted key at the field %s", at, k)
		}
	}
}

// noWait fails when the status says that a step waits for the owner.
func (w *world) noWait() {
	w.t.Helper()
	for _, k := range []string{ownerwait.KeyWait, ownerwait.KeyStep, ownerwait.KeyRequest} {
		if w.status()[k] != "" {
			w.t.Errorf("%s = %q", k, w.status()[k])
		}
	}
}

// TestTheSovereignGoesOnWithTheKeyOfItsCreation: nobody is asked for a key. A
// Sovereign with no key of its own, or with one that is no whole key, takes the
// one it was created with and the run passes to its end.
func TestTheSovereignGoesOnWithTheKeyOfItsCreation(t *testing.T) {
	for name, set := range map[string]map[string]string{"no key": nil, "that key already": bootKey,
		"a key without the secret": {"access_key": ownKeyFix["access_key"], "project_id": ownKeyFix["project_id"]}} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			if set != nil {
				w.setOwnKey(set)
			}
			_, err := w.run()
			must(t, err)
			w.holds(ownAt, bootKey)
			st := w.status()
			if st["pivot.base-commit"] != "done" || len(w.rotates) != 0 || st[KeyCloudKeyState] != CloudKeyFirst || st[KeyCloudKeyShared] != "true" {
				t.Errorf("status %v, %d rotates", st, len(w.rotates))
			}
			if want := `{"current":"` + cloudkey.Fingerprint("huawei", bootKey) + `"}`; st[KeyCloudKeyFingerprints] != want {
				t.Errorf("fingerprints %q, want %q", st[KeyCloudKeyFingerprints], want)
			}
			if name == "no key" && (w.kv[ownAt]["origin"] != "creation" || w.kv[ownAt]["shared"] != true ||
				w.kv[ownAt]["fingerprint"] != cloudkey.Fingerprint("huawei", bootKey) || st[KeyCloudKeyNotice] != "" || w.kv[asideAt] != nil) {
				t.Errorf("the record's mark %v %v, notice %q", w.kv[ownAt]["origin"], w.kv[ownAt]["shared"], st[KeyCloudKeyNotice])
			}
			w.noWait()
			noKeyIn(t, st)
		})
	}
}

// TestAStandingWaitGoesOn: a Sovereign whose cutover an earlier release left
// waiting for the owner's key goes on at its next run, and the wait is gone.
func TestAStandingWaitGoesOn(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.status()[ownerwait.KeyWait] = `{"step":"ownership-pivot","reason":"own-key-required"}`
	w.status()[ownerwait.KeyStep] = "ownership-pivot"
	w.status()[ownerwait.KeyRequest] = `{"provider":"huawei"}`
	_, err := w.run()
	must(t, err)
	w.noWait()
	w.holds(ownAt, bootKey)
}

// TestTheMarkSpeaksOfOneKeyOnly: the key counts as the Sovereign's alone only
// when the parent says so of this very key.
func TestTheMarkSpeaksOfOneKeyOnly(t *testing.T) {
	boot := cloudkey.Fingerprint("huawei", bootKey)
	for name, c := range map[string]struct {
		mark, print string
		want        bool
	}{
		"alone":                      {"false", boot, false},
		"shared":                     {"true", boot, true},
		"no mark, an older parent":   {"", "", true},
		"alone without fingerprint":  {"false", "", true},
		"alone said of another key":  {"false", cloudkey.Fingerprint("huawei", ownKeyFix), true},
		"alone said on another pack": {"false", cloudkey.Fingerprint("aws", bootKey), true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			vars := w.cms["flux-system/sovereign-variables"]
			vars["CLOUD_CREDENTIAL_SHARED"], vars["CLOUD_CREDENTIAL_FINGERPRINT"] = c.mark, c.print
			_, err := w.run()
			must(t, err)
			if got := w.kv[ownAt]["shared"]; got != c.want || (w.status()[KeyCloudKeyShared] == "true") != c.want {
				t.Errorf("shared %v, status %q, want %v", got, w.status()[KeyCloudKeyShared], c.want)
			}
		})
	}
}

// TestTheListOfSharedKeysWins: a key that was once found shared stays shared,
// whatever its record or the parent says of it later; a list in another form
// holds every key.
func TestTheListOfSharedKeysWins(t *testing.T) {
	boot := cloudkey.Fingerprint("huawei", bootKey)
	for name, c := range map[string]struct {
		list interface{}
		want bool
	}{
		"listed":           {[]interface{}{"x", boot}, true},
		"another is":       {[]interface{}{"x"}, false},
		"of another form":  {"x", true},
		"another form yet": {[]interface{}{1.0}, true},
	} {
		for _, stored := range []bool{false, true} {
			w := newWorld(t, "huawei", "supplied")
			vars := w.cms["flux-system/sovereign-variables"]
			vars["CLOUD_CREDENTIAL_SHARED"], vars["CLOUD_CREDENTIAL_FINGERPRINT"] = "false", boot
			if stored {
				w.setOwnKey(bootKey)
				MarkShared(w.kv[ownAt], "huawei", bootKey, false)
			}
			w.kv[ownAt+"-shared"] = map[string]interface{}{"fingerprints": c.list}
			_, err := w.run()
			must(t, err)
			if (w.status()[KeyCloudKeyShared] == "true") != c.want {
				t.Errorf("%s, stored %v: shared %q, want %v", name, stored, w.status()[KeyCloudKeyShared], c.want)
			}
		}
	}
}

// TestAnOwnKeyIsKept: a key the owner wrote and the cloud accepts stays, and
// the first key is still in use beside it.
func TestAnOwnKeyIsKept(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	_, err := w.run()
	must(t, err)
	w.holds(ownAt, ownKeyFix)
	var prints map[string]string
	must(t, json.Unmarshal([]byte(w.status()[KeyCloudKeyFingerprints]), &prints))
	if prints["current"] != cloudkey.Fingerprint("huawei", ownKeyFix) || prints["old"] != cloudkey.Fingerprint("huawei", bootKey) ||
		w.status()[KeyCloudKeyShared] != "true" || len(w.probes) != 1 {
		t.Errorf("fingerprints %v, shared %q, %d probes", prints, w.status()[KeyCloudKeyShared], len(w.probes))
	}
	noKeyIn(t, w.status())
}

// TestARefusedOwnKeyIsSetAside: the cutover does not stop on it. The value is
// kept, a notice says so, and the Sovereign goes on with a key that works: one
// entered beside it, or the first one.
func TestARefusedOwnKeyIsSetAside(t *testing.T) {
	third := map[string]string{"access_key": "third-ak", "secret_key": "third-sk", "project_id": bootKey["project_id"]}
	for name, next := range map[string]map[string]string{"the first key is taken": nil, "a key entered since is taken": third,
		"the key entered since is refused as well": {"access_key": "fourth-ak", "secret_key": "fourth-sk", "project_id": bootKey["project_id"]}} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			w.setOwnKey(ownKeyFix)
			w.refuse = map[string]bool{ownKeyFix["access_key"]: true, "fourth-ak": true}
			want, origin := bootKey, "creation"
			if next != nil {
				w.kv[nextAt] = map[string]interface{}{"credentials": jsonMap(next)}
				if !w.refuse[next["access_key"]] {
					want, origin = next, "owner"
				}
			}
			_, err := w.run()
			must(t, err)
			w.holds(ownAt, want)
			if w.kv[ownAt]["origin"] != origin || w.kv[ownAt]["shared"] != true {
				t.Errorf("origin %v, shared %v", w.kv[ownAt]["origin"], w.kv[ownAt]["shared"])
			}
			kept, _ := w.kv[asideAt]["value"].(map[string]interface{})
			if creds, _ := kept["credentials"].(map[string]interface{}); creds["secret_key"] != ownKeyFix["secret_key"] {
				t.Error("the refused key is not kept")
			}
			if next != nil {
				w.holds(nextAt, next)
			}
			var notice struct{ Reason, Provider, Detail string }
			must(t, json.Unmarshal([]byte(w.status()[KeyCloudKeyNotice]), &notice))
			if notice.Reason != CloudKeyRefused || notice.Provider != "huawei" || !strings.Contains(notice.Detail, "status 401: the key does not exist") {
				t.Errorf("notice %+v", notice)
			}
			w.noWait()
			noKeyIn(t, w.status())
		})
	}
}

// TestAKeyRefusedAfterItsInstall: a key that stops working between two runs,
// before a plan has passed with it, does not stop the cutover either.
func TestAKeyRefusedAfterItsInstall(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	w.failAt = "plan"
	if _, err := w.run(); err == nil || w.status()["pivot.credential-install"] != "done" {
		t.Fatalf("the plan did not fail: %v", err)
	}
	w.refuse = map[string]bool{ownKeyFix["access_key"]: true}
	_, err := w.run()
	must(t, err)
	w.holds(ownAt, bootKey)
}

// TestEveryKeyRefused: only a Sovereign without any key that works fails, with
// the cloud's words. It takes no key and moves none; what it writes is the
// request that opens the route for another key, which the run that works closes.
func TestEveryKeyRefused(t *testing.T) {
	for _, own := range []map[string]string{nil, ownKeyFix} {
		w := newWorld(t, "huawei", "supplied")
		if own != nil {
			w.setOwnKey(own)
		}
		w.refuse = map[string]bool{ownKeyFix["access_key"]: true, bootKey["access_key"]: true}
		_, err := w.run()
		if err == nil || errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "CredentialRefused: the cloud huawei refuses the key the Sovereign was created with: status 401: the key does not exist") {
			t.Fatalf("run: %v", err)
		}
		if own == nil && w.kv[ownAt] != nil || w.kv[asideAt] != nil || len(w.beyondFetch()) != 0 || w.status()["pivot.credential-install"] != "" {
			t.Errorf("a run without a key wrote: %v", w.status())
		}
		if own != nil {
			w.holds(ownAt, own)
		}
		if got := w.status()[ownerwait.KeyRequest]; got != `{"fields":["access_key","project_id","secret_key"],"provider":"huawei"}` {
			t.Errorf("the request for a key: %q", got)
		}
		noKeyIn(t, w.status())
		// A key entered since is tried and taken.
		w.kv[nextAt] = map[string]interface{}{"credentials": jsonMap(map[string]string{"access_key": "third-ak", "secret_key": "third-sk", "project_id": "p"})}
		_, err = w.run()
		must(t, err)
		w.holds(ownAt, map[string]string{"access_key": "third-ak"})
		w.noWait()
	}
}

// TestAKeyThatDiesAfterThePlanIsReplaced: the plan has passed, a later step
// found the key refused and left the request. The next run takes a key that
// works, says so in the status and plans again with it. Without the request the
// cloud is not asked again.
func TestAKeyThatDiesAfterThePlanIsReplaced(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	_, err := w.run()
	must(t, err)
	w.refuse = map[string]bool{ownKeyFix["access_key"]: true}
	probes := len(w.probes)
	_, err = w.run()
	must(t, err)
	if len(w.probes) != probes {
		t.Errorf("%d probes after a plan without a request", len(w.probes)-probes)
	}
	w.status()[ownerwait.KeyRequest] = `{"provider":"huawei","fields":["access_key"]}`
	w.planVars = nil
	_, err = w.run()
	must(t, err)
	w.holds(ownAt, bootKey)
	w.noWait()
	if !strings.Contains(string(w.planVars), bootKey["secret_key"]) || strings.Contains(string(w.planVars), ownKeyFix["secret_key"]) {
		t.Error("no plan ran with the key that was taken")
	}
	if got := w.status()[KeyCloudKeyFingerprints]; got != `{"current":"`+cloudkey.Fingerprint("huawei", bootKey)+`"}` {
		t.Errorf("fingerprints %s", got)
	}
}

// TestAKeyWrittenAfterThePlanIsPlanned: the owner's new key at the own path is
// another one than the status speaks of. The step runs again for it.
func TestAKeyWrittenAfterThePlanIsPlanned(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	_, err := w.run()
	must(t, err)
	w.setOwnKey(ownKeyFix)
	w.planVars = nil
	_, err = w.run()
	must(t, err)
	if !strings.Contains(string(w.planVars), ownKeyFix["secret_key"]) {
		t.Error("no plan ran with the new key")
	}
	if got := w.status()[KeyCloudKeyFingerprints]; !strings.Contains(got, `"current":"`+cloudkey.Fingerprint("huawei", ownKeyFix)+`"`) {
		t.Errorf("fingerprints %s", got)
	}
}

// TestAProbeWithoutAVerdictTakesNoOtherKey: a cloud that does not answer has
// refused nothing. The run is tried again and no key is replaced.
func TestAProbeWithoutAVerdictTakesNoOtherKey(t *testing.T) {
	for _, point := range []string{"probe-silent", "probe-down"} {
		w := newWorld(t, "huawei", "supplied")
		w.setOwnKey(ownKeyFix)
		w.failAt = point
		if _, err := w.run(); err == nil || !errors.Is(err, ops.ErrTransient) {
			t.Fatalf("%s: %v", point, err)
		}
		w.holds(ownAt, ownKeyFix)
		if w.kv[asideAt] != nil || w.status()[KeyCloudKeyNotice] != "" {
			t.Errorf("%s: the key was set aside", point)
		}
		w.noWait()
		noKeyIn(t, w.status())
	}
}

// TestAPackThatCannotProbeGoesOn: the plan gate judges the key there.
func TestAPackThatCannotProbeGoesOn(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	w.failAt = "probe-unsupported"
	ev, err := w.run()
	must(t, err)
	if !strings.Contains(strings.Join(ev, "\n"), "cannot probe a key") {
		t.Errorf("evidence %q", ev)
	}
}

func jsonMap(m map[string]string) map[string]interface{} {
	out := map[string]interface{}{}
	for k, v := range m {
		out[k] = v
	}
	return out
}
