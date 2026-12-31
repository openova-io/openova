package handlers

// team.go — the team of an Organization (ACC-630).
//
// Two places know who belongs to an Organization: the member rows of this
// service, which the console and the Team page read, and the Organization's
// record, from which the person's account for the Organization's applications
// is made. An invitation and a removal reach both, inside the one request, so
// that the answer the console shows is the state of both.
//
// Whoever this service gives access, the Team page shows: a new row is written
// before the record is asked for, and a removed one goes after the record let
// the person go. What breaks between the two is repaired by doing the same
// again: every step is idempotent.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// teamChangeTimeout bounds one change of a team, with the commit it waits for.
const teamChangeTimeout = 60 * time.Second

// codeInvitationUnfinished is the reason a page reads when the Organization's
// record did not take an invitation: sending it again finishes it.
const codeInvitationUnfinished = "invitation-unfinished"

// teamStore is what the team needs of the store.
type teamStore interface {
	GetTenant(ctx context.Context, id string) (*store.Tenant, error)
	ListTenantsByOwner(ctx context.Context, userID string) ([]store.Tenant, error)
	ListMembers(ctx context.Context, tenantID string) ([]store.Member, error)
	GetMemberRole(ctx context.Context, tenantID, userID string) (string, error)
	AddMember(ctx context.Context, m *store.Member) error
	SetMemberRole(ctx context.Context, tenantID, memberID, email, role string) error
	RemoveMemberByID(ctx context.Context, tenantID, memberID string) error
	InvitationsOf(ctx context.Context, email string) ([]store.Member, error)
	BindInvitation(ctx context.Context, tenantID, memberID, userID string) error
	LockTeam(ctx context.Context, id string) (release func(), err error)
}

// teamStore returns the store the team is kept in; a test gives its own.
func (h *Handler) teamStore() teamStore {
	if h.team != nil {
		return h.team
	}
	return h.Store
}

// lockTeam serializes the changes of one Organization's team. false: the
// answer is written.
func (h *Handler) lockTeam(w http.ResponseWriter, r *http.Request, id string) (release func(), ok bool) {
	wait, cancel := personWait(r)
	defer cancel()
	release, err := h.teamStore().LockTeam(wait, id)
	if err != nil {
		stillChanging(w, id, err)
		return nil, false
	}
	return release, true
}

// plainEmail returns the address in the one form rows and record share. A
// display name or a list is no address here.
func plainEmail(raw string) (string, bool) {
	email := strings.ToLower(strings.TrimSpace(raw))
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed.Address != email {
		return "", false
	}
	return email, true
}

