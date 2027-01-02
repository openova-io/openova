// Package orgmembers is the wire contract by which a change of an
// Organization's team reaches the Organization's record (ACC-630):
//
//	tenant service       POST RecordSet, RecordRemove     body RecordChange
//	  -> catalyst-api    commits the record
//
// The two services are two modules and import this one package, so a path, a
// field or a role that one side changes is changed for both.
package orgmembers

import "net/url"

// The internal routes of catalyst-api, as patterns; {id} is the name of the
// Organization.
const (
	RecordSetPattern    = "/api/v1/internal/organizations/{id}/members"
	RecordRemovePattern = "/api/v1/internal/organizations/{id}/members/remove"
)

// NoOrganization is the error code of catalyst-api's 404 for an Organization
// that has no record.
const NoOrganization = "no-organization"

// NotThisOrganization is the error code of catalyst-api's 409 for a change
// whose TenantID is not the one the record of that name carries.
const NotThisOrganization = "not-this-organization"

// The roles the console's Team page gives. An owner is neither made nor
// removed there.
const (
	RoleAdmin  = "admin"
	RoleMember = "member"
	RoleViewer = "viewer"
)

// RecordChange is the body of the two routes. TenantID is the id of the
// Organization on which the tenant service checked the asking person's right;
// catalyst-api changes no record that carries another. Role is of the first
// route only.
type RecordChange struct {
	TenantID string `json:"tenant_id"`
	Email    string `json:"email"`
	Role     string `json:"role,omitempty"`
}

// RecordSet is the address of RecordSetPattern for the Organization slug.
func RecordSet(slug string) string {
	return "/api/v1/internal/organizations/" + url.PathEscape(slug) + "/members"
}

// RecordRemove is the address of RecordRemovePattern for the Organization slug.
func RecordRemove(slug string) string {
	return RecordSet(slug) + "/remove"
}

// ValidRole: the Team page gives this role.
func ValidRole(role string) bool {
	return role == RoleAdmin || role == RoleMember || role == RoleViewer
}
