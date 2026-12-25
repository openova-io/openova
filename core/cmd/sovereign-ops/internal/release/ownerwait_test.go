package release

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

func waitOf(t *testing.T, status map[string]string) ownerwait.Wait {
	t.Helper()
	var w ownerwait.Wait
	if err := json.Unmarshal([]byte(status[ownerwait.KeyWait]), &w); err != nil {
		t.Fatalf("%s = %q: %v", ownerwait.KeyWait, status[ownerwait.KeyWait], err)
	}
	return w
}

// TestTheOwnerIsToldToDeleteTheBootstrapKey: while something still uses the
// key the owner is told not yet to delete it, then that he may, and once the
// cloud refuses it the time stands in the status and the wait is gone.
func TestTheOwnerIsToldToDeleteTheBootstrapKey(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "supplied")
	f.firstBootNodes()
	if _, err := run(ctx, f.cfg, f.d); !errors.Is(err, rotation.ErrOldCredentialStillValid) {
		t.Fatalf("run: %v", err)
	}
	if w := waitOf(t, f.status()); w.Reason != ownerwait.BootstrapKeyInUse || w.Step != "parent-release" || w.Provider == "" {
		t.Errorf("nodes that still use the key: %+v", w)
	}

	f = newFixture(t, "supplied")
	if _, err := run(ctx, f.cfg, f.d); !errors.Is(err, rotation.ErrOldCredentialStillValid) {
		t.Fatalf("run: %v", err)
	}
	if w := waitOf(t, f.status()); w.Reason != ownerwait.BootstrapKeyStillValid || f.status()[ownerwait.KeyStep] != "parent-release" {
		t.Errorf("nothing uses the key: %+v", w)
	}
	if f.status()[ownerwait.KeyRequest] != "" || f.status()[ownerwait.KeyBootstrapDeadAt] != "" {
		t.Errorf("status %v", f.status())
	}

	f.identity.revoked = true
	if _, err := run(ctx, f.cfg, f.d); err != nil {
		t.Fatal(err)
	}
	if f.status()[ownerwait.KeyWait] != "" || f.status()[ownerwait.KeyStep] != "" || f.status()[ownerwait.KeyBootstrapDeadAt] == "" {
		t.Errorf("after the key is dead: %v", f.status())
	}
}

// TestMintedModeNeverWaitsForTheOwner: the hand-over revokes the key itself,
// so a key that still works after that is a failure.
func TestMintedModeNeverWaitsForTheOwner(t *testing.T) {
	f := newFixture(t, "minted")
	f.identity.accepted = true
	f.identity.revoked = true
	if _, err := run(context.Background(), f.cfg, f.d); !errors.Is(err, rotation.ErrOldCredentialStillValid) {
		t.Fatalf("run: %v", err)
	}
	if f.status()[ownerwait.KeyWait] != "" {
		t.Errorf("wait %q", f.status()[ownerwait.KeyWait])
	}
}
