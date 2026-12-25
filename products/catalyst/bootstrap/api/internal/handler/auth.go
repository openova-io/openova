// auth.go — 6-digit PIN dispatch + verification (issue #688).
//
// Replaces the magic-link flow rejected by the founder (looks like
// phishing). The new flow is a paste-friendly 6-box numeric PIN
// modelled on bank / Google verification screens:
//
//  1. POST /api/v1/auth/pin/issue — body {email}. catalyst-api
//     EnsureUser's the operator in the openova realm via the
//     catalyst-zero-server service account, generates a fresh 6-digit
//     PIN with crypto/rand (NEVER math/rand), stores it in the
//     in-memory pinStore keyed by email with a 10-minute TTL and an
//     attempts counter, then sends a plaintext email containing the
//     code (NO link, no clickable URL — only the digits).
//
//  2. POST /api/v1/auth/pin/verify — body {email, pin, requestId}.
//     catalyst-api looks up the entry, validates the PIN, mints a
//     self-signed session JWT (same handover signer as before since
//     KC 24.7+ removed legacy token-exchange), and sets HttpOnly
//     SameSite=Lax cookies (catalyst_session, catalyst_refresh).
//     Wrong PIN: 401 with attempts remaining. Three wrong: entry
//     destroyed, 410 attempts-exceeded. Expired: 410 pin-expired.
//
// Per docs/INVIOLABLE-PRINCIPLES.md:
//   - #4: hostnames + secrets all runtime-configurable via env.
//   - #10: PINs are credentials and never appear in info-level logs
//     or error responses. Only requestId + email reach slog.
package handler

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/smtp"
	"net/textproto"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/openova-io/openova/core/controllers/pkg/mailsettings"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentadmission"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/secretfile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/signinmail"
)

// ── Constants ────────────────────────────────────────────────────────────────

// pinIssuer — issuer claim stamped into EVERY session JWT this catalyst-api
// mints locally, whichever way the principal authenticated: PIN-verify
// (auth.go), Org handover (org_handover.go), the MCP bearer seed
// (sovereign_mcp_bearer_seed.go) and the mothership→Sovereign handover
// redeem (auth_handover.go). One process must not stamp two different
// issuers on the sessions it signs with one key.
//
// #2940 (2026-06-03): was a constant that named the mothership's console
// — a Pillar 5 anti-tether hardcode. A franchised Sovereign post-
// bp-self-sovereign-cutover (e.g. console.<franchise-fqdn>) still
// stamped the mothership URL as `iss` claim, so downstream JWT
// validation rejected the session as foreign-issuer. Now reads from
// env CATALYST_PIN_ISSUER; falls back to this Sovereign's own console
// origin, handoverjwt.OwnIssuer() (SOV-180). Per-Sovereign overlays set
// the env var via the catalystApi.env additional-env patch in the
// per-Sovereign HelmRelease overlay (dual-mode contract — see
// chart/templates/api-deployment.yaml line 1267+ for context).
//
// UAT row 96 / #5614 follow-on (2026-08-10): this was a package-level
// `var` initialised ONCE at package load, which is why it could not be
// covered by a test that flips the env — and the one mint path that was
// NOT reading it (auth_handover.go's session, which kept the raw
// mothership literal) went unnoticed for that reason. It is a function
// now so the resolution is observable, and the fallback comes from
// handoverjwt.OwnIssuer() rather than a second copy of the
// literal — the duplicate-literal shape is what #2940 and #5614 each
// had to fix in turn.
func pinIssuer() string {
	if v := strings.TrimSpace(os.Getenv("CATALYST_PIN_ISSUER")); v != "" {
		return v
	}
	return handoverjwt.OwnIssuer()
}

// pinSessionRole — role claim stamped into PIN-derived session JWTs.
// Same value as the previous magic-link role so downstream RBAC
// (RequireSession middleware, whoami, RBAC checks) keeps working
// without any further change.
const pinSessionRole = "openova-user"

// pinSessionTier — Catalyst tier stamped into PIN-derived session JWTs
// (chroot Sovereign Console operator login). PIN-via-IMAP proves the
// authenticated party controls the inbox at the Sovereign's mail domain
// (e.g. emrah.baysal@openova.io for omantel.biz). On a chroot Sovereign
// the only operator who can log in via PIN-IMAP is, by definition, the
// Sovereign owner — there is no "non-admin Sovereign operator" path
// today because no third party has been granted PIN-issue rights on
// the Sovereign's mail server.
//
// Per docs/EPICS-1-6-unified-design.md §6.2 the canonical tier vocab is
// viewer < developer < operator < admin < owner.
//
// #3374 Layer-C (2026-06-17): the PIN session tier is NO LONGER a hard
// `owner` constant. The prior `const pinSessionTier = "owner"` +
// `const pinSessionRealmRole = "catalyst-owner"` made EVERY email that
// could receive a PIN a self-signed Sovereign owner, ignoring the
// user's real Keycloak group state — System A in #3374 §3-c, the
// self-signed assertion that ignored the realm (law #4 violation). The
// tier is now derived from live Keycloak group membership by
// pinSessionAuthority(): membership in /sovereign-admins → admin (the
// ONE decision point, #3374 §2 law #4); otherwise viewer. A non-owner
// who PIN-authenticates is NO LONGER silently granted owner.
//
// pinSessionAdminTier is what a member of /sovereign-admins receives.
// `admin` (not `owner`) is the group-conferred tier: it carries the
// catalyst-admin realm role (now composited onto the /sovereign-admins
// group in configmap-sovereign-realm.yaml) and lights up the BSS + RBAC
// console nav. `owner` remains reserved for the handover-authenticated
// Sovereign owner (auth_handover.go, RS256-signed by the mothership),
// the genuine ownership proof — never minted from a bare PIN.
const pinSessionAdminTier = "admin"

// pinSessionDefaultTier is what a PIN-authenticated user NOT in
// /sovereign-admins receives — read-only viewer. Never owner.
const pinSessionDefaultTier = "viewer"

// pinSovereignAdminsGroupPath is the canonical KC group whose
// membership confers console admin (mirrors the realm import's
// /sovereign-admins group + every app's groups-claim JMESPath).
const pinSovereignAdminsGroupPath = "/sovereign-admins"

// userGroupReader is the optional capability the concrete Keycloak
// client (*keycloak.Client) satisfies via UserGroupPaths. The narrow
// keycloakClient interface (EnsureUser/ImpersonateToken) is preserved
// for the existing test fakes; group-derived authority is reached by a
// runtime type-assert so a fake without the method degrades to the
// OPERATOR_EMAIL fallback rather than failing to compile or panicking.
type userGroupReader interface {
	UserGroupPaths(ctx context.Context, email string) ([]string, error)
}

// isConfiguredOperatorEmail reports whether `email` (already lowercased +
// trimmed) is the exactly-configured Sovereign owner (OPERATOR_EMAIL /
// orgEmail). This is the ONE identity that is admin-by-ownership: their
// mailbox proved control of the Sovereign's mail domain at PIN-issue, and
// they are the franchise owner the deployment was provisioned for. Anything
// else returns false — a NON-owner is NEVER elevated by this check.
func isConfiguredOperatorEmail(email string) bool {
	opEmail := strings.ToLower(strings.TrimSpace(os.Getenv("OPERATOR_EMAIL")))
	return opEmail != "" && opEmail == email
}

// pinSessionAuthority resolves the (tier, realmRoles) a PIN-authenticated
// email is entitled to, from live Keycloak group membership — the ONE
// admin-authority source (#3374 §2 law #4, Layer C) — PLUS an
// owner-is-always-admin guarantee for the configured Sovereign owner.
//
// On a parent a mailbox named in CATALYST_PARENT_ADMIN_EMAILS is admin first of
// all (parentadmission.IsAdminEmail): a parent has no owner, so OPERATOR_EMAIL is empty.
//
// Resolution:
//  1. If the Keycloak client exposes UserGroupPaths and the email is in
//     /sovereign-admins → admin tier + [catalyst-admin] (the group also
//     composites catalyst-admin in the realm import, so a federated
//     login of the same user is admin too — one source, both paths).
//  2. If KC is reachable but the email is NOT in /sovereign-admins →
//     admin ONLY when the email is the configured Sovereign owner
//     (OPERATOR_EMAIL); otherwise viewer (read-only). A non-owner is
//     NEVER silently granted admin.
//  3. If KC is unreachable / the client lacks the capability (CI, a
//     just-installed Sovereign whose realm hasn't converged) → fall
//     back to the configured operator email: an exact match yields
//     admin (the chroot owner whose mailbox proved control), anything
//     else viewer. This keeps the owner working through a realm-import
//     race WITHOUT the old blanket owner-for-everyone grant.
//
// #4280 (2026-06-25): the owner-is-admin guarantee was previously confined
// to branch 3 (the KC-unreachable fallback). On a converged Sovereign whose
// realm import had NOT seeded the owner into /sovereign-admins (a seeding
// race, a pre-#3263 realm, or a manual realm reset), branch 2 returned
// `viewer` for the owner — silently stripping every catalog-edit affordance
// (useCatalogAdmin → false) so the dual-logo picker + name editor vanished
// with no operator-visible reason. The owner is the owner regardless of KC
// reachability; the OPERATOR_EMAIL elevation now applies on BOTH the
// KC-answered-not-in-group branch and the fallback branch. "Non-owner never
// silently admin" is preserved — only the exactly-configured owner email is
// elevated, never any other PIN-authenticated user.
func (h *Handler) pinSessionAuthority(ctx context.Context, email string) (tier string, realmRoles []string) {
	email = strings.ToLower(strings.TrimSpace(email))
	if parentadmission.IsAdminEmail(email, isChroot()) {
		return pinSessionAdminTier, []string{"catalyst-admin"}
	}
	kc, _ := h.keycloakClientFor()
	if reader, ok := kc.(userGroupReader); ok && reader != nil {
		paths, err := reader.UserGroupPaths(ctx, email)
		if err != nil {
			h.log.Warn("pin/verify: KC group lookup failed; using operator-email fallback",
				"email", email, "err", err)
		} else {
			for _, p := range paths {
				if strings.EqualFold(strings.TrimSpace(p), pinSovereignAdminsGroupPath) {
					return pinSessionAdminTier, []string{"catalyst-admin"}
				}
			}
			// KC answered authoritatively: not in /sovereign-admins. The
			// configured Sovereign owner is admin-by-ownership even so — the
			// realm seed may not have converged (#4280); a non-owner stays
			// viewer.
			if isConfiguredOperatorEmail(email) {
				h.log.Info("pin/verify: owner not yet in /sovereign-admins; granting admin by OPERATOR_EMAIL ownership (#4280)",
					"email", email)
				return pinSessionAdminTier, []string{"catalyst-admin"}
			}
			return pinSessionDefaultTier, nil
		}
	}
	// Fallback: KC unavailable or capability absent.
	if isConfiguredOperatorEmail(email) {
		return pinSessionAdminTier, []string{"catalyst-admin"}
	}
	return pinSessionDefaultTier, nil
}