func sameEmail(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// claimInvitations gives the signed-in person the rows that were written for
// their address before they had an account here. The address is the one the
// sign-in proved. A person who already is in an Organization keeps that row.
//
// Only a sign-in of the auth service claims, and only its tokens name their
// sign-in (sid): the subject of a token that another service made for one call
// (shared/auth.MintOrgAccessToken) is not the person's id here, and a row bound
// to it would be lost for the person.
func (h *Handler) claimInvitations(ctx context.Context, userID string) error {
	claims, ok := middleware.ClaimsFromContext(ctx)
	if !ok {
		return nil
	}
	if sid, _ := claims["sid"].(string); sid == "" || claims["typ"] != "session" {
		return nil
	}
	raw, _ := claims["email"].(string)
	email, ok := plainEmail(raw)
	if !ok {
		return nil
	}
	team := h.teamStore()
	invitations, err := team.InvitationsOf(ctx, email)
	if err != nil {
		return err
	}
	for _, invitation := range invitations {
		role, err := team.GetMemberRole(ctx, invitation.TenantID, userID)
		if err != nil {
			return err
		}
		if role != "" {
			continue
		}
		if err := team.BindInvitation(ctx, invitation.TenantID, invitation.ID, userID); err != nil {
			return err
		}
	}
	return nil
}

// ListMembers returns all members of an organization (membership required).
// The owner's row of an organization that was created here holds no address:
// the answer names the organization's own one.
func (h *Handler) ListMembers(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.requireMembership(w, r, id); !ok {
		return
	}
	tenant, members, ok := h.readTeam(r.Context(), w, id)
	if !ok {
		return
	}
	for i := range members {
		if members[i].Role == roleOwner && strings.TrimSpace(members[i].Email) == "" {
			members[i].Email = tenant.OwnerEmail
		}
	}
	respond.OK(w, members)
}

// InviteMember adds a person to an organization, or gives a member another
// role (owner/admin only). It answers when the Organization's record names
// the person too.
func (h *Handler) InviteMember(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		return
	}

	var body struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if strings.TrimSpace(body.Email) == "" {
		respond.Error(w, http.StatusBadRequest, "email is required")
		return
	}
	email, ok := plainEmail(body.Email)
	if !ok {
		respond.Error(w, http.StatusBadRequest, "email must be a plain e-mail address")
		return
	}
	if body.Role == "" {
		body.Role = orgmembers.RoleMember
	}
	// Prevent adding a second owner.
	if body.Role == roleOwner {
		respond.Error(w, http.StatusBadRequest, "cannot assign owner role via invitation")
		return
	}
	if !orgmembers.ValidRole(body.Role) {
		respond.Error(w, http.StatusBadRequest, "role must be admin, member, or viewer")
		return
	}

	// A closed browser does not stop the change half-way.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), teamChangeTimeout)
	defer cancel()
	r, done := oneWait(r)
	defer done()
	release, ok := h.lockTeam(w, r, id)
	if !ok {
		return
	}
	defer release()
	// A change that waited may follow one that took the asker's own right.
	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		return
	}
	team := h.teamStore()

	tenant, members, ok := h.readTeam(ctx, w, id)
	if !ok {
		return
	}
	rows := rowsOf(members, email)
	// The owner's own row may hold no address; the organization does.
	if hasOwner(rows) || sameEmail(tenant.OwnerEmail, email) {
		respond.Error(w, http.StatusConflict, "this person is the owner of the organization")
		return
	}

	// The row belongs to the person with this address, who takes it at the first
	// sign-in (claimInvitations); no caller says whose it is.
	invited := &store.Member{TenantID: id, Email: email, Role: body.Role, JoinedAt: time.Now().UTC()}
	isNew := len(rows) == 0
	if isNew {
		// Nothing is changed yet: the row waits no longer than the request.
		if err := team.AddMember(r.Context(), invited); err != nil {
			if waitedInVain(r.Context(), err) {
				stillChanging(w, id, err)
				return
			}
			respond.Error(w, http.StatusInternalServerError, "failed to add member")
			return
		}
	}

	if err := h.TeamRecord.set(ctx, tenant.Subdomain, id, email, body.Role); err != nil {
		slog.Error("team: the invitation did not reach the organization's record", "tenant_id", id, "error", err)
		var refused *teamRefusal
		if !errors.As(err, &refused) {
			message := "It is not certain that the new role was recorded. Set it again in a moment."
			if isNew {
				message = "The person is on the team list but cannot sign in to the applications yet. Send the invitation again in a moment."
			}
			// The code tells the page to say it in its own words.
			respond.JSON(w, http.StatusBadGateway, map[string]string{"error": message, "code": codeInvitationUnfinished})
			return
		}
		if isNew {
			if err := team.RemoveMemberByID(ctx, id, invited.ID); err != nil {
				slog.Error("team: the row of a refused invitation stays", "tenant_id", id, "error", err)
			}
		}
		respond.Error(w, refused.status, refused.message)
		return
	}

	// The record is written; the rows get a wait of their own, and a person who
	// is told to try again finishes the change by doing so.
	wait, endWait := context.WithTimeout(ctx, userWait)
	defer endWait()
	for i := range rows {
		if err := team.SetMemberRole(wait, id, rows[i].ID, email, body.Role); err != nil {
			if waitedInVain(wait, err) {
				stillChanging(w, id, err)
				return
			}
			slog.Error("team: the row did not take the new role", "tenant_id", id, "error", err)
			respond.Error(w, http.StatusInternalServerError, "failed to change the member's role")
			return
		}
		rows[i].Email, rows[i].Role = email, body.Role
	}
	if !isNew {
		invited = &rows[0]
	}
	respond.JSON(w, http.StatusCreated, invited)
}

