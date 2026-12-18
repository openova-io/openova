package modelkeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

const (
	// Role is the OpenBao Kubernetes auth role of catalyst-api's producer identity (bp-openbao values producers).
	Role = "producer-catalyst-api"
	// TokenFile is the projected ServiceAccount token of audience openbao that Role requires.
	TokenFile = "/var/run/secrets/openova-token/token" //nolint:gosec // G101: a file path, not a credential
)

var (
	// ErrExists is a create on a path that already holds a value.
	ErrExists = errors.New("the OpenBao path already holds a value")
	// ErrNotConfigured is OpenBao without an address (CATALYST_OPENBAO_ADDR unset, as on the mothership).
	ErrNotConfigured = errors.New("CATALYST_OPENBAO_ADDR is not set")
)

// Vault is the store of the plaintext. path is below the mount mounted/.
type Vault interface {
	// Store writes data at path once (check-and-set 0); ErrExists when the path holds a value.
	Store(ctx context.Context, path string, data map[string]string) error
	// Erase removes every version and the metadata of path; an absent path is not an error.
	Erase(ctx context.Context, path string) error
}

// Bao is the Vault of a Sovereign: every call logs in with its Role (Role when empty)
// and the token at TokenFile.
type Bao struct {
	Addr      string
	Role      string
	TokenFile string
	HTTP      *http.Client
}

// NewBao is the production Bao for the OpenBao address addr ("" answers ErrNotConfigured).
func NewBao(addr string) *Bao {
	return &Bao{Addr: strings.TrimRight(strings.TrimSpace(addr), "/"), TokenFile: TokenFile, HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// Store handles a POST of mounted/data/<path> with options.cas 0.
func (b *Bao) Store(ctx context.Context, path string, data map[string]string) error {
	return b.Write(ctx, path, 0, data)
}

// Write handles a POST of mounted/data/<path> with options.cas cas: the write
// lands as version cas+1, and ErrExists answers when the current version of path
// is not cas (0 is a path that holds no version).
func (b *Bao) Write(ctx context.Context, path string, cas int64, data map[string]string) error {
	c, err := b.login(ctx)
	if err != nil {
		return err
	}
	code, text, err := b.call(ctx, c, http.MethodPost, "data/"+path, map[string]any{"options": map[string]int64{"cas": cas}, "data": data}, nil)
	switch {
	case err != nil:
		return err
	case code == http.StatusBadRequest && strings.Contains(text, "check-and-set"):
		return ErrExists
	case code != http.StatusOK && code != http.StatusNoContent:
		return fmt.Errorf("openbao: write mounted/data/%s: status %d: %s", path, code, text)
	}
	return nil
}

// Current handles a GET of mounted/metadata/<path>: the current version of path
// (0 when OpenBao answers that the path holds none) and whether that version
// still holds its value, neither deleted nor destroyed. Only a 404 whose errors
// are empty is an absent path: any other answer is an error, never absence.
func (b *Bao) Current(ctx context.Context, path string) (int64, bool, error) {
	c, err := b.login(ctx)
	if err != nil {
		return 0, false, err
	}
	var meta struct {
		Data struct {
			CurrentVersion int64 `json:"current_version"`
			Versions       map[string]struct {
				DeletionTime string `json:"deletion_time"`
				Destroyed    bool   `json:"destroyed"`
			} `json:"versions"`
		} `json:"data"`
	}
	code, text, err := b.call(ctx, c, http.MethodGet, "metadata/"+path, nil, &meta)
	switch {
	case err != nil:
		return 0, false, err
	case code == http.StatusNotFound && absent(text):
		return 0, false, nil
	case code != http.StatusOK:
		return 0, false, fmt.Errorf("openbao: read mounted/metadata/%s: status %d: %s", path, code, text)
	}
	cur := meta.Data.CurrentVersion
	if cur == 0 {
		return 0, false, nil
	}
	v, ok := meta.Data.Versions[strconv.FormatInt(cur, 10)]
	if !ok {
		return 0, false, fmt.Errorf("openbao: read mounted/metadata/%s: the current version %d is not among its versions", path, cur)
	}
	return cur, v.DeletionTime == "" && !v.Destroyed, nil
}

// Destroy handles a POST of mounted/destroy/<path> for version: its value is gone
// for good while every other version stays, and a version or a path that is not
// there is not an error.
func (b *Bao) Destroy(ctx context.Context, path string, version int64) error {
	c, err := b.login(ctx)
	if err != nil {
		return err
	}
	code, text, err := b.call(ctx, c, http.MethodPost, "destroy/"+path, map[string][]int64{"versions": {version}}, nil)
	switch {
	case err != nil:
		return err
	case code != http.StatusOK && code != http.StatusNoContent:
		return fmt.Errorf("openbao: destroy version %d of mounted/%s: status %d: %s", version, path, code, text)
	}
	return nil
}

// absent is the body of OpenBao's 404 for a path that holds nothing: an empty
// errors list. A 404 that names an error (a mount or a route that is not there)
// is not an absent path.
func absent(text string) bool {
	var body struct {
		Errors *[]string `json:"errors"`
	}
	return json.Unmarshal([]byte(text), &body) == nil && body.Errors != nil && len(*body.Errors) == 0
}

// Erase handles a DELETE of mounted/metadata/<path>.
func (b *Bao) Erase(ctx context.Context, path string) error {
	c, err := b.login(ctx)
	if err != nil {
		return err
	}
	code, text, err := b.call(ctx, c, http.MethodDelete, "metadata/"+path, nil, nil)
	switch {
	case err != nil:
		return err
	case code != http.StatusOK && code != http.StatusNoContent && code != http.StatusNotFound:
		return fmt.Errorf("openbao: delete mounted/metadata/%s: status %d: %s", path, code, text)
	}
	return nil
}

func (b *Bao) login(ctx context.Context) (*openbao.Client, error) {
	if b.Addr == "" {
		return nil, ErrNotConfigured
	}
	c := openbao.New(b.Addr, "")
	c.HTTP = b.HTTP
	role := b.Role
	if role == "" {
		role = Role
	}
	if _, err := c.LoginKubernetes(ctx, "kubernetes", role, b.TokenFile); err != nil {
		return nil, err
	}
	return c, nil
}

// call sends one request below mounted/ with the OpenBao token; it returns the
// status and, for any answer but 200 and 204, the start of the body. A 200 is
// decoded into out when out is not nil, and a body that does not decode is an
// error. No body of an answer holds a value: the producer role cannot read one
// (a metadata read answers versions, never data).
func (b *Bao) call(ctx context.Context, c *openbao.Client, method, path string, in, out any) (int, string, error) {
	var rd io.Reader
	if in != nil {
		body, err := json.Marshal(in)
		if err != nil {
			return 0, "", err
		}
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Addr+"/v1/mounted/"+path, rd)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("X-Vault-Token", c.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("openbao: %s mounted/%s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK && out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<14)).Decode(out); err != nil {
			return 0, "", fmt.Errorf("openbao: %s mounted/%s: the answer does not decode: %w", method, path, err)
		}
		return resp.StatusCode, "", nil
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<14))
		return resp.StatusCode, "", nil
	}
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
	return resp.StatusCode, strings.TrimSpace(string(text)), nil
}
