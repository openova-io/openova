// realm_address.go: the addresses of the configured Keycloak realm, and the
// client the console signs in with.
package auth

import (
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
)

// LogoutURL composes the OIDC RP-Initiated Logout URL from
// the live env. Returns empty when KC isn't configured. host is the host name
// the browser asked, without a port.
//
// Format (Keycloak v19+, RP-initiated logout draft):
//
//	{kc-addr}/realms/{realm}/protocol/openid-connect/logout?
//	  client_id=<catalyst-zero-ui>
//	  &post_logout_redirect_uri=<console-origin><post-logout-path>
//
// post_logout_redirect_uri MUST be in the catalyst-zero-ui client's
// `validRedirectUris` (set by the realm import).
//
// Path resolution (issue #721 followup, 2026-05-04):
//   - Catalyst-Zero (contabo): catalyst-ui is mounted under /sovereign/*
//     by Traefik (ingress `console-openova-tls` only proxies /sovereign/*
//     to the UI, not /). So /login on the bare host returns 404 from
//     the upstream Traefik. The correct post-logout target is
//     /sovereign/login.
//   - Sovereign clusters: catalyst-ui is mounted at root (the Cilium
//     Gateway HTTPRoute routes / → catalyst-ui). The correct post-
//     logout target is /login.
//
// Resolved by deriving from the existing CATALYST_POST_AUTH_REDIRECT
// env var (already set per environment to /sovereign/wizard on
// contabo, /wizard on Sovereigns): take its directory and append
// /login. Falls back to /sovereign/login (the contabo default) when
// the env var is unset, so the local-dev path (no ingress prefix)
// can override via CATALYST_KC_POST_LOGOUT_PATH.
//
// SOVEREIGN shape (#6870, measured on a pair 2026-09-06 and re-measured
// 2026-11-05): on a Sovereign the three inputs above are all wrong for
// a BROWSER, and each one alone dead-ends the sign-out:
//
//   - CATALYST_KC_ADDR is the IN-CLUSTER admin address
//     (http://keycloak.keycloak.svc.cluster.local) the catalyst-kc-sa-
//     credentials host-bridge publishes for server-side calls. The
//     browser cannot resolve it — the second hop ended on
//     chrome-error://chromewebdata with the page title
//     "keycloak.keycloak.svc.cluster.local".
//   - CATALYST_KC_CLIENT_ID is unset (its Secret is mothership-only), so
//     the default "catalyst-zero-ui" went on the wire. The sovereign
//     realm's SPA client is "catalyst-ui" (the UI's oidc.ts CLIENT_ID,
//     the org-controller's catalystUIClientID, and the realm import);
//     an unknown client_id makes Keycloak reject the post-logout URI:
//     `GET …/logout?client_id=catalyst-zero-ui&post_logout_redirect_uri=
//     https://console.<fqdn>/sovereign/login` → 400 "Invalid
//     redirect uri" (probed live against auth.<fqdn>).
//   - CATALYST_POST_AUTH_REDIRECT ships as /sovereign/components on every
//     Sovereign, so the derived path was /sovereign/login — but the
//     Sovereign SPA is mounted at the ROOT (urls.ts BASE='/', router
//     basepath '/'); its login route is /login. /sovereign/login is the
//     stale-bookmark URL G110 (#2706) had to defend against.
//
// So on a Sovereign — identified by SOVEREIGN_FQDN, the same
// discriminator buildKCBrokerURL uses — the end-session hop targets the
// PUBLIC issuer https://auth.<fqdn> (the host every login redirect
// already uses; see keycloakPublicBaseURL), names the realm's SPA client
// catalyst-ui, and returns to /login on the host the request came in on
// (the sovereign-admin console OR a per-Org console.<slug>.<pool>, whose
// catalyst_session cookie this handler just cleared). Keycloak then
// ends the realm SSO session and 302s back to that login page: probed
// live, `client_id=catalyst-ui&post_logout_redirect_uri=https://
// console.<fqdn>/login` → 302 Location: that URL. The
// explicit CATALYST_KC_PUBLIC_ADDR / CATALYST_KC_CLIENT_ID /
// CATALYST_KC_POST_LOGOUT_PATH overrides still win on every shape, and
// the Catalyst-Zero branch is byte-identical to before.
func LogoutURL(r *http.Request, host string) string {
	onSovereign := strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != ""
	kcBase := keycloakPublicBaseURL()
	if kcBase == "" {
		return ""
	}
	realm := configuredRealm()
	clientID := ConsoleClientID()
	scheme := "https"
	if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
		scheme = "http"
	}
	// host carries no :port suffix — Keycloak matches the
	// post_logout_redirect_uri against `https://console.<host>/*` as a
	// string prefix, so a `:443` authority would not match the wildcard.
	postLogout := scheme + "://" + host + resolvePostLogoutPath(onSovereign)
	q := url.Values{}
	q.Set("client_id", clientID)
	q.Set("post_logout_redirect_uri", postLogout)
	return kcBase + "/realms/" + realm + "/protocol/openid-connect/logout?" + q.Encode()
}

