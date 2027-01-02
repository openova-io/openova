// Package agentproject keeps the changes of an agent whose token is limited
// to a project (the claim project, internal/agenttoken) inside that project.
//
// The mark of a project is the label Label on an Application, in its file in
// Git. This API alone writes it: Stamp sets it on an Application that a
// limited agent creates, no request body has a field for it, and a change
// proposal of an agent that sets it is refused (Forged). A person hands an
// Application that already runs to a project by setting the label in the
// Application's file.
//
// A second mark, the annotation StagedBy, says which agent made an Application
// of a Blueprint of stagings (RemovableField), and for which project. It is
// written and kept from a proposal in the same way, and it alone opens a removal.
// What such an Application runs is an image of its Organization (image.go).
//
// The application-controller reads the same mark: the releases of a marked
// Application take over no live object that they did not make
// (spec.install and spec.upgrade disableTakeOwnership). So a name that no
// Application and no release here tells of, that of an object from a plain
// manifest, ends in a release that Helm refuses, and the object stays as it is.
//
// Gate wraps the three routes a limited agent may change state on
// (agenttoken.MutationsAllowed):
//
//	POST   /api/v1/org/applications         Gate.Create
//	PUT    /api/v1/org/applications/{name}  Gate.Update
//	DELETE /api/v1/org/applications/{name}  Gate.Remove
//
// A person's session passes through all three unchanged. An agent that acts for a
// person without the limit installs in the one Environment of its token (the
// claim environment, Gate.confine) and is not checked further. For a limited
// agent every check runs before the route, and a refusal writes nothing:
//
//	403 outside-environment   the token names no Environment, or the
//	                          Application, new, changed or removed, is of
//	                          another one
//	403 outside-project       the claim names no project; the Application has
//	                          no mark or another one, has no file, or is the
//	                          platform's
//	403 not-staged            a removal of an Application that this agent did not
//	                          make for its project, or whose Blueprint does
//	                          not open one (RemovableField)
//	403 workspace-refused     the Application is an agent workspace, whose
//	                          settings say what its agents may do
//	403 blueprint-refused     the Blueprint of a new Application is not an
//	                          agent's to install (blueprintRefusal): it does
//	                          not say so, is not listed, or is the platform's;
//	                          or the version asked for, new or changed, is not
//	                          that of the Blueprint in the cluster
//	                          (versionRefusal)
//	403 parameter-refused     a parameter is not an agent's to set
//	                          (parameterRefusal): it sets the number of
//	                          instances and what the Blueprint opens to it, in
//	                          the version that the Application runs and in the
//	                          one of the cluster alike (Gate.runningRefusal)
//	403 image-refused         the image of a staging is not on the path of the
//	                          Organization in the registry of this installation
//	                          (imageRefusal)
//	403 name-refused          an object of the Application, new or changed, can
//	                          have the name of a sibling's (nameRefusal)
//	403 multi-instance-disabled, max-per-org-exceeded
//	                          the Blueprint allows no further Application in
//	                          the Organization: its objects would be the same
//	400 invalid-body          a body of other fields than those named here
//	404 application-not-found no such Application runs in the Organization
//	409 application-exists    the name of a new Application is that of one
//	                          that stands, in Git or live
//	409 conflict              the file moved since the caller read it
//	503 intent-not-ready      the cache cannot say what runs beside it
//	503 registry-unknown      the registry of this installation cannot be read
//	503 audit-unavailable     the change could not be recorded
//
// Update is a check at the enforcement point and no time-of-check gap: it
// reads the mark from the file in Git and hands that file's blob to the route
// as If-Match, so the commit lands only on the very file that carried the
// mark. Remove does the same with HoldFile, because the uninstall route takes
// no If-Match. An agent uninstalls nothing else: the parameter enabled, which
// uninstalls what it switches off, is not its to set.
//
// From its checks to its commit a change has the Application files of its
// Organization alone (intent.Exclusive), so what was checked still stands when
// it lands, also when a person installs, changes or removes something at the
// same moment. Nobody waits longer than to that commit.
package agentproject

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/projectmark"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/appmanage"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/workspacegate"
)

const (
	// Label is the mark: the project an Application belongs to.
	Label = projectmark.Label
	// Operation is the name of the audited operation: the audit type is
	// operation-agent-application.
	Operation = "agent-application"

	// agentType is the claim typ of an agent token (agenttoken.Type, whose
	// tests import the handler package that imports this one).
	agentType = "agent"
	// maxBody is the most bytes of a request body, as on the routes behind.
	maxBody = 1 << 16
)

