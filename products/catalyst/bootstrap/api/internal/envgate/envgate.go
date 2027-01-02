// Package envgate keeps the changes of a developer inside the Environments that
// the Organization's record names for the person (ACC-671).
//
// Gate wraps the four routes on which the guard lets a developer change
// anything (orgaccess.LimitOf):
//
//	POST   /api/v1/org/applications         Gate.Create
//	POST   /catalyst/v1/apps/instances      Gate.Instance
//	PUT    /api/v1/org/applications/{name}  Gate.Change
//	DELETE /api/v1/org/applications/{name}  Gate.Change
//
// A request without that limit passes unchanged. For a developer's every check
// runs before the route, and a refusal writes nothing:
//
//	403 outside-environment   the Application, new or running or reused by a
//	                          new one, is of another Environment or is the
//	                          platform's
//	400 environment-required  the person has several, and the body of a new
//	                          Application names none
//	400 invalid-body          the body is not a JSON object
//	404 application-not-found no such Application runs in the Organization
//	409 conflict              the file moved since the caller read it
//
// Change is a check at the enforcement point without a time-of-check gap, as in
// package agentproject: from the check to the commit the request has the
// Application files of its Organization alone (intent.Exclusive), and an update
// also lands only on the very file that was judged (If-Match).
package envgate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/appmanage"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
)

// maxBody is the most bytes of a request body, as on the routes behind.
const maxBody = 1 << 16

// environmentRef is the field of an install and of an Application's spec.
const environmentRef = "environmentRef"

// Gate wraps the routes. See the package comment.
type Gate struct {
	deps intent.DepsFunc
	own  appmanage.OwnOrg
	log  *slog.Logger
}

// New returns the Gate. deps gives the Organization's intent dependencies, own
// the caller's own Organization.
func New(deps intent.DepsFunc, own appmanage.OwnOrg, log *slog.Logger) *Gate {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Gate{deps: deps, own: own, log: log}
}

// Create wraps the install route. The body goes on with one Environment of the
// person and otherwise as it came; the route checks that the Environment is the
// Organization's.
func (g *Gate) Create(next http.HandlerFunc) http.HandlerFunc {
	return g.install(environmentRef, next)
}

// Instance wraps the install route of the console's dialog in the same way. A
// new Application there can reuse a running one as its backing service, which
// writes into the file of that one: it has to be of the person's too.
func (g *Gate) Instance(next http.HandlerFunc) http.HandlerFunc {
	return g.install("environment", func(w http.ResponseWriter, r *http.Request) {
		if mine, limited := orgaccess.LimitOf(r.Context()); !limited || g.reuses(w, r, mine) {
			next(w, r)
		}
	})
}

// reuses reports whether every Application that the install reuses is of mine.
// It answers a refusal.
func (g *Gate) reuses(w http.ResponseWriter, r *http.Request, mine []string) bool {
	raw, err := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var body instances.CreateInstanceRequest
	if err == nil {
		err = json.Unmarshal(raw, &body)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid-body", err.Error())
		return false
	}
	body.Sanitise()
	var d intent.Deps
	org := ""
	for _, b := range body.Backing {
		if b.Instance == "" {
			continue
		}
		if org == "" {
			ns, _, ok := g.own(w, r)
			if !ok {
				return false
			}
			if d, err = intent.Ready(r.Context(), g.deps, ns); err != nil {
				intent.WriteRefusal(w, err)
				return false
			}
			org = ns
		}
		live := d.Cache.Get(d.ClusterID, "application", org, b.Instance)
		if live == nil {
			writeError(w, http.StatusNotFound, "application-not-found", fmt.Sprintf("Application %q not found", b.Instance))
			return false
		}
		if !g.within(w, live, mine) {
			return false
		}
	}
	return true
}

