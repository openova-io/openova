package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/billing/handlers"
	"github.com/openova-io/openova/core/services/billing/packages"
	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/db"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

func main() {
	databaseURL := getEnv("DATABASE_URL", "postgres://billing:billing@localhost:5432/billing?sslmode=disable")
	jwtSecret := []byte(getEnv("JWT_SECRET", ""))
	corsOrigin := getEnv("CORS_ORIGIN", "*")
	port := getEnv("PORT", "8085")
	successURL := getEnv("SUCCESS_URL", "https://openova.io/checkout")
	cancelURL := getEnv("CANCEL_URL", "https://openova.io/checkout")
	catalogURL := getEnv("CATALOG_URL", "http://catalog.org-services.svc.cluster.local:8082")
	tenantURL := getEnv("TENANT_URL", "http://organization.org-services.svc.cluster.local:8083")
	// NOTIFICATION_SERVICE_URL — org-notification's POST /notification/send
	// endpoint, used by D28 (voucher-issued gifting email). Default points at
	// the in-cluster ClusterIP DNS the chart wires per sovereign.
	notificationURL := getEnv("NOTIFICATION_SERVICE_URL", "http://notification.org-services.svc.cluster.local:8087/notification/send")
	// SOVEREIGN_FQDN — per-Sovereign apex domain (e.g. "omani.works") used to
	// build the public marketplace redeem URL in voucher emails. NEVER
	// hardcoded; the chart pipes it from `billing.sovereignFQDN`. Empty is
	// tolerated for dev loops — the template emits a relative-ish fallback.
	sovereignFQDN := getEnv("SOVEREIGN_FQDN", "")
	// CHARGEBACK_PUBLIC_URL — base URL of the Catalyst BSS (bp-chargeback)
	// whose public price book, GET /api/v1/public/packages, prices every
	// order that carries a package_sku (#6971). The chart pipes it from
	// `orgServices.billing.chargebackPublicURL`; the default is the Sovereign
	// placement's in-cluster Service (bootstrap-kit slot 13f: release
	// `chargeback`, namespace `chargeback`, port 8080). Set it empty to turn
	// BSS pricing off — package orders are then refused with 503, never
	// priced from the catalog instead.
	chargebackPublicURL := getEnv("CHARGEBACK_PUBLIC_URL", "http://chargeback.chargeback.svc.cluster.local:8080")
	// NATS_URL — JetStream broker URL for BOTH:
	//   (a) the catalyst.usage.recorded metering stream (#798), and
	//   (b) the canonical billing event bus per ADR-0001 §6
	//       (`catalyst.billing.order.placed` etc., wired via
	//       events.MultiPublisher below).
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
	var walletReviewer handlers.TokenReviewer
	if kr, err := handlers.NewInClusterTokenReviewer(handlers.WalletAudience); err != nil {
		slog.Error("debit port disabled: no in-cluster token review, every POST /billing/metering/record answers 401", "error", err)
	} else {
		walletReviewer = kr
	}

	pg := db.MustConnect(databaseURL)
	defer pg.Close()
	slog.Info("connected to PostgreSQL")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	billingStore := store.New(pg)
	if err := billingStore.Migrate(ctx); err != nil {
		slog.Error("failed to run migrations", "error", err)
		os.Exit(1)
	}
	slog.Info("database migration complete")

	// Wire the broker publisher up front so both the metering subscriber
	// (below) and the Handler share a single NATS connection. ADR-0001 §6
	// requires NATS for the canonical `catalyst.billing.order.placed`
	// subject. NATS is the only transport.
	var natsConn *events.NATSConn
	if natsURL != "" {
		nc, err := events.ConnectNATS(natsURL)
		if err != nil {
			slog.Error("failed to connect to NATS", "url", natsURL, "error", err)
			os.Exit(1)
		}
		// Bootstrap the canonical CATALYST_ORG Stream (subjects
		// `catalyst.>`) at startup so the metering sidecar can publish
		// immediately on a fresh Sovereign cold-start. We previously
		// created a separate CATALYST_USAGE Stream here, but on t20
		// (2026-05-18) that crashed billing with NATS error code 10065
		// "subjects overlap with an existing stream" — by the time
		// billing started, CATALYST_ORG (subject filter `catalyst.>`)
		// had already been created by the tenant / provisioning
		// MultiSubscribers, and JetStream rejects overlapping subject
		// filters across Streams. The fix is to share CATALYST_ORG and
		// scope billing's reads via a consumer-side FilterSubject
		// below (SubscribeUsageRecordedOnOrg).
		//
		// EnsureCatalystOrgStream is idempotent — first-writer-wins
		// with whatever subscriber bootstraps the Stream first.
		ensureCtx, ensureCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := nc.EnsureCatalystOrgStream(ensureCtx); err != nil {
			ensureCancel()
			slog.Error("failed to ensure JetStream CATALYST_ORG stream", "error", err)
			os.Exit(1)
		}
		ensureCancel()
		natsConn = nc
		slog.Info("connected to NATS JetStream", "url", natsURL,
			"stream", events.StreamCatalystOrg,
			"subject", events.SubjectUsageRecorded)
	}
	producer, err := events.NewMultiPublisher(natsConn)
	if err != nil {
		slog.Error("event bus misconfigured — NATS_URL is not set", "error", err)
		os.Exit(1)
	}
	defer producer.Close()

	h := &handlers.Handler{
		Store:           billingStore,
		Producer:        producer,
		SuccessURL:      successURL,
		CancelURL:       cancelURL,
		CatalogURL:      catalogURL,
		TenantURL:       tenantURL,
		NotificationURL: notificationURL,
		SovereignFQDN:   sovereignFQDN,
		NotificationClient: &http.Client{
			Timeout: 5 * time.Second,
		},
		// #6971 — the BSS price book client; 60 s cache, 5 s per read.
		Packages: packages.NewClient(chargebackPublicURL, &http.Client{Timeout: 5 * time.Second}),
		// JWTSecret — same bytes the inbound JWTAuth middleware below
		// validates against (org-services-secrets/JWT_SECRET). Used by
		// sendVoucherIssuedEmail to mint a short-lived service token for
		// the billing→notification hop so notification's matching
		// JWTAuth middleware accepts the dispatch. Pre-#1999 this hop
		// carried no Authorization header → silent 401 → voucher email
		// never delivered despite voucher row persisting.
		JWTSecret: jwtSecret,
		// The debit port's caller check (handlers/tokenreview.go).
		WalletReviewer: walletReviewer,
		WalletCaller:   walletCaller,
	}

	// Tenant-events consumer drives the billing-side cascade on
	// tenant.deleted (Stripe sub-cancel + invoice void + ledger marker).
	// Listens on the canonical NATS subject `catalyst.tenant.deleted`.
	// PR #1627 wired the consumer side after PR #1626 wired publish.
	billingTenantSub, err := events.NewMultiSubscriber(events.MultiSubscriberConfig{
		NATS:       natsConn,
		Group:      "billing-tenant-events",
		EventTypes: []string{"tenant.deleted"},
	})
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
	slog.Info("billing tenant-events consumer started",
		"nats_subject", "catalyst.tenant.deleted",
		"nats_enabled", natsConn != nil,
		"group", "billing-tenant-events")

	// NATS metering subscriber (#798 §B) — uses the same NATS connection
	// opened for the publisher above so we have a single TCP socket per
	// process. When NATS_URL is unset the subscriber is skipped. (POST
	// /billing/metering/record is not this path: it is the engine's debit
	// port, which books through Store.DebitWallet.)
	//
	// t20 fix (2026-05-18): consume off CATALYST_ORG with a FilterSubject
	// scoped to `catalyst.usage.recorded` instead of a separate
	// CATALYST_USAGE Stream — JetStream rejects overlapping subject
	// filters across Streams. See EnsureCatalystOrgStream above.
	if natsConn != nil {
		subCtx := context.Background()
		usageSub, err := natsConn.SubscribeUsageRecordedOnOrg(subCtx)
		if err != nil {
			slog.Error("failed to subscribe to catalyst.usage.recorded on CATALYST_ORG", "error", err)
			os.Exit(1)
		}
		defer usageSub.Close()

		meteringConsumer := &handlers.MeteringConsumer{
			Store:            billingStore,
			CustomerResolver: handlers.DefaultCustomerResolver{Store: billingStore},
		}
		go func() {
			if err := meteringConsumer.Start(subCtx, usageSub); err != nil {
				slog.Error("billing metering consumer stopped", "error", err)
			}
		}()
		slog.Info("billing metering consumer started",
			"subject", events.SubjectUsageRecorded,
			"durable", events.ConsumerOrgBillingMetering)
	} else {
		slog.Warn("NATS_URL is empty — metering consumer disabled (HTTP path still active)")
	}

	// #6242 — settlement-launch reconciler. dispatchOrderPlaced's launch call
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
		Interval: getEnvDuration("SETTLEMENT_LAUNCH_INTERVAL", handlers.DefaultSettlementLaunchInterval),
		Lookback: getEnvDuration("SETTLEMENT_LAUNCH_LOOKBACK", handlers.DefaultSettlementLaunchLookback),
	}
	settlementCtx, stopSettlementLaunch := context.WithCancel(context.Background())
	defer stopSettlementLaunch()
	go settlementLaunch.Run(settlementCtx)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", health.Handler())

	mux.Handle("/billing/", billingHandler(h.Routes(), middleware.JWTAuth(jwtSecret)))

	handler := middleware.Chain(
		mux,
		middleware.Recovery,
		middleware.Logger,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
	)

	slog.Info("starting billing service", "port", port)
	if err := http.ListenAndServe(":"+port, handler); err != nil {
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
	"/billing/webhook":                 true, // Stripe (sig-verified)
	"/billing/vouchers/redeem-preview": true, // D29 voucher landing
	"/billing/plans":                   true, // marketplace pricing
	"/billing/addons":                  true, // marketplace add-on pricing
	"/billing/quote":                   true, // #6971 — /review + /checkout totals, quoted before sign-in; creates nothing
}

// debitPortPath is the engine's debit port. Its bearer is a projected
// ServiceAccount token, not a session JWT, so it is served outside the
// session check; the handler admits only the account WALLET_CALLER after a
// TokenReview (handlers/tokenreview.go).
const debitPortPath = "/billing/metering/record"

// billingHandler serves the billing routes: the public paths and the debit
// port without the session JWT check, every other path behind it.
func billingHandler(routes http.Handler, jwtAuth func(http.Handler) http.Handler) http.Handler {
	guarded := jwtAuth(routes)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if publicBillingPaths[r.URL.Path] || (r.Method == http.MethodPost && r.URL.Path == debitPortPath) {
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
