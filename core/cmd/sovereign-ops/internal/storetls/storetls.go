// Package storetls is the HTTP client of the Sovereign's OpenBao store for
// every subcommand of sovereign-ops. The store listens on TLS (https, port
// 8202) with a certificate of its listener CA; the chart of the store writes
// that CA to the ConfigMap openbao-listener-ca, a Job mounts its key ca.crt,
// and the client trusts that CA, never skipping verification. During the
// stage both-clients-plain of the listener the address is plain http, which
// the client dials without reading the CA.
package storetls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"sync"
	"time"
)

// DefaultCAFile is where a Job mounts the key ca.crt of the ConfigMap
// openbao-listener-ca.
const DefaultCAFile = "/etc/openbao-listener-ca/ca.crt"

// DefaultPeerCAFile is where a Job that also dials a peer region mounts the
// key ca.crt of the ConfigMap openbao-listener-peer-ca: the listener CA of
// each peer region.
const DefaultPeerCAFile = "/etc/openbao-listener-peer-ca/ca.crt"

// New is a client of timeout that trusts the CA of caFile, and of each of
// peerFiles that exists, from its first https request on. A missing or empty
// caFile fails that request and is read again at the next one; a missing
// peer file is left out, so a peer region whose CA has not been fetched is
// refused. With caFile empty the client trusts the system roots.
func New(timeout time.Duration, caFile string, peerFiles ...string) *http.Client {
	if caFile == "" {
		return &http.Client{Timeout: timeout}
	}
	return &http.Client{Timeout: timeout, Transport: &transport{ca: caFile, peers: peerFiles}}
}

// transport dials https with the listener CA, loaded once it is there.
type transport struct {
	ca    string
	peers []string
	mu    sync.Mutex
	rt    http.RoundTripper
}

func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" {
		return http.DefaultTransport.RoundTrip(r)
	}
	t.mu.Lock()
	if t.rt == nil {
		cfg, err := Config(t.ca, t.peers...)
		if err != nil {
			t.mu.Unlock()
			if r.Body != nil {
				_ = r.Body.Close()
			}
			return nil, err
		}
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			t.mu.Unlock()
			return nil, errors.New("storetls: the default transport is not an *http.Transport")
		}
		tr := base.Clone()
		tr.TLSClientConfig = cfg
		t.rt = tr
	}
	rt := t.rt
	t.mu.Unlock()
	return rt.RoundTrip(r)
}

// Config trusts the CA of caFile and of each of peerFiles that exists, and
// nothing else.
func Config(caFile string, peerFiles ...string) (*tls.Config, error) {
	pool := x509.NewCertPool()
	if err := add(pool, caFile); err != nil {
		return nil, err
	}
	for _, f := range peerFiles {
		if _, err := os.Stat(f); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := add(pool, f); err != nil {
			return nil, err
		}
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}

func add(pool *x509.CertPool, file string) error {
	pem, err := os.ReadFile(file) // #nosec G304 -- the CA file the Job mounts from a ConfigMap
	if err != nil {
		return fmt.Errorf("storetls: read the listener CA: %w", err)
	}
	if !pool.AppendCertsFromPEM(pem) {
		return fmt.Errorf("storetls: the listener CA %s holds no PEM certificate", file)
	}
	return nil
}
