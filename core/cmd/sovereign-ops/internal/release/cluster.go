package release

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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

// cluster is the Kubernetes API of one region, as far as the step needs it.
type cluster interface {
	// configMap returns the data of a ConfigMap; nil when it does not exist.
	configMap(ctx context.Context, ns, name string) (map[string]string, error)
	// patchConfigMap merges data into a ConfigMap; an empty value removes a key.
	patchConfigMap(ctx context.Context, ns, name string, data map[string]string) error
	// secretData returns every key of a Secret; nil when it does not exist.
	secretData(ctx context.Context, ns, name string) (map[string]string, error)
	// exists tells whether the object at an API path exists.
	exists(ctx context.Context, path string) (bool, error)
	// remove deletes the object at an API path; an absent object is removed.
	remove(ctx context.Context, path string) error
	// create posts an object to a collection path; one that exists is created.
	create(ctx context.Context, path string, body []byte) error
	// secrets lists every Secret of the region, page by page, with its key
	// names only.
	secrets(ctx context.Context) ([]secretItem, error)
	// patch merges body into the object at an API path.
	patch(ctx context.Context, path string, body []byte) error
	// Get and Put are the reads and the one write (the bootstrap Secret) of
	// credential-revoke's bring-up stages.
	bringup.API
}

// secretItem is one Secret of a region: its name, type and key names.
type secretItem struct {
	Namespace, Name, Type string
	Keys                  []string
}

// region is one region of the Sovereign, reached with the token of its
// kubeconfig; withToken reaches a peer region's API with another token and is
// nil for the own region.
type region struct {
	name      string
	key       string // the name of its kubeconfig document, without .yaml
	token     string
	c         cluster
	withToken func(token string) cluster
}

type apiServer struct {
	base, token string
	client      *http.Client
	// maxBody is the longest answer the step reads; zero is maxAnswer.
	maxBody int64
}

// apiTokenFileEnv names the file with the token made for the console API's two
// routes of this step (audience catalyst-parent-release). An environment
// variable and not a flag: an image older than the chart ignores it and goes on
// with the ordinary token.
const apiTokenFileEnv = "CATALYST_API_TOKEN_FILE"

// apiToken is the token the step shows the console API: the one of
// apiTokenFileEnv, or ordinary where the chart names no file. A named file that
// cannot be read or is empty is an error, never a reason for the other token.
func apiToken(ordinary string) (string, error) {
	path := os.Getenv(apiTokenFileEnv)
	if path == "" {
		return ordinary, nil
	}
	raw, err := os.ReadFile(path) // #nosec G304 G703 -- the projected token the Job mounts
	if err != nil {
		return "", fmt.Errorf("the token for the console API cannot be read: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("the token for the console API, %s, is empty", path)
	}
	return token, nil
}

func inCluster() (*apiServer, string, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	token, terr := os.ReadFile(serviceAccount + "/token")
	ca, cerr := os.ReadFile(serviceAccount + "/ca.crt")
	ns, nerr := os.ReadFile(serviceAccount + "/namespace")
	if host == "" || port == "" || terr != nil || cerr != nil || nerr != nil {
		return nil, "", errors.New("parent-release runs in a Pod of the Sovereign's cluster: no Kubernetes service address or service account")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, "", errors.New("the service account's ca.crt holds no certificate")
	}
	return &apiServer{
		base:   "https://" + strings.TrimSpace(host) + ":" + strings.TrimSpace(port),
		token:  strings.TrimSpace(string(token)),
		client: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}},
	}, strings.TrimSpace(string(ns)), nil
}