// pinSessionTTL — how long a PIN-derived session lasts. 8 hours, matching
// the magic-link session TTL so operator-facing UX is unchanged.
const pinSessionTTL = 8 * time.Hour

// ── helpers ──────────────────────────────────────────────────────────────────

// openovaKCClient returns the openova-realm Keycloak client.
//
// Resolution order:
//  1. h.openovaKC (injected by main.go or tests)
//  2. Built lazily from CATALYST_OPENOVA_KC_* env vars
//  3. nil and the error of OpenovaKCClientSecret when it finds no client
//     secret (CI); the 503 of the PIN endpoints says that error
func (h *Handler) openovaKCClient() (keycloakClient, error) {
	if h.openovaKC != nil {
		return h.openovaKC, nil
	}
	addr := os.Getenv("CATALYST_OPENOVA_KC_ADDR")
	if addr == "" {
		// Fall back to the shared KC addr env (Catalyst-Zero uses the same KC
		// instance but a different realm + service-account client).
		addr = os.Getenv("CATALYST_KC_ADDR")
	}
	if addr == "" {
		addr = "http://keycloak-zero.keycloak-zero.svc.cluster.local"
	}
	realm := os.Getenv("CATALYST_OPENOVA_KC_REALM")
	if realm == "" {
		realm = "openova"
	}
	clientID := os.Getenv("CATALYST_OPENOVA_KC_SA_CLIENT_ID")
	if clientID == "" {
		clientID = "catalyst-zero-server"
	}
	secret, err := OpenovaKCClientSecret()
	if err != nil {
		return nil, err // unconfigured — endpoint returns 503 with err
	}
	return keycloak.New(addr, realm, clientID, secret), nil
}

// OpenovaKCClientSecret returns the client secret of the PIN-login Keycloak
// client. A mothership names its own client in CATALYST_OPENOVA_KC_SA_CLIENT_SECRET.
// A Sovereign's PIN login uses the realm's catalyst-api-server client, whose
// secret the store generates and the chart mounts as a file (SEC-224); the
// Secret the chart renders carries no client secret any more. When neither is
// there it returns the read error of the file, which says what failed.
func OpenovaKCClientSecret() (string, error) {
	if v := os.Getenv("CATALYST_OPENOVA_KC_SA_CLIENT_SECRET"); v != "" {
		return v, nil
	}
	v, err := secretfile.ServerClientSecret()
	if err != nil {
		return "", fmt.Errorf("CATALYST_OPENOVA_KC_SA_CLIENT_SECRET is not set and the catalyst-api-server client secret is not readable: %w", err)
	}
	return v, nil
}

// requestHost returns the originating host of a request, preferring the
// X-Forwarded-Host header set by the upstream proxy (Envoy / Cilium
// Gateway) over r.Host, with any :port suffix stripped. The Sovereign
// catalyst-api sits behind a gateway, so r.Host can be the in-cluster
// Service authority; X-Forwarded-Host carries the real browser host
// (console.demo.omani.homes) the cookie must be scoped to.
func requestHost(r *http.Request) string {
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = strings.TrimSpace(r.Host)
	}
	// X-Forwarded-Host may carry a comma-separated proxy chain; take the
	// first (client-facing) entry.
	if i := strings.IndexByte(host, ','); i >= 0 {
		host = strings.TrimSpace(host[:i])
	}
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	return strings.ToLower(host)
}

// sessionCookieDomain derives the Domain attribute for the catalyst_session
// cookie from the REQUEST HOST (#4101, 2026-06-22).
//
// Resolution order:
//  1. CATALYST_SESSION_COOKIE_DOMAIN env — explicit operator override
//     (used on Catalyst-Zero, e.g. "console.example.com"). Wins
//     unconditionally so existing deployments are unaffected.
//  2. Request host under the Sovereign FQDN (console.<fqdn>, api.<fqdn>,
//     the bare <fqdn>, or any *.<fqdn>): scope to ".<SOVEREIGN_FQDN>" so
//     the cookie covers console./api./marketplace. of the Sovereign's own
//     front door (the G113-followup hw86 behaviour — preserved).
//  3. Pool-domain Org host (console.<org>.<pool-zone> on a Sovereign whose
//     FQDN is a DIFFERENT registrable domain — e.g. console.demo.omani.homes
//     on an omantel.biz Sovereign): strip the leading service label
//     (console./api./marketplace.) and scope to ".<org>.<pool-zone>"
//     (".demo.omani.homes"). This covers the Org's console + api +
//     marketplace hosts WITHOUT bleeding the session to sibling Orgs on the
//     same pool zone (a ".omani.homes" wide cookie would let demo's session
//     reach acme.omani.homes — a cross-Org leak we deliberately avoid).
//  4. No SOVEREIGN_FQDN and an unrecognised host (CI, local dev): empty
//     Domain → host-only cookie (unchanged legacy fallback).
//
// The empty-Domain return is also used when the host can't be sensibly
// scoped (a bare hostname with no dot), keeping the cookie host-only rather
// than emitting an invalid Domain attribute the browser would reject.
func sessionCookieDomain(r *http.Request) string {
	if v := strings.TrimSpace(os.Getenv("CATALYST_SESSION_COOKIE_DOMAIN")); v != "" {
		return v
	}
	host := requestHost(r)
	sovFQDN := strings.ToLower(strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")))

	// Request host belongs to the Sovereign's own zone → .<SOVEREIGN_FQDN>.
	if sovFQDN != "" {
		if host == sovFQDN || strings.HasSuffix(host, "."+sovFQDN) {
			return "." + sovFQDN
		}
	}

	// Pool-domain Org host (or any host outside the Sovereign zone): scope
	// to the per-Org suffix = host minus its leading service label. For
	// "console.demo.omani.homes" that yields ".demo.omani.homes".
	if suffix := orgCookieSuffix(host); suffix != "" {
		return "." + suffix
	}

	// Last-resort fallback: preserve the legacy .<SOVEREIGN_FQDN> when we
	// have one (e.g. an odd host shape on the Sovereign) so we never widen
	// behaviour for the Sovereign's own console.
	if sovFQDN != "" {
		return "." + sovFQDN
	}
	return ""
}

// orgCookieSuffix strips a single leading service label (console / api /
// marketplace / auth) from a per-Org host and returns the remaining
// suffix, which is the correct cookie Domain seed for that Org's family of
// subdomains. Returns "" when the host has no recognisable service label
// or is too short to scope safely (≤2 labels → would over-widen to the
// registrable domain).
//
// Examples:
//
//	console.demo.omani.homes   → demo.omani.homes
//	api.demo.omani.homes       → demo.omani.homes
//	marketplace.acme.omani.rest→ acme.omani.rest
//	demo.omani.homes           → "" (no service label; don't over-scope)
//	omani.homes                → "" (registrable apex; never set)
func orgCookieSuffix(host string) string {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return ""
	}
	labels := strings.Split(host, ".")
	if len(labels) < 4 {
		// Need at least <service>.<org>.<zone-l2>.<zone-tld> to safely
		// scope to .<org>.<zone>. Fewer labels can't be narrowed without
		// risking a registrable-apex cookie.
		return ""
	}
	switch labels[0] {
	case "console", "api", "marketplace", "auth":
		return strings.Join(labels[1:], ".")
	}
	return ""
}

// pinStoreFor lazily wires h.pinStore on first use. Tests inject a
// pre-built store via h.pinStore directly so this helper is a no-op.
func (h *Handler) pinStoreFor() *pinStore {
	if h.pinStore != nil {
		return h.pinStore
	}
	s, _ := newPinStore()
	h.pinStore = s
	return h.pinStore
}

// generatePin returns a fresh, uniformly-distributed 6-digit decimal
// string. Uses crypto/rand (NEVER math/rand) — the PIN is a low-entropy
// credential and predictability would let an attacker bypass the
// 3-attempt lockout via parallel guesses across many issues.
func generatePin() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// maskPin returns "***" + last 3 digits of pin. Used for debug logging
// only. Even at debug level the full PIN never lands in the journal.
func maskPin(pin string) string {
	if len(pin) < 3 {
		return "***"
	}
	return "***" + pin[len(pin)-3:]
}

