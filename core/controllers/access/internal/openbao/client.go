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

	"github.com/openova-io/openova/core/controllers/pkg/storetls"
)

// Client logs in by Kubernetes auth with the projected service-account token
// in TokenFile, of audience openbao, as Role; the OpenBao token is kept for
// half its lease and dropped when OpenBao refuses it. OpenBao listens on TLS
// (SEC-330): an https Addr is dialled trusting the listener CA of CAFile
// alone, the key ca.crt of the ConfigMap openbao-listener-ca the pod mounts.
type Client struct {
	Addr, Role, TokenFile, CAFile string
	HTTP                          *http.Client
	Now                           func() time.Time

	mu    sync.Mutex
	token string
	until time.Time

	once sync.Once
	made *http.Client
}

// Post calls path (below /v1/) with in as its JSON body and decodes the
// answer into out, logged in.
func (c *Client) Post(ctx context.Context, path string, in, out any) error {
	return c.do(ctx, http.MethodPost, path, in, out)
}

// Write writes in at path (below /v1/), logged in. OpenBao answers a write of
// a role with 204 and no body.
func (c *Client) Write(ctx context.Context, path string, in any) error {
	return c.do(ctx, http.MethodPost, path, in, nil)
}

// RevokeAccessor revokes the token an accessor names, and every lease that
// token created (ACC-132: the session's database user). OpenBao answers 204,
// or 200 with a warning for an accessor it does not know: a second revoke is
// no error.
func (c *Client) RevokeAccessor(ctx context.Context, accessor string) error {
	return c.Write(ctx, "auth/token/revoke-accessor", map[string]string{"accessor": accessor})
}

// LookupAccessor gives the metadata of the token an accessor names: for a
// Kubernetes login of the pinned OpenBao (v2.7.2), role,
// service_account_name, service_account_namespace, service_account_uid and
// service_account_secret_name (internal/builtin/credential/kubernetes/
// path_login.go, the token's Metadata; internal/vault/token_store.go,
// handleUpdateLookupAccessor answers them as data.meta), and the token's
// creation time (data.creation_time, unix seconds). An accessor OpenBao does
// not know is answered 400 "invalid accessor": known is false, no error.
func (c *Client) LookupAccessor(ctx context.Context, accessor string) (meta map[string]string, created time.Time, known bool, err error) {
	var out struct {
		Data struct {
			Meta         map[string]string `json:"meta"`
			CreationTime int64             `json:"creation_time"`
		} `json:"data"`
	}
	status, err := c.send(ctx, http.MethodPost, "auth/token/lookup-accessor", map[string]string{"accessor": accessor}, &out)
	if status == http.StatusBadRequest {
		return nil, time.Time{}, false, nil
	}
	if err != nil {
		return nil, time.Time{}, false, err
	}
	return out.Data.Meta, time.Unix(out.Data.CreationTime, 0).UTC(), true, nil
}

// Delete deletes path (below /v1/), logged in; a path that is already gone is
// no error. OpenBao answers 404 for a path that holds nothing, and 403 for one
// this login is not served at all: a region whose OpenBao has no SSH engine
// mounted, so no role of a target can be there. A 403 is believed from a fresh
// login alone: the kept token may have expired, so the delete is sent once more
// after a new login, and a second 403 is "already gone".
func (c *Client) Delete(ctx context.Context, path string) error {
	status, err := c.send(ctx, http.MethodDelete, path, nil, nil)
	if status == http.StatusForbidden {
		status, err = c.send(ctx, http.MethodDelete, path, nil, nil)
	}
	if status == http.StatusForbidden || status == http.StatusNotFound {
		return nil
	}
	return err
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	_, err := c.send(ctx, method, path, in, out)
	return err
}

// send sends one request logged in and returns OpenBao's status; a 403 drops
// the kept token, so the next request logs in afresh.
func (c *Client) send(ctx context.Context, method, path string, in, out any) (int, error) {
	token, err := c.login(ctx)
	if err != nil {
		return 0, err
	}
	status, err := c.call(ctx, method, path, token, in, out)
	if status == http.StatusForbidden {
		c.mu.Lock()
		c.token = ""
		c.mu.Unlock()
	}
	return status, err
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// client is HTTP when set, else one client, made at the first request, that
// trusts the listener CA of CAFile for an https address (SEC-330).
func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	c.once.Do(func() { c.made = storetls.New(10*time.Second, c.CAFile) })
	return c.made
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
	if _, err := c.call(ctx, http.MethodPost, "auth/kubernetes/login", "", map[string]string{"role": c.Role, "jwt": strings.TrimSpace(string(jwt))}, &out); err != nil {
		return "", fmt.Errorf("openbao login as role %s: %w", c.Role, err)
	}
	if out.Auth.ClientToken == "" {
		return "", fmt.Errorf("openbao login as role %s: no client token in the answer", c.Role)
	}
	c.token, c.until = out.Auth.ClientToken, c.now().Add(time.Duration(out.Auth.LeaseDuration)*time.Second/2)
	return c.token, nil
}

// call sends one request; a nil in sends no body. The answer is 200 with JSON
// for out, or, when out is nil, 204 with none; to a delete, also 404.
func (c *Client) call(ctx context.Context, method, path, token string, in, out any) (int, error) {
	var body io.Reader = http.NoBody
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Addr, "/")+"/v1/"+path, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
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
	switch {
	case out == nil && (resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK ||
		(method == http.MethodDelete && resp.StatusCode == http.StatusNotFound)):
		return resp.StatusCode, nil
	case out == nil || resp.StatusCode != http.StatusOK:
		return resp.StatusCode, fmt.Errorf("%s %s answered %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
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
