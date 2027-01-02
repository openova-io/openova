package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/domain/handlers"
	"github.com/openova-io/openova/core/services/domain/store"
	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgpool"
	"github.com/openova-io/openova/core/services/shared/orgroutes"
	"github.com/openova-io/openova/core/services/shared/outbox"
)

func main() {
	// Configuration from environment.
	mongoURI := getEnv("MONGODB_URI", "mongodb://ferretdb:27017")
	mongoDBName := getEnv("MONGODB_DB", "domains")
	// NATS_URL — canonical JetStream bus per ADR-0001 §6. On Sovereigns
	// wired to nats-jetstream.nats-system.svc.cluster.local:4222.
	natsURL := getEnv("NATS_URL", "")
	jwtSecret := []byte(getEnv("JWT_SECRET", ""))
	corsOrigin := getEnv("CORS_ORIGIN", "*")
	port := getEnv("PORT", "8086")
	cnameTarget := getEnv("CNAME_TARGET", "openova.io")
	tenantURL := getEnv("TENANT_URL", orgroutes.DefaultURL)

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
	client, err := mongo.Connect(options.Client().ApplyURI(mongoURI))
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

	// Wire NATS, the only event bus. Without NATS_URL the service exits.
	if natsURL == "" {
		slog.Error("event bus misconfigured — NATS_URL is not set")
		os.Exit(1)
	}
	natsConn, err := events.ConnectNATSWaiting(context.Background(), natsURL, boot.DefaultWait)
	if err != nil {
		slog.Error("failed to connect to NATS", "url", natsURL, "error", err)
		os.Exit(1)
	}
	defer natsConn.Close()
	slog.Info("connected to NATS JetStream", "url", natsURL)

	// Initialize store and handler.
	domainStore := store.New(client, mongoDBName)
	h := &handlers.Handler{
		Store:       domainStore,
		CNAMETarget: cnameTarget,
		// The domains a free subdomain can be registered under.
		Pool:      orgpool.FromEnv(),
		TenantURL: tenantURL,
	}

	// The outbox relay sends the event of every registered domain on the bus,
	// and sends it later when the bus is away.
	go (&outbox.Relay{
		Store:     domainStore,
		Publisher: natsConn,
		Source:    "domain-service",
	}).Run(context.Background())

	// Start the tenant-events consumer so tenant.deleted cascades remove
	// domain records (subdomains + BYOD). See issue #95. Listens on the
	// NATS subject `catalyst.tenant.deleted`.
	tenantSubscriber, err := events.NewMultiSubscriberWaiting(context.Background(), events.MultiSubscriberConfig{
		NATS:       natsConn,
		Group:      "domain-tenant-events",
		EventTypes: []string{"tenant.deleted"},
	}, boot.DefaultWait)
	if err != nil {
		slog.Error("failed to create tenant-events subscriber", "error", err)
		os.Exit(1)
	}
	defer tenantSubscriber.Close()
	domainTenantHandler := &handlers.TenantConsumer{Store: domainStore}
	go func() {
		if err := domainTenantHandler.Start(context.Background(), tenantSubscriber); err != nil {
			slog.Error("domain tenant-events consumer stopped", "error", err)
		}
	}()
	slog.Info("domain tenant-events consumer started",
		"nats_subject", "catalyst.tenant.deleted",
		"group", "domain-tenant-events")

	// Build the main mux.
	mux := http.NewServeMux()

	// Health check — no middleware.
	mux.HandleFunc("GET /healthz", health.Handler())

	// Domain routes — the gateway already validates the JWT, but we parse it
	// again here so handlers can read the caller's identity (user_id, role)
	// for tenant-membership authorization (issue #79). The availability check
	// endpoint is public so the console can query it pre-login.
	domainRoutes := h.Routes()
	jwtMiddleware := middleware.JWTAuth(jwtSecret, endedsessions.ForServices(slog.Default()))
	mux.Handle("/domain/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/domain/check/") {
			domainRoutes.ServeHTTP(w, r)
			return
		}
		jwtMiddleware(domainRoutes).ServeHTTP(w, r)
	}))

	// Apply global middleware chain.
	handler := middleware.Chain(
		mux,
		middleware.Recovery,
		middleware.Logger,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
	)

	slog.Info("starting domain service", "port", port)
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
