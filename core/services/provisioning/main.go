package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/provisioning/handlers"
	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgpool"
	"github.com/openova-io/openova/core/services/shared/orgroutes"
	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

func main() {
	// Configuration from environment.
	mongoURI := getEnv("MONGODB_URI", "mongodb://ferretdb:27017")
	mongoDBName := getEnv("MONGODB_DB", "provisioning")
	// NATS_URL — canonical JetStream bus per ADR-0001 §6. On Sovereigns
	// this is wired to nats-jetstream.nats-system.svc.cluster.local:4222
	// by the chart. NATS is the only event bus: without NATS_URL the
	// service refuses to start (silent no-op was the convergence-
	// blocking failure mode before PR #1627).
	natsURL := getEnv("NATS_URL", "")
	jwtSecret := []byte(getEnv("JWT_SECRET", ""))
	corsOrigin := getEnv("CORS_ORIGIN", "*")
	port := getEnv("PORT", "8084")
	sovereignFQDN := getEnv("SOVEREIGN_FQDN", "")
	catalogURL := getEnv("CATALOG_URL", "http://catalog.org-services.svc.cluster.local:8082")
	// catalyst-api, which creates the Organization of a tenant.created
	// (CTL-205): its address and the ServiceAccount token this service
	// presents to it.
	catalystAPIURL := getEnv("CATALYST_API_URL", handlers.DefaultCatalystAPIURL)
	catalystAPITokenFile := getEnv("CATALYST_API_TOKEN_FILE", handlers.DefaultServiceAccountIdentityFile)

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

	// Connect to MongoDB (FerretDB).
	// The outbox looks at what waits when the store or the broker is back.
	wake := handlers.NewWake()
	client, err := mongo.Connect(options.Client().ApplyURI(mongoURI).SetServerMonitor(store.WhenBack(wake.Notice)))
	if err != nil {
		slog.Error("failed to connect to MongoDB", "error", err)
		os.Exit(1)
	}
	if _, err := boot.Until(context.Background(), boot.DefaultWait, "MongoDB", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, client.Ping(ctx, nil)
	}); err != nil {
		slog.Error("failed to ping MongoDB", "error", err)
		os.Exit(1)
	}
	defer func() {
		if err := client.Disconnect(context.Background()); err != nil {
			slog.Error("failed to disconnect MongoDB", "error", err)
		}
	}()
	slog.Info("connected to FerretDB", "uri", mongoURI, "db", mongoDBName)

	// Wire the broker publisher + subscriber up front so the goroutines
	// below all use the same NATS connection. ADR-0001 §6 makes NATS
	// the convergence bus, and it is the only transport: without it both
	// MultiPublisher and MultiSubscriber refuse to construct (silent
	// no-op was the convergence-blocking bug this binary's wiring exists
	// to prevent).
	var natsConn *events.NATSConn
	if natsURL != "" {
		nc, err := events.ConnectNATSWaiting(context.Background(), natsURL, boot.DefaultWait)
		if err != nil {
			slog.Error("failed to connect to NATS", "url", natsURL, "error", err)
			os.Exit(1)
		}
		natsConn = nc
		natsConn.OnReconnect(wake.Notice)
		slog.Info("connected to NATS JetStream", "url", natsURL)
	}
	publisher, err := events.NewMultiPublisher(natsConn)
	if err != nil {
		slog.Error("event bus misconfigured — NATS_URL is not set", "error", err)
		os.Exit(1)
	}
	defer publisher.Close()

	// Initialize the store and the handler.
	provisionStore := store.New(client, mongoDBName)

	// Ensure the unique IdempotencyKey index backing the job-dedup guarantee
	// (issue #71). Index creation is idempotent; we fail-loud on unexpected
	// errors so the process doesn't silently start without dedup protection.
	idxCtx, idxCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := provisionStore.EnsureJobIndexes(idxCtx); err != nil {
		idxCancel()
		slog.Error("failed to create job indexes", "error", err)
		os.Exit(1)
	}
	// Ensure the unique index on the key of a launch (store.LaunchKeyOf), backing
	// the provision-dedup guarantee (#3744) so a credit-covered checkout that
	// fires the create entrypoint twice (event + HTTP) can't race itself into a
	// failed tenant via two workflows.
	if err := provisionStore.EnsureProvisionIndexes(idxCtx); err != nil {
		idxCancel()
		slog.Error("failed to create provision indexes", "error", err)
		os.Exit(1)
	}
	if err := provisionStore.EnsureOutboxIndexes(idxCtx); err != nil {
		idxCancel()
		slog.Error("failed to create the outbox index", "error", err)
		os.Exit(1)
	}
	idxCancel()
	slog.Info("provisioning job, provision and outbox indexes ensured")

	h := &handlers.Handler{
		Store:         provisionStore,
		Producer:      publisher,
		Wake:          wake,
		CatalogURL:    catalogURL,
		SovereignFQDN: sovereignFQDN,
		// The domains an Organization's address can be made in.
		Pool:            orgpool.FromEnv(),
		OrganizationAPI: &handlers.OrganizationAPI{URL: catalystAPIURL, TokenFile: catalystAPITokenFile},
		// The tenant service says who may change an Organization (caller.go).
		TenantURL:  getEnv("TENANT_URL", orgroutes.DefaultURL),
		BillingURL: getEnv("BILLING_URL", handlers.DefaultBillingURL),
	}
	// The internal route judges its caller with the pod's own token and the
	// cluster CA. Without the CA it answers 401 to every call.
	if api, err := tokenreview.NewInClusterTokenReviewer(handlers.InternalAudience); err != nil {
		slog.Error("no in-cluster token review: every call of /provisioning/internal/ answers 401", "error", err)
	} else {
		h.InternalReviewer = api
	}
	slog.Info("catalyst-api client wired (CTL-205)", "url", catalystAPIURL, "token_file", catalystAPITokenFile)

	// Start event consumer in a background goroutine. The subscriber
	// reads from NATS. Event types map to canonical NATS subjects
	// `catalyst.tenant.created`, `catalyst.tenant.deleted`,
	// `catalyst.tenant.order_applied`,
	// `catalyst.tenant.app_install_requested`,
	// `catalyst.tenant.app_uninstall_requested`, and
	// `catalyst.billing.order.placed` per ADR-0001 §6.
	subscriber, err := events.NewMultiSubscriberWaiting(context.Background(), events.MultiSubscriberConfig{
		NATS:  natsConn,
		Group: "provisioning",
		EventTypes: []string{
			"tenant.created",
			"tenant.deleted",
			"tenant.order_applied",
			"tenant.app_install_requested",
			"tenant.app_uninstall_requested",
			"order.placed",
		},
		// A day-2 change catalyst-api answers transiently is redelivered
		// until Day2GiveUpAfter has passed (runDay2Job).
		RedeliverFor: handlers.Day2GiveUpAfter,
	}, boot.DefaultWait)
	if err != nil {
		slog.Error("failed to create event subscriber", "error", err)
		os.Exit(1)
	}
	defer subscriber.Close()

	consumerCtx, consumerCancel := context.WithCancel(context.Background())
	defer consumerCancel()
	// The events an earlier process left, and those the broker refused: sent
	// at once, and again when the broker or the store is back.
	go h.RunOutbox(consumerCtx)
	go func() {
		if err := h.StartConsumer(consumerCtx, subscriber); err != nil {
			slog.Error("event consumer stopped", "error", err)
		}
	}()
	slog.Info("event consumer started",
		"nats_subjects", []string{
			"catalyst.tenant.created",
			"catalyst.tenant.deleted",
			"catalyst.tenant.order_applied",
			"catalyst.tenant.app_install_requested",
			"catalyst.tenant.app_uninstall_requested",
			"catalyst.billing.order.placed",
		},
		"nats_enabled", natsConn != nil,
		"group", "provisioning",
	)

	// A day-2 change is one idempotent call to catalyst-api and then a wait in
	// this process; the wait of a process that ended is taken over here.
	go h.ResumeDay2Jobs(consumerCtx)

	// No reconciler polls the cluster any more. The provision steps are the
	// workflow's own record (runProvisioningWorkflow); a step stranded by a Pod
	// roll is recovered by the stale-provision reap of the next order
	// (dedupProvisionCreate).

	// Build the main mux.
	mux := http.NewServeMux()

	// Health check — no middleware.
	mux.HandleFunc("GET /healthz", health.Handler())

	// The age of the oldest event that has not left, for the collector. The
	// gateway passes on paths below /provisioning/ alone.
	mux.HandleFunc("GET /metrics", h.Metrics)

	// Provisioning routes: the admin, start and day-2 change endpoints and the
	// reads of one Organization require a JWT and a session that has not
	// ended (handlers.Serve).
	mux.Handle("/provisioning/", handlers.Serve(h.Routes(), jwtSecret, endedsessions.ForServices(slog.Default())))

	// Apply global middleware chain.
	handler := middleware.Chain(
		mux,
		middleware.Recovery,
		middleware.Logger,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
	)

	slog.Info("starting provisioning service", "port", port)
	gate.Handle(handler)
	if err := <-served; err != nil {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
