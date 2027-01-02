package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/valkey-io/valkey-go"

	"github.com/openova-io/openova/core/services/notification/handlers"
	"github.com/openova-io/openova/core/services/notification/internal/quota"
	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/shared/db"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/mailsettings"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgroutes"
)

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// valkeyPassword is the Valkey password in the mounted file named by file, or
// none when no file is named (Valkey without a password).
func valkeyPassword(file string) (string, error) {
	if file == "" {
		return "", nil
	}
	raw, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return "", fmt.Errorf("read VALKEY_PASSWORD_FILE: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

func main() {
	port := getEnv("PORT", "8087")
	corsOrigin := getEnv("CORS_ORIGIN", "*")
	smtpHost := getEnv("SMTP_HOST", "stalwart.stalwart.svc.cluster.local")
	smtpPort := getEnv("SMTP_PORT", "25")
	smtpFrom := getEnv("SMTP_FROM", "noreply@openova.io")
	jwtSecret := getEnv("JWT_SECRET", "")
	// NATS_URL — canonical JetStream bus per ADR-0001 §6. On Sovereigns
	// wired to nats-jetstream.nats-system.svc.cluster.local:4222.
	natsURL := getEnv("NATS_URL", "")
	tenantURL := getEnv("TENANT_URL", orgroutes.DefaultURL)
	authURL := getEnv("AUTH_URL", "http://auth.org-services.svc.cluster.local:8081")
	// TBD-A67 issue #1990: the per-Sovereign parent zone (e.g.
	// "omani.homes") drives WorkspaceURL rendering. Same env name the
	// pool of the other services uses (core/services/shared/orgpool) so the
	// Sovereign operator wires it once via bootstrap-kit slot 13 and
	// every back-end service reads the same value. Empty disables the
	// URL field rather than fall back to a hardcoded domain — the old
	// `.openova.io` fallback leaked the platform marketing host into
	// tenant onboarding emails on every non-openova.io Sovereign.
	parentZone := getEnv("TENANT_PARENT_DOMAIN", "")

	mailer := handlers.NewMailer(smtpHost, smtpPort, smtpFrom)
	mailer.SettingsDir = os.Getenv(mailsettings.DirEnv)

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

	// Wire NATS, the only event bus. Without NATS_URL the
	// MultiSubscriber refuses to construct and the service exits.
	var natsConn *events.NATSConn
	if natsURL != "" {
		nc, err := events.ConnectNATSWaiting(context.Background(), natsURL, boot.DefaultWait)
		if err != nil {
			slog.Error("failed to connect to NATS", "url", natsURL, "error", err)
			os.Exit(1)
		}
		natsConn = nc
		slog.Info("connected to NATS JetStream", "url", natsURL)
	}
	enricher := handlers.NewEnricher(tenantURL, authURL, parentZone, []byte(jwtSecret))

	// The ledger that makes one mail of an event that is delivered twice. It
	// connects in the background: the service starts without Valkey, and the
	// events wait on the bus until Valkey answers. The password is read from
	// its mounted file at each connect, so a changed password needs no restart.
	valkeyAddr := getEnv("VALKEY_ADDR", "localhost:6379")
	ledger := quota.NewValkey(func() (valkey.Client, error) {
		password, err := valkeyPassword(os.Getenv("VALKEY_PASSWORD_FILE"))
		if err != nil {
			return nil, err
		}
		return db.ConnectValkeyWithAuth(valkeyAddr, os.Getenv("VALKEY_USERNAME"), password)
	})
	defer ledger.Close()

	h := &handlers.Handler{
		Mailer:   mailer,
		Enricher: enricher,
		Ledger:   handlers.ValkeyLedger{Script: ledger},
	}

	// Fan in every event type the service reacts to. The MultiSubscriber
	// maps each to its canonical NATS subject (catalyst.<event.Type>).
	eventTypes := []string{
		// user / auth
		"user.login",
		// billing / orders
		"payment.received",
		"order.placed",
		// provisioning day-1 + day-2
		"provision.started",
		"provision.completed",
		"provision.failed",
		"provision.org_create_failed",
		"tenant.app_result.v1",
		// domain
		"domain.registered",
		"domain.verified",
		"domain.removed",
		// member
		"member.invited",
	}
	subscriber, err := events.NewMultiSubscriberWaiting(context.Background(), events.MultiSubscriberConfig{
		NATS:       natsConn,
		Group:      "notification",
		EventTypes: eventTypes,
	}, boot.DefaultWait)
	if err != nil {
		slog.Error("event bus misconfigured — NATS_URL is not set", "error", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		if err := h.StartConsumer(ctx, subscriber); err != nil {
			slog.Error("consumer error", "error", err)
		}
	}()

	// Graceful shutdown
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		cancel()
		subscriber.Close()
		os.Exit(0)
	}()

	// HTTP server
	routes := h.Routes()
	jwtMiddleware := middleware.JWTAuth([]byte(jwtSecret), endedsessions.ForServices(slog.Default()))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", health.Handler())
	mux.Handle("/notification/", jwtMiddleware(routes))

	handler := middleware.Chain(
		mux,
		middleware.Recovery,
		middleware.Logger,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
	)

	slog.Info("starting notification service", "port", port)
	gate.Handle(handler)
	if err := <-served; err != nil {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
}
