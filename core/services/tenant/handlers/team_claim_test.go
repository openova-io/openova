package handlers

// team_claim_test.go — an invitation becomes a membership once, for the person
// who signed in with its address, and not after it was withdrawn (ACC-630).

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/auth"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// open is an invitation of new@example.test to the Organization that nobody
// has accepted.
func open(id, tenantID string) store.Member {
	return store.Member{ID: id, TenantID: tenantID, Email: "new@example.test", Role: orgmembers.RoleMember}
}

func (f *teamFixture) roleOf(tenantID, userID string) string {
	f.t.Helper()
	role, err := f.team.GetMemberRole(context.Background(), tenantID, userID)
	if err != nil {
		f.t.Fatal(err)
	}
	return role
}

func TestTeamClaim_AnAcceptedInvitationIsNotTakenASecondTime(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows, open("r-new", "org-a"))
	if code, body := f.call(f.bearer("u-new", "new@example.test"), "GET", "/organizations", ""); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	// Another account with the same address, a remade one for example.
	code, body := f.call(f.bearer("u-second", "new@example.test"), "GET", "/organizations/org-a/members", "")
	if code != http.StatusForbidden {
		t.Errorf("the second account: %d %s, want 403", code, body)
	}
	if got := f.roleOf("org-a", "u-new"); got != orgmembers.RoleMember {
		t.Errorf("the first account's role = %q", got)
	}
}

func TestTeamClaim_AWithdrawnInvitationOpensNothing(t *testing.T) {
	f := newTeamFixture(t)
	if code, body := f.invite("new@example.test", orgmembers.RoleMember); code != http.StatusCreated {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := f.remove(f.team.rows[len(f.team.rows)-1].ID); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := f.call(f.bearer("u-new", "new@example.test"), "GET", "/organizations/org-a/members", ""); code != http.StatusForbidden {
		t.Errorf("%d %s, want 403", code, body)
	}
	if last := f.changes[len(f.changes)-1]; last.Path != orgmembers.RecordRemove("acme") || last.Change.Email != "new@example.test" {
		t.Errorf("the record was asked %+v, want the removal", last)
	}
}

// The invited person is refused from the moment the removal is answered, also
// with a token from before it.
func TestTeamClaim_ARemovedMemberIsRefusedWithTheOldToken(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows, open("r-new", "org-a"))
	token := f.bearer("u-new", "new@example.test")
	if code, body := f.call(token, "GET", "/organizations/org-a/members", ""); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := f.remove("u-new"); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := f.call(token, "GET", "/organizations/org-a/members", ""); code != http.StatusForbidden {
		t.Errorf("%d %s, want 403", code, body)
	}
}

func TestTeamClaim_AnInvitationOpensItsOwnOrganizationAlone(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows, open("r-new", "org-a"),
		store.Member{ID: "r-b", TenantID: "org-b", Email: "somebody@example.test", Role: orgmembers.RoleAdmin})
	token := f.bearer("u-new", "new@example.test")
	if code, body := f.call(token, "GET", "/organizations/org-b/members", ""); code != http.StatusForbidden {
		t.Errorf("another Organization: %d %s, want 403", code, body)
	}
	if code, body := f.call(token, "GET", "/organizations/org-a/members", ""); code != http.StatusOK {
		t.Errorf("the inviting Organization: %d %s, want 200", code, body)
	}
}

func TestTeamClaim_EveryOpenInvitationIsTaken(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows, open("r-a", "org-a"), open("r-b", "org-b"))
	f.call(f.bearer("u-new", "new@example.test"), "GET", "/organizations", "")
	for _, id := range []string{"org-a", "org-b"} {
		if got := f.roleOf(id, "u-new"); got != orgmembers.RoleMember {
			t.Errorf("%s: role %q", id, got)
		}
	}
}

// A row bound to a subject that is not the person's id here would be lost for
// the person.
func TestTeamClaim_OnlyASignInOfThePersonClaims(t *testing.T) {
	f := newTeamFixture(t)
	bridge, err := auth.MintOrgAccessToken([]byte(teamTestSecret), "other-subject", "new@example.test", "member")
	if err != nil {
		t.Fatal(err)
	}
	for name, bearer := range map[string]string{
		"a token made for one call": "Bearer " + bridge,
		"a personal access token":   f.signed(jwt.MapClaims{"sub": "u-new", "email": "new@example.test", "typ": "pat", "sid": "s"}),
		"no address":                f.bearer("u-new", ""),
	} {
		f.team.rows = append(f.team.rows[:3:3], open("r-new", "org-a"))
		if code, body := f.call(bearer, "GET", "/organizations", ""); code != http.StatusOK || strings.Contains(body, "org-a") {
			t.Errorf("%s: %d %s", name, code, body)
		}
		if got := f.team.rows[3].UserID; got != "" {
			t.Errorf("%s: the invitation is bound to %q", name, got)
		}
	}
}

// An Organization that is still changing hides none of the others in the list
// and answers for itself that it is asked again.
func TestTeamClaim_AnOrganizationThatIsStillChanging(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows, open("r-a", "org-a"),
		store.Member{ID: "r-b", TenantID: "org-b", UserID: "u-new", Email: "new@example.test", Role: orgmembers.RoleViewer})
	token := f.bearer("u-new", "new@example.test")

	f.team.bindFails = store.ErrAnotherChange
	if code, body := f.call(token, "GET", "/organizations", ""); code != http.StatusOK || !strings.Contains(body, "org-b") {
		t.Errorf("the list: %d %s, want 200 with org-b", code, body)
	}
	if code, body := f.call(token, "GET", "/organizations/org-a/members", ""); code != http.StatusServiceUnavailable {
		t.Errorf("the Organization: %d %s, want 503", code, body)
	}

	f.team.bindFails = errors.New("the database is away")
	if code, body := f.call(token, "GET", "/organizations", ""); code != http.StatusInternalServerError {
		t.Errorf("a failure: %d %s, want 500", code, body)
	}
}
