package orgintake

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// memberRoles are the roles the console's Team page gives, as the role of the
// Organization's record. The role owner is not among them: this route neither
// makes nor removes an owner.
var memberRoles = map[string]string{
	orgmembers.RoleAdmin:  "admin",
	orgmembers.RoleMember: "developer",
	orgmembers.RoleViewer: "viewer",
}

// HandleSetMember serves an invitation, and a change of the role, that the
// organizations service accepted on the console's Team page:
//
//	POST /api/v1/internal/organizations/{id}/members  {"tenant_id", "email", "role"}
//
// The role is admin, member or viewer. A person whom the record does not name
// is invited: the entry carries the last day on which the person can accept it
// (intent.InviteOrganizationMember), and the accounts and grants follow the
// acceptance. With "joined" the person is in already and takes the role
// (intent.SetOrganizationMember), from which the organization-controller makes
// the account of the Organization's sign-in and the grants. 202 with the
// change; a person the record holds with the role commits nothing and answers
// 200 "present". An owner answers 409, an unknown Organization 404. A person
// whose grant would replace one that is not of this team answers 409
// "access-recorded-elsewhere" (intent.MemberGrantError).
//
// "environments" names the Environments in which a member changes Applications;
// without the field the record keeps them. One that is not the Organization's,
// or one for another role, answers 422 "invalid-environment".
//
// tenant_id is the id of the Organization on which the organizations service
// checked the asking person's right, and the name in the address is no proof
// of it: a record that carries another id or none, and the platform's own
// Organization, answer 409 "not-this-organization" and nothing is committed.
func (rt *Route) HandleSetMember(w http.ResponseWriter, r *http.Request) {
	rt.changeMember(w, r, func(d intent.Deps, slug string, req orgmembers.RecordChange) (intent.Outcome, error) {
		if !req.Joined {
			return intent.InviteOrganizationMember(r.Context(), d, slug, req.TenantID, req.Email, memberRoles[req.Role], req.Environments, gitwrite.Identity{}, gitwrite.ViaEvent)
		}
		return intent.SetOrganizationMember(r.Context(), d, slug, req.TenantID, req.Email, memberRoles[req.Role], req.Environments, gitwrite.Identity{}, gitwrite.ViaEvent)
	}, func(req orgmembers.RecordChange) string {
		if memberRoles[req.Role] == "" {
			return fmt.Sprintf("the role %q is not admin, member or viewer", req.Role)
		}
		return ""
	}, "present")
}

// HandleRemoveMember serves the removal of a person from the team:
//
//	POST /api/v1/internal/organizations/{id}/members/remove  {"tenant_id", "email"}
//
// The person leaves the Organization's record and the file of the person's
// grant goes in the same commit (intent.RemoveOrganizationMember). 202 with
// the change; a person who is not in the record answers 200 "absent". An owner
// answers 409, an unknown Organization 404, and a record that does not carry
// tenant_id 409 as in HandleSetMember. The e-mail is in the body, not in the
// address, so that no access log holds it.
func (rt *Route) HandleRemoveMember(w http.ResponseWriter, r *http.Request) {
	rt.changeMember(w, r, func(d intent.Deps, slug string, req orgmembers.RecordChange) (intent.Outcome, error) {
		return intent.RemoveOrganizationMember(r.Context(), d, slug, req.TenantID, req.Email, gitwrite.Identity{}, gitwrite.ViaEvent)
	}, func(req orgmembers.RecordChange) string {
		return onlyAnAddress(req)
	}, "absent")
}

// HandleAcceptMember serves the sign-in of an invited person, who has proven
// that the mailbox is theirs:
//
//	POST /api/v1/internal/organizations/{id}/members/accept  {"tenant_id", "email"}
//
// The entry of the Organization's record loses its last day
// (intent.AcceptOrganizationInvitation), and the accounts and grants follow.
// 202 with the change; a person who is in already answers 200 "present". A
// person the record does not name answers 404 "not-invited", and one whose last
// day has passed 409 "invitation-ended".
func (rt *Route) HandleAcceptMember(w http.ResponseWriter, r *http.Request) {
	rt.changeMember(w, r, func(d intent.Deps, slug string, req orgmembers.RecordChange) (intent.Outcome, error) {
		return intent.AcceptOrganizationInvitation(r.Context(), d, slug, req.TenantID, req.Email, gitwrite.Identity{}, gitwrite.ViaEvent)
	}, onlyAnAddress, "present")
}

// onlyAnAddress refuses a body that says more than whom it is about.
func onlyAnAddress(req orgmembers.RecordChange) string {
	if req.Role != "" || req.Joined || req.Environments != nil {
		return "this change takes an address alone, no role and no Environment"
	}
	return ""
}

// HandleListMembers answers whom the Organization's record names, with the last
// day of each invitation that waits:
//
//	GET /api/v1/internal/organizations/{id}/members?tenant_id=...
//
// It is for the organizations service, whose Team page shows that day. A record
// that carries another tenant_id answers 409, an unknown Organization 404.
func (rt *Route) HandleListMembers(w http.ResponseWriter, r *http.Request) {
	slug, ok := rt.team(w, r, http.MethodGet)
	if !ok {
		return
	}
	d, err := intent.OrganizationsReady(r.Context(), rt.orgs)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	people, err := intent.OrganizationPeople(r.Context(), d, slug, r.URL.Query().Get("tenant_id"))
	if err != nil {
		refuseMember(w, slug, err)
		return
	}
	answer := orgmembers.RecordPeople{People: make([]orgmembers.RecordPerson, 0, len(people))}
	for _, p := range people {
		answer.People = append(answer.People, orgmembers.RecordPerson{Email: p.Email, InvitedUntil: p.InvitedUntil, Environments: p.Environments})
	}
	writeJSON(w, http.StatusOK, answer)
}