// RemoveMember takes a person off an organization and out of its record
// (owner/admin only, can't remove owner). {userId} names the person by user id
// or, for one who never signed in, by the id of the member row.
func (h *Handler) RemoveMember(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	wanted := r.PathValue("userId")
	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), teamChangeTimeout)
	defer cancel()
	r, done := oneWait(r)
	defer done()
	release, ok := h.lockTeam(w, r, id)
	if !ok {
		return
	}
	defer release()
	// A change that waited may follow one that took the asker's own right.
	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		return
	}
	team := h.teamStore()

	tenant, members, ok := h.readTeam(ctx, w, id)
	if !ok {
		return
	}
	var rows []store.Member
	for _, m := range members {
		if wanted != "" && (m.UserID == wanted || m.ID == wanted) {
			rows = append(rows, m)
		}
	}
	if len(rows) == 0 {
		respond.Error(w, http.StatusNotFound, "member not found")
		return
	}
	// Every row of the person goes, and every address they hold: a row that
	// stayed would keep the console open for somebody the page no longer shows,
	// and an address that stayed in the record would keep the applications open.
	var emails []string
	for i := 0; i < len(rows); i++ {
		email, ok := plainEmail(rows[i].Email)
		if !ok || slices.Contains(emails, email) {
			continue
		}
		emails = append(emails, email)
		for _, m := range rowsOf(members, email) {
			if !containsRow(rows, m.ID) {
				rows = append(rows, m)
			}
		}
	}
	if hasOwner(rows) {
		respond.Error(w, http.StatusForbidden, "cannot remove the owner")
		return
	}

	// A row without an address was never in the record.
	for _, email := range emails {
		if err := h.TeamRecord.remove(ctx, tenant.Subdomain, id, email); err != nil {
			slog.Error("team: the removal did not reach the organization's record", "tenant_id", id, "error", err)
			var refused *teamRefusal
			if errors.As(err, &refused) {
				respond.Error(w, refused.status, refused.message)
				return
			}
			respond.Error(w, http.StatusBadGateway, "The person still has access. Remove them again in a moment.")
			return
		}
	}
	// As for an invitation: the record is written, the rows wait on their own.
	wait, endWait := context.WithTimeout(ctx, userWait)
	defer endWait()
	for _, m := range rows {
		if err := team.RemoveMemberByID(wait, id, m.ID); err != nil {
			if waitedInVain(wait, err) {
				stillChanging(w, id, err)
				return
			}
			slog.Error("team: a row of a removed member stays", "tenant_id", id, "error", err)
			respond.Error(w, http.StatusInternalServerError, "failed to remove member")
			return
		}
	}
	respond.JSON(w, http.StatusOK, map[string]string{"status": "removed"})
}

// readTeam reads the organization and its rows, or answers why not.
func (h *Handler) readTeam(ctx context.Context, w http.ResponseWriter, id string) (*store.Tenant, []store.Member, bool) {
	tenant, err := h.teamStore().GetTenant(ctx, id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to read the organization")
		return nil, nil, false
	}
	if tenant == nil {
		respond.Error(w, http.StatusNotFound, "organization not found")
		return nil, nil, false
	}
	members, err := h.teamStore().ListMembers(ctx, id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to list members")
		return nil, nil, false
	}
	return tenant, members, true
}

func rowsOf(members []store.Member, email string) []store.Member {
	var rows []store.Member
	for _, m := range members {
		if sameEmail(m.Email, email) {
			rows = append(rows, m)
		}
	}
	return rows
}

func containsRow(rows []store.Member, id string) bool {
	for _, m := range rows {
		if m.ID == id {
			return true
		}
	}
	return false
}

func hasOwner(rows []store.Member) bool {
	for _, m := range rows {
		if m.Role == roleOwner {
			return true
		}
	}
	return false
}
