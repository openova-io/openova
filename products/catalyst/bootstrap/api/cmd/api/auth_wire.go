package main

import (
	"os"
	"time"

	"github.com/openova-io/openova/core/services/shared/sessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
)

// sessionCheck is the check of the console's sessions: those of the realm of
// the identity server at kcAddr, and those this API signs itself with signer
// (Keycloak 24.7 and later has no legacy token exchange). The check holds the
// signer, never a copy of its key: the release renews that key while the
// process runs. ownSigned says whether the signer has a key to check with.
func sessionCheck(kcAddr string, signer *handoverjwt.Signer) (cfg *auth.Config, ownSigned bool) {
	realm := env("CATALYST_KC_REALM", "openova")
	cfg = &auth.Config{
		KeycloakAddr: kcAddr,
		Realm:        realm,
		ClientID:     auth.ConsoleClientID(),
		RealmIssuers: auth.RealmIssuers(realm),
		LocalIssuer:  handler.SessionIssuer(),
		RedirectURI:  os.Getenv("CATALYST_KC_REDIRECT_URI"),
		CookieSecret: os.Getenv("CATALYST_SESSION_COOKIE_SECRET"),
		JWKSCache:    sessions.NewJWKSCache(kcAddr+"/realms/"+realm+"/protocol/openid-connect/certs", 10*time.Minute),
	}
	if signer != nil {
		if _, err := signer.PublicRSAKey(); err == nil {
			cfg.LocalSigner, ownSigned = signer, true
		}
	}
	return cfg, ownSigned
}
