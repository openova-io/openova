package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The subcommand upstream-key (AIP-321) stores the virtual key that the model gateway of the
// parent Sovereign issued for this one in this Sovereign's OpenBao, at the path the meter's
// back end upstream mounts. The parent hands the key down at provisioning in the bootstrap
// Secret flux-system/model-upstream-key, which is reflected into the namespace of the gateway;
// bp-model-gateway runs this subcommand as a Job before it starts the meter.
//
// Configuration (environment):
//
//	UPSTREAM_KEY_FILE   the key handed down, default "/var/run/secrets/model-upstream-key/key"
//	OPENBAO_ADDR        default "https://openbao.openbao.svc.cluster.local:8202", the TLS listener
//	OPENBAO_CA_FILE     the CA of the listener, the key ca.crt of the ConfigMap
//	                    openbao-listener-ca, default "/etc/openbao-listener-ca/ca.crt"; an https
//	                    address is dialled trusting this CA and nothing else, never skipping
//	                    verification; a plain address (listener stage both-clients-plain) reads none
//	OPENBAO_ROLE       the Kubernetes auth role, default "producer-model-upstream-key"
//	OPENBAO_TOKEN_FILE  the projected service account token of audience openbao,
//	                    default "/var/run/secrets/openbao/token"
//	OPENBAO_PATH        required: the path below the mount mounted, e.g.
//	                    "model-gateway/sa/model-meter/upstream-key/e1"
//
// It writes {"key": <the key>} and nothing else, so the meter's mount reads the field key. It
// never prints the key.

// upstreamKeyField is the field of the OpenBao value that holds the key: the objectName the
// meter's SecretProviderClass reads.
const upstreamKeyField = "key"

// virtualKey is the form of a virtual key of a model gateway: ovk_ and 40 characters of base32
// (modelkeys.NewKey of the catalyst-api).
var virtualKey = regexp.MustCompile(`^ovk_[A-Z2-7]{40}$`)

// openBaoPath is the form of OPENBAO_PATH: segments of lower-case letters, digits and hyphens.
var openBaoPath = regexp.MustCompile(`^[a-z0-9-]+(/[a-z0-9-]+)*$`)

// defaultOpenBaoCAFile is where the Job mounts the key ca.crt of the ConfigMap
// openbao-listener-ca, the CA of the OpenBao listener.
const defaultOpenBaoCAFile = "/etc/openbao-listener-ca/ca.crt"

