package pivot

import (
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
)

// TestAKeyThatSharesAPartWithTheBootstrapKey: the owner's own key is no own
// key while one part of it is still the bootstrap key's, whatever project it
// names; no plan starts with it, and the owner is asked again.
func TestAKeyThatSharesAPartWithTheBootstrapKey(t *testing.T) {
	for name, key := range map[string]map[string]string{
		"the whole key under another project": {"access_key": bootKey["access_key"], "secret_key": bootKey["secret_key"], "project_id": "another-project"},
		"the access key only":                 {"access_key": bootKey["access_key"], "secret_key": ownKeyFix["secret_key"], "project_id": "another-project"},
		"the secret key only":                 {"access_key": ownKeyFix["access_key"], "secret_key": bootKey["secret_key"], "project_id": "another-project"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			w.setOwnKey(key)
			_, err := w.run()
			if err == nil || !strings.Contains(err.Error(), "is the bootstrap key, which the parent holds") {
				t.Fatalf("run: %v", err)
			}
			if got := waitOf(t, w.status()); got.Reason != ownerwait.OwnKeyRequired {
				t.Errorf("wait %+v", got)
			}
			if len(w.tofuArgs) != 0 {
				t.Errorf("a plan ran with it: %v", w.tofuArgs)
			}
			noKeyIn(t, w.status())
		})
	}
}