// ── Step 1: POST /api/v1/auth/pin/issue ──────────────────────────────────────

type pinIssueRequest struct {
	Email string `json:"email"`
}

type pinIssueResponse struct {
	OK           bool   `json:"ok"`
	Sent         bool   `json:"sent"`
	RequestID    string `json:"requestId"`
	ExpiresInSec int    `json:"expiresInSec"`
	// Pin is the sign-in code, echoed in the response ONLY on a Sovereign
	// that has explicitly opted in via CATALYST_PIN_ECHO=true. `omitempty`
	// means the field is absent from the JSON entirely when off, so a
	// production response is byte-identical to before this field existed.
	// See prelivePinEcho.
	Pin string `json:"pin,omitempty"`
}

// prelivePinEcho reports whether this Sovereign may return the sign-in code in
// the /pin/issue response body instead of only mailing it.
//
// WHY THIS EXISTS. The funnel end-to-end walk — the one that creates a customer
// Organization, which UAT rows 5/6/10/11 need to exist before they can be
// evaluated at all — stops dead at /checkout/, which requires a 6-digit code
// delivered by email. On a pre-live Sovereign there is frequently no reachable
// mailbox: measured on a Sovereign (#5799), mail/stalwart/webmail all answer 404 on
// every retrieval path and 993/587/8080 are closed, while the kube-apiserver
// route to the pin store times out. The result is that a walk which is
// otherwise fully automatable requires a human with a mailbox, so it does not
// run in CI and the rows stay unwalked indefinitely.
//
// SAFETY. This is deliberately hostile to accidental enablement:
//
//   - Default is OFF. The env var absent, empty, "false", "0", "no" or any
//     unrecognised value all mean off. Only the exact string "true"
//     (case-insensitive, trimmed) turns it on — parsed with strconv.ParseBool
//     and then re-checked, so a typo like "ture" fails closed rather than
//     tripping a loose truthiness test.
//   - It changes only the RESPONSE. The PIN is still generated by crypto/rand,
//     still stored with the same TTL, and still mailed. Nothing about issuance
//     or verification weakens, so a Sovereign with the flag on is not easier to
//     brute-force than one without.
//   - `omitempty` keeps the wire format unchanged when off.
//
// This must never be set on a Sovereign serving real customers. It is for
// pre-live environments whose whole purpose is to be walked.
func prelivePinEcho() bool {
	raw := strings.TrimSpace(os.Getenv("CATALYST_PIN_ECHO"))
	if raw == "" {
		return false
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false
	}
	return v
}

// HandlePinIssue handles POST /api/v1/auth/pin/issue.
//
//  1. Reads {"email"} from the body. Empty email → 400 email-required.
//  2. Per-email rate-limit check (60s) → 429 pin-rate-limited.
//  3. Verifies the openova-realm Keycloak client is CONFIGURED (a local
//     env check — no Keycloak call, no realm write) → 503 when absent.
//  4. Generates a 6-digit PIN with crypto/rand.
//  5. Persists in pinStore with TTL + new requestId.
//  6. Sends a plaintext email (no link). The PIN is the body. SMTP
//     failure → 502 email-send-failed; the entry is rolled back so the
//     operator can re-request.
//  7. Returns {ok, requestId, expiresInSec}. The UI uses requestId on
//     /pin/verify so a stale browser tab cannot replay against a
//     newer code.
//
// # This endpoint performs NO write to the identity store (#5720)
//
// Until 2026-08-06 step 2 called `kc.EnsureUser(email, "openova-users")`
// BEFORE the PIN existed and before anything was verified. Because the
// endpoint is unauthenticated, that made "type an address into the login
// form" sufficient to mint a permanent, enabled, emailVerified realm
// principal for an ARBITRARY address — the caller never had to read the
// PIN, or even wait for it. The per-email 60s rate limiter did not
// constrain it either: a caller who varies the address never repeats a
// key. Found on a Sovereign (UAT row 41), where the sovereign realm held
// `emrha.baysal@openova.io` — a transposition typo of the seeded owner
// that became a permanent principal purely because somebody mistyped it
// at the login form once.
//
// The realm write now lives in HandlePinVerify, gated on a correct PIN
// (i.e. on proven control of the mailbox). Nothing at issue-time needed
// the realm user: the pinStore is keyed on the email STRING, and
// sendPinEmail takes an address, not a principal. The pinSessionAuthority
// group lookup is the only realm read in the flow and it runs at verify.
//
// The `kc == nil` check in step 3 is retained deliberately: it is a local
// env-configuration check (no network call, no write) that fails fast on
// a Sovereign whose catalyst-openova-kc-credentials Secret never rendered
// (the #901 / #3642 chain), rather than mailing a PIN that could never be
// redeemed.
func (h *Handler) HandlePinIssue(w http.ResponseWriter, r *http.Request) {
	if h.handoverSigner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "auth-unconfigured",
			"detail": "handover signer unavailable (CATALYST_HANDOVER_KEY_PATH not set)",
		})
		return
	}

	var body pinIssueRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "email-required",
			"detail": "request body must be JSON {email}",
		})
		return
	}
	email := strings.TrimSpace(body.Email)
	if email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "email-required",
			"detail": "email is required",
		})
		return
	}

	// ── 1. Rate-limit (per-email, 60s) ──────────────────────────────────────
	//
	// The rate-limit check runs BEFORE EnsureUser so that concurrent
	// /pin/issue calls for the same email (TC-R-089: 3-way --parallel
	// curl) do not each attempt EnsureUser. Without this ordering,
	// every concurrent caller races createUser at Keycloak; KC accepts
	// the first POST /users and returns 409 Conflict to the others —
	// surfaced here as a 502 response (TC-R-089's pre-fix symptom).
	// Rate-limit-first means losers in the race get 429 immediately,
	// the winner reaches Keycloak alone, and the rate limiter is
	// honoured even under concurrency.
	//
	// tryReserve (not canIssue) is used so check-and-reserve is atomic
	// under a single mutex acquisition. The earlier canIssue+put split
	// allowed three concurrent goroutines to all observe "no entry",
	// pass the gate, and then race EnsureUser. tryReserve stamps a
	// placeholder entry on success; put(...) below overwrites it with
	// the actual PIN, and drop(...) rolls back the cooldown on a
	// downstream failure.
	store := h.pinStoreFor()
	if ok, retry := store.tryReserve(email); !ok {
		retryAfterSec := int(retry.Seconds()) + 1
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSec))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":         "pin-rate-limited",
			"detail":        "wait before requesting another code",
			"retryAfterSec": retryAfterSec,
		})
		return
	}

	// ── 2. Keycloak CONFIGURATION check (no call, no write) ─────────────────
	//
	// #5720: this used to be `kc.EnsureUser(email, "openova-users")` — an
	// unauthenticated realm WRITE. It is now only the nil-check: does this
	// deployment have openova-realm KC credentials at all? That is read
	// from env/Secret locally; it contacts nothing and creates nothing.
	// The actual EnsureUser now runs in HandlePinVerify, after the PIN has
	// been proven.
	if kc, kcErr := h.openovaKCClient(); kc == nil {
		// Rollback the reservation: this gate's failure isn't the
		// operator's fault and a follow-up retry must not be punished by
		// the 60s cooldown.
		store.drop(email)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "auth-unconfigured",
			"detail": kcUnconfiguredDetail(kcErr),
		})
		return
	}

	// ── 3. Generate PIN + requestId ─────────────────────────────────────────
	pin, err := generatePin()
	if err != nil {
		// Rollback: a crypto/rand failure is a server-side issue, not an
		// operator-driven retry storm.
		store.drop(email)
		h.log.Error("pin/issue: generatePin failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "pin-generation-failed",
			"detail": "could not generate code",
		})
		return
	}
	requestID := uuid.NewString()

	// Persist BEFORE sending the email so a successful send always has a
	// matching store entry. If SMTP fails we delete the entry so a retry
	// isn't blocked by the cooldown.
	store.put(email, pin, requestID)

	// ── 4. Send the email ───────────────────────────────────────────────────
	if err := sendPinEmail(email, pin); err != nil {
		// Roll back so the cooldown doesn't punish the operator for an SMTP
		// transient.
		store.drop(email)

		// Categorise the failure so the test bench + operator can tell
		// "relay broken" apart from "recipient mailbox does not exist".
		//
		// Go's net/smtp surfaces the server's reply line as
		// *textproto.Error{Code, Msg}. RFC 5321 §4.2.1: 5xx = permanent
		// caller fault (bad recipient, mailbox not found, policy reject);
		// 4xx = transient relay fault (greylisted, rate-limited); the
		// non-textproto path covers TCP/TLS/auth failures upstream of any
		// reply (relay unreachable, certificate invalid, AUTH refused).
		//
		// We distinguish these because the bench (WBS Cov-bench C6-010)
		// runs synthetic addresses like wbs-cov-redeem-<ts>@openova.io
		// which Stalwart rejects 550 "Mailbox does not exist" — that's a
		// well-formed bench result for the test design, NOT a sign that
		// the relay is broken for real customer addresses. The previous
		// opaque 502 swallowed this distinction and made every relay
		// transient look identical to a bad recipient.
		if errors.Is(err, errNoticeRecipient) {
			h.log.Error("pin/issue: the notification service refused the recipient", "requestID", requestID)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"error":  "email-rejected",
				"detail": "mail server rejected this recipient",
			})
			return
		}
		var smtpErr *textproto.Error
		if errors.As(err, &smtpErr) {
			h.log.Error("pin/issue: SMTP rejected",
				"email", email, "requestID", requestID,
				"smtpCode", smtpErr.Code, "smtpMsg", smtpErr.Msg)
			// 5xx from the server = permanent recipient/policy failure.
			// Surface 422 so the caller knows retry won't help.
			if smtpErr.Code >= 500 && smtpErr.Code < 600 {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
					"error":    "email-rejected",
					"detail":   "mail server rejected this recipient",
					"smtpCode": smtpErr.Code,
				})
				return
			}
			// 4xx (transient) → 502 so the operator can retry.
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error":    "email-send-failed",
				"detail":   "mail server temporarily unavailable",
				"smtpCode": smtpErr.Code,
			})
			return
		}

		// Non-protocol error (TCP/TLS/auth/DNS) — the relay itself is
		// unreachable or misconfigured. 502 is correct.
		h.log.Error("pin/issue: SMTP send failed", "email", email, "requestID", requestID, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error":  "email-send-failed",
			"detail": "could not deliver code",
		})
		return
	}

	// Per docs/INVIOLABLE-PRINCIPLES.md #10: info logs the email +
	// requestID only. Debug-level may add the masked tail; we use
	// log.Debug so production stays at info and the PIN bytes never
	// land anywhere persistent.
	h.log.Info("pin/issue: dispatched", "email", email, "requestID", requestID)
	h.log.Debug("pin/issue: dispatched (masked)", "email", email, "requestID", requestID, "pinTail", maskPin(pin))

	resp := pinIssueResponse{
		OK:           true,
		Sent:         true,
		RequestID:    requestID,
		ExpiresInSec: int(pinTTL.Seconds()),
	}
	// Pre-live only, strictly opt-in — see prelivePinEcho. Logged at WARN so an
	// operator who set this by accident finds it in the ordinary log stream
	// rather than discovering it from a leaked code.
	if prelivePinEcho() {
		resp.Pin = pin
		h.log.Warn("pin/issue: CATALYST_PIN_ECHO is enabled — the sign-in code is being returned in the response body; this must NOT be set on a Sovereign serving real customers",
			"email", email, "requestID", requestID)
	}
	writeJSON(w, http.StatusOK, resp)
}

