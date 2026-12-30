package main

import (
	"log/slog"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// newReleaseRoute builds PUT and GET /api/v1/sovereign/release. Its version
// form, which sets RELEASE_VERSION, RELEASE_CHANNEL and RELEASE_AUTO in the
// regions' variables documents (SOV-520), commits with the commit library of
// package intent (intentGitConfig), the way the kit-keys route does. Without
// that configuration the version form answers 503 and the candidate form is
// unchanged. getenv is os.Getenv in production.
func newReleaseRoute(log *slog.Logger, getenv func(string) string) *lifecycle.ReleaseRoute {
	route := lifecycle.NewReleaseRoute(log)
	route.FQDN = strings.TrimSpace(getenv("SOVEREIGN_FQDN"))
	cfg, err := intentGitConfig(getenv)
	if err == nil {
		route.Git, err = gitwrite.New(cfg)
	}
	if err != nil {
		route.Git = nil
		log.Warn("release: the commit library is not configured; the version form answers 503", "err", err)
	}
	return route
}
