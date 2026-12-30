package controller

import "github.com/openova-io/openova/core/controllers/pkg/upstream"

// imageRegistry is the registry the release values of a pass name. The
// parameters of an Application and the values of a Blueprint keep the host
// they were written with, the origin's: it is replaced where the release is
// rendered, so the releases that exist follow the cutover without a write to
// any Application. A Reconciler without a Registry leaves every value as it is.
func (r *Reconciler) imageRegistry() (upstream.ImageRegistry, error) {
	if r.Registry == nil {
		return upstream.ImageRegistry{}, nil
	}
	return r.Registry.ImageRegistry()
}