// openBaoClient is the HTTP client of timeout for the OpenBao at addr. For an https address it
// trusts the CA of caFile and nothing else, and it never skips verification; a missing file or
// one without a PEM certificate is an error. For a plain address, the listener stage
// both-clients-plain, it reads no CA.
func openBaoClient(addr, caFile string, timeout time.Duration) (*http.Client, error) {
	if !strings.HasPrefix(addr, "https://") {
		return &http.Client{Timeout: timeout}, nil
	}
	pem, err := os.ReadFile(filepath.Clean(caFile))
	if err != nil {
		return nil, fmt.Errorf("read the CA of the OpenBao listener in %s: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("the file %s holds no PEM certificate of the OpenBao listener's CA", caFile)
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("the default HTTP transport is not an *http.Transport")
	}
	tr := base.Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &http.Client{Timeout: timeout, Transport: tr}, nil
}

// upstreamKeyConfig is the configuration of the subcommand upstream-key.
type upstreamKeyConfig struct {
	KeyFile   string
	Addr      string
	Role      string
	TokenFile string
	Path      string
	Client    *http.Client
}

// upstreamKeyCmd runs the subcommand upstream-key with the configuration of the environment and
// returns the exit code: 0 when the key is stored, 1 with a sentence on stderr when it is not.
func upstreamKeyCmd(stderr io.Writer) int {
	cfg := upstreamKeyConfig{
		KeyFile:   getEnv("UPSTREAM_KEY_FILE", "/var/run/secrets/model-upstream-key/key"),
		Addr:      getEnv("OPENBAO_ADDR", "https://openbao.openbao.svc.cluster.local:8202"),
		Role:      getEnv("OPENBAO_ROLE", "producer-model-upstream-key"),
		TokenFile: getEnv("OPENBAO_TOKEN_FILE", "/var/run/secrets/openbao/token"),
		Path:      os.Getenv("OPENBAO_PATH"),
	}
	client, err := openBaoClient(cfg.Addr, getEnv("OPENBAO_CA_FILE", defaultOpenBaoCAFile), 15*time.Second)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "model-meter upstream-key: %v\n", err)
		return 1
	}
	cfg.Client = client
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := storeUpstreamKey(ctx, cfg); err != nil {
		_, _ = fmt.Fprintf(stderr, "model-meter upstream-key: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stderr, "model-meter upstream-key: the virtual key of the parent's model gateway is stored at mounted/%s\n", cfg.Path)
	return 0
}

// storeUpstreamKey reads the key handed down, signs in to OpenBao with the service account token
// and writes the key at mounted/data/<cfg.Path>.
func storeUpstreamKey(ctx context.Context, cfg upstreamKeyConfig) error {
	if !openBaoPath.MatchString(cfg.Path) {
		return fmt.Errorf("OPENBAO_PATH is %q; it must be the path below the mount mounted, segments of a to z, 0 to 9 and -", cfg.Path)
	}
	raw, err := os.ReadFile(cfg.KeyFile)
	if err != nil {
		return fmt.Errorf("read the key handed down by the parent in %s: %w", cfg.KeyFile, err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return fmt.Errorf("the key file %s is empty: the parent issued no virtual key for this Sovereign, so its back end upstream cannot sign in; switch backends.upstream off or provision the Sovereign from a parent that publishes its model gateway", cfg.KeyFile)
	}
	if !virtualKey.MatchString(key) {
		return fmt.Errorf("the key file %s does not hold a virtual key of a model gateway (ovk_ and 40 characters of A to Z and 2 to 7); it holds %d characters", cfg.KeyFile, len(key))
	}
	token, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		return fmt.Errorf("read the service account token in %s: %w", cfg.TokenFile, err)
	}
	clientToken, err := openBaoLogin(ctx, cfg, strings.TrimSpace(string(token)))
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]map[string]string{"data": {upstreamKeyField: key}})
	if err != nil {
		return err
	}
	resp, err := openBaoPost(ctx, cfg, "/v1/mounted/data/"+cfg.Path, clientToken, body)
	if err != nil {
		return fmt.Errorf("write the key at mounted/%s: %w", cfg.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("write the key at mounted/%s as role %s: %s", cfg.Path, cfg.Role, openBaoStatus(resp))
	}
	return nil
}

// openBaoLogin signs in with the Kubernetes auth method and returns the client token.
func openBaoLogin(ctx context.Context, cfg upstreamKeyConfig, jwt string) (string, error) {
	if jwt == "" {
		return "", fmt.Errorf("the service account token in %s is empty", cfg.TokenFile)
	}
	body, err := json.Marshal(map[string]string{"role": cfg.Role, "jwt": jwt})
	if err != nil {
		return "", err
	}
	resp, err := openBaoPost(ctx, cfg, "/v1/auth/kubernetes/login", "", body)
	if err != nil {
		return "", fmt.Errorf("sign in to OpenBao at %s as role %s: %w", cfg.Addr, cfg.Role, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("sign in to OpenBao at %s as role %s: %s", cfg.Addr, cfg.Role, openBaoStatus(resp))
	}
	var out struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return "", fmt.Errorf("sign in to OpenBao at %s as role %s: the answer is not JSON: %w", cfg.Addr, cfg.Role, err)
	}
	if out.Auth.ClientToken == "" {
		return "", fmt.Errorf("sign in to OpenBao at %s as role %s: the answer holds no client token", cfg.Addr, cfg.Role)
	}
	return out.Auth.ClientToken, nil
}

// openBaoPost sends body to path of OpenBao, with the client token when it is not empty.
func openBaoPost(ctx context.Context, cfg upstreamKeyConfig, path, clientToken string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(cfg.Addr, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if clientToken != "" {
		req.Header.Set("X-Vault-Token", clientToken)
	}
	client := cfg.Client
	if client == nil {
		return nil, errors.New("no HTTP client")
	}
	return client.Do(req)
}

// openBaoStatus is the status of resp and the start of its body.
func openBaoStatus(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
	return fmt.Sprintf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
}
