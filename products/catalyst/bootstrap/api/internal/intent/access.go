package intent

// Batch C (CTL-210): an access grant, one UserAccess (access.openova.io/
// v1alpha1, cluster-scoped), is one file of the fleet repository OfferRepo at
// clusters/<fqdn>/intent/access/<name>.yaml (contract C4, the Git layout),
// committed with the scope fleet-intent; the Kustomization sovereign-intent
// applies it in the writer region and the useraccess-controller binds what it
// grants. This file holds the three writes of the access routes and the
// adoption of the grants catalyst-api wrote to the cluster before the routes
// moved. A grant another component writes (the organization-controller, from
// the owners of an Organization; a chart) is never given a file: it is not
// catalyst-api's to change.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// accessKind is the cache's kind name of a UserAccess.
const accessKind = "useraccess"

var (
	// ErrAccessNotReady: the live grants are not adopted yet; the access
	// routes answer 503 intent-not-ready. It is ErrNotReady.
	ErrAccessNotReady error = organizationErr{"intent: the existing access grants are not adopted yet", ErrNotReady}
	// errAccessNotConfigured is ErrNotConfigured of the access routes.
	errAccessNotConfigured error = organizationErr{"intent: the access routes have no commit library or informer cache", ErrNotConfigured}
	// ErrAccessExists: a create names a grant that runs and has no file. It is ErrExists.
	ErrAccessExists error = organizationErr{"intent: a UserAccess of that name runs and has no file", ErrExists}
	// ErrNotAPIGrant: the grant is written by another component; 409.
	ErrNotAPIGrant = errors.New("intent: the UserAccess is written by another component (the organization-controller from the owners of an Organization, or a chart), not by catalyst-api; change it there")
	// ErrOtherSovereign: the route names a Sovereign whose Git this
	// catalyst-api does not write; 409.
	ErrOtherSovereign = errors.New("intent: an access grant is committed to the Git of its own Sovereign, by that Sovereign's catalyst-api")
)

// AccessDir is the folder of the grant files of Sovereign fqdn.
func AccessDir(fqdn string) string {
	return "clusters/" + fqdn + "/intent/access"
}

// AccessPath is the file of grant name of Sovereign fqdn.
func AccessPath(fqdn, name string) string {
	return AccessDir(fqdn) + "/" + name + ".yaml"
}

// APIGrant reports whether obj is a grant of catalyst-api: it has no owner
// reference and no other tool manages it (app.kubernetes.io/managed-by is
// empty, or flux for a grant that has its file). The organization-controller
// sets an owner reference and "catalyst"; a chart sets "Helm".
func APIGrant(obj *unstructured.Unstructured) bool {
	if obj == nil || len(obj.GetOwnerReferences()) > 0 {
		return false
	}
	m := obj.GetLabels()[ManagedByLabel]
	return m == "" || m == ManagedByValue
}

// AccessReady returns the dependencies deps gives under the request's ctx for
// a route of Sovereign fqdn. A nil deps, one that fails other than with
// ErrNotReady, or one without Git or Cache, is ErrNotConfigured; ErrNotReady
// is passed on as it is; an fqdn that is not d.FQDN is ErrOtherSovereign.
func AccessReady(ctx context.Context, deps func(context.Context) (Deps, error), fqdn string) (Deps, error) {
	if deps == nil {
		return Deps{}, errAccessNotConfigured
	}
	d, err := deps(ctx)
	switch {
	case errors.Is(err, ErrNotReady):
		return Deps{}, err
	case err != nil:
		return Deps{}, fmt.Errorf("%w: %v", errAccessNotConfigured, err)
	case d.Git == nil || d.Cache == nil:
		return Deps{}, errAccessNotConfigured
	case !strings.EqualFold(strings.TrimSpace(fqdn), d.FQDN):
		return Deps{}, fmt.Errorf("%w: the route names Sovereign %q, this catalyst-api commits for %q", ErrOtherSovereign, fqdn, d.FQDN)
	}
	return d, nil
}

