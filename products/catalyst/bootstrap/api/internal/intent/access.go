package intent

// Batch C (CTL-210): an access grant, one UserAccess (access.openova.io/
// v1alpha1, cluster-scoped), is one file of the fleet repository OfferRepo at
// clusters/<fqdn>/intent/access/<name>.yaml (contract C4, the Git layout),
// committed with the scope fleet-intent; the Kustomization sovereign-intent
// applies it in the writer region and the useraccess-controller binds what it
// grants. This file holds the three writes of the access routes and the
// adoption of the grants catalyst-api wrote to the cluster before the routes
// moved. A grant a chart writes is never given a file: it is not catalyst-api's
// to change.
//
// The grant of each owner of an Organization (OwnerGrants) is a file too, and
// this package is its one writer: in the commit that creates the Organization
// (CreateOrganization), in the commit that deletes it (DeleteOrganization),
// and from the pass over every Organization of the cache (CommitOwnerGrants),
// which commits the grant of an owner that has none or whose role changed.
// The organization-controller only reads these grants. The access routes do
// not change them (APIGrant): the owner list of the Organization does.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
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
	// ErrNotAPIGrant: the grant is not one the access routes change; 409.
	ErrNotAPIGrant = errors.New("intent: the UserAccess is the grant of an owner of an Organization (change the owners of the Organization) or is written by a chart, not by the access routes")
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

// APIGrant reports whether obj is a grant the access routes change: it has no
// owner reference, is not the grant of an owner of an Organization
// (OwnerGrant), and no other tool manages it (app.kubernetes.io/managed-by is
// empty, or flux for a grant that has its file). An owner grant the
// organization-controller wrote before this package did carries an owner
// reference and "catalyst"; a chart sets "Helm".
func APIGrant(obj *unstructured.Unstructured) bool {
	if obj == nil || len(obj.GetOwnerReferences()) > 0 || OwnerGrant(obj) {
		return false
	}
	m := obj.GetLabels()[ManagedByLabel]
	return m == "" || m == ManagedByValue
}

// The labels of the grant of an owner of an Organization, as the
// organization-controller set them on the grants it wrote, so that a file of
// this package and a grant that runs carry the same.
const (
	// OrganizationLabel names the Organization of an owner grant.
	OrganizationLabel = "openova.io/organization"
	// OwnerGrantLabel is OwnerGrantValue on the grant of an owner.
	OwnerGrantLabel = "openova.io/managed-by"
	OwnerGrantValue = "organization-controller"
)

// OwnerGrant reports whether obj is the grant of an owner of an Organization:
// its label openova.io/managed-by is organization-controller.
func OwnerGrant(obj *unstructured.Unstructured) bool {
	return obj != nil && obj.GetLabels()[OwnerGrantLabel] == OwnerGrantValue
}

// OwnerGrants are the grants of the owners of Organization org, one per
// entry of spec.owners: named by ownerGrantName, the owner's address
// (ownerAddress) as the Keycloak subject, one application <slug> in namespace
// <slug> with the role of the owner's role (ownerRole), and the labels of
// OrganizationLabel, openova.io/sovereign and OwnerGrantLabel. No owner
// reference: a file is committed before the Organization has a UID. Two
// entries of one address are one grant, with the role of the later entry. An
// invitation nobody has accepted yet gives none. It is nil when org is not an
// Organization with a slug.
func OwnerGrants(org *unstructured.Unstructured) []*unstructured.Unstructured {
	return ownerGrants(org, false)
}

// ownerGrants is OwnerGrants, with invited also of the people who have not
// accepted their invitation yet.
func ownerGrants(org *unstructured.Unstructured, invited bool) []*unstructured.Unstructured {
	if org == nil || org.GetKind() != "Organization" {
		return nil
	}
	slug, _, _ := unstructured.NestedString(org.Object, "spec", "slug")
	if slug == "" {
		return nil
	}
	sovereign, _, _ := unstructured.NestedString(org.Object, "spec", "sovereignRef")
	owners, _, _ := unstructured.NestedSlice(org.Object, "spec", "owners")
	var out []*unstructured.Unstructured
	at := map[string]int{}
	for _, o := range owners {
		m, _ := o.(map[string]interface{})
		email, _ := m["email"].(string)
		role, _ := m["role"].(string)
		if _, waits := m[orgroster.InvitedUntilField]; waits && !invited {
			continue
		}
		g := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "access.openova.io/v1alpha1",
			"kind":       "UserAccess",
			"spec": map[string]interface{}{
				"user":         map[string]interface{}{"keycloakSubject": ownerAddress(email)},
				"sovereignRef": slug,
				"applications": []interface{}{map[string]interface{}{
					"app":        slug,
					"role":       ownerRole(role),
					"namespaces": []interface{}{slug},
				}},
			},
		}}
		g.SetName(ownerGrantName(slug, email))
		g.SetLabels(map[string]string{OrganizationLabel: slug, "openova.io/sovereign": sovereign, OwnerGrantLabel: OwnerGrantValue})
		if i, seen := at[g.GetName()]; seen {
			out[i] = g
			continue
		}
		at[g.GetName()] = len(out)
		out = append(out, g)
	}
	return out
}

