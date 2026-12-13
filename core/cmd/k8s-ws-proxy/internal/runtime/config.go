// Package runtime loads + validates the k8s-ws-proxy's runtime
// configuration from environment variables (per
// docs/INVIOLABLE-PRINCIPLES.md #4 — never hardcode).
package runtime

import (
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"
)

// Config is the fully-resolved runtime configuration. Construct via
// LoadFromEnv; main.go writes nothing else.
type Config struct {
	// TmuxCascade enables the tmux bastion-shell wrapper. Defaults
	// to false (transparent passthrough).
	TmuxCascade bool

	// LogLevel — debug / info / warn / error. Defaults to info.
	LogLevel string

	// PingPeriod controls WebSocket keepalive ping frequency.
	// Defaults to 30s.
	PingPeriod time.Duration

	// HandshakeTimeout caps the per-request HTTP→WebSocket upgrade.
	// Defaults to 10s.
	HandshakeTimeout time.Duration

	// TLSListenAddr is the bind address of the one listener, TLS only.
	// Defaults to ":8443".
	TLSListenAddr string

	// TLSCertFile / TLSKeyFile are the proxy's server certificate and
	// private key, mounted from a cert-manager-issued Secret. REQUIRED:
	// the proxy has no plain listener.
	TLSCertFile string
	TLSKeyFile  string

	// AccessClientCAFile is the file of the access authority (ACC-104). A
	// client certificate of it, scoped by its URI names, is the only
	// credential the proxy accepts. REQUIRED.
	AccessClientCAFile string
}

// LoadFromEnv reads the env-var contract and returns a validated Config.
// Returns an error on missing required values; main.go logs the error
// and exits with code 2 (per the cert-manager-dynadot-webhook pattern).
//
// Env-var contract:
//
//	TMUX_CASCADE                - "true" / "false", default false
//	LOG_LEVEL                   - debug/info/warn/error, default info
//	WS_PING_PERIOD              - duration, default "30s"
//	WS_HANDSHAKE_TIMEOUT        - duration, default "10s"
//	TLS_LISTEN_ADDR             - default ":8443"
//	TLS_CERT_FILE               - REQUIRED, server cert PEM
//	TLS_KEY_FILE                - REQUIRED, server key PEM
//	TLS_ACCESS_CLIENT_CA_FILE   - REQUIRED, file of the access authority
func LoadFromEnv() (Config, error) {
	cfg := Config{
		LogLevel:    getenvDefault("LOG_LEVEL", "info"),
		TmuxCascade: strings.EqualFold(os.Getenv("TMUX_CASCADE"), "true"),
	}

	cfg.PingPeriod = mustParseDur(getenvDefault("WS_PING_PERIOD", "30s"), 30*time.Second)
	cfg.HandshakeTimeout = mustParseDur(getenvDefault("WS_HANDSHAKE_TIMEOUT", "10s"), 10*time.Second)

	cfg.TLSListenAddr = getenvDefault("TLS_LISTEN_ADDR", ":8443")
	cfg.TLSCertFile = strings.TrimSpace(os.Getenv("TLS_CERT_FILE"))
	cfg.TLSKeyFile = strings.TrimSpace(os.Getenv("TLS_KEY_FILE"))
	if cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
		return cfg, errors.New("TLS_CERT_FILE and TLS_KEY_FILE are required: the proxy serves TLS only")
	}
	cfg.AccessClientCAFile = strings.TrimSpace(os.Getenv("TLS_ACCESS_CLIENT_CA_FILE"))
	if cfg.AccessClientCAFile == "" {
		return cfg, errors.New("TLS_ACCESS_CLIENT_CA_FILE is required: the access certificate is the only credential")
	}

	return cfg, nil
}

// ParseLogLevel maps the env LOG_LEVEL string to a slog.Level.
func ParseLogLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func getenvDefault(key, def string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	return v
}

func mustParseDur(raw string, fallback time.Duration) time.Duration {
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}
