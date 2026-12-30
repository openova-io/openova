package main

import (
	"context"
	"log/slog"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
)

// newDecisionRoutes builds the decision routes R8 to R11 of the compliance
// plane (CMP-081) over the informer cache of h and the target of the posture
// routes (the cluster of the request and the read model), with the commit
// library of package intent (intentGitConfig). Without that configuration
// the routes have no Git and a write answers 503; without a cache they read
// no decision and no model. With Git it starts the sweep that removes the
// engine exception of a waiver that ended, for the life of the process.
// getenv is os.Getenv in production.
func newDecisionRoutes(log *slog.Logger, h *handler.Handler, getenv func(string) string) *decisions.Routes {
	var store compliance.Lister
	clusters := func() []string { return nil }
	if f := h.K8sCache(); f != nil {
		store, clusters = f, f.Scope("").Clusters // never a child's
	}
	src := decisions.NewSource(store)
	route := &decisions.Routes{FQDN: strings.TrimSpace(getenv("SOVEREIGN_FQDN")), Source: src, Clusters: clusters,
		Target: h.CompliancePosture().Target, OrgOf: src.OrgOf}
	cfg, err := intentGitConfig(getenv)
	if err == nil {
		var w *gitwrite.Client
		if w, err = gitwrite.New(cfg); err == nil {
			route.Git = w
		}
	}
	if err != nil {
		log.Warn("compliance decisions: the commit library is not configured; a write answers 503", "err", err)
	}
	route.Log = log
	route.Start(context.Background()) // the sweep of the engine exceptions of ended waivers (CMP-083); nothing without Git
	return route
}
