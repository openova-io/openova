// Package main is the model meter, model-meter: a reverse proxy between the model gateway and
// the model back ends that publishes one usage event, catalyst.usage.recorded.v1, per answered
// request. It takes the identity of a request from the headers the gateway sets and from no
// other header, and it publishes quantities, never a price (docs/contracts/model-contract.md).
//
// Subcommands:
//
//	serve    the proxy and its admin listener (the default when no subcommand is given)
//	stub     the scripted back end of the alias conformance-echo, on :8081 (meter/stub.go)
//	upstream-key
//	         stores the virtual key the parent's model gateway issued for this Sovereign in
//	         OpenBao, where the back end upstream reads it (upstream_key.go, AIP-321)
//	version  prints the version of the binary
//
// Configuration of serve (environment):
//
//	LISTEN_ADDR      proxy listener, default ":8080"
//	ADMIN_ADDR       admin listener (/healthz, /readyz, /metrics, /internal/events/{requestId}),
//	                 default ":9090"
//	BACKENDS         required: JSON object from a Host header name to
//	                 {"backend": "<name>", "url": "<base URL>"}; an entry may add
//	                 "credentialFile": "<absolute path>" with an https URL: the meter then
//	                 sends that file's credential to the back end (rule 8 of meter/meter.go)
//	NATS_URL         bus, default "nats://nats-jetstream.nats-system.svc.cluster.local:4222"
//	SPOOL_DIR        spool directory, default "/var/lib/model-meter/spool"
//	EVENT_SOURCE     required: model-gateway/<sovereign-fqdn>/<region-id>
//	PUBLISH_TIMEOUT  JetStream publish time-out before an event is spooled, default "5s"
//
// The meter does not create the stream CATALYST_ORG: the chart bp-nats-jetstream declares it.
// When the bus cannot be reached at start, every event is spooled.
// serve lists the Organization objects (rule 7 of meter/meter.go) with the token of its
// ServiceAccount before it opens a listener; it exits with 1 when no list succeeds within a
// minute.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/openova-io/openova/core/services/model-meter/meter"
	"github.com/openova-io/openova/core/services/shared/events"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// version is set by the build: -ldflags "-X main.version=<version>".
var version = "dev"

// stubAddr is the listen address of the subcommand stub.
var stubAddr = meter.StubAddr

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run runs one subcommand and returns the exit code.
func run(args []string, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "serve":
		return serve()
	case "stub":
		return stub(stubAddr, stopSignals())
	case "upstream-key":
		return upstreamKeyCmd(stderr)
	case "version":
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	}
	_, _ = fmt.Fprintf(stderr, "model-meter: unknown subcommand %q; use serve, stub, upstream-key or version\n", cmd)
	return 2
}

func serve() int {
	listenAddr := getEnv("LISTEN_ADDR", ":8080")
	adminAddr := getEnv("ADMIN_ADDR", ":9090")
	natsURL := getEnv("NATS_URL", "nats://nats-jetstream.nats-system.svc.cluster.local:4222")
	spoolDir := getEnv("SPOOL_DIR", "/var/lib/model-meter/spool")
	source := os.Getenv("EVENT_SOURCE")
	if source == "" {
		slog.Error("EVENT_SOURCE is required")
		return 1
	}
	backends, err := meter.ParseBackends(os.Getenv("BACKENDS"))
	if err != nil {
		slog.Error("BACKENDS is required and must be valid", "error", err)
		return 1
	}
	publishTimeout, err := time.ParseDuration(getEnv("PUBLISH_TIMEOUT", "5s"))
	if err != nil || publishTimeout <= 0 {
		slog.Error("PUBLISH_TIMEOUT must be a positive duration", "value", os.Getenv("PUBLISH_TIMEOUT"))
		return 1
	}
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		slog.Error("failed to create the spool directory", "dir", spoolDir, "error", err)
		return 1
	}

	publisher := &meter.SpoolPublisher{Source: source, PublishTimeout: publishTimeout, SpoolDir: spoolDir}
	natsConn, err := events.ConnectNATS(natsURL)
	if err != nil {
		// The meter comes up without the bus; events spool to disk.
		slog.Warn("NATS unavailable at start, usage events will be spooled", "url", natsURL, "error", err)
	} else {
		publisher.Bus = natsConn
		defer natsConn.Close()
	}

	drainCtx, cancelDrain := context.WithCancel(context.Background())
	defer cancelDrain()
	go publisher.DrainSpoolLoop(drainCtx, 30*time.Second)

	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	orgs, err := watchOrganizations(watchCtx)
	if err != nil {
		slog.Error("the Organization objects cannot be watched", "error", err)
		return 1
	}
	handler, err := meter.NewHandler(meter.Config{Backends: backends, Publisher: publisher, Source: source, Orgs: orgs})
	if err != nil {
		slog.Error("invalid configuration", "error", err)
		return 1
	}

	server := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// Model requests can be slow.
		ReadTimeout:  300 * time.Second,
		WriteTimeout: 300 * time.Second,
		IdleTimeout:  120 * time.Second,
	}
	admin := &http.Server{Addr: adminAddr, Handler: meter.NewAdmin(handler, publisher), ReadHeaderTimeout: 10 * time.Second}
	failed := make(chan struct{}, 2)
	for _, s := range []*http.Server{server, admin} {
		go func() {
			if listen(s) != 0 {
				failed <- struct{}{}
			}
		}()
	}
	slog.Info("model meter listening", "addr", listenAddr, "admin_addr", adminAddr, "backends", len(backends), "nats_url", natsURL)

	// On SIGTERM, drain the spool one last time so that events of the last 30 seconds are not
	// left behind.
	select {
	case <-stopSignals():
	case <-failed:
		return 1
	}
	slog.Info("shutdown signal received, draining the spool one last time")
	cancelDrain()
	drainOnce, cancelOnce := context.WithTimeout(context.Background(), 10*time.Second)
	publisher.DrainSpoolOnce(drainOnce)
	cancelOnce()

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelShutdown()
	for _, s := range []*http.Server{server, admin} {
		if err := s.Shutdown(shutdownCtx); err != nil {
			slog.Error("shutdown", "addr", s.Addr, "error", err)
		}
	}
	return 0
}

// watchOrganizations watches the Organization objects with the in-cluster credential of the Pod.
func watchOrganizations(ctx context.Context) (meter.Organizations, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return meter.WatchOrganizations(ctx, client, time.Minute)
}

// stub serves the scripted back end on addr until a signal arrives on stop. It returns 1 when
// the listener cannot be opened or fails.
func stub(addr string, stop <-chan os.Signal) int {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		slog.Error("the stub cannot listen", "addr", addr, "error", err)
		return 1
	}
	return serveStub(ln, stop)
}

func serveStub(ln net.Listener, stop <-chan os.Signal) int {
	s := &http.Server{Handler: meter.NewStub(), ReadHeaderTimeout: 10 * time.Second}
	failed := make(chan error, 1)
	go func() {
		if err := s.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}()
	slog.Info("model stub listening", "addr", ln.Addr().String())
	select {
	case <-stop:
	case err := <-failed:
		slog.Error("server error", "addr", ln.Addr().String(), "error", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		slog.Error("shutdown", "addr", ln.Addr().String(), "error", err)
	}
	return 0
}

// stopSignals returns a channel that receives SIGINT and SIGTERM.
func stopSignals() <-chan os.Signal {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	return ch
}

// listen serves s until it is shut down. It returns 1 when the listener fails.
func listen(s *http.Server) int {
	if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server error", "addr", s.Addr, "error", err)
		return 1
	}
	return 0
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