// Of returns the project obj belongs to, or "".
func Of(obj *unstructured.Unstructured) string {
	if obj == nil {
		return ""
	}
	return obj.GetLabels()[Label]
}

// Stamp sets the mark of the project of the agent of ctx on obj, a new
// Application, and StagedBy when it is a staging, and returns obj.
// Without a limited agent obj stays as it is.
func Stamp(ctx context.Context, obj *unstructured.Unstructured) *unstructured.Unstructured {
	claims, limited := limitedAgent(ctx)
	if !limited {
		return obj
	}
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[Label] = claims.Project.Name
	obj.SetLabels(labels)
	stampStaged(ctx, claims, obj)
	return obj
}

// Forged reports whether proposed, the content an agent proposes for a file,
// puts its Application into a project that the file in main, nil when there is
// none, does not name, or says that an agent staged it when main does not
// (StagedBy).
func Forged(proposed, main *unstructured.Unstructured) bool {
	if main == nil {
		main = &unstructured.Unstructured{Object: map[string]any{}}
	}
	_, set := proposed.GetLabels()[Label]
	by, setBy := proposed.GetAnnotations()[StagedBy]
	return set && Of(proposed) != Of(main) || setBy && by != main.GetAnnotations()[StagedBy]
}

// limitedAgent returns the claims of ctx and whether they are those of an
// agent token that carries the claim project, whatever it holds.
func limitedAgent(ctx context.Context) (*auth.Claims, bool) {
	claims := auth.ClaimsFromContext(ctx)
	return claims, claims != nil && strings.EqualFold(strings.TrimSpace(claims.Typ), agentType) && claims.Project.Set
}

// Catalog returns a Blueprint at one version, the whole object as the catalog
// serves it to the caller of r.
type Catalog func(r *http.Request, blueprint, version string) (map[string]any, error)

// Registry returns the host of the Sovereign's own registry as the installation
// is configured, "" when it has none.
type Registry func() (string, error)

// Gate wraps the routes. See the package comment.
type Gate struct {
	deps     intent.DepsFunc
	own      appmanage.OwnOrg
	catalog  Catalog
	registry Registry
	bus      *audit.Bus
	cluster  func(*http.Request) string
	log      *slog.Logger
}

// New returns the Gate. deps gives the Organization's intent dependencies (nil
// answers 503 intent-not-configured), own the Organization a new Application
// goes to, as the install route resolves it, catalog the versions of a Blueprint
// that the cluster does not carry (nil: there are none), registry the registry
// that a staging's image has to come from (nil: there is none), bus records each
// change before it is made, cluster names the deployment of the audit event.
func New(deps intent.DepsFunc, own appmanage.OwnOrg, catalog Catalog, registry Registry, bus *audit.Bus, cluster func(*http.Request) string, log *slog.Logger) *Gate {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Gate{deps: deps, own: own, catalog: catalog, registry: registry, bus: bus, cluster: cluster, log: log}
}

