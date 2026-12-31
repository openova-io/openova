package main

import (
	"log"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/openova-io/openova/core/services/shared/db"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgroutes"
	"github.com/valkey-io/valkey-go"
)

func main() {
	port := getEnv("PORT", "8080")
	jwtSecret := getEnv("JWT_SECRET", "dev-secret")
	corsOrigin := getEnv("CORS_ORIGIN", "*")
	valkeyAddr := getEnv("VALKEY_ADDR", "valkey:6379")
	// Cross-ns bp-valkey deployments require auth (bitnami default).
	// Issue #863: empty username + password keep contabo-mkt's auth-less
	// in-namespace Valkey working unchanged.
	valkeyUsername := getEnv("VALKEY_USERNAME", "")
	valkeyPassword := getEnv("VALKEY_PASSWORD", "")
	rateLimit := getEnvInt("RATE_LIMIT_RPM", 120)
	// #3376 row-92: a tighter burst limit for the voucher-redeem path so a
	// >5-in-a-few-seconds redeem/checkout flood trips a 429 (the global
	// RATE_LIMIT_RPM is too lenient). Default 5 requests per 10s, per IP.
	redeemRateLimit := getEnvInt("REDEEM_RATE_LIMIT", 5)
	redeemRateWindow := getEnvInt("REDEEM_RATE_WINDOW_SEC", 10)
	// The ranges the platform's Gateway calls this service from, of every region
	// of the installation: only from there is the last entry of X-Forwarded-For
	// the caller's address (clientIP). No default: the ranges are the
	// installation's own.
	trustedProxies := parseTrustedProxies(getEnv("GATEWAY_TRUSTED_PROXIES", ""))
	if len(trustedProxies) == 0 {
		log.Printf("warning: GATEWAY_TRUSTED_PROXIES empty — X-Forwarded-For is ignored and all callers behind one proxy share one limit")
	} else {
		log.Printf("gateway: reading X-Forwarded-For from %d CIDR(s)", len(trustedProxies))
	}

	// Service URLs (all in same K8s namespace).
	authURL := getEnv("AUTH_URL", "http://auth:8081")
	catalogURL := getEnv("CATALOG_URL", "http://catalog:8082")
	tenantURL := getEnv("TENANT_URL", orgroutes.DefaultURL)
	provisioningURL := getEnv("PROVISIONING_URL", "http://provisioning:8084")
	billingURL := getEnv("BILLING_URL", "http://billing:8085")
	domainURL := getEnv("DOMAIN_URL", "http://domain:8086")
	notificationURL := getEnv("NOTIFICATION_URL", "http://notification:8087")
	// CTL-710 — catalyst-api, whose internal stream of an Organization the
	// stream route relays, and the gateway's projected ServiceAccount token
	// it presents there (products/catalyst/chart/templates/org-services/
	// gateway.yaml).
	catalystAPIURL := getEnv("CATALYST_API_URL", "http://catalyst-api.catalyst-system.svc.cluster.local:8080")
	catalystAPITokenFile := getEnv("CATALYST_API_TOKEN_FILE", "/var/run/secrets/catalyst-api/token")

	routes := apiRoutes(upstreams{
		auth: authURL, catalog: catalogURL, tenant: tenantURL, provisioning: provisioningURL,
		billing: billingURL, domain: domainURL, notification: notificationURL,
	})

	// Connect to Valkey for rate limiting. Use the auth-aware constructor
	// when a password is configured; otherwise fall through to the no-auth
	// path so existing deployments without `requirepass` keep working.
	var valkeyClient valkey.Client
	var err error
	if valkeyPassword != "" {
		valkeyClient, err = db.ConnectValkeyWithAuth(valkeyAddr, valkeyUsername, valkeyPassword)
	} else {
		valkeyClient, err = db.ConnectValkey(valkeyAddr)
	}
	if err != nil {
		log.Printf("warning: valkey unavailable (%v), rate limiting disabled", err)
	}

	rl := NewRateLimiter(valkeyClient, rateLimit, redeemRateLimit, redeemRateWindow, trustedProxies)
	ended := endedsessions.ForServices(slog.Default())
	proxy := NewProxyHandler(routes, []byte(jwtSecret), ended, trustedProxies)
	stream := NewStreamHandler([]byte(jwtSecret), ended, tenantURL, catalystAPIURL, catalystAPITokenFile)

	// A header-read limit and no write limit: a state stream stays open.
	srv := &http.Server{Addr: ":" + port, Handler: newMux(proxy, stream, rl, corsOrigin), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("gateway listening on :%s", port)
	log.Fatal(srv.ListenAndServe())
}

// upstreams are the service URLs the gateway proxies to.
type upstreams struct {
	auth, catalog, tenant, provisioning, billing, domain, notification string
}

// apiRoutes is the gateway's table of proxied routes: which path goes to
// which service, and which paths skip the token check (Public).
func apiRoutes(u upstreams) []Route {
	authURL, catalogURL, tenantURL := u.auth, u.catalog, u.tenant
	provisioningURL, billingURL := u.provisioning, u.billing
	domainURL, notificationURL := u.domain, u.notification
	return []Route{
		// Auth routes are public (auth handles its own validation).
		{PathPrefix: "/api/auth/", Upstream: authURL, StripPrefix: "/api", Public: true},
		// Catalog public endpoints.
		{PathPrefix: "/api/catalog/apps", Upstream: catalogURL, StripPrefix: "/api", Public: true},
		{PathPrefix: "/api/catalog/industries", Upstream: catalogURL, StripPrefix: "/api", Public: true},
		{PathPrefix: "/api/catalog/bundles", Upstream: catalogURL, StripPrefix: "/api", Public: true},
		// #4525 — the Sovereign's REAL configured regions, so the marketplace
		// funnel BCP picker fetches a live region set instead of hardcoded
		// Hetzner names. Public (the picker renders before sign-in).
		{PathPrefix: "/api/catalog/regions", Upstream: catalogURL, StripPrefix: "/api", Public: true},
		// Catalog admin (requires auth).
		{PathPrefix: "/api/catalog/admin/", Upstream: catalogURL, StripPrefix: "/api", Public: false},
		// Organization directory + CRUD (#3383: canonical `/api/organizations`,
		// served by the tenant service's `/organizations` mux). slug
		// availability is public so the checkout page can check before auth;
		// everything else requires auth.
		{PathPrefix: "/api/organizations", Upstream: tenantURL, StripPrefix: "/api", Public: false},
		// naming-guard: alias — legacy `/api/tenant/*` paths, one-release
		// deprecation (the marketplace SPA stays on these until removal).
		{PathPrefix: "/api/tenant/check-slug/", Upstream: tenantURL, StripPrefix: "/api", Public: true},
		// naming-guard: alias — legacy `/api/tenant/*`, one-release deprecation.
		{PathPrefix: "/api/tenant/", Upstream: tenantURL, StripPrefix: "/api", Public: false},
		// Provisioning — everything but console-ready requires auth. The two
		// reads of a provision (status/{id}, tenant/{tenantId}) go to a member of
		// the Organization only; the service itself judges the membership.
		// #5205 — same-origin readiness proxy the funnel completion
		// interstitial polls instead of a cross-origin no-cors fetch straight
		// at the per-Org console host (whose opaque Response the browser can
		// never read the status of). Public: polled before the customer has
		// any session, from the marketplace's own origin.
		{PathPrefix: "/api/provisioning/console-ready", Upstream: provisioningURL, StripPrefix: "/api", Public: true},
		{PathPrefix: "/api/provisioning/", Upstream: provisioningURL, StripPrefix: "/api", Public: false},
		// Billing (mixed — public redeem-preview, quote and offer for the
		// marketplace landing + /redeem flow; everything else requires
		// auth). There is no card-processor callback: /api/billing/webhook
		// falls to the authenticated catch-all and billing no longer serves it.
		// D29 fix 2026-05-16: /redeem?code=XXX page calls
		// /api/billing/vouchers/redeem-preview unauthenticated per
		// docs/FRANCHISE-MODEL.md §3; the catch-all entry was returning
		// 401 and breaking the entire voucher-redeem zero-touch flow.
		// Prices come from the offer below, not from plan or add-on lists.
		{PathPrefix: "/api/billing/vouchers/redeem-preview", Upstream: billingURL, StripPrefix: "/api", Public: true},
		// #6971 — POST /billing/quote prices a cart without creating an
		// order; the marketplace /review page calls it before sign-in so its
		// total is the server's, not client-side arithmetic.
		{PathPrefix: "/api/billing/quote", Upstream: billingURL, StripPrefix: "/api", Public: true},
		// GET /billing/offer is the committed offer billing prices every
		// order from; the storefront reads it before sign-in.
		{PathPrefix: "/api/billing/offer", Upstream: billingURL, StripPrefix: "/api", Public: true},
		{PathPrefix: "/api/billing/", Upstream: billingURL, StripPrefix: "/api", Public: false},
		// Domain (requires auth).
		{PathPrefix: "/api/domain/", Upstream: domainURL, StripPrefix: "/api", Public: false},
		// Notification (internal, requires auth).
		{PathPrefix: "/api/notification/", Upstream: notificationURL, StripPrefix: "/api", Public: false},
	}
}

// newMux is the gateway's handler: its routes behind the one reading of a
// request's path (canonical.go).
func newMux(proxy, stream http.Handler, rl *RateLimiter, corsOrigin string) http.Handler {
	// Build handler chain: outermost listed first.
	handler := middleware.Chain(
		proxy,
		middleware.Recovery,
		middleware.Logger,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
		rl.Middleware,
	)

	// The state stream of an Organization (CTL-710, stream.go) holds its
	// connection open and flushes each frame: it is served outside
	// middleware.Logger, whose response writer cannot flush, and its query
	// carries the User's token, which nothing on this route logs.
	streamed := middleware.Chain(
		stream,
		middleware.Recovery,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
		rl.Middleware,
	)

	mux := http.NewServeMux()
	mux.Handle("/healthz", health.Handler())
	mux.Handle(streamPrefix, streamed)
	mux.Handle("/", handler)
	return withCanonicalPath(mux)
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}
