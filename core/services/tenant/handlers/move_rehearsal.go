package handlers

import (
	"net/http"

	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// RehearsalReporter tells how the last rehearsal of the move of the
// Organizations ended (store.Rehearsal).
type RehearsalReporter interface {
	Report() store.RehearsalReport
}

// AdminMoveRehearsal handles GET /tenant/admin/move-rehearsal (superadmin): will
// the move of the Organizations into their new store succeed on this
// installation. It reads the report and starts nothing; the rehearsal runs at
// each start of the service. docs/RUNBOOKS.md 2.49 explains every field.
func (h *Handler) AdminMoveRehearsal(w http.ResponseWriter, r *http.Request) {
	if !requireSuperadmin(r) {
		respond.Error(w, http.StatusForbidden, "superadmin role required")
		return
	}
	if h.Rehearsal == nil {
		respond.Error(w, http.StatusServiceUnavailable, "this service rehearses no move")
		return
	}
	respond.OK(w, h.Rehearsal.Report())
}