// HandleListEnvironments answers the names of the Organization's Environments,
// from which the Team page lets an owner choose:
//
//	GET /api/v1/internal/organizations/{id}/environments?tenant_id=...
//
// Its callers and refusals are those of HandleListMembers.
func (rt *Route) HandleListEnvironments(w http.ResponseWriter, r *http.Request) {
	slug, ok := rt.team(w, r, http.MethodGet)
	if !ok {
		return
	}
	d, err := intent.OrganizationsReady(r.Context(), rt.orgs)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	names, err := intent.OrganizationEnvironments(r.Context(), d, slug, r.URL.Query().Get("tenant_id"))
	if err != nil {
		refuseMember(w, slug, err)
		return
	}
	writeJSON(w, http.StatusOK, orgmembers.OrganizationEnvironments{Environments: names})
}

// team admits the organizations service and returns the name of the
// Organization the address holds. It answers what it refuses.
func (rt *Route) team(w http.ResponseWriter, r *http.Request, method string) (slug string, ok bool) {
	if r.Method != method {
		w.Header().Set("Allow", method)
		refuse(w, http.StatusMethodNotAllowed, "method-not-allowed", "this route accepts "+method+" only")
		return "", false
	}
	if !rt.admit(w, r, "the organizations service", "read or change the team of an Organization", []string{OrganizationsServiceAccount}) {
		return "", false
	}
	slug = chi.URLParam(r, "id")
	if !slugRE.MatchString(slug) {
		refuse(w, http.StatusUnprocessableEntity, "invalid-slug", fmt.Sprintf("%q is not the name of an Organization; nothing was committed", slug))
		return "", false
	}
	return slug, true
}

func (rt *Route) changeMember(w http.ResponseWriter, r *http.Request, change func(intent.Deps, string, orgmembers.RecordChange) (intent.Outcome, error), wrong func(orgmembers.RecordChange) string, noop string) {
	slug, ok := rt.team(w, r, http.MethodPost)
	if !ok {
		return
	}
	var req orgmembers.RecordChange
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err == nil {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		err = dec.Decode(&req)
	}
	if err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", "the body is not {\"tenant_id\", \"email\", \"role\"}: "+orgname.RedactedError(err)+"; nothing was committed")
		return
	}
	if req.TenantID == "" {
		refuse(w, http.StatusUnprocessableEntity, "invalid-tenant-id", "tenant_id is missing: it is the id of the Organization the change is for; nothing was committed")
		return
	}
	if req.Email, ok = orgname.PersonAddress(req.Email); !ok {
		refuse(w, http.StatusUnprocessableEntity, "invalid-email", "the e-mail is not one plain address; nothing was committed")
		return
	}
	if msg := wrong(req); msg != "" {
		refuse(w, http.StatusUnprocessableEntity, "invalid-role", msg+"; nothing was committed")
		return
	}
	d, err := intent.OrganizationsReady(r.Context(), rt.orgs)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	out, err := change(d, slug, req)
	switch {
	case err != nil:
		refuseMember(w, slug, err)
	case out.Noop:
		writeJSON(w, http.StatusOK, map[string]any{"status": noop, "organization": slug})
	default:
		intent.Answer(w, out, intent.OfferRepo, 0, nil)
	}
}

// refuseMember answers what the record of Organization slug refuses.
func refuseMember(w http.ResponseWriter, slug string, err error) {
	var grant *intent.MemberGrantError
	var environment *intent.EnvironmentError
	switch {
	case errors.As(err, &environment):
		refuse(w, http.StatusUnprocessableEntity, "invalid-environment", environment.Detail+"; nothing was committed")
	case errors.As(err, &grant):
		refuse(w, http.StatusConflict, "access-recorded-elsewhere", grant.Detail)
	case errors.Is(err, gitwrite.ErrNotFound):
		refuse(w, http.StatusNotFound, orgmembers.NoOrganization, fmt.Sprintf("there is no Organization %s on this Sovereign; nothing was committed", slug))
	case errors.Is(err, intent.ErrNotTheOrganization):
		refuse(w, http.StatusConflict, orgmembers.NotThisOrganization, fmt.Sprintf("the record %s is not the one of the Organization this change was asked for; nothing was committed", slug))
	case errors.Is(err, intent.ErrOrganizationOwner):
		refuse(w, http.StatusConflict, orgmembers.IsOwner, "this person is an owner of the Organization, and an owner is not changed on the Team page; nothing was committed")
	case errors.Is(err, intent.ErrNotInvited):
		refuse(w, http.StatusNotFound, orgmembers.NotInvited, "the record of this Organization does not name this person; nothing was committed")
	case errors.Is(err, intent.ErrInvitationEnded):
		refuse(w, http.StatusConflict, orgmembers.InvitationEnded, orgmembers.InvitationEndedText)
	default:
		intent.WriteRefusal(w, err)
	}
}