// WriteAccessRefusal is WriteRefusal for the access routes; a 503
// intent-not-ready carries Retry-After, since Flux applies a grant's file
// within seconds of its commit.
func WriteAccessRefusal(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNotReady) {
		w.Header().Set("Retry-After", "5")
	}
	WriteRefusal(w, err)
}

func accessSummary(verb, name string) string {
	s := verb + " access " + name
	if len(s) > 72 {
		s = s[:72]
	}
	return s
}

func accessPathOf(fqdn string) func(*unstructured.Unstructured) string {
	return func(o *unstructured.Unstructured) string { return AccessPath(fqdn, o.GetName()) }
}

// accessName refuses a name that is not a Kubernetes object name: it would
// name no file, or one outside the folder.
func accessName(name string) error {
	if msgs := validation.IsDNS1123Subdomain(name); len(msgs) > 0 {
		return &SchemaError{Kind: "UserAccess", Name: name, Errors: field.ErrorList{field.Invalid(field.NewPath("metadata", "name"), name, strings.Join(msgs, "; "))}}
	}
	return nil
}

// CreateAccess commits obj, a UserAccess, at its AccessPath with IfMatch
// gitwrite.AbsentSHA and waits up to SyncWait until the cache shows it
// carrying the change. A file of that name is a *gitwrite.ConflictError; a
// live grant of that name without a file is ErrAccessExists. A name that is
// not an object name, or a spec that fails the schema, is a *SchemaError and
// commits nothing.
func CreateAccess(ctx context.Context, d Deps, obj *unstructured.Unstructured, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := organizationDeps(d); err != nil {
		return Outcome{}, err
	}
	if obj == nil || obj.GetKind() != "UserAccess" {
		return Outcome{}, fmt.Errorf("%w: CreateAccess needs a UserAccess", ErrInvalid)
	}
	name := obj.GetName()
	if err := accessName(name); err != nil {
		return Outcome{}, err
	}
	if d.Cache.Get(d.ClusterID, accessKind, "", name) != nil {
		if _, _, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, AccessPath(d.FQDN, name)); errors.Is(err, gitwrite.ErrNotFound) {
			return Outcome{}, fmt.Errorf("%w: UserAccess %s", ErrAccessExists, name)
		}
	}
	obj = obj.DeepCopy()
	withEnforcedScopes(d, obj)
	return Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, []*unstructured.Unstructured{obj}, nil, accessPathOf(d.FQDN),
		accessSummary("Grant", name), author, via, gitwrite.AbsentSHA, nil)
}

// UpdateAccess applies mutate to the file of grant name and commits it with
// the file's blob as precondition; a conflict is retried up to three times,
// each on the file read again. A missing file is gitwrite.ErrNotFound; a
// file Flux has not applied yet is ErrNotReady (accessFile).
func UpdateAccess(ctx context.Context, d Deps, name string, mutate func(*unstructured.Unstructured) error, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := organizationDeps(d); err != nil {
		return Outcome{}, err
	}
	if mutate == nil {
		return Outcome{}, fmt.Errorf("%w: UpdateAccess needs mutate", ErrInvalid)
	}
	for try := 0; ; try++ {
		obj, sha, err := accessFile(ctx, d, name)
		if err != nil {
			return Outcome{}, err
		}
		if err := mutate(obj); err != nil {
			return Outcome{}, err
		}
		if obj.GetName() != name {
			return Outcome{}, fmt.Errorf("%w: UpdateAccess may not rename %s", ErrInvalid, name)
		}
		withEnforcedScopes(d, obj)
		out, err := Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, []*unstructured.Unstructured{obj}, nil, accessPathOf(d.FQDN),
			accessSummary("Change", name), author, via, sha, nil)
		if gitwrite.IsConflict(err) && try < updateRetries {
			continue
		}
		return out, err
	}
}

