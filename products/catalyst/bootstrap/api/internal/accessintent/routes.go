package accessintent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// Base is the prefix of the routes. {id} names the Sovereign as every
// /sovereigns route does; a route acts on this catalyst-api's own Sovereign.
const Base = "/api/v1/sovereigns/{id}/access"

const (
	apiVersion = "access.openova.io/v1alpha1"
	kindTarget = "AccessTarget"
	kindGrant  = "AccessGrant"
	// The folders of the two kinds under intent.AccessDir, one folder per
	// namespace (contract C4, section 2.1).
	pluralTargets = "accesstargets"
	pluralGrants  = "accessgrants"
	nsKind        = "namespace"
	maxBody       = 64 << 10
)

// Routes serves the access routes. Deps, List and Synced read the primary
// region: the cluster the intent of this Sovereign is applied to.
type Routes struct {
	Deps   func() (intent.Deps, error)                                        // the dependencies of package intent
	List   func(clusterID, kind string) ([]*unstructured.Unstructured, error) // the cache's objects of one kind; an error when the kind is not served
	Synced func(clusterID, kind string) bool                                  // whether the cache has listed the kind once
	Now    func() time.Time                                                   // the server's clock; time.Now when nil
	// Disposition forwards a finding's disposition to the access broker.
	Disposition *Forward
}

// Register registers the routes on r.
func (rt *Routes) Register(r chi.Router) {
	r.Get(Base+"/targets", rt.listTargets)
	r.Put(Base+"/targets/{namespace}/{name}", rt.putTarget)
	r.Delete(Base+"/targets/{namespace}/{name}", rt.deleteTarget)
	r.Get(Base+"/grants", rt.listGrants)
	r.Post(Base+"/grants", rt.request)
	r.Post(Base+"/grants/{namespace}/{name}/approvals", rt.approve)
	r.Delete(Base+"/grants/{namespace}/{name}", rt.remove)
	r.Post(Base+"/grants/{namespace}/{name}/suspend", rt.suspend)
	r.Post(Base+"/grants/{namespace}/{name}/resume", rt.resume)
	r.Post(Base+"/sessions/{namespace}/{name}/findings/{findingId}/disposition", rt.dispose)
}

func (rt *Routes) now() time.Time {
	if rt.Now != nil {
		return rt.Now().UTC().Truncate(time.Second)
	}
	return time.Now().UTC().Truncate(time.Second)
}

// refusal is the status and body {"error": code, "message": text} of a refused call.
type refusal struct {
	status  int
	code    string
	message string
}

