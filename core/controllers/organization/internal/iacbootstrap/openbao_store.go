// openbao_store.go — the OpenBao backing of the TokenStore interface.
//
// The Gitea token of a robot rests in OpenBao at
//
//	mounted/data/catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-<robot>/e1
//
// field `token`: the path that bp-openbao gives the service account of
// catalyst-api for the robot tokens it reads back at run time
// (platform/openbao/chart/values.yaml, producers). catalyst-api reads it
// with its policy workload (products/catalyst/bootstrap/api/internal/
// intent/tokens.go). No Secret object holds the token.
//
// The store logs in on every call with Kubernetes auth: role Role and the
// pod's projected service-account token of audience openbao at TokenFile.
// A producer role may create and update the value and read and delete its
// metadata; it never reads a value, so HasToken reads the metadata:
//
//	POST   /v1/auth/kubernetes/login   → a short-lived OpenBao token
//	GET    /v1/mounted/metadata/<path> → has-token check
//	POST   /v1/mounted/data/<path>     → put / rotate
//	DELETE /v1/mounted/metadata/<path> → finalizer cleanup
//
// The token plaintext is held in memory only long enough to be wrapped
// into the JSON payload and handed to the http.Client. No log statement
// emits the plaintext.

package iacbootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/storetls"
)

const (
	// Role is the Kubernetes auth role of the organization-controller's
	// producer identity: create and update below the robot-token path. It
	// is the entry organization-controller of `producers` in
	// platform/openbao/chart/values.yaml (TestRoleIsAProducerOfBpOpenbao).
	Role = "producer-organization-controller"
	// TokenFile is the projected service-account token of audience openbao that Role requires.
	TokenFile = "/var/run/secrets/openova-token/token" //nolint:gosec // G101: a file path, not a credential
)

// ErrLoginRefused is the error of a call that has no producer identity at
// OpenBao: the pod carries no service-account token at TokenFile, or the
// login answers 400 (no such role) or 403 (the token is not bound to it).
var ErrLoginRefused = errors.New("login refused")

// RobotTokenPath is the path below the mount mounted/ of the token of one
// robot. catalyst-api reads the same path.
func RobotTokenPath(robot string) string {
	return "catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-" + robot + "/e1"
}

// OpenBaoConfig is what the OpenBaoStore needs; every field but
// HTTPClient is required. Production wires the address of the store's
// listener stage (storetls.Listener: no default, SEC-330), Role and
// TokenFile (organization-controller cmd/main.go).
type OpenBaoConfig struct {
	Addr      string // OpenBao base address
	Role      string // Kubernetes auth role
	TokenFile string // projected service-account token of audience openbao
	// CAFile is the certificate authority of the store's TLS listener
	// (storetls.DefaultCAFile in production, SEC-330). An https Addr is
	// verified against it only; the verification is never skipped.
	CAFile string

	// HTTPClient is optional; defaults to a 15s-timeout client that
	// trusts CAFile.
	HTTPClient *http.Client
}

// OpenBaoStore implements TokenStore backed by the KV-v2 mount mounted/.
type OpenBaoStore struct {
	cfg OpenBaoConfig
}

// NewOpenBaoStore returns a TokenStore that keeps each robot's token at
// mounted/data/<RobotTokenPath(robot)>.
func NewOpenBaoStore(cfg OpenBaoConfig) *OpenBaoStore {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = storetls.New(15*time.Second, cfg.CAFile)
	}
	return &OpenBaoStore{cfg: cfg}
}

// HasToken reports whether the current version of the robot's path holds
// a value that is neither deleted nor destroyed.
func (s *OpenBaoStore) HasToken(ctx context.Context, robot string) (bool, error) {
	resp, err := s.call(ctx, robot, http.MethodGet, "metadata", nil)
	if err != nil {
		return false, fmt.Errorf("openbao-store.HasToken: %w", err)
	}
	defer resp.Body.Close()
	has, err := holdsValue(resp)
	if err != nil {
		return false, fmt.Errorf("openbao-store.HasToken: %w", err)
	}
	return has, nil
}

// holdsValue reads the answer of a metadata read: whether the current
// version is there, not deleted and not destroyed.
func holdsValue(resp *http.Response) (bool, error) {
	switch resp.StatusCode {
	case http.StatusOK:
		version, err := liveVersion(resp.Body)
		if err != nil {
			return false, fmt.Errorf("decode: %w", err)
		}
		return version != "", nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, errors.New(status(resp))
	}
}

