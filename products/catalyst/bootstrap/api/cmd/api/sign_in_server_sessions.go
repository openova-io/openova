package main

import (
	"cmp"
	"context"
	"os"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
)

// endRealmSessions ends a person's sessions at the sign-in server, with the
// service account that the sign-in by code uses (handler.OpenovaKCClientSecret).
func endRealmSessions(ctx context.Context, email string) error {
	secret, err := handler.OpenovaKCClientSecret()
	if err != nil {
		return err
	}
	return keycloak.New(
		cmp.Or(os.Getenv("CATALYST_OPENOVA_KC_ADDR"), os.Getenv("CATALYST_KC_ADDR"), "http://keycloak-zero.keycloak-zero.svc.cluster.local"),
		cmp.Or(os.Getenv("CATALYST_OPENOVA_KC_REALM"), os.Getenv("CATALYST_KC_REALM"), "openova"),
		cmp.Or(os.Getenv("CATALYST_OPENOVA_KC_SA_CLIENT_ID"), os.Getenv("CATALYST_KC_SA_CLIENT_ID"), "catalyst-zero-server"),
		secret,
	).EndUserSessions(ctx, email)
}
