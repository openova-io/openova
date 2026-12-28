package intent

// Batch B1 (CTL-180): the Organization routes commit the file of an
// Organization to the fleet repository OfferRepo, at
// clusters/<fqdn>/intent/organizations/<slug>.yaml (contract C4, 2.1), with
// the scope fleet-intent, and the Kustomization sovereign-intent applies it.
// This file holds the three writes, the adoption of the Organizations that
// run before the routes moved, and the dependencies of the routes.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// PlatformScopeLabel is "platform" on the Sovereign's own Organization, which
// its own API commits at start-up (CommitControlPlane, CTL-182); adoption
// leaves it out.
const PlatformScopeLabel = "openova.io/scope"

// organizationErr is an error of the Organization routes with its own text
// that errors.Is matches to the error is of this package, so that Refusal
// answers it as it answers is.
type organizationErr struct {
	msg string
	is  error
}

func (e organizationErr) Error() string        { return e.msg }
func (e organizationErr) Is(target error) bool { return target == e.is }

var (
	// ErrOrganizationsNotReady: the live Organizations are not adopted yet;
	// the Organization routes answer 503 intent-not-ready. It is ErrNotReady.
	ErrOrganizationsNotReady error = organizationErr{"intent: the existing Organizations are not adopted yet", ErrNotReady}
	// errOrganizationsNotConfigured is ErrNotConfigured of the Organization routes.
	errOrganizationsNotConfigured error = organizationErr{"intent: the Organization routes have no commit library or informer cache", ErrNotConfigured}
	// ErrOrganizationExists: a create names an Organization that runs and has
	// no file (one the storefront's provisioning service created after the
	// adoption, or one marked for deletion). It is ErrExists.
	ErrOrganizationExists error = organizationErr{"intent: an Organization of that name runs and has no file", ErrExists}
)

// OrganizationsDir is the folder of the Organization files of Sovereign fqdn.
func OrganizationsDir(fqdn string) string {
	return "clusters/" + fqdn + "/intent/organizations"
}

// OrganizationPath is the file of Organization slug of Sovereign fqdn.
func OrganizationPath(fqdn, slug string) string {
	return OrganizationsDir(fqdn) + "/" + slug + ".yaml"
}

// OrganizationsReady returns the dependencies deps gives under the request's
// ctx. A nil deps, one that fails other than with ErrNotReady, or one without
// Git or Cache, is ErrNotConfigured; ErrNotReady is passed on as it is.
func OrganizationsReady(ctx context.Context, deps func(context.Context) (Deps, error)) (Deps, error) {
	if deps == nil {
		return Deps{}, errOrganizationsNotConfigured
	}
	d, err := deps(ctx)
	switch {
	case errors.Is(err, ErrNotReady):
		return Deps{}, err
	case err != nil:
		return Deps{}, fmt.Errorf("%w: %v", errOrganizationsNotConfigured, err)
	case d.Git == nil || d.Cache == nil:
		return Deps{}, errOrganizationsNotConfigured
	}
	return d, nil
}

// organizationDeps refuses Deps that cannot write an Organization: no commit
// library, no cache, or an FQDN that names no folder.
func organizationDeps(d Deps) error {
	if err := offerDeps(d); err != nil {
		return err
	}
	if d.Cache == nil {
		return fmt.Errorf("%w: Deps needs Cache", ErrInvalid)
	}
	return nil
}

// organizationSummary is the first line of the commit of a change of
// Organization slug, at most 72 characters.
func organizationSummary(verb, slug string) string {
	s := verb + " Organization " + slug
	if len(s) > 72 {
		s = s[:72]
	}
	return s
}

// CreateOrganization commits obj, an Organization, at its OrganizationPath
// with IfMatch gitwrite.AbsentSHA, and in the same commit the grant of each
// of its owners (OwnerGrants) at its AccessPath, and waits up to SyncWait
// until the cache shows them all carrying the change. A file of that name is
// a *gitwrite.ConflictError; a live Organization of that name without a file
// is ErrOrganizationExists. obj and the grants are checked against the schema
// of their kinds before the commit: a refusal is a *SchemaError and commits
// nothing.
func CreateOrganization(ctx context.Context, d Deps, obj *unstructured.Unstructured, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := organizationDeps(d); err != nil {
		return Outcome{}, err
	}
	if obj == nil || obj.GetKind() != "Organization" || obj.GetName() == "" {
		return Outcome{}, fmt.Errorf("%w: CreateOrganization needs an Organization with a name", ErrInvalid)
	}
	slug, scope := obj.GetName(), gitwrite.FleetIntent(d.FQDN)
	if d.Cache.Get(d.ClusterID, "organization", "", slug) != nil {
		if _, _, err := d.Git.Read(ctx, scope, OfferRepo, OrganizationPath(d.FQDN, slug)); errors.Is(err, gitwrite.ErrNotFound) {
			return Outcome{}, fmt.Errorf("%w: Organization %s", ErrOrganizationExists, slug)
		}
	}
	grants := OwnerGrants(obj)
	if err := checkOwnerGrants(grants); err != nil {
		return Outcome{}, err
	}
	return Submit(ctx, d, scope, OfferRepo, append([]*unstructured.Unstructured{obj}, grants...), nil, organizationOrGrantPathOf(d.FQDN),
		organizationSummary("Create", slug), author, via, gitwrite.AbsentSHA, nil)
}

