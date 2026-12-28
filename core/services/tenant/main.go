package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/tokenreview"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

func main() {
	// Configuration from environment.
	mongoURI := getEnv("MONGODB_URI", "mongodb://ferretdb:27017")
	mongoDBName := getEnv("MONGODB_DB", "tenants")
	// NATS_URL — canonical event bus per ADR-0001 §6. On Sovereigns this
	// is wired to nats-jetstream.nats-system.svc.cluster.local:4222 by
	// the chart. NATS is the only event bus: when this is empty the
	// publisher refuses to construct and the service exits.
	natsURL := getEnv("NATS_URL", "")
	jwtSecret := []byte(getEnv("JWT_SECRET", ""))
	corsOrigin := getEnv("CORS_ORIGIN", "*")
	catalogURL := getEnv("CATALOG_URL", "http://catalog.org-services.svc.cluster.local:8082")
	// BILLING_URL — billing serves the committed commerce offer
	// (GET /billing/offer), whose plan packages cap a day-2 install.
	billingURL := getEnv("BILLING_URL", "http://billing.org-services.svc.cluster.local:8085")
	provisioningURL := getEnv("PROVISIONING_URL", "http://provisioning.org-services.svc.cluster.local:8084")
	// TENANT_PARENT_DOMAIN — the Sovereign's EFFECTIVE org-pool apps zone
	// (e.g. "omani.homes"), the SAME env the provisioning service reads. #4821
	// Finding-2: CreateOrg resolves the server-authoritative console_host
	// (`console.<slug>.<parentDomain>`) against THIS value (apps pool wins over
	// the funnel-selected TLD) so the returned/persisted/emitted host matches the
	// pool the org-controller actually provisions the per-Org DNS/TLS/HTTPRoute
	// under. Empty preserves the legacy behaviour (honour the funnel pick).
	appsParentDomain := getEnv("TENANT_PARENT_DOMAIN", "")
	port := getEnv("PORT", "8083")

	// Connect to MongoDB (FerretDB).
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := mongo.Connect(options.Client().ApplyURI(mongoURI))
	if err != nil {
		slog.Error("failed to connect to MongoDB", "error", err)
		os.Exit(1)
	}
	if err := client.Ping(ctx, nil); err != nil {
		slog.Error("failed to ping MongoDB", "error", err)
		os.Exit(1)
	}
	defer func() {
		if err := client.Disconnect(context.Background()); err != nil {
			slog.Error("failed to disconnect MongoDB", "error", err)
		}
	}()
	slog.Info("connected to FerretDB", "uri", mongoURI, "db", mongoDBName)

	// Wire the broker publisher. NATS is the only bus (publish to
	// `catalyst.tenant.<event>` per ADR-0001 §6). Without it
	// NewMultiPublisher refuses to construct a silently-no-op publisher.
	var natsConn *events.NATSConn
	if natsURL != "" {
		nc, err := events.ConnectNATS(natsURL)
		if err != nil {
			slog.Error("failed to connect to NATS", "url", natsURL, "error", err)
			os.Exit(1)
		}
		natsConn = nc
		slog.Info("connected to NATS JetStream", "url", natsURL)
	}
	producer, err := events.NewMultiPublisher(natsConn)
	if err != nil {
		slog.Error("event bus misconfigured — NATS_URL is not set", "error", err)
		os.Exit(1)
	}
	defer producer.Close()

	// Initialize store and handler.
	tenantStore := store.New(client, mongoDBName)
	catalogClient := catalog.New(catalogURL)
	// The internal routes' TokenReview uses the pod's projected token and the
	// cluster CA (chart: organization.yaml volume kube-api-access). Without
	// the CA the reviewer is nil and the routes answer 401 to every token.
	var internalReviewer tokenreview.TokenReviewer
	if kr, err := tokenreview.NewInClusterTokenReviewer(handlers.InternalAudience); err != nil {
		slog.Error("no in-cluster token review: every call of /tenant/internal/ answers 401", "error", err)
	} else {
		internalReviewer = kr
	}
	tokenlessUntil, err := handlers.ParseTokenlessUntil(getEnv("INTERNAL_TOKENLESS_UNTIL", ""))
	if err != nil {
		slog.Error("setting ignored: the internal routes demand a token from the start", "error", err)
	}

	h := &handlers.Handler{
		InternalReviewer:       internalReviewer,
		InternalTokenlessUntil: tokenlessUntil,

		Store:            tenantStore,
		Producer:         producer,
		Catalog:          catalogClient,
		Offer:            catalog.NewOffer(billingURL),
		ProvisioningURL:  provisioningURL,
		AppsParentDomain: appsParentDomain,
		// #4999: served org-pool TLD set (env TENANT_POOL_DOMAINS; nil → the
		// apps pool only, SOV-330) so CreateOrg can HONOR the funnel's
		// chosen pool TLD instead of dropping it to AppsParentDomain.
		PoolDomains: handlers.PoolDomainsFromEnv(),
		DayTwoLocks: handlers.NewTenantLocks(),
	}
	slog.Info("catalog client configured", "url", catalogURL)
	slog.Info("provisioning URL configured", "url", provisioningURL)
	slog.Info("apps parent domain configured (console_host pool)",
		"tenant_parent_domain", appsParentDomain, "enabled", appsParentDomain != "")

	// Serve first, so the probes reach /healthz while the service waits for
	// the Organization stream, then bind both subscribers (start).
	ln, err := net.Listen("tcp", ":"+port)
	if err != nil {
		slog.Error("failed to listen", "port", port, "error", err)
		os.Exit(1)
	}
	slog.Info("starting tenant service", "port", port)
	var ready atomic.Bool
	s, err := start(ln, routes(h, jwtSecret, corsOrigin, &ready), &ready, natsConn, events.DefaultBindWait)
	if err != nil {
		slog.Error("failed to create subscriber", "error", err)
		os.Exit(1)
	}
	defer s.prov.Close()
	defer s.members.Close()

	consumerHandler := &handlers.ConsumerHandler{Store: tenantStore}
	go func() {
		if err := consumerHandler.Start(context.Background(), s.prov); err != nil {
			slog.Error("provision consumer stopped", "error", err)
		}
	}()
	slog.Info("tenant provision-events consumer started",
		"nats_subjects", []string{
			"catalyst.provision.completed",
			"catalyst.provision.failed",
			"catalyst.provision.app_ready",
			"catalyst.provision.app_removed",
			"catalyst.provision.app_failed",
			"catalyst.provision.tenant_removed",
		},
		"nats_enabled", natsConn != nil,
		"group", "tenant-service")

	membersCleanup := &handlers.MembersCleanupConsumer{Store: tenantStore}
	go func() {
		if err := membersCleanup.Start(context.Background(), s.members); err != nil {
			slog.Error("tenant members-cleanup consumer stopped", "error", err)
		}
	}()
	slog.Info("tenant members-cleanup consumer started",
		"nats_subject", "catalyst.tenant.deleted",
		"nats_enabled", natsConn != nil,
		"group", "tenant-members-cleanup")

	if err := <-s.served; err != nil {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
}

// routes is the service's handler: /healthz and the tenant routes, in the
// global middleware chain.
func routes(h *handlers.Handler, jwtSecret []byte, corsOrigin string, ready *atomic.Bool) http.Handler {
	mux := http.NewServeMux()

	// Health check — no middleware. The readiness probe reads it: 503
	// until both subscribers are bound to the Organization stream (start).
	// The liveness probe only opens the port, so a Pod that waits for the
	// stream is not Ready and is not restarted (gate check FND-G04).
	mux.HandleFunc("GET /healthz", readyz(ready))

	// Tenant routes — JWT middleware applied to all except slug check.
	tenantRoutes := h.Routes()
	jwtMiddleware := middleware.JWTAuth(jwtSecret)

	mux.Handle("/tenant/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Slug check is public — no JWT required.
		// /tenant/internal/* is service-to-service (#105 / #1018): the
		// route was registered with that intent in routes.go but the
		// JWT bypass here was never wired, so billing's
		// dispatchOrderPlaced lookupTenantSubdomain got a 401 and
		// shipped an empty subdomain into order.placed, which
		// provisioning then rejected as "invalid subdomain". The
		// gateway answers 404 to /api/<service>/internal/* (gateway
		// internalPath), so a caller from outside does not reach these
		// paths. Inside the cluster the routes admit only billing's
		// service-account token (handlers/internal_caller.go).
		if strings.HasPrefix(r.URL.Path, "/tenant/check-slug/") ||
			strings.HasPrefix(r.URL.Path, "/tenant/internal/") {
			tenantRoutes.ServeHTTP(w, r)
			return
		}
		// Everything else requires JWT authentication.
		jwtMiddleware(tenantRoutes).ServeHTTP(w, r)
	}))

	// Apply global middleware chain.
	return middleware.Chain(
		mux,
		middleware.Recovery,
		middleware.Logger,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
	)
}

