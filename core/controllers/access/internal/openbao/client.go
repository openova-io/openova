// Package openbao is the access controller's client of OpenBao (ADR-0033):
// it logs in by Kubernetes auth with the controller's projected
// service-account token and calls the engines the controller uses.
package openbao

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Client logs in by Kubernetes auth with the projected service-account token
// in TokenFile, of audience openbao, as Role; the OpenBao token is kept for
// half its lease and dropped when OpenBao refuses it.
type Client struct {
	Addr, Role, TokenFile string
	HTTP                  *http.Client
	Now                   func() time.Time

	mu    sync.Mutex
	token string
	until time.Time
}

// Post calls path (below /v1/) with in as its JSON body and decodes the
// answer into out, logged in.
func (c *Client) Post(ctx context.Context, path string, in, out any) error {
	token, err := c.login(ctx)
	if err != nil {
		return err
	}
	status, err := c.post(ctx, path, token, in, out)
	if status == http.StatusForbidden {
		c.mu.Lock()
		c.token = ""
		c.mu.Unlock()
	}
	return err
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// login gives the kept token, or logs in afresh with the service-account
// token as it is on disk now (the kubelet rotates it).
func (c *Client) login(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.now().Before(c.until) {
		return c.token, nil
	}
	jwt, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return "", fmt.Errorf("openbao login as role %s: read the service-account token: %w", c.Role, err)
	}
	var out struct {
		Auth struct {
			ClientToken   string `json:"client_token"`
			LeaseDuration int64  `json:"lease_duration"`
		} `json:"auth"`
	}
	if _, err := c.post(ctx, "auth/kubernetes/login", "", map[string]string{"role": c.Role, "jwt": strings.TrimSpace(string(jwt))}, &out); err != nil {
		return "", fmt.Errorf("openbao login as role %s: %w", c.Role, err)
	}
	if out.Auth.ClientToken == "" {
		return "", fmt.Errorf("openbao login as role %s: no client token in the answer", c.Role)
	}
	c.token, c.until = out.Auth.ClientToken, c.now().Add(time.Duration(out.Auth.LeaseDuration)*time.Second/2)
	return c.token, nil
}

func (c *Client) post(ctx context.Context, path, token string, in, out any) (int, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.Addr, "/")+"/v1/"+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("%s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("%s answered %d: %s", path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return resp.StatusCode, fmt.Errorf("%s answered no JSON: %w", path, err)
	}
	return resp.StatusCode, nil
}

// Transit signs and verifies with one key of the transit engine
// (access-recordings, ed25519, whose signatures are deterministic).
// Version is the key version Sign signs with, the one the manifest names;
// 0 signs with the key's latest version.
type Transit struct {
	Client  *Client
	Key     string
	Version int
}

var signature = regexp.MustCompile(`^vault:v[0-9]+:[A-Za-z0-9+/]+={0,2}$`)

// Sign gives the transit signature of data, "vault:v<n>:<base64>".
func (t Transit) Sign(ctx context.Context, data []byte) (string, error) {
	var out struct {
		Data struct {
			Signature string `json:"signature"`
		} `json:"data"`
	}
	in := map[string]any{"input": base64.StdEncoding.EncodeToString(data)}
	if t.Version > 0 {
		in["key_version"] = t.Version
	}
	if err := t.Client.Post(ctx, "transit/sign/"+t.Key, in, &out); err != nil {
		return "", err
	}
	if !signature.MatchString(out.Data.Signature) {
		return "", fmt.Errorf("transit/sign/%s answered no signature", t.Key)
	}
	return out.Data.Signature, nil
}

// Verify says whether sig is the key's signature of data. A signature not
// of the transit form is not valid; OpenBao is not asked.
func (t Transit) Verify(ctx context.Context, data []byte, sig string) (bool, error) {
	if !signature.MatchString(sig) {
		return false, nil
	}
	var out struct {
		Data struct {
			Valid *bool `json:"valid"`
		} `json:"data"`
	}
	if err := t.Client.Post(ctx, "transit/verify/"+t.Key, map[string]string{"input": base64.StdEncoding.EncodeToString(data), "signature": sig}, &out); err != nil {
		return false, err
	}
	if out.Data.Valid == nil {
		return false, fmt.Errorf("transit/verify/%s answered no verdict", t.Key)
	}
	return *out.Data.Valid, nil
}
