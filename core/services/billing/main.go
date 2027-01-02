package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/billing/handlers"
	"github.com/openova-io/openova/core/services/billing/packages"
	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/shared/db"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgroutes"
	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

func main() {
	databaseURL := getEnv("DATABASE_URL", "postgres://billing:billing@localhost:5432/billing?sslmode=disable")
	if len(os.Args) > 1 {
		os.Exit(runCommand(os.Args[1:], databaseURL))
	}
	jwtSecret := []byte(getEnv("JWT_SECRET", ""))
	corsOrigin := getEnv("CORS_ORIGIN", "*")
	port := getEnv("PORT", "8085")
	tenantURL := getEnv("TENANT_URL", orgroutes.DefaultURL)
	// NOTIFICATION_SERVICE_URL — org-notification's POST /notification/send
	// endpoint, used by D28 (voucher-issued gifting email). Default points at
	// the in-cluster ClusterIP DNS the chart wires per sovereign.
	notificationURL := getEnv("NOTIFICATION_SERVICE_URL", "http://notification.org-services.svc.cluster.local:8087/notification/send")
	// SOVEREIGN_FQDN — per-Sovereign apex domain (e.g. "omani.works") used to
	// build the public marketplace redeem URL in voucher emails. NEVER
	// hardcoded; the chart pipes it from `billing.sovereignFQDN`. Empty is
	// tolerated for dev loops — the template emits a relative-ish fallback.
	sovereignFQDN := getEnv("SOVEREIGN_FQDN", "")
	// COMMERCE_OFFER_URL — the committed commerce offer, served by
	// catalyst-api at GET /api/v1/commerce/offer. Every quote and order is
	// priced from it; when it cannot be read the quote and the checkout answer
	// 503 offer-unavailable, never a price from anywhere else.
	commerceOfferURL := getEnv("COMMERCE_OFFER_URL", "http://catalyst-api.catalyst-system.svc.cluster.local:8080/api/v1/commerce/offer")
	// NATS_URL — JetStream broker URL of the canonical billing event bus per
	// ADR-0001 §6 (`catalyst.billing.order.placed` etc., wired via
	// events.MultiPublisher below, and the tenant-events consumer).
	// On Sovereigns this is wired to
	// nats-jetstream.nats-system.svc.cluster.local:4222 by the chart.
	// NATS is the only event bus: when this is empty the publisher
	// refuses to construct and the service exits.
	natsURL := getEnv("NATS_URL", "")
	// WALLET_CALLER — the one account the debit port (POST
	// /billing/metering/record) admits, as the TokenReview names it. Default:
	// the engine, bp-chargeback in namespace chargeback.
	walletCaller := getEnv("WALLET_CALLER", handlers.DefaultWalletCaller)
	// The debit port's TokenReview uses the pod's projected token and the
	// cluster CA (chart: billing.yaml volume kube-api-access). Without the CA
	// the reviewer is nil and the port answers 401 to every call. Without the
	// pod token the reviewer is built (it reads the token on every call) and
	// the port answers 502 token-review-failed to every call.
	var walletReviewer tokenreview.TokenReviewer
	if kr, err := tokenreview.NewInClusterTokenReviewer(handlers.WalletAudience); err != nil {
		slog.Error("debit port disabled: no in-cluster token review, every POST /billing/metering/record answers 401", "error", err)
	} else {
		walletReviewer = kr
	}
	// The same check for the routes only the organizations service calls; its
	// token has another audience, so neither token opens the other's route.
	var internalReviewer tokenreview.TokenReviewer
	if kr, err := tokenreview.NewInClusterTokenReviewer(handlers.InternalAudience); err != nil {
		slog.Error("internal routes disabled: no in-cluster token review, every call below "+handlers.InternalPrefix+" answers 401", "error", err)
	} else {
		internalReviewer = kr
	}

	erasureOptional, err := handlers.ParseOptionalServices(getEnv("ERASURE_OPTIONAL_SERVICES", ""))
	if err != nil {
		slog.Error("ERASURE_OPTIONAL_SERVICES is not readable", "error", err)
		os.Exit(1)
	}

	// Serve first: the Pod is not Ready and is not restarted while the service
	// waits for its stores (shared/boot).
	ln, err := net.Listen("tcp", ":"+port)
	if err != nil {
		slog.Error("failed to listen", "port", port, "error", err)
		os.Exit(1)
	}
	gate, served := &boot.Gate{}, make(chan error, 1)
	srv := &http.Server{Handler: gate, ReadHeaderTimeout: 10 * time.Second}
	go func() { served <- srv.Serve(ln) }()

	pg, err := db.ConnectPostgresWaiting(context.Background(), databaseURL, boot.DefaultWait)
	if err != nil {
		slog.Error("failed to connect to PostgreSQL", "error", err)
		os.Exit(1)
	}
	defer pg.Close()
	slog.Info("connected to PostgreSQL")

	// Copies that start together bring the database up to date one after
	// another (store.runMigrations). The last one must get its turn before the
	// liveness probe ends the container, about 35 s after its start.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	billingStore := store.New(pg)
	if err := billingStore.Migrate(ctx); err != nil {
		slog.Error("failed to run migrations", "error", err)
		os.Exit(1)
	}
	slog.Info("database migration complete")

	// Wire the broker connection up front so the outbox relay and the
	// tenant-events consumer (below) share a single NATS connection.
	// ADR-0001 §6 requires NATS for the canonical
	// `catalyst.billing.order.placed` subject. NATS is the only transport.
	var natsConn *events.NATSConn
	if natsURL != "" {
		nc, err := events.ConnectNATSWaiting(context.Background(), natsURL, boot.DefaultWait)
		if err != nil {
			slog.Error("failed to connect to NATS", "url", natsURL, "error", err)
			os.Exit(1)
		}
		// Bind to the canonical CATALYST_ORG Stream (subjects
		// `catalyst.>`), which the chart bp-nats-jetstream declares: every
		// subject billing publishes or reads is on it, so billing waits
		// while it is absent. EnsureCatalystOrgStream never creates it.
		if _, err := boot.Until(context.Background(), boot.DefaultWait, "JetStream stream "+events.StreamCatalystOrg, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, nc.EnsureCatalystOrgStream(ctx)
		}); err != nil {
			slog.Error("failed to ensure JetStream CATALYST_ORG stream", "error", err)
			os.Exit(1)
		}
		natsConn = nc
		slog.Info("connected to NATS JetStream", "url", natsURL,
			"stream", events.StreamCatalystOrg)
	}
	if natsConn == nil {
		slog.Error("event bus misconfigured — NATS_URL is not set")
		os.Exit(1)
	}
	defer natsConn.Close()

	// TENANT_TOKEN_FILE — billing's projected token for the organizations
	// service's internal routes. The chart mounts it at the default.
	h := &handlers.Handler{
		Store:           billingStore,
		TenantURL:       tenantURL,
		TenantTokenFile: getEnv("TENANT_TOKEN_FILE", "/var/run/secrets/openova.io/organizations/token"),
		NotificationURL: notificationURL,
		SovereignFQDN:   sovereignFQDN,
		NotificationClient: &http.Client{
			Timeout: 5 * time.Second,
		},
		// The committed offer's reader: copy kept at most 60 s, revalidated
		// with If-None-Match, 5 s per read.
		Packages: packages.NewClient(commerceOfferURL, nil),
		// JWTSecret — same bytes the inbound JWTAuth middleware below
		// validates against (org-services-secrets/JWT_SECRET). Used by
		// sendVoucherIssuedEmail to mint a short-lived service token for
		// the billing→notification hop so notification's matching
		// JWTAuth middleware accepts the dispatch. Pre-#1999 this hop
		// carried no Authorization header → silent 401 → voucher email
		// never delivered despite voucher row persisting.
		JWTSecret: jwtSecret,
		// The debit port's caller check (shared/tokenreview).
		WalletReviewer: walletReviewer,
		WalletCaller:   walletCaller,
		// The caller check of the routes below handlers.InternalPrefix.
		InternalReviewer: internalReviewer,
		// Whose answer to an erasure is awaited follows what is installed.
		ErasureOptional: erasureOptional,
	}

	// Tenant-events consumer drives the billing-side cascade on
	// tenant.deleted (the credit-ledger marker).
	// Listens on the canonical NATS subject `catalyst.tenant.deleted`.
	// PR #1627 wired the consumer side after PR #1626 wired publish.
	billingTenantSub, err := events.NewMultiSubscriberWaiting(context.Background(), events.MultiSubscriberConfig{
		NATS:       natsConn,
		Group:      "billing-tenant-events",
		EventTypes: []string{"tenant.deleted"},
	}, boot.DefaultWait)
	if err != nil {
		slog.Error("failed to create tenant-events subscriber", "error", err)
		os.Exit(1)
	}
	defer billingTenantSub.Close()
	billingTenantHandler := &handlers.TenantConsumer{Store: billingStore}
	go func() {
		if err := billingTenantHandler.Start(context.Background(), billingTenantSub); err != nil {
			slog.Error("billing tenant-events consumer stopped", "error", err)
		}
	}()

	// The services' answers to a customer's erasure (BSS-623).
	erasureSub, err := events.NewMultiSubscriberWaiting(context.Background(), events.MultiSubscriberConfig{
		NATS:       natsConn,
		Group:      "billing-erasure-answers",
		EventTypes: []string{store.ErasureAnsweredSubject},
	}, boot.DefaultWait)
	if err != nil {
		slog.Error("failed to create erasure-answers subscriber", "error", err)
		os.Exit(1)
	}
	defer erasureSub.Close()
	erasureHandler := &handlers.ErasureConsumer{Store: billingStore}
	go func() {
		if err := erasureHandler.Start(context.Background(), erasureSub); err != nil {
			slog.Error("billing erasure-answers consumer stopped", "error", err)
		}
	}()

	// Billing's own part of a customer's erasure (BSS-622).
	erasureRequestSub, err := events.NewMultiSubscriberWaiting(context.Background(), events.MultiSubscriberConfig{
		NATS:       natsConn,
		Group:      "billing-erasure-requests",
		EventTypes: []string{store.ErasureRequestedSubject},
	}, boot.DefaultWait)
	if err != nil {
		slog.Error("failed to create erasure-requests subscriber", "error", err)
		os.Exit(1)
	}
	defer erasureRequestSub.Close()
	erasureRequestHandler := &handlers.ErasureRequestConsumer{Store: billingStore}
	go func() {
		if err := erasureRequestHandler.Start(context.Background(), erasureRequestSub); err != nil {
			slog.Error("billing erasure-requests consumer stopped", "error", err)
		}
	}()
	slog.Info("billing tenant-events consumer started",
		"nats_subject", "catalyst.tenant.deleted",
		"nats_enabled", natsConn != nil,
		"group", "billing-tenant-events")

	// #6242 — settlement-launch reconciler. launchPaidOrg's launch call
	// is the last, non-durable leg of a transaction whose earlier legs (the
	// order row, the spent credit, the burned voucher) are already committed.
	// Losing it left a PAID Organization parked at `pending_payment` with
	// nothing that would ever move it again. This sweep re-offers the same
	// call from the durable orders table, so the recovery survives a restart
	// of this very process. Idempotent by construction — the tenant service's
	// launch endpoint CAS-transitions only from `pending_payment`.
	settlementLaunch := &handlers.SettlementLaunchReconciler{
		Store:    billingStore,
		Launcher: h,
		PayBacks: h,
		Interval: getEnvDuration("SETTLEMENT_LAUNCH_INTERVAL", handlers.DefaultSettlementLaunchInterval),
	}
	settlementCtx, stopSettlementLaunch := context.WithCancel(context.Background())
	defer stopSettlementLaunch()
	go settlementLaunch.Run(settlementCtx)

	// The event outbox relay sends on the bus the events billing writes in the
	// same transaction as their change (the event of a paid order, the
	// wallet-credited event of a redeemed voucher), each row until the bus
	// acknowledges it.
	outboxRelay, err := newOutboxRelay(billingStore, natsConn, sovereignFQDN)
	if err != nil {
		slog.Error("outbox relay misconfigured", "error", err)
		os.Exit(1)
	}
	outboxCtx, stopOutboxRelay := context.WithCancel(context.Background())
	defer stopOutboxRelay()
	go outboxRelay.Run(outboxCtx)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", health.Handler())

	mux.Handle("/billing/", billingHandler(h.Routes(), middleware.JWTAuth(jwtSecret, endedsessions.ForServices(slog.Default()))))

	handler := middleware.Chain(
		mux,
		middleware.Recovery,
		middleware.Logger,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
	)

	slog.Info("starting billing service", "port", port)
	gate.Handle(handler)
	if err := <-served; err != nil {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
}

