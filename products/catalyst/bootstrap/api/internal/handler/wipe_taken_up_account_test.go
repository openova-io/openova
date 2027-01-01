package handler

import (
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/removal"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// A wipe that a restart broke off goes on with the access that the start finds.
// When that one opens another account than the installation's, nothing is asked to
// be destroyed, and the record is failed with the reason; with the own one it ends.
func TestWipeBrokenOffByARestart_ComparesTheAccountFirst(t *testing.T) {
	for _, c := range []struct {
		name, mounted, status string
		wipes, standing       int
	}{
		{"the access of another account", "b-secret", "failed", 0, 3},
		{"the access of its own account", "OWN-VALUE", "wiped", 1, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, dep, records := ownInstallation(t, "dep-taken-up-account", ownState, nil)
			twoCloudFiles(t, map[string]string{"cloud-credential." + accountCloud + ".access_key": c.mounted})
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
			if standing, wipes := accountFake.counts(); standing != c.standing || wipes != c.wipes {
				t.Errorf("%d objects stand after %d destroys, want %d after %d", standing, wipes, c.standing, c.wipes)
			}
			again.mu.Lock()
			status, why := again.Status, again.Error
			again.mu.Unlock()
			if status != c.status || (c.status == "failed" && !strings.Contains(why, "is not that of the account the installation was made in")) {
				t.Errorf("status %q, reason %q; want %q", status, why, c.status)
			}
		})
	}
}
