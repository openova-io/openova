package main

import (
	"os"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/usercredential"
)

// registerSessionUserCredential: a sovereign-admin (only, for now: OrgScopeGuard
// refuses an Organization manager first) stores a credential a person supplies
// (create or replace) in OpenBao, through catalyst-api's producer identity. The value is never
// answered and never logged; no route reads it back. See internal/usercredential.
func registerSessionUserCredential(rg chi.Router, d routeDeps) {
	route := usercredential.New(d.log, os.Getenv("CATALYST_OPENBAO_ADDR"))
	rg.Put("/api/v1/organizations/{org}/applications/{app}/credentials/{name}", route.Put)
}
