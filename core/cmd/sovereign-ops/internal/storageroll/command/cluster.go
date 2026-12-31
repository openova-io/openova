package command

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

// maxAnswer is the longest answer read; a longer one is an error, never cut.
const maxAnswer = 32 << 20

// apiServer is the Kubernetes API of one region. token is asked at each
// request, as the kubelet renews the token of the run's own Pod.
type apiServer struct {
	base   string
	token  func() (string, error)
	client *http.Client
}

func client(cfg *tls.Config) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
}

// inCluster is the API of the Pod's cluster and the Pod's namespace.
func inCluster() (*apiServer, string, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	ca, cerr := os.ReadFile(serviceAccount + "/ca.crt")
	ns, nerr := os.ReadFile(serviceAccount + "/namespace")
	pool := x509.NewCertPool()
	if host == "" || port == "" || cerr != nil || nerr != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, "", errors.New("roll-storage-nodes runs in a Pod of the Sovereign's cluster: no Kubernetes service address or service account")
	}
	return &apiServer{
		base: "https://" + net.JoinHostPort(host, port),
		token: func() (string, error) {
			b, err := os.ReadFile(serviceAccount + "/token")
			return strings.TrimSpace(string(b)), err
		},
		client: client(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}),
	}, strings.TrimSpace(string(ns)), nil
}

// fromKubeconfig reaches the cluster of a kubeconfig's current context, or of
// its first one, with the bearer token of the context's user.
func fromKubeconfig(b []byte) (*apiServer, error) {
	var kc struct {
		CurrentContext string `json:"current-context"`
		Contexts       []struct {
			Name    string `json:"name"`
			Context struct {
				Cluster string `json:"cluster"`
				User    string `json:"user"`
			} `json:"context"`
		} `json:"contexts"`
		Clusters []struct {
			Name    string `json:"name"`
			Cluster struct {
				Server   string `json:"server"`
				CAData   string `json:"certificate-authority-data"`
				Insecure bool   `json:"insecure-skip-tls-verify"`
			} `json:"cluster"`
		} `json:"clusters"`
		Users []struct {
			Name string `json:"name"`
			User struct {
				Token string `json:"token"`
			} `json:"user"`
		} `json:"users"`
	}
	if err := yaml.Unmarshal(b, &kc); err != nil || len(kc.Contexts) == 0 {
		return nil, errors.New("the kubeconfig names no context")
	}
	use := kc.Contexts[0].Context
	for _, c := range kc.Contexts {
		if c.Name == kc.CurrentContext {
			use = c.Context
		}
	}
	base, token := "", ""
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	for _, c := range kc.Clusters {
		if c.Name != use.Cluster {
			continue
		}
		base = strings.TrimRight(c.Cluster.Server, "/")
		if c.Cluster.CAData != "" {
			pem, err := base64.StdEncoding.DecodeString(c.Cluster.CAData)
			pool := x509.NewCertPool()
			if err != nil || !pool.AppendCertsFromPEM(pem) {
				return nil, errors.New("the kubeconfig's certificate-authority-data holds no certificate")
			}
			cfg.RootCAs = pool
		}
		cfg.InsecureSkipVerify = c.Cluster.Insecure // #nosec G402 -- the kubeconfig asks for it
	}
	for _, u := range kc.Users {
		if u.Name == use.User {
			token = strings.TrimSpace(u.User.Token)
		}
	}
	if base == "" || token == "" {
		return nil, errors.New("the kubeconfig's context has no server or no bearer token")
	}
	return &apiServer{base: base, token: func() (string, error) { return token, nil }, client: client(cfg)}, nil
}

func (a *apiServer) Get(ctx context.Context, path string) (int, []byte, error) {
	return a.send(ctx, http.MethodGet, path, "", nil)
}

func (a *apiServer) Patch(ctx context.Context, path string, body []byte) (int, []byte, error) {
	return a.send(ctx, http.MethodPatch, path, "application/merge-patch+json", body)
}

func (a *apiServer) Post(ctx context.Context, path string, body []byte) (int, []byte, error) {
	return a.send(ctx, http.MethodPost, path, "application/json", body)
}

func (a *apiServer) send(ctx context.Context, method, path, contentType string, body []byte) (int, []byte, error) {
	token, err := a.token()
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, ops.Transient(fmt.Errorf("%s %s did not answer: %w", method, path, err))
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return 0, nil, ops.Transient(fmt.Errorf("%s %s: %w", method, path, err))
	}
	if len(out) > maxAnswer {
		return 0, nil, fmt.Errorf("%s %s: the answer is longer than %d bytes", method, path, maxAnswer)
	}
	return resp.StatusCode, out, nil
}

// configMap is the data of a ConfigMap; one that does not exist is an error.
func (a *apiServer) configMap(ctx context.Context, ns, name string) (map[string]string, error) {
	path := "/api/v1/namespaces/" + ns + "/configmaps/" + name
	code, body, err := a.Get(ctx, path)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		err := fmt.Errorf("GET %s: HTTP %d", path, code)
		if code == http.StatusTooManyRequests || code >= 500 {
			return nil, ops.Transient(err)
		}
		return nil, err
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(body, &cm); err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	return cm.Data, nil
}
