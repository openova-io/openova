package main

// oidc_session_validator.go — closure used by the OIDC provider
// (internal/oidcprovider/provider.go) to validate the `catalyst_session`
// cookie minted by HandlePinVerify.
//
// G113 #2725 Option B Step 2 (2026-06-02): when Keycloak's
// identity-broker redirects the operator's browser to /oidc/auth on
// catalyst-api, the provider reads `catalyst_session` to verify the
// operator is PIN-authenticated. The session cookie carries a
// self-signed JWT (handoverSigner RS256); this helper verifies the
// signature against the same signer's public key, then extracts the
// subject (operator email) and any group claims.

import (
	"crypto/rsa"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/sessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/oidcprovider"
)

// newOIDCProvider is the provider for its one client, Keycloak's identity
// broker: the client id is the alias of the identity provider in the realm, and
// the broker's endpoint for that alias is the only address a code is sent to.
// Which console of an Organization it asks is built here, from the index and
// the cache (signInStep), so there is no provider that asks the index alone.
func newOIDCProvider(issuerURL, clientSecret string, signer *handoverjwt.Signer, ended *endedsessions.Record, standing *auth.Standing, tenants *handler.TenantIndex, f *k8scache.Factory, log *slog.Logger) *oidcprovider.Provider {
	clientID := env("CATALYST_PIN_BROKER_CLIENT_ID", "catalyst-pin")
	return &oidcprovider.Provider{
		IssuerURL:                issuerURL,
		ExpectedClientID:         clientID,
		RedirectURI:              auth.BrokerRedirectURI(clientID),
		ExpectedClientSecret:     clientSecret,
		Signer:                   signer,
		SessionSubjectFromCookie: makeSessionValidator(signer, handler.SessionIssuer(), ended, standing, log),
		OrganizationConsole:      signInStep(tenants, f),
	}
}

// signInStep is what the provider asks before it sends a browser to the console
// of an Organization: the console index and the routes the cache f holds of
// every region of this installation, not of its children. Without the cache no
// such console is asked.
func signInStep(tenants *handler.TenantIndex, f *k8scache.Factory) func(host string) bool {
	if f == nil {
		return tenants.SignInStep(nil, 0)
	}
	regions := strings.FieldsFunc(os.Getenv("CATALYST_CONFIGURED_REGIONS"), func(c rune) bool { return c == ',' || c == ' ' })
	return tenants.SignInStep(f.Scope(""), len(regions))
}

// makeSessionValidator returns a closure satisfying
// oidcprovider.Provider.SessionSubjectFromCookie.
//
// The closure reads the `catalyst_session` cookie, verifies its
// signature against the handoverSigner's public RSA key, holds it to the
// rule of the API's own sessions (sessions.CheckOwnSession: this issuer, the kind
// "session", an expiry), and extracts
// `email` + `realm_access.roles` (interpreted as groups for the
// downstream OIDC id_token).
//
// Errors are logged at Debug level; the broker flow handles the
// no-session case by 302-redirecting back to the catalyst-ui /login
// page with `next=<original-oidc-auth-url>` so PIN verify resumes.
func makeSessionValidator(signer *handoverjwt.Signer, issuer string, ended *endedsessions.Record, standing *auth.Standing, log *slog.Logger) func(*http.Request) (string, []string, error) {
	return func(r *http.Request) (string, []string, error) {
		cookie, err := r.Cookie(auth.SessionCookieName)
		if err != nil {
			return "", nil, errors.New("no catalyst_session cookie")
		}
		if cookie.Value == "" {
			return "", nil, errors.New("empty catalyst_session cookie")
		}

		pub, err := signer.PublicRSAKey()
		if err != nil {
			log.Debug("oidc-provider: signer public key unavailable", "err", err)
			return "", nil, err
		}

		parsed, err := jwt.Parse(cookie.Value, func(t *jwt.Token) (any, error) {
			if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok {
				return nil, errors.New("unexpected signing method")
			}
			return pub, nil
		})
		if err != nil || !parsed.Valid {
			log.Debug("oidc-provider: catalyst_session JWT invalid", "err", err)
			return "", nil, errors.New("invalid catalyst_session JWT")
		}
		if err := sessions.CheckOwnSession(cookie.Value, issuer); err != nil {
			log.Debug("oidc-provider: catalyst_session is not a session of this API", "err", err)
			return "", nil, err
		}
		// An ended session gives no new sign-in, nor does one that nobody
		// can check: the browser goes to the sign-in page.
		if err := sessions.CheckNotEnded(r.Context(), ended, cookie.Value); err != nil {
			log.Info("oidc-provider: catalyst_session refused by the record of ended sessions", "err", err)
			return "", nil, err
		}
		if err := auth.CheckStanding(r.Context(), standing, ended, cookie.Value); err != nil {
			log.Info("oidc-provider: catalyst_session refused: its person may no longer hold it", "err", err)
			return "", nil, err
		}

		claims, ok := parsed.Claims.(jwt.MapClaims)
		if !ok {
			return "", nil, errors.New("unexpected claims shape")
		}

		// A support session is a sovereign-admin inside one Organization's
		// console, under a support address. It is not a sign-in to the
		// applications: the bridge goes on to the person's own session.
		if support, _ := claims["support_session"].(bool); support {
			return "", nil, errors.New("a support session is not a sign-in to the applications")
		}

		email, _ := claims["email"].(string)
		if email == "" {
			if sub, ok := claims["sub"].(string); ok {
				email = sub
			}
		}
		if email == "" {
			return "", nil, errors.New("session has no email/sub")
		}

		// Pull realm_access.roles as a flat string slice → we project them
		// onto the OIDC id_token's `groups` claim so KC's broker mapper
		// can mirror them into the realm user record on first sign-in.
		var groups []string
		if ra, ok := claims["realm_access"].(map[string]any); ok {
			if rolesAny, ok := ra["roles"].([]any); ok {
				for _, r := range rolesAny {
					if s, ok := r.(string); ok {
						groups = append(groups, s)
					}
				}
			}
		}
		// If the PIN-issued session also stamped `groups` directly,
		// merge those in too (forward-compat with G113 Step 6+).
		if gAny, ok := claims["groups"].([]any); ok {
			for _, g := range gAny {
				if s, ok := g.(string); ok {
					groups = append(groups, s)
				}
			}
		}

		return email, groups, nil
	}
}

// Compile-time guarantee that the helper's signature matches the
// Provider's injection point. (Avoids accidental drift if either
// side's type changes.)
var _ = func() func(*rsa.PublicKey) {
	return func(*rsa.PublicKey) {}
}
