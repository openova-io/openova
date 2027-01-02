package intent

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
)

// ErrOrganizationOwner is the refusal of a member change that names a person
// the Organization's record holds with the role owner: an invitation or a
// removal never changes an owner.
var ErrOrganizationOwner = errors.New("intent: the person is an owner of the Organization")

// ErrNotTheOrganization is the refusal of a member change for a record that is
// not the one of the Organization on which the asking person's right was
// checked: its tenant id is another or none, or it is the platform's own.
var ErrNotTheOrganization = errors.New("intent: the record is not the one of the Organization the change was asked for")

// MemberGrantError is the refusal of a role whose grant would take the place of
// a grant that is not of this Organization's owner list. Nothing was committed.
type MemberGrantError struct {
	// Detail is the sentence for the person who asked. It names the address of
	// the invited person, so the error's own text, which may be logged, is
	// without it.
	Detail string
}

func (e *MemberGrantError) Error() string {
	return "intent: the access of the person is already recorded in another way"
}

// SetOrganizationMember gives the person with this e-mail the role in the
// record of Organization slug: its file's spec.owners, the one list of who may
// enter. An e-mail is compared without regard to case. A person already on the
// list with the role is a Noop and no commit; with another role the entry
// takes the new one; anybody else is added at the end, so that the first owner
// stays first. An entry with the role owner is refused with
// ErrOrganizationOwner, and a person whose grant would replace a foreign one
// with a *MemberGrantError (checkMemberGrant). tenantID is the id of the
// Organization on which the asking person's right was checked: a record that
// does not carry it is refused with ErrNotTheOrganization. Two changes at the
// same moment are ordered by the file's blob SHA: the later one reads again.
// The person's grant follows from the list (CommitOwnerGrants).
//
// The person is in: an invitation that waited is accepted by it. Who still has
// to accept is InviteOrganizationMember's.
func SetOrganizationMember(ctx context.Context, d Deps, slug, tenantID, email, role string, environments *[]string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	return setOrganizationMember(ctx, d, slug, tenantID, email, role, "", environments, author, via)
}

// setOrganizationMember is SetOrganizationMember, and InviteOrganizationMember
// with the last day of the invitation in until.
func setOrganizationMember(ctx context.Context, d Deps, slug, tenantID, email, role, until string, environments *[]string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	email = ownerAddress(email)
	if slug == "" || tenantID == "" || email == "" || role == "" || role == "owner" {
		return Outcome{}, fmt.Errorf("%w: a member needs an Organization with its id, an e-mail and a role that is not owner", ErrInvalid)
	}
	if err := adoptForMembers(ctx, d, slug, tenantID); err != nil {
		return Outcome{}, err
	}
	if err := checkEnvironments(ctx, d, slug, tenantID, role, environments); err != nil {
		return Outcome{}, err
	}
	return changeMembers(ctx, d, slug, tenantID, email, func(owners []interface{}) ([]interface{}, error) {
		var out []interface{}
		found := false
		for _, o := range owners {
			if !ownerEntryIs(o, email) {
				out = append(out, o)
				continue
			}
			m := o.(map[string]interface{})
			if r, _ := m["role"].(string); r == "owner" {
				return nil, ErrOrganizationOwner
			}
			if found {
				continue
			}
			found = true
			next := make(map[string]interface{}, len(m))
			for k, v := range m {
				next[k] = v
			}
			next["role"] = role
			if _, waits := m[orgroster.InvitedUntilField]; waits {
				inviteUntil(next, until)
			}
			setEnvironments(next, environments)
			out = append(out, next)
		}
		if !found {
			next := map[string]interface{}{"email": email, "role": role}
			inviteUntil(next, until)
			setEnvironments(next, environments)
			out = append(out, next)
		}
		return out, nil
	}, checkMemberGrant, author, via)
}

