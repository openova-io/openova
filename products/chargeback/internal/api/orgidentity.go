package api

import (
	"net/http"

	"github.com/openova-io/openova/products/chargeback/internal/access"
)

// decideOrganizationIdentity answers whose record a customer is, when the
// synchronisation could not decide between an earlier Organization of the
// name and the one there now (DESIGN.md §4.2). The body repeats the uid the
// page showed, so an answer about one Organization is never applied to
// another that has taken the name since.
func (h *Handler) decideOrganizationIdentity(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireSovereign(w, r, access.CustomersManage); !ok {
		return
	}
	var in struct {
		Decision  string `json:"decision"`
		Candidate string `json:"candidate"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	c, err := h.Store.DecideOrganizationIdentity(r.Context(), r.PathValue("id"), in.Decision, in.Candidate)
	if err != nil {
		storeErr(w, err)
		return
	}
	h.audit(r, &c.ID, "customer.organization_identity", map[string]any{"decision": in.Decision, "organization_uid": in.Candidate})
	writeJSON(w, http.StatusOK, c)
}
