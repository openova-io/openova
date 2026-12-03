package loader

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
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// maxBody is the largest answer read from either API, in bytes.
const maxBody = 32 << 20

// RulesPath is the path of the ruler's rule API (Mimir's configuration API under its
// Prometheus prefix): GET lists every group of the tenant by namespace, POST <ns> writes one
// group, DELETE <ns>/<group> removes one.
const RulesPath = "/prometheus/config/v1/rules"

// noGroups is the answer of the rule API, with status 404, to a list when the tenant holds no
// rule group. Any other 404 is a refusal.
const noGroups = "no rule groups found"

// PrometheusRulesPath lists the PrometheusRule objects of every namespace.
const PrometheusRulesPath = "/apis/monitoring.coreos.com/v1/prometheusrules"

// Kube lists the PrometheusRule objects of the cluster with the Pod's service account.
type Kube struct {
	// BaseURL is the API server, https://<host>:<port>.
	BaseURL string
	// TokenFile is read before every request: the kubelet renews the projected token.
	TokenFile string
	Client    *http.Client
}

// InCluster is the Kube of the API server the kubelet names in the Pod's environment, trusted
// with the cluster's CA file.
func InCluster(host, port, tokenFile, caFile string, timeout time.Duration) (*Kube, error) {
	if host == "" || port == "" {
		return nil, errors.New("KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are required")
	}
	ca, err := os.ReadFile(caFile) //nolint:gosec // G304: the CA file the kubelet mounts into the Pod
	if err != nil {
		return nil, fmt.Errorf("the cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("the cluster CA %s holds no certificate", caFile)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &Kube{
		BaseURL:   "https://" + net.JoinHostPort(host, port),
		TokenFile: tokenFile,
		Client:    &http.Client{Transport: tr, Timeout: timeout},
	}, nil
}

// List returns every PrometheusRule of the cluster, page by page. Any answer but 200 is an
// error, also 404 (the kind is not installed): a refusal is never an empty list.
func (k *Kube) List(ctx context.Context) ([]PrometheusRule, error) {
	var all []PrometheusRule
	next := ""
	for {
		q := url.Values{"limit": {"500"}}
		if next != "" {
			q.Set("continue", next)
		}
		token, err := os.ReadFile(k.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("the service account token: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.BaseURL+PrometheusRulesPath+"?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		req.Header.Set("Accept", "application/json")
		body, err := do(k.Client, req, http.StatusOK)
		if err != nil {
			return nil, fmt.Errorf("list PrometheusRule: %w", err)
		}
		var page struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items *[]PrometheusRule `json:"items"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("list PrometheusRule: the answer is not a list: %w", err)
		}
		if page.Items == nil {
			return nil, errors.New("list PrometheusRule: the answer has no items")
		}
		all = append(all, *page.Items...)
		if next = page.Metadata.Continue; next == "" {
			return all, nil
		}
	}
}

// Ruler is the rule API of the ruler, as one tenant.
type Ruler struct {
	// BaseURL is the ruler, http://<service>.<namespace>.svc.cluster.local:<port>.
	BaseURL string
	// Tenant is sent as X-Scope-OrgID with every request.
	Tenant string
	Client *http.Client
}

func (r *Ruler) request(ctx context.Context, method, path string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Scope-OrgID", r.Tenant)
	if body != nil {
		req.Header.Set("Content-Type", "application/yaml")
	}
	return req, nil
}

// List returns every rule group of the tenant by namespace. The answer 404 "no rule groups
// found" is the empty list; any other answer but 200 is an error.
func (r *Ruler) List(ctx context.Context) (map[string][]Group, error) {
	req, err := r.request(ctx, http.MethodGet, RulesPath, nil)
	if err != nil {
		return nil, err
	}
	resp, err := r.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list rule groups: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("list rule groups: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound && strings.TrimSpace(string(body)) == noGroups {
		return map[string][]Group{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list rule groups: %s: %s", resp.Status, excerpt(body))
	}
	var groups map[string][]Group
	if err := yaml.Unmarshal(body, &groups); err != nil {
		return nil, fmt.Errorf("list rule groups: the answer is not a map of namespaces: %w", err)
	}
	if groups == nil {
		// The empty list is the 404 above; a 200 without a map is no answer.
		return nil, fmt.Errorf("list rule groups: %s without a map of namespaces: %q", resp.Status, excerpt(body))
	}
	return groups, nil
}

// Set writes group g into namespace ns, in place of a group of its name.
func (r *Ruler) Set(ctx context.Context, ns string, g Group) error {
	body, err := yaml.Marshal(g)
	if err != nil {
		return err
	}
	req, err := r.request(ctx, http.MethodPost, RulesPath+"/"+url.PathEscape(ns), body)
	if err != nil {
		return err
	}
	_, err = do(r.Client, req, http.StatusAccepted, http.StatusOK)
	return err
}

// Remove removes the group of namespace ns.
func (r *Ruler) Remove(ctx context.Context, ns, group string) error {
	req, err := r.request(ctx, http.MethodDelete, RulesPath+"/"+url.PathEscape(ns)+"/"+url.PathEscape(group), nil)
	if err != nil {
		return err
	}
	_, err = do(r.Client, req, http.StatusAccepted, http.StatusOK)
	return err
}

// do sends req and returns the body of an answer with one of the statuses ok.
func do(c *http.Client, req *http.Request, ok ...int) ([]byte, error) {
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, err
	}
	for _, s := range ok {
		if resp.StatusCode == s {
			return body, nil
		}
	}
	return nil, fmt.Errorf("%s %s: %s: %s", req.Method, req.URL.Path, resp.Status, excerpt(body))
}

// excerpt is the start of an answer, for an error.
func excerpt(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