// install holds the field of the body that names the Environment to mine.
func (g *Gate) install(field string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mine, limited := orgaccess.LimitOf(r.Context())
		if !limited {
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
		environment := ""
		// The route reads a field's name in any case: each spelling is judged,
		// and only one goes on.
		for key, value := range body {
			if !strings.EqualFold(key, field) {
				continue
			}
			var asked string
			if err := json.Unmarshal(value, &asked); err != nil {
				writeError(w, http.StatusBadRequest, "invalid-body", err.Error())
				return
			}
			if asked = strings.TrimSpace(asked); asked != "" {
				if !slices.Contains(mine, asked) || environment != "" && environment != asked {
					g.refuse(w, asked, mine)
					return
				}
				environment = asked
			}
			delete(body, key)
		}
		if environment == "" {
			if len(mine) != 1 {
				writeError(w, http.StatusBadRequest, "environment-required", "name the Environment to install into, one of "+strings.Join(mine, ", ")+"; nothing was changed")
				return
			}
			environment = mine[0]
		}
		body[field], _ = json.Marshal(environment)
		if raw, err = json.Marshal(body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid-body", err.Error())
			return
		}
		r = r.Clone(r.Context())
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
		next(w, r)
	}
}

// Change wraps the update and the removal behind appmanage.Confine, which has
// forced ?namespace= to the caller's own Organization. Neither can move an
// Application to another Environment.
func (g *Gate) Change(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mine, limited := orgaccess.LimitOf(r.Context())
		if !limited {
			next(w, r)
			return
		}
		org, name := r.URL.Query().Get("namespace"), chi.URLParam(r, "name")
		d, err := intent.Ready(r.Context(), g.deps, org)
		if err != nil {
			intent.WriteRefusal(w, err)
			return
		}
		live := d.Cache.Get(d.ClusterID, "application", org, name)
		if live == nil {
			writeError(w, http.StatusNotFound, "application-not-found", fmt.Sprintf("Application %q not found", name))
			return
		}
		if !g.within(w, live, mine) {
			return
		}
		if r.Method == http.MethodDelete && live.GetDeletionTimestamp() != nil {
			next(w, r) // it goes already; the route says so
			return
		}
		// An Application that runs without a file gets it before the files are
		// held: the hold ends with the first commit of this one.
		if _, _, err = intent.ReadApplication(r.Context(), d, org, name); errors.Is(err, gitwrite.ErrNotFound) {
			_, err = intent.Ready(r.Context(), g.deps, org, live)
		}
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
		file, blob, err := intent.ReadApplication(ctx, d, org, name)
		if err != nil {
			intent.WriteRefusal(w, err)
			return
		}
		if !g.within(w, file, mine) {
			return
		}
		r = r.Clone(ctx)
		if r.Method == http.MethodPut {
			if want := strings.Trim(r.Header.Get("If-Match"), `" `); want != "" && want != blob {
				intent.WriteRefusal(w, &gitwrite.ConflictError{Path: intent.ApplicationPath(name), Want: want, Current: blob})
				return
			}
			r.Header.Set("If-Match", `"`+blob+`"`)
		}
		next(w, r)
	}
}

// within reports whether app is of an Environment of mine and not the
// platform's own. It answers a refusal.
func (g *Gate) within(w http.ResponseWriter, app *unstructured.Unstructured, mine []string) bool {
	environment, _, _ := unstructured.NestedString(app.Object, "spec", environmentRef)
	if environment != "" && slices.Contains(mine, environment) && !intent.PlatformOwned(app) {
		return true
	}
	g.refuse(w, environment, mine)
	return false
}

func (g *Gate) refuse(w http.ResponseWriter, environment string, mine []string) {
	g.log.Info("environment gate: refused a developer's change", "environment", environment)
	writeError(w, http.StatusForbidden, "outside-environment", fmt.Sprintf("your role in this Organization changes Applications in %s, not in %q; nothing was changed", strings.Join(mine, ", "), environment))
}

// writeError writes the refusal under the names that the Organization's routes
// use and under those of the dialog's route.
func writeError(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "detail": detail, "code": code, "message": detail})
}
