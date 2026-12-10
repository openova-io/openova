package main

import (
	"context"
	"sync"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// orgIntakeIntent hands the dependencies of the Organization routes to the
// internal create route of the storefront (internal/orgintake, CTL-205). The
// router is built before the informer cache exists; setK8sCache sets the
// dependencies once it does. Until then the route answers 503
// intent-not-ready, as the Organization routes do.
var orgIntakeIntent intentHandoff

// intentHandoff holds a dependency function that is set once, later than
// the router that reads it.
type intentHandoff struct {
	mu  sync.Mutex
	get func(context.Context) (intent.Deps, error)
}

func (o *intentHandoff) set(get func(context.Context) (intent.Deps, error)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.get = get
}

func (o *intentHandoff) deps(ctx context.Context) (intent.Deps, error) {
	o.mu.Lock()
	get := o.get
	o.mu.Unlock()
	if get == nil {
		return intent.Deps{}, intent.ErrOrganizationsNotReady
	}
	return get(ctx)
}

// orgIntakeApps hands the Application dependencies to the day-2 install and
// uninstall of the internal route (orgintake.New, apps), set by setK8sCache with the ones
// the console's Application routes use. Until then the route answers 503.
var orgIntakeApps appsHandoff

// appsHandoff holds the per-Organization Application dependency function.
type appsHandoff struct {
	mu  sync.Mutex
	get intent.DepsFunc
}

func (o *appsHandoff) set(get intent.DepsFunc) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.get = get
}

func (o *appsHandoff) deps(ctx context.Context, org string) (intent.Deps, error) {
	o.mu.Lock()
	get := o.get
	o.mu.Unlock()
	if get == nil {
		return intent.Deps{}, intent.ErrNotConfigured
	}
	return get(ctx, org)
}
