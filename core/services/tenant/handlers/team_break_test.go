package handlers

// team_break_test.go — ways to gain or keep access that a team must not open:
// a reader who calls the routes that change, an address that only looks like
// the invited one, an inviter who is gone, administrators who remove each
// other (ACC-630).

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// recordThatAgrees is a catalyst-api that takes every change of a team.
func recordThatAgrees(t *testing.T) TeamRecord {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(api.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("organizations-sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	return TeamRecord{URL: api.URL, TokenFile: token}
}

// sendAs is a request of a person whom the sign-in gives no role of its own.
func sendAs(service http.Handler, person, method, path, body string) (int, string) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r = r.WithContext(middleware.WithClaims(context.Background(), map[string]any{
		"sub": person, "email": person + "@one.example", "role": "member", "typ": "session", "sid": "s-" + person,
	}))
	w := httptest.NewRecorder()
	service.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// Every route of this service that changes an Organization refuses a person
// who was invited as a member or a viewer, and nothing is written. The routes
// are read from the source: one that is added later is walked too.
func TestTeamRoutes_AReaderChangesNothing(t *testing.T) {
	db := &fakeDatabase{}
	db.put(t, "tenants", acme(statusActive))
	for person, role := range map[string]string{"u-1": "owner", "a-member": "member", "a-viewer": "viewer", "a-admin": "admin"} {
		db.put(t, "members", store.Member{ID: "m-" + person, TenantID: "t-1", UserID: person, Email: person + "@one.example", Role: role})
	}
	service, _ := serviceOver(t, db, true)
	state := func() []any { return []any{db.all("tenants"), db.all("members")} }
	before := state()

	walked := 0
	for pattern := range registeredRoutes(t) {
		method, path, _ := strings.Cut(pattern, " ")
		// The internal routes admit no person at all: internal_caller_test.go.
		if method == http.MethodGet || !strings.Contains(path, "{id}") || strings.HasPrefix(path, "/tenant/internal/") {
			continue
		}
		walked++
		body := walkedRoutes[pattern].body
		for _, target := range []string{"a-admin", "m-a-viewer", "a-viewer", "a-member"} {
			path := strings.NewReplacer("{id}", "t-1", "{slug}", "ghost", "{userId}", target).Replace(path)
			for _, person := range []string{"a-member", "a-viewer", "a-stranger"} {
				if code, answer := sendAs(service, person, method, path, body); code != http.StatusForbidden {
					t.Errorf("%s of %s: %d %s, want 403", pattern, person, code, answer)
				}
			}
		}
	}
	if walked < 10 {
		t.Errorf("walked %d routes that change an Organization", walked)
	}
	if after := state(); !reflect.DeepEqual(before, after) {
		t.Errorf("the walk changed the database:\n%v\nwant\n%v", after, before)
	}
}

// Two administrators who remove each other in the same moment: one of them
// stays, whoever it is, and the owner can be removed by neither.
func TestTeam_TwoAdministratorsRemoveEachOther(t *testing.T) {
	for range 10 {
		db := &fakeDatabase{}
		db.put(t, "tenants", acme(statusActive))
		for person, role := range map[string]string{"u-1": "owner", "a-1": "admin", "a-2": "admin"} {
			db.put(t, "members", store.Member{ID: "m-" + person, TenantID: "t-1", UserID: person, Email: person + "@one.example", Role: role})
		}
		h, _ := handlerOver(t, db, true)
		service := h.Routes()

		start, answers := make(chan struct{}), make(chan int, 2)
		for person, other := range map[string]string{"a-1": "a-2", "a-2": "a-1"} {
			go func() {
				<-start
				code, _ := sendAs(service, person, http.MethodDelete, "/organizations/t-1/members/"+other, "")
				answers <- code
			}()
		}
		close(start)
		got := map[int]int{}
		got[<-answers]++
		got[<-answers]++
		if got[http.StatusOK] != 1 || got[http.StatusForbidden] != 1 || len(db.all("members")) != 2 {
			t.Fatalf("answers %v and %d rows, want one 200, one 403 and two rows", got, len(db.all("members")))
		}
		for _, person := range []string{"a-1", "a-2", "u-1"} {
			if code, answer := sendAs(service, person, http.MethodDelete, "/organizations/t-1/members/u-1", ""); code != http.StatusForbidden {
				t.Errorf("%s removes the owner: %d %s, want 403", person, code, answer)
			}
		}
	}
}

// The role that counts is the one the Organization gives now, not the one the
// invitation first had.
func TestTeamClaim_TheRoleChangedBeforeTheInvitationIsAccepted(t *testing.T) {
	for _, c := range []struct{ first, then string }{
		{orgmembers.RoleAdmin, orgmembers.RoleViewer}, {orgmembers.RoleViewer, orgmembers.RoleAdmin},
	} {
		f := newTeamFixture(t)
		for _, role := range []string{c.first, c.then} {
			if code, body := f.invite("new@example.test", role); code != http.StatusCreated {
				t.Fatalf("%d %s", code, body)
			}
		}
		token := f.bearer("u-new", "new@example.test")
		want := http.StatusForbidden
		if c.then == orgmembers.RoleAdmin {
			want = http.StatusCreated
		}
		if code, body := f.call(token, "POST", "/organizations/org-a/members", `{"email":"another@example.test"}`); code != want {
			t.Errorf("%s, then %s: an invitation by the person: %d %s, want %d", c.first, c.then, code, body, want)
		}
		if got := f.roleOf("org-a", "u-new"); got != c.then {
			t.Errorf("%s, then %s: the person's role is %q", c.first, c.then, got)
		}
		if n := len(rowsOf(f.team.rows, "new@example.test")); n != 1 {
			t.Errorf("%s, then %s: %d rows", c.first, c.then, n)
		}
	}
}

// An invitation is the Organization's: it stands when the administrator who
// sent it is gone. That administrator sends none any more, also with a token
// from before the removal.
func TestTeamClaim_TheInviterIsGone(t *testing.T) {
	f := newTeamFixture(t)
	if code, body := f.invite("new@example.test", orgmembers.RoleViewer); code != http.StatusCreated {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := f.call(f.bearer("u-owner", "owner@example.test"), "DELETE", "/organizations/org-a/members/u-admin", ""); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := f.invite("friend@example.test", orgmembers.RoleAdmin); code != http.StatusForbidden || f.has("friend@example.test") {
		t.Errorf("the removed administrator invites: %d %s, want 403", code, body)
	}
	if code, body := f.call(f.bearer("u-new", "new@example.test"), "GET", "/organizations/org-a/members", ""); code != http.StatusOK {
		t.Errorf("the invited person: %d %s, want 200", code, body)
	}
}

// Some letters become an ASCII one in lower case, or equal one without regard
// to case. An address that is written with one is another person's.
func TestTeamClaim_AnAddressThatOnlyLooksLikeTheInvitedOne(t *testing.T) {
	const invited = "kim.slate@example.test"
	for _, alike := range []string{
		"\u212aim.slate@example.test", // KELVIN SIGN
		"kim.\u017flate@example.test", // LATIN SMALL LETTER LONG S
		"kim.slate@example.test ,other@example.test",
		"Kim <kim.slate@example.test>",
	} {
		f := newTeamFixture(t)
		f.team.rows = append(f.team.rows, store.Member{ID: "r-new", TenantID: "org-a", Email: invited, Role: orgmembers.RoleAdmin})
		if code, body := f.call(f.bearer("u-alike", alike), "GET", "/organizations/org-a/members", ""); code != http.StatusForbidden {
			t.Errorf("%+q claims: %d %s, want 403", alike, code, body)
		}
		if got := f.team.rows[3].UserID; got != "" {
			t.Errorf("%+q: the invitation is bound to %q", alike, got)
		}
		if code, body := f.invite(alike, orgmembers.RoleViewer); code != http.StatusBadRequest {
			t.Errorf("%+q is invited: %d %s, want 400", alike, code, body)
		}
		if got := f.team.rows[3].Role; got != orgmembers.RoleAdmin {
			t.Errorf("%+q changed the role of %s to %q", alike, invited, got)
		}
		f.wantSteps()
	}
}

// What the page says to an administrator when the record did not answer, or
// refused, is told by a code; the address of the person is in no answer code.
func TestTeam_TheAnswersTheTeamPageWordsItself(t *testing.T) {
	for _, c := range []struct {
		answer, want int
		code         string
	}{
		{http.StatusServiceUnavailable, http.StatusBadGateway, "invitation-incomplete"},
		{http.StatusConflict, http.StatusConflict, "refused-by-the-record"},
	} {
		f := newTeamFixture(t)
		f.answer, f.body = c.answer, `{"error":"is-owner","detail":"A sentence."}`
		code, body := f.invite("new@example.test", orgmembers.RoleViewer)
		var got map[string]string
		if err := json.Unmarshal([]byte(body), &got); err != nil || code != c.want || got["code"] != c.code {
			t.Errorf("the record answered %d: %d %s, want %d with the code %s", c.answer, code, body, c.want, c.code)
		}
	}
}

// The address of an invited person stands in no log line, whatever the record
// answers to an invitation or a removal.
func TestTeam_TheAddressIsInNoLogLine(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	for _, answer := range []int{http.StatusAccepted, http.StatusServiceUnavailable, http.StatusConflict, http.StatusTeapot} {
		f := newTeamFixture(t)
		f.answer, f.body = answer, `{"error":"is-owner","detail":"A sentence."}`
		f.invite("new@example.test", orgmembers.RoleViewer)
		f.invite("viewer@example.test", orgmembers.RoleAdmin)
		f.call(f.bearer("u-owner", "owner@example.test"), "DELETE", "/organizations/org-a/members/u-viewer", "")
	}
	if !strings.Contains(log.String(), "organization's record") {
		t.Fatalf("no failure was logged: %s", log.String())
	}
	if lower := strings.ToLower(log.String()); strings.Contains(lower, "new@") || strings.Contains(lower, "viewer@") {
		t.Errorf("a log line holds the address of a person:\n%s", log.String())
	}
}