// kubeconfig is the part of a kubeconfig file the step reads.
type kubeconfig struct {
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

// fromKubeconfig reaches the cluster of a kubeconfig's current context, or of
// its first context, with the context user's bearer token.
func fromKubeconfig(b []byte) (*apiServer, error) {
	var kc kubeconfig
	if err := yaml.Unmarshal(b, &kc); err != nil || len(kc.Contexts) == 0 {
		return nil, errors.New("the kubeconfig names no context")
	}
	ctx := kc.Contexts[0].Context
	for _, c := range kc.Contexts {
		if c.Name == kc.CurrentContext {
			ctx = c.Context
		}
	}
	a := &apiServer{}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	for _, c := range kc.Clusters {
		if c.Name != ctx.Cluster {
			continue
		}
		a.base = strings.TrimRight(c.Cluster.Server, "/")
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
		if u.Name == ctx.User {
			a.token = strings.TrimSpace(u.User.Token)
		}
	}
	if a.base == "" || a.token == "" {
		return nil, errors.New("the kubeconfig's context has no server or no bearer token")
	}
	a.client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
	return a, nil
}

// withToken is the same API reached with another bearer token.
func (a *apiServer) withToken(token string) cluster {
	return &apiServer{base: a.base, token: strings.TrimSpace(token), client: a.client}
}

// loadPeers reads the kubeconfig of every peer region from dir, where the step
// mounts the Secret catalyst/cutover-secondary-kubeconfigs.
func loadPeers(dir string, k kit) ([]region, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	docs := map[string]string{}
	for _, p := range files {
		b, err := os.ReadFile(p) // #nosec G304 -- a key of the mounted kubeconfig Secret
		if err != nil {
			return nil, fmt.Errorf("the kubeconfig %s cannot be read from %s: %w", filepath.Base(p), dir, err)
		}
		docs[filepath.Base(p)] = string(b)
	}
	out, err := parsePeers(k, docs)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	return out, nil
}

// parsePeers reads the kubeconfig of every peer region from docs, a document
// <regionKey>.yaml each as catalyst/cutover-secondary-kubeconfigs names them
// (cutover_secondary_kubeconfigs.go): one for each region of k but the own
// one. A peer is named by its canonical id, as every other record of the
// Sovereign names it, whichever spelling its document has.
func parsePeers(k kit, docs map[string]string) ([]region, error) {
	var files []string
	for name := range docs {
		if strings.HasSuffix(name, ".yaml") {
			files = append(files, name)
		}
	}
	sort.Strings(files)
	if len(files) != len(k.regions)-1 {
		return nil, fmt.Errorf("%d kubeconfigs for the peer regions of %v", len(files), k.regions)
	}
	reg, seen := regions.New(k.regions...), map[string]bool{k.self: true}
	var out []region
	for _, p := range files {
		id, err := reg.Canonical(strings.TrimSuffix(p, ".yaml"))
		if err != nil {
			return nil, fmt.Errorf("the kubeconfig file %s is not named by a region key: %w", p, err)
		}
		if seen[id] {
			return nil, fmt.Errorf("the kubeconfig file %s is of region %s, which is this region or has another file", p, id)
		}
		seen[id] = true
		a, err := fromKubeconfig([]byte(docs[p]))
		if err != nil {
			return nil, fmt.Errorf("region %s: %w", id, err)
		}
		out = append(out, region{name: id, key: strings.TrimSuffix(p, ".yaml"), token: a.token, c: a, withToken: a.withToken})
	}
	return out, nil
}

func (a *apiServer) configMap(ctx context.Context, ns, name string) (map[string]string, error) {
	path := "/api/v1/namespaces/" + ns + "/configmaps/" + name
	code, body, err := a.do(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNotFound {
		return nil, nil
	}
	if err := status(http.MethodGet, path, code, body); err != nil {
		return nil, err
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(body, &cm); err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	return cm.Data, nil
}

func (a *apiServer) patchConfigMap(ctx context.Context, ns, name string, data map[string]string) error {
	path := "/api/v1/namespaces/" + ns + "/configmaps/" + name
	patch := map[string]interface{}{}
	for k, v := range data {
		if v == "" {
			patch[k] = nil
		} else {
			patch[k] = v
		}
	}
	body, err := json.Marshal(map[string]interface{}{"data": patch})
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
	return status(http.MethodPatch, path, code, out)
}

func (a *apiServer) secretData(ctx context.Context, ns, name string) (map[string]string, error) {
	path := "/api/v1/namespaces/" + ns + "/secrets/" + name
	code, body, err := a.do(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNotFound {
		return nil, nil
	}
	if err := status(http.MethodGet, path, code, body); err != nil {
		return nil, err
	}
	var s struct {
		Data map[string][]byte `json:"data"`
	}
	if err := json.Unmarshal(body, &s); err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	out := map[string]string{}
	for k, v := range s.Data {
		out[k] = strings.TrimSpace(string(v))
	}
	return out, nil
}

func (a *apiServer) exists(ctx context.Context, path string) (bool, error) {
	code, body, err := a.send(ctx, http.MethodGet, path, metaOnly, "", nil)
	if err != nil {
		return false, err
	}
	if code == http.StatusNotFound {
		return false, nil
	}
	return true, status(http.MethodGet, path, code, body)
}

func (a *apiServer) remove(ctx context.Context, path string) error {
	code, body, err := a.send(ctx, http.MethodDelete, path, metaOnly, "", nil)
	if err != nil || code == http.StatusNotFound {
		return err
	}
	return status(http.MethodDelete, path, code, body)
}

func (a *apiServer) create(ctx context.Context, path string, body []byte) error {
	code, out, err := a.do(ctx, http.MethodPost, path, "application/json", body)
	if err != nil || code == http.StatusConflict {
		return err
	}
	return status(http.MethodPost, path, code, out)
}

// secretPage is the limit of one page of the Secret list; secretAsks bounds
// the requests one list may take, so a list that never ends is an error.
const (
	secretPage = 500
	secretAsks = 1000
	maxAnswer  = 32 << 20
)

// metaOnly asks the API for an object's metadata only, the value left out;
// an API that cannot answer so answers with the whole object.
const metaOnly = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1,application/json"

// errTooLong marks an answer longer than the step reads: it is refused,
// never cut.
var errTooLong = errors.New("the answer is longer than the step reads")

// keyOnly reads a Secret's value without keeping it.
type keyOnly struct{}

func (*keyOnly) UnmarshalJSON([]byte) error { return nil }

// secrets lists the Secrets of the region page by page, with a limit and the
// continue token. The API names a Secret's keys only with their values, so
// the list carries them; only the key names are kept. A page whose answer is
// longer than the step reads is asked again with half the limit.
func (a *apiServer) secrets(ctx context.Context) ([]secretItem, error) {
	var out []secretItem
	limit, cont := secretPage, ""
	for range secretAsks {
		path := "/api/v1/secrets?limit=" + strconv.Itoa(limit)
		if cont != "" {
			path += "&continue=" + url.QueryEscape(cont)
		}
		code, body, err := a.do(ctx, http.MethodGet, path, "", nil)
		if errors.Is(err, errTooLong) && limit > 1 {
			limit /= 2
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := status(http.MethodGet, path, code, body); err != nil {
			return nil, err
		}
		var list struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items []struct {
				Metadata struct {
					Namespace string `json:"namespace"`
					Name      string `json:"name"`
				} `json:"metadata"`
				Type string             `json:"type"`
				Data map[string]keyOnly `json:"data"`
			} `json:"items"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, fmt.Errorf("GET %s: %w", path, err)
		}
		for _, it := range list.Items {
			s := secretItem{Namespace: it.Metadata.Namespace, Name: it.Metadata.Name, Type: it.Type}
			for k := range it.Data {
				s.Keys = append(s.Keys, k)
			}
			out = append(out, s)
		}
		if list.Metadata.Continue == "" {
			return out, nil
		}
		cont = list.Metadata.Continue
	}
	return nil, fmt.Errorf("GET /api/v1/secrets: the list did not end after %d requests", secretAsks)
}

// Get sends a GET of path, which may carry a query.
func (a *apiServer) Get(ctx context.Context, path string) (int, []byte, error) {
	return a.do(ctx, http.MethodGet, path, "", nil)
}

// Put replaces the object at path with body.
func (a *apiServer) Put(ctx context.Context, path string, body []byte) (int, []byte, error) {
	return a.do(ctx, http.MethodPut, path, "application/json", body)
}

// patch merges body into the object at path, which must exist.
func (a *apiServer) patch(ctx context.Context, path string, body []byte) error {
	code, out, err := a.do(ctx, http.MethodPatch, path, "application/merge-patch+json", body)
	if err != nil {
		return err
	}
	return status(http.MethodPatch, path, code, out)
}

// do sends one request; a request that got no answer may be retried.
func (a *apiServer) do(ctx context.Context, method, path, contentType string, body []byte) (int, []byte, error) {
	return a.send(ctx, method, path, "application/json", contentType, body)
}

// send is do with the Accept header named. An answer longer than the step
// reads is an error, never cut.
func (a *apiServer) send(ctx context.Context, method, path, accept, contentType string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", accept)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, ops.Transient(fmt.Errorf("%s %s did not answer: %w", method, path, err))
	}
	defer func() { _ = resp.Body.Close() }()
	limit := a.maxBody
	if limit <= 0 {
		limit = maxAnswer
	}
	out, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return 0, nil, ops.Transient(fmt.Errorf("%s %s: %w", method, path, err))
	}
	if int64(len(out)) > limit {
		return 0, nil, fmt.Errorf("%s %s: %w (over %d bytes)", method, path, errTooLong, limit)
	}
	return resp.StatusCode, out, nil
}

// status is nil for a 2xx answer and an error naming the API's message
// otherwise; 429 and 5xx may be retried.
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