// RemoveOrganizationMember takes the person with this e-mail off the record of
// Organization slug and deletes the file of the person's grant in the same
// commit, so that neither the Organization's sign-in nor a grant is left. A
// person who is not on the list and has no grant is a Noop. An owner is refused
// with ErrOrganizationOwner, and a record that does not carry tenantID with
// ErrNotTheOrganization. An Organization that ended, also between the two
// passes, is gitwrite.ErrNotFound, and nothing is written for it.
func RemoveOrganizationMember(ctx context.Context, d Deps, slug, tenantID, email string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	email = ownerAddress(email)
	if slug == "" || tenantID == "" || email == "" {
		return Outcome{}, fmt.Errorf("%w: a removal needs an Organization with its id and an e-mail", ErrInvalid)
	}
	drop := func(owners []interface{}) ([]interface{}, error) {
		var out []interface{}
		for _, o := range owners {
			if !ownerEntryIs(o, email) {
				out = append(out, o)
				continue
			}
			if r, _ := o.(map[string]interface{})["role"].(string); r == "owner" {
				return nil, ErrOrganizationOwner
			}
		}
		return out, nil
	}
	if err := adoptForMembers(ctx, d, slug, tenantID); err != nil {
		return Outcome{}, err
	}
	out, err := changeMembers(ctx, d, slug, tenantID, email, drop, nil, author, via)
	if err != nil || out.Noop {
		return out, err
	}
	// CommitOwnerGrants may have committed the person's grant between the read
	// and the commit above. It cannot after it, because its commit needs the
	// Organization's file as it read it; so one more pass finds what is left.
	// It adopts nothing: a file that is gone now was deleted.
	if rest, err := changeMembers(ctx, d, slug, tenantID, email, drop, nil, author, via); err != nil || !rest.Noop {
		return rest, err
	}
	return out, nil
}

// changeMembers commits the record of Organization slug with the owner list
// change makes of the present one, and with it the deletion of the grant of
// the person with this e-mail when the new list does not hold the person. The
// record needs its file (adoptForMembers).
//
// A team change ends only what the person holds in that Organization, and no
// session: those belong to the person on the whole Sovereign. The routes of the
// Organization ask its record for the role at every request (orgaccess.Records).
//
// check, when given, sees the Organization with the new list before the commit
// and refuses it with an error.
//
// The record is compared with tenantID in the version of the file that is
// committed over, so a name that changes hands in between is refused too, and
// before anything of the owner list is answered.
func changeMembers(ctx context.Context, d Deps, slug, tenantID, email string,
	change func([]interface{}) ([]interface{}, error),
	check func(ctx context.Context, d Deps, org *unstructured.Unstructured, slug, email string) error,
	author gitwrite.Identity, via gitwrite.Via,
) (Outcome, error) {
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
		if !recordOf(obj, tenantID) {
			return Outcome{}, ErrNotTheOrganization
		}
		owners, _, err := unstructured.NestedSlice(obj.Object, "spec", "owners")
		if err != nil {
			return Outcome{}, fmt.Errorf("intent: the owner list of %s: %w", path, err)
		}
		next, err := change(owners)
		if err != nil {
			return Outcome{}, err
		}
		if err := unstructured.SetNestedSlice(obj.Object, next, "spec", "owners"); err != nil {
			return Outcome{}, err
		}
		if check != nil {
			if err := check(ctx, d, obj, slug, email); err != nil {
				return Outcome{}, err
			}
		}
		deletes, err := leftGrant(ctx, d, obj, slug, email)
		if err != nil {
			return Outcome{}, err
		}
		out, err := Submit(ctx, d, scope, OfferRepo, []*unstructured.Unstructured{obj}, deletes, organizationPathOf(d.FQDN),
			organizationSummary("Update", slug), author, via, sha, nil)
		if gitwrite.IsConflict(err) && try < updateRetries {
			continue
		}
		return out, err
	}
}

// listed reports whether the owner list holds the person with this e-mail.
func listed(owners []interface{}, email string) bool {
	return slices.ContainsFunc(owners, func(o interface{}) bool { return ownerEntryIs(o, email) })
}

