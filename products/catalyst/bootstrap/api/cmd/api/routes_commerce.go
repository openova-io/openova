package main

import (
	"cmp"
	"context"
	"os"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/commerce"
)

// registerPublicCommerce registers the routes of concern commerce that need
// no session. GET /api/v1/commerce/offer serves the committed offer, the
// public price list that order capture and the storefront read (BSS-102;
// docs/adr/0028-commerce-and-billing.md, decision B5); it reads the carrier
// ConfigMap through newOfferSource (commerce_wire.go), whose informer starts
// here, for the life of the process and not at the first request, which would
// find it empty. Registering the route also starts the adoption of the
// default offer for the life of the process (startCommerce), as the decision
// routes start their sweep where they are registered (newDecisionRoutes):
// main() may not grow (scripts/check-api-structure.py).
func registerPublicCommerce(r chi.Router, d routeDeps) {
	startCommerce(context.Background(), d.log, os.Getenv, d.h.AuditBus())
	source := newOfferSource(cmp.Or(d.ctx, context.Background()), d.h, os.Getenv)
	source.start()
	route := &commerce.OfferRoute{Source: source, Log: d.log}
	r.Get("/api/v1/commerce/offer", route.ServeHTTP)
}
