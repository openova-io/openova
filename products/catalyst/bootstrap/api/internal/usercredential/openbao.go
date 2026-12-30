// Package usercredential serves PUT
// /api/v1/organizations/{org}/applications/{app}/credentials/{name}: a
// sovereign-admin stores a credential that a person supplies (a database
// password, a Git token) in OpenBao, at mounted/data/<org>/shared/user-<name>/e1,
// through the producer identity of catalyst-api. A second PUT of the same name
// replaces the value (a new KV version at the same path). The value is never
// answered, never logged and never committed to Git. Sovereign-admin only, for
// now: OrgScopeGuard refuses an Organization manager first (found/PRD-308.md).
//
// Writers of the path: this package only (catalyst-api, producer role
// producer-catalyst-api, whose pattern "+/shared/user-*" bp-openbao grants).
// Readers: the connector port of an Application (its git and credential
// schema) reads the field Field of the path; no route of catalyst-api reads it
// back, and the producer role cannot read it.
package usercredential

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

const (
	// Mount is the KV version 2 mount of the Organization paths.
	Mount = "mounted"
	// Field is the one key of the data at a credential path: the value.
	Field = "value"
	// Epoch is the epoch segment of a credential path. A replace is a new
	// KV version at the same path, so the epoch stays 1.
	Epoch = "e1"
	// Role is the OpenBao Kubernetes auth role of catalyst-api's producer identity (bp-openbao values producers).
	Role = modelkeys.Role
	// TokenFile is the projected ServiceAccount token (audience openbao) whose mount openbao-token-projected.sh pins.
	TokenFile = intent.RobotTokenFile
)

// ErrNotConfigured is OpenBao without an address (CATALYST_OPENBAO_ADDR unset, as on the mothership).
var ErrNotConfigured = errors.New("CATALYST_OPENBAO_ADDR is not set")

// Error is an OpenBao call that failed: the call and the HTTP status, never the
// answer's body, which may echo what was sent (a login's token, a write's value).
type Error struct {
	Op     string
	Status int
}

func (e *Error) Error() string { return "openbao: " + e.Op + ": status " + strconv.Itoa(e.Status) }

// Path is the path below the mount Mount of the credential name of the
// Organization org: its namespace is the Organization slug.
func Path(org, name string) string {
	return org + "/shared/user-" + name + "/" + Epoch
}

// Vault stores a value. path is below the mount Mount.
type Vault interface {
	// Put creates or replaces the data at path. No error holds a part of data.
	Put(ctx context.Context, path string, data map[string]any) error
}

// Bao is the Vault of a Sovereign: every call logs in with Role and the token at TokenFile.
type Bao struct {
	Addr      string
	TokenFile string
	HTTP      *http.Client
}

// NewBao is the production Bao for the OpenBao address addr ("" answers ErrNotConfigured).
func NewBao(addr string) *Bao {
	return &Bao{Addr: strings.TrimRight(strings.TrimSpace(addr), "/"), TokenFile: TokenFile, HTTP: openbao.HTTPClient()}
}

// Put logs in and writes data at Mount/data/<path>, without check-and-set.
func (b *Bao) Put(ctx context.Context, path string, data map[string]any) error {
	if b.Addr == "" {
		return ErrNotConfigured
	}
	jwt, err := os.ReadFile(b.TokenFile)
	if err != nil {
		return fmt.Errorf("openbao: read the ServiceAccount token: %w", err)
	}
	var login struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	op := "kubernetes login as " + Role
	if err := b.post(ctx, op, "auth/kubernetes/login", "", map[string]string{"jwt": strings.TrimSpace(string(jwt)), "role": Role}, &login); err != nil {
		return err
	}
	if login.Auth.ClientToken == "" {
		return &Error{Op: op + " answered no token", Status: http.StatusOK}
	}
	return b.post(ctx, "write "+Mount+"/data/"+path, Mount+"/data/"+path, login.Auth.ClientToken, map[string]any{"data": data}, nil)
}

// post sends body to /v1/<at> and decodes a 200 answer into out. Any other
// status is an *Error, and the answer's body is not read.
func (b *Bao) post(ctx context.Context, op, at, token string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return &Error{Op: op + ": the request is no JSON"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.Addr+"/v1/"+at, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("openbao: %s: %w", op, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	resp, err := b.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("openbao: %s: %w", op, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return &Error{Op: op, Status: resp.StatusCode}
	}
	if out != nil && json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out) != nil {
		return &Error{Op: op + " answered no JSON", Status: resp.StatusCode}
	}
	return nil
}
