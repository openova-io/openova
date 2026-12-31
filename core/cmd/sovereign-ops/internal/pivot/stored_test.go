package pivot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
)

const unitCustody = "tofu-state/" + unitFix + "/terraform.tfstate"

// handedWorld is the mixed world with a bootstrap unit on each cloud, after a
// run that took over every state.
func handedWorld(t *testing.T) *world {
	w := twoClouds(t)
	w.withUnit()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "infra", "providers", "huawei", "workspaces", "base.yaml"))
	must(t, err)
	w.base = string(b)
	_, err = w.run()
	must(t, err)
	return w
}

// stored reads the states of the bucket as parent-release does.
func (w *world) stored() ([]StoredState, error) {
	return storedStates(context.Background(), w.cfg, deps{cluster: w, tofu: tofuFake{w}, identityBin: "provider-identity", lookPath: w.lookPath,
		login: func(context.Context) (store, string, error) { return w, baoTokenFix, nil }})
}

// TestANewerBundleIsTakenOver: the parent sent a newer state after the
// take-over. The next run pushes it, plans on it and ends well, which takes the
// mark that the pivot is owed away; a run after it does nothing again.
func TestANewerBundleIsTakenOver(t *testing.T) {
	for file, c := range map[string]struct {
		key   string
		newer []byte
		plan  string // the state whose plan runs again
	}{
		"terraform.tfstate":             {stateKey, stateDoc(lineageFix, 12, 4), stateKey},
		unitCustody:                     {unitKey(unitFix), stateDoc(unitLineageFix, 6, 3), ""},
		awsFolder + "terraform.tfstate": {awsKeyName, stateDoc(awsLineage, 8, 3), awsKeyName},
		awsFolder + "tofu-state/edge/terraform.tfstate": {awsUnitKey, stateDoc(awsLineage+"-edge", 3, 2), ""},
	} {
		t.Run(file, func(t *testing.T) {
			w := handedWorld(t)
			plans := w.plans[c.plan].n
			w.addCustody(map[string][]byte{file: c.newer})
			w.status()[ownerwait.KeyPivotOwed] = "true"
			ev, err := w.run()
			must(t, err)
			if string(w.at(c.key)) != string(c.newer) {
				t.Fatalf("the bucket's %s holds %s, not the newer state; evidence %q", c.key, w.at(c.key), ev)
			}
			if c.plan != "" && w.plans[c.plan].n != plans+1 {
				t.Errorf("%d plans on the newer state, want one", w.plans[c.plan].n-plans)
			}
			if w.status()[ownerwait.KeyPivotOwed] != "" {
				t.Error("the pivot is still owed")
			}
			all, err := w.stored()
			must(t, err)
			want, err := StateOf(c.newer)
			must(t, err)
			for _, s := range all {
				if s.File == file && (!s.Held || s.State != want || s.Recorded != want) {
					t.Errorf("a read of the bucket finds %+v, want %+v held and recorded", s, want)
				}
			}
			if ev, err = w.run(); err != nil || !strings.Contains(ev[1], "done before; ") {
				t.Errorf("a later run: %v, evidence %q", err, ev)
			}
		})
	}
}

// TestARemovedStateIsPutBack: a state that is gone from the bucket is read as
// not held, and the next run pushes it again from the custody bundle.
func TestARemovedStateIsPutBack(t *testing.T) {
	w := handedWorld(t)
	all, err := w.stored()
	must(t, err)
	files := map[string]string{}
	for _, s := range all {
		if !s.Held || s.State != s.Recorded {
			t.Errorf("%+v is not held as recorded", s)
		}
		files[s.File] = s.Key
	}
	if len(files) != 4 || files["terraform.tfstate"] != stateKey || files[unitCustody] != unitKey(unitFix) ||
		files[awsFolder+"terraform.tfstate"] != awsKeyName || files[awsFolder+"tofu-state/edge/terraform.tfstate"] != awsUnitKey {
		t.Fatalf("the states read: %v", files)
	}
	delete(w.buckets, unitKey(unitFix))
	all, err = w.stored()
	must(t, err)
	for _, s := range all {
		if s.Held != (s.File != unitCustody) {
			t.Errorf("%s: held is %t", s.Key, s.Held)
		}
	}
	_, err = w.run()
	must(t, err)
	if string(w.at(unitKey(unitFix))) != string(stateDoc(unitLineageFix, 4, 2)) {
		t.Errorf("the bucket holds %s", w.at(unitKey(unitFix)))
	}
}