// PutToken writes the robot's token as a new version of its path.
func (s *OpenBaoStore) PutToken(ctx context.Context, robot, plaintext string) error {
	if plaintext == "" {
		return errors.New("openbao-store.PutToken: plaintext is empty")
	}
	body, _ := json.Marshal(map[string]any{"data": map[string]string{"token": plaintext}})
	resp, err := s.call(ctx, robot, http.MethodPost, "data", body)
	if err != nil {
		return fmt.Errorf("openbao-store.PutToken: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return fmt.Errorf("openbao-store.PutToken: %s", status(resp))
}

// DeleteToken removes every version and the metadata of the robot's path,
// so the path is gone, not soft-deleted. An absent path is not an error.
// A refused login is: the store cannot see whether a path rests there, so
// the error wraps ErrLoginRefused and the caller keeps its finalizer until
// the deletion is done.
func (s *OpenBaoStore) DeleteToken(ctx context.Context, robot string) error {
	resp, err := s.call(ctx, robot, http.MethodDelete, "metadata", nil)
	if err != nil {
		return fmt.Errorf("openbao-store.DeleteToken: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("openbao-store.DeleteToken: %s", status(resp))
	}
}

// liveVersion reads the metadata answer of a path: the number of its current
// version, or "" when that version is deleted or destroyed.
func liveVersion(answer io.Reader) (string, error) {
	var body struct {
		Data struct {
			CurrentVersion int `json:"current_version"`
			Versions       map[string]struct {
				DeletionTime string `json:"deletion_time"`
				Destroyed    bool   `json:"destroyed"`
			} `json:"versions"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(answer, 1<<16)).Decode(&body); err != nil {
		return "", err
	}
	current := strconv.Itoa(body.Data.CurrentVersion)
	v, ok := body.Data.Versions[current]
	if !ok || body.Data.CurrentVersion <= 0 || v.DeletionTime != "" || v.Destroyed {
		return "", nil
	}
	return current, nil
}

// call sends one request to mounted/<kind>/<RobotTokenPath(robot)>.
func (s *OpenBaoStore) call(ctx context.Context, robot, method, kind string, body []byte) (*http.Response, error) {
	if !validRobot(robot) {
		return nil, fmt.Errorf("robot name %q is not [a-z0-9-]+", robot)
	}
	return s.callPath(ctx, RobotTokenPath(robot), method, kind, body)
}

// callPath logs in and sends one request to mounted/<kind>/<path>.
func (s *OpenBaoStore) callPath(ctx context.Context, path, method, kind string, body []byte) (*http.Response, error) {
	token, err := s.login(ctx)
	if err != nil {
		return nil, err
	}
	return send(ctx, s.cfg.HTTPClient, s.cfg.Addr, token, method, "mounted/"+kind+"/"+path, body)
}

// send sends one request to /v1/<path> of the store at addr. An empty token
// is a call without identity (a login).
func send(ctx context.Context, hc *http.Client, addr, token, method, path string, body []byte) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(addr, "/")+"/v1/"+path, rd)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return hc.Do(req)
}

// login exchanges the projected service-account token for an OpenBao token.
func (s *OpenBaoStore) login(ctx context.Context) (string, error) {
	if s.cfg.Addr == "" || s.cfg.Role == "" || s.cfg.TokenFile == "" {
		return "", errors.New("openbao-store: Addr, Role and TokenFile are required")
	}
	jwt, err := os.ReadFile(s.cfg.TokenFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: no service-account token at %s", ErrLoginRefused, s.cfg.TokenFile)
	}
	if err != nil {
		return "", fmt.Errorf("read the service-account token: %w", err)
	}
	body, _ := json.Marshal(map[string]string{"role": s.cfg.Role, "jwt": strings.TrimSpace(string(jwt))})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.cfg.Addr, "/")+"/v1/auth/kubernetes/login", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("login: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusForbidden {
		return "", fmt.Errorf("%w: role %s: %s", ErrLoginRefused, s.cfg.Role, status(resp))
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("login as role %s: %s", s.cfg.Role, status(resp))
	}
	var out struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil || out.Auth.ClientToken == "" {
		return "", fmt.Errorf("login as role %s: no client token in the answer", s.cfg.Role)
	}
	return out.Auth.ClientToken, nil
}

// status is the status code and the start of the body of an answer.
func status(resp *http.Response) string {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
	return fmt.Sprintf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

// validRobot is the name grammar of a path of mounted/: [a-z0-9-]+.
func validRobot(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}
