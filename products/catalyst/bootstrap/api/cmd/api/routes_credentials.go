package main

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/agenttoken"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/tryroute"
)

func registerPublicCredentials(r chi.Router, d routeDeps) {
	h := d.h
	// Wizard pre-submit credential validators — also pre-auth surfaces.
	// The operator types Hetzner / S3 / Dynadot creds in the wizard
	// BEFORE PIN auth (so a typo surfaces at the prompt, not 5 minutes
	// into `tofu apply`). Each endpoint is read-only — it probes the
	// credential against the upstream API and returns 200/400. No state
	// change on success. Same pre-auth treatment as /subdomains/check.
	//
	// Except for a pack whose caller names the address that is connected to:
	// that one is tried with a session, through the same three middlewares as
	// the session routes (routes.go).
	guard := tryroute.Guard(auth.RequireSession(h.GetAuthConfig(), d.log), h.OrgScopeGuard,
		agenttoken.Restrict(orgroster.InCluster, h.AuditBus(), h.SelfDeploymentID, d.log))
	r.Method(http.MethodPost, "/api/v1/credentials/validate", guard(http.HandlerFunc(h.ValidateCredentials)))
	r.Post("/api/v1/credentials/object-storage/validate", h.ValidateObjectStorageCredentials)
}
