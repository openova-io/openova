package handlers

// team_invitations.go — an invitation until it is accepted or ends (ACC-666).
// Its last day stands in the Organization's record and nowhere else: the page
// reads it there, and an acceptance is the record's to judge. This service
// binds the row after the record took the person in, so that one whose last
// day has passed gets no role here either.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// How often one address is invited to one Organization: each invitation is a
// commit in the record's history. Withdrawing one gives none back.
const (
	invitationsPerWindow = 5
	invitationWindow     = time.Hour
)

// invitationLimit counts the invitations of an address to an Organization. It
// is in memory: the service runs once, as its team lock does, and a restart
// forgets at most one window.
type invitationLimit struct {
	mu    sync.Mutex
	times map[[2]string][]time.Time
}

func newInvitationLimit() *invitationLimit {
	return &invitationLimit{times: map[[2]string][]time.Time{}}
}

// wait is how long it takes until the address can be invited again, 0 for now.
func (l *invitationLimit) wait(tenantID, email string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	sent := recent(l.times[[2]string{tenantID, email}], now)
	if len(sent) < invitationsPerWindow {
		return 0
	}
	return sent[len(sent)-invitationsPerWindow].Add(invitationWindow).Sub(now)
}

// sent counts one, and forgets every one that no longer counts.
func (l *invitationLimit) sent(tenantID, email string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key, times := range l.times {
		if times = recent(times, now); len(times) == 0 {
			delete(l.times, key)
		} else {
			l.times[key] = times
		}
	}
	key := [2]string{tenantID, email}
	l.times[key] = append(l.times[key], now)
}

func recent(times []time.Time, now time.Time) []time.Time {
	return slices.DeleteFunc(slices.Clone(times), func(t time.Time) bool { return !t.Add(invitationWindow).After(now) })
}

// The code by which the console words this answer itself
// (core/console/src/lib/refusedChange.ts).
const codeInvitedTooOften = "invited-too-often"

func tooManyInvitations(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	minutes := int(math.Ceil(wait.Minutes()))
	respond.JSON(w, http.StatusTooManyRequests, map[string]any{
		"error":   fmt.Sprintf("This person was invited %d times within an hour. Invite them again in %d min.", invitationsPerWindow, minutes),
		"code":    codeInvitedTooOften,
		"minutes": minutes,
	})
}

// hasJoined: one of the rows has its person.
func hasJoined(rows []store.Member) bool {
	return slices.ContainsFunc(rows, func(m store.Member) bool { return m.UserID != "" })
}

// The states of an invitation that nobody has accepted.
const (
	invitationOpen  = "open"
	invitationEnded = "ended"
	// invitationIncomplete: the record does not name the person, who can
	// therefore not accept. Sending it again repairs it.
	invitationIncomplete = "incomplete"
	// invitationUnknown: the record did not answer.
	invitationUnknown = "unknown"
)

// memberWithInvitation is a row of the list with what the record adds to it.
// Invitation is absent for a person who is in.
type memberWithInvitation struct {
	store.Member
	Invitation *invitation `json:"invitation,omitempty"`
	// Environments are those in which a person of the role member changes
	// Applications: none are an empty list. Absent, the record did not answer.
	Environments *[]string `json:"environments,omitempty"`
}

type invitation struct {
	State string `json:"state"`
	// Until is the last day on which it can be accepted; absent, it has none.
	Until string `json:"until,omitempty"`
}

// withInvitations adds to each row what the record says of it: of one that
// waits its invitation, of a member the Environments. The list does not wait
// for a record that is away.
func (h *Handler) withInvitations(ctx context.Context, tenant *store.Tenant, members []store.Member) []memberWithInvitation {
	views := make([]memberWithInvitation, len(members))
	ofTheRecord := false
	for i, m := range members {
		views[i].Member = m
		ofTheRecord = ofTheRecord || m.UserID == "" || m.Role == orgmembers.RoleMember
	}
	if !ofTheRecord {
		return views
	}
	ctx, cancel := context.WithTimeout(ctx, peopleTimeout)
	defer cancel()
	people, err := h.TeamRecord.people(ctx, tenant.Subdomain, tenant.ID)
	if err != nil {
		slog.Warn("team: the list cannot say what the record holds of its people", "tenant_id", tenant.ID, "error", err)
	}
	for i, m := range members {
		if m.UserID == "" {
			views[i].Invitation = invitationIn(people, err != nil, m.Email)
		}
		if m.Role == orgmembers.RoleMember && err == nil {
			views[i].Environments = environmentsIn(people, m.Email)
		}
	}
	return views
}

