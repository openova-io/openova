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
	res := &providers.WipeResult{TofuDestroyed: true, KindsRead: []string{"servers"}, VerifiedZeroOrphans: p.verifies.Load(), DisksLeft: p.left.Load(), ProviderPurge: map[string][]string{}}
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

// diskLeftRecord is a failed record of the disk leaver, 25 hours old, with its
// kubeconfig and its working directory, and an account key no wipe reads.
func diskLeftRecord(t *testing.T, id string) (h *Handler, dep *Deployment, st *store.Store, root, kubeconfig string) {
	t.Helper()
	s5Reset()
	diskLeft.Store(true)
	diskVerified.Store(false)
	root = t.TempDir()
	kubeconfigs := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	operatorCredentialFiles(t, "huawei", nil)
	st, err := store.New(storeDirForBackgroundWriters(t))
	if err != nil {
		t.Fatal(err)
	}
	h = NewWithStoreAndKubeconfigsDir(silentLogger(), &fakePDM{}, st, kubeconfigs)
	dep = s5Dep(id, false)
	dep.reapAfter = time.Millisecond
	dep.Request.Provider, dep.Request.Regions[0].Provider = diskLeaverName, diskLeaverName
	dep.Request.Credentials = map[string]string{"token": "fixture-not-a-secret"}
	dep.Status, dep.FinishedAt = "failed", time.Now().Add(-25*time.Hour)
	s5Seed(t, filepath.Join(root, id), `{"a":1}`)
	kubeconfig = filepath.Join(kubeconfigs, id+".yaml")
	if err := os.WriteFile(kubeconfig, []byte("none"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.deployments.Store(id, dep)
	h.persistDeployment(dep)
	return h, dep, st, root, kubeconfig
}

// kept says what of the record is still there.
func kept(h *Handler, st *store.Store, id, root, kubeconfig string) [4]bool {
	_, inMemory := h.deployments.Load(id)
	_, noRecord := st.Load(id)
	_, noKubeconfig := os.Stat(kubeconfig)
	_, noWorkdir := os.Stat(filepath.Join(root, id))
	return [4]bool{inMemory, noRecord == nil, noKubeconfig == nil, noWorkdir == nil}
}

var keptWhole = [4]bool{true, true, true, true}

// The janitor keeps a failed record whose wipe left a disk although no server
// lives, also after a restart, and the next wipe is accepted; after a wipe that
// left none the record is gone.
func TestJanitor_KeepsTheRecordOfADiskLeft(t *testing.T) {
	for name, restart := range map[string]bool{"the same process": false, "after a restart": true} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "")
			h, dep, st, root, kubeconfig := diskLeftRecord(t, "0a1b2c3d4e5f6a7d")
			if w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody); w.Code != 202 {
				t.Fatalf("wipe: status %d: %s", w.Code, w.Body.String())
			}
			waitForWipeDone(t, dep, 60*time.Second)
			if restart {
				rec, err := st.Load(dep.ID)
				if err != nil {
					t.Fatal(err)
				}
				// The record as a restart reads it, in the handler that restored nothing:
				// a new one would watch its own copy of the record, whose ClusterMesh
				// loop no wipe of dep ends.
				dep = fromRecord(rec)
				dep.reapAfter = time.Millisecond
				dep.Request.Credentials = map[string]string{"token": "fixture-not-a-secret"}
				h.deployments.Store(dep.ID, dep)
			}
			dep.mu.Lock()
			dep.FinishedAt = time.Now().Add(-25 * time.Hour)
			dep.mu.Unlock()
			h.runJanitorPass(root, 24*time.Hour, time.Hour)
			if got := kept(h, st, dep.ID, root, kubeconfig); got != keptWhole {
				t.Fatalf("after the janitor: in memory, stored, kubeconfig, working directory = %v, want all kept: nothing else names the disk", got)
			}
			diskLeft.Store(false)
			dep.mu.Lock()
			dep.lastWipeReport = nil
			dep.mu.Unlock()
			if w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody); w.Code != 202 {
				t.Fatalf("second wipe: status %d: %s", w.Code, w.Body.String())
			}
			waitForWipeDone(t, dep, 60*time.Second)
			dep.mu.Lock()
			left, status := dep.disksLeft, dep.Status
			dep.mu.Unlock()
			if left || status != "wiped" {
				t.Errorf("after a wipe that left nothing: mark %v, status %q", left, status)
			}
		})
	}
}

