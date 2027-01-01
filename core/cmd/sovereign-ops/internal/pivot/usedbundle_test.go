package pivot

import (
	"context"
	"strings"
	"testing"
)

// bundleLeft counts the entries of the custody bundle in the store.
func bundleLeft(w *world) int {
	n := 0
	for path := range w.kv {
		if path == custodyPath || strings.HasPrefix(path, custodyPath+"/") {
			n++
		}
	}
	return n
}

// owing is a world whose cutover is over and whose bundle, in parts and with a
// part of an earlier hand-over beside them, is still there.
func owing(t *testing.T) *ckWorld {
	t.Helper()
	c := newCkWorld(t)
	inParts(t, c.world)
	must(t, c.world.put(context.Background(), custodyPath+"/earlier/000", map[string]interface{}{"data": "e30="}))
	c.status()[KeyBundleDeletionOwed] = custodyPath
	return c
}

// TestUsedBundleIsRemoved: the first run after the cutover removes the bundle
// with every part, says so in the status, and no later run does anything more.
// Every other value of the store stays.
func TestUsedBundleIsRemoved(t *testing.T) {
	t.Parallel()
	c := owing(t)
	removed := 0
	c.each = func(what string) {
		if strings.HasPrefix(what, "remove "+custodyPath) {
			removed++
		}
	}
	had := bundleLeft(c.world)
	if c.slot(); c.code != 0 || c.err != nil {
		t.Fatalf("exit %d, %v", c.code, c.err)
	}
	if n := bundleLeft(c.world); n != 0 || removed != had {
		t.Errorf("%d of %d entries are left after %d removals", n, had, removed)
	}
	if st := c.status(); st[KeyBundleDeletionOwed] != "" || st[KeyBundleDeletedAt] == "" {
		t.Errorf("the status says owed %q, deleted at %q", st[KeyBundleDeletionOwed], st[KeyBundleDeletedAt])
	}
	if c.kv[c.ownPath()] == nil || c.kv[baseSecretPath] == nil {
		t.Error("the removal took another value of the store")
	}
	if c.slot(); removed != had || c.err != nil {
		t.Errorf("a second run removed %d more entries (%v)", removed-had, c.err)
	}
}

// TestUsedBundleRemovalGoesOnAfterACut: a run that ends after any one of its
// effects leaves no bundle that reads as whole, and the next run finishes.
func TestUsedBundleRemovalGoesOnAfterACut(t *testing.T) {
	t.Parallel()
	entries := bundleLeft(owing(t).world)
	for at := 1; at <= entries; at++ {
		c := owing(t)
		c.die = c.effects + at
		c.slot()
		if c.kv[custodyPath] != nil {
			t.Fatalf("cut after effect %d (%s): the index is still there", at, c.diedAfter)
		}
		if n := bundleLeft(c.world); n != entries-at || c.status()[KeyBundleDeletionOwed] != custodyPath {
			t.Fatalf("cut after effect %d (%s): %d of %d entries left, owed %q", at, c.diedAfter, n, entries, c.status()[KeyBundleDeletionOwed])
		}
		if c.slot(); c.err != nil || bundleLeft(c.world) != 0 || c.status()[KeyBundleDeletionOwed] != "" {
			t.Fatalf("cut after effect %d: the next run leaves %d entries, owed %q (%v)", at, bundleLeft(c.world), c.status()[KeyBundleDeletionOwed], c.err)
		}
	}
}

// TestUsedBundleRefusedRemoval: a refused removal fails the run, stays owed and
// does not hold the replacement of the cloud key.
func TestUsedBundleRefusedRemoval(t *testing.T) {
	t.Parallel()
	c := owing(t)
	c.failPut = func(path string, _ map[string]interface{}) bool { return strings.HasPrefix(path, custodyPath) }
	if c.slot(); c.err == nil || !strings.Contains(c.err.Error(), "the used custody bundle is not removed") {
		t.Fatalf("a refused removal: %v", c.err)
	}
	if c.status()[KeyBundleDeletionOwed] != custodyPath || c.status()[KeyBundleDeletedAt] != "" {
		t.Errorf("the status says %v", c.status())
	}
	if c.state() == "" {
		t.Error("the replacement of the cloud key did not begin")
	}
}

// TestBundleIsKeptWhileNeeded: nothing is removed before the cutover is
// complete, before the Sovereign holds its own custody, without a deletion on
// record, while a further cloud is not taken over, or by a run that is not of
// cloud-key-replacement.
func TestBundleIsKeptWhileNeeded(t *testing.T) {
	t.Parallel()
	for name, prep := range map[string]func(c *ckWorld){
		"the cutover is not complete":             func(c *ckWorld) { c.status()["cutoverComplete"] = "false" },
		"the Sovereign holds no custody":          func(c *ckWorld) { c.status()["custodyHolder"] = "parent" },
		"no deletion is on record":                func(c *ckWorld) { delete(c.status(), KeyBundleDeletionOwed) },
		"the deletion on record is of other data": func(c *ckWorld) { c.status()[KeyBundleDeletionOwed] = "catalyst/other" },
	} {
		c := owing(t)
		prep(c)
		had := bundleLeft(c.world)
		if c.slot(); bundleLeft(c.world) != had || c.status()[KeyBundleDeletedAt] != "" {
			t.Errorf("%s: %d of %d entries are left", name, bundleLeft(c.world), had)
		}
	}
	c := owing(t)
	had := bundleLeft(c.world)
	if c.monthly(); bundleLeft(c.world) != had {
		t.Error("the monthly rotation removed the bundle")
	}
}

// TestBundleOfACloudNotTakenOverIsKept: a proof of an earlier release passed
// without the further cloud; its state is in the bundle alone.
func TestBundleOfACloudNotTakenOverIsKept(t *testing.T) {
	t.Parallel()
	w := twoClouds(t)
	w.status()["cutoverComplete"], w.status()["custodyHolder"] = "true", "self"
	w.status()[KeyBundleDeletionOwed] = custodyPath
	p := &pivot{cfg: w.cfg, d: deps{cluster: w, login: func(context.Context) (store, string, error) {
		t.Error("the run logged in to the store")
		return w, baoTokenFix, nil
	}}, status: w.status(), red: &redactor{}}
	var err error
	if p.kit, err = readKit(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	said, err := p.dropUsedBundle(context.Background())
	if err != nil || !strings.Contains(said, "the custody bundle is kept") || !strings.Contains(said, "r1") {
		t.Errorf("said %q, %v", said, err)
	}
	if w.kv[custodyPath] == nil {
		t.Error("the only copy of a cloud's state was removed")
	}
}
