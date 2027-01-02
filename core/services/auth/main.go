package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/auth/handlers"
	"github.com/openova-io/openova/core/services/auth/internal/codecarrier"
	"github.com/openova-io/openova/core/services/auth/internal/secretfile"
	"github.com/openova-io/openova/core/services/auth/store"
	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/shared/db"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/valkey-io/valkey-go"
)

func main() {
	// Configuration from environment.
	databaseURL := getEnv("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/auth?sslmode=disable")
	valkeyAddr := getEnv("VALKEY_ADDR", "localhost:6379")
	// Cross-ns bp-valkey deployments require auth (bitnami default).
	// Issue #863: empty username + password keep contabo-mkt's auth-less
	// in-namespace Valkey working unchanged.
	valkeyUsername := getEnv("VALKEY_USERNAME", "")
	valkeyPassword := getEnv("VALKEY_PASSWORD", "")
	jwtSecret := []byte(getEnv("JWT_SECRET", ""))
	jwtRefreshSecret, err := readRefreshSecret()
	if err != nil {
		slog.Error("the refresh-token signing secret is not readable", "error", err)
		os.Exit(1)
	}
	googleClientID := getEnv("GOOGLE_CLIENT_ID", "")
	googleClientSecret := getEnv("GOOGLE_CLIENT_SECRET", "")
	baseURL := getEnv("BASE_URL", "http://localhost:8081")
	corsOrigin := getEnv("CORS_ORIGIN", "*")
	port := getEnv("PORT", "8081")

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

	// Connect to PostgreSQL.
	pgDB, err := db.ConnectPostgresWaiting(context.Background(), databaseURL, boot.DefaultWait)
	if err != nil {
		slog.Error("failed to connect to PostgreSQL", "error", err)
		os.Exit(1)
	}
	defer pgDB.Close()
	slog.Info("connected to PostgreSQL")

	// Connect to Valkey. Use the auth-aware constructor when a password
	// is configured; otherwise fall through to the no-auth path so
	// existing deployments without `requirepass` keep working.
	valkeyClient, err := boot.Until(context.Background(), boot.DefaultWait, "Valkey", func(context.Context) (valkey.Client, error) {
		if valkeyPassword != "" {
			return db.ConnectValkeyWithAuth(valkeyAddr, valkeyUsername, valkeyPassword)
		}
		return db.ConnectValkey(valkeyAddr)
	})
	if err != nil {
		slog.Error("failed to connect to Valkey", "error", err)
		os.Exit(1)
	}
	defer valkeyClient.Close()
	slog.Info("connected to Valkey")

	// Initialize store and handler.
	authStore := store.New(pgDB)

	// Seed superadmin account (only creates if missing).
	adminEmail := getEnv("ADMIN_EMAIL", "admin@openova.io")
	adminPassword := getEnv("ADMIN_PASSWORD", "")
	seedSuperadmin := func(ctx context.Context) {
		if adminPassword == "" {
			return
		}
		if created := authStore.SeedSuperadmin(ctx, adminEmail, "Admin", adminPassword); created {
			slog.Info("superadmin seeded", "email", adminEmail)
		}
	}
	seedSuperadmin(context.Background())

	ended := endedsessions.ForServices(slog.Default())
	h := &handlers.Handler{
		Store:              authStore,
		Valkey:             valkeyClient,
		Ended:              ended,
		JWTSecret:          jwtSecret,
		JWTRefreshSecret:   jwtRefreshSecret,
		GoogleClientID:     googleClientID,
		GoogleClientSecret: googleClientSecret,
		BaseURL:            baseURL,
		CodeCarrier:        codecarrier.FromEnv(),
	}

	// This service's part in the erasure of a person. The superadmin of the
	// configuration is there again at once, as after a start.
	if url := getEnv("NATS_URL", ""); url != "" {
		b := &bus{url: url}
		defer b.Close()
		go takePartInErasures(context.Background(), b, eventSource(getEnv("SOVEREIGN_FQDN", "")), authStore,
			&handlers.ErasureRequestConsumer{Store: authStore, Ended: ended, Afterwards: seedSuperadmin})
	} else {
		slog.Warn("NATS_URL is empty: this service takes no part in the erasure of a person")
	}

	// Build the main mux.
	mux := http.NewServeMux()

	// Health check — no middleware.
	mux.HandleFunc("GET /healthz", health.Handler())

	// Auth routes — JWT middleware applied only to /auth/me.
	authRoutes := h.Routes()
	jwtMiddleware := middleware.JWTAuth(jwtSecret, ended)

	// Endpoints that identify "the current user" from the Bearer token need
	// JWT middleware. Everything else (login, verify, refresh, etc.) runs
	// without it — they authenticate via their own request body.
	needsAuth := func(r *http.Request) bool {
		if r.Method == http.MethodGet && r.URL.Path == "/auth/me" {
			return true
		}
		if r.Method == http.MethodPost && r.URL.Path == "/auth/logout-all" {
			return true
		}
		// PAT issuance (Wave 1b) requires a valid session token. The
		// handler in handlers/pat.go reads the bearer's `sub` claim to
		// scope the issued PAT to the right user.
		if r.Method == http.MethodPost && r.URL.Path == "/auth/pat" {
			return true
		}
		// Admin/service endpoints under /auth/admin/ read role from JWT
		// claims and enforce superadmin — must be authenticated.
		if strings.HasPrefix(r.URL.Path, "/auth/admin/") {
			return true
		}
		return false
	}
	mux.Handle("/auth/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if needsAuth(r) {
			jwtMiddleware(authRoutes).ServeHTTP(w, r)
			return
		}
		authRoutes.ServeHTTP(w, r)
	}))

	// Apply global middleware chain.
	handler := middleware.Chain(
		mux,
		middleware.Recovery,
		middleware.Logger,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
	)

	slog.Info("starting auth service", "port", port)
	gate.Handle(handler)
	if err := <-served; err != nil {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
}

// refreshSigningFile is the file of the refresh-token signing secret: the objectName
// of SecretProviderClass auth in products/catalyst/chart/templates/org-services/auth.yaml.
// The birth Job of platform/secrets-lib writes the value into OpenBao once and the
// Secrets Store CSI driver mounts it; no environment variable carries it (SEC-212).
// No handler signs with Handler.JWTRefreshSecret today: a refresh token is a random
// value stored as its SHA-256 hash (handlers.issueTokens), so a new value of this
// secret ends no session.
const refreshSigningFile = "jwt-refresh-secret"

// readRefreshSecret reads the refresh-token signing secret from its mounted file.
func readRefreshSecret() ([]byte, error) {
	v, err := secretfile.Read(refreshSigningFile)
	if err != nil {
		return nil, err
	}
	return []byte(v), nil
}

// eventSource is the source of this service's events: its name, with the name
// of the Sovereign when it has one.
func eventSource(sovereignFQDN string) string {
	if fqdn := strings.TrimSpace(sovereignFQDN); fqdn != "" {
		return "auth/" + fqdn
	}
	return "auth"
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
