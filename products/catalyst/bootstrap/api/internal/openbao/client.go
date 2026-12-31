// Package openbao is a minimal HTTP client for OpenBao (Vault-API-compatible)
// KV-v2 secret writes. Catalyst-Zero never speaks to OpenBao directly — only
// the new Sovereign's catalyst-api does, when it receives a handover archive
// (see internal/handler/handover.go).
//
// Per docs/INVIOLABLE-PRINCIPLES.md #3 (no bespoke cloud-API calls): OpenBao
// is part of OpenOva's bootstrap-kit and runs in-cluster on every Sovereign
// (`bp-openbao` HelmRelease). It IS the canonical secret-store seam for the
// platform; this package is the one tiny client layer between catalyst-api
// and that seam, and is named `openbao` so future expansion to KV reads,
// transit-engine encrypt/decrypt, etc. has a home.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #4 (no hardcoded URLs): the address +
// token are read at construct-time from the caller's choice of source —
// production wires CATALYST_OPENBAO_ADDR + CATALYST_OPENBAO_TOKEN env
// vars; tests inject a httptest.Server URL.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #10 (credential hygiene): the token is
// held only on the Client struct and forwarded as the X-Vault-Token request
// header. It never lands in logs — Client.PutKVv2 logs only {mountPath,
// secretPath, status} on completion.
package openbao

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

// Client is a thin wrapper around the OpenBao HTTP API.
type Client struct {
	// Addr is the OpenBao base address, e.g. https://openbao.openbao.svc.cluster.local:8202.
	// No trailing slash required — the client trims defensively.
	Addr string

	// Token is the Vault-API auth token. Forwarded as the X-Vault-Token
	// header on every request. Treated as a credential per
	// docs/INVIOLABLE-PRINCIPLES.md #10 — never logged.
	Token string

	// HTTP is the underlying http.Client. Construct via New for a sensible
	// default (Timeout=15s); tests inject a httptest-backed client.
	HTTP *http.Client
}

// New returns a Client of HTTPClient: a 15s timeout and the listener CA of
// CATALYST_OPENBAO_CA_FILE. The caller is responsible for sourcing the token
// from a Kubernetes ServiceAccount projected token (production wiring) or a
// test fixture.
func New(addr, token string) *Client {
	return &Client{
		Addr:  addr,
		Token: token,
		HTTP:  HTTPClient(),
	}
}

// defaultK8sSATokenPath is the in-cluster ServiceAccount projected token
// path. Override via CATALYST_OPENBAO_K8S_SA_TOKEN_PATH for tests / custom
// projections (docs/PRINCIPLES.md #4 — runtime-configurable knobs).
const defaultK8sSATokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"