// configuredRealm is the realm people sign in to: CATALYST_KC_REALM, else
// sovereign on a Sovereign and openova on a parent.
func configuredRealm() string {
	if realm := os.Getenv("CATALYST_KC_REALM"); realm != "" {
		return realm
	}
	if strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != "" {
		return "sovereign"
	}
	return "openova"
}

// BrokerRedirectURI is the address at which the configured realm takes back a
// browser from its identity provider alias: the redirect_uri Keycloak sends to
// that provider, and the only one the provider accepts. "" without a Keycloak.
func BrokerRedirectURI(alias string) string {
	base := keycloakPublicBaseURL()
	if base == "" || alias == "" {
		return ""
	}
	return base + "/realms/" + configuredRealm() + "/broker/" + alias + "/endpoint"
}

// sovereignConsoleClientID is the sovereign realm's public PKCE client the
// catalyst-ui SPA authenticates with (bp-keycloak realm import; the UI's
// oidc.ts CLIENT_ID; the org-controller registers each per-Org console
// redirect onto this same client, #6509).
const sovereignConsoleClientID = "catalyst-ui"

// ConsoleClientID is the realm client the console signs in with: the
// override CATALYST_KC_CLIENT_ID, else catalyst-ui on a Sovereign and
// catalyst-zero-ui on a parent. The session check accepts a realm token only
// when it was issued to this client.
func ConsoleClientID() string {
	if explicit := strings.TrimSpace(os.Getenv("CATALYST_KC_CLIENT_ID")); explicit != "" {
		return explicit
	}
	if strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != "" {
		return sovereignConsoleClientID
	}
	return "catalyst-zero-ui"
}

// RealmIssuers returns the names under which the configured realm issues
// tokens: its public address, and the address this API dials (Keycloak
// answers with the host it was asked by when no fixed host is configured).
// Both are this installation's own Keycloak.
func RealmIssuers(realm string) []string {
	var out []string
	for _, base := range []string{keycloakPublicBaseURL(), os.Getenv("CATALYST_KC_ADDR")} {
		base = strings.TrimRight(strings.TrimSpace(base), "/")
		if base == "" || realm == "" {
			continue
		}
		if iss := base + "/realms/" + realm; !slices.Contains(out, iss) {
			out = append(out, iss)
		}
	}
	return out
}

// keycloakPublicBaseURL returns the Keycloak origin a BROWSER can reach
// (no trailing slash), for URLs that are handed to the user agent rather
// than dialled server-side. Resolution order:
//
//  1. CATALYST_KC_PUBLIC_ADDR — explicit operator override.
//  2. https://auth.<SOVEREIGN_FQDN> — every Sovereign's public issuer host
//     (bp-keycloak gateway.host; the same host buildKCBrokerURL and the UI's
//     buildOIDCEndpoints derive).
//  3. CATALYST_KC_ADDR — Catalyst-Zero, where the configured address has
//     always been the one the browser is sent to.
//
// Returns "" when none is set (CI / contabo bring-up without Keycloak).
func keycloakPublicBaseURL() string {
	if explicit := strings.TrimRight(strings.TrimSpace(os.Getenv("CATALYST_KC_PUBLIC_ADDR")), "/"); explicit != "" {
		return explicit
	}
	if sovFQDN := strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")); sovFQDN != "" {
		return "https://auth." + sovFQDN
	}
	return strings.TrimRight(os.Getenv("CATALYST_KC_ADDR"), "/")
}

// resolvePostLogoutPath picks the correct path to redirect operators
// back to after KC RP-initiated logout. See LogoutURL for
// the contabo-vs-Sovereign rationale. onSovereign short-circuits to the
// root-mounted SPA's /login (#6870); the CATALYST_POST_AUTH_REDIRECT
// derivation below is the Catalyst-Zero (/sovereign-prefixed) shape.
func resolvePostLogoutPath(onSovereign bool) string {
	// Explicit override wins — useful for local dev or unusual ingress
	// shapes (an operator running catalyst-ui on a different prefix).
	if explicit := strings.TrimSpace(os.Getenv("CATALYST_KC_POST_LOGOUT_PATH")); explicit != "" {
		return explicit
	}
	if onSovereign {
		return "/login"
	}
	// Derive from the post-AUTH redirect already configured for this
	// catalyst-api (the same path prefix applies — wizard and login are
	// sibling routes inside the SPA).
	if postAuth := strings.TrimSpace(os.Getenv("CATALYST_POST_AUTH_REDIRECT")); postAuth != "" {
		// e.g. "/sovereign/wizard" → "/sovereign/login", "/wizard" → "/login"
		idx := strings.LastIndex(postAuth, "/")
		if idx > 0 {
			return postAuth[:idx] + "/login"
		}
		// "/wizard" (no parent dir): drop the segment, fall back to /login
		return "/login"
	}
	// Final fallback: the current production shape on contabo. Better
	// to land on the Catalyst-Zero login screen by default than 404.
	return "/sovereign/login"
}
