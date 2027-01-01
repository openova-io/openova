package firstboot

import (
	"context"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/etcdsnapshotkey"
)

// TestTheRemovalKnowsWhatTheFirstBootLays: every file that the boot of a given
// machine lays, and every file of the snapshot timer, is one the removal takes.
func TestTheRemovalKnowsWhatTheFirstBootLays(t *testing.T) {
	b, _, log := newTestBoot(t, newLogServer(t, 200).URL, nil)
	given(t, b)
	files := func() (out []string) {
		if err := filepath.WalkDir(b.root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				out = append(out, strings.TrimPrefix(p, b.root))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := files()
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	laid := slices.DeleteFunc(files(), func(p string) bool { return slices.Contains(before, p) })
	known := slices.Concat(clusterPlaces, lastPlaces, dataDirs, homeFolders, // not emptiedPlaces: what is in one keeps it
		[]string{"/etc/resolv.conf", "/etc/systemd/resolved.conf.d/90-no-stub.conf"}) // the record keeps both, and the removal puts them back
	for _, p := range append(laid, etcdsnapshotkey.Placed...) {
		if !slices.ContainsFunc(known, func(k string) bool { return p == k || below(p, k) }) {
			t.Errorf("the removal does not know %s", p)
		}
	}
}

// TestTheSnapshotTimerIsEnded: no run of it starts while the machine is emptied,
// and a neighbour of its program stays.
func TestTheSnapshotTimerIsEnded(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	const other = "/usr/local/lib/sovereign-ops/of-the-owner"
	s.put(other, "")
	s.cmds = nil
	_, err := s.m.remove(context.Background(), true)
	s.must(err)
	at := -1
	for _, line := range []string{"systemctl stop k3s", "systemctl stop etcd-snapshot-key.timer", "systemctl stop etcd-snapshot-key.service", "systemctl disable etcd-snapshot-key.timer", "systemctl daemon-reload"} {
		i := slices.Index(s.cmds, line)
		if i <= at {
			t.Errorf("%q is missing or too early: %v", line, s.cmds)
		}
		at = i
	}
	for _, p := range append([]string{timerWants + "/" + etcdsnapshotkey.TimerUnit}, etcdsnapshotkey.Placed...) {
		if s.m.exists(p) {
			t.Errorf("%s is left", p)
		}
	}
	if !s.m.exists(other) {
		t.Error("a file of the owner is gone")
	}
}
