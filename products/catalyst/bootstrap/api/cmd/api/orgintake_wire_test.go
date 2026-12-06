package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// TestOrgIntake_SetK8sCacheHandsTheOrganizationIntentToTheRoute — the
// internal create route (CTL-205) answers intent-not-ready until setK8sCache
// gives it the dependencies of the Organization routes, and has them after.
func TestOrgIntake_SetK8sCacheHandsTheOrganizationIntentToTheRoute(t *testing.T) {
	orgIntakeIntent.set(nil)
	t.Cleanup(func() { orgIntakeIntent.set(nil) })
	if _, err := orgIntakeIntent.deps(context.Background()); !errors.Is(err, intent.ErrOrganizationsNotReady) {
		t.Fatalf("before the cache: %v, want ErrOrganizationsNotReady", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f, err := k8scache.NewFactory(k8scache.Config{Logger: log, Registry: k8scache.NewRegistry()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)

	setK8sCache(log, &handler.Handler{}, f, k8scache.NewSARCache(), "")

	orgIntakeIntent.mu.Lock()
	got := orgIntakeIntent.get
	orgIntakeIntent.mu.Unlock()
	if got == nil {
		t.Fatal("setK8sCache did not hand the Organization routes' dependencies to the internal create route")
	}
}