// organizationOrGrantPathOf is the file of an Organization or of the grant of
// one of its owners.
func organizationOrGrantPathOf(fqdn string) func(*unstructured.Unstructured) string {
	return func(obj *unstructured.Unstructured) string {
		if obj.GetKind() == "UserAccess" {
			return AccessPath(fqdn, obj.GetName())
		}
		return OrganizationPath(fqdn, obj.GetName())
	}
}

// ReadOrganization reads the file of Organization slug as Git holds it: the
// object and the blob SHA of the file. A missing file is gitwrite.ErrNotFound.
// The internal create route (CTL-205) reads it to answer a repeated order.
func ReadOrganization(ctx context.Context, d Deps, slug string) (*unstructured.Unstructured, string, error) {
	if err := organizationDeps(d); err != nil {
		return nil, "", err
	}
	path := OrganizationPath(d.FQDN, slug)
	content, sha, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, path)
	if err != nil {
		return nil, "", err
	}
	obj, ok := parseFile(content)
	if !ok {
		return nil, "", fmt.Errorf("intent: %s of %s/%s holds no object", path, OfferRepo.Owner, OfferRepo.Name)
	}
	return obj, sha, nil
}

func organizationPathOf(fqdn string) func(*unstructured.Unstructured) string {
	return func(obj *unstructured.Unstructured) string { return OrganizationPath(fqdn, obj.GetName()) }
}

// UpdateOrganization reads the file of Organization slug, applies mutate to
// it and commits it after the check of its schema. With ifMatch the file must
// have that blob SHA; without it a conflict is retried up to three times, each
// time on the file read again. A missing file is gitwrite.ErrNotFound.
func UpdateOrganization(ctx context.Context, d Deps, slug, ifMatch string, mutate func(*unstructured.Unstructured) error, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := organizationDeps(d); err != nil {
		return Outcome{}, err
	}
	if mutate == nil {
		return Outcome{}, fmt.Errorf("%w: UpdateOrganization needs mutate", ErrInvalid)
	}
	scope, path := gitwrite.FleetIntent(d.FQDN), OrganizationPath(d.FQDN, slug)
	for try := 0; ; try++ {
		content, sha, err := d.Git.Read(ctx, scope, OfferRepo, path)
		if err != nil {
			return Outcome{}, err
		}
		obj, ok := parseFile(content)
		if !ok {
			return Outcome{}, fmt.Errorf("intent: %s of %s/%s holds no object", path, OfferRepo.Owner, OfferRepo.Name)
		}
		if err := mutate(obj); err != nil {
			return Outcome{}, err
		}
		want := ifMatch
		if want == "" {
			want = sha
		}
		out, err := Submit(ctx, d, scope, OfferRepo, []*unstructured.Unstructured{obj}, nil, organizationPathOf(d.FQDN),
			organizationSummary("Update", slug), author, via, want, nil)
		if gitwrite.IsConflict(err) && ifMatch == "" && try < updateRetries {
			continue
		}
		return out, err
	}
}

// DeleteOrganization deletes the file of Organization slug and, in the same
// commit, the files of its Environments (organizationEnvironmentTargets) and
// of the grants of its owners (organizationOwnerGrantTargets: a file carries
// no owner reference, so the garbage collector does not delete such a grant);
// Flux prunes the objects, and the organization-controller's finalizers then
// remove the Organization in every region. A live Organization without a
// file (one the storefront's provisioning service created after the
// adoption) is adopted first and awaited, so that Flux holds it and prunes
// it; not applied within SyncWait is ErrNotReady. The deletion is applied
// once the cache shows the objects gone or marked for deletion: the
// finalizers hold them while the Organization is torn down, longer than
// SyncWait.
func DeleteOrganization(ctx context.Context, d Deps, slug string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	return DeleteOrganizationIf(ctx, d, slug, nil, author, via)
}

