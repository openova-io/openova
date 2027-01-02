// Command alert-relay is the receiver of the webhook of the metric store's Alertmanager: it
// publishes every alert that fires or is resolved as one CloudEvent on the subject
// catalyst.alert.changed.v1 of the bus of its own region (ADR-0035 O8; package relay holds the
// event and the webhook). The Mimir chart runs one replica in the namespace of the metric store
// of every region, behind a ClusterIP Service.
//
// Configuration (environment):
//
//	LISTEN_ADDR      listener of the webhook, /healthz and /readyz, default ":8080"
//	NATS_URL         the bus, default "nats://nats-jetstream.nats-system.svc.cluster.local:4222"
//	SOVEREIGN_FQDN   required: the Sovereign's domain, the middle part of the event source
//	REGION_ID        required: the canonical id of the region, the value its Flux receives as
//	                 SOVEREIGN_REGION_CANONICAL_LABEL; the last part of the event source, and the cluster of
//	                 an alert whose rule sets no label cluster
//	PUBLISH_TIMEOUT  the longest wait for the acknowledgement of one event, default "5s"
//
// The relay creates no stream: the chart bp-nats-jetstream declares CATALYST_ORG. Until the
// bus is connected /readyz answers 503 and every notification gets 503, which the Alertmanager
// sends again. The bus of the kit takes no credential today, so the relay sends none.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/services/alert-relay/relay"
)

// version is set by the build: -ldflags "-X main.version=<version>".
var version = "dev"

// config is the configuration of the relay, read from the environment.
type config struct {
	listenAddr     string
	natsURL        string
	source         string
	region         string
	publishTimeout time.Duration
}

// loadConfig reads the configuration with getenv. It names the first variable that is missing
// or wrong.
func loadConfig(getenv func(string) string) (config, error) {
	get := func(key, fallback string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return fallback
	}
	c := config{
		listenAddr: get("LISTEN_ADDR", ":8080"),
		natsURL:    get("NATS_URL", "nats://nats-jetstream.nats-system.svc.cluster.local:4222"),
		region:     get("REGION_ID", ""),
	}
	fqdn := get("SOVEREIGN_FQDN", "")
	switch {
	case fqdn == "" || strings.Contains(fqdn, "/"):
		return config{}, fmt.Errorf("SOVEREIGN_FQDN is required and holds no slash, got %q", fqdn)
	case c.region == "" || strings.Contains(c.region, "/"):
		return config{}, fmt.Errorf("REGION_ID is required and holds no slash, got %q", c.region)
	}
	c.source = "alert-relay/" + fqdn + "/" + c.region
	timeout, err := time.ParseDuration(get("PUBLISH_TIMEOUT", "5s"))
	if err != nil || timeout <= 0 {
		return config{}, fmt.Errorf("PUBLISH_TIMEOUT must be a positive duration, got %q", getenv("PUBLISH_TIMEOUT"))
	}
	c.publishTimeout = timeout
	return c, nil
}

// jetStreamBus publishes on JetStream and returns after the acknowledgement.
type jetStreamBus struct{ js jetstream.JetStream }

func (b jetStreamBus) Publish(ctx context.Context, subject, msgID string, body []byte) error {
	_, err := b.js.Publish(ctx, subject, body, jetstream.WithMsgID(msgID))
	return err
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	os.Exit(run())
}

func run() int {
	c, err := loadConfig(os.Getenv)
	if err != nil {
		slog.Error("invalid configuration", "error", err)
		return 1
	}
	// RetryOnFailedConnect: the relay starts while the bus is still down and connects later.
	nc, err := nats.Connect(c.natsURL, append([]nats.Option{
		nats.Name("alert-relay"),
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2 * time.Second),
		nats.PingInterval(20 * time.Second),
		nats.MaxPingsOutstanding(3),
	}, signIn()...)...)
	if err != nil {
		slog.Error("the bus connection cannot be set up", "url", c.natsURL, "error", err)
		return 1
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		slog.Error("JetStream cannot be set up", "error", err)
		return 1
	}
	r := &relay.Relay{Bus: jetStreamBus{js: js}, Source: c.source, Region: c.region, PublishTimeout: c.publishTimeout}
	server := &http.Server{Addr: c.listenAddr, Handler: relay.NewMux(r, nc.IsConnected), ReadHeaderTimeout: 10 * time.Second}

	failed := make(chan error, 1)
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}()
	slog.Info("alert relay listening", "version", version, "addr", c.listenAddr, "nats_url", c.natsURL, "source", c.source)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-stop:
	case err := <-failed:
		slog.Error("server error", "addr", c.listenAddr, "error", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		slog.Error("shutdown", "error", err)
		return 1
	}
	return 0
}
