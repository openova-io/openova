package main

import (
	"context"
	"log/slog"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providersapi"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// CLD-162: the program wires the engine's reader of installation documents
// once, when it starts (configureProcess), to the reader of the providers routes: outside a cluster both lists
// and the read by name fail as the routes' reader fails, and a program
// without the wiring has no reader at all.
func TestTheEngineReadsTheInstallationsOfTheProvidersRoutes(t *testing.T) {
	oldList, oldRead := provisioner.ListInstallations, provisioner.ReadInstallation
	t.Cleanup(func() { provisioner.ListInstallations, provisioner.ReadInstallation = oldList, oldRead })
	provisioner.ListInstallations, provisioner.ReadInstallation = nil, nil
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")

	configureProcess(slog.New(slog.DiscardHandler))
	if provisioner.ListInstallations == nil || provisioner.ReadInstallation == nil {
		t.Fatal("the engine has no reader of installation documents")
	}
	_, want := providersapi.FromCluster(jobauth.InCluster)(context.Background())
	if want == nil {
		t.Fatal("the routes' reader read a cluster outside one")
	}
	if _, err := provisioner.ListInstallations(context.Background()); err == nil || err.Error() != want.Error() {
		t.Errorf("ListInstallations: %v; want the routes' reader's %v", err, want)
	}
	if _, err := provisioner.ReadInstallation(context.Background(), "test-installation"); err == nil || err.Error() != want.Error() {
		t.Errorf("ReadInstallation: %v; want the routes' reader's %v", err, want)
	}
}