// createBody is what a limited agent may ask of the install route: the body
// of the tool create_application.
type createBody struct {
	BlueprintRef struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"blueprintRef"`
	Name            string         `json:"name"`
	OrganizationRef string         `json:"organizationRef,omitempty"`
	EnvironmentRef  string         `json:"environmentRef,omitempty"`
	Parameters      map[string]any `json:"parameters,omitempty"`
	Placement       *struct {
		Mode    string   `json:"mode,omitempty"`
		Regions []string `json:"regions,omitempty"`
	} `json:"placement,omitempty"`
}

// updateBody is what a limited agent may ask of the update route: the
// version, the whole tree of parameters, or both. The placement stays a
// person's: a change of it can end a region with what it stores.
type updateBody struct {
	Version    string         `json:"version,omitempty"`
	Parameters map[string]any `json:"parameters,omitzero"`
}

// Create wraps the install route.
func (g *Gate) Create(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims, limited := limitedAgent(r.Context())
		if !limited {
			g.confine(next)(w, r)
			return
		}
		var body createBody
		if !g.admitted(w, claims) || !decode(w, r, &body) {
			return
		}
		if body.EnvironmentRef == "" {
			body.EnvironmentRef = claims.Environment
		}
		if refused := environmentRefusal(claims, body.EnvironmentRef); refused != "" {
			g.refuse(w, claims, body.Name, "outside-environment", refused)
			return
		}
		if workspacegate.IsWorkspace(body.BlueprintRef.Name) {
			g.refuse(w, claims, body.Name, "workspace-refused", "an agent does not install an agent workspace: its settings say what its agents may do")
			return
		}
		appmanage.Confine(g.own, func(w http.ResponseWriter, r *http.Request) {
			org := r.URL.Query().Get("namespace")
			d, err := intent.Ready(r.Context(), g.deps, org)
			if err != nil {
				intent.WriteRefusal(w, err)
				return
			}
			if refused := blueprintRefusal(d, body.BlueprintRef.Name, body.BlueprintRef.Version); refused != "" {
				g.refuse(w, claims, body.Name, "blueprint-refused", refused)
				return
			}
			if refused := parameterRefusal(configSchema(d, body.BlueprintRef.Name), body.Parameters, nil); refused != "" {
				g.refuse(w, claims, body.Name, "parameter-refused", refused)
				return
			}
			staging := markedRemovable(d, body.BlueprintRef.Name)
			if !g.imageAllowed(w, func(code, detail string) { g.refuse(w, claims, body.Name, code, detail) }, staging, org, body.Parameters, nil) {
				return
			}
			if staging {
				r = r.WithContext(context.WithValue(r.Context(), stagingKey{}, body.BlueprintRef.Name))
			}
			ctx, release, err := intent.Exclusive(r.Context(), org, body.Name)
			if err != nil {
				intent.WriteRefusal(w, err)
				return
			}
			defer release()
			r = r.WithContext(ctx)
			code, refused, err := nameRefusal(ctx, d, org, claims.Project.Name, body.BlueprintRef.Name, body.Name)
			if err != nil {
				intent.WriteRefusal(w, err)
				return
			}
			if code != "" {
				g.refuse(w, claims, body.Name, code, refused)
				return
			}
			g.run(w, r, claims, "create", body.Name, body, "", next)
		})(w, r)
	}
}

// confine is Create for a session without a project's limit: an agent that acts
// for a person installs in the Environment of its token, and in no other. The
// body goes on with that Environment and otherwise as it came.
func (g *Gate) confine(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if claims == nil || !strings.EqualFold(strings.TrimSpace(claims.Typ), agentType) {
			next(w, r)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		body := map[string]json.RawMessage{}
		if err == nil {
			err = json.Unmarshal(raw, &body)
		}
		if err == nil && body == nil {
			err = errors.New("the body is null")
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid-body", err.Error())
			return
		}
		// The route reads a field's name in any case: each spelling is judged,
		// and only one goes on.
		for key, value := range body {
			if !strings.EqualFold(key, "environmentRef") {
				continue
			}
			var asked string
			if err := json.Unmarshal(value, &asked); err != nil {
				writeError(w, http.StatusBadRequest, "invalid-body", err.Error())
				return
			}
			if asked = strings.TrimSpace(asked); asked != "" && asked != claims.Environment {
				g.refuse(w, claims, "", "outside-environment", environmentRefusal(claims, asked))
				return
			}
			delete(body, key)
		}
		if refused := environmentRefusal(claims, claims.Environment); refused != "" {
			g.refuse(w, claims, "", "outside-environment", refused)
			return
		}
		body["environmentRef"], _ = json.Marshal(claims.Environment)
		raw, err = json.Marshal(body)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid-body", err.Error())
			return
		}
		r = r.Clone(r.Context())
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
		next(w, r)
	}
}

// OutsideEnvironment says why an agent whose token names an Environment does
// not change an Application of environment, or "" when it is the token's own, or
// when the token names none: such a token has no Environment to leave, and its
// proposals wait for a person.
func OutsideEnvironment(claims *auth.Claims, environment string) string {
	if claims.Environment == "" {
		return ""
	}
	return environmentRefusal(claims, environment)
}

// environmentRefusal says why the agent changes nothing in environment, or "".
func environmentRefusal(claims *auth.Claims, environment string) string {
	switch claims.Environment {
	case "":
		return "the token of this agent names no Environment, so it changes no Application: the Organization has no single Environment of its default type, or the token is older than this rule; name the Environment where the token is asked for"
	case environment:
		return ""
	}
	return fmt.Sprintf("this agent works in Environment %q, not in %q; nothing was changed", claims.Environment, environment)
}

// elsewhere says why the agent does not touch an Application that is, by one of
// apps, in another Environment than its token's, or "".
func elsewhere(claims *auth.Claims, apps ...*unstructured.Unstructured) string {
	for _, app := range apps {
		environment, _, _ := unstructured.NestedString(app.Object, "spec", "environmentRef")
		if refused := environmentRefusal(claims, environment); refused != "" {
			return refused
		}
	}
	return ""
}

// Update wraps the update route behind appmanage.Confine, which has forced
// ?namespace= to the caller's own Organization.
func (g *Gate) Update(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims, limited := limitedAgent(r.Context())
		if !limited {
			next(w, r)
			return
		}
		var body updateBody
		if !g.admitted(w, claims) || !decode(w, r, &body) {
			return
		}
		if body.Version == "" && body.Parameters == nil {
			writeError(w, http.StatusBadRequest, "invalid-body", "name a version, parameters, or both: there is nothing to change")
			return
		}
		org, name := r.URL.Query().Get("namespace"), chi.URLParam(r, "name")
		d, err := intent.Ready(r.Context(), g.deps, org)
		if err != nil {
			intent.WriteRefusal(w, err)
			return
		}
		ctx, release, err := intent.Exclusive(r.Context(), org, name)
		if err != nil {
			intent.WriteRefusal(w, err)
			return
		}
		defer release()
		r = r.WithContext(ctx)
		live := d.Cache.Get(d.ClusterID, "application", org, name)
		if live == nil {
			writeError(w, http.StatusNotFound, "application-not-found", fmt.Sprintf("Application %q not found", name))
			return
		}
		file, blob, err := intent.ReadApplication(ctx, d, org, name)
		if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
			intent.WriteRefusal(w, err)
			return
		}
		project := claims.Project.Name
		if err != nil || !belongs(live, project) || !belongs(file, project) || file.GetName() != name || file.GetNamespace() != org {
			g.refuse(w, claims, name, "outside-project", fmt.Sprintf("Application %q does not belong to project %q; this agent changes only Applications of that project, and nothing was changed", name, project))
			return
		}
		if refused := elsewhere(claims, live, file); refused != "" {
			g.refuse(w, claims, name, "outside-environment", refused)
			return
		}
		blueprint, _, _ := unstructured.NestedString(file.Object, "spec", "blueprintRef", "name")
		if workspacegate.IsWorkspace(blueprint) {
			g.refuse(w, claims, name, "workspace-refused", "an agent does not change an agent workspace: its settings say what its agents may do")
			return
		}
		has, _, _ := unstructured.NestedString(file.Object, "spec", "blueprintRef", "version")
		if body.Version != "" && body.Version != has {
			if refused := versionRefusal(blueprint, d.Cache.Get(d.ClusterID, "blueprint", "", blueprint), body.Version); refused != "" {
				g.refuse(w, claims, name, "blueprint-refused", refused+". Nothing was changed.")
				return
			}
		}
		stands, _, _ := unstructured.NestedMap(file.Object, "spec", "parameters")
		becomes := stands
		if body.Parameters != nil {
			becomes = body.Parameters
			refused := parameterRefusal(configSchema(d, blueprint), body.Parameters, stands)
			if refused == "" {
				refused = g.runningRefusal(r, d, blueprint, has, body.Parameters, stands)
			}
			if refused != "" {
				g.refuse(w, claims, name, "parameter-refused", refused)
				return
			}
		}
		if !g.imageAllowed(w, func(code, detail string) { g.refuse(w, claims, name, code, detail) }, markedRemovable(d, blueprint), org, becomes, stands) {
			return
		}
		code, refused, err := nameRefusal(ctx, d, org, project, "", name)
		if err != nil {
			intent.WriteRefusal(w, err)
			return
		}
		if code != "" {
			g.refuse(w, claims, name, code, refused)
			return
		}
		if want := strings.Trim(r.Header.Get("If-Match"), `" `); want != "" && want != blob {
			intent.WriteRefusal(w, &gitwrite.ConflictError{Path: intent.ApplicationPath(name), Want: want, Current: blob})
			return
		}
		g.run(w, r, claims, "update", name, body, blob, next)
	}
}

