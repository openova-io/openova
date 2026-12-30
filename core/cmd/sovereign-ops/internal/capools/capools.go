// Package capools is the birth of the Pod Certificate CA pools of the agent
// platform: `sovereign-ops ca-pools <pool>...`.
//
// The Substrate's certificate signer (podcertificate-controller) signs with one
// CA per signer name and reads each as a pool file. Upstream's own installer
// makes the pools; the kit installs the charts without that installer, so this
// program makes them: one document at CA_POOLS_PATH with one key per pool, each
// value a pool in the format the signer reads (one self-signed ED25519 CA,
// active for signing).
//
// The keys live in this process's memory and in OpenBao only: no Kubernetes
// object, no log line, no file. The write is create-only (check-and-set 0), and
// the role secrets-birth may neither update an entry nor read one, so a second
// run, or a second run at the same time, never replaces a CA that signs.
//
// Nothing on a first boot is ordered for this program, so it waits: whatever
// OpenBao answers until the entry is there is logged and tried again, with no
// deadline and a freshly read token each time. Repeating is safe because the
// whole write is one create-only document. Two things end it with a failure: a
// wrong configuration, and an entry whose newest version was deleted, which only
// a person may decide on.
package capools

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storetls"
)

const (
	// retry is the pause between two attempts.
	retry = 30 * time.Second
	// validity of a CA. Nothing rotates a pool (upstream's installer neither),
	// and every Pod of the agent platform stops the day its CA ends.
	validity = 10 * 365 * 24 * time.Hour
	// poolID is the ID of the one CA of a new pool, as upstream's installer.
	poolID = "1"
)

var (
	poolName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	// entryPath is a ServiceAccount's own subtree: <namespace>/sa/<name>/<entry>.
	entryPath = regexp.MustCompile(`^[a-z0-9-]+/sa/[a-z0-9.-]+/[a-z0-9-]+$`)
	errGone   = errors.New("its newest version is deleted; nothing is written over it: undelete it, or remove the entry with its metadata to have new CAs made")
)

// config is what the Job gives the program.
type config struct {
	addr, role, jwtFile, path string
	pools                     []string
}

func configFrom(args []string, getenv func(string) string) (config, error) {
	c := config{
		addr:    strings.TrimRight(getenv("BAO_ADDR"), "/"),
		role:    getenv("BAO_ROLE"),
		jwtFile: getenv("JWT_FILE"),
		path:    getenv("CA_POOLS_PATH"),
		pools:   args,
	}
	if len(args) == 0 {
		return c, errors.New("usage: ca-pools <pool> [<pool> ...]")
	}
	seen := map[string]bool{}
	for _, p := range args {
		if !poolName.MatchString(p) || seen[p] {
			return c, fmt.Errorf("pool %q: not a name, or given twice", p)
		}
		seen[p] = true
	}
	if c.addr == "" || c.role == "" || c.jwtFile == "" {
		return c, errors.New("BAO_ADDR, BAO_ROLE and JWT_FILE must be set")
	}
	if !entryPath.MatchString(c.path) {
		return c, fmt.Errorf("CA_POOLS_PATH %q: must be <namespace>/sa/<ServiceAccount>/<entry>", c.path)
	}
	return c, nil
}

// Main is the subcommand.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	c, err := configFrom(args, os.Getenv)
	if err != nil {
		return nil, err
	}
	return ensure(ctx, c, storetls.New(30*time.Second, os.Getenv("BAO_CACERT")), retry, stderr)
}

// ensure returns once the entry is in the store.
func ensure(ctx context.Context, c config, client *http.Client, pause time.Duration, log io.Writer) ([]string, error) {
	return untilDone(ctx, pause, log, func() ([]string, error) {
		evidence, err := attempt(ctx, c, client)
		return []string{evidence}, err
	})
}

// untilDone repeats an attempt until it succeeds or finds a deleted entry. The
// attempt's own error names what is missing: the store, a login, a trust bundle.
func untilDone(ctx context.Context, pause time.Duration, log io.Writer, attempt func() ([]string, error)) ([]string, error) {
	for {
		evidence, err := attempt()
		if err == nil {
			return evidence, nil
		}
		if errors.Is(err, errGone) {
			return nil, err
		}
		_, _ = fmt.Fprintf(log, "not done yet, trying again: %v\n", err)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("stopped before it was done: %w", err)
		case <-time.After(pause):
		}
	}
}

