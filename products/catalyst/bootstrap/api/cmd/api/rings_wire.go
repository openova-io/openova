package main

import (
	"log/slog"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// newRingsRoute builds PUT /api/v1/sovereign/rings (SOV-765) with the commit
// library of package intent (intentGitConfig). Without that configuration the
// route has no Git and answers 503. getenv is os.Getenv in production.
func newRingsRoute(log *slog.Logger, getenv func(string) string) *lifecycle.RingsRoute {
	route := &lifecycle.RingsRoute{Log: log, FQDN: strings.TrimSpace(getenv("SOVEREIGN_FQDN"))}
	cfg, err := intentGitConfig(getenv)
	if err == nil {
		route.Git, err = gitwrite.New(cfg)
	}
	if err != nil {
		route.Git = nil
		log.Warn("rings: the commit library is not configured; the route answers 503", "err", err)
	}
	return route
}