// recordOf reports whether org is the record of the Organization with this id
// in the tenant service. The platform's own Organization is nobody's.
func recordOf(org *unstructured.Unstructured, tenantID string) bool {
	labels := org.GetLabels()
	return tenantID != "" && labels[TenantIDLabel] == tenantID && labels[PlatformScopeLabel] != "platform"
}

// adoptForMembers gives the live Organization its file before a member change,
// when it has none yet. It is compared with tenantID first, so that a refused
// change commits no adoption either. An object that came from a file (it
// carries the identifier of its commit) is not adopted: its file was deleted,
// and the object goes when Flux prunes it. That is gitwrite.ErrNotFound.
func adoptForMembers(ctx context.Context, d Deps, slug, tenantID string) error {
	if err := organizationDeps(d); err != nil {
		return err
	}
	live := d.Cache.Get(d.ClusterID, "organization", "", slug)
	if live == nil || live.GetDeletionTimestamp() != nil {
		return nil
	}
	_, _, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, OrganizationPath(d.FQDN, slug))
	if !errors.Is(err, gitwrite.ErrNotFound) {
		return err
	}
	if !recordOf(live, tenantID) {
		return ErrNotTheOrganization
	}
	if live.GetAnnotations()[ChangeIDAnnotation] != "" {
		return err
	}
	_, err = adoptOrganizations(ctx, d, []*unstructured.Unstructured{live}, true)
	return err
}

// ownerEntryIs reports whether entry o of an owner list names the person with
// this e-mail, given as ownerAddress writes it.
func ownerEntryIs(o interface{}, email string) bool {
	m, _ := o.(map[string]interface{})
	e, _ := m["email"].(string)
	return ownerAddress(e) == email
}

// checkMemberGrant refuses the owner list of org, in which the person with this
// e-mail has a new role, when a file that is not an owner grant of this
// Organization has the name of the person's grant: CommitOwnerGrants would
// write over it. No two people of a list share a name (ownerGrantName). What
// the schema refuses is a *SchemaError, as for a new Organization.
func checkMemberGrant(ctx context.Context, d Deps, org *unstructured.Unstructured, slug, email string) error {
	if err := checkOwnerGrants(ownerGrants(org, true)); err != nil {
		return err
	}
	content, _, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, AccessPath(d.FQDN, ownerGrantName(slug, email)))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if g, ok := parseFile(content); ok && OwnerGrant(g) && g.GetLabels()[OrganizationLabel] == slug {
		return nil
	}
	return &MemberGrantError{Detail: fmt.Sprintf(
		"access for the address %s is already recorded in another way; a sovereign-admin has to remove that record first; nothing was committed", email)}
}

// leftGrant are the grant files of the person with this e-mail when the owner
// list of org does not hold the person: every owner grant of Organization slug
// with the person as its subject, also one under an earlier name. A grant
// another component or a person wrote stays.
func leftGrant(ctx context.Context, d Deps, org *unstructured.Unstructured, slug, email string) ([]Target, error) {
	owners, _, err := unstructured.NestedSlice(org.Object, "spec", "owners")
	if err != nil || listed(owners, email) {
		return nil, err
	}
	targets, err := organizationOwnerGrantTargets(ctx, d, slug)
	if err != nil {
		return nil, err
	}
	var out []Target
	for _, t := range targets {
		content, _, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, t.Path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if g, ok := parseFile(content); ok && grantSubject(g) == email {
			out = append(out, t)
		}
	}
	return out, nil
}

// adoptWithoutFile gives a live Organization without a file its file first and
// waits until Flux holds it.
func adoptWithoutFile(ctx context.Context, d Deps, slug string) error {
	live := d.Cache.Get(d.ClusterID, "organization", "", slug)
	if live == nil || live.GetDeletionTimestamp() != nil {
		return nil
	}
	_, _, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, OrganizationPath(d.FQDN, slug))
	if errors.Is(err, gitwrite.ErrNotFound) {
		_, err = adoptOrganizations(ctx, d, []*unstructured.Unstructured{live}, true)
	}
	return err
}
