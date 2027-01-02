package handlers

// team_environments_test.go — a person of the role member is given the
// Environments in which he changes Applications (ACC-671).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

func (f *teamFixture) give(body string) (int, string) {
	f.t.Helper()
	return f.call(f.bearer("u-admin", "admin@example.test"), "POST", "/organizations/org-a/members", body)
}

func TestEnvironments_ReachTheRecordAsTheyWereSaid(t *testing.T) {
	for body, want := range map[string]*[]string{
		`{"email":"new@example.test","role":"member","environments":["prod","dev"]}`: {"prod", "dev"},
		`{"email":"new@example.test","environments":["dev"]}`:                        {"dev"},
		`{"email":"new@example.test","role":"member","environments":[]}`:             {},
		`{"email":"new@example.test","role":"member","environments":null}`:           nil,
		`{"email":"new@example.test","role":"member"}`:                               nil,
		`{"email":"new@example.test","role":"viewer"}`:                               nil,
	} {
		f := newTeamFixture(t)
		if code, answer := f.give(body); code != http.StatusCreated {
			t.Fatalf("%s: %d %s", body, code, answer)
		}
		if got := f.changes[0].Change.Environments; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the record was told %v, want %v", body, got, want)
		}
	}
}

func TestEnvironments_OfAnotherRoleAreRefusedBeforeAnythingIsWritten(t *testing.T) {
	for _, role := range []string{orgmembers.RoleAdmin, orgmembers.RoleViewer} {
		f := newTeamFixture(t)
		if code, answer := f.give(`{"email":"new@example.test","role":"` + role + `","environments":["prod"]}`); code != http.StatusBadRequest || !strings.Contains(answer, "role member only") {
			t.Errorf("%s: %d %s", role, code, answer)
		}
		f.wantSteps()
	}
}

// A name that the Organization does not have is refused by the record: its
// sentence reaches the page, and a new person leaves no row behind.
func TestEnvironments_ThatTheRecordRefusesLeaveNoRow(t *testing.T) {
	f := newTeamFixture(t)
	f.answer, f.body = http.StatusUnprocessableEntity, `{"error":"invalid-environment","detail":"\"gone\" is not an Environment of this Organization"}`
	code, answer := f.give(`{"email":"new@example.test","role":"member","environments":["gone"]}`)
	if code < 400 || code >= 500 || !strings.Contains(answer, "is not an Environment of this Organization") || f.has("new@example.test") {
		t.Errorf("%d %s, rows %+v", code, answer, f.team.rows)
	}
}

func TestEnvironments_TheListSaysThoseOfEachMember(t *testing.T) {
	f := newTeamFixture(t)
	for _, name := range []string{"two", "none", "waits", "unnamed"} {
		user := "u-" + name
		if name == "waits" {
			user = ""
		}
		f.team.rows = append(f.team.rows, store.Member{ID: "r-" + name, TenantID: "org-a", UserID: user, Email: name + "@example.test", Role: orgmembers.RoleMember})
	}
	f.people = []orgmembers.RecordPerson{
		{Email: "admin@example.test", Environments: []string{"never shown"}},
		{Email: "Two@example.test", Environments: []string{"dev", "prod"}},
		{Email: "none@example.test"}, {Email: "waits@example.test", Environments: []string{"dev"}, InvitedUntil: "2999-01-01"},
	}
	list := func() map[string]string {
		t.Helper()
		code, body := f.call(f.bearer("u-viewer", "viewer@example.test"), "GET", "/organizations/org-a/members", "")
		var rows []map[string]any
		if err := json.Unmarshal([]byte(body), &rows); code != http.StatusOK || err != nil {
			t.Fatalf("%d %s", code, body)
		}
		got := map[string]string{}
		for _, r := range rows {
			if given, said := r["environments"]; said {
				got[fmt.Sprint(r["id"])] = fmt.Sprint(given)
			}
		}
		return got
	}
	want := map[string]string{"r-two": "[dev prod]", "r-none": "[]", "r-waits": "[dev]", "r-unnamed": "[]"}
	if got := list(); !reflect.DeepEqual(got, want) {
		t.Errorf("the list says %v, want %v", got, want)
	}
	f.listing = http.StatusServiceUnavailable
	if got := list(); len(got) != 0 {
		t.Errorf("without the record the list says %v, want nothing of Environments", got)
	}
}

func TestEnvironments_AreListedToWhoGivesThem(t *testing.T) {
	f := newTeamFixture(t)
	f.environments = []string{"dev", "prod"}
	f.team.rows = append(f.team.rows, store.Member{ID: "r-b", TenantID: "org-b", UserID: "u-other", Email: "other@example.test", Role: orgmembers.RoleAdmin})
	ask := func(person string) (int, string) {
		t.Helper()
		return f.call(f.bearer("u-"+person, person+"@example.test"), "GET", "/organizations/org-a/environments", "")
	}
	for _, person := range []string{"owner", "admin"} {
		if code, answer := ask(person); code != http.StatusOK || strings.TrimSpace(answer) != `{"environments":["dev","prod"]}` {
			t.Errorf("%s: %d %s", person, code, answer)
		}
	}
	// A reader, and an administrator of another Organization.
	for _, person := range []string{"viewer", "other"} {
		if code, answer := ask(person); code != http.StatusForbidden || strings.Contains(answer, "prod") {
			t.Errorf("%s: %d %s, want 403", person, code, answer)
		}
	}
	f.listing = http.StatusServiceUnavailable
	if code, answer := ask("owner"); code != http.StatusBadGateway || !strings.Contains(answer, "Try again in a moment") {
		t.Errorf("without the record: %d %s, want 502", code, answer)
	}
}

// The console offers a change by the role the list of Organizations says.
func TestTheListOfOrganizations_SaysTheRoleOfWhoAsks(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows, store.Member{ID: "r-b", TenantID: "org-b", UserID: "u-viewer", Email: "viewer@example.test", Role: orgmembers.RoleAdmin})
	code, body := f.call(f.bearer("u-viewer", "viewer@example.test"), "GET", "/organizations", "")
	var rows []struct{ ID, Role string }
	if err := json.Unmarshal([]byte(body), &rows); code != http.StatusOK || err != nil {
		t.Fatalf("%d %s", code, body)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r.ID] = r.Role
	}
	if want := map[string]string{"org-a": "viewer", "org-b": "admin"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the roles are %v, want %v", got, want)
	}
}