// DeleteOrganizationIf is DeleteOrganization for a caller that means one
// Organization and not whichever holds the name slug now: is judges the
// Organization that holds it, its file or, without a file, its live object,
// and an error of is ends the deletion with nothing written. The deletion is
// bound to the file that was judged: a file that changed or was created
// afterwards is a conflict, never deleted. Without a file and without an
// object there is nothing to judge, and is is not called. A nil is accepts
// every Organization.
func DeleteOrganizationIf(ctx context.Context, d Deps, slug string, is func(*unstructured.Unstructured) error, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := organizationDeps(d); err != nil {
		return Outcome{}, err
	}
	if slug == "" {
		return Outcome{}, fmt.Errorf("%w: DeleteOrganization needs a name", ErrInvalid)
	}
	scope, path := gitwrite.FleetIntent(d.FQDN), OrganizationPath(d.FQDN, slug)
	judged := ""
	if is != nil {
		held, sha, err := ReadOrganization(ctx, d, slug)
		if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
			return Outcome{}, err
		}
		if err != nil {
			held, sha = d.Cache.Get(d.ClusterID, "organization", "", slug), gitwrite.AbsentSHA
		}
		if held != nil {
			if err := is(held); err != nil {
				return Outcome{}, err
			}
		}
		judged = sha
	}
	if live := d.Cache.Get(d.ClusterID, "organization", "", slug); live != nil && live.GetDeletionTimestamp() == nil {
		_, _, err := d.Git.Read(ctx, scope, OfferRepo, path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			_, err = adoptOrganizations(ctx, d, []*unstructured.Unstructured{live}, true)
			if err == nil && is != nil {
				// The file is the object that was judged above.
				_, judged, err = ReadOrganization(ctx, d, slug)
			}
		}
		if err != nil {
			return Outcome{}, err
		}
	}
	envs, err := organizationEnvironmentTargets(ctx, d, slug)
	if err != nil {
		return Outcome{}, err
	}
	grants, err := organizationOwnerGrantTargets(ctx, d, slug)
	if err != nil {
		return Outcome{}, err
	}
	targets := append(append([]Target{{APIVersion: "orgs.openova.io/v1", Kind: "Organization", Name: slug, Path: path}}, envs...), grants...)
	d.Cache = deleting{d.Cache}
	return Submit(ctx, d, scope, OfferRepo, nil, targets, nil, organizationSummary("Delete", slug), author, via, judged, nil)
}

// AdoptOrganizations records what is live: it writes the file of every live
// Organization that has none, is not the Sovereign's own (PlatformScopeLabel
// "platform") and is not marked for deletion, in one commit with the summary
// "Adopt existing Organizations", by the controller. It judges nothing: an
// Organization whose spec fails its schema is adopted as it runs. A file holds
// apiVersion, kind, name, labels, annotations and spec; never status,
// finalizers or deletionTimestamp. An Organization marked for deletion had its
// file deleted and finalizers hold it while it is torn down: a file would
// bring it back. It does not wait for Flux. Nothing to adopt commits nothing.
// It returns the names it adopted.
func AdoptOrganizations(ctx context.Context, d Deps, live []*unstructured.Unstructured) ([]string, error) {
	return adoptOrganizations(ctx, d, live, false)
}

// adoptOrganizations is AdoptOrganizations; with wait it waits up to SyncWait
// until the cache shows the adopted files applied, and is ErrNotReady when
// they are not.
func adoptOrganizations(ctx context.Context, d Deps, live []*unstructured.Unstructured, wait bool) ([]string, error) {
	if err := organizationDeps(d); err != nil {
		return nil, err
	}
	scope := gitwrite.FleetIntent(d.FQDN)
	entries, err := d.Git.List(ctx, scope, OfferRepo, OrganizationsDir(d.FQDN))
	if err != nil {
		return nil, err
	}
	have := map[string]bool{} // by repository path
	for _, e := range entries {
		have[e.Path] = true
	}
	changeID := gitwrite.NewChangeID()
	change := gitwrite.Change{Scope: scope, Repo: OfferRepo, Summary: "Adopt existing Organizations", ChangeID: changeID, Via: gitwrite.ViaController}
	var adopted []string
	var ws []waitTarget
	for _, o := range live {
		if o == nil || o.GetKind() != "Organization" || o.GetName() == "" || o.GetLabels()[PlatformScopeLabel] == "platform" ||
			o.GetDeletionTimestamp() != nil || have[OrganizationPath(d.FQDN, o.GetName())] {
			continue
		}
		b, err := intentFile(o, changeID)
		if err != nil {
			return nil, err
		}
		change.Files = append(change.Files, gitwrite.FileChange{Path: OrganizationPath(d.FQDN, o.GetName()), Op: gitwrite.OpUpsert, Content: b, IfMatch: gitwrite.AbsentSHA})
		ws = append(ws, waitTarget{kind: "organization", name: o.GetName(), wantID: changeID})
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