// peopleTimeout bounds the question of the list; the person waits for the page.
const peopleTimeout = 5 * time.Second

func invitationIn(people []orgmembers.RecordPerson, away bool, email string) *invitation {
	if away {
		return &invitation{State: invitationUnknown}
	}
	for _, p := range people {
		if !orgname.SamePerson(p.Email, email) {
			continue
		}
		if orgmembers.Ended(p.InvitedUntil, time.Now()) {
			return &invitation{State: invitationEnded, Until: p.InvitedUntil}
		}
		return &invitation{State: invitationOpen, Until: p.InvitedUntil}
	}
	return &invitation{State: invitationIncomplete}
}

// environmentsIn is never nil, and its list never null.
func environmentsIn(people []orgmembers.RecordPerson, email string) *[]string {
	given := []string{}
	for _, p := range people {
		if orgname.SamePerson(p.Email, email) {
			given = append(given, p.Environments...)
			break
		}
	}
	return &given
}

// claim is what became of the invitations of a person who signed in.
type claim struct {
	// taken: a row was given, or taken by somebody else in the same moment.
	taken bool
	// ended and away are the Organizations whose invitation has ended, and whose
	// record could not be asked.
	ended, away []string
}

// claimInvitations gives the signed-in person the rows that were written for
// their address before they had an account here. The address is the one the
// sign-in proved. A person who already is in an Organization keeps that row.
//
// Only a sign-in of the auth service claims, and only its tokens name their
// sign-in (sid): the subject of a token that another service made for one call
// (shared/auth.MintOrgAccessToken) is not the person's id here, and a row bound
// to it would be lost for the person.
//
// The record takes the person in first. What breaks between the two steps is
// repaired by the next call: an acceptance of a person who is in is a success.
func (h *Handler) claimInvitations(ctx context.Context, userID string) (claim, error) {
	var c claim
	claims, ok := middleware.ClaimsFromContext(ctx)
	if !ok {
		return c, nil
	}
	if sid, _ := claims["sid"].(string); sid == "" || claims["typ"] != "session" {
		return c, nil
	}
	raw, _ := claims["email"].(string)
	email, ok := orgname.PersonAddress(raw)
	if !ok {
		return c, nil
	}
	team := h.teamStore()
	invitations, err := team.InvitationsOf(ctx, email)
	if err != nil {
		return c, err
	}
	for _, row := range invitations {
		role, err := team.GetMemberRole(ctx, row.TenantID, userID)
		if err != nil {
			return c, err
		}
		if role != "" {
			continue
		}
		tenant, err := team.GetTenant(ctx, row.TenantID)
		if err != nil {
			return c, err
		}
		if tenant == nil || tenant.Status == statusDeleted || tenant.Subdomain == "" {
			continue // it has no record that could take anybody in
		}
		switch err := h.TeamRecord.accept(ctx, tenant.Subdomain, row.TenantID, email); {
		case errors.Is(err, errInvitationEnded):
			c.ended = append(c.ended, row.TenantID)
			continue
		case errors.Is(err, errNotInvited):
			slog.Warn("team: the organization's record does not know an invitation of this list", "tenant_id", row.TenantID)
			continue
		case err != nil:
			slog.Error("team: an acceptance did not reach the organization's record", "tenant_id", row.TenantID, "error", err)
			c.away = append(c.away, row.TenantID)
			continue
		}
		if err := team.BindInvitation(ctx, row.TenantID, row.ID, userID); err != nil {
			return c, err
		}
		c.taken = true
	}
	return c, nil
}

// notTaken answers for one Organization whose invitation the person could not
// take. false: there is none, and nothing was answered.
func (c claim) notTaken(w http.ResponseWriter, tenantID string) bool {
	switch {
	case slices.Contains(c.ended, tenantID):
		respond.JSON(w, http.StatusForbidden, map[string]string{"error": orgmembers.InvitationEndedText, "code": orgmembers.InvitationEnded})
	case slices.Contains(c.away, tenantID):
		respond.Error(w, http.StatusServiceUnavailable, "your invitation could not be accepted just now, try again in a moment")
	default:
		return false
	}
	return true
}
