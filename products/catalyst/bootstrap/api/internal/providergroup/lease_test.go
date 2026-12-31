package providergroup

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/wiperesume/lease"
)

// Under a lost lease no group begins and each report says that nothing was
// touched. No adapter has the provider of these groups: a group that began would
// say that instead.
func TestNoGroupBeginsUnderALostLease(t *testing.T) {
	call := func(dir string) Call {
		return Call{Dir: filepath.Join(t.TempDir(), dir), Group: provisioner.ProviderGroup{Provider: "no-such-cloud"}}
	}
	calls := []Call{call("dep"), call("dep~r1")}
	hold, err := lease.New(t.TempDir()).Try("dep")
	if err != nil {
		t.Fatal(err)
	}
	ctx, release := hold.Context(context.Background())
	defer release()
	if err := Destroy(ctx, "dep", "s.example.com", calls, nil, func(string) {}); err == nil || errors.Is(err, lease.ErrLost) {
		t.Fatalf("under the lease the destroy did not begin: %v", err)
	}
	hold.End()

	if err := Destroy(ctx, "dep", "s.example.com", calls, nil, func(string) {}); !errors.Is(err, lease.ErrLost) {
		t.Errorf("Destroy: %v", err)
	}
	reports := WipeAll(ctx, WipeInput{DeploymentID: "dep"}, calls, func(string, string, string) {})
	if len(reports) != len(calls) {
		t.Fatalf("%d reports", len(reports))
	}
	for k, g := range reports {
		text := strings.Join(g.Errors, "\n")
		if g.TofuDestroyed || !strings.Contains(text, "not wiped: ") || !strings.Contains(text, "are untouched") {
			t.Errorf("group %d: %+v", k, g)
		}
	}
	if !strings.Contains(reports[1].Errors[0], lease.ErrLost.Error()) {
		t.Errorf("the first group to go does not name the lease: %v", reports[1].Errors)
	}
}
