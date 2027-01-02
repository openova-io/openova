package handlers

// team_invitations_test.go — an invitation ends on a stated day, is refused
// with a sentence afterwards, can be sent again, and not without a limit
// (ACC-666).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

func TestInvitation_TheRecordTakesThePersonInBeforeTheRowDoes(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows, open("r-new", "org-a"))
	if code, body := f.call(f.bearer("u-new", " New@Example.test "), "GET", "/organizations/org-a/members", ""); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	want := recordedChange{orgmembers.RecordAccept("acme"), "Bearer organizations-sa-token",
		orgmembers.RecordChange{TenantID: "org-a", Email: "new@example.test"}}
	if len(f.accepted) != 1 || f.accepted[0] != want {
		t.Errorf("acceptances %+v, want %+v", f.accepted, want)
	}
	// Who is in accepts nothing again.
	f.call(f.bearer("u-new", "new@example.test"), "GET", "/organizations/org-a/members", "")
	if len(f.accepted) != 1 {
		t.Errorf("%d acceptances after the second call, want 1", len(f.accepted))
	}
}

func TestInvitation_WhatTheRecordDoesNotAcceptGivesNoRole(t *testing.T) {
	for name, c := range map[string]struct {
		answer     int
		body       string
		want       int
		text, code string
	}{
		"ended":             {409, `{"error":"invitation-ended"}`, 403, orgmembers.InvitationEndedText, "invitation-ended"},
		"withdrawn":         {404, `{"error":"not-invited"}`, 403, "not a member", ""},
		"no record":         {404, `{"error":"no-organization"}`, 403, "not a member", ""},
		"another's record":  {409, `{"error":"not-this-organization"}`, 403, "not a member", ""},
		"away":              {503, `{"error":"busy"}`, 503, "try again in a moment", ""},
		"a route not there": {404, "404 page not found", 503, "try again in a moment", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTeamFixture(t)
			f.team.rows = append(f.team.rows, open("r-new", "org-a"),
				store.Member{ID: "r-b", TenantID: "org-b", UserID: "u-new", Email: "new@example.test", Role: orgmembers.RoleViewer})
			f.acceptance, f.acceptanceBody = c.answer, c.body
			token := f.bearer("u-new", "new@example.test")
			code, body := f.call(token, "GET", "/organizations/org-a/members", "")
			var got map[string]string
			if err := json.Unmarshal([]byte(body), &got); err != nil || code != c.want || !strings.Contains(got["error"], c.text) || got["code"] != c.code {
				t.Errorf("%d %s, want %d with %q and the code %q", code, body, c.want, c.text, c.code)
			}
			if role := f.roleOf("org-a", "u-new"); role != "" {
				t.Errorf("the person has the role %q", role)
			}
			// It hides none of the person's other Organizations.
			if code, body := f.call(token, "GET", "/organizations", ""); code != http.StatusOK || !strings.Contains(body, "org-b") || strings.Contains(body, "org-a") {
				t.Errorf("the list: %d %s, want org-b alone", code, body)
			}
		})
	}
}

func TestInvitation_TheListSaysUntilWhenItStands(t *testing.T) {
	today, yesterday := time.Now().UTC().Format(time.DateOnly), time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly)
	f := newTeamFixture(t)
	for _, name := range []string{"today", "ended", "no-day", "unnamed"} {
		f.team.rows = append(f.team.rows, store.Member{ID: "r-" + name, TenantID: "org-a", Email: name + "@example.test", Role: "member"})
	}
	f.people = []orgmembers.RecordPerson{
		{Email: "admin@example.test"}, {Email: "Today@example.test", InvitedUntil: today},
		{Email: "ended@example.test", InvitedUntil: yesterday}, {Email: "no-day@example.test"},
	}
	list := func() map[string]string {
		t.Helper()
		code, body := f.call(f.bearer("u-admin", "admin@example.test"), "GET", "/organizations/org-a/members", "")
		var rows []struct {
			ID, Email, Role string
			Invitation      *struct{ State, Until string }
		}
		if err := json.Unmarshal([]byte(body), &rows); code != http.StatusOK || err != nil {
			t.Fatalf("%d %s", code, body)
		}
		got := map[string]string{}
		for _, r := range rows {
			if r.Email == "" || r.Role == "" {
				t.Errorf("a row lost its fields: %s", body)
			}
			if got[r.ID] = "-"; r.Invitation != nil {
				got[r.ID] = strings.TrimSpace(r.Invitation.State + " " + r.Invitation.Until)
			}
		}
		return got
	}
	want := map[string]string{"r-owner": "-", "r-admin": "-", "r-viewer": "-",
		"r-today": "open " + today, "r-ended": "ended " + yesterday, "r-no-day": "open", "r-unnamed": "incomplete"}
	if got := list(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the list says %v, want %v", got, want)
	}
	f.listing = http.StatusServiceUnavailable
	for _, id := range []string{"r-today", "r-ended"} {
		want[id] = "unknown"
	}
	want["r-no-day"], want["r-unnamed"] = "unknown", "unknown"
	if got := list(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("without the record the list says %v, want %v", got, want)
	}
}

