// Command k8s-ws-proxy is the per-node WebSocket exec-proxy that bridges
// upstream callers (catalyst-api or Guacamole's k8s-shell adapter) onto
// the local kube-apiserver's /api/v1/.../pods/exec stream.
//
// The binary runs as a DaemonSet (one Pod per node) so that exec
// streams stay node-local, never crossing the cluster boundary at
// data-plane time. The access certificate (internal/auth/accesscert.go)
// is the only credential and the authn gate: a client certificate of the
// access authority whose URI names scope it to one namespace, pod and
// container. The in-cluster ServiceAccount token is the authz gate
// against the apiserver.
//
// Why a DaemonSet rather than a Deployment + ClusterIP Service?
// kubelet exec sessions are sticky to one apiserver TCP connection;
// landing on the same node as the target Pod reduces session jitter
// and makes per-node NetworkPolicy effective. The chart's CC3-style
// gate ships the binary as a DaemonSet behind a ClusterIP Service
// with `internalTrafficPolicy: Local` (kube-proxy short-circuits
// onto the local DaemonSet pod) — see platform/k8s-ws-proxy/chart/.
//
// Configuration is environment-variable driven so a Sovereign overlay
// can retune the binary without rebuilding the image
// (INVIOLABLE-PRINCIPLES.md #4):
//
//	TLS_LISTEN_ADDR             — bind address of the one listener, TLS
//	                              only; default :8443
//	TLS_CERT_FILE               — server certificate PEM (REQUIRED)
//	TLS_KEY_FILE                — server key PEM (REQUIRED)
//	TLS_ACCESS_CLIENT_CA_FILE   — file of the access authority (REQUIRED)
//	TMUX_CASCADE                — wrap exec in shared tmux session;
//	                              default false
//	LOG_LEVEL                   — debug/info/warn/error; default info
//
// Restart policy: per the same DaemonSet contract, the binary exits
// with code 2 on configuration error (so kubelet stops retrying) and
// code 1 on listen failure (transient — kubelet retries). Healthy
// runtime exits via SIGTERM with code 0.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/core/cmd/k8s-ws-proxy/internal/auth"
	"github.com/openova-io/openova/core/cmd/k8s-ws-proxy/internal/proxy"
	wsruntime "github.com/openova-io/openova/core/cmd/k8s-ws-proxy/internal/runtime"
)

const (
	exitConfigError = 2
	exitListenError = 1
)

func main() {
	cfg, err := wsruntime.LoadFromEnv()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: wsruntime.ParseLogLevel(cfg.LogLevel),
	}))
	slog.SetDefault(logger)
	if err != nil {
		logger.Error("config load failed", "err", err)
		os.Exit(exitConfigError)
	}

	// The access leg (ACC-104), the only credential: a certificate of the
	// access authority, scoped to one namespace, pod and container.
	trust := auth.NewAccessTrust(cfg.AccessClientCAFile)
	accessVerifier := auth.NewAccessVerifier(trust, time.Now)

	restCfg, err := rest.InClusterConfig()
	if err != nil {
		logger.Error("in-cluster REST config unavailable (run inside k8s)", "err", err)
		os.Exit(exitConfigError)
	}

	h, err := proxy.New(proxy.HandlerOptions{
		Logger:           logger,
		AccessVerifier:   accessVerifier,
		RESTConfig:       restCfg,
		TmuxCascade:      cfg.TmuxCascade,
		PingPeriod:       cfg.PingPeriod,
		HandshakeTimeout: cfg.HandshakeTimeout,
	})
	if err != nil {
		logger.Error("proxy handler init failed", "err", err)
		os.Exit(exitConfigError)
	}

	tlsCfg, err := listenerTLS(cfg, trust)
	if err != nil {
		logger.Error("tls config build failed", "err", err)
		os.Exit(exitConfigError)
	}
	srv := &http.Server{
		Addr:              cfg.TLSListenAddr,
		Handler:           newMux(h),
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         tlsCfg,
	}

	logger.Info("k8s-ws-proxy starting",
		"listen", cfg.TLSListenAddr,
		"tmuxCascade", cfg.TmuxCascade,
		"accessClientCAFile", cfg.AccessClientCAFile,
	)

	// Graceful shutdown on SIGTERM / SIGINT.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		// Certificate + key are already in TLSConfig.Certificates.
		if err := srv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received; draining")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("https shutdown returned error", "err", err)
		}
	case err := <-errCh:
		logger.Error("listen failed", "err", err)
		os.Exit(exitListenError)
	}
}

// newMux is the route table. Extracted from main so a test can pin
// WHICH paths reach the exec handler — the apiserver-shaped route
// (#5991) is useless if the handler understands it but nothing routes
// it there, which is the "helper tested, call site unpinned" shape this
// repo keeps re-learning.
func newMux(h http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/proxy/exec/", h)
	// guacd builds "/api/v1/namespaces/{ns}/pods/{pod}/exec" with a
	// literal snprintf and offers no way to change it, so the proxy
	// answers on the apiserver's own path shape. See
	// internal/proxy/exec.go parseAPIServerExecPath.
	mux.Handle("/api/v1/namespaces/", h)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

// buildTLSConfig loads the server keypair.
//
// ClientAuth is VerifyClientCertIfGiven, not RequireAndVerify: the
// kubelet's probes and a caller with no certificate still complete the
// handshake, and the handler answers them (the probes 200, the exec
// paths 401). "IfGiven" means a certificate that IS presented must
// verify — a certificate from an unknown CA fails the handshake and
// never reaches the handler.
func buildTLSConfig(cfg wsruntime.Config) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("load server keypair: %w", err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.VerifyClientCertIfGiven,
	}, nil
}

// listenerTLS is buildTLSConfig with the access authority (ACC-104) as the
// only client CA, read at every handshake from its file as it is then:
// cert-manager may write the file after the proxy started (or never, in a
// region whose pki/ holds no intermediate), so while it is absent the pool
// is empty and every presented certificate fails the handshake. The pool is
// never nil, because a nil pool would make the TLS stack verify against the
// host's system roots.
func listenerTLS(cfg wsruntime.Config, trust *auth.AccessTrust) (*tls.Config, error) {
	base, err := buildTLSConfig(cfg)
	if err != nil {
		return nil, err
	}
	out := base.Clone()
	out.ClientCAs = x509.NewCertPool()
	out.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		accessPEM, _ := trust.Read()
		c := base.Clone()
		c.ClientCAs = x509.NewCertPool()
		c.ClientCAs.AppendCertsFromPEM(accessPEM)
		return c, nil
	}
	return out, nil
}
