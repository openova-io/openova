package pivot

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

// serviceAccount is where Kubernetes mounts the Pod's token, the cluster's
// certificate authority and the Pod's namespace.
const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

// cluster is what a run reads and writes in its own cluster: the data of a
// ConfigMap (nil when it does not exist), a merge of keys into it, in which
// an empty value removes the key, and one value of a Secret, read into memory.
type cluster interface {
	configMap(ctx context.Context, ns, name string) (map[string]string, error)
	patchConfigMap(ctx context.Context, ns, name string, data map[string]string) error
	secret(ctx context.Context, ns, name, key string) (string, error)
}

// apiServer talks to the Kubernetes API with the Pod's service account.
type apiServer struct {
	base, token string
	client      *http.Client
}

// inCluster returns the client of the Pod's cluster and the Pod's namespace.
func inCluster() (*apiServer, string, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	token, terr := os.ReadFile(serviceAccount + "/token")
	ca, cerr := os.ReadFile(serviceAccount + "/ca.crt")
	ns, nerr := os.ReadFile(serviceAccount + "/namespace")
	pool := x509.NewCertPool()
	if host == "" || port == "" || terr != nil || cerr != nil || nerr != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, "", errors.New("ownership-pivot runs in a Pod of the Sovereign's cluster: no Kubernetes service address or service account")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return &apiServer{base: "https://" + net.JoinHostPort(host, port), token: strings.TrimSpace(string(token)),
		client: &http.Client{Transport: tr, Timeout: 30 * time.Second}}, strings.TrimSpace(string(ns)), nil
}

func configMapPath(ns, name string) string {
	return "/api/v1/namespaces/" + ns + "/configmaps/" + name
}

func (a *apiServer) configMap(ctx context.Context, ns, name string) (map[string]string, error) {
	path := configMapPath(ns, name)
	code, body, err := a.do(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNotFound {
		return nil, nil
	}
	if err := status("GET", path, code, body); err != nil {
		return nil, err
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(body, &cm); err != nil {
		return nil, ops.Transient(fmt.Errorf("GET %s: %w", path, err))
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	return cm.Data, nil
}

func (a *apiServer) patchConfigMap(ctx context.Context, ns, name string, data map[string]string) error {
	path := configMapPath(ns, name)
	merge := map[string]interface{}{}
	for k, v := range data {
		if v == "" {
			merge[k] = nil
		} else {
			merge[k] = v
		}
	}
	body, err := json.Marshal(map[string]interface{}{"data": merge})
	if err != nil {
		return err
	}
	code, out, err := a.do(ctx, http.MethodPatch, path, "application/merge-patch+json", body)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		return fmt.Errorf("PATCH %s: the ConfigMap does not exist", path)
	}
	return status("PATCH", path, code, out)
}

// secret returns the value of key of the Secret ns/name. A missing Secret, a
// missing key and an empty value are errors, and no error holds the value.
func (a *apiServer) secret(ctx context.Context, ns, name, key string) (string, error) {
	path := "/api/v1/namespaces/" + ns + "/secrets/" + name
	code, body, err := a.do(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return "", err
	}
	if err := status("GET", path, code, body); err != nil {
		return "", err
	}
	var s struct {
		Data map[string][]byte `json:"data"`
	}
	if json.Unmarshal(body, &s) != nil {
		return "", fmt.Errorf("GET %s: the answer is not a Secret", path)
	}
	v := strings.TrimSpace(string(s.Data[key]))
	if v == "" {
		return "", fmt.Errorf("the Secret %s/%s has no value %s", ns, name, key)
	}
	return v, nil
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
		return 0, nil, ops.Transient(fmt.Errorf("%s %s: %w", method, path, err))
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, nil, ops.Transient(fmt.Errorf("%s %s: %w", method, path, err))
	}
	return resp.StatusCode, out, nil
}

// status turns an answer that is not 2xx into an error: 429 and 5xx may be
// retried, every other code is a failure that names the API server's message.
func status(method, path string, code int, body []byte) error {
	if code >= 200 && code < 300 {
		return nil
	}
	var st struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &st)
	err := fmt.Errorf("%s %s: HTTP %d %s", method, path, code, st.Message)
	if code == http.StatusTooManyRequests || code >= 500 {
		return ops.Transient(err)
	}
	return err
}
