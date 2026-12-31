package modelkeys

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const maxBody = 4 << 10

// Route serves both routes. Intent returns the dependencies of package intent
// (an error when catalyst-api has no Git or no informer cache, as on the
// mothership); Vault stores the plaintext; Repo is the fleet repository;
// NewKey makes a key.
//
// Create, in this order: the caller is a sovereign-admin (403 forbidden); the
// body is exactly {"name"} (400 bad-body; 422 invalid-request without a
// name); the Organization is a slug and the name a key name (422
// invalid-request); the dependencies exist
// (503 intent-not-configured); the registry file is read (absent is an empty
// registry; a file that is not the registry ConfigMap of the Organization or
// whose entries cannot be read is 500 registry-invalid, and nothing is
// written); the name has no entry (409 model-key-exists); the plaintext is
// created in OpenBao (409 secret-path-exists when the path holds a value: a
// DELETE of the name clears it; 503 openbao-not-configured when catalyst-api
// has no OpenBao address, 503 openbao-unavailable when OpenBao fails); the registry with
// the new entry is submitted, bound to the file as it was read. When the
// submit fails, the path just created is deleted again. Answer 202
// {"changeId","commit","id","name","secretPath"}.
//
// The Organization is not looked up, as the agent-token route does not look
// it up (docs/contracts/model-contract.md section 2): its slug names the
// namespace of the OpenBao path and the Organization of every usage event.
//
// Delete: the same first checks; then the registry file is read. A name
// with no entry has its OpenBao path deleted all the same, which clears what a
// failed Create left, and is answered 404 model-key-not-found (503
// openbao-not-configured or openbao-unavailable when that delete fails).
// Otherwise the registry without the entry is submitted (the file is deleted
// when no entry is left), and right after the commit the OpenBao path is
// deleted (503 openbao-unavailable naming the change when that fails): OpenBao
// no longer holds the key from then on, while the gateway accepts it until the
// cluster has applied the registry change.
// Answer 202 {"changeId","commit","name"}.
//
// A failure of the commit library: 409 conflict when the file moved since it
// was read; 503 git-unavailable; 500 git-failed otherwise.
type Route struct {
	Log    *slog.Logger
	Intent func() (intent.Deps, error)
	Vault  Vault
	Repo   gitwrite.Repo
	NewKey func() (string, error)
}

// New is the production Route: OpenBao at openbaoAddr, the fleet repository,
// keys from crypto/rand. It registers the Route's Issue, Revoke and Check as
// the issuer, revoker and checker of the keys of the child Sovereigns this one
// provisions (provisioner.SetModelKeyIssuer, SetModelKeyRevoker, SetModelKeyChecker),
// and the vault of the keys given for their installation (UseInstallKeys).
func New(log *slog.Logger, openbaoAddr string, deps func() (intent.Deps, error)) *Route {
	r := &Route{Log: log, Intent: deps, Vault: NewBao(openbaoAddr), Repo: lifecycle.FleetRepo, NewKey: RandomKey}
	provisioner.SetModelKeyIssuer(r.Issue)
	provisioner.SetModelKeyRevoker(r.Revoke)
	provisioner.SetModelKeyChecker(r.Check)
	UseInstallKeys()
	return r
}

// request is what both handlers have after their common checks.
type request struct {
	org, name string
	owner     string // the child Sovereign's FQDN, for Issue, Revoke and Check
	holder    string // the OwnerAnnotation of the registry as read
	deps      intent.Deps
	scope     gitwrite.Scope
	path      string
	author    gitwrite.Identity
	via       gitwrite.Via      // api for the routes, controller for Issue
	entries   map[string]string // the registry as read
	sha       string            // its blob SHA, or gitwrite.AbsentSHA
}

