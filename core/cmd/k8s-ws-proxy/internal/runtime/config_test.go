package runtime

import (
	"testing"
)

// Every required knob fails startup rather than failing quiet: a proxy
// that started without its keypair or without the access authority could
// accept no credential at all, or would have to serve in plaintext.

func setAll(t *testing.T) {
	t.Helper()
	t.Setenv("TLS_CERT_FILE", "/etc/tls/tls.crt")
	t.Setenv("TLS_KEY_FILE", "/etc/tls/tls.key")
	t.Setenv("TLS_ACCESS_CLIENT_CA_FILE", "/etc/k8s-ws-proxy/access/ca.crt")
}

func TestLoadFromEnv_FullConfigParses(t *testing.T) {
	setAll(t)
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSListenAddr != ":8443" {
		t.Fatalf("TLSListenAddr = %q, want :8443", cfg.TLSListenAddr)
	}
	if cfg.AccessClientCAFile != "/etc/k8s-ws-proxy/access/ca.crt" {
		t.Fatalf("AccessClientCAFile = %q", cfg.AccessClientCAFile)
	}
}

func TestLoadFromEnv_HalfAKeypairFails(t *testing.T) {
	setAll(t)
	t.Setenv("TLS_KEY_FILE", "")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("TLS_CERT_FILE without TLS_KEY_FILE was accepted — the proxy has no plain listener to fall back to")
	}
}

func TestLoadFromEnv_NoKeypairFails(t *testing.T) {
	setAll(t)
	t.Setenv("TLS_CERT_FILE", "")
	t.Setenv("TLS_KEY_FILE", "")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("a config with no TLS keypair was accepted — the proxy serves TLS only")
	}
}

// TestLoadFromEnv_AccessAuthorityRequired: the access certificate is the
// only credential, so a proxy without its authority must not start.
func TestLoadFromEnv_AccessAuthorityRequired(t *testing.T) {
	setAll(t)
	t.Setenv("TLS_ACCESS_CLIENT_CA_FILE", "")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("a config with no access authority was accepted — the proxy would accept no credential")
	}
}
