// Package orgpayback is the console edge of an order's pay-back (BSS-629). It
// forwards to the billing service with the caller's own role. Billing decides
// who may pay back, moves the money and holds the record.
package orgpayback

import (
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
)

// Routes serves GET and POST /api/v1/org/orders/{id}/pay-back.
type Routes struct {
	// Forward sends the request to the billing service through the Organization
	// gateway, with a bearer minted from the caller's session.
	Forward func(w http.ResponseWriter, r *http.Request, method, upstreamPath string)
}

// Look forwards the question what a pay-back of the order would do now. It
// changes nothing.
func (p *Routes) Look(w http.ResponseWriter, r *http.Request) { p.forward(w, r, http.MethodGet) }

// PayBack forwards the request for the one order in its path.
func (p *Routes) PayBack(w http.ResponseWriter, r *http.Request) { p.forward(w, r, http.MethodPost) }

func (p *Routes) forward(w http.ResponseWriter, r *http.Request, method string) {
	p.Forward(w, r, method, "/api/billing/admin/orders/"+url.PathEscape(chi.URLParam(r, "id"))+"/pay-back")
}
