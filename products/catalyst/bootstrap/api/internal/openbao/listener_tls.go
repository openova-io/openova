package openbao

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"
)

// CAFileEnv names the file of the certificate authority that signed the
// store's listener certificate: ca.crt of the ConfigMap openbao-listener-ca
// that bp-openbao writes and the chart mounts (SEC-330).
const CAFileEnv = "CATALYST_OPENBAO_CA_FILE"

// HTTPClient is the client of every caller of the store in catalyst-api: a
// 15 second timeout, and the listener CA of CATALYST_OPENBAO_CA_FILE when
// that is set.
func HTTPClient() *http.Client {
	return NewHTTPClient(os.Getenv(CAFileEnv), 15*time.Second)
}

// NewHTTPClient returns a client of timeout that trusts only the certificate
// authority in caFile. The file is read at the first request, and read again
// at each later request until it holds a certificate, so a ConfigMap that is
// mounted after the Pod started is used without a restart. Until then every
// request fails and names the file: the client never trusts the system's
// roots in its place and never skips the verification. An empty caFile gives
// a client of the system's roots, for a store served under a public name.
func NewHTTPClient(caFile string, timeout time.Duration) *http.Client {
	if caFile == "" {
		return &http.Client{Timeout: timeout}
	}
	return &http.Client{Timeout: timeout, Transport: &caTransport{file: caFile}}
}

// caTransport is the transport of a listener CA read from file.
type caTransport struct {
	file string
	mu   sync.Mutex
	rt   http.RoundTripper
}

// RoundTrip sends an https request over the transport of the CA, read on first
// use. A plain http request (the stage both-clients-plain, or a peer service of
// the caller's own) needs no CA and goes over the default transport.
func (t *caTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" {
		return http.DefaultTransport.RoundTrip(r)
	}
	t.mu.Lock()
	if t.rt == nil {
		cfg, err := ListenerTLS(t.file)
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
			return nil, fmt.Errorf("openbao: the default transport is %T, not *http.Transport", http.DefaultTransport)
		}
		tr := base.Clone()
		tr.TLSClientConfig = cfg
		t.rt = tr
	}
	rt := t.rt
	t.mu.Unlock()
	return rt.RoundTrip(r)
}

// ListenerTLS is the TLS configuration that trusts only the certificate
// authority in caFile.
func ListenerTLS(caFile string) (*tls.Config, error) {
	pem, err := os.ReadFile(caFile) // #nosec G304 -- the path is configuration: the CA the chart mounts
	if err != nil {
		return nil, fmt.Errorf("openbao: read the listener CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("openbao: the listener CA %s holds no PEM certificate", caFile)
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}
