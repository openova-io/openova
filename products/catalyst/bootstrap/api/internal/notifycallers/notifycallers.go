// Package notifycallers registers a child Sovereign's notification service as
// a caller of this Sovereign's notification service, and removes it
// (ADR-0044). It is the client side of the two administration routes
//
//	PUT    /v1/callers/{id}
//	DELETE /v1/callers/{id}
//
// A PUT carries the whole registration: the service replaces every key it
// holds for the caller, so a registration always names the keys of every
// region of the child.
package notifycallers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	// EnvURL names the address of this Sovereign's notification service
	// inside the cluster. Unset: this Sovereign runs none.
	EnvURL = "CATALYST_NOTIFICATION_URL"
	// EnvTokenFile overrides DefaultTokenFile.
	EnvTokenFile = "CATALYST_NOTIFICATION_TOKEN_FILE"
	// DefaultTokenFile is where the chart mounts the projected token of the
	// audience "notification".
	DefaultTokenFile = "/var/run/secrets/openova.io/notification/token" //nolint:gosec // a path, no credential
	// Subject is the service account a child's notification service runs as:
	// the only subject the registered keys of a child in the MAIL_MODE parent
	// or relay speak for.
	Subject = "system:serviceaccount:notification:notification"
	// APISubject is the service account a child's API runs as: the only
	// subject the registered keys of a child in the MAIL_MODE local speak for.
	// That child keeps its own mail server, and its API itself sends the
	// sign-in codes for other mailboxes to its parent (ADR-0045).
	APISubject = "system:serviceaccount:catalyst-system:catalyst-api-cutover-driver"

	callTimeout = 15 * time.Second
	maxAnswer   = 64 << 10
)

// ErrNoKeys says that a cluster published no signing key.
var ErrNoKeys = errors.New("the cluster publishes no signing key")

// Key is one public key of one cluster, in the form the cluster publishes it.
type Key struct {
	Cluster string          `json:"cluster"`
	JWK     json.RawMessage `json:"jwk"`
}

// Registration is the body of a PUT.
type Registration struct {
	DisplayName string `json:"displayName"`
	Subject     string `json:"subject"`
	Keys        []Key  `json:"keys"`
}

// KeysOf reads the keys out of the key set document (/openid/v1/jwks) of one
// cluster.
func KeysOf(cluster string, document []byte) ([]Key, error) {
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(document, &set); err != nil {
		return nil, fmt.Errorf("key set of cluster %s: %w", cluster, err)
	}
	if len(set.Keys) == 0 {
		return nil, fmt.Errorf("key set of cluster %s: %w", cluster, ErrNoKeys)
	}
	keys := make([]Key, 0, len(set.Keys))
	for _, jwk := range set.Keys {
		keys = append(keys, Key{Cluster: cluster, JWK: jwk})
	}
	return keys, nil
}

// Client calls one notification service.
type Client struct {
	BaseURL   string
	TokenFile string
	HTTP      *http.Client
}

// FromEnv is the client of this Sovereign's own service, or nil when it runs
// none.
func FromEnv(getenv func(string) string) *Client {
	base := strings.TrimRight(strings.TrimSpace(getenv(EnvURL)), "/")
	if base == "" {
		return nil
	}
	file := strings.TrimSpace(getenv(EnvTokenFile))
	if file == "" {
		file = DefaultTokenFile
	}
	return &Client{BaseURL: base, TokenFile: file, HTTP: &http.Client{Timeout: callTimeout}}
}

// IsCaller says whether this API was given both a notification service
// (EnvURL) and an own caller token file for it (EnvTokenFile). Such an API is a
// registered caller of that service: its sign-in codes go there in every mail
// mode, but for a receiver in the domain of its own mail server, whose code
// stays with that server. It is how a Sovereign that keeps its own mail server
// sends its codes through its parent's service. The chart sets EnvTokenFile
// only on a Sovereign in the MAIL_MODE local whose parent offers its service
// (ADR-0045), never on one that offers its own: that one has only EnvURL, to
// register its children.
func IsCaller(getenv func(string) string) bool {
	return strings.TrimSpace(getenv(EnvURL)) != "" && strings.TrimSpace(getenv(EnvTokenFile)) != ""
}

// Token reads the projected token. The kubelet replaces the file before the
// token ends, so it is read at each call and never kept.
func (c *Client) Token() (string, error) {
	raw, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return "", fmt.Errorf("notification token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", errors.New("notification token: the file is empty")
	}
	return token, nil
}

// Put registers the caller id with exactly the keys of reg.
func (c *Client) Put(ctx context.Context, id string, reg Registration) error {
	if len(reg.Keys) == 0 {
		return ErrNoKeys
	}
	body, err := json.Marshal(reg)
	if err != nil {
		return err
	}
	return c.call(ctx, http.MethodPut, id, body)
}

// Remove removes the caller id. A caller the service does not know is removed.
func (c *Client) Remove(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, id, nil)
}

func (c *Client) call(ctx context.Context, method, id string, body []byte) error {
	if id == "" {
		return errors.New("notification caller: no id")
	}
	token, err := c.Token()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+"/v1/callers/"+url.PathEscape(id), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 == 2 || (method == http.MethodDelete && resp.StatusCode == http.StatusNotFound) {
		return nil
	}
	return fmt.Errorf("notification service: %s caller: status %d %s", method, resp.StatusCode, ErrorCode(resp.Body))
}

// ErrorCode reads the error code of a refusal. Only a short word of lower-case
// letters and hyphens is passed on: the rest of an answer never reaches a log.
func ErrorCode(body io.Reader) string {
	var answer struct {
		Error string `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(body, maxAnswer)).Decode(&answer) != nil {
		return ""
	}
	return Word(answer.Error)
}

// Word returns s when it is a code word of the contract, otherwise "".
func Word(s string) string {
	if len(s) > 40 || strings.Trim(s, "abcdefghijklmnopqrstuvwxyz-") != "" {
		return ""
	}
	return s
}