// sendPinEmail is a package-level var so tests can swap in a stub
// without requiring an SMTP relay. The default implementation sends
// where signinmail.Resolve says.
var sendPinEmail = sendPinEmailDefault

// pinEmailMessage assembles the full RFC 5322 message (headers + RFC
// 2046 multipart/alternative body) for a sign-in-code mail. Factored
// out of sendPinEmailDefault so tests can assert on the wire format
// without an SMTP dial.
func pinEmailMessage(from, to, subject, plain, html, boundary string) string {
	headers := strings.Join([]string{
		// RFC 5322 §3.6.1: Date is a REQUIRED originator field; Stalwart
		// relays as-is, so its absence breaks client sorting/threading
		// and feeds spam scoring (#5104 facet C).
		"Date: " + time.Now().Format(time.RFC1123Z),
		"From: OpenOva Platform <" + from + ">",
		"To: " + to,
		"Subject: " + subject,
		"MIME-Version: 1.0",
		"Content-Type: multipart/alternative; boundary=\"" + boundary + "\"",
	}, "\r\n")
	body := strings.Join([]string{
		"",
		"--" + boundary,
		"Content-Type: text/plain; charset=utf-8",
		"Content-Transfer-Encoding: 7bit",
		"",
		plain,
		"--" + boundary,
		"Content-Type: text/html; charset=utf-8",
		"Content-Transfer-Encoding: 7bit",
		"",
		html,
		"--" + boundary + "--",
		"",
	}, "\r\n")
	return headers + "\r\n" + body
}

// sendPinEmailDefault sends a multipart MIME email (text + HTML) with
// the 6-digit code rendered as a polished one-time-code card. iCloud /
// Stripe parity — large monospaced digit groups, brand mark, expiration
// notice. The plaintext alternative covers email clients that block HTML.
//
// Per founder rule on #688: NO magic-link URL (no token, no auto-login
// query string). The login URL is shown only as informational text so
// the operator pastes the code into the on-screen 6-box input.
func sendPinEmailDefault(to, pin string) error {
	if len(pin) != 6 {
		return errors.New("sendPinEmail: pin must be 6 digits")
	}
	// The Sovereign's own mail server, read live (package signinmail).
	mail := signinmail.Resolve(context.Background())
	// MAIL_MODE parent: this Sovereign submits no mail over SMTP; its
	// notification service carries the code (ADR-0044).
	if errors.Is(mail.Refused, mailsettings.ErrParent) {
		return sendPinNotice(to, pin)
	}
	if mail.Refused != nil {
		return fmt.Errorf("sendPinEmail: refused: %w", mail.Refused)
	}
	from := mail.From

	subject := fmt.Sprintf("Your OpenOva sign-in code: %s", pin)
	loginURL := pinEmailLoginURL()
	plain := pinEmailPlainText(pin, loginURL)
	html := pinEmailHTML(pin, loginURL)

	// RFC 2046 multipart/alternative — clients render HTML when they
	// support it, fall back to plain otherwise. Boundary is a UUID so it
	// can never collide with body content.
	boundary := strings.ReplaceAll(uuid.NewString(), "-", "")
	msg := pinEmailMessage(from, to, subject, plain, html, boundary)

	var authMethod smtp.Auth
	if mail.User != "" && mail.Pass != "" {
		authMethod = smtp.PlainAuth("", mail.User, mail.Pass, mail.Host)
	}

	return smtp.SendMail(mail.Addr(), authMethod, from, []string{to}, []byte(msg))
}

// pinEmailLoginURL returns the console login URL the PIN email body
// should direct the operator to, on the console origin of
// handoverjwt.OwnIssuer(): chroot mode (SOVEREIGN_FQDN set) sends tenant users
// to THEIR Sovereign, `https://console.<fqdn>/login`, where the PIN unlocks the
// workspace they signed up for; mothership mode (SOVEREIGN_FQDN unset) keeps
// `/sovereign/login`, operator sign-in on Catalyst-Zero.
//
// TBD-A68 (#1994, 2026-05-19): pre-fix the URL was hardcoded to
// the mothership's `/sovereign/login` regardless of which deployment
// mode the catalyst-api ran in, which sent every Sovereign tenant
// straight back to the mothership login form and made PIN sign-in a
// dead end on franchised Sovereigns.
func pinEmailLoginURL() string {
	if strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != "" {
		return handoverjwt.OwnIssuer() + "/login"
	}
	return handoverjwt.OwnIssuer() + "/sovereign/login"
}

// pinEmailPlainText is the text/plain alternative — terse, copy-friendly,
// single-shot copy of the 6-digit code.
func pinEmailPlainText(pin, loginURL string) string {
	return "Your OpenOva sign-in code is:\r\n\r\n" +
		"  " + pin + "\r\n\r\n" +
		"Enter it at " + loginURL + "\r\n" +
		"This code expires in 10 minutes.\r\n\r\n" +
		"If you didn't request this, you can ignore this email."
}

// pinEmailHTML renders the polished verification-code email. Inline
// styles only — no <style> blocks, no external assets — Gmail and
// Outlook web both strip <head>/<style>. Width pinned at 480px so the
// card looks correct in narrow webmail panes and on phones.
//
// Visual pattern (Apple iCloud / Stripe):
//   - White card on neutral background
//   - Brand mark + "OpenOva" wordmark at the top
//   - Headline "Your sign-in code"
//   - Big monospaced 6-digit code in a tinted box (one-tap copy on iOS)
//   - Expiration line + ignore-if-not-you safety line below
//   - Footer credit line
func pinEmailHTML(pin, loginURL string) string {
	const (
		bg      = "#f5f6f8"
		card    = "#ffffff"
		border  = "#e3e6eb"
		textPri = "#0b0d12"
		textSec = "#5f6470"
		brand   = "#3357ff"
		codeBg  = "#f0f3ff"
		codeFg  = "#0b0d12"
	)
	// Display host = the URL stripped of scheme + path so the visible
	// hyperlink text reads `console.<fqdn>` (or the mothership's own host on
	// the mothership) rather than the full URL.
	loginHost := loginURL
	loginHost = strings.TrimPrefix(loginHost, "https://")
	loginHost = strings.TrimPrefix(loginHost, "http://")
	if i := strings.Index(loginHost, "/"); i >= 0 {
		loginHost = loginHost[:i]
	}
	return `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Your OpenOva sign-in code</title></head>
<body style="margin:0;padding:32px 16px;background:` + bg + `;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;color:` + textPri + `;">
  <table role="presentation" align="center" cellspacing="0" cellpadding="0" border="0" width="480" style="max-width:480px;margin:0 auto;">
    <tr><td style="padding:0 0 20px 0;text-align:center;">
      <span style="display:inline-flex;align-items:center;gap:8px;font-size:14px;font-weight:600;color:` + textPri + `;letter-spacing:-0.01em;">
        <span style="display:inline-block;width:22px;height:22px;border-radius:6px;background:` + brand + `;line-height:22px;color:#fff;font-weight:700;">∞</span>
        OpenOva
      </span>
    </td></tr>
    <tr><td style="background:` + card + `;border:1px solid ` + border + `;border-radius:14px;padding:32px 32px 28px 32px;">
      <h1 style="margin:0 0 6px 0;font-size:20px;font-weight:600;letter-spacing:-0.01em;color:` + textPri + `;">Your sign-in code</h1>
      <p style="margin:0 0 24px 0;font-size:14px;line-height:1.55;color:` + textSec + `;">Enter this 6-digit code at <a href="` + loginURL + `" style="color:` + brand + `;text-decoration:none;font-weight:500;">` + loginHost + `</a> to finish signing in.</p>
      <div style="background:` + codeBg + `;border:1px solid ` + border + `;border-radius:12px;padding:18px 0;text-align:center;font-family:'SF Mono',Menlo,Consolas,monospace;font-size:34px;font-weight:600;letter-spacing:10px;color:` + codeFg + `;">` + pin + `</div>
      <p style="margin:18px 0 0 0;font-size:13px;line-height:1.5;color:` + textSec + `;">This code expires in 10 minutes. If you didn't request this, you can safely ignore this email — your account stays secure.</p>
    </td></tr>
    <tr><td style="padding:18px 0 0 0;text-align:center;font-size:12px;color:#8e94a3;">
      Sent by OpenOva Platform · <a href="https://openova.io" style="color:#8e94a3;text-decoration:underline;">openova.io</a>
    </td></tr>
  </table>
</body>
</html>`
}