// LoginKubernetes exchanges the pod's projected ServiceAccount JWT for a
// short-lived Vault token via OpenBao's Kubernetes auth method and stores
// it on c.Token. This is the canonical seam for the handover-archive
// receiver (ReceiveTofuArchive) on a Sovereign: bp-openbao's
// auth-bootstrap Job binds a `catalyst-api` role to this pod's SA plus a
// write policy on `secret/catalyst/*`, so the catalyst-api seals the
// phase0 archive WITHOUT a long-lived static token in a K8s Secret
// (better hygiene per docs/PRINCIPLES.md #10, and IaC-pure — the grant
// lives entirely in the OpenBao chart's bootstrap Job).
//
// The auth path mount defaults to "kubernetes" (matches
// auth-bootstrap-job.yaml's AUTH_MOUNT_PATH). saTokenPath is where the SA
// token is read; pass "" to read defaultK8sSATokenPath (overridable via
// CATALYST_OPENBAO_K8S_SA_TOKEN_PATH).
//
// On success c.Token holds the freshly-minted Vault token and the method
// returns the token's lease TTL in seconds so the caller can schedule a
// re-login before expiry. Idempotent: safe to call repeatedly (each call
// mints a fresh token). Never logs the JWT or the minted token — only the
// status code + OpenBao's own error array surface on failure.
func (c *Client) LoginKubernetes(ctx context.Context, authMount, role, saTokenPath string) (int, error) {
	if c == nil {
		return 0, fmt.Errorf("openbao: client is nil")
	}
	if strings.TrimSpace(c.Addr) == "" {
		return 0, fmt.Errorf("openbao: address is required")
	}
	if strings.TrimSpace(role) == "" {
		return 0, fmt.Errorf("openbao: kubernetes auth role is required")
	}
	authMount = strings.Trim(strings.TrimSpace(authMount), "/")
	if authMount == "" {
		authMount = "kubernetes"
	}
	if strings.TrimSpace(saTokenPath) == "" {
		saTokenPath = defaultK8sSATokenPath
	}
	jwt, err := os.ReadFile(saTokenPath)
	if err != nil {
		return 0, fmt.Errorf("openbao: read SA token %s: %w", saTokenPath, err)
	}
	body, err := json.Marshal(map[string]string{
		"role": role,
		"jwt":  strings.TrimSpace(string(jwt)),
	})
	if err != nil {
		return 0, fmt.Errorf("openbao: marshal login body: %w", err)
	}

	url := fmt.Sprintf("%s/v1/auth/%s/login", strings.TrimRight(c.Addr, "/"), authMount)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("openbao: build login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	httpc := c.HTTP
	if httpc == nil {
		httpc = http.DefaultClient
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("openbao: login request: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("openbao: kubernetes login at auth/%s/role/%s: status %d: %s",
			authMount, role, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		Auth struct {
			ClientToken   string `json:"client_token"`
			LeaseDuration int    `json:"lease_duration"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return 0, fmt.Errorf("openbao: decode login response: %w", err)
	}
	if strings.TrimSpace(parsed.Auth.ClientToken) == "" {
		return 0, fmt.Errorf("openbao: kubernetes login returned empty client_token")
	}
	c.Token = parsed.Auth.ClientToken
	return parsed.Auth.LeaseDuration, nil
}

// PutKVv2 writes a single key/value blob to a KV-v2 secrets engine
// mount. The KV-v2 API path is:
//
//	POST <addr>/v1/<mountPath>/data/<secretPath>
//
// with body shape:
//
//	{"data": {<key>: <value>, ...}}
//
// `mountPath` defaults to "secret" (Vault's standard mount). `secretPath`
// is the logical path within the mount, e.g. "catalyst/tofu-phase0-archive".
// `data` is the key/value payload — values must already be marshalable to
// JSON. Binary blobs should be base64-encoded by the caller.
//
// Returns nil on 200/204; otherwise wraps the upstream error with the
// status code so the handler can surface a clear diagnostic.
func (c *Client) PutKVv2(ctx context.Context, mountPath, secretPath string, data map[string]any) error {
	return c.putKVv2(ctx, mountPath, secretPath, map[string]any{"data": data})
}

// casTries is how often UpdateKVv2 reads again after another writer was first.
const casTries = 5

// UpdateKVv2 changes one KV-v2 entry by check-and-set: it reads the entry,
// gives change its data (nil when there is none) and writes the result only if
// nobody wrote since; otherwise it starts again. change answers nil for
// "nothing to write".
func (c *Client) UpdateKVv2(ctx context.Context, mountPath, secretPath string, change func(held map[string]any) (map[string]any, error)) error {
	var err error
	for range casTries {
		held, version, getErr := c.getKVv2(ctx, mountPath, secretPath)
		if getErr != nil && !errors.Is(getErr, ErrSecretNotFound) {
			return getErr
		}
		data, changeErr := change(held)
		if changeErr != nil || data == nil {
			return changeErr
		}
		err = c.putKVv2(ctx, mountPath, secretPath, map[string]any{"data": data, "options": map[string]any{"cas": version}})
		if !errors.Is(err, errCASMismatch) {
			return err
		}
	}
	return err
}

// errCASMismatch: the entry has another version than the one that was read.
var errCASMismatch = errors.New("openbao: the entry changed since it was read")

func (c *Client) putKVv2(ctx context.Context, mountPath, secretPath string, payload map[string]any) error {
	if c == nil {
		return fmt.Errorf("openbao: client is nil")
	}
	if strings.TrimSpace(c.Addr) == "" {
		return fmt.Errorf("openbao: address is required")
	}
	if strings.TrimSpace(c.Token) == "" {
		return fmt.Errorf("openbao: token is required")
	}
	mountPath = strings.Trim(strings.TrimSpace(mountPath), "/")
	if mountPath == "" {
		mountPath = "secret"
	}
	secretPath = strings.Trim(strings.TrimSpace(secretPath), "/")
	if secretPath == "" {
		return fmt.Errorf("openbao: secret path is required")
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("openbao: marshal body: %w", err)
	}

	url := fmt.Sprintf("%s/v1/%s/data/%s",
		strings.TrimRight(c.Addr, "/"),
		mountPath,
		secretPath,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("openbao: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Vault-Token", c.Token)

	httpc := c.HTTP
	if httpc == nil {
		httpc = http.DefaultClient
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return fmt.Errorf("openbao: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
		return nil
	}

	// Drain a small slice of the body for context — never include the
	// token, never include the secret payload (the failure may have come
	// before the body was even parsed by the server).
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
	if resp.StatusCode == http.StatusBadRequest && strings.Contains(string(respBody), "check-and-set") {
		return errCASMismatch
	}
	return fmt.Errorf("openbao: write %s/data/%s: status %d: %s",
		mountPath, secretPath, resp.StatusCode, strings.TrimSpace(string(respBody)),
	)
}

// GetKVv2 reads a single KV-v2 secret blob. The KV-v2 API path is:
//
//	GET <addr>/v1/<mountPath>/data/<secretPath>
//
// response shape:
//
//	{"data": {"data": {<key>: <value>, ...}, "metadata": {...}}}
//
// Returns the `data.data` map verbatim — the caller picks the key it
// needs. Returns `ErrSecretNotFound` when OpenBao replies 404 so the
// caller can distinguish a missing secret from a transport error.
//
// Refs #2765 (G117.3b writer-side).
func (c *Client) GetKVv2(ctx context.Context, mountPath, secretPath string) (map[string]any, error) {
	data, _, err := c.getKVv2(ctx, mountPath, secretPath)
	return data, err
}

// getKVv2 answers the version too: 0 when the path was never written, and the
// last one when its data was deleted, which a check-and-set must name.
func (c *Client) getKVv2(ctx context.Context, mountPath, secretPath string) (map[string]any, int, error) {
	if c == nil {
		return nil, 0, fmt.Errorf("openbao: client is nil")
	}
	if strings.TrimSpace(c.Addr) == "" {
		return nil, 0, fmt.Errorf("openbao: address is required")
	}
	if strings.TrimSpace(c.Token) == "" {
		return nil, 0, fmt.Errorf("openbao: token is required")
	}
	mountPath = strings.Trim(strings.TrimSpace(mountPath), "/")
	if mountPath == "" {
		mountPath = "secret"
	}
	secretPath = strings.Trim(strings.TrimSpace(secretPath), "/")
	if secretPath == "" {
		return nil, 0, fmt.Errorf("openbao: secret path is required")
	}

	url := fmt.Sprintf("%s/v1/%s/data/%s",
		strings.TrimRight(c.Addr, "/"),
		mountPath,
		secretPath,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("openbao: build request: %w", err)
	}
	req.Header.Set("X-Vault-Token", c.Token)

	httpc := c.HTTP
	if httpc == nil {
		httpc = http.DefaultClient
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("openbao: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
		return nil, 0, fmt.Errorf("openbao: read %s/data/%s: status %d: %s",
			mountPath, secretPath, resp.StatusCode, strings.TrimSpace(string(respBody)),
		)
	}

	var envelope struct {
		Data struct {
			Data     map[string]any `json:"data"`
			Metadata struct {
				Version int `json:"version"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&envelope); err != nil && resp.StatusCode == http.StatusOK {
		return nil, 0, fmt.Errorf("openbao: decode body: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound || envelope.Data.Data == nil {
		// 200 with an empty body — treat as not-found so the caller's
		// fallback path triggers (rather than handing back a nil map
		// that would NPE downstream).
		return nil, envelope.Data.Metadata.Version, ErrSecretNotFound
	}
	return envelope.Data.Data, envelope.Data.Metadata.Version, nil
}

// ErrSecretNotFound — sentinel returned by GetKVv2 on 404 or empty body
// so callers can distinguish "no per-Org token yet" from transport
// errors. errors.Is(err, ErrSecretNotFound) is the canonical check.
var ErrSecretNotFound = fmt.Errorf("openbao: secret not found")

// OIDCAuthURL drives the Vault OIDC login start handshake server-side and
// returns the Keycloak authorize URL the browser must be sent to. It POSTs:
//
//	POST <addr>/v1/auth/<mount>/oidc/auth_url
//	body: {"role": <role>, "redirect_uri": <vault-ui-callback>}
//
// and reads `data.auth_url` from the response:
//
//	{"data": {"auth_url": "https://auth.<fqdn>/realms/<realm>/.../auth?..."}}
//
// The returned auth_url already carries `kc_idp_hint=catalyst-pin` because
// the sovereign realm's OIDC client / IDP defaultProvider binding bakes the
// hint into the issuer's authorize redirect — catalyst-api does NOT append
// it here (Inviolable Principle #4: env-driven, no hardcoded query rewrite).
//
// This is the server-side replication of what Grafana's
// `/login/generic_oauth` and Harbor's `/c/oidc/login` GET routes do
// natively — but OpenBao's SPA cannot, which is why #3226 needs this shim.
//
// `mount` defaults to "oidc" (the standard Vault OIDC auth-method mount).
// Returns a wrapped error on any non-200 / empty auth_url so the caller's
// fallback path (the deep-link) can fire — the Open button must never 500.
func (c *Client) OIDCAuthURL(ctx context.Context, mount, role, redirectURI string) (string, error) {
	if c == nil {
		return "", fmt.Errorf("openbao: client is nil")
	}
	if strings.TrimSpace(c.Addr) == "" {
		return "", fmt.Errorf("openbao: address is required")
	}
	// NO token requirement (#3374): /v1/auth/<mount>/oidc/auth_url is an
	// UNAUTHENTICATED login-flow endpoint (upstream jwt backend registers
	// "oidc/auth_url" under PathsSpecial.Unauthenticated). On-Sovereign
	// catalyst-api Pods carry only CATALYST_OPENBAO_ADDR (no token — the
	// handover-archive receiver is the only token consumer), and the
	// bare-URL SSO shim must still work there.
	role = strings.TrimSpace(role)
	if role == "" {
		return "", fmt.Errorf("openbao: role is required")
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		return "", fmt.Errorf("openbao: redirect_uri is required")
	}
	mount = strings.Trim(strings.TrimSpace(mount), "/")
	if mount == "" {
		mount = "oidc"
	}

	reqBody, err := json.Marshal(map[string]any{
		"role":         role,
		"redirect_uri": redirectURI,
	})
	if err != nil {
		return "", fmt.Errorf("openbao: marshal auth_url body: %w", err)
	}

	url := fmt.Sprintf("%s/v1/auth/%s/oidc/auth_url",
		strings.TrimRight(c.Addr, "/"),
		mount,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(reqBody))
	if err != nil {
		return "", fmt.Errorf("openbao: build auth_url request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// auth_url is unauthenticated — forward the token only when one is
	// actually held (mothership / handover-target Pods).
	if strings.TrimSpace(c.Token) != "" {
		req.Header.Set("X-Vault-Token", c.Token)
	}

	httpc := c.HTTP
	if httpc == nil {
		httpc = http.DefaultClient
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return "", fmt.Errorf("openbao: auth_url request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
		return "", fmt.Errorf("openbao: auth_url %s/oidc/auth_url: status %d: %s",
			mount, resp.StatusCode, strings.TrimSpace(string(respBody)),
		)
	}

	var envelope struct {
		Data struct {
			AuthURL string `json:"auth_url"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&envelope); err != nil {
		return "", fmt.Errorf("openbao: decode auth_url body: %w", err)
	}
	if strings.TrimSpace(envelope.Data.AuthURL) == "" {
		return "", fmt.Errorf("openbao: auth_url response carried no data.auth_url")
	}
	return envelope.Data.AuthURL, nil
}
