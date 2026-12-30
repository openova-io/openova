package main

import (
	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentcall"
)

func registerPublicHandover(r chi.Router, d routeDeps) {
	h := d.h
	// Sovereign-side handover ARCHIVE RECEIVER (issue #317 / #933,
	// fix #3379). Catalyst-Zero's exportTofuArchiveToChild POSTs the sealed
	// OpenTofu state here (https://api.<sov-fqdn>/api/v1/handover/
	// tofu-archive) so the new Sovereign writes it to OpenBao
	// `secret/catalyst/tofu-phase0-archive` and auto-fires the cutover
	// engine (ReceiveTofuArchive). It is a server-to-server call with no
	// browser and so no catalyst_session cookie: the route lives OUTSIDE
	// RequireSession, as the kubeconfig PUT (#183/#634), the cloud-init-log
	// PUT (#3132) and AuthHandover (#606) do. Inside it (#317) a real
	// Sovereign answered 401 to every archive, the archive was never sealed
	// and the cutover never started (#3379). What stands in the session's
	// place is the parent's signature: parentcall.Only takes nothing but a
	// token the parent signed for this Sovereign and this route.
	r.Group(func(r chi.Router) {
		r.Use(newParentCalls(d.log).Only(parentcall.TofuArchive))
		r.Post("/api/v1/handover/tofu-archive", h.ReceiveTofuArchive)
	})
	// The release (SOV-430): the child, which holds its own OpenTofu state,
	// releases the parent with the release token the parent sent in that
	// archive. A server-to-server call with no session, so outside
	// RequireSession; the token is its authorisation. Parent side only.
	r.With(d.self.MothershipOnly).Post("/api/v1/handover/finalise/{id}", newCustody(d.log, h).Finalise)
}

func registerSessionHandover(rg chi.Router, d routeDeps) {
	h := d.h
	rg.Get("/api/v1/handover/public-key", h.GetHandoverPublicKey)
}