// ── Step 2: POST /api/v1/auth/pin/verify ─────────────────────────────────────

type pinVerifyRequest struct {
	Email     string `json:"email"`
	PIN       string `json:"pin"`
	RequestID string `json:"requestId"`
}

type pinVerifyResponse struct {
	OK bool `json:"ok"`
	// G113 #2725 Option B Step 3 (2026-06-02): when the OIDC provider is
	// enabled (CATALYST_OIDC_PROVIDER_ENABLED=true), HandlePinVerify
	// includes a `kcBrokerURL` that catalyst-ui should hard-navigate the
	// browser to via window.location.assign() immediately after a
	// successful PIN verify. Hitting that URL triggers KC's
	// identity-broker, which does an OIDC roundtrip against catalyst-api
	// (using the catalyst_session cookie we JUST set as proof of PIN-
	// authentication), and drops a real KC realm session cookie on
	// auth.<sov-fqdn>. After that, every per-app SSO redirect succeeds
	// silently. The catalyst-ui handler should still set up its own
	// session state BEFORE navigating away (the broker flow eventually
	// returns the browser to /auth/callback on the UI origin via KC's
	// post-broker redirect).
	//
	// Empty when CATALYST_OIDC_PROVIDER_ENABLED is unset — catalyst-ui
	// then falls back to the existing /wizard navigation.
	KCBrokerURL string `json:"kcBrokerURL,omitempty"`
}

