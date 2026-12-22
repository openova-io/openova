// Package endpoint holds where bp-vm-migration runs. The migration routes of
// catalyst-api and the hypervisor source of the machine inventory both reach
// its controller; the package imports nothing, so either may import it.
package endpoint

const (
	// Namespace is the namespace bp-vm-migration is installed in, the one of
	// every migration object.
	Namespace = "vm-migration-system"
	// ControllerURL is the in-cluster address of the vm-migration controller.
	ControllerURL = "http://vm-migration-controller." + Namespace + ".svc:8080"
)