// Create handles POST /api/v1/organizations/{id}/model-keys.
func (r *Route) Create(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Name *string `json:"name"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxBody))
	dec.DisallowUnknownFields()
	if !r.authorised(w, req) {
		return
	}
	if err := dec.Decode(&body); err != nil {
		refuse(w, http.StatusBadRequest, "bad-body", "the body is {\"name\": \"<key name>\"}: "+err.Error())
		return
	}
	if body.Name == nil {
		refuse(w, http.StatusUnprocessableEntity, "invalid-request", "the body has no name")
		return
	}
	q, ok := r.open(w, req, *body.Name)
	if !ok {
		return
	}
	if _, taken := q.entries[q.name]; taken {
		refuse(w, http.StatusConflict, "model-key-exists", "Organization "+q.org+" has a model key "+q.name+"; DELETE it first")
		return
	}
	ctx := req.Context()
	key, err := r.NewKey()
	if err != nil {
		r.fail(w, http.StatusInternalServerError, "key-generation-failed", err)
		return
	}
	path := SecretPath(q.org, q.name)
	switch err := r.Vault.Store(ctx, path, map[string]string{SecretField: key}); {
	case errors.Is(err, ErrExists):
		refuse(w, http.StatusConflict, "secret-path-exists", "mounted/data/"+path+" already holds a value; DELETE the key "+q.name+" to clear it")
		return
	case err != nil:
		r.unavailable(w, err)
		return
	}
	id := gitwrite.NewChangeID() // a ULID
	q.entries[q.name] = EntryValue(Entry{KeyHash: Hash(key), Metadata: Metadata{Organization: q.org, Name: q.name, ID: id}})
	out, err := r.submit(ctx, q, "Add model key "+q.name)
	if err != nil {
		if derr := r.Vault.Erase(context.WithoutCancel(ctx), path); derr != nil {
			r.Log.Error("model key: the OpenBao path of a key whose registry commit failed is not deleted", "path", "mounted/data/"+path, "err", derr)
		}
		r.gitRefuse(w, err)
		return
	}
	r.Log.Info("model key issued", "organization", q.org, "name", q.name, "id", id, "changeId", out.ChangeID, "commit", out.Commit, "applied", out.Applied)
	writeJSON(w, http.StatusAccepted, map[string]string{"changeId": out.ChangeID, "commit": out.Commit, "id": id, "name": q.name, "secretPath": "mounted/data/" + path})
}

// Delete handles DELETE /api/v1/organizations/{id}/model-keys/{name}.
func (r *Route) Delete(w http.ResponseWriter, req *http.Request) {
	if !r.authorised(w, req) {
		return
	}
	q, ok := r.open(w, req, chi.URLParam(req, "name"))
	if !ok {
		return
	}
	ctx := req.Context()
	path := SecretPath(q.org, q.name)
	if _, held := q.entries[q.name]; !held {
		if err := r.Vault.Erase(ctx, path); err != nil {
			r.unavailable(w, err)
			return
		}
		refuse(w, http.StatusNotFound, "model-key-not-found", "Organization "+q.org+" has no model key "+q.name+"; mounted/data/"+path+" holds no value")
		return
	}
	delete(q.entries, q.name)
	out, err := r.submit(ctx, q, "Remove model key "+q.name)
	if err != nil {
		r.gitRefuse(w, err)
		return
	}
	if err := r.Vault.Erase(ctx, path); err != nil {
		r.Log.Error("model key: the registry entry is removed and the OpenBao path is not deleted", "path", "mounted/data/"+path, "changeId", out.ChangeID, "err", err)
		refuse(w, http.StatusServiceUnavailable, "openbao-unavailable", "the entry of "+q.name+" is removed by change "+out.ChangeID+", and mounted/data/"+path+" could not be deleted; send the DELETE again: "+err.Error())
		return
	}
	r.Log.Info("model key deleted", "organization", q.org, "name", q.name, "changeId", out.ChangeID, "commit", out.Commit, "applied", out.Applied)
	writeJSON(w, http.StatusAccepted, map[string]string{"changeId": out.ChangeID, "commit": out.Commit, "name": q.name})
}

func (r *Route) authorised(w http.ResponseWriter, req *http.Request) bool {
	if !lifecycle.SovereignAdmin(auth.ClaimsFromContext(req.Context())) {
		refuse(w, http.StatusForbidden, "forbidden", "model keys are issued and deleted by a sovereign-admin (tier admin or owner)")
		return false
	}
	return true
}

// open makes the common checks after the caller's and reads the registry.
func (r *Route) open(w http.ResponseWriter, req *http.Request, name string) (request, bool) {
	q := request{org: chi.URLParam(req, "id"), name: name, via: gitwrite.ViaAPI}
	if !ValidOrganization(q.org) {
		refuse(w, http.StatusUnprocessableEntity, "invalid-request", "the Organization is a slug of lower-case letters, digits and inner dashes, at most 63")
		return q, false
	}
	if IsChildOrganization(q.org) {
		refuse(w, http.StatusUnprocessableEntity, "invalid-request", "the Organization "+q.org+" is a child Sovereign's; its key is issued and revoked by provisioning")
		return q, false
	}
	if !ValidName(q.name) {
		refuse(w, http.StatusUnprocessableEntity, "invalid-request", "a key name is lower-case letters, digits and inner dashes, 1 to 40")
		return q, false
	}
	deps, err := r.deps()
	if err != nil {
		r.fail(w, http.StatusServiceUnavailable, "intent-not-configured", err)
		return q, false
	}
	q.deps, q.scope, q.path = deps, gitwrite.FleetIntent(deps.FQDN), RegistryPath(deps.FQDN, q.org)
	if claims := auth.ClaimsFromContext(req.Context()); claims != nil && claims.Email != "" {
		q.author = gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	}
	var invalid registryError
	switch err := r.read(req.Context(), &q); {
	case errors.As(err, &invalid):
		r.fail(w, http.StatusInternalServerError, "registry-invalid", err)
		return q, false
	case err != nil:
		r.gitRefuse(w, err)
		return q, false
	}
	return q, true
}

// deps returns the dependencies of package intent, an error when there are
// none or they lack the commit library or the informer cache.
func (r *Route) deps() (intent.Deps, error) {
	deps, err := r.Intent()
	if err == nil && (deps.Git == nil || deps.Cache == nil) {
		err = errors.New("the intent dependencies have no commit library or no informer cache")
	}
	return deps, err
}

// registryError is a registry file that is not the registry ConfigMap of its
// Organization or whose entries cannot be read.
type registryError struct{ err error }

func (e registryError) Error() string { return e.err.Error() }
func (e registryError) Unwrap() error { return e.err }

// read reads the registry file q.path into q.entries, its blob SHA into q.sha
// and its OwnerAnnotation into q.holder; an absent file is an empty registry
// with gitwrite.AbsentSHA.
func (r *Route) read(ctx context.Context, q *request) error {
	content, sha, err := q.deps.Git.Read(ctx, q.scope, r.Repo, q.path)
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		q.entries, q.sha, q.holder = map[string]string{}, gitwrite.AbsentSHA, ""
		return nil
	case err != nil:
		return err
	}
	if q.entries, err = ParseRegistry(q.org, content); err != nil {
		return registryError{err}
	}
	q.sha, q.holder = sha, RegistryOwner(content)
	return nil
}

// submit commits the registry q.entries, bound to the file as it was read: an
// upsert, or the delete of the file when no entry is left.
func (r *Route) submit(ctx context.Context, q request, summary string) (intent.Outcome, error) {
	trailers := map[string]string{"Organization": q.org}
	pathOf := func(*unstructured.Unstructured) string { return q.path }
	if len(q.entries) == 0 {
		target := intent.Target{APIVersion: "v1", Kind: "ConfigMap", Namespace: RegistryNamespace, Name: RegistryName(q.org), Path: q.path, Op: gitwrite.OpDelete}
		return intent.Submit(ctx, q.deps, q.scope, r.Repo, nil, []intent.Target{target}, nil, summary, q.author, q.via, q.sha, trailers)
	}
	return intent.Submit(ctx, q.deps, q.scope, r.Repo, []*unstructured.Unstructured{Registry(q.org, q.owner, q.entries)}, nil, pathOf, summary, q.author, q.via, q.sha, trailers)
}

func (r *Route) gitRefuse(w http.ResponseWriter, err error) {
	var schema *intent.SchemaError
	switch {
	case gitwrite.IsConflict(err):
		refuse(w, http.StatusConflict, "conflict", "the registry changed since it was read; send the request again")
	case errors.Is(err, gitwrite.ErrUnavailable):
		r.fail(w, http.StatusServiceUnavailable, "git-unavailable", err)
	case errors.As(err, &schema):
		r.fail(w, http.StatusUnprocessableEntity, "schema-invalid", err)
	default:
		r.fail(w, http.StatusInternalServerError, "git-failed", err)
	}
}

func (r *Route) unavailable(w http.ResponseWriter, err error) {
	code := "openbao-unavailable"
	if errors.Is(err, ErrNotConfigured) {
		code = "openbao-not-configured"
	}
	r.fail(w, http.StatusServiceUnavailable, code, err)
}

func (r *Route) fail(w http.ResponseWriter, status int, code string, err error) {
	r.Log.Error("model key: "+code, "err", err)
	refuse(w, status, code, err.Error())
}

func refuse(w http.ResponseWriter, status int, code, detail string) {
	writeJSON(w, status, map[string]string{"error": code, "detail": detail})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
