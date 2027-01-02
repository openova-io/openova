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
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// recordTimeout bounds the part of a team change that begins with the question
// to the Organization's record: the commit, and the rows after it.
const recordTimeout = 55 * time.Second

// recordWait is the time of that part. A closed browser does not stop it
// half-way.
func recordWait(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), recordTimeout)
}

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
	return h.organizations()
}

// holdTeam serializes the changes of one Organization's team. The right of the
// person who asks is judged again once the team is held: a change that waited
// may follow one that took that right. false: the answer is written.
func (h *Handler) holdTeam(w http.ResponseWriter, r *http.Request, id string) (release func(), ok bool) {
	release, err := h.teamStore().LockTeam(r.Context(), id)
	if err != nil {
		notWritten(r.Context(), w, id, err, "failed to change the team")
		return nil, false
	}
	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		release()
		return nil, false
	}
	return release, true
}

// notWritten answers a write of a member row that failed; failed says what did
// not happen.
func notWritten(ctx context.Context, w http.ResponseWriter, id string, err error, failed string) {
	if waitedInVain(ctx, err) {
		stillChanging(w, id, err)
		return
	}
	if errors.Is(err, store.ErrTenantNotFound) { // it ended since the question for it
		respond.Error(w, http.StatusNotFound, "organization not found")
		return
	}
	storeFailed(w, err, failed)
}

// The reasons the Team page reads to word these answers itself
// (core/console/src/lib/refusedChange.ts).
const (
	codeInvitationIncomplete = "invitation-incomplete"
	codeRefusedByTheRecord   = "refused-by-the-record"
)

// refusedByTheRecord hands on a refusal of the Organization's record.
func refusedByTheRecord(w http.ResponseWriter, refused *teamRefusal) {
	respond.JSON(w, refused.status, map[string]string{"error": refused.message, "code": codeRefusedByTheRecord})
}

// plainEmail returns the address in the one form rows and record share. A
// display name or a list is no address here, and neither is one with a letter
// outside ASCII: some of those become an ASCII letter in lower case, and the
// address then would be another person's.
func plainEmail(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if !ascii(raw) {
		return "", false
	}
	email := strings.ToLower(raw)
	return email, orgname.PlainAddress(email)
}

func ascii(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r > unicode.MaxASCII })
}

// sameEmail compares without regard to the case of ASCII letters alone.
func sameEmail(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a == b || ascii(a) && ascii(b) && strings.EqualFold(a, b)
}

// claimInvitations gives the signed-in person the rows that were written for
// their address before they had an account here. The address is the one the
// sign-in proved. A person who already is in an Organization keeps that row.
// claimed: a row was given, or taken by somebody else in the same moment.
//
// Only a sign-in of the auth service claims, and only its tokens name their
// sign-in (sid): the subject of a token that another service made for one call
// (shared/auth.MintOrgAccessToken) is not the person's id here, and a row bound
// to it would be lost for the person.
func (h *Handler) claimInvitations(ctx context.Context, userID string) (claimed bool, err error) {
	claims, ok := middleware.ClaimsFromContext(ctx)
	if !ok {
		return false, nil
	}
	if sid, _ := claims["sid"].(string); sid == "" || claims["typ"] != "session" {
		return false, nil
	}
	raw, _ := claims["email"].(string)
	email, ok := plainEmail(raw)
	if !ok {
		return false, nil
	}
	team := h.teamStore()
	invitations, err := team.InvitationsOf(ctx, email)
	if err != nil {
		return claimed, err
	}
	for _, invitation := range invitations {
		role, err := team.GetMemberRole(ctx, invitation.TenantID, userID)
		if err != nil {
			return claimed, err
		}
		if role != "" {
			continue
		}
		if err := team.BindInvitation(ctx, invitation.TenantID, invitation.ID, userID); err != nil {
			return claimed, err
		}
		claimed = true
	}
	return claimed, nil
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
		if members[i].Role == store.RoleOwner && strings.TrimSpace(members[i].Email) == "" {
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
	if body.Role == store.RoleOwner {
		respond.Error(w, http.StatusBadRequest, "cannot assign owner role via invitation")
		return
	}
	if !orgmembers.ValidRole(body.Role) {
		respond.Error(w, http.StatusBadRequest, "role must be admin, member, or viewer")
		return
	}

	r, done := oneWait(r)
	defer done()
	release, ok := h.holdTeam(w, r, id)
	if !ok {
		return
	}
	defer release()
	team := h.teamStore()

	tenant, members, ok := h.readTeam(r.Context(), w, id)
	if !ok {
		return
	}
	rows, emails := everyRow(members, rowsOfPerson(members, email))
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
		emails = []string{email}
		// An address the identity server refuses would hold up the sign-in of
		// the whole organization.
		if reason := orgname.CheckAddress(email); reason != "" {
			respond.Error(w, http.StatusBadRequest, reason)
			return
		}
		if err := team.AddMember(r.Context(), invited); err != nil {
			notWritten(r.Context(), w, id, err, "failed to add member")
			return
		}
	}

	ctx, cancel := recordWait(r)
	defer cancel()
	if err := h.setInRecord(ctx, tenant, rows, emails, body.Role); err != nil {
		slog.Error("team: the invitation did not reach the organization's record", "tenant_id", id, "error", err)
		var refused *teamRefusal
		if !errors.As(err, &refused) {
			answer := map[string]string{"error": "It is not certain that the new role was recorded. Set it again in a moment."}
			if isNew {
				answer = map[string]string{
					"error": "The person is on the team list but cannot sign in to the applications yet. Send the invitation again in a moment.",
					"code":  codeInvitationIncomplete,
				}
			}
			respond.JSON(w, http.StatusBadGateway, answer)
			return
		}
		if isNew {
			if err := team.RemoveMemberByID(ctx, id, invited.ID); err != nil {
				slog.Error("team: the row of a refused invitation stays", "tenant_id", id, "error", err)
			}
		}
		refusedByTheRecord(w, refused)
		return
	}

	// Every row of the person takes the role, each under its own address: one
	// that kept the old role could give it back to the person.
	for i := range rows {
		address := rows[i].Email
		if sameEmail(address, email) {
			address = email
		}
		if err := team.SetMemberRole(ctx, id, rows[i].ID, address, body.Role); err != nil {
			slog.Error("team: the row did not take the new role", "tenant_id", id, "error", err)
			notWritten(ctx, w, id, err, "failed to change the member's role")
			return
		}
		rows[i].Email, rows[i].Role = address, body.Role
	}
	if !isNew {
		invited = &rows[0]
	}
	respond.JSON(w, http.StatusCreated, invited)
}

