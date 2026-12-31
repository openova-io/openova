package agentproject

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/appmanage"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const (
	// StageBlueprint is the one Blueprint whose Applications a limited agent may
	// remove (platform/project-stage). Its chart stores nothing: no volume, no
	// database and no secret, so a removal loses nothing that an install does
	// not bring back. It is a constant and no field of a Blueprint, so no
	// catalog entry opens another one. The name is written without the prefix
	// of every Blueprint, as siblings.BlueprintOf gives it.
	StageBlueprint = "project-stage"

	// StagedBy is the annotation that says which agent, for which project, made
	// an Application of StageBlueprint. Stamp alone writes it, on the create of
	// that agent, and a proposal of an agent that sets it is refused (Forged).
	// It is an annotation because no label value takes the form of a token's
	// subject.
	StagedBy = "catalyst.openova.io/staged-by"
)

// stager is the value of StagedBy for claims: the subject of the agent's token
// and its project. An Application that a person hands to another project keeps
// the first one's value, so nobody's agent removes it from then on.
func stager(claims *auth.Claims) string {
	return claims.Sub + "/" + claims.Project.Name
}

// stampStaged sets StagedBy on obj, a new Application of a limited agent, when
// it is one of StageBlueprint, and takes it off any other.
func stampStaged(claims *auth.Claims, obj *unstructured.Unstructured) {
	annotations := obj.GetAnnotations()
	delete(annotations, StagedBy)
	if isStaging(obj) {
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[StagedBy] = stager(claims)
	}
	obj.SetAnnotations(annotations)
}

// staged reports whether obj is an Application of StageBlueprint that the agent
// of claims made for its project.
func staged(obj *unstructured.Unstructured, claims *auth.Claims) bool {
	return claims.Sub != "" && isStaging(obj) && obj.GetAnnotations()[StagedBy] == stager(claims)
}

// isStaging reports whether app names StageBlueprint, with its prefix: a
// Blueprint that is called so without one is another one.
func isStaging(app *unstructured.Unstructured) bool {
	name, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "name")
	bare, prefixed := strings.CutPrefix(name, "bp-")
	return prefixed && bare == StageBlueprint
}

// Remove wraps the uninstall route behind appmanage.Confine, which has forced
// ?namespace= to the caller's own Organization. A limited agent removes an
// Application of its project that this agent staged there itself, and no
// other. The live object and the file in Git must both say so.
//
// The route deletes a file whatever it holds, so the blob that carried the
// marks goes with the context of the request, and HoldFile makes the commit
// conditional on it.
func (g *Gate) Remove(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims, limited := limitedAgent(r.Context())
		if !limited {
			next(w, r)
			return
		}
		if !g.admitted(w, claims) {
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
		live := d.Cache.Get(d.ClusterID, "application", org, name)
		if live == nil {
			writeError(w, http.StatusNotFound, "application-not-found", fmt.Sprintf("Application %q not found", name))
			return
		}
		file, blob, err := intent.ReadApplication(ctx, d, org, name)
		gone := errors.Is(err, gitwrite.ErrNotFound)
		if err != nil && !gone {
			intent.WriteRefusal(w, err)
			return
		}
		project := claims.Project.Name
		if gone && live.GetDeletionTimestamp() != nil && belongs(live, project) && staged(live, claims) {
			// Its removal runs already: the same call again changes nothing.
			intent.Answer(w, intent.Outcome{}, intent.TenantRepo(org), http.StatusAccepted, uninstalling(name, org, live))
			return
		}
		if gone || !belongs(live, project) || !belongs(file, project) || file.GetName() != name || file.GetNamespace() != org {
			g.refuse(w, claims, name, "outside-project", fmt.Sprintf("Application %q does not belong to project %q; this agent removes only what it staged in that project, and nothing was removed", name, project))
			return
		}
		if !staged(live, claims) || !staged(file, claims) {
			g.refuse(w, claims, name, "not-staged", fmt.Sprintf("Application %q is not one of Blueprint bp-%s that this agent staged for project %q itself, so it does not remove it, and nothing was removed; a person uninstalls it in the console", name, StageBlueprint, project))
			return
		}
		// An object that a sibling took over from this release would go with it.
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
		ctx = context.WithValue(ctx, heldKey{}, held{org: org, path: intent.ApplicationPath(name), blob: blob})
		g.run(w, r.WithContext(ctx), claims, "remove", name, nil, blob, next)
	}
}

func uninstalling(name, org string, live *unstructured.Unstructured) appmanage.DeleteAnswer {
	_, answer := appmanage.DeleteOutcome(name, org, live, nil)
	return answer
}

// held is the file whose marks Gate.Remove has read: what the request deletes
// is that very blob or nothing.
type held struct{ org, path, blob string }

type heldKey struct{}

// HoldFile returns deps whose Git commits, in a request that Gate.Remove let
// through, delete the file it checked only as it was then
// (gitwrite.ConflictError otherwise), and no other file. Any other request
// gets deps as they are. The lock of intent.Exclusive keeps out what this
// process writes; this holds against a push from elsewhere too.
func HoldFile(deps intent.DepsFunc) intent.DepsFunc {
	return func(ctx context.Context, org string) (intent.Deps, error) {
		d, err := deps(ctx, org)
		if h, ok := ctx.Value(heldKey{}).(held); ok && d.Git != nil {
			d.Git = heldGit{d.Git, h}
		}
		return d, err
	}
}

type heldGit struct {
	gitwrite.Writer
	held held
}

func (g heldGit) Commit(ctx context.Context, change gitwrite.Change) (gitwrite.Result, error) {
	change.Files = slices.Clone(change.Files)
	for i, f := range change.Files {
		its := change.Repo == intent.TenantRepo(g.held.org) && f.Path == g.held.path
		switch {
		case f.Op != gitwrite.OpDelete && its:
			// It has gone since, and the route would adopt the live object again.
			return gitwrite.Result{}, &gitwrite.ConflictError{Path: f.Path, Want: g.held.blob}
		case f.Op != gitwrite.OpDelete || f.IfMatch == gitwrite.AbsentSHA:
		case !its:
			return gitwrite.Result{}, fmt.Errorf("%w: the removal of %s does not delete %s", intent.ErrInvalid, g.held.path, f.Path)
		default:
			change.Files[i].IfMatch = g.held.blob
		}
	}
	return g.Writer.Commit(ctx, change)
}
