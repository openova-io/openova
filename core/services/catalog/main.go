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

	"github.com/openova-io/openova/core/services/catalog/handlers"
	"github.com/openova-io/openova/core/services/catalog/store"
	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

func main() {
	// Configuration from environment.
	mongoURI := getEnv("MONGODB_URI", "mongodb://ferretdb:27017")
	mongoDBName := getEnv("MONGODB_DB", "catalog")
	jwtSecret := []byte(getEnv("JWT_SECRET", ""))
	corsOrigin := getEnv("CORS_ORIGIN", "*")
	port := getEnv("PORT", "8082")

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

	// Initialize store and handler.
	catalogStore := store.New(client, mongoDBName)
	h := &handlers.Handler{
		Store: catalogStore,
	}

	// Seed default data if the database is empty.
	h.SeedIfEmpty(context.Background())

	// Build the main mux.
	mux := http.NewServeMux()

	// Health check — no middleware.
	mux.HandleFunc("GET /healthz", health.Handler())

	// Catalog routes — JWT middleware applied only to admin endpoints.
	catalogRoutes := h.Routes()
	jwtMiddleware := middleware.JWTAuth(jwtSecret, endedsessions.ForServices(slog.Default()))

	mux.Handle("/catalog/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/catalog/admin/") {
			jwtMiddleware(catalogRoutes).ServeHTTP(w, r)
			return
		}
		catalogRoutes.ServeHTTP(w, r)
	}))

	// Apply global middleware chain.
	handler := middleware.Chain(
		mux,
		middleware.Recovery,
		middleware.Logger,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
	)

	slog.Info("starting catalog service", "port", port)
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
