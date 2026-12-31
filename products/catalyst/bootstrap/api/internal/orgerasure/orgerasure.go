// Package orgerasure is the console edge of a customer's erasure (BSS-623).
// Every route forwards to the billing service with the caller's own role, as
// the voucher routes do. Billing decides who may erase and holds the report.
package orgerasure

import (
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
)

// Forward sends the request to the billing service through the Organization
// gateway, with a bearer minted from the caller's session.
type Forward func(w http.ResponseWriter, r *http.Request, method, upstreamPath string)

// Routes serves the four erasure routes.
type Routes struct {
	Forward Forward
}

// GetSettings serves GET /api/v1/org/billing/erasure-settings.
func (e *Routes) GetSettings(w http.ResponseWriter, r *http.Request) {
	e.Forward(w, r, http.MethodGet, "/api/billing/admin/erasure-settings")
}

// PutSettings serves PUT /api/v1/org/billing/erasure-settings.
func (e *Routes) PutSettings(w http.ResponseWriter, r *http.Request) {
	e.Forward(w, r, http.MethodPut, "/api/billing/admin/erasure-settings")
}

// Request serves POST /api/v1/org/billing/erasures.
func (e *Routes) Request(w http.ResponseWriter, r *http.Request) {
	e.Forward(w, r, http.MethodPost, "/api/billing/admin/erasures")
}

// Report serves GET /api/v1/org/billing/erasures/{id}.
func (e *Routes) Report(w http.ResponseWriter, r *http.Request) {
	e.Forward(w, r, http.MethodGet, "/api/billing/admin/erasures/"+url.PathEscape(chi.URLParam(r, "id")))
}
