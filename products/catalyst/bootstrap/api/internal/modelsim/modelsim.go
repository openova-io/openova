// Package modelsim serves the simulation credential routes of catalyst-api
// (AIP-160, docs/adr/0030-model-plane.md M5). The simulation back end is Axon
// (products/axon, kit slot 82); its credential document is the provider
// tool's credential file, or one that holds a key of the provider's API.
//
//	PUT /api/v1/sovereign/simulation-credential[?login=eN]  body: the document; stores it
//	GET /api/v1/sovereign/simulation-credential[?login=eN]  the stored version and Axon's state
//
// Both are for a sovereign-admin (lifecycle.SovereignAdmin). login names one of
// the logins of Axon's pool (axon.logins of kit slot 82); without it the login
// is e1. Any other query is refused, also an empty one after a "?" and one with
// an access_token (no event stream is read here), so that a misspelt request
// never replaces the document of e1. A refusal never repeats the query, which
// could hold a token.
//
// The document goes to OpenBao only: key document of
// mounted/data/axon/sa/axon/model-credential/eN, the path the Secrets Store CSI
// driver mounts into the Axon Pod. No Secret object, file or log line holds it.
// catalyst-api logs in with the auth role producer-catalyst-api of bp-openbao
// (create and update on those paths, read of their metadata, never a read of a
// value), with the ServiceAccount token of audience openbao projected at
// TokenFile.
//
// The route checks the shape of the document: a JSON object that holds a key
// under apiKey (checkKey has its rules), or with at least one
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
// GET /stats on its admin port: that of the login a request names, and without
// a name Axon's summary of its pool. An Axon that reports no pool serves e1
// alone. A login that Axon does not serve is a 404 with the stored version.
// Any source that cannot be read is a 503 that names it; the route never
// answers with a part of the state.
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
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

const (
	// KVDir is the home of the documents below the mount mounted/ (data/ or metadata/ follows the mount); login eN has eN there.
	KVDir = "axon/sa/axon/model-credential/"
	// DefaultLogin is the login of a request that names none.
	DefaultLogin = "e1"
	// DocumentKey is the key of the OpenBao document that holds the credential document.
	DocumentKey = "document"
	// Role is the OpenBao Kubernetes auth role of catalyst-api's producer identity (bp-openbao values producers).
	Role = "producer-catalyst-api"
	// TokenFile is the projected ServiceAccount token of audience openbao that Role requires.
	TokenFile = "/var/run/secrets/openova-token/token" //nolint:gosec // G101: a file path, not a credential
	// StatsURL is Axon's admin port; its CiliumNetworkPolicy admits catalyst-api alone there.
	StatsURL = "http://axon.axon.svc.cluster.local:3001/stats"
	maxBody  = 64 << 10

	// keyMember is the member that makes a document one of a key, whatever else it holds (KEY_MEMBER in products/axon/src/credential.ts).
	keyMember = "apiKey"
)

// States are the states of Axon's credential owner (CredentialState in products/axon/src/credential.ts).
var States = []string{"absent", "valid", "expired", "rejected", "conflict"}

// loginQuery is the one query the route takes; the name has the form of axon.logins (products/axon/chart/templates/_helpers.tpl).
var loginQuery = regexp.MustCompile(`^login=(e[1-9][0-9]{0,2})$`)

// The forms of a key's members: the key becomes a header of a request and the region a part of a host name.
var (
	keyForm       = regexp.MustCompile(`^[\x21-\x7e]+$`)
	regionForm    = regexp.MustCompile(`^[a-z]{2,}(-[a-z]+)+-[0-9]+$`)
	workspaceForm = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

var (
	errCAS           = errors.New("the document changed since its version was read")
	errNotServed     = errors.New("axon does not serve this login")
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
		StatsURL: StatsURL, HTTP: openbao.HTTPClient()}
}

// Axon is the credential object of Axon's /stats.
type Axon struct {
	State            string `json:"state"`
	ExpiresAt        string `json:"expiresAt,omitempty"`
	LastRefreshAt    string `json:"lastRefreshAt,omitempty"`
	LastPersistAt    string `json:"lastPersistAt,omitempty"`
	LastPersistError string `json:"lastPersistError,omitempty"`
}