func (f *refusal) write(w http.ResponseWriter) {
	if f.status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "5")
	}
	writeJSON(w, f.status, map[string]any{"error": f.code, "message": f.message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// call is what every route has once its common checks passed.
type call struct {
	who caller
	d   intent.Deps
	now time.Time
}

// begin runs the checks every route makes (the table of doc.go); it answers
// and returns false when one fails.
func (rt *Routes) begin(w http.ResponseWriter, r *http.Request) (call, bool) {
	who, ref := callerOf(auth.ClaimsFromContext(r.Context()))
	if ref != nil {
		ref.write(w)
		return call{}, false
	}
	if rt.Deps == nil || rt.List == nil {
		notConfigured(w, "the access routes are not wired")
		return call{}, false
	}
	d, err := rt.Deps()
	switch {
	case errors.Is(err, intent.ErrNotReady):
		intent.WriteAccessRefusal(w, err)
		return call{}, false
	case errors.Is(err, intent.ErrNotConfigured):
		notConfigured(w, err.Error())
		return call{}, false
	case err != nil:
		(&refusal{http.StatusServiceUnavailable, "access-state-unknown", "the intent dependencies could not be read: " + err.Error()}).write(w)
		return call{}, false
	case d.Git == nil || d.Cache == nil:
		notConfigured(w, "no commit library or informer cache")
		return call{}, false
	}
	for _, k := range []string{k8scache.KindAccessTarget, k8scache.KindAccessGrant} {
		if _, err := rt.List(d.ClusterID, k); err != nil {
			(&refusal{http.StatusNotFound, "access-not-installed", "the primary region serves no " + k + " (bp-guacamole is not installed): " + err.Error()}).write(w)
			return call{}, false
		}
		if rt.Synced != nil && !rt.Synced(d.ClusterID, k) {
			(&refusal{http.StatusServiceUnavailable, "cache-not-synced", "the cache has not listed the " + k + " objects of the primary region yet"}).write(w)
			return call{}, false
		}
	}
	return call{who: who, d: d, now: rt.now()}, true
}

// notConfigured answers 404 access-not-installed when the installation has
// no intent configuration, the state in which the dependencies answer
// intent.ErrNotConfigured (the mothership: no SOVEREIGN_FQDN, named so by
// cmd/api accessintent_wire.go). That state lasts as long as the
// configuration: no access plane can exist there, and the console behaves as
// without the access kinds. Any other error of the dependencies is not
// identified as permanent and answers 503 (intent-not-ready,
// access-state-unknown), as cache-not-synced does: a failed read is not
// "absent", since 404 lets the panel offer the direct shell.
func notConfigured(w http.ResponseWriter, why string) {
	(&refusal{http.StatusNotFound, "access-not-installed", "this installation has no intent configuration, so it has no access plane: " + why}).write(w)
}

// named is begin for a route on one object, then, in this order: with sov
// set, the refusal of an Organization session (sovereign); with tier set, of
// a caller below it (atLeast); the names of the route (names).
func (rt *Routes) named(w http.ResponseWriter, r *http.Request, what, sov, tier string) (call, string, string, bool) {
	c, ok := rt.begin(w, r)
	if !ok {
		return c, "", "", false
	}
	var ref *refusal
	if sov != "" {
		ref = c.who.sovereign(sov)
	}
	if ref == nil && tier != "" {
		ref = c.who.atLeast(tier, sov)
	}
	if ref != nil {
		ref.write(w)
		return c, "", "", false
	}
	ns, name, ok := names(w, r, what)
	return c, ns, name, ok
}

// sees reports whether the caller sees namespace ns of the primary region.
func (c call) sees(ns string) bool {
	if c.who.org == "" {
		return true
	}
	o := c.d.Cache.Get(c.d.ClusterID, nsKind, "", ns)
	if o == nil {
		return c.who.sees(nil, false)
	}
	return c.who.sees(o.GetLabels(), true)
}

// names reads {namespace} and {name} of the route, or answers 404: a value
// that is no object name names no object and no file.
func names(w http.ResponseWriter, r *http.Request, what string) (string, string, bool) {
	ns, name := chi.URLParam(r, "namespace"), chi.URLParam(r, "name")
	if len(validation.IsDNS1123Label(ns)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		(&refusal{http.StatusNotFound, what + "-not-found", "no " + what + " " + ns + "/" + name}).write(w)
		return "", "", false
	}
	return ns, name, true
}

// pathOf is the file of an object of the access kinds.
func pathOf(fqdn, plural, ns, name string) string {
	return intent.AccessDir(fqdn) + "/" + plural + "/" + ns + "/" + name + ".yaml"
}

func filePath(fqdn string) func(*unstructured.Unstructured) string {
	return func(o *unstructured.Unstructured) string {
		plural := pluralTargets
		if o.GetKind() == kindGrant {
			plural = pluralGrants
		}
		return pathOf(fqdn, plural, o.GetNamespace(), o.GetName())
	}
}

// file is one object's file, read at its blob, and the primary region's object.
type file struct {
	obj     *unstructured.Unstructured
	sha     string
	live    *unstructured.Unstructured // nil when the primary region holds none
	applied bool                       // live carries the change of the file
}

// errNotInGit: the object runs and has no file: not written through these routes.
var errNotInGit = errors.New("the object runs in the primary region and has no file in Git")

// readFile reads the file of one object: gitwrite.ErrNotFound without file
// and object, errNotInGit for an object without a file. A file is applied once
// the primary region's object carries its change (as intent.accessFile).
func readFile(ctx context.Context, d intent.Deps, kind, plural, ns, name string) (file, error) {
	content, sha, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, pathOf(d.FQDN, plural, ns, name))
	live := d.Cache.Get(d.ClusterID, strings.ToLower(kind), ns, name)
	if errors.Is(err, gitwrite.ErrNotFound) && live != nil {
		return file{}, errNotInGit
	}
	if err != nil {
		return file{}, err
	}
	m := map[string]interface{}{}
	if err := yaml.Unmarshal(content, &m); err != nil || len(m) == 0 {
		return file{}, fmt.Errorf("the file of %s %s/%s holds no object", kind, ns, name)
	}
	f := file{obj: &unstructured.Unstructured{Object: m}, sha: sha, live: live}
	f.applied = live != nil && live.GetAnnotations()[intent.ChangeIDAnnotation] == f.obj.GetAnnotations()[intent.ChangeIDAnnotation]
	return f, nil
}

// fileRefusal answers an error of readFile.
func fileRefusal(w http.ResponseWriter, err error, what, ns, name string) {
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		(&refusal{http.StatusNotFound, what + "-not-found", "no " + what + " " + ns + "/" + name}).write(w)
	case errors.Is(err, errNotInGit):
		(&refusal{http.StatusConflict, what + "-not-in-git", "the " + what + " " + ns + "/" + name + " runs and has no file in Git: it was not written through these routes"}).write(w)
	default:
		intent.WriteAccessRefusal(w, err)
	}
}

