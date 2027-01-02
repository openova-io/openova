package orgaccess

import (
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
)

// right is what a role may do with an Organization; the zero value is nothing.
type right int

const (
	rightNone right = iota
	rightRead
	rightChange
)

// roleRights is every role a person's record in an Organization can name and
// what it allows on the routes of that Organization. A role that is not here
// allows nothing.
//
//	owner, admin               read and change
//	developer, viewer, member  read
//
// The first four are the roles of spec.owners (the Organization CRD); the Team
// page's Member is developer. MemberRole is a person added through the user
// routes. Installing for a person needs admin or owner in that same record
// (docs/contracts/model-contract.md 2.2), applications.* begins at admin
// (docs/ARCHITECTURE.md 10.4), and the organizations service asks for the same.
// docs/GLOSSARY.md gives a developer install rights inside specific
// Environments only; the record names no Environment for a person, so there is
// none in which this table could give them.
//
// It is the least a request needs. A route may ask for more: the settings of
// an Organization are its owners' to change.
var roleRights = map[string]right{
	"owner":     rightChange,
	"admin":     rightChange,
	"developer": rightRead,
	"viewer":    rightRead,
	MemberRole:  rightRead,
}

func rightOf(role string) right { return roleRights[strings.ToLower(strings.TrimSpace(role))] }

// needs is the right a request of this method needs. Only GET, HEAD and OPTIONS
// read; every other method is a change, also one that nobody has thought of.
func needs(method string) right {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return rightRead
	}
	return rightChange
}

// RefusalOfRequest is the answer to a request of the person with email to a
// route of the Organization of scope: that of RefusalOf, and 403 when the
// person's role does not allow what the method does. Status 0 admits it.
func (a Records) RefusalOfRequest(r *http.Request, scope Scope, email string) (status int, code, detail string) {
	p, err := a.personOf(r.Context(), scope, email)
	return a.refusal(scope, p, err, needs(r.Method))
}

// refusal is the answer to a person without the right needed. A right that the
// record would have to give is not refused while the record cannot be read: err
// is the one of that reading.
func (a Records) refusal(scope Scope, p person, err error, needed right) (status int, code, detail string) {
	role := p.role
	switch {
	case rightOf(role) >= needed:
		return 0, "", ""
	case err != nil:
		a.Log.Error("org membership: the record could not be read", "org", scope.Org, "err", err)
		return http.StatusServiceUnavailable, "org-membership-unavailable", "the members of this Organization could not be read; try again"
	case rightOf(role) >= rightRead:
		a.Log.Warn("org membership: change refused, the role reads only", "org", scope.Org, "role", role)
		return http.StatusForbidden, "org-admin-required", "your role in this Organization may read; a change needs its owner or an administrator"
	}
	if orgmembers.Ended(p.entry.InvitedUntil, time.Now()) {
		a.Log.Warn("org membership: refused, the invitation has ended", "org", scope.Org)
		return http.StatusForbidden, orgmembers.InvitationEnded, orgmembers.InvitationEndedText
	}
	a.Log.Warn("org membership: refused, not an owner or member", "org", scope.Org, "role", role)
	return http.StatusForbidden, "org-membership-required", "you are not an owner or member of this Organization"
}