// runningRefusal is parameterRefusal by the version has of blueprint, which the
// Application runs, when that is not the one the cluster carries: a version opens
// its parameters to an agent only once the Application runs it. A version that
// cannot be read opens none. Without a change of a parameter nothing is read.
func (g *Gate) runningRefusal(r *http.Request, d intent.Deps, blueprint, has string, asked, stands map[string]any) string {
	at := refusedAt(nil, asked, stands, nil) // without a schema every change is refused, so this is the first one
	now := ""
	if bp := d.Cache.Get(d.ClusterID, "blueprint", "", blueprint); bp != nil {
		now = versionOf(bp)
	}
	if at == nil || has == now && has != "" {
		return ""
	}
	bp, err := map[string]any(nil), errors.New("there is no catalog")
	if g.catalog != nil {
		bp, err = g.catalog(r, blueprint, has)
	}
	if served, _, _ := unstructured.NestedString(bp, "spec", "version"); err != nil || served != has {
		g.log.Warn("agent project: the version that an Application runs could not be read", "blueprint", blueprint, "version", has, "served", served, "err", err)
		return fmt.Sprintf("parameter %s was not changed: what an agent may set in version %q of Blueprint %s, which the Application runs, could not be read. Move the Application to version %q in a change of its own, then set the parameter.", spelled(at), has, blueprint, now)
	}
	schema, _, _ := unstructured.NestedMap(bp, "spec", "configSchema")
	if refused := parameterRefusal(schema, asked, stands); refused != "" {
		return fmt.Sprintf("version %s of Blueprint %s, which the Application runs, decides this too: %s", has, blueprint, refused)
	}
	return ""
}

