package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/provisioning/handlers"
	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/middleware"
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
	// Per-Sovereign org-pool parent zone (e.g. "omani.homes"), the base of
	// the apps pool (handlers.ResolveParentDomain). Per
	// docs/INVIOLABLE-PRINCIPLES.md #4 this is never hardcoded; every
	// Sovereign picks its own pool zone via env.
	tenantParentDomain := getEnv("TENANT_PARENT_DOMAIN", "")
	// catalyst-api, which creates the Organization of a tenant.created
	// (CTL-205): its address and the ServiceAccount token this service
	// presents to it.
	catalystAPIURL := getEnv("CATALYST_API_URL", handlers.DefaultCatalystAPIURL)
	catalystAPITokenFile := getEnv("CATALYST_API_TOKEN_FILE", handlers.DefaultServiceAccountIdentityFile)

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

	// Wire the broker publisher + subscriber up front so the goroutines
	// below all use the same NATS connection. ADR-0001 §6 makes NATS
	// the convergence bus, and it is the only transport: without it both
	// MultiPublisher and MultiSubscriber refuse to construct (silent
	// no-op was the convergence-blocking bug this binary's wiring exists
	// to prevent).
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
	// Ensure the partial unique index on (tenant_id, in-flight status) backing
	// the provision-dedup guarantee (#3744) so a credit-covered checkout that
	// fires the create entrypoint twice (event + HTTP) can't race itself into a
	// failed tenant via two workflows.
	if err := provisionStore.EnsureProvisionIndexes(idxCtx); err != nil {
		idxCancel()
		slog.Error("failed to create provision indexes", "error", err)
		os.Exit(1)
	}
	// Without these indexes the list of the waiting events reads every record.
	if err := provisionStore.EnsureOutgoingIndexes(idxCtx); err != nil {
		idxCancel()
		slog.Error("failed to create the indexes of the outgoing events", "error", err)
		os.Exit(1)
	}
	idxCancel()
	slog.Info("provisioning job + provision indexes ensured")

	h := &handlers.Handler{
		Store:         provisionStore,
		Producer:      publisher,
		CatalogURL:    catalogURL,
		SovereignFQDN: sovereignFQDN,
		// #4421: the EFFECTIVE apps pool (TENANT_PARENT_DOMAIN, defaulting to
		// omani.homes) the tenant.created handler stamps on the Organization.
		AppsParentDomain: handlers.ResolveParentDomain(tenantParentDomain),
		// #4999: served org-pool TLD set (env TENANT_POOL_DOMAINS; nil → the
		// apps pool only, SOV-330) so the tenant.created consumer HONORS the
		// customer's chosen served pool TLD.
		PoolDomains:     handlers.PoolDomainsFromEnv(),
		OrganizationAPI: &handlers.OrganizationAPI{URL: catalystAPIURL, TokenFile: catalystAPITokenFile},
		// The tenant service says who may change an Organization (caller.go).
		TenantURL: getEnv("TENANT_URL", handlers.DefaultTenantURL),
	}
	slog.Info("catalyst-api client wired (CTL-205)", "url", catalystAPIURL, "token_file", catalystAPITokenFile)

	// Start event consumer in a background goroutine. The subscriber
	// reads from NATS. Event types map to canonical NATS subjects
	// `catalyst.tenant.created`, `catalyst.tenant.deleted`,
	// `catalyst.tenant.app_install_requested`,
	// `catalyst.tenant.app_uninstall_requested`, and
	// `catalyst.billing.order.placed` per ADR-0001 §6.
	subscriber, err := events.NewMultiSubscriber(events.MultiSubscriberConfig{
		NATS:  natsConn,
		Group: "provisioning",
		EventTypes: []string{
			"tenant.created",
			"tenant.deleted",
			"tenant.app_install_requested",
			"tenant.app_uninstall_requested",
			"order.placed",
		},
		// The broker brings an event again until this service has stored it or
		// is done with it, for as long as the stream keeps it. The handlers
		// bound their own work (Day2GiveUpAfter).
		RedeliverFor: handlers.RedeliverFor,
	})
	if err != nil {
		slog.Error("failed to create event subscriber", "error", err)
		os.Exit(1)
	}
	defer subscriber.Close()

	consumerCtx, consumerCancel := context.WithCancel(context.Background())
	defer consumerCancel()
	go h.Run(consumerCtx, subscriber)
	slog.Info("event consumer started",
		"nats_subjects", []string{
			"catalyst.tenant.created",
			"catalyst.tenant.deleted",
			"catalyst.tenant.app_install_requested",
			"catalyst.tenant.app_uninstall_requested",
			"catalyst.billing.order.placed",
		},
		"nats_enabled", natsConn != nil,
		"group", "provisioning",
	)

	// No reconciler polls the cluster any more. The provision steps are the
	// workflow's own record (runProvisioningWorkflow); a step stranded by a Pod
	// roll is recovered by the stale-provision reap of the next order
	// (dedupProvisionCreate), and a day-2 change is one idempotent call to
	// catalyst-api, so there is nothing left to re-attempt.

	// Build the main mux.
	mux := http.NewServeMux()

	// Health check — no middleware.
	mux.HandleFunc("GET /healthz", health.Handler())

	// Provisioning routes: the admin, start and day-2 change endpoints require
	// a JWT; status and tenant lookups are public (handlers.Serve).
	mux.Handle("/provisioning/", handlers.Serve(h.Routes(), jwtSecret))

	// Apply global middleware chain.
	handler := middleware.Chain(
		mux,
		middleware.Recovery,
		middleware.Logger,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
	)

	slog.Info("starting provisioning service", "port", port)
	if err := http.ListenAndServe(":"+port, handler); err != nil {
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
