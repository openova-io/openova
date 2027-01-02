package intent

// An invitation in the record of an Organization (ACC-666): an entry of
// spec.owners with the field invitedUntil. It gives its person one thing, the
// right to accept it: the sign-in to the Organization's console on that day or
// earlier, which takes the field away. The accounts, the groups and the grants
// are made of the people who are in.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
)

var (
	// ErrNotInvited is the refusal of an acceptance by a person whom the record
	// does not name: never invited, or withdrawn since.
	ErrNotInvited = errors.New("intent: the record names no such person")
	// ErrInvitationEnded is the refusal of an acceptance after the last day.
	ErrInvitationEnded = errors.New("intent: the invitation has ended")
)

// inviteUntil makes the entry an invitation that ends after the day until, or
// with "" the entry of a person who is in.
func inviteUntil(entry map[string]interface{}, until string) {
	if until == "" {
		delete(entry, orgroster.InvitedUntilField)
		return
	}
	entry[orgroster.InvitedUntilField] = until
}

// InviteOrganizationMember is SetOrganizationMember for a person who has not
// accepted yet: a new entry, and one that waits already, can be accepted until
// orgmembers.LastDay. The entry of a person who is in only takes the role.
func InviteOrganizationMember(ctx context.Context, d Deps, slug, tenantID, email, role string, environments *[]string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	return setOrganizationMember(ctx, d, slug, tenantID, email, role, orgmembers.LastDay(time.Now()), environments, author, via)
}

// AcceptOrganizationInvitation makes the invitation of the person with this
// e-mail, who has just proven that the mailbox is theirs, the entry of a person
// who is in. A person who is in already is a Noop. It writes nobody to the
// list: a person who is not on it gets ErrNotInvited, and one whose last day
// has passed ErrInvitationEnded. The other refusals are those of
// SetOrganizationMember.
func AcceptOrganizationInvitation(ctx context.Context, d Deps, slug, tenantID, email string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	email = ownerAddress(email)
	if slug == "" || tenantID == "" || email == "" {
		return Outcome{}, fmt.Errorf("%w: an acceptance needs an Organization with its id and an e-mail", ErrInvalid)
	}
	if err := organizationDeps(d); err != nil {
		return Outcome{}, err
	}
	// Somebody signs in and waits: the commit is the acceptance.
	d.SyncWait = time.Millisecond
	return changeMembers(ctx, d, slug, tenantID, email, func(owners []interface{}) ([]interface{}, error) {
		out, found := make([]interface{}, 0, len(owners)), false
		for _, o := range owners {
			if !ownerEntryIs(o, email) {
				out = append(out, o)
				continue
			}
			found = true
			next := map[string]interface{}{}
			for k, v := range o.(map[string]interface{}) {
				next[k] = v
			}
			if until, waits := next[orgroster.InvitedUntilField]; waits {
				if day, _ := until.(string); day == "" || orgmembers.Ended(day, time.Now()) {
					return nil, ErrInvitationEnded
				}
			}
			inviteUntil(next, "")
			out = append(out, next)
		}
		if !found {
			return nil, ErrNotInvited
		}
		return out, nil
	}, checkMemberGrant, author, via)
}

// AcceptOrganizationInvitationHere is AcceptOrganizationInvitation for a
// sign-in on the Organization's own console, where the record of that name was
// found already: its id is the one the running Organization carries.
func AcceptOrganizationInvitationHere(ctx context.Context, d Deps, slug, email string) error {
	if err := organizationDeps(d); err != nil {
		return err
	}
	live := d.Cache.Get(d.ClusterID, "organization", "", slug)
	if live == nil {
		return gitwrite.ErrNotFound
	}
	_, err := AcceptOrganizationInvitation(ctx, d, slug, live.GetLabels()[TenantIDLabel], email, gitwrite.Identity{}, gitwrite.ViaEvent)
	return err
}

// readRecord returns the record of Organization slug: its
// file, or the running Organization while that has none. A record that does not
// carry tenantID is refused with ErrNotTheOrganization, and an Organization
// without a record is gitwrite.ErrNotFound.
func readRecord(ctx context.Context, d Deps, slug, tenantID string) (*unstructured.Unstructured, error) {
	if err := organizationDeps(d); err != nil {
		return nil, err
	}
	path := OrganizationPath(d.FQDN, slug)
	content, _, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, path)
	var record *unstructured.Unstructured
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		record = d.Cache.Get(d.ClusterID, "organization", "", slug)
		// One that came from a file has lost it: it was deleted (adoptForMembers).
		if record == nil || record.GetDeletionTimestamp() != nil || record.GetAnnotations()[ChangeIDAnnotation] != "" {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		var ok bool
		if record, ok = parseFile(content); !ok {
			return nil, fmt.Errorf("intent: %s of %s/%s holds no object", path, OfferRepo.Owner, OfferRepo.Name)
		}
	}
	if !recordOf(record, tenantID) {
		return nil, ErrNotTheOrganization
	}
	return record, nil
}

// OrganizationPeople returns whom the record of Organization slug names. Its
// errors are those of readRecord.
func OrganizationPeople(ctx context.Context, d Deps, slug, tenantID string) ([]orgroster.Person, error) {
	record, err := readRecord(ctx, d, slug, tenantID)
	if err != nil {
		return nil, err
	}
	owners, _, err := unstructured.NestedSlice(record.Object, "spec", "owners")
	if err != nil {
		return nil, fmt.Errorf("intent: the owner list of Organization %s: %w", slug, err)
	}
	return orgroster.PeopleOf(owners), nil
}