// startup is what start returns: the server and the two bound subscribers.
type startup struct {
	server        *http.Server
	served        <-chan error
	prov, members *events.MultiSubscriber
}

// start serves handler on ln at once, then binds the provision-events and
// members-cleanup subscribers to the Organization stream, each waiting on w
// while the stream is briefly unavailable (as after a node restart), and
// sets ready only once both are bound. Until then /healthz answers 503: the
// Pod is not Ready, and its liveness probe (a TCP open,
// products/catalyst/chart/templates/org-services/organization.yaml) does not
// restart it (gate check FND-G04). A bind still failing at the bound of w is
// returned, with the server still serving; the caller exits. main_test.go
// holds this order.
func start(ln net.Listener, handler http.Handler, ready *atomic.Bool, natsConn *events.NATSConn, w events.BindWait) (*startup, error) {
	served := make(chan error, 1)
	s := &startup{server: &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}, served: served}
	go func() { served <- s.server.Serve(ln) }()

	// Provision-events consumer drives the tenant state machine when
	// provisioning publishes provision.completed / .failed / .app_ready
	// / .app_removed / .app_failed / .tenant_removed. Listens on the
	// canonical NATS subjects `catalyst.provision.*`.
	var err error
	s.prov, err = events.NewMultiSubscriberWaiting(context.Background(), events.MultiSubscriberConfig{
		NATS:  natsConn,
		Group: "tenant-service",
		EventTypes: []string{
			"provision.completed",
			"provision.failed",
			"provision.app_ready",
			"provision.app_removed",
			"provision.app_failed",
			"provision.tenant_removed",
		},
	}, w)
	if err != nil {
		return s, fmt.Errorf("provision subscriber: %w", err)
	}

	// Members-cleanup consumer — purges member rows as soon as a tenant is
	// soft-deleted so authz checks during the teardown window don't see
	// stale membership. Separate consumer group so offsets don't contend
	// with the provision-events subscriber above. See issue #96.
	s.members, err = events.NewMultiSubscriberWaiting(context.Background(), events.MultiSubscriberConfig{
		NATS:       natsConn,
		Group:      "tenant-members-cleanup",
		EventTypes: []string{"tenant.deleted"},
	}, w)
	if err != nil {
		s.prov.Close()
		return s, fmt.Errorf("members-cleanup subscriber: %w", err)
	}

	ready.Store(true)
	return s, nil
}

// readyz answers 200 "ok" once ready is set and 503 before.
func readyz(ready *atomic.Bool) http.HandlerFunc {
	ok := health.Handler()
	return func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() {
			http.Error(w, "not ready: the Organization stream is not bound yet", http.StatusServiceUnavailable)
			return
		}
		ok(w, r)
	}
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
