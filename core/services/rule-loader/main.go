// Command rule-loader writes every PrometheusRule object of its cluster into the rule API of the
// ruler of the metric store of its region, and removes what it wrote when the object goes, so
// that the ruler evaluates the platform's objectives and every other rule object
// (docs/adr/0035-observability-pipeline.md, O6 and O9; package loader holds the mapping). The
// Mimir chart runs one replica in the namespace of the metric store of every region.
//
// Configuration (environment):
//
//	LISTEN_ADDR      listener of /healthz and /readyz, default ":8080"
//	RULER_URL        required: the ruler, http://<service>.<namespace>.svc.cluster.local:<port>
//	TENANT           required: the tenant of the metric store whose rules are written, sent
//	                 as X-Scope-OrgID
//	SYNC_INTERVAL    the time between two passes, default "30s"
//	REQUEST_TIMEOUT  the longest pass, default "20s"
//	KUBERNETES_SERVICE_HOST, KUBERNETES_SERVICE_PORT
//	                 the API server, set by the kubelet
//
// The loader reads the objects with its service account's projected token and the cluster CA
// of the Pod; it receives no credential as a Secret object. /readyz answers 200 only when the
// last pass listed both the objects and the ruler's groups.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/core/services/rule-loader/loader"
)

// version is set by the build: -ldflags "-X main.version=<version>".
var version = "dev"

// The service account files the kubelet projects into the Pod.
const (
	tokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token" //nolint:gosec // G101: a file path, not a credential
	caFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// config is the configuration of the loader, read from the environment.
type config struct {
	listenAddr string
	rulerURL   string
	tenant     string
	interval   time.Duration
	timeout    time.Duration
	kubeHost   string
	kubePort   string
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
		rulerURL:   strings.TrimRight(get("RULER_URL", ""), "/"),
		tenant:     get("TENANT", ""),
		kubeHost:   get("KUBERNETES_SERVICE_HOST", ""),
		kubePort:   get("KUBERNETES_SERVICE_PORT", ""),
	}
	if u, err := url.Parse(c.rulerURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" {
		return config{}, fmt.Errorf("RULER_URL must be http(s)://<host>:<port> without a path, got %q", getenv("RULER_URL"))
	}
	if c.tenant == "" {
		return config{}, errors.New("TENANT is required")
	}
	if c.kubeHost == "" || c.kubePort == "" {
		return config{}, errors.New("KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are required")
	}
	for _, d := range []struct {
		key, fallback string
		into          *time.Duration
	}{{"SYNC_INTERVAL", "30s", &c.interval}, {"REQUEST_TIMEOUT", "20s", &c.timeout}} {
		v, err := time.ParseDuration(get(d.key, d.fallback))
		if err != nil || v <= 0 {
			return config{}, fmt.Errorf("%s must be a positive duration, got %q", d.key, getenv(d.key))
		}
		*d.into = v
	}
	return c, nil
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
	kube, err := loader.InCluster(c.kubeHost, c.kubePort, tokenFile, caFile, c.timeout)
	if err != nil {
		slog.Error("the API server cannot be reached", "error", err)
		return 1
	}
	l := &loader.Loader{
		Source: kube,
		Store:  &loader.Ruler{BaseURL: c.rulerURL, Tenant: c.tenant, Client: &http.Client{Timeout: c.timeout}},
		Log:    slog.Default(),
	}
	status := &loader.Status{}
	server := &http.Server{Addr: c.listenAddr, Handler: loader.NewMux(status), ReadHeaderTimeout: 10 * time.Second}
	failed := make(chan error, 1)
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}()
	slog.Info("rule loader started", "version", version, "addr", c.listenAddr, "ruler", c.rulerURL, "tenant", c.tenant, "interval", c.interval.String())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go l.Run(ctx, c.interval, c.timeout, status)
	select {
	case <-ctx.Done():
	case err := <-failed:
		slog.Error("server error", "addr", c.listenAddr, "error", err)
		return 1
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		slog.Error("shutdown", "error", err)
		return 1
	}
	return 0
}
