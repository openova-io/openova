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
// gives it the dependencies of the Organization routes, and has them after;
// its day-2 uninstall (CTL-207) likewise has the Application dependencies
// only after setK8sCache.
func TestOrgIntake_SetK8sCacheHandsTheOrganizationIntentToTheRoute(t *testing.T) {
	orgIntakeIntent.set(nil)
	orgIntakeApps.set(nil)
	t.Cleanup(func() { orgIntakeIntent.set(nil); orgIntakeApps.set(nil) })
	if _, err := orgIntakeIntent.deps(context.Background()); !errors.Is(err, intent.ErrOrganizationsNotReady) {
		t.Fatalf("before the cache: %v, want ErrOrganizationsNotReady", err)
	}
	if _, err := orgIntakeApps.deps(context.Background(), "acme"); !errors.Is(err, intent.ErrNotConfigured) {
		t.Fatalf("the uninstall before the cache: %v, want ErrNotConfigured", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f, err := k8scache.NewFactory(k8scache.Config{Logger: log, Registry: k8scache.NewRegistry()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)

	setK8sCache(testServer(t), log, &handler.Handler{}, nil, nil, f, k8scache.NewSARCache(), "")

	orgIntakeIntent.mu.Lock()
	got := orgIntakeIntent.get
	orgIntakeIntent.mu.Unlock()
	if got == nil {
		t.Fatal("setK8sCache did not hand the Organization routes' dependencies to the internal create route")
	}
	orgIntakeApps.mu.Lock()
	apps := orgIntakeApps.get
	orgIntakeApps.mu.Unlock()
	if apps == nil {
		t.Fatal("setK8sCache did not hand the Application dependencies to the day-2 uninstall: every uninstall answers 503")
	}
}