// HandlePinVerify handles POST /api/v1/auth/pin/verify.
//
// Wrong-PIN response is 401 with {error:"pin-invalid", attemptsRemaining}.
// Expired PIN or third wrong attempt is 410 with
// {error:"pin-expired"} or {error:"attempts-exceeded"} so the UI can
// drop the stored requestId and route the operator back to /login.
//
// Successful verify mints a self-signed session JWT (same handover key
// used for /auth/handover; KC 24.7+ removed legacy token-exchange so
// server-side impersonation isn't available without a real user
// token), sets the catalyst_session HttpOnly Secure SameSite=Lax cookie,
// and returns {ok:true}. The UI then navigates to /wizard via
// client-side routing.
func (h *Handler) HandlePinVerify(w http.ResponseWriter, r *http.Request) {
	if h.handoverSigner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "auth-unconfigured",
			"detail": "handover signer unavailable",
		})
		return
	}

	var body pinVerifyRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid-body",
			"detail": "request body must be JSON {email, pin, requestId}",
		})
		return
	}
	email := strings.TrimSpace(body.Email)
	pin := strings.TrimSpace(body.PIN)
	if email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "email-required",
			"detail": "email is required",
		})
		return
	}
	if len(pin) != 6 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "pin-invalid",
			"detail": "pin must be 6 digits",
		})
		return
	}
	for _, c := range pin {
		if c < '0' || c > '9' {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "pin-invalid",
				"detail": "pin must be 6 digits",
			})
			return
		}
	}

	store := h.pinStoreFor()
	result, remaining := store.verify(email, pin, body.RequestID)
	switch result {
	case verifyOK:
		// fallthrough below; no early return
	case verifyWrongPIN:
		h.log.Warn("pin/verify: wrong code", "email", email, "requestID", body.RequestID, "remaining", remaining)
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error":             "pin-invalid",
			"detail":            "code incorrect",
			"attemptsRemaining": remaining,
		})
		return
	case verifyAttemptsLocked:
		h.log.Warn("pin/verify: attempts exceeded", "email", email, "requestID", body.RequestID)
		writeJSON(w, http.StatusGone, map[string]string{
			"error":  "attempts-exceeded",
			"detail": "too many wrong attempts; request a new code",
		})
		return
	case verifyExpired:
		h.log.Info("pin/verify: expired", "email", email, "requestID", body.RequestID)
		writeJSON(w, http.StatusGone, map[string]string{
			"error":  "pin-expired",
			"detail": "code expired; request a new code",
		})
		return
	case verifyNotFound:
		writeJSON(w, http.StatusGone, map[string]string{
			"error":  "pin-expired",
			"detail": "no active code for this email",
		})
		return
	case verifyRequestMismatch:
		// Treat as a stale tab — push the operator back to /login.
		writeJSON(w, http.StatusGone, map[string]string{
			"error":  "pin-expired",
			"detail": "request expired; reload and try again",
		})
		return
	}

	// An Organization's console admits the people of that Organization and a
	// sovereign-admin. A stranger is refused before he gets an account.
	scope, onOrgHost := h.resolveOrgScope(r)
	if onOrgHost {
		if tier, _ := h.pinSessionAuthority(r.Context(), email); tier != pinSessionAdminTier && !admitToOrg(h, w, r, orgaccess.Scope(scope), email) {
			return
		}
	}

	// ── On match: provision the realm user (#5720) ──────────────────────────
	//
	// THIS is the point at which the caller has proven control of the
	// mailbox — they read a 6-digit crypto/rand PIN that was delivered
	// there and nowhere else. Only now may a permanent principal be
	// written into the identity store.
	//
	// Before #5720 this ran in HandlePinIssue, so an unauthenticated POST
	// with an arbitrary address was enough to create an enabled realm
	// user. Everything upstream of this line (rate limit, PIN generation,
	// pinStore, SMTP send) operates on the email STRING and never needed
	// the principal to exist, so moving the write here costs nothing and
	// removes the unauthenticated-write surface entirely.
	//
	// Ordering is load-bearing: EnsureUser MUST run BEFORE
	// pinSessionAuthority below, because that resolves the session tier
	// from live Keycloak group membership and would otherwise race a
	// first-ever login. EnsureUser only joins `openova-users`; it never
	// joins /sovereign-admins, so it cannot manufacture admin authority —
	// a brand-new principal still resolves to viewer.
	//
	// Error taxonomy is deliberately identical to the pre-#5720 pin/issue
	// contract (503 auth-unconfigured / 502 user-provisioning-failed), so
	// a KC-down Sovereign fails the same way it always did; only the step
	// at which it fails moved.
	kcv, kcErr := h.openovaKCClient()
	if kcv == nil {
		h.log.Error("pin/verify: openova KC client unconfigured; cannot provision user", "err", kcErr)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "auth-unconfigured",
			"detail": kcUnconfiguredDetail(kcErr),
		})
		return
	}
	if _, err := kcv.EnsureUser(r.Context(), email, "openova-users"); err != nil {
		h.log.Error("pin/verify: EnsureUser failed", "email", email, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error":  "user-provisioning-failed",
			"detail": "could not provision user record",
		})
		return
	}

	// ── Mint session JWT + set cookie ───────────────────────────────────────
	//
	// The PIN-derived JWT carries BOTH the legacy single-string `role`
	// claim AND the Keycloak-shaped `tier` + `realm_access.roles` claims
	// the EPIC-3 (#1098) RBAC gates consume (rbac_audit, rbac_assign,
	// keycloak_proxy U2/U3/U4, blueprints/curate, policy_mode).
	//
	// #3374 Layer-C (2026-06-17): the tier + realm-role claims are
	// DERIVED FROM LIVE KEYCLOAK GROUP MEMBERSHIP, not hardcoded to
	// owner. pinSessionAuthority() reads /sovereign-admins membership —
	// the ONE admin-authority source (#3374 §2 law #4). A member is
	// stamped tier=admin + [catalyst-admin] (the same realm role the
	// group composites, so a federated login of the same user is admin
	// too — one source, both paths); a NON-member who PIN-authenticates
	// is stamped tier=viewer and is NOT silently granted owner (the
	// System-A self-signed-owner defect, killed). The genuine Sovereign
	// owner is established by the handover path (auth_handover.go),
	// RS256-signed by the mothership — never by a bare PIN.
	//
	// Per CLAUDE.md INVIOLABLE-PRINCIPLES #5 (least privilege): the
	// stamp happens ONLY at PIN-verify (i.e. only after the operator
	// proved IMAP control); pre-PIN sessions never carry these claims.
	sessionTier, sessionRealmRoles := h.pinSessionAuthority(r.Context(), email)

	// ── #4110 Org-console scoping (THE security fix) ────────────────────
	//
	// pinSessionAuthority() above resolves authority purely from the
	// SOVEREIGN realm's /sovereign-admins membership and IGNORES the
	// request host. On a Sovereign that also serves Org pool-domain
	// consoles (console.<org>.<pool-zone> e.g. console.demo.omani.homes),
	// that meant a customer PIN-authenticating on THEIR Org console was
	// minted the SAME sovereign-admin session as the operator on the
	// Sovereign's own front door — full god-mode (provisioning wizard,
	// deployment-stream, every Org, cloud view, sovereign DNS/parent-
	// domain/BSS settings). Live privilege escalation on omantel.biz.
	//
	// The trust anchor is the REQUEST HOST: the Cilium Gateway routes the
	// Org console host to this catalyst-api and sets X-Forwarded-Host to
	// the real browser host, which a browser on the Org console can never
	// forge. When the host resolves (via the tenant registry) to a
	// tenant_kind=org console, the session is FORCED Org-scoped: a
	// non-sovereign tier (org-admin) + the org slug, NEVER catalyst-admin/
	// sovereign-admin — regardless of what /sovereign-admins says. The
	// org slug is also stamped so org-scoped handlers + the console confine
	// to this one Organization. The API authz gate (OrgScopeGuard) then
	// 403s any sovereign/other-org endpoint for this session (deny-by-
	// default outside the Org-safe allowlist), so the confinement holds
	// even if the SPA is bypassed.
	//
	// The Sovereign-wide authority is not lost: it goes into its own claim,
	// sovereign_tier, which is what lets a sovereign-admin who is not in the
	// Organization's record pass OrgScopeGuard's check of the person.
	orgClaim, sovereignTier := "", ""
	if onOrgHost {
		if sessionTier == pinSessionAdminTier {
			sovereignTier = sessionTier
		}
		sessionTier = orgScopedTier
		sessionRealmRoles = []string{orgScopedRealmRole}
		orgClaim = scope.Org
		h.log.Info("pin/verify: Org-scoped session",
			"email", email, "org", scope.Org, "host", scope.Host)
	}

	sessionClaims := jwt.MapClaims{
		"iss":            pinIssuer(),
		"sub":            email, // email == subject; downstream reads claims.Email
		"email":          email,
		"email_verified": true,
		"role":           pinSessionRole,
		"tier":           sessionTier,
		"realm_access": map[string]any{
			"roles": sessionRealmRoles,
		},
		"iat": time.Now().Unix(),
		"exp": time.Now().Add(pinSessionTTL).Unix(),
		"jti": uuid.NewString(),
		"typ": "session",
	}
	// Stamp the Org slug only for an Org-scoped session — both wire tags
	// (`org` legacy + `org_id` Wave-1b) so auth.Claims.UnmarshalJSON picks
	// it up regardless of which it reads. A Sovereign-admin session never
	// carries an org claim.
	if orgClaim != "" {
		sessionClaims["org"] = orgClaim
		sessionClaims["org_id"] = orgClaim
	}
	if sovereignTier != "" {
		sessionClaims["sovereign_tier"] = sovereignTier
	}
	accessToken, err := h.handoverSigner.SignCustomClaims(sessionClaims)
	if err != nil {
		h.log.Error("pin/verify: SignCustomClaims failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "session-signing-failed",
			"detail": "could not mint session",
		})
		return
	}

	cookieMaxAge := int(pinSessionTTL.Seconds())
	secure := r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
	// #4101 (2026-06-22): derive the cookie Domain from the REQUEST HOST,
	// not blindly from SOVEREIGN_FQDN. A pool-domain Org console is served
	// at console.<org>.<pool-zone> (e.g. console.demo.omani.homes) by the
	// SAME Sovereign catalyst-api whose SOVEREIGN_FQDN is the Sovereign
	// front door (omantel.biz). The previous logic stamped Domain=.omantel.biz
	// on a Set-Cookie issued for console.demo.omani.homes — the browser
	// REJECTS a cookie whose Domain doesn't cover the current host, so the
	// catalyst_session cookie was silently dropped and the very next whoami
	// on the same host returned 401 (BUG 1, live on omantel.biz 2026-06-22).
	cookieDomain := sessionCookieDomain(r)

	// ── Session-replay defence (TBD-F7 / #1730, Wave 28-F discovery) ─────
	//
	// `http.SetCookie` APPENDS a `Set-Cookie` header rather than replacing
	// any prior `Set-Cookie` on the same ResponseWriter. If an upstream
	// middleware (chroot proxy session-refresh, TestSession injector,
	// auth-gate fall-through) had pre-stamped a stale `catalyst_session`
	// Set-Cookie before HandlePinVerify ran, the response would carry
	// TWO `Set-Cookie: catalyst_session=...` headers. curl honours the
	// LAST one (so curl-driven PIN cycles work). Playwright's cookie
	// jar follows the WHATWG spec and stores both in arrival order, but
	// some Chromium versions surface the FIRST one to scripts via
	// `context.cookies()`, producing the observed "OLD JWT" symptom
	// even though our freshly-minted JWT is on the wire.
	//
	// Defensive fix: drop any `Set-Cookie` header set by earlier code on
	// this response before emitting the canonical pair below. The freshly
	// minted JWT in `accessToken` (built from `SignCustomClaims` above)
	// is the ONLY catalyst_session value the browser receives.
	w.Header().Del("Set-Cookie")

	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookieName,
		Value:    accessToken,
		Path:     "/",
		Domain:   cookieDomain,
		MaxAge:   cookieMaxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
	// catalyst_refresh placeholder (cleared) — keeps cookie hygiene clean
	// after a magic-link-era login.
	http.SetCookie(w, &http.Cookie{
		Name:     "catalyst_refresh",
		Value:    "",
		Path:     "/",
		Domain:   cookieDomain,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
	// #5940 (UAT rows 3 + 91): the readable companion. The marketplace is a
	// static build on a sibling host and cannot see the HttpOnly session
	// above, so an authed owner opening a voucher-redeem link was shown the
	// stranger signup form. This carries "a session exists" + the Org slug
	// and nothing else — see session_hint.go. Emitted AFTER the Del above so
	// the replay defence does not drop it.
	setSessionHintCookie(w, orgClaim, cookieDomain, cookieMaxAge, secure)

	h.log.Info("pin/verify: session established",
		"email", email,
		"requestID", body.RequestID,
		"expires_in", cookieMaxAge,
	)

	// G113 #2725 followup (hw86 2026-06-02 20:35Z): the kcBrokerURL
	// plumbing originally introduced in PR #2727 emitted a URL of the
	// form `/realms/<realm>/broker/<alias>/login?kc_idp_hint=...` which
	// Keycloak REJECTS as `invalidRequestMessage` on direct invocation
	// (that endpoint is session-scoped — needs session_code/client_id/
	// tab_id from an active KC auth flow). Live evidence from hw86 KC
	// log: `IDENTITY_PROVIDER_LOGIN_ERROR error="invalidRequestMessage"
	// identity_provider="catalyst-pin"` when catalyst-ui hard-navigated
	// the user there post-PIN.
	//
	// With the bp-keycloak realm import now binding the Identity
	// Provider Redirector execution to `defaultProvider=catalyst-pin`
	// (PR #2730), the realm-session bootstrap happens naturally on the
	// FIRST per-app SSO redirect (Grafana/Gitea/Harbor/OpenBao) — KC
	// auto-delegates to catalyst-pin IdP which finds the catalyst_session
	// cookie set by PIN verify, mints a code, and KC drops the realm
	// session cookie. No separate pre-flight broker call needed.
	//
	// Returning empty `KCBrokerURL` makes catalyst-ui's VerifyPinPage
	// skip the (broken) hard-navigation and proceed to /dashboard. The
	// field stays in the JSON shape (omitempty) so a stale catalyst-ui
	// image that still checks for it continues to work.
	resp := pinVerifyResponse{OK: true}

	writeJSON(w, http.StatusOK, resp)
}

// buildKCBrokerURL constructs the Keycloak identity-broker URL that
// catalyst-ui should hard-navigate to after PIN verify in order to
// federate the catalyst-api OIDC IdP into the operator's KC realm
// session.
//
// G113 #2725 Option B Step 3 (2026-06-02): URL shape is
//
//	https://auth.<sov-fqdn>/realms/sovereign/broker/<alias>/login
//	  ?kc_idp_hint=<alias>
//	  &redirect_uri=https://console.<sov-fqdn>/auth/callback
//
// The `<alias>` matches the identityProviders[] entry added to the
// bp-keycloak realm-config ConfigMap (Step 4 of this chain). KC's
// broker handler does the OIDC roundtrip against catalyst-api at
// /oidc/auth → /oidc/token, then 302s the browser to redirect_uri
// with a one-time KC code that catalyst-ui's existing
// AuthCallbackPage handles via handleCallback().
//
// SOVEREIGN_FQDN env is set on every Sovereign by the bp-catalyst-
// platform chart from .Values.sovereignFqdn. Returns empty string on
// Catalyst-Zero (no per-Sovereign realm to broker into) or when
// SOVEREIGN_FQDN is unset.
func buildKCBrokerURL(r *http.Request) string {
	sovFQDN := strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN"))
	if sovFQDN == "" {
		return ""
	}
	alias := os.Getenv("CATALYST_PIN_BROKER_CLIENT_ID")
	if alias == "" {
		alias = "catalyst-pin"
	}
	realm := os.Getenv("CATALYST_KC_REALM")
	if realm == "" {
		realm = "sovereign"
	}
	redirectURI := "https://console." + sovFQDN + "/auth/callback"
	return "https://auth." + sovFQDN + "/realms/" + realm + "/broker/" + alias + "/login" +
		"?kc_idp_hint=" + alias + "&redirect_uri=" + url.QueryEscape(redirectURI)
}

// HandleAuthLogout handles DELETE /api/v1/auth/session.
//
// Clears the session cookie AND returns a JSON body containing the
// Keycloak end_session_endpoint URL so the UI can hard-navigate there
// to also drop the upstream KC SSO session. Without that second hop,
// the OIDC PKCE auth-guard on next page load silently re-authenticates
// against the still-active KC session and the operator ends up
// logged in as the same identity — the "sign-out is broken" symptom
// caught live 2026-05-04.
//
// Cookie-clear MUST mirror the EXACT same Path / Domain / Secure /
// SameSite the cookie was set with. Browsers require an exact-match
// Set-Cookie to delete; a mismatched Domain creates a NEW empty cookie
// scoped to the current host while the original cookie scoped to the
// shared parent domain stays alive (and continues to authenticate
// every request via Cookie ordering).
func (h *Handler) HandleAuthLogout(w http.ResponseWriter, r *http.Request) {
	// Mirror the exact attributes used at PIN-verify SetCookie above
	// (Path=/, Domain from CATALYST_SESSION_COOKIE_DOMAIN, Secure derived
	// from request scheme, SameSite=Lax) — browsers require an exact
	// attribute match to actually delete the cookie that was set on
	// login. SameSite=Lax (not Strict) is required because the KC
	// post-logout redirect back to this origin is a cross-site
	// navigation; Strict would block the clear-cookie from being
	// honoured on that hop.
	//
	// We do NOT call cfg.ClearSessionCookie here: that helper emits a
	// Strict-SameSite Set-Cookie which doesn't match the Lax attribute
	// the cookie was set with at /pin/verify, so the browser keeps the
	// original Lax cookie alive (cookies are keyed by name+domain+path
	// only — but a Strict clear-cookie creates a Strict-domain cookie
	// shadow, leaving the Lax one untouched).
	//
	// Set-Cookie is written through w.Header().Add directly rather than
	// via http.SetCookie(&http.Cookie{MaxAge: -1}) because Go's net/http
	// renders any Cookie with negative MaxAge as the literal token
	// `Max-Age=0`. The cookie-deletion contract requires the literal
	// token `Max-Age=-1` to appear in the wire response so test fixtures
	// (and any downstream cookie auditor) can assert that the server
	// explicitly negative-aged the cookie. Browsers honour both `=-1`
	// and `=0` per RFC 6265bis (any non-positive value = immediate
	// expiry), so this is a wire-shape choice, not a semantic one.
	// #4101: mirror the request-host-derived domain from HandlePinVerify so
	// logout clears the SAME cookie the login set — including pool-domain Org
	// consoles where the cookie is scoped to .<org>.<pool-zone> rather than
	// .<SOVEREIGN_FQDN>. Browsers require an exact Domain match to delete.
	cookieDomain := sessionCookieDomain(r)
	secure := r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
	w.Header().Add("Set-Cookie", buildClearSessionCookie(auth.SessionCookieName, cookieDomain, secure))
	w.Header().Add("Set-Cookie", buildClearSessionCookie("catalyst_refresh", cookieDomain, secure))
	// #5940: the hint must die with the session. A hint that outlives
	// sign-out bounces a signed-OUT visitor to a console that immediately
	// asks them to sign in, with no way back to the storefront.
	w.Header().Add("Set-Cookie", buildClearSessionHintCookie(cookieDomain, secure, "Max-Age=-1"))

	// Build the Keycloak end_session_endpoint URL. Returns "" when KC
	// is not wired (CATALYST_KC_ADDR unset, e.g. CI / contabo bring-up).
	// In that case the UI just clears local state and stays on /login.
	logoutURL := buildKeycloakLogoutURL(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"keycloakLogoutURL": logoutURL,
	})
}

