// Package modelsim serves the simulation credential routes of catalyst-api
// (AIP-160, docs/adr/0030-model-plane.md M5). The simulation back end is Axon
// (products/axon, kit slot 82); its credential document is the provider
// tool's credential file.
//
//	PUT /api/v1/sovereign/simulation-credential  body: the document; stores it
//	GET /api/v1/sovereign/simulation-credential  the stored version and Axon's state
//
// Both are for a sovereign-admin (lifecycle.SovereignAdmin). The document goes
// to OpenBao only: key document of mounted/data/axon/sa/axon/model-credential/e1,
// the path the Secrets Store CSI driver mounts into the Axon Pod. No Secret
// object, file or log line holds it. catalyst-api logs in with the auth role
// producer-catalyst-api of bp-openbao (create and update on that path, read
// of its metadata, never a read of the value), with the ServiceAccount token
// of audience openbao projected at TokenFile.
//
// The route checks the shape of the document: a JSON object with at least one
// member that is a login object, whose accessToken and refreshToken are
// non-empty strings and whose expiresAt is a whole number of milliseconds
// above zero. The member's name is not written here: guard G2 of
// scripts/check-agent-plane.py holds it to the one reader of the document,
// products/axon/src/credential.ts. The write carries check-and-set with the
// version read from the metadata just before it, so a write-back of Axon in
// between is answered 409 and not overwritten. Axon reads the document when
// it starts: a stored document is in use from Axon's next start.
//
// GET reads the metadata (current_version, updated_time; version 0 when
// OpenBao has no document at the path) and the credential object of Axon's
// GET /stats on its admin port. Any source that cannot be read is a 503 that
// names it; the route never answers with a part of the state.
package modelsim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

const (
	// KVPath is the document's path below the mount mounted/ (data/ or metadata/ follows the mount).
	KVPath = "axon/sa/axon/model-credential/e1"
	// DocumentKey is the key of the OpenBao document that holds the credential document.
	DocumentKey = "document"
	// Role is the OpenBao Kubernetes auth role of catalyst-api's producer identity (bp-openbao values producers).
	Role = "producer-catalyst-api"
	// TokenFile is the projected ServiceAccount token of audience openbao that Role requires.
	TokenFile = "/var/run/secrets/openova-token/token" //nolint:gosec // G101: a file path, not a credential
	// StatsURL is Axon's admin port; its CiliumNetworkPolicy admits catalyst-api alone there.
	StatsURL = "http://axon.axon.svc.cluster.local:3001/stats"
	maxBody  = 64 << 10
)

// States are the states of Axon's credential owner (CredentialState in products/axon/src/credential.ts).
var States = []string{"absent", "valid", "expired", "rejected", "conflict"}

var (
	errCAS           = errors.New("the document changed since its version was read")
	errNotConfigured = errors.New("CATALYST_OPENBAO_ADDR is not set")
)

// Route serves both routes. OpenBao "" (CATALYST_OPENBAO_ADDR unset, as on
// the mothership) answers 503 openbao-not-configured; any other failure of
// OpenBao 503 openbao-unavailable, of Axon 503 axon-unavailable.
type Route struct {
	Log       *slog.Logger
	OpenBao   string
	TokenFile string
	StatsURL  string
	HTTP      *http.Client
}