// notApplied is the refusal of a change on top of a file Flux has not applied.
func notApplied(what, ns, name string) *refusal {
	return &refusal{http.StatusServiceUnavailable, "intent-not-ready", "the last change of the " + what + " " + ns + "/" + name + " is committed and not applied in the primary region yet"}
}

// typed converts an object of the access kinds to its type.
func typed(o *unstructured.Unstructured, into any) error {
	b, err := json.Marshal(o.Object)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}

// cachedTarget is the primary region's target ns/name, or nil.
func cachedTarget(d intent.Deps, ns, name string) *accessv1.AccessTarget {
	o := d.Cache.Get(d.ClusterID, k8scache.KindAccessTarget, ns, name)
	if o == nil {
		return nil
	}
	var t accessv1.AccessTarget
	if typed(o, &t) != nil {
		return nil
	}
	return &t
}

// submitted answers a write: 202 always, as a grant is in force only once the
// primary region reports it, with Catalyst-Change-Id, the ETag and {changeId,
// commit, noop, state}; state "applied" when the cache showed the change.
func submitted(w http.ResponseWriter, o intent.Outcome, body map[string]any) {
	w.Header().Set("Catalyst-Change-Id", o.ChangeID)
	if o.ETag != "" {
		w.Header().Set("ETag", `"`+o.ETag+`"`)
	}
	state := o.State
	if state == "" {
		state = "applied"
	}
	body["changeId"], body["commit"], body["noop"], body["state"] = o.ChangeID, o.Commit, o.Noop, state
	writeJSON(w, http.StatusAccepted, body)
}

// summary is the first line of a commit message, at most 72 characters.
func summary(s string) string {
	if len(s) > 72 {
		return s[:72]
	}
	return s
}

// gone is an ObjectCache that counts an object marked for deletion as gone,
// so that the wait of a deleted file ends when Flux has pruned it.
type gone struct{ intent.ObjectCache }

func (c gone) Get(clusterID, kind, namespace, name string) *unstructured.Unstructured {
	if o := c.ObjectCache.Get(clusterID, kind, namespace, name); o != nil && o.GetDeletionTimestamp() == nil {
		return o
	}
	return nil
}

// listed is the cache's objects of one kind, sorted by namespace and name.
func (rt *Routes) listed(d intent.Deps, kind string) []*unstructured.Unstructured {
	items, err := rt.List(d.ClusterID, kind)
	if err != nil {
		return nil
	}
	slices.SortFunc(items, func(a, b *unstructured.Unstructured) int {
		return cmp.Or(strings.Compare(a.GetNamespace(), b.GetNamespace()), strings.Compare(a.GetName(), b.GetName()))
	})
	return items
}
