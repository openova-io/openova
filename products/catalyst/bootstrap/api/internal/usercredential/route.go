package usercredential

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// MaxBody is the largest body the route reads, in bytes.
const MaxBody = 64 << 10

var (
	// labelRE is a DNS label: an Organization slug (also the Organization's
	// namespace) or an Application name.
	labelRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	// nameRE is a credential name: 1 to 40 characters of a DNS label.
	nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,38}[a-z0-9])?$`)
)

// Route serves the PUT. Vault stores the value.
//
// Put, in this order: the Organization is a slug (400 invalid-organization),
// the Application a DNS label (400 invalid-application), the name a credential
// name (400 invalid-name); the caller manages the Organization (403
// forbidden): a sovereign-admin, or an Organization-scoped session of that
// Organization (which OrgScopeGuard refuses first, for now), never an agent
// token; the body is exactly {"value": "<text>"} of at most MaxBody bytes (413
// body-too-large, 400 invalid-body) with a value that is not empty (400
// empty-value); the value is written (503 openbao-not-configured when
// catalyst-api has no OpenBao address, 503 openbao-unavailable when OpenBao
// fails). Answer 200 {"organization","application","name","path"}: never the value.
//
// The Application is not looked up: the path is per Organization, so every
// Application of the Organization names the same credential by its name.
type Route struct {
	Log   *slog.Logger
	Vault Vault
}

// New is the production Route: OpenBao at openbaoAddr.
func New(log *slog.Logger, openbaoAddr string) *Route {
	return &Route{Log: log, Vault: NewBao(openbaoAddr)}
}

// Put handles PUT /api/v1/organizations/{org}/applications/{app}/credentials/{name}.
func (r *Route) Put(w http.ResponseWriter, req *http.Request) {
	org, app, name := chi.URLParam(req, "org"), chi.URLParam(req, "app"), chi.URLParam(req, "name")
	switch {
	case !labelRE.MatchString(org):
		refuse(w, http.StatusBadRequest, "invalid-organization", "the Organization is a slug of 1 to 63 lower-case letters, digits and dashes")
		return
	case !labelRE.MatchString(app):
		refuse(w, http.StatusBadRequest, "invalid-application", "the Application is a name of 1 to 63 lower-case letters, digits and dashes")
		return
	case !nameRE.MatchString(name):
		refuse(w, http.StatusBadRequest, "invalid-name", "the credential name is 1 to 40 lower-case letters, digits and dashes, starting and ending with a letter or digit")
		return
	}
	claims := auth.ClaimsFromContext(req.Context())
	if !Manages(claims, org) {
		refuse(w, http.StatusForbidden, "forbidden", "only a sovereign-admin or a manager of Organization "+org+" stores its credentials")
		return
	}
	value, status, code, detail := readValue(w, req)
	if code != "" {
		refuse(w, status, code, detail)
		return
	}
	path := Path(org, name)
	if err := r.Vault.Put(req.Context(), path, map[string]any{Field: value}); err != nil {
		code, detail := "openbao-unavailable", "OpenBao did not store the credential; send the request again"
		if errors.Is(err, ErrNotConfigured) {
			code, detail = "openbao-not-configured", "this catalyst-api has no OpenBao address, so it stores no credential"
		}
		r.Log.Error("user credential: "+code, "organization", org, "application", app, "name", name, "path", Mount+"/data/"+path, "err", err)
		refuse(w, http.StatusServiceUnavailable, code, detail)
		return
	}
	r.Log.Info("user credential stored", "organization", org, "application", app, "name", name, "path", Mount+"/data/"+path, "by", claims.Email)
	writeJSON(w, http.StatusOK, map[string]string{"organization": org, "application": app, "name": name, "path": Mount + "/data/" + path})
}

// Manages reports whether claims may store a credential of Organization org:
// an Organization-scoped session only for its own Organization, an agent token
// never, any other session when it is a sovereign-admin.
func Manages(claims *auth.Claims, org string) bool {
	switch {
	case claims == nil, strings.EqualFold(strings.TrimSpace(claims.Typ), "agent"):
		return false
	case auth.ClaimsAreOrgScoped(claims):
		return strings.EqualFold(strings.TrimSpace(claims.Org), org)
	}
	return lifecycle.SovereignAdmin(claims)
}

// readValue reads the body {"value": "<text>"}: the value, or the status, code
// and detail of the refusal. No detail holds a part of the body.
func readValue(w http.ResponseWriter, req *http.Request) (value string, status int, code, detail string) {
	var body struct {
		Value *string `json:"value"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, MaxBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(&body)
	if err == nil {
		// One object and nothing after it but blanks.
		if err = dec.Decode(&struct{}{}); errors.Is(err, io.EOF) {
			err = nil
		} else if err == nil {
			err = errors.New("data after the object")
		}
	}
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return "", http.StatusRequestEntityTooLarge, "body-too-large", "the body is larger than " + strconv.Itoa(MaxBody) + " bytes"
	case err != nil, body.Value == nil:
		return "", http.StatusBadRequest, "invalid-body", "the body is exactly {\"value\": \"<credential>\"}"
	case *body.Value == "":
		return "", http.StatusBadRequest, "empty-value", "the value is empty; send the credential"
	}
	return *body.Value, 0, "", ""
}

func refuse(w http.ResponseWriter, status int, code, detail string) {
	writeJSON(w, status, map[string]string{"error": code, "detail": detail})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
