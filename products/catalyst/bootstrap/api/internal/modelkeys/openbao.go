package modelkeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// Bao is the Vault of a Sovereign: every call logs in with Role and the token at TokenFile.
type Bao struct {
	Addr      string
	TokenFile string
	HTTP      *http.Client
}

// NewBao is the production Bao for the OpenBao address addr ("" answers ErrNotConfigured).
func NewBao(addr string) *Bao {
	return &Bao{Addr: strings.TrimRight(strings.TrimSpace(addr), "/"), TokenFile: TokenFile, HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// Store handles a POST of mounted/data/<path> with options.cas 0.
func (b *Bao) Store(ctx context.Context, path string, data map[string]string) error {
	c, err := b.login(ctx)
	if err != nil {
		return err
	}
	code, text, err := b.call(ctx, c, http.MethodPost, "data/"+path, map[string]any{"options": map[string]int{"cas": 0}, "data": data})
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

// Erase handles a DELETE of mounted/metadata/<path>.
func (b *Bao) Erase(ctx context.Context, path string) error {
	c, err := b.login(ctx)
	if err != nil {
		return err
	}
	code, text, err := b.call(ctx, c, http.MethodDelete, "metadata/"+path, nil)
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
	if _, err := c.LoginKubernetes(ctx, "kubernetes", Role, b.TokenFile); err != nil {
		return nil, err
	}
	return c, nil
}

// call sends one request below mounted/ with the OpenBao token; it returns the
// status and, for any answer but 200 and 204, the start of the body. No body
// of an answer holds a value: the producer role cannot read one.
func (b *Bao) call(ctx context.Context, c *openbao.Client, method, path string, in any) (int, string, error) {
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
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<14))
		return resp.StatusCode, "", nil
	}
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
	return resp.StatusCode, strings.TrimSpace(string(text)), nil
}
