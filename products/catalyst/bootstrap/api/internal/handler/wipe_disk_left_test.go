package handler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// diskLeaver is a provider whose destroy ends well and which leaves a disk, or
// could not look for one, while left says so. Like the aws adapter it never
// verifies; verifies makes it claim that all the same.
type diskLeaver struct {
	s5Fake
	left, verifies *atomic.Bool
}

func (p diskLeaver) Wipe(context.Context, providers.WipeSpec, func(string)) (*providers.WipeResult, error) {
	res := &providers.WipeResult{TofuDestroyed: true, VerifiedZeroOrphans: p.verifies.Load(), DisksLeft: p.left.Load(), ProviderPurge: map[string][]string{}}
	if res.DisksLeft {
		res.Errors = []string{"ra: the disk vol-left of the storage driver is left"}
	}
	return res, nil
}

const diskLeaverName = "disk-leaver"

var diskLeft, diskVerified atomic.Bool

func init() {
	providers.RegisterProvider(diskLeaverName, diskLeaver{s5Fake{name: diskLeaverName}, &diskLeft, &diskVerified})
}

// A wipe that knows of a disk it left, or could not look for one, keeps the
// record, its kubeconfig, its working directory and its pool name, does not
// end as wiped, and is accepted again once the reap time has passed. The wipe
// that finds nothing left ends as before, also of a provider that never verifies.
func TestWipe_ADiskLeftKeepsTheRecordForASecondWipe(t *testing.T) {
	for name, tc := range map[string]struct{ further, verifies bool }{
		"one group":                        {},
		"a further group of a pair":        {further: true},
		"an adapter that says it verified": {verifies: true},
	} {
		t.Run(name, func(t *testing.T) {
			s5Reset()
			diskLeft.Store(true)
			diskVerified.Store(tc.verifies)
			root, kubeconfigs := t.TempDir(), t.TempDir()
			t.Setenv("CATALYST_TOFU_WORKDIR", root)
			st, err := store.New(storeDirForBackgroundWriters(t))
			if err != nil {
				t.Fatal(err)
			}
			pool := &fakePDM{}
			h := NewWithStoreAndKubeconfigsDir(silentLogger(), pool, st, kubeconfigs)
			dep := s5Dep("0a1b2c3d4e5f6a7c", tc.further)
			dep.reapAfter = time.Millisecond
			dep.Request.Credentials = map[string]string{"token": "fixture-not-a-secret"}
			dep.Request.SovereignDomainMode = "pool"
			dep.pdmPoolDomain, dep.pdmSubdomain = "pool.example", dep.ID
			last := len(dep.Request.Regions) - 1
			dep.Request.Regions[last].Provider = diskLeaverName
			if !tc.further {
				dep.Request.Provider = diskLeaverName
				dep.Request.Regions[0].Provider = diskLeaverName
			} else {
				s5Seed(t, filepath.Join(root, dep.ID+"~r1"), `{"b":1}`)
			}
			s5Seed(t, filepath.Join(root, dep.ID), `{"a":1}`)
			kubeconfig := filepath.Join(kubeconfigs, dep.ID+".yaml")
			if err := os.WriteFile(kubeconfig, []byte("none"), 0o600); err != nil {
				t.Fatal(err)
			}
			h.deployments.Store(dep.ID, dep)
			h.persistDeployment(dep)

			if w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody); w.Code != 202 {
				t.Fatalf("first wipe: status %d: %s", w.Code, w.Body.String())
			}
			waitForWipeDone(t, dep, 60*time.Second)
			report := reportOf(t, dep)
			next, _ := report["nextStep"].(string)
			if report["tofuDestroyed"] != true || report["disksLeft"] != true || report["recordRetained"] != true || report["verifiedZeroOrphans"] != false ||
				!strings.Contains(next, "a disk is left") || !strings.Contains(next, "POST /api/v1/deployments/"+dep.ID+"/wipe") {
				t.Errorf("report %v: want the destroy, the disk left, the kept record and how to ask again", report)
			}
			if rec, err := st.Load(dep.ID); err != nil || rec.Status != "failed" || !strings.Contains(rec.Error, "vol-left") {
				t.Errorf("stored record %+v (%v), want status failed and the disk's name", rec, err)
			}
			for _, kept := range []string{kubeconfig, filepath.Join(root, dep.ID)} {
				if _, err := os.Stat(kept); err != nil {
					t.Errorf("a second wipe needs it: %v", err)
				}
			}
			if got := pool.snapshotReleases(); len(got) != 0 {
				t.Errorf("the pool name was released with a disk standing: %v", got)
			}

			time.Sleep(200 * time.Millisecond) // well past reapAfter
			diskLeft.Store(false)
			dep.mu.Lock()
			dep.lastWipeReport = nil
			dep.mu.Unlock()
			if w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody); w.Code != 202 {
				t.Fatalf("second wipe: status %d: %s", w.Code, w.Body.String())
			}
			waitForWipeDone(t, dep, 60*time.Second)
			if report = reportOf(t, dep); report["disksLeft"] != nil || report["recordRetained"] != nil || report["localCleaned"] != true {
				t.Errorf("second report %v, want nothing left and the record gone", report)
			}
			if _, err := os.Stat(kubeconfig); !os.IsNotExist(err) {
				t.Errorf("the kubeconfig stays after the last wipe (%v)", err)
			}
		})
	}
}
