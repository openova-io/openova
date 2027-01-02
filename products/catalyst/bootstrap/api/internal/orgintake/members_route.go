package orgintake

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"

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
// The role is admin, member or viewer. The person enters the Organization's
// record (intent.SetOrganizationMember), from which the organization-controller
// makes the account of the Organization's sign-in and the grants. 202 with the
// change; a person the record holds with the role commits nothing and answers
// 200 "present". An owner answers 409, an unknown Organization 404. A person
// whose grant would replace one that is not of this team answers 409
// "access-recorded-elsewhere" (intent.MemberGrantError).
//
// tenant_id is the id of the Organization on which the organizations service
// checked the asking person's right, and the name in the address is no proof
// of it: a record that carries another id or none, and the platform's own
// Organization, answer 409 "not-this-organization" and nothing is committed.
func (rt *Route) HandleSetMember(w http.ResponseWriter, r *http.Request) {
	rt.changeMember(w, r, func(d intent.Deps, slug string, req orgmembers.RecordChange) (intent.Outcome, error) {
		return intent.SetOrganizationMember(r.Context(), d, slug, req.TenantID, req.Email, memberRoles[req.Role], gitwrite.Identity{}, gitwrite.ViaEvent)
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
		if req.Role != "" {
			return "a removal takes no role"
		}
		return ""
	}, "absent")
}

func (rt *Route) changeMember(w http.ResponseWriter, r *http.Request, change func(intent.Deps, string, orgmembers.RecordChange) (intent.Outcome, error), wrong func(orgmembers.RecordChange) string, noop string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		refuse(w, http.StatusMethodNotAllowed, "method-not-allowed", "this route accepts POST only")
		return
	}
	if !rt.admit(w, r, "the organizations service", "change the team of an Organization", []string{OrganizationsServiceAccount}) {
		return
	}
	slug := chi.URLParam(r, "id")
	if !slugRE.MatchString(slug) {
		refuse(w, http.StatusUnprocessableEntity, "invalid-slug", fmt.Sprintf("%q is not the name of an Organization; nothing was committed", slug))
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
		refuse(w, http.StatusBadRequest, "invalid-body", "the body is not {\"tenant_id\", \"email\", \"role\"}: "+err.Error()+"; nothing was committed")
		return
	}
	if req.TenantID == "" {
		refuse(w, http.StatusUnprocessableEntity, "invalid-tenant-id", "tenant_id is missing: it is the id of the Organization the change is for; nothing was committed")
		return
	}
	// Lower case is of ASCII alone: some other letters become an ASCII one, and
	// the address then would be another person's.
	plain := !strings.ContainsFunc(req.Email, func(r rune) bool { return r > unicode.MaxASCII })
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if !plain || !orgname.PlainAddress(req.Email) {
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
	var grant *intent.MemberGrantError
	switch {
	case errors.As(err, &grant):
		refuse(w, http.StatusConflict, "access-recorded-elsewhere", grant.Detail)
	case errors.Is(err, gitwrite.ErrNotFound):
		refuse(w, http.StatusNotFound, orgmembers.NoOrganization, fmt.Sprintf("there is no Organization %s on this Sovereign; nothing was committed", slug))
	case errors.Is(err, intent.ErrNotTheOrganization):
		refuse(w, http.StatusConflict, orgmembers.NotThisOrganization, fmt.Sprintf("the record %s is not the one of the Organization this change was asked for; nothing was committed", slug))
	case errors.Is(err, intent.ErrOrganizationOwner):
		refuse(w, http.StatusConflict, "is-owner", "this person is an owner of the Organization, and an owner is not changed on the Team page; nothing was committed")
	case err != nil:
		intent.WriteRefusal(w, err)
	case out.Noop:
		writeJSON(w, http.StatusOK, map[string]any{"status": noop, "organization": slug})
	default:
		intent.Answer(w, out, intent.OfferRepo, 0, nil)
	}
}