// Public paths that bypass JWT validation. These match the gateway's
// public routes (D29 voucher-redeem zero-touch flow). The gateway
// passes these through with no auth header; this service must accept
// them OR the marketplace /redeem landing returns 401 to unauth visitors.
// Caught live on t132 2026-05-16 after PR #1559 made the gateway public —
// the billing service was still JWT-gating internally.
var publicBillingPaths = map[string]bool{
	"/billing/vouchers/redeem-preview": true, // D29 voucher landing
	"/billing/plans":                   true, // marketplace pricing
	"/billing/addons":                  true, // marketplace add-on pricing
	"/billing/quote":                   true, // #6971 — /review + /checkout totals, quoted before sign-in; creates nothing
	"/billing/offer":                   true, // the committed offer every order is priced from
}

// debitPortPath is the engine's debit port. Its bearer is a projected
// ServiceAccount token, not a session JWT, so it is served outside the
// session check; the handler admits only the account WALLET_CALLER after a
// TokenReview (shared/tokenreview).
const debitPortPath = "/billing/metering/record"

// newOutboxRelay wires the event outbox relay to the store and the bus. A
// missing store or bus (a typed nil pointer included) is refused: billing
// would commit events nobody sends. The CloudEvents source is
// "billing/<sovereign-fqdn>"; with no Sovereign name (tolerated for dev
// loops, see SOVEREIGN_FQDN above) it is "billing", never "billing/".
func newOutboxRelay(st *store.Store, nc *events.NATSConn, sovereignFQDN string) (*handlers.OutboxRelay, error) {
	if st == nil {
		return nil, errors.New("outbox relay: no billing store")
	}
	if nc == nil {
		return nil, errors.New("outbox relay: no NATS connection (NATS_URL)")
	}
	source := "billing"
	if fqdn := strings.TrimSpace(sovereignFQDN); fqdn != "" {
		source += "/" + fqdn
	}
	return &handlers.OutboxRelay{Store: st, Publisher: nc, Source: source}, nil
}

// servedWithoutASession: the public paths, and the paths whose bearer is a
// service-account token that their own check judges (the debit port, and the
// routes only the organizations service calls).
func servedWithoutASession(r *http.Request) bool {
	return publicBillingPaths[r.URL.Path] ||
		(r.Method == http.MethodPost && r.URL.Path == debitPortPath) ||
		strings.HasPrefix(r.URL.Path, handlers.InternalPrefix)
}

// billingHandler serves the billing routes, every path behind the session JWT
// check but those of servedWithoutASession.
func billingHandler(routes http.Handler, jwtAuth func(http.Handler) http.Handler) http.Handler {
	guarded := jwtAuth(routes)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if servedWithoutASession(r) {
			routes.ServeHTTP(w, r)
			return
		}
		guarded.ServeHTTP(w, r)
	})
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// getEnvDuration reads a Go duration string (e.g. "90s", "2m") from env.
// An unset OR unparseable value falls back to the caller's default and says so
// — a typo in a tuning knob must not silently disable the recovery sweep it
// tunes (#6242).
func getEnvDuration(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		slog.Warn("ignoring unusable duration env — using default",
			"env", key, "value", raw, "default", fallback, "error", err)
		return fallback
	}
	return d
}