// setInRecord gives a person the role under each of their addresses, the one
// that was asked for first. Another one that the identity server refuses is left
// out: nobody signs in with it, and it would hold up the whole organization.
//
// A refusal is one of the whole change: the addresses before it get the role
// back that the person's rows still have. Where that fails, the error is no
// refusal, because the record is then not what it was.
func (h *Handler) setInRecord(ctx context.Context, tenant *store.Tenant, rows []store.Member, emails []string, role string) error {
	var taken []string
	for i, email := range emails {
		if i > 0 && orgname.CheckAddress(email) != "" {
			continue
		}
		if err := h.TeamRecord.set(ctx, tenant.Subdomain, tenant.ID, email, role); err != nil {
			var refused *teamRefusal
			if !errors.As(err, &refused) {
				return err
			}
			for _, done := range taken {
				had := rowsOf(rows, done)
				if back := h.TeamRecord.set(ctx, tenant.Subdomain, tenant.ID, done, had[len(had)-1].Role); back != nil {
					// Its text alone: a refusal of the way back is not the answer.
					return fmt.Errorf("the role before a refusal was not put back: %s", back.Error())
				}
			}
			return err
		}
		taken = append(taken, email)
	}
	return nil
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

	r, done := oneWait(r)
	defer done()
	release, ok := h.holdTeam(w, r, id)
	if !ok {
		return
	}
	defer release()
	team := h.teamStore()

	tenant, members, ok := h.readTeam(r.Context(), w, id)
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
	rows, emails := everyRow(members, rows)
	if hasOwner(rows) {
		respond.Error(w, http.StatusForbidden, "cannot remove the owner")
		return
	}

	ctx, cancel := recordWait(r)
	defer cancel()
	// A row without an address was never in the record.
	for _, email := range emails {
		if err := h.TeamRecord.remove(ctx, tenant.Subdomain, id, email); err != nil {
			slog.Error("team: the removal did not reach the organization's record", "tenant_id", id, "error", err)
			var refused *teamRefusal
			if errors.As(err, &refused) {
				refusedByTheRecord(w, refused)
				return
			}
			respond.Error(w, http.StatusBadGateway, "The person still has access. Remove them again in a moment.")
			return
		}
	}
	for _, m := range rows {
		if err := team.RemoveMemberByID(ctx, id, m.ID); err != nil {
			slog.Error("team: a row of a removed member stays", "tenant_id", id, "error", err)
			notWritten(ctx, w, id, err, "failed to remove member")
			return
		}
	}
	respond.JSON(w, http.StatusOK, map[string]string{"status": "removed"})
}

// readTeam reads the organization and its rows, or answers why not.
func (h *Handler) readTeam(ctx context.Context, w http.ResponseWriter, id string) (*store.Tenant, []store.Member, bool) {
	tenant, err := h.teamStore().GetTenant(ctx, id)
	if err != nil {
		storeFailed(w, err, "failed to read the organization")
		return nil, nil, false
	}
	if tenant == nil {
		respond.Error(w, http.StatusNotFound, "organization not found")
		return nil, nil, false
	}
	members, err := h.teamStore().ListMembers(ctx, id)
	if err != nil {
		storeFailed(w, err, "failed to list members")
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

// rowsOfPerson returns the rows with the address, and then the others of the
// people who have them: an older record may hold a person twice.
func rowsOfPerson(members []store.Member, email string) []store.Member {
	rows := rowsOf(members, email)
	for _, row := range rows {
		for _, m := range members {
			if row.UserID != "" && m.UserID == row.UserID && !containsRow(rows, m.ID) {
				rows = append(rows, m)
			}
		}
	}
	return rows
}

// everyRow adds to the rows of a person each row with one of their addresses,
// and returns these addresses in the order of the rows.
func everyRow(members, rows []store.Member) (all []store.Member, emails []string) {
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
	return rows, emails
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
		if m.Role == store.RoleOwner {
			return true
		}
	}
	return false
}
