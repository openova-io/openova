package main

import (
	"net/http"
	"os"

	"github.com/go-chi/chi/v5"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/migration"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
)

// registerSessionMigration adds the routes of a virtual-machine migration
// (MIG-151): every object and every action is a validated commit of the fleet
// repository, the credential of a source goes to OpenBao only, and the
// machines of a source are read through the vm-migration controller. A write
// is refused while the primary region does not serve the migration kinds. See
// internal/migration.
func registerSessionMigration(rg chi.Router, d routeDeps) {
	route := &migration.Route{
		Log:  d.log,
		Deps: newMachineIntentDeps(d.h.K8sCache, os.Getenv),
		Served: migration.Discover(func(clusterID string) kubernetes.Interface {
			if f := d.h.K8sCache(); f != nil {
				return f.CoreClient(clusterID)
			}
			return nil
		}, migration.DiscoveryWait),
		Vault: modelkeys.NewBao(os.Getenv("CATALYST_OPENBAO_ADDR")),
		Machines: migration.Machines{
			BaseURL:      migration.ControllerURL,
			IdentityFile: migration.IdentityFile,
			Client:       &http.Client{Timeout: migration.ControllerWait},
		},
	}
	route.Register(rg)
}
