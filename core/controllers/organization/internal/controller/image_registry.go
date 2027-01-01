// The image registry of the per-Organization vCluster releases: the origin's
// until the Sovereign's cutover has moved this region to its own registry,
// the Sovereign's own afterwards (package upstreamwatch). The change enqueues
// every Organization, so the releases of the Organizations that exist are
// rendered again, not only those of the next one.
package controller

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch"
)

// registryHoldReason is the Ready reason of an Organization whose image
// registry cannot be known: nothing is written until it is.
const registryHoldReason = "RegistryUnknown"

// watchImageRegistry gives the Reconciler its Registry when it has none.
func (r *Reconciler) watchImageRegistry(mgr manager.Manager, b *builder.Builder) (*builder.Builder, error) {
	if r.Registry != nil {
		return b, nil
	}
	src, watch, err := upstreamwatch.Watch(mgr, "organization-controller", r.VClusterImageRegistry, r.everyOrganization, r.Log)
	if err != nil {
		return nil, err
	}
	r.Registry = src
	return b.WatchesRawSource(watch), nil
}

// everyOrganization answers a request for every Organization.
func (r *Reconciler) everyOrganization(ctx context.Context) ([]reconcile.Request, error) {
	var orgs orgapi.OrganizationList
	if err := r.List(ctx, &orgs); err != nil {
		return nil, fmt.Errorf("list organizations: %w", err)
	}
	out := make([]reconcile.Request, 0, len(orgs.Items))
	for i := range orgs.Items {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: orgs.Items[i].Name}})
	}
	return out, nil
}

// vclusterImageRegistry is the registry host a reconcile renders: the
// Registry's answer, or the configured host when the Reconciler has none.
func (r *Reconciler) vclusterImageRegistry() (string, error) {
	if r.Registry == nil {
		return r.VClusterImageRegistry, nil
	}
	reg, err := r.Registry.ImageRegistry()
	if err != nil {
		return "", err
	}
	return reg.Host, nil
}
