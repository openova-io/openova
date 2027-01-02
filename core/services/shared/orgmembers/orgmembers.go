// Package orgmembers is the wire contract by which a change of an
// Organization's team reaches the Organization's record (ACC-630):
//
//	tenant service       POST RecordSet, RecordRemove, RecordAccept   body RecordChange
//	                     GET  RecordRead                              answer RecordPeople
//	                     GET  RecordEnvironments                      answer OrganizationEnvironments
//	  -> catalyst-api    commits the record, or reads it
//
// The two services are two modules and import this one package, so a path, a
// field or a role that one side changes is changed for both.
package orgmembers

import "net/url"

// The internal routes of catalyst-api, as patterns; {id} is the name of the
// Organization. RecordSetPattern also answers GET, with RecordPeople.
const (
	RecordSetPattern    = "/api/v1/internal/organizations/{id}/members"
	RecordRemovePattern = "/api/v1/internal/organizations/{id}/members/remove"
	RecordAcceptPattern = "/api/v1/internal/organizations/{id}/members/accept"

	RecordEnvironmentsPattern = "/api/v1/internal/organizations/{id}/environments"
)

// NoOrganization is the error code of catalyst-api's 404 for an Organization
// that has no record.
const NoOrganization = "no-organization"

// NotThisOrganization is the error code of catalyst-api's 409 for a change
// whose TenantID is not the one the record of that name carries.
const NotThisOrganization = "not-this-organization"

// IsOwner is the error code of the 409 for a change of a person who owns the
// Organization.
const IsOwner = "is-owner"

// NotInvited is the error code of RecordAccept's 404 for a person whom the
// record does not name.
const NotInvited = "not-invited"

// InvitationEnded is the error code for an invitation whose last day has
// passed, and InvitationEndedText what the invited person reads.
const (
	InvitationEnded     = "invitation-ended"
	InvitationEndedText = "This invitation has ended. Ask an owner or an administrator of the Organization to send it again."
)

// The roles the console's Team page gives. An owner is neither made nor
// removed there.
const (
	RoleAdmin  = "admin"
	RoleMember = "member"
	RoleViewer = "viewer"
)

// RecordChange is the body of the changing routes. TenantID is the id of the
// Organization on which the tenant service checked the asking person's right;
// catalyst-api changes no record that carries another. Role and Joined are of
// RecordSet only.
type RecordChange struct {
	TenantID string `json:"tenant_id"`
	Email    string `json:"email"`
	Role     string `json:"role,omitempty"`
	// Joined says that the person is in the Organization already. Without it a
	// person the record does not name is invited: the entry carries the last day
	// on which the invitation can be accepted (LastDay), and one that waits
	// already gets a new last day.
	Joined bool `json:"joined,omitempty"`
	// Environments are the names of the Environments in which a person of
	// RoleMember installs, upgrades and removes Applications; the other roles
	// take none. They replace those of the record; nil leaves them, and a person
	// whose record names none reads only.
	Environments *[]string `json:"environments,omitempty"`
}

// RecordPeople is the answer of RecordRead: whom the record names.
type RecordPeople struct {
	People []RecordPerson `json:"people"`
}

// RecordPerson is one person of the record. InvitedUntil is the last day of an
// invitation that nobody has accepted yet; a person who is in has none.
type RecordPerson struct {
	Email        string `json:"email"`
	InvitedUntil string `json:"invited_until,omitempty"`
	// Environments are those of RecordChange, as the record holds them.
	Environments []string `json:"environments,omitempty"`
}

// OrganizationEnvironments is the answer of RecordEnvironments: the names a
// RecordChange can give.
type OrganizationEnvironments struct {
	Environments []string `json:"environments"`
}

// RecordSet is the address of RecordSetPattern for the Organization slug.
func RecordSet(slug string) string {
	return "/api/v1/internal/organizations/" + url.PathEscape(slug) + "/members"
}

// RecordRead is the address of RecordSetPattern for a GET: the people of the
// Organization slug, whose id is tenantID.
func RecordRead(slug, tenantID string) string {
	return RecordSet(slug) + "?tenant_id=" + url.QueryEscape(tenantID)
}

// RecordEnvironments is the address of RecordEnvironmentsPattern for a GET: the
// Environments of the Organization slug, whose id is tenantID.
func RecordEnvironments(slug, tenantID string) string {
	return "/api/v1/internal/organizations/" + url.PathEscape(slug) + "/environments?tenant_id=" + url.QueryEscape(tenantID)
}

// RecordRemove is the address of RecordRemovePattern for the Organization slug.
func RecordRemove(slug string) string {
	return RecordSet(slug) + "/remove"
}

// RecordAccept is the address of RecordAcceptPattern for the Organization slug.
func RecordAccept(slug string) string {
	return RecordSet(slug) + "/accept"
}

// ValidRole: the Team page gives this role.
func ValidRole(role string) bool {
	return role == RoleAdmin || role == RoleMember || role == RoleViewer
}
