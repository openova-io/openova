package pivot

import (
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/etcdsnapshotkey"
)

// TestSnapshotContract holds the replacement of the cloud key to the unit that
// changes the etcd snapshots' pair on the nodes: the same places, the same marks
// on a Node, and every version one that the unit itself would name, on the way
// to a new pair and on the way back.
func TestSnapshotContract(t *testing.T) {
	for _, p := range [][2]string{
		{snapReader, etcdsnapshotkey.ReaderPath},
		{snapNamespace, etcdsnapshotkey.VersionNamespace},
		{snapObject, etcdsnapshotkey.VersionName},
		{snapVersionKey, etcdsnapshotkey.VersionKey},
		{bringup.SnapshotLoaded, etcdsnapshotkey.LoadedMark},
	} {
		if p[0] != p[1] {
			t.Errorf("the replacement says %q, the unit %q", p[0], p[1])
		}
	}

	// A replacement that goes through, and one that goes back once and then
	// goes through with a third key.
	c := newCkWorld(t)
	c.settled()
	unitNames(c, "new to")

	c = newCkWorld(t)
	c.held[peerID] = true
	c.up[peerID].refusedAK = newAK
	c.until(hour, 2*day, "back", func() bool { return strings.Contains(c.cloud.changes(), "delete new by first") })
	c.up[peerID].refusedAK, c.held[peerID] = "", false
	c.settled()
	unitNames(c, "first back", "third to")

	// What a node says while its pair is not known never counts as a pair.
	c = newCkWorld(t)
	c.upTo(7)
	c.stuck[peerID], c.unchecked = true, true
	c.up[peerID].cpNodes[peerID+"-cp1"] = etcdsnapshotkey.Changing
	for i := 0; i < 20; i++ {
		c.now = c.now.Add(6 * hour)
		c.slot()
	}
	if c.cloud.changes() != "make by first" {
		t.Errorf("a node says %s: calls %s", etcdsnapshotkey.Changing, c.cloud.changes())
	}
}

// unitNames holds every version the replacement asked for to the one the unit
// itself would name for the same pair, and wants those of want among them.
func unitNames(c *ckWorld, want ...string) {
	c.t.Helper()
	pair := map[string]map[string]string{"first": ownKeyFix, "new": newKeyFix, "third": key3Fix}
	had := map[string]bool{}
	for v := range c.versionsHad {
		part, known := strings.Split(v, "-"), false
		for name, k := range pair {
			p := map[string]string{bringup.StorageAccessKey: k["access_key"], bringup.StorageSecretKey: k["secret_key"]}
			if len(part) != 3 {
				break
			}
			if unit, err := etcdsnapshotkey.Version(p, part[1], part[2] == "back"); err == nil && unit == v {
				had[name+" "+part[2]], known = true, true
			}
		}
		if !known {
			c.t.Errorf("the unit would not name the version %q", v)
		}
	}
	for _, w := range want {
		if !had[w] {
			c.t.Errorf("no version %q; there were %v", w, had)
		}
	}
}