// attempt logs in, reads whether the entry is there, and creates it when not.
func attempt(ctx context.Context, c config, client *http.Client) (string, error) {
	s, err := login(ctx, client, c.addr, c.role, c.jwtFile)
	if err != nil {
		return "", err
	}
	n, err := s.version(ctx, "mounted", c.path)
	if err != nil {
		return "", err
	}
	if n > 0 {
		return fmt.Sprintf("mounted/%s is there, version %d; left as it is", c.path, n), nil
	}

	data := map[string]string{}
	for _, p := range c.pools {
		if data[p], err = newPool(time.Now()); err != nil {
			return "", fmt.Errorf("make the CA of pool %s: %w", p, err)
		}
	}
	if err := s.create(ctx, "mounted", c.path, data); err != nil {
		return "", err
	}
	return fmt.Sprintf("mounted/%s created with the pools %s", c.path, strings.Join(c.pools, ", ")), nil
}

// login reads the token file anew and logs in to OpenBao with one role.
func login(ctx context.Context, client *http.Client, addr, role, jwtFile string) (store, error) {
	s := store{client: client, addr: addr}
	jwt, err := os.ReadFile(jwtFile) //nolint:gosec // the path of the projected token, set by the Job
	if err != nil {
		return s, fmt.Errorf("read the service account token: %w", err)
	}
	var out struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	in := map[string]string{"role": role, "jwt": strings.TrimSpace(string(jwt))}
	if _, err := s.call(ctx, "log in as role "+role, http.MethodPost, "/v1/auth/kubernetes/login", in, &out); err != nil {
		return s, err
	}
	if s.token = out.Auth.ClientToken; s.token == "" {
		return s, fmt.Errorf("log in as role %s: the answer holds no client token", role)
	}
	return s, nil
}

// version is the newest version of an entry, 0 when it was never written. An
// entry whose newest version was deleted is errGone.
func (s store) version(ctx context.Context, mount, path string) (int, error) {
	var meta struct {
		Data struct {
			CurrentVersion int `json:"current_version"`
			Versions       map[string]struct {
				DeletionTime string `json:"deletion_time"`
				Destroyed    bool   `json:"destroyed"`
			} `json:"versions"`
		} `json:"data"`
	}
	found, err := s.call(ctx, "read the metadata of "+mount+"/"+path, http.MethodGet, "/v1/"+mount+"/metadata/"+path, nil, &meta)
	n := meta.Data.CurrentVersion
	if err != nil || !found || n == 0 {
		return 0, err
	}
	v, ok := meta.Data.Versions[fmt.Sprint(n)]
	if !ok || v.Destroyed || v.DeletionTime != "" {
		return n, fmt.Errorf("%s/%s version %d: %w", mount, path, n, errGone)
	}
	return n, nil
}

// create writes an entry that was never written (check-and-set 0).
func (s store) create(ctx context.Context, mount, path string, data map[string]string) error {
	body := map[string]any{"options": map[string]int{"cas": 0}, "data": data}
	created, err := s.call(ctx, "create "+mount+"/"+path, http.MethodPost, "/v1/"+mount+"/data/"+path, body, nil)
	if err == nil && !created {
		err = fmt.Errorf("create %s/%s: the answer is status 404", mount, path)
	}
	return err
}

// pool and ca are the Substrate's localca.Pool: its Go field names are the
// JSON names, and []byte is base64.
type pool struct {
	CAs              []ca
	ActiveForSigning string
}

type ca struct {
	ID                 string
	SigningKeyPKCS8    []byte
	RootCertificateDER []byte
}

// newPool makes a pool of one new ED25519 CA.
func newPool(now time.Time) (string, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	return poolOf(now, key)
}

// poolOf makes a pool of one new self-signed CA with the given key.
func poolOf(now time.Time, key crypto.Signer) (string, error) {
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", err
	}
	t := &x509.Certificate{
		Subject:               pkix.Name{CommonName: rand.Text()},
		NotBefore:             now,
		NotAfter:              now.Add(validity),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, t, t, key.Public(), key)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(pool{CAs: []ca{{ID: poolID, SigningKeyPKCS8: pkcs8, RootCertificateDER: der}}, ActiveForSigning: poolID})
	return string(b), err
}

// store is one logged-in conversation with OpenBao.
type store struct {
	client      *http.Client
	addr, token string
}

// call sends in as JSON (nil: no body) and decodes a 200 answer into out (nil:
// not read). It returns false for a 404. An error names the step and the
// status only, never a body.
func (s store) call(ctx context.Context, what, method, path string, in, out any) (bool, error) {
	var body io.Reader = http.NoBody
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return false, fmt.Errorf("%s: %w", what, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.addr+path, body)
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.token != "" {
		req.Header.Set("X-Vault-Token", s.token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("%s: the answer is status %d", what, resp.StatusCode)
	}
	if out == nil {
		return true, nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return false, fmt.Errorf("%s: the answer is not the expected JSON", what)
	}
	return true, nil
}
