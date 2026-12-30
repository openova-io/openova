package flip

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"sigs.k8s.io/yaml"
)

// serviceAccount is where Kubernetes mounts the Pod's token and the
// cluster's certificate authority.
const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

// apiServer reads and writes objects through the Kubernetes API, with a
// bearer token or a client certificate.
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
		return nil, errors.New("upstream-flip runs in a Pod of the primary region: no Kubernetes service address or service account")
	}
	return newAPIServer("https://"+net.JoinHostPort(host, port), strings.TrimSpace(string(token)), &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}), nil
}

func newAPIServer(base, token string, tc *tls.Config) *apiServer {
	return &apiServer{base: strings.TrimSuffix(base, "/"), token: token,
		client: &http.Client{Transport: &http.Transport{TLSClientConfig: tc}, Timeout: 30 * time.Second}}
}

// kubeconfig holds the fields of a kubeconfig file that fromKubeconfig reads.
type kubeconfig struct {
	CurrentContext string `json:"current-context"`
	Clusters       []struct {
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
			Token    string `json:"token"`
			CertData string `json:"client-certificate-data"`
			KeyData  string `json:"client-key-data"`
		} `json:"user"`
	} `json:"users"`
	Contexts []struct {
		Name    string `json:"name"`
		Context struct {
			Cluster string `json:"cluster"`
			User    string `json:"user"`
		} `json:"context"`
	} `json:"contexts"`
}

// fromKubeconfig reads the cluster and user of the current context of the
// kubeconfig file f (the first context when none is current). Certificates
// and keys are read from the *-data fields only.
func fromKubeconfig(f string) (*apiServer, error) {
	b, err := os.ReadFile(f) // #nosec G304 -- the kubeconfig file of a region, named by the step
	if err != nil {
		return nil, err
	}
	var kc kubeconfig
	if err := yaml.Unmarshal(b, &kc); err != nil {
		return nil, fmt.Errorf("kubeconfig %s: %w", f, err)
	}
	if len(kc.Contexts) == 0 {
		return nil, fmt.Errorf("kubeconfig %s has no context", f)
	}
	ctxName, clusterName, userName := kc.Contexts[0].Name, kc.Contexts[0].Context.Cluster, kc.Contexts[0].Context.User
	for _, c := range kc.Contexts {
		if c.Name == kc.CurrentContext {
			ctxName, clusterName, userName = c.Name, c.Context.Cluster, c.Context.User
		}
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	server := ""
	for _, c := range kc.Clusters {
		if c.Name != clusterName {
			continue
		}
		server = c.Cluster.Server
		tc.InsecureSkipVerify = c.Cluster.Insecure //nolint:gosec // the kubeconfig asks for it
		if c.Cluster.CAData != "" {
			ca, err := base64.StdEncoding.DecodeString(c.Cluster.CAData)
			pool := x509.NewCertPool()
			if err != nil || !pool.AppendCertsFromPEM(ca) {
				return nil, fmt.Errorf("kubeconfig %s: the certificate authority of cluster %s is not a PEM certificate", f, clusterName)
			}
			tc.RootCAs = pool
		}
	}
	if server == "" {
		return nil, fmt.Errorf("kubeconfig %s: context %s names no cluster with a server", f, ctxName)
	}
	token := ""
	for _, u := range kc.Users {
		if u.Name != userName {
			continue
		}
		token = u.User.Token
		if u.User.CertData != "" || u.User.KeyData != "" {
			cert, cerr := base64.StdEncoding.DecodeString(u.User.CertData)
			key, kerr := base64.StdEncoding.DecodeString(u.User.KeyData)
			pair, err := tls.X509KeyPair(cert, key)
			if cerr != nil || kerr != nil || err != nil {
				return nil, fmt.Errorf("kubeconfig %s: the client certificate of user %s cannot be read", f, userName)
			}
			tc.Certificates = []tls.Certificate{pair}
		}
	}
	return newAPIServer(server, token, tc), nil
}

// List returns the items of resource in every namespace. A resource the
// cluster does not serve (HTTP 404) gives no items.
func (a *apiServer) List(ctx context.Context, apiVersion, resource string) ([]map[string]interface{}, error) {
	var list struct {
		Items []map[string]interface{} `json:"items"`
	}
	found, err := a.call(ctx, http.MethodGet, "/apis/"+apiVersion+"/"+resource, nil, &list)
	if !found || err != nil {
		return nil, err
	}
	return list.Items, nil
}

// Get returns the object at path, or nil when it does not exist.
func (a *apiServer) Get(ctx context.Context, path string) (map[string]interface{}, error) {
	var obj map[string]interface{}
	if found, err := a.call(ctx, http.MethodGet, path, nil, &obj); !found || err != nil {
		return nil, err
	}
	return obj, nil
}

// Send creates (POST to a collection), replaces (PUT) or merge-patches
// (PATCH) the object at path.
func (a *apiServer) Send(ctx context.Context, method, path string, body map[string]interface{}) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	found, err := a.call(ctx, method, path, b, nil)
	if err == nil && !found {
		err = fmt.Errorf("%s %s: HTTP 404", method, path)
	}
	return err
}

// call sends one request and decodes the answer into out (when not nil). It
// reports false for HTTP 404; 409, 429 and 5xx and an unanswered request are
// transient.
func (a *apiServer) call(ctx context.Context, method, path string, body []byte, out interface{}) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return false, ops.Transient(err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch c := resp.StatusCode; {
	case c == http.StatusNotFound:
		return false, nil
	case c == http.StatusConflict || c == http.StatusTooManyRequests || c >= 500:
		return false, ops.Transient(fmt.Errorf("%s %s: HTTP %d", method, path, c))
	case c/100 != 2:
		return false, fmt.Errorf("%s %s: HTTP %d", method, path, c)
	}
	if out == nil {
		return true, nil
	}
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return false, ops.Transient(fmt.Errorf("%s %s: %w", method, path, err))
	}
	return true, nil
}