func TestInvitation_TheSamePersonIsInvitedFiveTimesAnHour(t *testing.T) {
	f := newTeamFixture(t)
	for i := range invitationsPerWindow {
		// Two ways to write the address are one person, and a withdrawal gives
		// no invitation back.
		if code, body := f.invite([]string{"new@example.test", "NEW@example.test"}[i%2], "member"); code != http.StatusCreated {
			t.Fatalf("invitation %d: %d %s", i+1, code, body)
		}
		if i%2 == 0 {
			if code, body := f.remove(rowsOf(f.team.rows, "new@example.test")[0].ID); code != http.StatusOK {
				t.Fatalf("the withdrawal: %d %s", code, body)
			}
		}
	}
	asked := len(f.changes)
	req := httptest.NewRequest("POST", "/organizations/org-a/members", strings.NewReader(`{"email":" New@example.test","role":"member"}`))
	req.Header.Set("Authorization", f.bearer("u-owner", "owner@example.test"))
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "3600" ||
		!strings.Contains(rec.Body.String(), `"code":"invited-too-often"`) || !strings.Contains(rec.Body.String(), `"minutes":60`) {
		t.Errorf("the sixth: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	if f.has("new@example.test") || len(f.changes) != asked {
		t.Errorf("the refused one left the rows %+v and %d calls", f.team.rows, len(f.changes)-asked)
	}
	// Another person, and a role for who is in, are not held up.
	if code, body := f.invite("another@example.test", "member"); code != http.StatusCreated {
		t.Errorf("another person: %d %s", code, body)
	}
	for i := range 2 * invitationsPerWindow {
		if code, body := f.invite("viewer@example.test", []string{"admin", "viewer"}[i%2]); code != http.StatusCreated {
			t.Fatalf("role %d of a member: %d %s", i, code, body)
		}
	}
}

// What the record did not take is no invitation.
func TestInvitation_AFailedOneIsNotCounted(t *testing.T) {
	f := newTeamFixture(t)
	f.answer = http.StatusServiceUnavailable
	for range 2 * invitationsPerWindow {
		if code, body := f.invite("new@example.test", "member"); code != http.StatusBadGateway {
			t.Fatalf("%d %s, want 502", code, body)
		}
	}
	f.answer = http.StatusAccepted
	if code, body := f.invite("new@example.test", "member"); code != http.StatusCreated {
		t.Errorf("%d %s, want 201", code, body)
	}
}

func TestInvitationLimit_TheWindowMoves(t *testing.T) {
	l, start := newInvitationLimit(), time.Now()
	for i := range invitationsPerWindow {
		l.sent("org-a", "new@example.test", start.Add(time.Duration(i)*time.Minute))
	}
	if got := l.wait("org-a", "new@example.test", start.Add(10*time.Minute)); got != 50*time.Minute {
		t.Errorf("wait %s, want 50m", got)
	}
	if got := l.wait("org-b", "new@example.test", start.Add(10*time.Minute)); got != 0 {
		t.Errorf("another Organization waits %s", got)
	}
	if got := l.wait("org-a", "new@example.test", start.Add(invitationWindow)); got != 0 {
		t.Errorf("after the window: %s", got)
	}
	l.sent("org-b", "else@example.test", start.Add(2*invitationWindow))
	if len(l.times) != 1 {
		t.Errorf("%d addresses are kept after their window, want 1", len(l.times))
	}
}

// Ten requests in the same moment are not more than five invitations.
func TestInvitation_TheLimitHoldsForCallsThatMeet(t *testing.T) {
	f := newTeamFixture(t)
	var wg sync.WaitGroup
	codes := make(chan int, 10)
	bearer := f.bearer("u-admin", "admin@example.test")
	for range cap(codes) {
		wg.Go(func() {
			code, _ := f.call(bearer, "POST", "/organizations/org-a/members", `{"email":"new@example.test"}`)
			codes <- code
		})
	}
	wg.Wait()
	close(codes)
	got := map[int]int{}
	for code := range codes {
		got[code]++
	}
	if got[http.StatusCreated] != invitationsPerWindow || got[http.StatusTooManyRequests] != 5 {
		t.Errorf("answers %v, want five 201 and five 429", got)
	}
}

// The address of a person who accepts, is listed or is limited stands in no
// log line, whatever the record answers.
func TestInvitation_TheAddressIsInNoLogLine(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	for _, body := range []string{`{"error":"not-invited"}`, `{"error":"invitation-ended"}`, `{"error":"bad","detail":"new@example.test is refused"}`, `{"error":"new@example.test is refused"}`, `new@example.test`} {
		f := newTeamFixture(t)
		f.team.rows = append(f.team.rows, open("r-new", "org-a"))
		f.acceptance, f.acceptanceBody, f.listing = http.StatusConflict, body, http.StatusTeapot
		f.call(f.bearer("u-new", "new@example.test"), "GET", "/organizations/org-a/members", "")
		f.call(f.bearer("u-new", "new@example.test"), "GET", "/organizations", "")
		f.call(f.bearer("u-admin", "admin@example.test"), "GET", "/organizations/org-a/members", "")
	}
	if !strings.Contains(log.String(), "did not reach the organization's record") {
		t.Fatalf("no failure was logged: %s", log.String())
	}
	if strings.Contains(strings.ToLower(log.String()), "example.test") {
		t.Errorf("a log line holds an address:\n%s", log.String())
	}
}
