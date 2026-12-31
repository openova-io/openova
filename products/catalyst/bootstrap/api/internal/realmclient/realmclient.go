// Package realmclient builds the two Keycloak clients of this API from its
// environment: the one of the sign-in by code and the one of the Sovereign's
// realm.
package realmclient

import (
	"cmp"
	"fmt"
	"os"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/secretfile"
)

// Code returns the client of the sign-in by code, or the error of CodeSecret.
// Without an address of its own it takes the shared one: the parent has one
// Keycloak with two realms.
func Code() (*keycloak.Client, error) {
	secret, err := CodeSecret()
	if err != nil {
		return nil, err
	}
	return keycloak.New(
		cmp.Or(os.Getenv("CATALYST_OPENOVA_KC_ADDR"), os.Getenv("CATALYST_KC_ADDR"), "http://keycloak-zero.keycloak-zero.svc.cluster.local"),
		cmp.Or(os.Getenv("CATALYST_OPENOVA_KC_REALM"), "openova"),
		cmp.Or(os.Getenv("CATALYST_OPENOVA_KC_SA_CLIENT_ID"), "catalyst-zero-server"),
		secret,
	), nil
}

// CodeSecret returns the client secret of the PIN-login Keycloak
// client. A mothership names its own client in CATALYST_OPENOVA_KC_SA_CLIENT_SECRET.
// A Sovereign's PIN login uses the realm's catalyst-api-server client, whose
// secret the store generates and the chart mounts as a file (SEC-224); the
// Secret the chart renders carries no client secret any more. When neither is
// there it returns the read error of the file, which says what failed.
func CodeSecret() (string, error) {
	if v := os.Getenv("CATALYST_OPENOVA_KC_SA_CLIENT_SECRET"); v != "" {
		return v, nil
	}
	v, err := secretfile.ServerClientSecret()
	if err != nil {
		return "", fmt.Errorf("CATALYST_OPENOVA_KC_SA_CLIENT_SECRET is not set and the catalyst-api-server client secret is not readable: %w", err)
	}
	return v, nil
}

// Sovereign returns the client of the Sovereign's realm, with the
// catalyst-api-server client secret from its mounted file (SEC-224), or the
// read error of that file.
func Sovereign() (*keycloak.Client, error) {
	secret, err := secretfile.ServerClientSecret()
	if err != nil {
		return nil, fmt.Errorf("the catalyst-api-server client secret is not readable: %w", err)
	}
	return keycloak.New(
		cmp.Or(os.Getenv("CATALYST_KC_ADDR"), "http://keycloak.keycloak.svc.cluster.local:8080"),
		cmp.Or(os.Getenv("CATALYST_KC_REALM"), "sovereign"),
		cmp.Or(os.Getenv("CATALYST_KC_SA_CLIENT_ID"), "catalyst-api-server"),
		secret,
	), nil
}