// TestBothWroteOn: the parent and the Sovereign each changed the state after
// the take-over (serial 4). No serial says which one is right, so the run stops
// and names it, whichever serial is the higher one. A Sovereign that only
// counted the serial on, without a change, takes the newer bundle.
func TestBothWroteOn(t *testing.T) {
	for name, c := range map[string]struct {
		mine, theirs []byte
		says         string // empty: the newer bundle is taken over
	}{
		"the Sovereign is ahead":     {stateDoc(unitLineageFix, 7, 1), stateDoc(unitLineageFix, 5, 3), "nothing is pushed over either"},
		"the parent is ahead":        {stateDoc(unitLineageFix, 5, 1), stateDoc(unitLineageFix, 7, 3), "nothing is pushed over either"},
		"both at one serial":         {stateDoc(unitLineageFix, 5, 1), stateDoc(unitLineageFix, 5, 3), "serial 5"},
		"the Sovereign changed none": {stateDoc(unitLineageFix, 5, 2), stateDoc(unitLineageFix, 7, 3), ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := handedWorld(t)
			w.buckets[unitKey(unitFix)] = c.mine
			w.addCustody(map[string][]byte{unitCustody: c.theirs})
			_, err := w.run()
			want := c.mine
			if c.says == "" {
				must(t, err)
				want = c.theirs
			} else if err == nil || !strings.Contains(err.Error(), unitKey(unitFix)) || !strings.Contains(err.Error(), c.says) {
				t.Errorf("want a stop that names the state, got %v", err)
			}
			if string(w.at(unitKey(unitFix))) != string(want) {
				t.Errorf("the bucket holds %s", w.at(unitKey(unitFix)))
			}
		})
	}
}

// TestAStateNobodyTakesOver: a unit's state of the bundle that the pack does
// not list stops the run before anything is pushed.
func TestAStateNobodyTakesOver(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	w.addCustody(map[string][]byte{"tofu-state/gone/terraform.tfstate": stateDoc("gone", 1, 1)})
	if _, err := w.run(); err == nil || !strings.Contains(err.Error(), "tofu-state/gone/terraform.tfstate") || w.bucket != nil {
		t.Errorf("%v", err)
	}
}

// TestTheBundleMayBeGone: once the custody bundle is deleted, the record alone
// is judged and a finished push stays done.
func TestTheBundleMayBeGone(t *testing.T) {
	w := handedWorld(t)
	delete(w.kv, custodyPath)
	p := &pivot{cfg: w.cfg, d: deps{}, kit: kit{deploymentID: deployment}, kv: w, status: w.status(), red: &redactor{}}
	why, err := p.handedNewer(context.Background(), baseTarget(), &tfstate{Serial: 9, Lineage: lineageFix})
	if err != nil || why != "" {
		t.Errorf("%q, %v", why, err)
	}
}

// TestAReadOfTheBucketThatCannotBeJudged: without the pivot's record there is
// nothing to compare with, and the pivot is owed.
func TestAReadOfTheBucketThatCannotBeJudged(t *testing.T) {
	w := handedWorld(t)
	delete(w.status(), KeyBootstrapUnits)
	var owed *ownerwait.PivotOwed
	if _, err := w.stored(); !errors.As(err, &owed) {
		t.Errorf("no record of the units: %v", err)
	}
}
