package main

import (
	"context"
	"errors"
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

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgpool"
	"github.com/openova-io/openova/core/services/shared/tokenreview"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

func main() {
	if args := os.Args[1:]; len(args) > 0 {
		os.Exit(runCommand(args))
	}

	// Configuration from environment.
	mongoURI, mongoDBName := documentsURI(), documentsName()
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
	// The installation's domain pool: what the storefront offers and what
	// CreateOrg accepts. The provisioning and domain services read the same.
	pool := orgpool.FromEnv()
	// catalyst-api commits the change of a team into the Organization's record;
	// this service identifies itself with its projected ServiceAccount token.
	teamRecord := handlers.TeamRecord{
		URL:       getEnv("CATALYST_API_URL", "http://catalyst-api.catalyst-system.svc.cluster.local:8080"),
		TokenFile: getEnv("CATALYST_API_TOKEN_FILE", "/var/run/secrets/catalyst-api/token"),
	}
	port := getEnv("PORT", "8083")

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

	// The client of MongoDB (FerretDB); it dials when it is used.
	moved := make(chan struct{})
	client, err := mongo.Connect(options.Client().ApplyURI(mongoURI).SetMonitor(store.WhenMoved(func() { close(moved) })))
	if err != nil {
		slog.Error("failed to configure the MongoDB client", "error", err)
		os.Exit(1)
	}
	defer func() {
		if err := client.Disconnect(context.Background()); err != nil {
			slog.Error("failed to disconnect MongoDB", "error", err)
		}
	}()
	slog.Info("document store configured", "uri", mongoURI, "db", mongoDBName)

	// Wire the broker publisher. NATS is the only bus (publish to
	// `catalyst.tenant.<event>` per ADR-0001 §6). Without it
	// NewMultiPublisher refuses to construct a silently-no-op publisher.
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
	producer, err := events.NewMultiPublisher(natsConn)
	if err != nil {
		slog.Error("event bus misconfigured — NATS_URL is not set", "error", err)
		os.Exit(1)
	}
	defer producer.Close()

	// The choice waits for the marker's database, and for the document store only
	// where the documents are in use: after the move the service starts without it.
	inUse, err := store.ChooseStore(context.Background(), client, mongoDBName, producer, organizationsDatabase(), boot.DefaultWait)
	if err != nil {
		slog.Error("the service does not start", "error", err)
		os.Exit(1)
	}
	slog.Info("the store of the organizations is chosen", "store_in_use", inUse.Name())

	catalogClient := catalog.New(catalogURL)

	h := &handlers.Handler{
		Rehearsal:       inUse.Rehearsal(),
		JWTSecret:       jwtSecret,
		Producer:        producer,
		Catalog:         catalogClient,
		Offer:           catalog.NewOffer(billingURL),
		ProvisioningURL: provisioningURL,
		// chart: organization.yaml volume provisioning-token
		ProvisioningTokenFile: getEnv("PROVISIONING_TOKEN_FILE", "/var/run/secrets/openova.io/provisioning/token"),
		BillingURL:            billingURL,
		TeamRecord:            teamRecord,
		Pool:                  pool,
		SignInRealm:           os.Getenv("CATALYST_KC_REALM"),
		// SEC-648: the Sovereign's own name is no Organization's zone.
		SovereignFQDN: getEnv("SOVEREIGN_FQDN", ""),
	}
	consumerHandler, membersCleanup := h.WorkOn(inUse)
	// The internal routes judge their caller with the pod's projected token and
	// the cluster CA (chart: organization.yaml volume kube-api-access). Without
	// the CA the reviewer is nil and the routes answer 401 to every call.
	if api, err := tokenreview.NewInClusterTokenReviewer(handlers.InternalAudience); err != nil {
		slog.Error("no in-cluster token review: every call of /tenant/internal/ answers 401", "error", err)
	} else {
		h.CheckInternalCallersWith(api)
	}
	slog.Info("catalog client configured", "url", catalogURL)
	slog.Info("provisioning URL configured", "url", provisioningURL)
	slog.Info("domain pool configured", "domains", pool)

	// Serve the routes, then bind both subscribers (start).
	slog.Info("starting tenant service", "port", port)
	var ready atomic.Bool
	s, err := start(gate, routes(h, jwtSecret, endedsessions.ForServices(slog.Default()), corsOrigin, &ready), &ready, natsConn, events.DefaultBindWait)
	if err != nil {
		slog.Error("failed to create subscriber", "error", err)
		os.Exit(1)
	}
	defer s.prov.Close()
	defer s.members.Close()

	go func() {
		if err := consumerHandler.Start(context.Background(), s.prov); err != nil {
			slog.Error("provision consumer stopped", "error", err)
		}
	}()
	slog.Info("tenant provision-events consumer started",
		"nats_subjects", []string{
			"catalyst.provision.completed",
			"catalyst.provision.failed",
			"catalyst.provision.org_create_failed",
			"catalyst.provision.app_ready",
			"catalyst.provision.app_removed",
			"catalyst.provision.app_failed",
			"catalyst.provision.tenant_removed",
			"catalyst.provision.tenant_failed",
			"catalyst.provision.order_ended",
		},
		"nats_enabled", natsConn != nil,
		"group", "tenant-service")

	go func() {
		if err := membersCleanup.Start(context.Background(), s.members); err != nil {
			slog.Error("tenant members-cleanup consumer stopped", "error", err)
		}
	}()
	slog.Info("tenant members-cleanup consumer started",
		"nats_subject", "catalyst.tenant.deleted",
		"nats_enabled", natsConn != nil,
		"group", "tenant-members-cleanup")

	go inUse.SendEvents(context.Background(), natsConn)
	go takePartInErasures(context.Background(), natsConn, &handlers.ErasureRequestConsumer{
		Store: inUse.Organizations(nil), Record: teamRecord, Publisher: natsConn, Source: eventSource(h.SovereignFQDN),
	})
	s.beside(inUse.Rehearsal().Run)

	if err := untilMoved(srv, served, moved); err != nil {
		slog.Error("the service ends", "error", err)
		os.Exit(1)
	}
}

// redeliverFor is how long the broker offers an event again that this service
// does not take. An image older than the move of the Organizations refuses
// their events once the records lie in the tables, and it can return at any
// time; the events must outlast it (docs/adr/0049, "The move of existing
// records"). The broker itself keeps an event for 14 days.
const redeliverFor = 72 * time.Hour

// routes is the service's handler: /healthz, the tenant routes and the
// Organization routes, in the global middleware chain.
func routes(h *handlers.Handler, jwtSecret []byte, ended *endedsessions.Record, corsOrigin string, ready *atomic.Bool) http.Handler {
	mux := http.NewServeMux()

	// Health check — no middleware. The readiness probe reads it: 503
	// until both subscribers are bound to the Organization stream (start).
	// The liveness probe only opens the port, so a Pod that waits for the
	// stream is not Ready and is not restarted (gate check FND-G04).
	mux.HandleFunc("GET /healthz", readyz(ready))

	// Tenant routes — JWT middleware applied to all except slug check.
	tenantRoutes := h.Routes()
	jwtMiddleware := middleware.JWTAuth(jwtSecret, ended)

	mux.Handle("/tenant/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Slug check is public — no JWT required.
		// /tenant/internal/* is service-to-service (#105 / #1018): the
		// route was registered with that intent in routes.go but the
		// JWT bypass here was never wired, so billing's
		// dispatchOrderPlaced lookupTenantSubdomain got a 401 and
		// shipped an empty subdomain into order.placed, which
		// provisioning then rejected as "invalid subdomain". The
		// gateway answers 404 to /api/<service>/internal/* (gateway
		// notServed), so a caller from outside does not reach these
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
	// Service to service, no session; the gateway forwards no such path, and
	// the route admits only billing (handlers/internal_caller.go).
	mux.Handle("GET /internal/users/", tenantRoutes)

	// The canonical Organization routes (docs/contracts/C9-mutating-routes.yaml),
	// which the per-Organization console calls through the gateway's
	// /api/organizations. No path below them is public: all behind the JWT.
	organizationRoutes := jwtMiddleware(tenantRoutes)
	mux.Handle("/organizations", organizationRoutes)
	mux.Handle("/organizations/", organizationRoutes)

	// Apply global middleware chain.
	return middleware.Chain(
		mux,
		middleware.Recovery,
		middleware.Logger,
		middleware.RequestID,
		middleware.CORS(corsOrigin),
	)
}

// startup is what start returns: the two bound subscribers.
type startup struct {
	prov, members *events.MultiSubscriber
}

// beside runs what the service does not wait for: the move of its records is
// rehearsed once it is ready, and it works on its store whatever becomes of the
// rehearsal.
func (*startup) beside(run func(context.Context)) { go run(context.Background()) }

// lastAnswers is how long the requests under way have when the service ends
// because the Organizations have moved.
const lastAnswers = 10 * time.Second

var errMovedAway = errors.New("the Organizations have moved into their own database while this process worked on the documents: " +
	"it takes no more requests, and its next start works on the new store")

// untilMoved returns when the server ends, or when a write of this process was
// refused because the Organizations have moved: it chose its store before that,
// and every later change would be refused as well.
func untilMoved(srv *http.Server, served <-chan error, moved <-chan struct{}) error {
	select {
	case err := <-served:
		return err
	case <-moved:
		ctx, cancel := context.WithTimeout(context.Background(), lastAnswers)
		defer cancel()
		_ = srv.Shutdown(ctx)
		return errMovedAway
	}
}

// start gives gate its handler at once, then binds the provision-events and
// members-cleanup subscribers to the Organization stream, each waiting on w
// while the stream is briefly unavailable (as after a node restart), and
// sets ready only once both are bound. Until then /healthz answers 503: the
// Pod is not Ready, and its liveness probe (a TCP open,
// products/catalyst/chart/templates/org-services/organization.yaml) does not
// restart it (gate check FND-G04). A bind still failing at the bound of w is
// returned, with the server still serving; the caller exits. main_test.go
// holds this order.
func start(gate *boot.Gate, handler http.Handler, ready *atomic.Bool, natsConn *events.NATSConn, w events.BindWait) (*startup, error) {
	gate.Handle(handler)
	s := &startup{}

	// Provision-events consumer drives the tenant state machine when
	// provisioning publishes provision.completed / .failed / .org_create_failed
	// / .app_ready / .app_removed / .app_failed / .tenant_removed
	// / .tenant_failed. Listens on the
	// canonical NATS subjects `catalyst.provision.*`.
	var err error
	s.prov, err = events.NewMultiSubscriberWaiting(context.Background(), events.MultiSubscriberConfig{
		NATS:  natsConn,
		Group: "tenant-service",
		EventTypes: []string{
			"provision.completed",
			"provision.failed",
			"provision.org_create_failed",
			"provision.app_ready",
			"provision.app_removed",
			"provision.app_failed",
			"provision.tenant_removed",
			"provision.tenant_failed",
			"provision.order_ended",
		},
		RedeliverFor: redeliverFor,
	}, w)
	if err != nil {
		return s, fmt.Errorf("provision subscriber: %w", err)
	}

	// Members-cleanup consumer — purges member rows as soon as the Organization
	// controller reports the deletion. Separate consumer group so offsets don't contend
	// with the provision-events subscriber above. See issue #96.
	s.members, err = events.NewMultiSubscriberWaiting(context.Background(), events.MultiSubscriberConfig{
		NATS:         natsConn,
		Group:        "tenant-members-cleanup",
		EventTypes:   []string{"tenant.deleted"},
		RedeliverFor: redeliverFor,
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
