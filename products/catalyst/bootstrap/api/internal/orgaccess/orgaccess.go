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
	"net/http"
	"regexp"
	"slices"
	"strings"

	"k8s.io/client-go/dynamic"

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
}

// RoleOf returns the role of the person with email in the Organization of
// scope, or "" when the Organization does not know them. Its record has two
// halves: spec.owners of the Organization object, and the people added through
// POST /api/v1/org/users. An error means the record could not be read.
func (a Records) RoleOf(ctx context.Context, scope Scope, email string) (string, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return "", nil
	}
	role, err := a.ownerRole(ctx, scope, email)
	if role != "" {
		return role, nil
	}
	if s := a.Users; s != nil && scope.TenantID != "" {
		for _, u := range s.List(scope.TenantID) {
			if u.State != store.UPSDeleted && strings.EqualFold(strings.TrimSpace(u.Email), email) {
				return MemberRole, nil
			}
		}
	}
	return "", err
}

// ownerRole is the role spec.owners gives this person.
func (a Records) ownerRole(ctx context.Context, scope Scope, email string) (string, error) {
	people, err := a.OwnersOf(ctx, scope)
	return orgroster.RoleOf(people, email), err
}

// OwnersOf returns the people spec.owners lists. The object has the name of the
// Organization's namespace. An Organization whose namespace is org-<id> has its
// name in the provisioning record, which also carries the first owner until the
// object exists: a new customer arrives on the console before it does.
func (a Records) OwnersOf(ctx context.Context, scope Scope) ([]orgroster.Person, error) {
	dyn, err := a.Cluster()
	if err != nil {
		return nil, err
	}
	name := strings.ToLower(strings.TrimSpace(scope.Namespace))
	if name == "" {
		name = strings.ToLower(strings.TrimSpace(scope.Org))
	}
	if name != "" {
		people, err := orgroster.People(ctx, dyn, name)
		if !errors.Is(err, orgroster.ErrNotFound) {
			return people, err
		}
	}
	if a.Provisioning == nil || scope.TenantID == "" {
		return nil, nil
	}
	rec, ok := a.Provisioning.Get(scope.TenantID)
	if !ok {
		return nil, nil
	}
	if slug := strings.ToLower(strings.TrimSpace(rec.Subdomain)); slug != "" && slug != name {
		people, err := orgroster.People(ctx, dyn, slug)
		if !errors.Is(err, orgroster.ErrNotFound) {
			return people, err
		}
	}
	if first := strings.TrimSpace(rec.AdminEmail); first != "" {
		return []orgroster.Person{{Email: first, Role: "owner"}}, nil
	}
	return nil, nil
}

// RefusalOf is the answer to a person who may not enter the Organization of
// scope: 403 when it does not list them, 503 when its record could not be read.
// Status 0 admits them.
func (a Records) RefusalOf(ctx context.Context, scope Scope, email string) (status int, code, detail string) {
	role, err := a.RoleOf(ctx, scope, email)
	switch {
	case role != "":
		return 0, "", ""
	case err != nil:
		a.Log.Error("org membership: the record could not be read", "org", scope.Org, "err", err)
		return http.StatusServiceUnavailable, "org-membership-unavailable", "the members of this Organization could not be read; try again"
	}
	a.Log.Warn("org membership: refused, not an owner or member", "org", scope.Org, "email", email)
	return http.StatusForbidden, "org-membership-required", "you are not an owner or member of this Organization"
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
