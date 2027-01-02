// Package orgaccess decides who may enter an Organization, who may act on all of
// them, and which requests a session of one may send.
//
// The console host of an Organization says WHICH Organization a request is
// about. It never says that the person belongs to it: any mailbox can sign in
// with a PIN. So the person is compared with the Organization's own record at
// the three doors: the PIN sign-in on its host, the Organization hand-over and
// every request of its routes. A record that cannot be read admits nobody.
//
// The package decides and writes no answer; internal/handler does.
package orgaccess

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// MemberRole is the role of a person added through the user routes, whose
// record names no role.
const MemberRole = "member"

// Scope is one Organization: its slug, its id in the registry, its namespace
// and its console host. Any but the slug may be empty.
type Scope struct {
	Org, TenantID, Namespace, Host string
}

// Records are the places that know the people of an Organization.
type Records struct {
	Log *slog.Logger
	// Cluster is the client that reads the Organization objects.
	Cluster func() (dynamic.Interface, error)
	// Users holds the people added through the user routes; nil without it.
	Users *store.UserProvisionStore
	// Provisioning holds the first owner of a new Organization; nil without it.
	Provisioning *store.OrganizationProvisionStore
	// Registrations are the registered console hosts, SlugOfHost the
	// Organization's slug in one.
	Registrations func() []store.TenantRegistration
	SlugOfHost    func(host string) string
	// Accept makes the invitation of the person with email in the Organization
	// object of that name a membership (intent.AcceptOrganizationInvitationHere).
	// Nil accepts nothing.
	Accept func(ctx context.Context, name, email string) error
}

// RoleOf returns the role of the person with email in the Organization of
// scope, or "" when the Organization does not know them. Its record has two
// halves: spec.owners of the Organization object, and the people added through
// POST /api/v1/org/users. An error means the first half could not be read: a
// role beside it is one the person has, and they may have a higher one.
func (a Records) RoleOf(ctx context.Context, scope Scope, email string) (string, error) {
	p, err := a.personOf(ctx, scope, email)
	return p.role, err
}

// person is what the record of an Organization says about one address.
type person struct {
	// role is RoleOf's answer, entry the person's entry of spec.owners and
	// object the name of the Organization object that holds it.
	role   string
	entry  orgroster.Person
	object string
}

func (a Records) personOf(ctx context.Context, scope Scope, email string) (person, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return person{}, nil
	}
	people, object, err := a.ownersOf(ctx, scope)
	p := person{role: orgroster.RoleOf(people, email), object: object}
	p.entry, _ = orgroster.Find(people, email)
	if p.role != "" {
		return p, nil
	}
	if a.added(scope, email) {
		p.role = MemberRole
	}
	return p, err
}

// added reports whether the person was added through POST /api/v1/org/users.
// That makes a member without any entry of spec.owners.
func (a Records) added(scope Scope, email string) bool {
	if a.Users == nil || scope.TenantID == "" {
		return false
	}
	return slices.ContainsFunc(a.Users.List(scope.TenantID), func(u store.UserProvisionRecord) bool {
		return u.State != store.UPSDeleted && orgname.SamePerson(u.Email, email)
	})
}

// OwnersOf returns the people spec.owners lists. The object has the name of the
// Organization's namespace. An Organization whose namespace is org-<id> has its
// name in the provisioning record, which also carries the first owner until the
// object exists: a new customer arrives on the console before it does.
func (a Records) OwnersOf(ctx context.Context, scope Scope) ([]orgroster.Person, error) {
	people, _, err := a.ownersOf(ctx, scope)
	return people, err
}

// ownersOf is OwnersOf with the name of the object that answered.
func (a Records) ownersOf(ctx context.Context, scope Scope) (people []orgroster.Person, object string, err error) {
	dyn, err := a.Cluster()
	if err != nil {
		return nil, "", err
	}
	name := strings.ToLower(strings.TrimSpace(scope.Namespace))
	if name == "" {
		name = strings.ToLower(strings.TrimSpace(scope.Org))
	}
	if name != "" {
		people, err := orgroster.People(ctx, dyn, name)
		if !errors.Is(err, orgroster.ErrNotFound) {
			return people, name, err
		}
	}
	if a.Provisioning == nil || scope.TenantID == "" {
		return nil, "", nil
	}
	rec, ok := a.Provisioning.Get(scope.TenantID)
	if !ok {
		return nil, "", nil
	}
	if slug := strings.ToLower(strings.TrimSpace(rec.Subdomain)); slug != "" && slug != name {
		people, err := orgroster.People(ctx, dyn, slug)
		if !errors.Is(err, orgroster.ErrNotFound) {
			return people, slug, err
		}
	}
	if first := strings.TrimSpace(rec.AdminEmail); first != "" {
		return []orgroster.Person{{Email: first, Role: "owner"}}, "", nil
	}
	return nil, "", nil
}

// RefusalOf is the answer to a person who may not enter the Organization of
// scope: 403 when it does not list them with a role of roleRights, 503 when its
// record could not be read. Status 0 admits them; what they may do there is
// Admit's. The caller has the person's sign-in: an invitation that
// waited is accepted here.
func (a Records) RefusalOf(ctx context.Context, scope Scope, email string) (status int, code, detail string) {
	p, err := a.personOf(ctx, scope, email)
	if status, code, detail = a.refusal(scope, p, err, rightRead); status != 0 || p.entry.InvitedUntil == "" || a.Accept == nil {
		return status, code, detail
	}
	return a.acceptInvitation(ctx, scope, p, email)
}

// ScopeOfSession is the Organization a session names, for a request whose host
// names none. The session has its slug only, so its registration is looked up;
// two different Organizations with that slug leave it unknown, which admits
// nobody.
func (a Records) ScopeOfSession(claims *auth.Claims) Scope {
	org := strings.ToLower(strings.TrimSpace(claims.Org))
	found := Scope{Org: org}
	if org == "" {
		return found
	}
	for _, t := range a.Registrations() {
		if t.TenantKind != store.TenantKindOrg || (a.SlugOfHost(t.Host) != org && !strings.EqualFold(t.TenantID, org)) {
			continue
		}
		if found.TenantID != "" && found.TenantID != t.TenantID {
			return Scope{}
		}
		found.TenantID, found.Namespace, found.Host = t.TenantID, strings.TrimSpace(t.OrganizationNamespace), t.Host
	}
	return found
}

// objectName is what the Organization CRD accepts as a name.
var objectName = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)

// ObjectNames are the names the object of the registered Organization may have,
// by the rule OwnersOf finds it with: its namespace (the slug of its console
// host only while it has none), then the slug of its provisioning record.
func (a Records) ObjectNames(tenant store.TenantRegistration) []string {
	first, recorded := tenant.OrganizationNamespace, ""
	if strings.TrimSpace(first) == "" {
		first = a.SlugOfHost(tenant.Host)
	}
	if a.Provisioning != nil && tenant.TenantID != "" {
		if rec, ok := a.Provisioning.Get(tenant.TenantID); ok {
			recorded = rec.Subdomain
		}
	}
	names := []string{}
	for _, n := range []string{first, recorded} {
		n = strings.ToLower(strings.TrimSpace(n))
		if objectName.MatchString(n) && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names
}
