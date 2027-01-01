package fluxfirst

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// serviceAccount is where Kubernetes mounts the Pod's token and the cluster's
// certificate authority.
const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

// maxBody holds one page of Flux objects: an object is at most 1.5 MiB.
const maxBody = 32 << 20

// apiServer talks to the Kubernetes API with the Pod's service account.
type apiServer struct {
	base, token string
	client      *http.Client
}

func inCluster() (*apiServer, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	token, terr := os.ReadFile(serviceAccount + "/token")
	ca, cerr := os.ReadFile(serviceAccount + "/ca.crt")
	pool := x509.NewCertPool()
	if host == "" || port == "" || terr != nil || cerr != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("flux-first runs in a Pod of the region's cluster: no Kubernetes service address or service account")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return &apiServer{base: "https://" + net.JoinHostPort(host, port), token: strings.TrimSpace(string(token)),
		client: &http.Client{Transport: tr, Timeout: 30 * time.Second}}, nil
}

// get reads the object at path into v; false when the API server answers 404.
func (a *apiServer) get(ctx context.Context, path string, v any) (bool, error) {
	code, body, err := a.do(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return false, err
	}
	if code == http.StatusNotFound {
		return false, nil
	}
	if err := status(http.MethodGet, path, code, body); err != nil {
		return false, err
	}
	if err := json.Unmarshal(body, v); err != nil {
		return false, ops.Transient(fmt.Errorf("GET %s: %w", path, err))
	}
	return true, nil
}

func (a *apiServer) do(ctx context.Context, method, path, contentType string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, ops.Transient(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return 0, nil, ops.Transient(fmt.Errorf("%s %s: %w", method, path, err))
	}
	return resp.StatusCode, out, nil
}

// status turns an answer that is not 2xx into an error. 429, 5xx and an
// expired list (410) may be tried again; every other code is a failure that
// names the API server's message.
func status(method, path string, code int, body []byte) error {
	if code >= 200 && code < 300 {
		return nil
	}
	var st struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &st)
	err := fmt.Errorf("%s %s: HTTP %d %s", method, path, code, st.Message)
	if code == http.StatusTooManyRequests || code == http.StatusGone || code >= 500 {
		return ops.Transient(err)
	}
	return err
}