// DeleteAccess deletes the file of grant name; Flux prunes the UserAccess and
// the garbage collector its bindings. It is applied once the cache shows the
// grant gone or marked for deletion. A file Flux has not applied yet is
// ErrNotReady (accessFile).
func DeleteAccess(ctx context.Context, d Deps, name string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := organizationDeps(d); err != nil {
		return Outcome{}, err
	}
	_, sha, err := accessFile(ctx, d, name)
	if err != nil {
		return Outcome{}, err
	}
	target := Target{APIVersion: "access.openova.io/v1alpha1", Kind: "UserAccess", Name: name, Path: AccessPath(d.FQDN, name)}
	d.Cache = deleting{d.Cache}
	return Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, nil, []Target{target}, nil, accessSummary("Revoke", name), author, via, sha, nil)
}

// accessFile reads the file of grant name and its blob SHA. A live grant of
// catalyst-api without a file is adopted first and read once Flux has applied
// it; one of another component is ErrNotAPIGrant; neither is
// gitwrite.ErrNotFound. A file counts as applied only once the live grant
// carries its change; until then (no live grant, or one of an older change)
// it is ErrNotReady and nothing is committed: a file Flux has not applied may
// never enter its inventory (Flux can fetch it and its revoke as one
// revision), so a revoke of it would never prune the grant.
func accessFile(ctx context.Context, d Deps, name string) (*unstructured.Unstructured, string, error) {
	if err := accessName(name); err != nil {
		return nil, "", fmt.Errorf("%w: %v", gitwrite.ErrNotFound, err)
	}
	scope, path := gitwrite.FleetIntent(d.FQDN), AccessPath(d.FQDN, name)
	content, sha, err := d.Git.Read(ctx, scope, OfferRepo, path)
	if errors.Is(err, gitwrite.ErrNotFound) {
		live := d.Cache.Get(d.ClusterID, accessKind, "", name)
		if live == nil {
			return nil, "", err
		}
		if !APIGrant(live) {
			return nil, "", fmt.Errorf("%w (UserAccess %s)", ErrNotAPIGrant, name)
		}
		if _, err := adoptAccess(ctx, d, []*unstructured.Unstructured{live}, true); err != nil {
			return nil, "", err
		}
		content, sha, err = d.Git.Read(ctx, scope, OfferRepo, path)
	}
	if err != nil {
		return nil, "", err
	}
	obj, ok := parseFile(content)
	if !ok {
		return nil, "", fmt.Errorf("intent: %s of %s/%s holds no object", path, OfferRepo.Owner, OfferRepo.Name)
	}
	if live := d.Cache.Get(d.ClusterID, accessKind, "", name); live == nil || live.GetAnnotations()[ChangeIDAnnotation] != obj.GetAnnotations()[ChangeIDAnnotation] {
		return nil, "", fmt.Errorf("%w: the file of UserAccess %s is committed and not applied yet", ErrNotReady, name)
	}
	return obj, sha, nil
}

// AdoptAccess records what is live: it writes the file of every live
// APIGrant that has none and is not marked for deletion, in one commit with
// the summary "Adopt existing access grants", by the controller. It judges
// nothing: a grant whose spec fails its schema is adopted as it runs. A file
// holds apiVersion, kind, name, labels, annotations and spec (with the scopes
// its tier enforces, as every grant file: withEnforcedScopes); never status,
// finalizers or deletionTimestamp. It does not wait for Flux (a change of an
// adopted grant does: accessFile), and nothing to adopt commits nothing. It
// returns the names it adopted.
func AdoptAccess(ctx context.Context, d Deps, live []*unstructured.Unstructured) ([]string, error) {
	return adoptAccess(ctx, d, live, false)
}