// buildClearSessionCookie returns a Set-Cookie header value that
// instructs the browser to delete `name` immediately. The shape is
// fixed and assertable on the wire:
//
//	<name>=; Path=/[; Domain=<domain>][; Secure]; HttpOnly; SameSite=Lax; Max-Age=-1
//
// `Max-Age=-1` is emitted literally rather than using
// http.SetCookie(&http.Cookie{MaxAge: -1}), which Go's net/http
// renders as `Max-Age=0` — losing the explicit-negative-age signal
// that the wire contract for cookie deletion asserts on.
//
// The Domain attribute is omitted when `domain` is empty so the
// cookie is host-only (matches the Set-Cookie shape used at
// /pin/verify when CATALYST_SESSION_COOKIE_DOMAIN is unset, e.g. in
// local dev or CI).
func buildClearSessionCookie(name, domain string, secure bool) string {
	var b strings.Builder
	b.WriteString(name)
	b.WriteString("=; Path=/")
	if domain != "" {
		b.WriteString("; Domain=")
		b.WriteString(domain)
	}
	if secure {
		b.WriteString("; Secure")
	}
	b.WriteString("; HttpOnly; SameSite=Lax; Max-Age=-1")
	return b.String()
}

// buildKeycloakLogoutURL composes the OIDC RP-Initiated Logout URL from
// the live env. Returns empty when KC isn't configured.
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
func buildKeycloakLogoutURL(r *http.Request) string {
	onSovereign := strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != ""
	kcBase := keycloakPublicBaseURL()
	if kcBase == "" {
		return ""
	}
	realm := os.Getenv("CATALYST_KC_REALM")
	if realm == "" {
		if onSovereign {
			realm = "sovereign"
		} else {
			realm = "openova"
		}
	}
	clientID := os.Getenv("CATALYST_KC_CLIENT_ID")
	if clientID == "" {
		if onSovereign {
			clientID = sovereignConsoleClientID
		} else {
			clientID = "catalyst-zero-ui"
		}
	}
	scheme := "https"
	if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
		scheme = "http"
	}
	// requestHost strips any :port suffix — Keycloak matches the
	// post_logout_redirect_uri against `https://console.<host>/*` as a
	// string prefix, so a `:443` authority would not match the wildcard.
	host := requestHost(r)
	postLogout := scheme + "://" + host + resolvePostLogoutPath(onSovereign)
	q := url.Values{}
	q.Set("client_id", clientID)
	q.Set("post_logout_redirect_uri", postLogout)
	return kcBase + "/realms/" + realm + "/protocol/openid-connect/logout?" + q.Encode()
}

// sovereignConsoleClientID is the sovereign realm's public PKCE client the
// catalyst-ui SPA authenticates with (bp-keycloak realm import; the UI's
// oidc.ts CLIENT_ID; the org-controller registers each per-Org console
// redirect onto this same client, #6509).
const sovereignConsoleClientID = "catalyst-ui"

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
// back to after KC RP-initiated logout. See buildKeycloakLogoutURL for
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

// whoamiResponse is the wire shape of GET /api/v1/whoami.
//
// On Catalyst-Zero (mother) the sovereign fields are empty and the
// `omitempty` JSON tags drop them, preserving the original
// {email, sub, verified} shape that pre-#608 callers depend on.
//
// On a chroot Sovereign the fields are populated so the SPA can
// discover its sovereign context from a single round-trip without a
// follow-up /api/v1/sovereign/self call. This is the contract
// SovereignConsoleLayout + chroot SPA features assert in TC-232.
// whoamiRealmAccess mirrors the Keycloak `realm_access` claim shape
// the wire emits to clients. Kept as its own type (not the auth.RealmAccess
// re-export) so a future addition there doesn't accidentally widen the
// public whoami contract.
type whoamiRealmAccess struct {
	Roles []string `json:"roles,omitempty"`
}

