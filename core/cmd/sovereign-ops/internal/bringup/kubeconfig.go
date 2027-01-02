package bringup

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

// HTTP is the API of a region reached at its server with a bearer token.
type HTTP struct {
	base, token string
	client      *http.Client
}

// maxAnswer is the longest answer read; a longer one is an error, never cut.
const maxAnswer = 32 << 20

// Get sends a GET of path.
func (h *HTTP) Get(ctx context.Context, path string) (int, []byte, error) {
	return h.send(ctx, http.MethodGet, path, nil)
}

// Put sends a PUT of body to path.
func (h *HTTP) Put(ctx context.Context, path string, body []byte) (int, []byte, error) {
	return h.send(ctx, http.MethodPut, path, body)
}

// Post sends a POST of body to path.
func (h *HTTP) Post(ctx context.Context, path string, body []byte) (int, []byte, error) {
	return h.send(ctx, http.MethodPost, path, body)
}

// WithToken is the same server reached with another bearer token.
func (h *HTTP) WithToken(token string) *HTTP {
	return &HTTP{base: h.base, token: strings.TrimSpace(token), client: h.client}
}

func (h *HTTP) send(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, h.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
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

// FromKubeconfig reaches the cluster of a kubeconfig's current context, or of
// its first context, with the context user's bearer token.
func FromKubeconfig(b []byte) (*HTTP, error) {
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
	h := &HTTP{}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	for _, c := range kc.Clusters {
		if c.Name != use.Cluster {
			continue
		}
		h.base = strings.TrimRight(c.Cluster.Server, "/")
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
			h.token = strings.TrimSpace(u.User.Token)
		}
	}
	if h.base == "" || h.token == "" {
		return nil, errors.New("the kubeconfig's context has no server or no bearer token")
	}
	h.client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
	return h, nil
}

var regionKey = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// ErrNoKubeconfig is a peer region whose kubeconfig this region does not hold.
var ErrNoKubeconfig = errors.New("the region's kubeconfig is not here")

// Unreached is the error of a read that reached some regions: why it did not
// reach the others, by region.
type Unreached map[string]error

func (u Unreached) Error() string {
	var says []string
	for _, id := range slices.Sorted(maps.Keys(u)) {
		says = append(says, u[id].Error())
	}
	return strings.Join(says, "; ")
}

// noKubeconfig is ErrNoKubeconfig with its region and folder.
type noKubeconfig string

func (e noKubeconfig) Error() string        { return string(e) }
func (e noKubeconfig) Is(target error) bool { return target == ErrNoKubeconfig }

// Peers reads the kubeconfig of every peer region from dir, a file
// <regionKey>.yaml each, as the Secret of the peer regions' kubeconfigs names
// them, and reaches each peer of peers, a canonical id, with it. A peer with no
// file is an error: the bring-up drivers of a region the step cannot reach
// would keep the old key. Beside an error of type Unreached stand the peers it
// did reach, for a caller whose regions do not wait for each other.
func Peers(dir string, peers []string) (map[string]*HTTP, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	reg, file, missed := regions.New(peers...), map[string]string{}, Unreached{}
	for _, p := range files {
		id, err := reg.Canonical(strings.TrimSuffix(filepath.Base(p), ".yaml"))
		if err != nil {
			continue // the file of a region the caller does not ask for
		}
		if file[id] != "" {
			missed[id] = fmt.Errorf("%s holds two kubeconfigs of region %s", dir, id)
		}
		file[id] = p
	}
	out := map[string]*HTTP{}
	for _, id := range peers {
		if !regionKey.MatchString(id) {
			return nil, fmt.Errorf("the region %q is not the name of a region", id)
		}
		if missed[id] != nil {
			continue
		}
		if file[id] == "" {
			missed[id] = noKubeconfig(fmt.Sprintf("the kubeconfig of region %s is not in %s, which holds %d kubeconfigs", id, dir, len(files)))
			continue
		}
		b, err := os.ReadFile(file[id]) // #nosec G304 -- a key of the mounted kubeconfig Secret, named by a checked region key
		if err != nil {
			missed[id] = fmt.Errorf("the kubeconfig of region %s cannot be read from %s: %w", id, dir, err)
			continue
		}
		h, err := FromKubeconfig(b)
		if err != nil {
			missed[id] = fmt.Errorf("region %s: %w", id, err)
			continue
		}
		out[id] = h
	}
	if len(missed) > 0 {
		return out, missed
	}
	return out, nil
}