// adoptAccess is AdoptAccess; with wait it waits up to SyncWait until the
// cache shows the adopted files applied, and is ErrNotReady when not.
func adoptAccess(ctx context.Context, d Deps, live []*unstructured.Unstructured, wait bool) ([]string, error) {
	if err := organizationDeps(d); err != nil {
		return nil, err
	}
	scope := gitwrite.FleetIntent(d.FQDN)
	entries, err := d.Git.List(ctx, scope, OfferRepo, AccessDir(d.FQDN))
	if err != nil {
		return nil, err
	}
	have := map[string]bool{} // by repository path
	for _, e := range entries {
		have[e.Path] = true
	}
	changeID := gitwrite.NewChangeID()
	change := gitwrite.Change{Scope: scope, Repo: OfferRepo, Summary: "Adopt existing access grants", ChangeID: changeID, Via: gitwrite.ViaController}
	var adopted []string
	var ws []waitTarget
	for _, o := range live {
		if o == nil || o.GetKind() != "UserAccess" || accessName(o.GetName()) != nil || !APIGrant(o) ||
			o.GetDeletionTimestamp() != nil || have[AccessPath(d.FQDN, o.GetName())] {
			continue
		}
		f := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": o.GetAPIVersion(), "kind": o.GetKind(), "spec": o.DeepCopy().Object["spec"]}}
		f.SetName(o.GetName())
		labels, ann := o.GetLabels(), o.GetAnnotations()
		if labels == nil {
			labels = map[string]string{}
		}
		if ann == nil {
			ann = map[string]string{}
		}
		delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
		labels[ManagedByLabel], ann[ChangeIDAnnotation] = ManagedByValue, changeID
		f.SetLabels(labels)
		f.SetAnnotations(ann)
		withEnforcedScopes(d, f)
		b, err := Serialize(f)
		if err != nil {
			return nil, err
		}
		change.Files = append(change.Files, gitwrite.FileChange{Path: AccessPath(d.FQDN, o.GetName()), Op: gitwrite.OpUpsert, Content: b, IfMatch: gitwrite.AbsentSHA})
		ws = append(ws, waitTarget{kind: accessKind, name: o.GetName(), wantID: changeID})
		adopted = append(adopted, o.GetName())
	}
	if len(adopted) == 0 {
		return nil, nil
	}
	if _, err := d.Git.Commit(ctx, change); err != nil {
		return nil, err
	}
	if wait && !await(ctx, d, ws) {
		return adopted, fmt.Errorf("%w: the adoption of %s is committed and not applied yet", ErrNotReady, strings.Join(adopted, ", "))
	}
	return adopted, nil
}

// withEnforcedScopes appends to spec.scopes of grant obj the scopes that its
// tier's ClusterRole (openova:tier-<tier>, as the cache holds it) enforces in
// its annotation catalyst.openova.io/enforced-scopes. The useraccess-controller
// once patched them into the grant; it writes no spec of a grant from Git, so
// the file carries them. A ClusterRole the cache lacks, or an annotation that
// is not a JSON list, adds nothing: the controller binds the scopes anyway.
func withEnforcedScopes(d Deps, obj *unstructured.Unstructured) {
	tier := strings.ToLower(strings.TrimSpace(obj.GetLabels()["catalyst.openova.io/tier"]))
	cr := d.Cache.Get(d.ClusterID, "clusterrole", "", "openova:tier-"+tier)
	var rows []map[string]string
	if tier == "" || cr == nil || json.Unmarshal([]byte(cr.GetAnnotations()["catalyst.openova.io/enforced-scopes"]), &rows) != nil {
		return
	}
	scopes, _, _ := unstructured.NestedSlice(obj.Object, "spec", "scopes")
	have := map[string]bool{}
	for _, s := range scopes {
		if m, ok := s.(map[string]interface{}); ok {
			have[fmt.Sprint(m["key"])+"="+fmt.Sprint(m["value"])] = true
		}
	}
	n := len(scopes)
	for _, r := range rows {
		k, v := strings.TrimSpace(r["key"]), strings.TrimSpace(r["value"])
		if (k != "" || v != "") && !have[k+"="+v] {
			have[k+"="+v] = true
			scopes = append(scopes, map[string]interface{}{"key": k, "value": v})
		}
	}
	if len(scopes) > n {
		_ = unstructured.SetNestedSlice(obj.Object, scopes, "spec", "scopes")
	}
}
