package main

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// newRegionsRoute builds POST /api/v1/sovereign/infrastructure/regions
// (SOV-970) with the commit library of package intent (intentGitConfig) and
// the reader of this Sovereign's effective cloud profile. Without that
// configuration the route has no Git and answers 503. getenv is os.Getenv in
// production.
func newRegionsRoute(log *slog.Logger, getenv func(string) string, profile func(context.Context) (*cloudprofile.Profile, error)) *lifecycle.RegionsRoute {
	route := &lifecycle.RegionsRoute{Log: log, FQDN: strings.TrimSpace(getenv("SOVEREIGN_FQDN")), Now: time.Now, Profile: profile, K3s: &lifecycle.OwnK3s{Clients: jobauth.InCluster}}
	cfg, err := intentGitConfig(getenv)
	if err == nil {
		route.Git, err = gitwrite.New(cfg)
	}
	if err != nil {
		route.Git = nil
		log.Warn("regions: the commit library is not configured; the route answers 503", "err", err)
	}
	return route
}
