// wipe_last_reading_test.go: what a wipe read after its destroy stands in the
// record, decides whether it closes, and is kept when it does (SOV-734).
package handler

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/removal"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

var (
	bucketLeft = &providers.WipeResult{TofuDestroyed: true, NotEmpty: true, KindsRead: []string{"servers", "buckets"}, ResidualOrphans: map[string][]string{"buckets": {"b"}}}
	bucketsNot = &providers.WipeResult{TofuDestroyed: true, KindsRead: []string{"servers"}, KindsNotRead: []string{"buckets"}}
)

// keptReading is the reading kept of the closed record id; nil when nothing was kept.
func keptReading(t *testing.T, records, id string) *store.LastReading {
	t.Helper()
	st, err := store.New(records)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := st.Deleted()
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range kept {
		if rec.ID == id {
			return rec.LastReading
		}
	}
	return nil
}

func answers(r *providers.WipeResult) {
	accountFake.mu.Lock()
	accountFake.left = r
	accountFake.mu.Unlock()
}

// Three wipes of one installation, the program restarted between them: what the
// first found stands until a reading of every kind finds it gone.
func TestWipe_TheRecordKeepsWhatWasRead(t *testing.T) {
	const own = `{"credentials":{"access_key":"OWN-VALUE"}}`
	h, dep, records := ownInstallation(t, "dep-last-reading", ownState, bucketLeft)
	root := os.Getenv("CATALYST_TOFU_WORKDIR")
	dep.Result = &provisioner.Result{SovereignFQDN: dep.Request.SovereignFQDN}
	for _, step := range []struct {
		name   string
		answer *providers.WipeResult
		clouds string
		left   bool
	}{
		{"a bucket is left", bucketLeft, "servers, buckets; not read: none", true},
		{"the buckets could not be read", bucketsNot, "servers; not read: buckets", true},
		{"all read, nothing left", nil, "servers, buckets; not read: none", false},
	} {
		answers(step.answer)
		if w := callWipeDeployment(h, dep.ID, "", own); w.Code != http.StatusAccepted {
			t.Fatalf("%s: the wipe answered %d: %s", step.name, w.Code, w.Body)
		}
		waitForWipeDone(t, dep, 60*time.Second)
		if !step.left {
			break
		}
		if !recordStands(t, records, dep.ID) || keptReading(t, records, dep.ID) != nil {
			t.Fatalf("%s: the record is closed", step.name)
		}
		h, dep, _ = restarted(t, records, dep.ID)
		t.Setenv("CATALYST_TOFU_WORKDIR", root)
		last := dep.lastReading
		if !last.Names() || !slices.Equal(last.Left["buckets"], []string{"b"}) || !strings.Contains(strings.Join(last.Clouds, " "), step.clouds) {
			t.Fatalf("%s: after a restart the record says %+v", step.name, last)
		}
		if shown, _ := dep.State()["lastReading"].(*store.LastReading); shown != last {
			t.Errorf("%s: the state of the deployment does not show the reading", step.name)
		}
		if code, out := closeRecord(h, dep.ID, dep.Request.SovereignFQDN); code == http.StatusOK || !recordStands(t, records, dep.ID) {
			t.Fatalf("%s: the record was closed by hand: %d %+v", step.name, code, out)
		}
	}
	if recordStands(t, records, dep.ID) {
		t.Fatal("the record stands after a clean wipe")
	}
	if kept := keptReading(t, records, dep.ID); kept == nil || kept.Names() || kept.At == "" || !strings.Contains(strings.Join(kept.Clouds, " "), "servers, buckets; not read: none") {
		t.Errorf("kept of the closed record: %+v", kept)
	}
}