// poolLogin is one login of the pool in Axon's /stats.
type poolLogin struct {
	Name       string `json:"name"`
	Credential *Axon  `json:"credential"`
}

// checkKey says what is wrong with the key of a document, by the rules of keyOf in products/axon/src/credential.ts:
// what passes here is read there. It never quotes a value.
func checkKey(member json.RawMessage) error {
	var key map[string]json.RawMessage
	if err := json.Unmarshal(member, &key); err != nil || key == nil {
		return errors.New("apiKey is no object with a member key")
	}
	text := func(name string) string { // "" for one that is missing or no text
		var s string
		_ = json.Unmarshal(key[name], &s)
		return s
	}
	if !keyForm.MatchString(strings.Trim(text("key"), " \t\r\n")) {
		return errors.New("apiKey.key is missing or has a character no key has")
	}
	if _, named := key["platform"]; !named || text("platform") == "anthropic" {
		return nil
	}
	switch {
	case text("platform") != "aws":
		return errors.New("apiKey.platform is neither anthropic nor aws")
	case !regionForm.MatchString(text("region")):
		return errors.New("apiKey.region is missing or is no region of AWS")
	case !workspaceForm.MatchString(text("workspaceId")):
		return errors.New("apiKey.workspaceId is missing or malformed")
	}
	return nil
}

func compact(body []byte) ([]byte, error) {
	var out bytes.Buffer
	err := json.Compact(&out, body)
	return out.Bytes(), err
}

// Document returns body compacted when it is a credential document, otherwise an error that says why.
func Document(body []byte) ([]byte, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil || root == nil {
		return nil, errors.New("the document is not a JSON object")
	}
	if member, ok := root[keyMember]; ok {
		if err := checkKey(member); err != nil {
			return nil, err
		}
		return compact(body)
	}
	for _, member := range root {
		var login map[string]json.RawMessage // exact names: encoding/json matches struct fields in any case
		var access, refresh string
		if json.Unmarshal(member, &login) != nil || json.Unmarshal(login["accessToken"], &access) != nil ||
			json.Unmarshal(login["refreshToken"], &refresh) != nil || access == "" || refresh == "" {
			continue
		}
		if n, err := strconv.ParseInt(string(login["expiresAt"]), 10, 64); err == nil && n > 0 {
			return compact(body)
		}
	}
	return nil, errors.New("the document has neither an apiKey nor a login object with accessToken, refreshToken and expiresAt (milliseconds)")
}

// loginOf returns the login that the query names, "" when there is no query.
func loginOf(req *http.Request) (string, error) {
	if req.URL.RawQuery == "" && !req.URL.ForceQuery {
		return "", nil
	}
	m := loginQuery.FindStringSubmatch(req.URL.RawQuery)
	if m == nil {
		return "", errors.New("the query is login= and the name of one login (e1, e2 and so on), or there is none")
	}
	return m[1], nil
}

// pathOf is the document's path of a login that loginOf returned.
func pathOf(login string) string {
	if login == "" {
		login = DefaultLogin
	}
	return KVDir + login
}

// Put handles PUT /api/v1/sovereign/simulation-credential.
func (r *Route) Put(w http.ResponseWriter, req *http.Request) {
	claims := auth.ClaimsFromContext(req.Context())
	if !lifecycle.SovereignAdmin(claims) {
		refuse(w, http.StatusForbidden, "forbidden", "the simulation credential is set by a sovereign-admin (tier admin or owner)")
		return
	}
	login, err := loginOf(req)
	if err != nil {
		refuse(w, http.StatusBadRequest, "invalid-login", err.Error())
		return
	}
	path := pathOf(login)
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
	version, _, err := metadata(ctx, bao, path)
	var next int
	if err == nil {
		next, err = write(ctx, bao, path, version, doc)
	}
	switch {
	case errors.Is(err, errCAS):
		refuse(w, http.StatusConflict, "version-moved", fmt.Sprintf("version %d of the document is no longer the current one; send the request again", version))
	case err != nil:
		r.unavailable(w, "openbao-unavailable", err)
	default:
		r.Log.Info("simulation credential stored in OpenBao", "path", "mounted/data/"+path, "version", next, "by", claims.Email)
		writeJSON(w, http.StatusOK, map[string]any{"stored": map[string]any{"version": next}})
	}
}