// configSchema is the schema of the parameters of blueprint: of the object in
// the cluster, by which the application-controller judges them before it
// renders. A Blueprint that is not there has none.
func configSchema(d intent.Deps, blueprint string) map[string]any {
	bp := d.Cache.Get(d.ClusterID, "blueprint", "", blueprint)
	if bp == nil {
		return nil
	}
	schema, _, _ := unstructured.NestedMap(bp.Object, "spec", "configSchema")
	return schema
}

// belongs reports whether obj carries the mark of project and is not the
// platform's own.
func belongs(obj *unstructured.Unstructured, project string) bool {
	return Of(obj) == project && !intent.PlatformOwned(obj)
}

// admitted refuses a claim that names no project, and one of an agent that
// acts for no person. agenttoken.Restrict has refused both before; this
// package does not rest on it.
func (g *Gate) admitted(w http.ResponseWriter, claims *auth.Claims) bool {
	if claims.Project.Valid() && claims.ActingPerson != nil {
		return true
	}
	g.refuse(w, claims, "", "outside-project", "the token of this agent names no project or no person it acts for, so it changes nothing")
	return false
}

// run records the change, then runs next with body, nil for none, as the whole
// request body and, when blob is not "", with the file it may land on. An event
// that the audit stream does not take refuses the change (503
// audit-unavailable).
func (g *Gate) run(w http.ResponseWriter, r *http.Request, claims *auth.Claims, verb, name string, body any, blob string, next http.HandlerFunc) {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid-body", err.Error())
			return
		}
	}
	finish, recorded := clusterwrite.Operation(w, r, g.bus, clusterwrite.Op{Cluster: g.cluster(r), Name: Operation,
		Target: fmt.Sprintf("%s organization=%s application=%q project=%s agent=%s acting_person=%s", verb, claims.Org, name, claims.Project.Name, claims.Agent, claims.ActingPerson.Email)})
	if !recorded {
		return
	}
	req := r.Clone(r.Context())
	req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
	// Only the namespace that appmanage.Confine forced goes on: no ?force=.
	req.URL.RawQuery = ""
	if ns := r.URL.Query().Get("namespace"); ns != "" {
		req.URL.RawQuery = url.Values{"namespace": {ns}}.Encode()
	}
	if blob != "" {
		req.Header.Set("If-Match", `"`+blob+`"`)
	}
	ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
	next(ww, req)
	var err error
	if status := ww.Status(); status >= http.StatusMultipleChoices {
		err = fmt.Errorf("answered %d", status)
	}
	// The change stands also when the caller has gone; so does its record.
	finish(context.WithoutCancel(r.Context()), err)
}

// decode reads the body into v: one JSON object of v's fields and no other,
// numbers as they were written. It writes the answer of a refusal.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		dec.UseNumber()
		if err = dec.Decode(v); err == nil && dec.More() {
			err = errors.New("the body holds more than one JSON value")
		}
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid-body", err.Error())
	}
	return err == nil
}

// refuse answers 403 and logs who was refused what.
func (g *Gate) refuse(w http.ResponseWriter, claims *auth.Claims, name, code, detail string) {
	g.log.Info("agent project: refused a change", "code", code, "organization", claims.Org, "agent", claims.Agent, "tokenId", claims.TokenID, "project", claims.Project.Name, "application", name)
	writeError(w, http.StatusForbidden, code, detail)
}

func writeError(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "detail": detail})
}
