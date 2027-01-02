package handlers

// team_record_test.go — how this service reads each answer of catalyst-api to
// a change of a team, and what it sends when it cannot identify itself.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
)

func TestTeam_TheAnswerOfTheRecordIsTheAnswer(t *testing.T) {
	const invite, remove = "invite", "remove"
	for name, tc := range map[string]struct {
		do     string
		answer int
		body   string
		want   int
		text   string
	}{
		"already so":                  {invite, 200, `{"status":"present"}`, 201, "new@example.test"},
		"the owner":                   {invite, 409, `{"error":"is-owner","detail":"This person is an owner."}`, 409, "This person is an owner."},
		"another's record, invited":   {invite, 409, `{"error":"not-this-organization","detail":"Not this one."}`, 409, "Not this one."},
		"another's record, removed":   {remove, 409, `{"error":"not-this-organization","detail":"Not this one."}`, 409, "Not this one."},
		"a code without a sentence":   {invite, 400, `{"error":"bad-email"}`, 400, "bad-email"},
		"no record, invited":          {invite, 404, `{"error":"no-organization","detail":"No such Organization."}`, 404, "No such Organization."},
		"no record, removed":          {remove, 404, `{"error":"no-organization"}`, 200, "removed"},
		"a route not there yet":       {remove, 404, "404 page not found", 502, "still has access"},
		"a method not there yet":      {invite, 405, "Method Not Allowed", 502, "cannot sign in to the applications yet"},
		"this service is refused":     {invite, 403, `{"error":"unauthorized-sa","detail":"not you"}`, 502, "cannot sign in to the applications yet"},
		"this service is not known":   {remove, 401, `{"error":"missing-bearer"}`, 502, "still has access"},
		"not now":                     {remove, 503, `{"error":"busy"}`, 502, "still has access"},
		"a redirect is not an answer": {remove, 307, "", 502, "still has access"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTeamFixture(t)
			f.answer, f.body = tc.answer, tc.body
			code, body := 0, ""
			if tc.do == invite {
				code, body = f.invite("new@example.test", orgmembers.RoleMember)
			} else {
				code, body = f.remove("u-viewer")
			}
			if code != tc.want || !strings.Contains(body, tc.text) {
				t.Errorf("%d %s, want %d with %q", code, body, tc.want, tc.text)
			}
			if len(f.changes) != 1 {
				t.Errorf("%d calls of catalyst-api, want 1", len(f.changes))
			}
			if tc.do == remove && f.has("viewer@example.test") != (tc.want != http.StatusOK) {
				t.Errorf("rows = %+v", f.team.rows)
			}
		})
	}
}

func TestTeam_WithoutATokenOrANameNothingIsSent(t *testing.T) {
	for name, breakIt := range map[string]func(*teamFixture){
		"an empty token": func(f *teamFixture) { f.giveToken(" \n") },
		"no name":        func(f *teamFixture) { f.team.noSlug = true },
	} {
		f := newTeamFixture(t)
		breakIt(f)
		if code, body := f.invite("new@example.test", orgmembers.RoleMember); code != http.StatusBadGateway {
			t.Errorf("%s: an invitation answered %d %s, want 502", name, code, body)
		}
		if code, body := f.remove("u-viewer"); code != http.StatusBadGateway || !f.has("viewer@example.test") {
			t.Errorf("%s: a removal answered %d %s, want 502 and the row", name, code, body)
		}
		if len(f.changes) != 0 {
			t.Errorf("%s: catalyst-api was asked: %+v", name, f.changes)
		}
	}
	// A token that the kubelet rotated is the one of the next call.
	f := newTeamFixture(t)
	f.giveToken("rotated")
	f.invite("new@example.test", orgmembers.RoleMember)
	if len(f.changes) != 1 || f.changes[0].Bearer != "Bearer rotated" {
		t.Errorf("changes = %+v", f.changes)
	}
}