// A record whose account nothing tells is closed by hand, but never while the
// last reading names an object of the installation.
func TestCloseRecord_NotWhileAnObjectIsNamed(t *testing.T) {
	h, dep, records, _ := adoptedInstallation(t, "dep-named-left", "")
	dep.mu.Lock()
	dep.lastReading = &store.LastReading{At: "t", Left: map[string][]string{"scaling_groups": {"g"}}}
	dep.mu.Unlock()
	code, out := closeRecord(h, dep.ID, dep.Request.SovereignFQDN)
	if code == http.StatusOK || !recordStands(t, records, dep.ID) || !strings.Contains(out.Note, "scaling_groups: 1") {
		t.Fatalf("%d %+v; want it refused with the object named", code, out)
	}
	dep.mu.Lock()
	dep.lastReading = &store.LastReading{At: "t", Clouds: []string{"read"}}
	dep.mu.Unlock()
	if code, out := closeRecord(h, dep.ID, dep.Request.SovereignFQDN); code != http.StatusOK {
		t.Fatalf("%d %+v; want it closed", code, out)
	}
	if kept := keptReading(t, records, dep.ID); kept == nil || len(kept.Clouds) != 1 {
		t.Errorf("kept of the closed record: %+v", kept)
	}
}

// The clean-up destroys by the same rule: a kind that was not read keeps the
// record, and what was read stays with what is kept of a record it closes.
func TestJanitor_KeepsWhatItRead(t *testing.T) {
	h, dep, records := ownInstallation(t, "dep-janitor-reading", ownState, bucketsNot)
	twoCloudFiles(t, map[string]string{"cloud-credential." + accountCloud + ".access_key": "OWN-VALUE"})
	root := os.Getenv("CATALYST_TOFU_WORKDIR")
	if err := h.destroyFailedDeploymentInfra(context.Background(), dep, root); err == nil || !strings.Contains(err.Error(), "buckets") || dep.lastReading != nil {
		t.Fatalf("a kind not read: %v, %+v; want an error that names it", err, dep.lastReading)
	}
	answers(nil)
	if err := h.destroyFailedDeploymentInfra(context.Background(), dep, root); err != nil || dep.lastReading == nil {
		t.Fatalf("all read: %v, %+v", err, dep.lastReading)
	}
	dep.mu.Lock()
	target := reapTarget{ID: dep.ID, Reason: "failed-too-long", Status: dep.Status}
	dep.mu.Unlock()
	if err := h.reapDeployment(target, root); err != nil {
		t.Fatal(err)
	}
	if kept := keptReading(t, records, dep.ID); recordStands(t, records, dep.ID) || kept == nil || len(kept.Clouds) != 1 {
		t.Errorf("kept of the reaped record: %+v", kept)
	}
}

// A wipe that a restart takes up again follows the same rules.
func TestWipeBrokenOffByARestart_FollowsTheSameRules(t *testing.T) {
	for _, c := range []struct {
		name, region, ends string
		answer             *providers.WipeResult
		wipes              int
	}{
		{"all read", "ra", "wiped", nil, 1},
		{"a kind not read", "ra", "failed", bucketsNot, 1},
		{"an object left", "ra", "failed", bucketLeft, 1},
		{"the access names another region", "rb", "failed", nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, dep, records := ownInstallation(t, "dep-taken-up-rules", ownState, c.answer)
			twoCloudFiles(t, map[string]string{
				"cloud-credential." + accountCloud + ".access_key": "OWN-VALUE",
				"cloud-credential." + accountCloud + ".region":     c.region,
			})
			dep.mu.Lock()
			dep.Status, dep.removal = "wiping", &store.Removal{By: removal.ByWipe, Since: time.Now().UTC()}
			dep.wipeOrder = &store.WipeOrder{Access: map[string]string{accountCloud: "parent"}}
			rec := dep.toRecord()
			dep.mu.Unlock()
			st, err := store.New(records)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Save(rec); err != nil {
				t.Fatal(err)
			}
			root := twoRoots(t, dep)
			h, again, _ := restarted(t, records, dep.ID)
			t.Setenv("CATALYST_TOFU_WORKDIR", root)
			StartRestored(h)
			waitForWipeDone(t, again, 60*time.Second)
			status, why := stateOf(again)
			if _, wipes := accountFake.counts(); status != c.ends || wipes != c.wipes || recordStands(t, records, dep.ID) != (c.ends == "failed") {
				t.Errorf("status %q (%s) after %d destroys; want %q after %d", status, why, wipes, c.ends, c.wipes)
			}
		})
	}
}
