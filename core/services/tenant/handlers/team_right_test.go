package handlers

// team_right_test.go — a team change goes only as far as the right of the
// person who asks: on the Organization whose row was judged, for the person
// the invitation names, and with the role the person has when the change is
// made (ACC-630).

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// The name on a row is not proof of whose record it is: the row's id goes
// along, and the refusal it brings leaves the team as it was.
func TestTeam_AChangeCarriesTheIDOfTheRowThatWasJudged(t *testing.T) {
	for name, do := range map[string]func(*teamFixture) (int, string){
		"invite": func(f *teamFixture) (int, string) { return f.invite("new@example.test", orgmembers.RoleAdmin) },
		"remove": func(f *teamFixture) (int, string) { return f.remove("u-viewer") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newTeamFixture(t)
			f.team.slugOfA = "beta"
			f.answer, f.body = http.StatusConflict, `{"error":"`+orgmembers.NotThisOrganization+`","detail":"Not this one."}`
			before := len(f.team.rows)
			code, body := do(f)
			if code != http.StatusConflict || !strings.Contains(body, "Not this one.") {
				t.Errorf("%d %s, want 409 with the sentence of the record", code, body)
			}
			if len(f.changes) != 1 || !strings.Contains(f.changes[0].Path, "/beta/") || f.changes[0].Change.TenantID != "org-a" {
				t.Errorf("changes = %+v, want one for beta with the id org-a", f.changes)
			}
			if len(f.team.rows) != before || f.has("new@example.test") || !f.has("viewer@example.test") {
				t.Errorf("rows = %+v, want them as before", f.team.rows)
			}
		})
	}
}

// An invitation is for the person with the address, whoever else the caller
// names.
func TestTeam_AnInvitationNamesNoAccount(t *testing.T) {
	f := newTeamFixture(t)
	code, body := f.call(f.bearer("u-admin", "admin@example.test"), "POST", "/organizations/org-a/members",
		`{"email":"new@example.test","role":"admin","user_id":"u-somebody"}`)
	if code != http.StatusCreated {
		t.Fatalf("%d %s", code, body)
	}
	rows := rowsOf(f.team.rows, "new@example.test")
	if len(rows) != 1 || rows[0].UserID != "" {
		t.Errorf("rows = %+v, want one that no account holds yet", rows)
	}
	if role, _ := f.team.GetMemberRole(context.Background(), "org-a", "u-somebody"); role != "" {
		t.Errorf("the account the caller named has the role %q", role)
	}
}

// A change that waited for another one is made with the role the person has
// then, not with the one from before.
func TestTeam_AChangeThatWaitedIsJudgedByTheRoleOfNow(t *testing.T) {
	for name, do := range map[string]func(*teamFixture) (int, string){
		"invite": func(f *teamFixture) (int, string) { return f.invite("new@example.test", orgmembers.RoleAdmin) },
		"remove": func(f *teamFixture) (int, string) { return f.remove("u-viewer") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newTeamFixture(t)
			release, err := f.team.LockTeam(context.Background(), "org-a")
			if err != nil {
				t.Fatal(err)
			}
			type answer struct {
				code int
				body string
			}
			done := make(chan answer, 1)
			go func() {
				code, body := do(f)
				done <- answer{code, body}
			}()
			for deadline := time.Now().Add(10 * time.Second); f.team.asked.Load() < 2; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					release()
					t.Fatal("the change does not wait for the one before it")
				}
			}
			for i := range f.team.rows {
				if f.team.rows[i].UserID == "u-admin" {
					f.team.rows[i].Role = orgmembers.RoleViewer
				}
			}
			release()
			if got := <-done; got.code != http.StatusForbidden {
				t.Errorf("%d %s, want 403", got.code, got.body)
			}
			if len(f.team.steps) != 0 || len(f.changes) != 0 {
				t.Errorf("steps = %q, changes = %+v, want none", f.team.steps, f.changes)
			}
		})
	}
}

// The Organization ended after the right was judged: the store writes no row,
// its record gets no person, and the answer says what is so.
func TestTeam_AnInvitationToAnOrganizationThatEndedMeanwhile(t *testing.T) {
	f := newTeamFixture(t)
	f.team.addFails = fmt.Errorf("store: add member: %w: org-a", store.ErrTenantNotFound)
	if code, body := f.invite("new@example.test", orgmembers.RoleMember); code != http.StatusNotFound {
		t.Errorf("the invitation: %d %s, want 404", code, body)
	}
	f.wantSteps()
}