// New is the production Route.
func New(log *slog.Logger, openbaoAddr string) *Route {
	return &Route{Log: log, OpenBao: strings.TrimRight(strings.TrimSpace(openbaoAddr), "/"), TokenFile: TokenFile,
		StatsURL: StatsURL, HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// Axon is the credential object of Axon's /stats.
type Axon struct {
	State            string `json:"state"`
	ExpiresAt        string `json:"expiresAt,omitempty"`
	LastRefreshAt    string `json:"lastRefreshAt,omitempty"`
	LastPersistAt    string `json:"lastPersistAt,omitempty"`
	LastPersistError string `json:"lastPersistError,omitempty"`
}

// Document returns body compacted when it is a credential document, otherwise an error that says why.
func Document(body []byte) ([]byte, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil || root == nil {
		return nil, errors.New("the document is not a JSON object")
	}
	for _, member := range root {
		var login map[string]json.RawMessage // exact names: encoding/json matches struct fields in any case
		var access, refresh string
		if json.Unmarshal(member, &login) != nil || json.Unmarshal(login["accessToken"], &access) != nil ||
			json.Unmarshal(login["refreshToken"], &refresh) != nil || access == "" || refresh == "" {
			continue
		}
		if n, err := strconv.ParseInt(string(login["expiresAt"]), 10, 64); err == nil && n > 0 {
			var out bytes.Buffer
			if err := json.Compact(&out, body); err != nil {
				return nil, err
			}
			return out.Bytes(), nil
		}
	}
	return nil, errors.New("no member of the document is a login object with accessToken, refreshToken and expiresAt (milliseconds)")
}

// Put handles PUT /api/v1/sovereign/simulation-credential.
func (r *Route) Put(w http.ResponseWriter, req *http.Request) {
	claims := auth.ClaimsFromContext(req.Context())
	if !lifecycle.SovereignAdmin(claims) {
		refuse(w, http.StatusForbidden, "forbidden", "the simulation credential is set by a sovereign-admin (tier admin or owner)")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxBody))
	if err != nil {
		refuse(w, http.StatusBadRequest, "bad-body", "the body is read whole and is at most 64 KiB: "+err.Error())
		return
	}
	doc, err := Document(body)
	if err != nil {
		refuse(w, http.StatusUnprocessableEntity, "not-a-credential-document", err.Error())
		return
	}
	ctx := req.Context()
	bao, err := r.login(ctx)
	if err != nil {
		r.unavailable(w, "openbao-unavailable", err)
		return
	}
	version, _, err := metadata(ctx, bao)
	var next int
	if err == nil {
		next, err = write(ctx, bao, version, doc)
	}
	switch {
	case errors.Is(err, errCAS):
		refuse(w, http.StatusConflict, "version-moved", fmt.Sprintf("version %d of the document is no longer the current one; send the request again", version))
	case err != nil:
		r.unavailable(w, "openbao-unavailable", err)
	default:
		r.Log.Info("simulation credential stored in OpenBao", "path", "mounted/data/"+KVPath, "version", next, "by", claims.Email)
		writeJSON(w, http.StatusOK, map[string]any{"stored": map[string]any{"version": next}})
	}
}

// Status handles GET /api/v1/sovereign/simulation-credential.
func (r *Route) Status(w http.ResponseWriter, req *http.Request) {
	if !lifecycle.SovereignAdmin(auth.ClaimsFromContext(req.Context())) {
		refuse(w, http.StatusForbidden, "forbidden", "the simulation credential is read by a sovereign-admin (tier admin or owner)")
		return
	}
	ctx := req.Context()
	bao, err := r.login(ctx)
	var version int
	var updated string
	if err == nil {
		version, updated, err = metadata(ctx, bao)
	}
	if err != nil {
		r.unavailable(w, "openbao-unavailable", err)
		return
	}
	axon, err := r.axon(ctx)
	if err != nil {
		r.unavailable(w, "axon-unavailable", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stored": map[string]any{"version": version, "updatedAt": updated}, "axon": axon})
}

func (r *Route) login(ctx context.Context) (*openbao.Client, error) {
	if r.OpenBao == "" {
		return nil, errNotConfigured
	}
	c := openbao.New(r.OpenBao, "")
	c.HTTP = r.HTTP
	if _, err := c.LoginKubernetes(ctx, "kubernetes", Role, r.TokenFile); err != nil {
		return nil, err
	}
	return c, nil
}

// call sends one request with the OpenBao token and decodes a 200 answer into out.
func call(ctx context.Context, c *openbao.Client, method, path string, in, out any) (int, string, error) {
	var rd io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, "", err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Addr+"/v1/mounted/"+path, rd)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("X-Vault-Token", c.Token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("openbao: %s mounted/%s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
	if resp.StatusCode == http.StatusOK {
		return resp.StatusCode, "", json.Unmarshal(b, out)
	}
	return resp.StatusCode, strings.TrimSpace(string(b)), nil
}

// metadata returns the current version and its time; version 0 when OpenBao has no document there.
func metadata(ctx context.Context, c *openbao.Client) (int, string, error) {
	var m struct {
		Data struct {
			CurrentVersion *int   `json:"current_version"`
			UpdatedTime    string `json:"updated_time"`
		} `json:"data"`
	}
	code, text, err := call(ctx, c, http.MethodGet, "metadata/"+KVPath, nil, &m)
	switch {
	case err != nil:
		return 0, "", err
	case code == http.StatusNotFound:
		return 0, "", nil
	case code != http.StatusOK:
		return 0, "", fmt.Errorf("openbao: read mounted/metadata/%s: status %d: %s", KVPath, code, text)
	case m.Data.CurrentVersion == nil:
		return 0, "", fmt.Errorf("openbao: mounted/metadata/%s has no current_version", KVPath)
	}
	return *m.Data.CurrentVersion, m.Data.UpdatedTime, nil
}

// write stores doc with check-and-set on version and returns the new version.
func write(ctx context.Context, c *openbao.Client, version int, doc []byte) (int, error) {
	var w struct {
		Data struct {
			Version *int `json:"version"`
		} `json:"data"`
	}
	in := map[string]any{"options": map[string]int{"cas": version}, "data": map[string]string{DocumentKey: string(doc)}}
	code, text, err := call(ctx, c, http.MethodPost, "data/"+KVPath, in, &w)
	switch {
	case err != nil:
		return 0, err
	case code == http.StatusBadRequest && strings.Contains(text, "check-and-set"):
		return 0, errCAS
	case code != http.StatusOK:
		return 0, fmt.Errorf("openbao: write mounted/data/%s: status %d: %s", KVPath, code, text)
	case w.Data.Version == nil:
		return 0, fmt.Errorf("openbao: the write of mounted/data/%s returned no version", KVPath)
	}
	return *w.Data.Version, nil
}

func (r *Route) axon(ctx context.Context) (Axon, error) {
	var stats struct {
		Credential *Axon `json:"credential"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.StatsURL, nil)
	if err != nil {
		return Axon{}, err
	}
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return Axon{}, fmt.Errorf("axon: GET /stats: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return Axon{}, fmt.Errorf("axon: GET /stats: status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&stats); err != nil {
		return Axon{}, fmt.Errorf("axon: GET /stats: %w", err)
	}
	if stats.Credential == nil || !slices.Contains(States, stats.Credential.State) {
		return Axon{}, errors.New("axon: GET /stats has no credential with a state of the credential owner")
	}
	return *stats.Credential, nil
}

func (r *Route) unavailable(w http.ResponseWriter, code string, err error) {
	if errors.Is(err, errNotConfigured) {
		code = "openbao-not-configured"
	}
	r.Log.Error("simulation credential: "+code, "err", err)
	refuse(w, http.StatusServiceUnavailable, code, err.Error())
}

func refuse(w http.ResponseWriter, status int, code, detail string) {
	writeJSON(w, status, map[string]string{"error": code, "detail": detail})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
