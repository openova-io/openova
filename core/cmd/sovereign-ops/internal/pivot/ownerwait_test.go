package pivot

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
)

func waitOf(t *testing.T, status map[string]string) ownerwait.Wait {
	t.Helper()
	var w ownerwait.Wait
	if err := json.Unmarshal([]byte(status[ownerwait.KeyWait]), &w); err != nil {
		t.Fatalf("%s = %q: %v", ownerwait.KeyWait, status[ownerwait.KeyWait], err)
	}
	return w
}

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

const wantRequest = `{"provider":"huawei","fields":["access_key","project_id","secret_key"]}`

// TestTheOwnerIsAskedForTheKey: a supplied Sovereign without a key of its own
// records what it waits for; the key ends the wait, and the request ends when
// a plan has passed with the key.
func TestTheOwnerIsAskedForTheKey(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	if _, err := w.run(); err == nil {
		t.Fatal("the run passed without an own key")
	}
	got := waitOf(t, w.status())
	if got.Reason != ownerwait.OwnKeyRequired || got.Step != "ownership-pivot" || got.Provider != "huawei" || got.CheckedAt != "2026-12-06T09:00:00Z" ||
		!strings.Contains(got.Detail, "CredentialRequired: ") {
		t.Errorf("wait %+v", got)
	}
	if w.status()[ownerwait.KeyStep] != "ownership-pivot" || w.status()[ownerwait.KeyRequest] != wantRequest {
		t.Errorf("step %q, request %q", w.status()[ownerwait.KeyStep], w.status()[ownerwait.KeyRequest])
	}
	noKeyIn(t, w.status())

	w.setOwnKey(ownKeyFix)
	_, err := w.run()
	must(t, err)
	for _, k := range []string{ownerwait.KeyWait, ownerwait.KeyStep, ownerwait.KeyRequest} {
		if w.status()[k] != "" {
			t.Errorf("after the pivot %s = %q", k, w.status()[k])
		}
	}
	if len(w.probes) != 1 {
		t.Errorf("%d probes, want 1", len(w.probes))
	}
	noKeyIn(t, w.status())
}

// TestAKeyTheCloudRefusesIsAskedForAgain: it is a wait and no failed plan, and
// the next key ends it.
func TestAKeyTheCloudRefusesIsAskedForAgain(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	w.failAt = "probe-refused"
	_, err := w.run()
	if err == nil || !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "CredentialRefused: ") {
		t.Fatalf("run: %v", err)
	}
	if got := waitOf(t, w.status()); got.Reason != ownerwait.OwnKeyRefused {
		t.Errorf("wait %+v", got)
	}
	if w.status()[ownerwait.KeyRequest] != wantRequest || w.status()["pivot.credential-install"] != "" || len(w.tofuArgs) != 0 {
		t.Errorf("request %q, mark %q, tofu %v", w.status()[ownerwait.KeyRequest], w.status()["pivot.credential-install"], w.tofuArgs)
	}
	noKeyIn(t, w.status())
	_, err = w.run()
	must(t, err)
	if w.status()[ownerwait.KeyWait] != "" {
		t.Errorf("the wait stays: %q", w.status()[ownerwait.KeyWait])
	}
}

// TestAProbeWithoutAVerdictIsNoWait: the owner is not asked for another key
// when it is not known whether the cloud accepts this one, and an old wait
// goes.
func TestAProbeWithoutAVerdictIsNoWait(t *testing.T) {
	for _, point := range []string{"probe-silent", "probe-down"} {
		w := newWorld(t, "huawei", "supplied")
		if _, err := w.run(); err == nil {
			t.Fatal("the run passed without an own key")
		}
		w.setOwnKey(ownKeyFix)
		w.failAt = point
		if _, err := w.run(); err == nil || !errors.Is(err, ops.ErrTransient) {
			t.Fatalf("%s: %v", point, err)
		}
		if w.status()[ownerwait.KeyWait] != "" || w.status()[ownerwait.KeyStep] != "" {
			t.Errorf("%s: the wait stays: %q", point, w.status()[ownerwait.KeyWait])
		}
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

// TestTheRequestStaysOpenUntilThePlanPasses: the owner can replace a key that
// the cloud knows but that may not do what the plan needs.
func TestTheRequestStaysOpenUntilThePlanPasses(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	w.failAt = "plan"
	if _, err := w.run(); err == nil {
		t.Fatal("the run passed with a failed plan")
	}
	if w.status()[ownerwait.KeyRequest] != wantRequest || w.status()[ownerwait.KeyWait] != "" {
		t.Errorf("request %q, wait %q", w.status()[ownerwait.KeyRequest], w.status()[ownerwait.KeyWait])
	}
}
