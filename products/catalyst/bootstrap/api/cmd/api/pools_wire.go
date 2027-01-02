package main

import (
	"log/slog"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/regions"
)

// newPoolsRoute builds the node pool routes (SOV-710) with the commit library
// of package intent (intentGitConfig): the pack is CLOUD_PROVIDER and the
// primary region is the first of the region registry. Without the commit
// library the route has no Git, and without SOVEREIGN_FQDN it has no folder
// of the fleet repository: in both cases its routes answer 503. JoinTokenEnds
// stays unset: nothing makes and renews that token yet, so the route refuses
// pools with bounds (ADR-0068). getenv is os.Getenv in production.
func newPoolsRoute(log *slog.Logger, getenv func(string) string) *lifecycle.PoolsRoute {
	route := &lifecycle.PoolsRoute{
		Log:  log,
		FQDN: strings.TrimSpace(getenv("SOVEREIGN_FQDN")),
		Pack: strings.TrimSpace(getenv(cloudprofile.ProviderEnv)),
		Primary: func() (string, bool) {
			r, ok := regions.Primary()
			return r.ID, ok
		},
		Clients: jobauth.InCluster,
		K3s:     &lifecycle.OwnK3s{Clients: jobauth.InCluster},
	}
	cfg, err := intentGitConfig(getenv)
	var client *gitwrite.Client
	if err == nil {
		client, err = gitwrite.New(cfg)
	}
	if err != nil {
		// route.Git stays a nil interface; a nil *Client in it would not be.
		log.Warn("node pools: the commit library is not configured; the writing routes answer 503", "err", err)
		return route
	}
	route.Git = client
	return route
}
