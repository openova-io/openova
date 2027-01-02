package orgaccess

import (
	"context"
	"net/http"
	"strings"

	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// MayManageUsers reports whether the session may add, remove and list the users
// of the Organization whose record lists people. Its owner and its admin may,
// and a sovereign-admin; an agent token has the rights of the person it acts
// for. A person added through the user routes is in no such list, so they may
// not. Without a session gate (claims nil) there is no person to compare.
func MayManageUsers(claims *auth.Claims, people []orgroster.Person) bool {
	if claims == nil || IsSovereignAdmin(claims) {
		return true
	}
	switch orgroster.RoleOf(people, claims.Email) {
	case "owner", "admin":
		return true
	}
	return false
}

// UsersView is what one session may see of the people of an Organization.
type UsersView struct {
	// CanManage: the session may add and remove users, and sees all of them.
	CanManage bool
	// Owners are the people of the Organization's own record the session may
	// see, never nil.
	Owners []orgroster.Person

	self string
}

// Shows reports whether the session may see the person with email: everybody
// for an administrator, themselves for anybody else.
func (v UsersView) Shows(email string) bool {
	return v.CanManage || orgname.SamePerson(email, v.self)
}

// UsersOf reads the people of the Organization registered as t, as far as the
// session may see them. An error means the record could not be read.
func (a Records) UsersOf(ctx context.Context, claims *auth.Claims, t store.TenantRegistration) (UsersView, error) {
	people, err := a.OwnersOf(ctx, Scope{Org: a.SlugOfHost(t.Host), TenantID: t.TenantID, Namespace: t.OrganizationNamespace})
	if err != nil {
		return UsersView{}, err
	}
	v := UsersView{CanManage: MayManageUsers(claims, people), Owners: []orgroster.Person{}}
	if claims != nil {
		v.self = strings.TrimSpace(claims.Email)
	}
	for _, p := range people {
		if v.Shows(p.Email) {
			v.Owners = append(v.Owners, p)
		}
	}
	return v, nil
}

// RefusalOfUserManager is the answer to a session that may not add or remove
// users of the Organization registered as t: 403 when its record does not name
// the person an administrator, 503 when it could not be read. Status 0 admits
// them. OrgScopeGuard has checked the person's role; an agent token is checked
// here.
func (a Records) RefusalOfUserManager(ctx context.Context, claims *auth.Claims, t store.TenantRegistration) (status int, code, detail string) {
	if MayManageUsers(claims, nil) {
		return 0, "", ""
	}
	view, err := a.UsersOf(ctx, claims, t)
	switch {
	case err != nil:
		a.Log.Error("org users: the record could not be read", "tenant", t.TenantID, "err", err)
		return http.StatusServiceUnavailable, "org-membership-unavailable", "the people of this Organization could not be read; try again"
	case view.CanManage:
		return 0, "", ""
	}
	a.Log.Warn("org users: change refused, not an administrator of the Organization", "tenant", t.TenantID)
	return http.StatusForbidden, "org-admin-required", "only an administrator of this Organization may add or remove its users"
}
