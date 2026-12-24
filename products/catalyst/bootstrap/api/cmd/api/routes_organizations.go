package main

import (
	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
)

func registerSessionOrganizations(rg chi.Router, d routeDeps) {
	h := d.h
	// Organization provisioning pipeline (issue #804). Marketplace
	// signup → vCluster + bp-* charts + DNS + cert + SSO clients
	// + Organization registry. State machine surfaced as steps[] in
	// the response so the SPA can render a progress timeline. The
	// reconciler is event-driven (NATS heartbeat-to-self per
	// ADR-0003 §3.5) so a Pod restart never strands a half-
	// provisioned Organization. See organization_provisioning.go for
	// the full state machine and organization_gitops.go for the
	// values of the initial Applications.
	//
	// #3383: canonical routes are `/api/v1/organizations[...]`. The
	// legacy `/api/v1/org/tenants[...]` paths stay as one-release
	// deprecation aliases (same handlers) so the marketplace SPA +
	// funnel-walk evidence survive the rename.
	//
	// The directory acts on every Organization, so it is a sovereign-admin's;
	// an Organization's session reads its own row in the list. The storefront's
	// sign-up has its own route, /api/v1/internal/organizations.
	admin := rg.With(handler.RequireSovereignAdmin)
	admin.Post("/api/v1/organizations", h.HandleCreateOrganization)
	rg.With(handler.RequireSovereignAdminOrOwnOrg(h)).Get("/api/v1/organizations", h.HandleListOrganizations)
	admin.Get("/api/v1/organizations/{id}", h.HandleGetOrganization)
	admin.Post("/api/v1/organizations/{id}/reconcile", h.HandleReconcileOrganization)
	admin.Delete("/api/v1/organizations/{id}", h.HandleDeleteOrganization)
	// Billing enforcement (products/chargeback DESIGN.md §9.7): the
	// reverse seam from a billing decision to the platform — commit
	// spec.suspended to the Organization's file (CTL-190), which the
	// org-controller honours by parking the per-Org Flux reconciliation
	// and surfacing a Suspended condition. A sovereign-admin's session, or
	// the chargeback application with a bearer session of that role. See
	// internal/handler/org_suspend.go.
	admin.Post("/api/v1/organizations/{id}/suspend", h.HandleSuspendOrganization)
	admin.Post("/api/v1/organizations/{id}/resume", h.HandleResumeOrganization)
	// Virtual keys of the Organization's Applications, the credential at the
	// model gateway (AIP-270). Intent routes for a sovereign-admin: the key
	// goes to OpenBao, its hash to the fleet repository. See internal/modelkeys.
	rg.Post("/api/v1/organizations/{id}/model-keys", d.modelKeys.Create)
	rg.Delete("/api/v1/organizations/{id}/model-keys/{name}", d.modelKeys.Delete)
}