// The janitor's own destroy leaves a disk: the record keeps the mark, so the
// next pass, which finds no server, does not reap it. A destroy that leaves
// none ends the record.
func TestJanitor_ItsOwnDestroyMarksADiskLeft(t *testing.T) {
	t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "true")
	h, dep, st, root, kubeconfig := diskLeftRecord(t, "0a1b2c3d4e5f6a7e")
	var alive atomic.Bool
	alive.Store(true)
	h.janitorFailedInfraProbe = func(context.Context, *Deployment, string) (bool, error) { return alive.Load(), nil }
	h.runJanitorPass(root, 24*time.Hour, time.Hour)
	if rec, err := st.Load(dep.ID); err != nil || !rec.DisksLeft {
		t.Fatalf("stored record: mark %v (%v), want the mark of the disk the destroy left", rec.DisksLeft, err)
	}
	alive.Store(false)
	t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "")
	h.runJanitorPass(root, 24*time.Hour, time.Hour)
	if got := kept(h, st, dep.ID, root, kubeconfig); got != keptWhole {
		t.Fatalf("after the next pass: in memory, stored, kubeconfig, working directory = %v, want all kept", got)
	}
	t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "true")
	diskLeft.Store(false)
	h.runJanitorPass(root, 24*time.Hour, time.Hour)
	if got := kept(h, st, dep.ID, root, kubeconfig); got != [4]bool{} {
		t.Errorf("after a destroy that left nothing: in memory, stored, kubeconfig, working directory = %v, want all gone", got)
	}
}

// The process ends in the middle of a wipe: the record holds the request, which
// is stored before the destroy, and no word on the disks. The janitor keeps it
// although no server lives; one whose wipe nobody asked for goes as before.
func TestJanitor_KeepsTheRecordOfAWipeThatNeverEnded(t *testing.T) {
	t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", "")
	for name, tc := range map[string]struct {
		asked bool
		want  [4]bool
	}{"the wipe was asked": {true, keptWhole}, "no wipe was asked": {false, [4]bool{}}} {
		t.Run(name, func(t *testing.T) {
			h, dep, st, root, kubeconfig := diskLeftRecord(t, "0a1b2c3d4e5f6a7f")
			rec, err := st.Load(dep.ID)
			if err != nil {
				t.Fatal(err)
			}
			if rec.WipeAskedAt = nil; tc.asked {
				at := time.Now().Add(-26 * time.Hour)
				rec.WipeAskedAt = &at
			}
			if err := st.Save(rec); err != nil {
				t.Fatal(err)
			}
			if rec, err = st.Load(dep.ID); err != nil || rec.DisksLeft {
				t.Fatalf("stored record: mark %v (%v), want a record without the mark", rec.DisksLeft, err)
			}
			// The record as a restart reads it, in the handler that restored nothing:
			// a new one would watch its own copy of the record and save that again.
			dep = fromRecord(rec)
			dep.Request.Credentials = map[string]string{"token": "fixture-not-a-secret"}
			h.deployments.Store(dep.ID, dep)
			h.runJanitorPass(root, 24*time.Hour, time.Hour)
			if got := kept(h, st, dep.ID, root, kubeconfig); got != tc.want {
				t.Errorf("after the janitor: in memory, stored, kubeconfig, working directory = %v, want %v", got, tc.want)
			}
		})
	}
}