// Status handles GET /api/v1/sovereign/simulation-credential.
func (r *Route) Status(w http.ResponseWriter, req *http.Request) {
	if !lifecycle.SovereignAdmin(auth.ClaimsFromContext(req.Context())) {
		refuse(w, http.StatusForbidden, "forbidden", "the simulation credential is read by a sovereign-admin (tier admin or owner)")
		return
	}
	login, err := loginOf(req)
	if err != nil {
		refuse(w, http.StatusBadRequest, "invalid-login", err.Error())
		return
	}
	ctx := req.Context()
	bao, err := r.login(ctx)
	var version int
	var updated string
	if err == nil {
		version, updated, err = metadata(ctx, bao, pathOf(login))
	}
	if err != nil {
		r.unavailable(w, "openbao-unavailable", err)
		return
	}
	axon, err := r.axon(ctx, login)
	if errors.Is(err, errNotServed) {
		refuse(w, http.StatusNotFound, "login-not-served", fmt.Sprintf("%v: list %s in axon.logins of kit slot 82; OpenBao holds version %d of its document", err, login, version))
		return
	}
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
func metadata(ctx context.Context, c *openbao.Client, path string) (int, string, error) {
	var m struct {
		Data struct {
			CurrentVersion *int   `json:"current_version"`
			UpdatedTime    string `json:"updated_time"`
		} `json:"data"`
	}
	code, text, err := call(ctx, c, http.MethodGet, "metadata/"+path, nil, &m)
	switch {
	case err != nil:
		return 0, "", err
	case code == http.StatusNotFound:
		return 0, "", nil
	case code != http.StatusOK:
		return 0, "", fmt.Errorf("openbao: read mounted/metadata/%s: status %d: %s", path, code, text)
	case m.Data.CurrentVersion == nil:
		return 0, "", fmt.Errorf("openbao: mounted/metadata/%s has no current_version", path)
	}
	return *m.Data.CurrentVersion, m.Data.UpdatedTime, nil
}

// write stores doc with check-and-set on version and returns the new version.
func write(ctx context.Context, c *openbao.Client, path string, version int, doc []byte) (int, error) {
	var w struct {
		Data struct {
			Version *int `json:"version"`
		} `json:"data"`
	}
	in := map[string]any{"options": map[string]int{"cas": version}, "data": map[string]string{DocumentKey: string(doc)}}
	code, text, err := call(ctx, c, http.MethodPost, "data/"+path, in, &w)
	switch {
	case err != nil:
		return 0, err
	case code == http.StatusBadRequest && strings.Contains(text, "check-and-set"):
		return 0, errCAS
	case code != http.StatusOK:
		return 0, fmt.Errorf("openbao: write mounted/data/%s: status %d: %s", path, code, text)
	case w.Data.Version == nil:
		return 0, fmt.Errorf("openbao: the write of mounted/data/%s returned no version", path)
	}
	return *w.Data.Version, nil
}

// axon returns the credential object of login, and Axon's summary of its pool when login is "".
func (r *Route) axon(ctx context.Context, login string) (Axon, error) {
	var stats struct {
		Credential *Axon `json:"credential"`
		Pool       *struct {
			Logins []poolLogin `json:"logins"`
		} `json:"pool"`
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
	credential := stats.Credential
	switch {
	case login == "":
	case stats.Pool == nil && login != DefaultLogin:
		return Axon{}, errNotServed
	case stats.Pool != nil:
		i := slices.IndexFunc(stats.Pool.Logins, func(l poolLogin) bool { return l.Name == login })
		if i < 0 {
			return Axon{}, errNotServed
		}
		credential = stats.Pool.Logins[i].Credential
	}
	if credential == nil || !slices.Contains(States, credential.State) {
		return Axon{}, errors.New("axon: GET /stats has no credential with a state of the credential owner")
	}
	return *credential, nil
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
