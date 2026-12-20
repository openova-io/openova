// Package storetls is the HTTP client of the Sovereign's OpenBao store for
// the controllers of this module (the access controller and the organization
// controller). The store listens on TLS (https, port 8202) with a
// certificate of its listener CA; the chart of the store writes that CA to
// the ConfigMap openbao-listener-ca, the controller's pod mounts its key
// ca.crt, and the client trusts that CA alone, never skipping verification
// (SEC-330). During the stage both-clients-plain of the listener the address
// is plain http, which the client dials without reading the CA.
package storetls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// DefaultCAFile is where a controller's pod mounts the key ca.crt of the
// ConfigMap openbao-listener-ca.
const DefaultCAFile = "/etc/openbao-listener-ca/ca.crt"

// New is a client of timeout that trusts the CA of caFile from its first
// https request on. A missing or empty caFile fails that request and is read
// again at the next one, so a controller that starts before the ConfigMap is
// mounted heals by itself. With caFile empty the client trusts the system
// roots.
func New(timeout time.Duration, caFile string) *http.Client {
	if caFile == "" {
		return &http.Client{Timeout: timeout}
	}
	return &http.Client{Timeout: timeout, Transport: &transport{ca: caFile}}
}

// transport dials https with the listener CA, loaded once it is there.
type transport struct {
	ca string
	mu sync.Mutex
	rt http.RoundTripper
}

func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" {
		return http.DefaultTransport.RoundTrip(r)
	}
	t.mu.Lock()
	if t.rt == nil {
		rt, err := tlsTransport(t.ca)
		if err != nil {
			t.mu.Unlock()
			if r.Body != nil {
				_ = r.Body.Close()
			}
			return nil, err
		}
		t.rt = rt
	}
	rt := t.rt
	t.mu.Unlock()
	return rt.RoundTrip(r)
}

func tlsTransport(caFile string) (http.RoundTripper, error) {
	cfg, err := Config(caFile)
	if err != nil {
		return nil, err
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("storetls: the default transport is not an *http.Transport")
	}
	tr := base.Clone()
	tr.TLSClientConfig = cfg
	return tr, nil
}

// Config trusts the CA of caFile and nothing else.
func Config(caFile string) (*tls.Config, error) {
	pem, err := os.ReadFile(filepath.Clean(caFile))
	if err != nil {
		return nil, fmt.Errorf("storetls: read the listener CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("storetls: the listener CA %s holds no PEM certificate", caFile)
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}
