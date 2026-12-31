package etcdsnapshotkey

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// audience is what the roles of the store ask of a service account token. A
// Plan cannot mount a projected token, so the Job requests its own.
const audience = "openbao"

// Replaced by the tests.
var (
	serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"
	localServer    = "https://127.0.0.1:6443"
)

func httpClient(ca []byte) (*http.Client, error) {
	conf := &tls.Config{MinVersion: tls.VersionTLS12}
	if len(ca) > 0 {
		conf.RootCAs = x509.NewCertPool()
		if !conf.RootCAs.AppendCertsFromPEM(ca) {
			return nil, errors.New("the authority holds no certificate")
		}
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: conf}}, nil
}

// send does one request and returns the body of a 200 or 201. An answer that a
// later call may not get again is transient. No error holds a header or a body.
func send(ctx context.Context, c *http.Client, method, target, contentType string, header map[string]string, body any) ([]byte, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, r)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, ops.Transient(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, ops.Transient(err)
	}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusCreated {
		err := fmt.Errorf("%s %s: %s", method, req.URL.Path, res.Status)
		if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusConflict {
			return nil, ops.Transient(err)
		}
		return nil, err
	}
	return b, nil
}

// kube is the API server of this node, with the ServiceAccount of the Job.
type kube struct {
	http   *http.Client
	bearer string
}

func inCluster() (*kube, error) {
	token, err := os.ReadFile(filepath.Join(serviceAccount, "token")) // #nosec G304 -- the projected token of the Job's own ServiceAccount
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(filepath.Join(serviceAccount, "ca.crt")) // #nosec G304 -- the authority of the API server, projected with the token
	if err != nil {
		return nil, err
	}
	c, err := httpClient(ca)
	if err != nil {
		return nil, fmt.Errorf("the ServiceAccount's ca.crt: %w", err)
	}
	return &kube{http: c, bearer: strings.TrimSpace(string(token))}, nil
}

func (k *kube) do(ctx context.Context, method, path, contentType string, body any) ([]byte, error) {
	return send(ctx, k.http, method, localServer+path, contentType, map[string]string{"Authorization": "Bearer " + k.bearer, "Accept": "application/json"}, body)
}

// healthy waits until this node's API server is ready and its check of etcd
// passes. A server that answers without that check has not proven its etcd.
func (k *kube) healthy(ctx context.Context) error {
	err := until(ctx, healthWait, func() (bool, error) {
		b, err := k.do(ctx, http.MethodGet, "/readyz?verbose", "", nil)
		if err != nil {
			return false, err
		}
		if !strings.Contains("\n"+string(b), "\n[+]etcd ok") {
			return false, errors.New("/readyz does not name etcd as ok")
		}
		return true, nil
	})
	if err != nil {
		return ops.Transient(fmt.Errorf("the API server or the etcd of this node is not healthy: %w", err))
	}
	return nil
}

// token requests a short-lived token of the Job's own ServiceAccount for the
// store.
func (k *kube) token(ctx context.Context, namespace, account string) (string, error) {
	b, err := k.do(ctx, http.MethodPost, "/api/v1/namespaces/"+url.PathEscape(namespace)+"/serviceaccounts/"+url.PathEscape(account)+"/token", "application/json", map[string]any{
		"apiVersion": "authentication.k8s.io/v1", "kind": "TokenRequest",
		"spec": map[string]any{"audiences": []string{audience}, "expirationSeconds": 600},
	})
	if err != nil {
		return "", fmt.Errorf("request a token of the service account %s/%s: %w", namespace, account, err)
	}
	var t struct {
		Status struct {
			Token string `json:"token"`
		} `json:"status"`
	}
	if err := json.Unmarshal(b, &t); err != nil || t.Status.Token == "" {
		return "", fmt.Errorf("the API server answered the token request of %s/%s without a token", namespace, account)
	}
	return t.Status.Token, nil
}

func annotationsOf(b []byte) (map[string]string, error) {
	var n struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	err := json.Unmarshal(b, &n)
	return n.Metadata.Annotations, err
}

func (k *kube) annotations(ctx context.Context, node string) (map[string]string, error) {
	b, err := k.do(ctx, http.MethodGet, "/api/v1/nodes/"+url.PathEscape(node), "", nil)
	if err != nil {
		return nil, err
	}
	return annotationsOf(b)
}

// annotate writes one annotation of the Node and reads it from the answer.
func (k *kube) annotate(ctx context.Context, node, name, value string) error {
	b, err := k.do(ctx, http.MethodPatch, "/api/v1/nodes/"+url.PathEscape(node), "application/merge-patch+json",
		map[string]any{"metadata": map[string]any{"annotations": map[string]string{name: value}}})
	if err != nil {
		return fmt.Errorf("annotate the node with %s: %w", name, err)
	}
	got, err := annotationsOf(b)
	if err != nil {
		return err
	}
	if got[name] != value {
		return ops.Transient(fmt.Errorf("the node does not hold the annotation %s after it was written", name))
	}
	return nil
}

// store is the region's OpenBao.
type store struct {
	http *http.Client
	addr string
}

// storeClient is the store at addr. The key pair crosses the network, so the
// store is reached over TLS alone. Its authority is the published certificate
// that the Plan gives the Job as a variable.
func storeClient(addr, ca string) (*store, error) {
	if !strings.HasPrefix(addr, "https://") {
		return nil, fmt.Errorf("%s is not an https address: the key pair never crosses the network in the clear", addr)
	}
	if strings.TrimSpace(ca) == "" {
		return nil, ops.Transient(fmt.Errorf("%s speaks TLS and the variable %s holds no authority yet", addr, caVariable))
	}
	c, err := httpClient([]byte(strings.TrimSpace(ca)))
	if err != nil {
		return nil, fmt.Errorf("the variable %s: %w", caVariable, err)
	}
	return &store{http: c, addr: strings.TrimRight(addr, "/")}, nil
}

// pair logs in as role and reads the key pair at path. No error holds a value.
func (s *store) pair(ctx context.Context, role, jwt, path string) (map[string]string, error) {
	b, err := send(ctx, s.http, http.MethodPost, s.addr+"/v1/auth/kubernetes/login", "application/json", nil, map[string]string{"role": role, "jwt": jwt})
	if err != nil {
		return nil, fmt.Errorf("log in to the store as %s: %w", role, err)
	}
	var login struct {
		Auth struct {
			Token string `json:"client_token"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(b, &login); err != nil || login.Auth.Token == "" {
		return nil, fmt.Errorf("the store answered the login of %s without a token", role)
	}
	b, err = send(ctx, s.http, http.MethodGet, s.addr+"/v1/secret/data/"+path, "", map[string]string{"X-Vault-Token": login.Auth.Token}, nil)
	if err != nil {
		return nil, fmt.Errorf("read the key pair of the etcd snapshots: %w", err)
	}
	var v struct {
		Data struct {
			Data map[string]any `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("the store answered %s with no value", path)
	}
	out := map[string]string{}
	for _, f := range []string{bringup.StorageAccessKey, bringup.StorageSecretKey} {
		t, _ := v.Data.Data[f].(string)
		if t = strings.TrimSpace(t); t == "" {
			return nil, fmt.Errorf("the store's %s holds no %s", path, f)
		}
		out[f] = t
	}
	return out, nil
}
