package main

import (
	"fmt"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// newMachineIntentDeps builds the dependencies of the writes of the machine
// operations policies (INF-490) over the informer cache that factory gives
// (h.K8sCache in production), read on every call: the router is built before
// the cache starts. Each write is one commit through package intent
// (intentOnce). An installation without the configuration of the commit
// library (catalyst-zero: no SOVEREIGN_FQDN) is intent.ErrNotConfigured, which
// the routes answer 503 git-not-configured; until the cache has started a call
// is intent.ErrNotReady, which the routes answer 503 intent-not-ready with a
// Retry-After.
func newMachineIntentDeps(factory func() *k8scache.Factory, getenv func(string) string) func() (intent.Deps, error) {
	once := &intentOnce{factory: factory, getenv: getenv}
	return func() (intent.Deps, error) {
		if _, err := intentGitConfig(getenv); err != nil {
			return intent.Deps{}, notConfiguredErr{err}
		}
		if factory() == nil {
			return intent.Deps{}, fmt.Errorf("%w: the informer cache is not started", intent.ErrNotReady)
		}
		return once.get()
	}
}