// ownerAddress is the address of an owner as the identity server holds it:
// without a space at either end and in lower case. Keycloak keeps a user name
// in lower case and compares it without regard to case, so two spellings of
// one address are one person; the cluster compares the subject of a grant
// sign by sign, so the grant names the owner this way.
func ownerAddress(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// plainOwnerAddress is an address of a-z, 0-9, "@" and single dots.
var plainOwnerAddress = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9]+)*@[a-z0-9]+(\.[a-z0-9]+)*$`)

// digestEnd is an address whose last part looks like the digest ownerGrantName adds.
var digestEnd = regexp.MustCompile(`[.@][0-9a-f]{20}$`)

// ownerGrantName is the name of the grant of the owner email of Organization
// slug: always a name the cluster accepts, and never the name of another owner
// or another Organization. The organization-controller, which reads the grant
// under this name, holds the same rule under the same function name; both test
// it with one table.
//
// The readable form is <slug>-<address>, "@" written "-at-" and "." written
// "-". It is taken only where it can be read back to one slug and one address:
// the slug has no "-", the address is plainOwnerAddress, no part before its
// "@" is "at", it does not end like a digest, and the name has at most 200
// characters. In every other case (a letter outside ASCII, a "_", "+" or "-",
// a long address) each sign outside a-z and 0-9 is a "-", the text is cut, and
// the name ends in 20 digits of the SHA-256 of the slug and the address.
func ownerGrantName(slug, email string) string {
	const limit, digest = 200, 20
	address := ownerAddress(email)
	local, _, _ := strings.Cut(address, "@")
	name := slug + "-" + strings.NewReplacer("@", "-at-", ".", "-", "+", "-plus-").Replace(address)
	if len(name) <= limit && !strings.Contains(slug, "-") && plainOwnerAddress.MatchString(address) &&
		!digestEnd.MatchString(address) && !slices.Contains(strings.Split(local, "."), "at") {
		return name
	}
	name = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, name)
	if len(name) > limit-digest-1 {
		name = name[:limit-digest-1]
	}
	sum := sha256.Sum256([]byte(slug + "\x00" + address))
	return strings.TrimRight(name, "-") + "-" + hex.EncodeToString(sum[:digest/2])
}

// ownerRole is the role of an application of the grant of an owner whose
// role in the Organization is role, as the organization-controller mapped it
// (mapOwnerToUARole): owner and admin are admin, developer is editor, any
// other is viewer.
func ownerRole(role string) string {
	switch strings.ToLower(role) {
	case "owner", "admin":
		return "admin"
	case "developer":
		return "editor"
	default:
		return "viewer"
	}
}

// ownerGrantsSummary is the first line of a commit of the owner grants of
// Organization slug, at most 72 characters.
func ownerGrantsSummary(slug string) string {
	s := "Grant the owners of Organization " + slug
	if len(s) > 72 {
		s = s[:72]
	}
	return s
}

// checkOwnerGrants refuses a grant whose name is not an object name or whose
// spec fails its schema: a *SchemaError, and nothing is committed.
func checkOwnerGrants(grants []*unstructured.Unstructured) error {
	for _, g := range grants {
		if err := accessName(g.GetName()); err != nil {
			return err
		}
		if errs := Validate(g); len(errs) > 0 {
			return &SchemaError{Kind: g.GetKind(), Name: g.GetName(), Errors: errs}
		}
	}
	return nil
}

// CommitOwnerGrants commits the grants of the owners of Organization org
// whose file is absent (IfMatch gitwrite.AbsentSHA) or differs from the grant
// derived from the owner list (IfMatch the file's blob SHA), in one commit by
// the controller. Git, not the cache, says whether org exists and who owns
// it: org (an object of the cache) names the Organization, and the owners
// are read from its file (OwnerGrants of the file). An Organization without a
// file gets nothing, however long its object lingers after the commit that
// deleted the file; and the commit carries the Organization's file as it was
// read, with its blob SHA as precondition, so a delete or a change of that
// file between the read and the commit makes it a conflict. A grant of an
// owner that runs without a file (one the organization-controller wrote,
// with an owner reference) gets its file under the name it runs with, when
// that is the name of ownerGrantName. A file that holds the grant of a present
// owner under an earlier name is deleted in the commit that writes the grant
// under its present one (renamedOwnerGrants). An Organization marked for
// deletion gets nothing. A conflict commits nothing
// and is not an error: the next pass reads again. A grant of an owner who
// left the list is not deleted. A grant the schema refuses is a *SchemaError
// and commits nothing. It does not wait for Flux. It returns the names it
// committed.
func CommitOwnerGrants(ctx context.Context, d Deps, org *unstructured.Unstructured) ([]string, error) {
	if err := organizationDeps(d); err != nil {
		return nil, err
	}
	if org == nil || org.GetKind() != "Organization" || org.GetName() == "" || org.GetDeletionTimestamp() != nil {
		return nil, nil
	}
	scope := gitwrite.FleetIntent(d.FQDN)
	orgPath := OrganizationPath(d.FQDN, org.GetName())
	orgContent, orgSHA, err := d.Git.Read(ctx, scope, OfferRepo, orgPath)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	file, ok := parseFile(orgContent)
	if !ok {
		return nil, nil
	}
	grants := OwnerGrants(file)
	if err := checkOwnerGrants(grants); err != nil || len(grants) == 0 {
		return nil, err
	}
	changeID := gitwrite.NewChangeID()
	slug, _, _ := unstructured.NestedString(file.Object, "spec", "slug")
	change := gitwrite.Change{Scope: scope, Repo: OfferRepo, Summary: ownerGrantsSummary(slug), ChangeID: changeID, Via: gitwrite.ViaController}
	var names []string
	for _, g := range grants {
		path := AccessPath(d.FQDN, g.GetName())
		b, err := intentFile(g, changeID)
		if err != nil {
			return nil, err
		}
		ifMatch := gitwrite.AbsentSHA
		content, sha, err := d.Git.Read(ctx, scope, OfferRepo, path)
		switch {
		case errors.Is(err, gitwrite.ErrNotFound):
		case err != nil:
			return nil, err
		default:
			if sameFile(content, b) {
				continue
			}
			ifMatch = sha
		}
		change.Files = append(change.Files, gitwrite.FileChange{Path: path, Op: gitwrite.OpUpsert, Content: b, IfMatch: ifMatch})
		names = append(names, g.GetName())
	}
	if len(names) == 0 {
		return nil, nil
	}
	renamed, err := renamedOwnerGrants(ctx, d, slug, grants)
	if err != nil {
		return nil, err
	}
	change.Files = append(change.Files, renamed...)
	// The Organization's file, unchanged, with its blob as precondition: the
	// library leaves an unchanged file out of the commit and checks its
	// IfMatch against the read it makes just before the commit.
	change.Files = append(change.Files, gitwrite.FileChange{Path: orgPath, Op: gitwrite.OpUpsert, Content: orgContent, IfMatch: orgSHA})
	if _, err := d.Git.Commit(ctx, change); err != nil {
		if gitwrite.IsConflict(err) {
			return nil, nil
		}
		return nil, err
	}
	return names, nil
}

// renamedOwnerGrants are the deletions, each with the blob SHA it was read
// with, of the files of Organization slug that hold the grant of an owner in
// grants under a name none of grants has: one person keeps one grant when the
// rule of the names changes. A file that names nobody in grants stays.
func renamedOwnerGrants(ctx context.Context, d Deps, slug string, grants []*unstructured.Unstructured) ([]gitwrite.FileChange, error) {
	names, subjects := map[string]bool{}, map[string]bool{}
	for _, g := range grants {
		names[g.GetName()] = true
		subjects[grantSubject(g)] = true
	}
	targets, err := organizationOwnerGrantTargets(ctx, d, slug)
	if err != nil {
		return nil, err
	}
	var out []gitwrite.FileChange
	for _, t := range targets {
		if names[t.Name] {
			continue
		}
		content, sha, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, t.Path)
		if err != nil {
			return nil, err
		}
		if old, ok := parseFile(content); ok && subjects[grantSubject(old)] {
			out = append(out, gitwrite.FileChange{Path: t.Path, Op: gitwrite.OpDelete, IfMatch: sha})
		}
	}
	return out, nil
}

// grantSubject is the address the grant g is for, as ownerAddress writes it.
func grantSubject(g *unstructured.Unstructured) string {
	subject, _, _ := unstructured.NestedString(g.Object, "spec", "user", "keycloakSubject")
	return ownerAddress(subject)
}

// sameFile reports whether two intent files hold the same object once their
// change-id annotations are left out.
func sameFile(a, b []byte) bool {
	oa, okA := parseFile(a)
	ob, okB := parseFile(b)
	if !okA || !okB {
		return false
	}
	ba, _, errA := withoutChangeID(oa)
	bb, _, errB := withoutChangeID(ob)
	return errA == nil && errB == nil && string(ba) == string(bb)
}

// organizationOwnerGrantTargets are the delete targets of the files of the
// owner grants of Organization slug: each file of AccessDir whose name begins
// with "<slug>-" (OwnerGrants names them so) and whose object is an owner
// grant (OwnerGrant) of OrganizationLabel slug.
func organizationOwnerGrantTargets(ctx context.Context, d Deps, slug string) ([]Target, error) {
	scope := gitwrite.FleetIntent(d.FQDN)
	entries, err := d.Git.List(ctx, scope, OfferRepo, AccessDir(d.FQDN))
	if err != nil {
		return nil, err
	}
	var out []Target
	for _, e := range entries {
		file := e.Path[strings.LastIndex(e.Path, "/")+1:]
		if e.IsDir || !strings.HasPrefix(file, slug+"-") || !strings.HasSuffix(file, ".yaml") {
			continue
		}
		content, _, err := d.Git.Read(ctx, scope, OfferRepo, e.Path)
		if err != nil {
			return nil, err
		}
		obj, ok := parseFile(content)
		if !ok || !OwnerGrant(obj) || obj.GetLabels()[OrganizationLabel] != slug {
			continue
		}
		out = append(out, Target{APIVersion: "access.openova.io/v1alpha1", Kind: "UserAccess", Name: obj.GetName(), Path: e.Path})
	}
	return out, nil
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
		before := obj.DeepCopy()
		if err := mutate(obj); err != nil {
			return Outcome{}, err
		}
		if obj.GetName() != name {
			return Outcome{}, fmt.Errorf("%w: UpdateAccess may not rename %s", ErrInvalid, name)
		}
		withEnforcedScopes(d, obj)
		settle := func(Outcome, error) {}
		if !reflect.DeepEqual(before.Object["spec"], obj.Object["spec"]) {
			if settle, err = endSessionsOf(ctx, d, before, sha); err != nil {
				return Outcome{}, err
			}
		}
		out, err := Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, []*unstructured.Unstructured{obj}, nil, accessPathOf(d.FQDN),
			accessSummary("Change", name), author, via, sha, nil)
		settle(out, err)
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
	obj, sha, err := accessFile(ctx, d, name)
	if err != nil {
		return Outcome{}, err
	}
	target := Target{APIVersion: "access.openova.io/v1alpha1", Kind: "UserAccess", Name: name, Path: AccessPath(d.FQDN, name)}
	d.Cache = deleting{d.Cache}
	settle, err := endSessionsOf(ctx, d, obj, sha)
	if err != nil {
		return Outcome{}, err
	}
	out, err := Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, nil, []Target{target}, nil, accessSummary("Revoke", name), author, via, sha, nil)
	settle(out, err)
	return out, err
}

// endSessionsOf begins to end every session of the person that grant names, as
// it lies in Git with blob sha, before its change is committed (EndSessions);
// its error is ErrNotReady, and then nothing may be committed. settle takes the
// answer of Submit: a change that was refused or committed nothing ends no
// session, because the right still stands. A commit whose answer was lost is
// looked up; when that fails too, settling is left out and the sessions end.
// The caller who goes away stops none of it. A grant of Keycloak groups names no
// person.
func endSessionsOf(ctx context.Context, d Deps, grant *unstructured.Unstructured, sha string) (settle func(Outcome, error), err error) {
	person, _, _ := unstructured.NestedString(grant.Object, "spec", "user", "keycloakSubject")
	if d.EndSessions == nil || person == "" {
		return func(Outcome, error) {}, nil
	}
	ended, err := d.EndSessions(ctx, person)
	if err != nil {
		return nil, fmt.Errorf("%w: the sessions of the person cannot be ended now, so the grant is not changed: %w", ErrNotReady, err)
	}
	return func(out Outcome, err error) {
		ctx := context.WithoutCancel(ctx)
		if err == nil || gitwrite.IsConflict(err) {
			ended(ctx, err == nil && !out.Noop)
			return
		}
		_, now, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, AccessPath(d.FQDN, grant.GetName()))
		if err == nil || errors.Is(err, gitwrite.ErrNotFound) {
			ended(ctx, err != nil || now != sha)
		}
	}, nil
}

// accessFile reads the file of grant name and its blob SHA. A live grant of
// catalyst-api without a file is adopted first and read once Flux has applied
// it; one of another component is ErrNotAPIGrant; neither is
// gitwrite.ErrNotFound. A file of an owner grant is ErrNotAPIGrant. A file counts as applied only once the live grant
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
	if !APIGrant(obj) {
		return nil, "", fmt.Errorf("%w (UserAccess %s)", ErrNotAPIGrant, name)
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