type whoamiResponse struct {
	Email         string `json:"email"`
	Sub           string `json:"sub"`
	Verified      bool   `json:"verified"`
	DeploymentID  string `json:"deploymentId,omitempty"`
	SovereignFQDN string `json:"sovereignFQDN,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Tier          string `json:"tier,omitempty"`
	// #4110 — Org-scope context for the SPA. When the session is an
	// Org-scoped customer session (minted on console.<org>.<pool-zone>),
	// OrgScoped=true and Org carries the Organization slug. The console
	// reads OrgScoped to render the scoped chrome (hide the provisioning
	// wizard, deployment-stream, cross-org directory, sovereign DNS/parent-
	// domain/BSS settings) and scope every estate query to Org. Both are
	// omitempty so the Sovereign-admin whoami shape is byte-unchanged.
	OrgScoped bool   `json:"orgScoped,omitempty"`
	Org       string `json:"org,omitempty"`
	// RealmAccess is a pointer so `omitempty` actually drops the key when
	// the operator's session carries no RBAC claims. A struct value would
	// always serialize as `{}` regardless of omitempty (Go encoding/json
	// honours omitempty for structs only via `omitzero` in Go 1.24+, and
	// the catalyst-api still builds against earlier toolchains). Without
	// the pointer, pre-RBAC clients that decode the response into a typed
	// struct see `realm_access:{roles:null}` and break.
	RealmAccess *whoamiRealmAccess `json:"realm_access,omitempty"`
}

// HandleWhoami handles GET /api/v1/whoami.
//
// Returns the authenticated operator's claims from context. The
// RequireSession middleware has already validated the session cookie
// before this handler is reached, so a nil claims is a logic error.
//
// Mother (Catalyst-Zero) returns:
//
//	{"email":"...","sub":"...","verified":true}
//
// Chroot (Sovereign) additionally returns:
//
//	{..., "deploymentId":"sovereign-<fqdn>",
//	      "sovereignFQDN":"<fqdn>",
//	      "mode":"sovereign"}
//
// The chroot enrichment uses the same resolution precedence as
// HandleSovereignSelf (sovereign_self.go) so both endpoints converge on
// the same identifiers post-handover:
//
//  1. Session-JWT claims SovereignFQDN + DeploymentID (set by
//     /auth/handover when the operator arrived from the wizard).
//  2. Env CATALYST_SELF_DEPLOYMENT_ID / CATALYST_OTECH_FQDN /
//     SOVEREIGN_FQDN (stamped on every chroot catalyst-api by the
//     bp-catalyst-platform sovereign-fqdn ConfigMap).
//  3. If the chroot is identifiable by FQDN but lacks a stamped
//     deployment id (typical post-cutover before orchestrator overlay
//     write lands), synthesize the canonical
//     `sovereign-<fqdn>` id — the same convention as
//     sovereign_self.go's step-3 fallback so URL routing stays stable.
//
// Mothership (no FQDN env, no claim-fqdn) → fields stay empty and
// `omitempty` drops them: pre-#608 wire compatibility preserved.
func (h *Handler) HandleWhoami(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if claims == nil {
		// Should never happen — RequireSession gates this handler.
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return
	}

	resp := whoamiResponse{
		Email:    claims.Email,
		Sub:      claims.Sub,
		Verified: claims.EmailVerified,
		Tier:     strings.ToLower(strings.TrimSpace(claims.Tier)),
	}
	// #4110 — surface the Org-scope so the SPA renders the scoped console.
	// The org-scoped marker is the tier (set by HandlePinVerify on an Org
	// pool-domain host); the Org slug rides the `org`/`org_id` claim.
	if claimsAreOrgScoped(claims) {
		resp.OrgScoped = true
		resp.Org = strings.TrimSpace(claims.Org)
	}
	if len(claims.RealmAccess.Roles) > 0 {
		resp.RealmAccess = &whoamiRealmAccess{
			Roles: append([]string(nil), claims.RealmAccess.Roles...),
		}
	}
	// EPIC-3 (#1184) tier→catalyst-* role projection: when the operator
	// holds a `tier` claim but the realm-access role list lacks the
	// matching `catalyst-<tier>` + `catalyst-viewer` entries (typical
	// on PIN-derived sessions and chroot-internal JWTs that don't run
	// through the protocol mapper), synthesize them so downstream UI
	// authorization checks (which look at realm_access.roles) work
	// regardless of how the session was minted.
	//
	// Pre-RBAC sessions (no tier, no realm_access roles) skip this entire
	// step so the `omitempty` on resp.RealmAccess drops the field — old
	// callers parsing the legacy {email,sub,verified} shape stay clean.
	if resp.Tier != "" || resp.RealmAccess != nil {
		if resp.RealmAccess == nil {
			resp.RealmAccess = &whoamiRealmAccess{}
		}
		whoamiInjectTierRoles(resp.RealmAccess, resp.Tier)
		// If the projection ended up empty (unknown tier, no upstream
		// roles), drop the field so the omitempty contract holds.
		if len(resp.RealmAccess.Roles) == 0 {
			resp.RealmAccess = nil
		}
	}

	// #4110 host-anchor (defense against a STALE / replayed sovereign-admin
	// cookie): the REQUEST HOST is the trust anchor, not the session JWT.
	// When this whoami arrived on a tenant_kind=org console host
	// (resolveOrgScope ok — the gateway-stamped X-Forwarded-Host an
	// Org-console browser can never forge), the response MUST render scoped
	// REGARDLESS of what the JWT claims — force orgScoped + the Org tier +
	// the Org realm role, overriding any sovereign tier/role the projection
	// above synthesized. This makes the SPA hide every sovereign-admin
	// surface even for a god-mode cookie minted before this fix shipped, so
	// the customer never needs to clear cookies. The Sovereign's own console
	// host (tenant_kind=otech) makes resolveOrgScope return false → the
	// operator whoami is byte-unchanged → ZERO regression.
	if scope, ok := h.resolveOrgScope(r); ok {
		resp.OrgScoped = true
		if strings.TrimSpace(resp.Org) == "" {
			resp.Org = scope.Org
		}
		resp.Tier = orgScopedTier
		resp.RealmAccess = &whoamiRealmAccess{Roles: []string{orgScopedRealmRole}}
	}

	// Sovereign-context enrichment — same precedence as HandleSovereignSelf
	// so the two endpoints never disagree about which sovereign this is.
	deploymentID := strings.TrimSpace(claims.DeploymentID)
	fqdn := strings.TrimSpace(claims.SovereignFQDN)
	if fqdn == "" {
		fqdn = strings.TrimSpace(os.Getenv("CATALYST_OTECH_FQDN"))
	}
	if fqdn == "" {
		fqdn = strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN"))
	}
	if deploymentID == "" {
		deploymentID = strings.TrimSpace(os.Getenv("CATALYST_SELF_DEPLOYMENT_ID"))
	}
	// Synthesize the canonical chroot id when FQDN is known but no id
	// has been stamped yet — matches sovereign_self.go step-3.
	if deploymentID == "" && fqdn != "" {
		deploymentID = "sovereign-" + fqdn
	}

	if fqdn != "" {
		resp.SovereignFQDN = fqdn
		resp.DeploymentID = deploymentID
		resp.Mode = "sovereign"
	}

	writeJSON(w, http.StatusOK, resp)
}

// whoamiTierInheritance is the EPIC-3 §6.2 tier-inherit chain. Each
// tier inherits every entry below itself in the slice, so an operator
// at tier=admin holds catalyst-{viewer,developer,operator,admin}
// realm roles in addition to the tier-* RBAC ClusterRoles.
//
// owner inherits admin which inherits operator which inherits developer
// which inherits viewer. Same chain enforced by the
// platform/crossplane-claims chart's tierActions[*].inherits values.
var whoamiTierInheritance = []string{
	"viewer",
	"developer",
	"operator",
	"admin",
	"owner",
}

// whoamiInjectTierRoles guarantees that every catalyst-<inherited-tier>
// realm role is present in resp.RealmAccess.Roles when the operator's
// `tier` claim is set. PIN-derived sessions and a few chroot-internal
// JWT mint paths set the `tier` claim but skip the full role-list
// projection — without this enrichment, the EPIC-3 access-matrix UI's
// per-user role chips render as "viewer only" even for admins.
//
// Idempotent: existing roles are preserved; missing ones are appended
// in inheritance order so the chip list reads bottom-up (viewer first,
// then developer, ..., then the operator's own tier).
func whoamiInjectTierRoles(ra *whoamiRealmAccess, tier string) {
	tier = strings.ToLower(strings.TrimSpace(tier))
	if tier == "" {
		return
	}
	// Find the operator's tier index in the inheritance chain. Unknown
	// tiers (legacy `application-admin`, future tiers) are no-ops here.
	tierIdx := -1
	for i, t := range whoamiTierInheritance {
		if t == tier {
			tierIdx = i
			break
		}
	}
	if tierIdx < 0 {
		return
	}
	have := map[string]struct{}{}
	for _, r := range ra.Roles {
		have[strings.ToLower(strings.TrimSpace(r))] = struct{}{}
	}
	// If the operator's own tier role is already present, the upstream
	// (Keycloak protocol mapper, PIN-minted JWT, etc) authoritatively
	// shaped the role list — don't synthesize lower-tier inherited
	// entries on top of it. This preserves the TC-R-089-style PIN flow
	// where the JWT is minted with `[catalyst-owner]` only and the SPA
	// route-guard reads exactly that list. The inheritance projection
	// only fires when the caller passed a `tier` claim *without* the
	// matching catalyst-<tier> role (typical of chroot-internal JWTs
	// that set tier= but skip the role-list projection).
	tierRole := "catalyst-" + tier
	if _, ok := have[tierRole]; ok {
		return
	}
	for i := 0; i <= tierIdx; i++ {
		want := "catalyst-" + whoamiTierInheritance[i]
		if _, ok := have[want]; !ok {
			ra.Roles = append(ra.Roles, want)
			have[want] = struct{}{}
		}
	}
}

// HandleAuthSessionLogout is the SPA-driven POST logout that clears
// catalyst_session + catalyst_refresh cookies with Max-Age=0 + SameSite=Strict
// (same-origin XHR — strictest posture). Mirrors the wire shape contracted by
// auth_logout_test.go's TestHandleAuthSessionLogout_PostWireShape (qa-loop iter-4
// auth-session-logout-405 fix; restored 2026-05-10 after a cherry-pick lost it).
func (h *Handler) HandleAuthSessionLogout(w http.ResponseWriter, r *http.Request) {
	domain := strings.TrimSpace(os.Getenv("CATALYST_SESSION_COOKIE_DOMAIN"))
	secure := strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	for _, name := range []string{"catalyst_session", "catalyst_refresh"} {
		var b strings.Builder
		fmt.Fprintf(&b, "%s=; Path=/; Max-Age=0; HttpOnly; SameSite=Strict", name)
		if domain != "" {
			fmt.Fprintf(&b, "; Domain=%s", domain)
		}
		if secure {
			b.WriteString("; Secure")
		}
		w.Header().Add("Set-Cookie", b.String())
	}
	// #5940: clear the readable hint on this logout path too. Missing it
	// here would leave a signed-out visitor bouncing from the storefront to
	// a console that only asks them to sign in again. Non-HttpOnly (it must
	// match the attribute the cookie was set with) and Max-Age=-1 as on the
	// DELETE path.
	w.Header().Add("Set-Cookie", buildClearSessionHintCookie(domain, secure, "Max-Age=0"))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"ok":true,"loggedOut":true}`+"\n")
}
