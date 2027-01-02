package handlers

// team_test.go — an invitation and a removal reach the Organization's record
// (ACC-630). catalyst-api is a server that answers ONLY on the two paths of
// shared/orgmembers and reads the bodies as that package has them; the test of
// catalyst-api's own routes holds them against the same package, so the two
// sides cannot part.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

const teamTestSecret = "team-test-secret"

// memoryTeam is the store of the team in memory. steps is the order of the
// writes, with the calls of catalyst-api among them.
type memoryTeam struct {
	// mu holds the rows for one call at a time, as a store does.
	mu    sync.Mutex
	rows  []store.Member
	steps []string
	next  int
	// noSlug: the organization has no name yet.
	noSlug bool
	// slugOfA is another name on the row of org-a than its record's.
	slugOfA string
	// lock is the team's; asked counts who asked for it.
	lock  chan struct{}
	asked atomic.Int32
	// bindFails is what BindInvitation answers instead of binding.
	bindFails error
	// addFails is what AddMember answers instead of adding.
	addFails error
}

func (m *memoryTeam) LockTeam(ctx context.Context, _ string) (func(), error) {
	m.asked.Add(1)
	select {
	case m.lock <- struct{}{}:
		return func() { <-m.lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *memoryTeam) GetTenant(_ context.Context, id string) (*store.Tenant, error) {
	if id != "org-a" && id != "org-b" {
		return nil, nil
	}
	slug := map[string]string{"org-a": "acme", "org-b": "beta"}[id]
	if id == "org-a" && m.slugOfA != "" {
		slug = m.slugOfA
	}
	if m.noSlug {
		slug = ""
	}
	return &store.Tenant{ID: id, OwnerEmail: "Owner@example.test", Subdomain: slug}, nil
}

func (m *memoryTeam) ListTenantsByOwner(_ context.Context, userID string) ([]store.Tenant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tenants := []store.Tenant{}
	for _, r := range m.rows {
		if r.UserID == userID {
			tenants = append(tenants, store.Tenant{ID: r.TenantID})
		}
	}
	return tenants, nil
}

func (m *memoryTeam) ListMembers(_ context.Context, tenantID string) ([]store.Member, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := []store.Member{}
	for _, r := range m.rows {
		if r.TenantID == tenantID {
			rows = append(rows, r)
		}
	}
	return rows, nil
}

func (m *memoryTeam) GetMemberRole(_ context.Context, tenantID, userID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.TenantID == tenantID && r.UserID == userID {
			return r.Role, nil
		}
	}
	return "", nil
}

func (m *memoryTeam) AddMember(_ context.Context, row *store.Member) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.addFails != nil {
		return m.addFails
	}
	m.next++
	row.ID = fmt.Sprintf("new-%d", m.next)
	m.rows = append(m.rows, *row)
	m.steps = append(m.steps, "add "+row.Email)
	return nil
}

func (m *memoryTeam) SetMemberRole(_ context.Context, tenantID, memberID, email, role string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.rows {
		if m.rows[i].ID == memberID && m.rows[i].TenantID == tenantID {
			m.rows[i].Email, m.rows[i].Role = email, role
			m.steps = append(m.steps, "role "+memberID+" "+role)
			return nil
		}
	}
	return errors.New("no such row")
}

func (m *memoryTeam) RemoveMemberByID(_ context.Context, tenantID, memberID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, r := range m.rows {
		if r.ID == memberID && r.TenantID == tenantID {
			m.rows = append(m.rows[:i:i], m.rows[i+1:]...)
			m.steps = append(m.steps, "delete "+memberID)
			break
		}
	}
	return nil
}

func (m *memoryTeam) InvitationsOf(_ context.Context, email string) ([]store.Member, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var rows []store.Member
	for _, r := range m.rows {
		if r.UserID == "" && r.Email == email {
			rows = append(rows, r)
		}
	}
	return rows, nil
}

func (m *memoryTeam) BindInvitation(_ context.Context, tenantID, memberID, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bindFails != nil {
		return m.bindFails
	}
	for i := range m.rows {
		if m.rows[i].ID == memberID && m.rows[i].TenantID == tenantID && m.rows[i].UserID == "" {
			m.rows[i].UserID = userID
		}
	}
	return nil
}

type recordedChange struct {
	Path, Bearer string
	Change       orgmembers.RecordChange
}

type teamFixture struct {
	t       *testing.T
	team    *memoryTeam
	handler http.Handler
	changes []recordedChange
	// accepted are the acceptances, answered with acceptance and acceptanceBody.
	accepted       []recordedChange
	acceptance     int
	acceptanceBody string
	// people is the answer to who the record names; 0 in listing is 200.
	people  []orgmembers.RecordPerson
	listing int
	// environments is the answer to which Environments acme has, as listing says.
	environments []string
	answer       int
	body         string
	token        string
	url          string
	// refused is an address the record refuses; afterRefusal, when it is set,
	// is what the record answers from then on.
	refused      string
	afterRefusal int
}

func newTeamFixture(t *testing.T) *teamFixture {
	t.Helper()
	f := &teamFixture{t: t, answer: http.StatusAccepted, acceptance: http.StatusAccepted, listing: http.StatusOK, team: &memoryTeam{lock: make(chan struct{}, 1), rows: []store.Member{
		{ID: "r-owner", TenantID: "org-a", UserID: "u-owner", Email: "owner@example.test", Role: "owner"},
		{ID: "r-admin", TenantID: "org-a", UserID: "u-admin", Email: "admin@example.test", Role: "admin"},
		{ID: "r-viewer", TenantID: "org-a", UserID: "u-viewer", Email: "Viewer@Example.test", Role: "viewer"},
	}}}
	mux := http.NewServeMux()
	for _, path := range []string{
		orgmembers.RecordSet("acme"), orgmembers.RecordRemove("acme"),
		orgmembers.RecordSet("beta"), orgmembers.RecordRemove("beta"),
	} {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			var change orgmembers.RecordChange
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&change); err != nil {
				t.Errorf("body of %s: %v", path, err)
			}
			f.changes = append(f.changes, recordedChange{path, r.Header.Get("Authorization"), change})
			f.team.steps = append(f.team.steps, "record "+change.Email)
			if f.refused != "" && change.Email == f.refused {
				if f.afterRefusal != 0 {
					f.answer = f.afterRefusal
				}
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"access-recorded-elsewhere","detail":"already recorded in another way; nothing was committed"}`))
				return
			}
			w.WriteHeader(f.answer)
			_, _ = w.Write([]byte(f.body))
		})
	}
	for _, slug := range []string{"acme", "beta"} {
		mux.HandleFunc("POST "+orgmembers.RecordAccept(slug), func(w http.ResponseWriter, r *http.Request) {
			var change orgmembers.RecordChange
			if err := json.NewDecoder(r.Body).Decode(&change); err != nil {
				t.Errorf("body of an acceptance: %v", err)
			}
			f.accepted = append(f.accepted, recordedChange{r.URL.Path, r.Header.Get("Authorization"), change})
			w.WriteHeader(f.acceptance)
			_, _ = w.Write([]byte(f.acceptanceBody))
		})
		mux.HandleFunc("GET "+orgmembers.RecordSet(slug), func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(f.listing)
			_ = json.NewEncoder(w).Encode(orgmembers.RecordPeople{People: f.people})
		})
	}
	address, _, _ := strings.Cut(orgmembers.RecordEnvironments("acme", ""), "?")
	mux.HandleFunc("GET "+address, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("tenant_id") != "org-a" || r.Header.Get("Authorization") != "Bearer organizations-sa-token" {
			t.Errorf("the Environments were asked as %s by %q", r.URL, r.Header.Get("Authorization"))
		}
		w.WriteHeader(f.listing)
		_ = json.NewEncoder(w).Encode(orgmembers.OrganizationEnvironments{Environments: f.environments})
	})
	catalystAPI := httptest.NewServer(mux)
	t.Cleanup(catalystAPI.Close)
	f.url, f.token = catalystAPI.URL, filepath.Join(t.TempDir(), "token")
	f.giveToken("organizations-sa-token\n")
	h := &Handler{team: f.team, invitations: newInvitationLimit(), TeamRecord: TeamRecord{URL: catalystAPI.URL, TokenFile: f.token}}
	f.handler = middleware.JWTAuth([]byte(teamTestSecret), nil)(h.Routes())
	return f
}

func (f *teamFixture) giveToken(token string) {
	f.t.Helper()
	if err := os.WriteFile(f.token, []byte(token), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *teamFixture) bearer(user, email string) string {
	f.t.Helper()
	return f.signed(jwt.MapClaims{"sub": user, "email": email, "role": "member", "typ": "session", "sid": "s-" + user})
}

// signed is a token as the auth service signs it (issueTokens there).
func (f *teamFixture) signed(claims jwt.MapClaims) string {
	f.t.Helper()
	claims["exp"] = time.Now().Add(time.Minute).Unix()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(teamTestSecret))
	if err != nil {
		f.t.Fatal(err)
	}
	return "Bearer " + token
}

func (f *teamFixture) call(bearer, method, path, body string) (int, string) {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", bearer)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (f *teamFixture) invite(email, role string) (int, string) {
	f.t.Helper()
	body, _ := json.Marshal(map[string]string{"email": email, "role": role})
	return f.call(f.bearer("u-admin", "admin@example.test"), "POST", "/organizations/org-a/members", string(body))
}

func (f *teamFixture) remove(id string) (int, string) {
	f.t.Helper()
	return f.call(f.bearer("u-admin", "admin@example.test"), "DELETE", "/organizations/org-a/members/"+id, "")
}

func (f *teamFixture) wantSteps(want ...string) {
	f.t.Helper()
	if !reflect.DeepEqual(f.team.steps, want) {
		f.t.Errorf("steps = %q, want %q", f.team.steps, want)
	}
}

func (f *teamFixture) has(email string) bool {
	return len(rowsOf(f.team.rows, email)) > 0
}

func TestTeam_AnInvitationReachesTheRecordWithItsRole(t *testing.T) {
	for _, role := range []string{orgmembers.RoleAdmin, orgmembers.RoleMember, orgmembers.RoleViewer} {
		f := newTeamFixture(t)
		code, body := f.invite(" New.Person@Example.test ", role)
		if code != http.StatusCreated || !strings.Contains(body, `"new.person@example.test"`) {
			t.Fatalf("%s: %d %s", role, code, body)
		}
		// This service's own token, never the person's.
		want := []recordedChange{{"/api/v1/internal/organizations/acme/members", "Bearer organizations-sa-token",
			orgmembers.RecordChange{TenantID: "org-a", Email: "new.person@example.test", Role: role}}}
		if !reflect.DeepEqual(f.changes, want) {
			t.Errorf("%s: changes = %+v, want %+v", role, f.changes, want)
		}
		f.wantSteps("add new.person@example.test", "record new.person@example.test")
	}
}

func TestTeam_ARemovalTakesThePersonOutOfTheRecordFirst(t *testing.T) {
	f := newTeamFixture(t)
	// A second row of the same person, never signed in with.
	f.team.rows = append(f.team.rows, store.Member{ID: "r-twice", TenantID: "org-a", Email: "viewer@example.test", Role: "member"})
	if code, body := f.remove("u-viewer"); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	want := []recordedChange{{"/api/v1/internal/organizations/acme/members/remove", "Bearer organizations-sa-token",
		orgmembers.RecordChange{TenantID: "org-a", Email: "viewer@example.test"}}}
	if !reflect.DeepEqual(f.changes, want) {
		t.Errorf("changes = %+v, want %+v", f.changes, want)
	}
	f.wantSteps("record viewer@example.test", "delete r-viewer", "delete r-twice")
}

func TestTeam_AnInvitedPersonWhoNeverSignedInIsRemovedByTheRow(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows,
		store.Member{ID: "r-1", TenantID: "org-a", Email: "one@example.test", Role: "member"},
		store.Member{ID: "r-2", TenantID: "org-a", Email: "two@example.test", Role: "member"})
	if code, body := f.remove("r-1"); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if f.has("one@example.test") || !f.has("two@example.test") {
		t.Errorf("rows = %+v", f.team.rows)
	}
	if code, _ := f.remove("r-unknown"); code != http.StatusNotFound {
		t.Errorf("an unknown member answered %d, want 404", code)
	}
}

// One person may hold two rows with two addresses; both leave the record.
func TestTeam_ARemovalTakesEveryAddressOfThePersonOutOfTheRecord(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows, store.Member{ID: "r-second", TenantID: "org-a", UserID: "u-viewer", Email: "second@example.test", Role: "viewer"})
	if code, body := f.remove("u-viewer"); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	f.wantSteps("record viewer@example.test", "record second@example.test", "delete r-viewer", "delete r-second")
}

// The owner's row holds no address when the organization was created here: the
// list names the organization's own one, and writes nothing.
func TestTeam_TheListNamesTheOwnerWhoseRowHasNoAddress(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows[0].Email = ""
	f.team.rows[2].Email = ""
	code, body := f.call(f.bearer("u-admin", "admin@example.test"), "GET", "/organizations/org-a/members", "")
	if code != http.StatusOK {
		t.Fatalf("%d %s, want 200", code, body)
	}
	var listed []store.Member
	if err := json.Unmarshal([]byte(body), &listed); err != nil {
		t.Fatal(err)
	}
	emails := map[string]string{}
	for _, m := range listed {
		emails[m.ID] = m.Email
	}
	want := map[string]string{"r-owner": "Owner@example.test", "r-admin": "admin@example.test", "r-viewer": ""}
	if !reflect.DeepEqual(emails, want) {
		t.Errorf("addresses = %v, want %v", emails, want)
	}
	if f.team.rows[0].Email != "" {
		t.Errorf("the list wrote %q into the owner's row", f.team.rows[0].Email)
	}
	f.wantSteps()
}

// The owner's row holds no address when the organization was created here: an
// invitation of the owner's address is refused before it leaves a row behind.
func TestTeam_TheOwnersAddressIsNotInvitedWhenTheOwnersRowHasNone(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows[0].Email = ""
	if code, body := f.invite("owner@example.test", orgmembers.RoleViewer); code != http.StatusConflict {
		t.Fatalf("%d %s, want 409", code, body)
	}
	f.wantSteps()
}

func TestTeam_InvitingAMemberAgainChangesTheRoleAndNoRowIsAdded(t *testing.T) {
	f := newTeamFixture(t)
	if code, body := f.invite("viewer@example.test", "admin"); code != http.StatusCreated || !strings.Contains(body, `"u-viewer"`) {
		t.Fatalf("%d %s", code, body)
	}
	f.wantSteps("record viewer@example.test", "role r-viewer admin")
}

// One person may hold several rows with several addresses. Each takes the role
// and keeps its address, and the record has the role under every address; a row
// that kept the old role could give it back to the person. Nobody else changes.
func TestTeam_ARoleIsSetOnEveryRowOfThePerson(t *testing.T) {
	twice := func(f *teamFixture, second string) {
		f.team.rows = append(f.team.rows,
			store.Member{ID: "r-a", TenantID: "org-a", UserID: "u-two", Email: "A@example.test", Role: orgmembers.RoleAdmin},
			store.Member{ID: "r-b", TenantID: "org-a", UserID: "u-two", Email: "b@example.test", Role: second},
			store.Member{ID: "r-open", TenantID: "org-a", Email: "b@example.test", Role: orgmembers.RoleAdmin},
			store.Member{ID: "r-none", TenantID: "org-a", UserID: "u-two", Role: orgmembers.RoleAdmin},
			store.Member{ID: "r-refused", TenantID: "org-a", UserID: "u-two", Email: "c@localhost", Role: orgmembers.RoleAdmin},
			store.Member{ID: "r-other", TenantID: "org-a", UserID: "u-three", Email: "d@example.test", Role: orgmembers.RoleAdmin},
			store.Member{ID: "r-waits", TenantID: "org-a", Email: "e@example.test", Role: orgmembers.RoleAdmin})
	}
	for _, asked := range []string{"a@example.test", "b@example.test"} {
		t.Run(asked, func(t *testing.T) {
			f := newTeamFixture(t)
			twice(f, orgmembers.RoleAdmin)
			code, body := f.invite(asked, orgmembers.RoleViewer)
			if code != http.StatusCreated || !strings.Contains(body, asked) {
				t.Fatalf("%d %s, want 201 with the row of %s", code, body, asked)
			}
			got := map[string]string{}
			for _, m := range f.team.rows[3:] {
				got[m.ID] = strings.ToLower(m.Email) + " " + m.Role
			}
			want := map[string]string{
				"r-a": "a@example.test viewer", "r-b": "b@example.test viewer", "r-open": "b@example.test viewer",
				"r-none": " viewer", "r-refused": "c@localhost viewer",
				"r-other": "d@example.test admin", "r-waits": "e@example.test admin",
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the rows are %v, want %v", got, want)
			}
			recorded := map[string]string{}
			for _, c := range f.changes {
				recorded[c.Change.Email] = c.Change.Role
			}
			if want := map[string]string{"a@example.test": "viewer", "b@example.test": "viewer"}; !reflect.DeepEqual(recorded, want) {
				t.Errorf("the record took %v, want %v", recorded, want)
			}
		})
	}
	t.Run("the other row is the owner's", func(t *testing.T) {
		f := newTeamFixture(t)
		twice(f, store.RoleOwner)
		if code, body := f.invite("a@example.test", orgmembers.RoleViewer); code != http.StatusConflict {
			t.Errorf("%d %s, want 409", code, body)
		}
		f.wantSteps()
	})
}

// A person with rows under two addresses gets another role, and the record
// refuses the second address. The administrator is told of a refusal, so the
// record gives the person no role but the one the Team page shows.
func TestTeam_ARefusedSecondAddressLeavesNoRoleBehind(t *testing.T) {
	for _, c := range []struct{ had, asked string }{
		{orgmembers.RoleViewer, orgmembers.RoleAdmin},
		{orgmembers.RoleAdmin, orgmembers.RoleViewer},
	} {
		t.Run(c.had+" to "+c.asked, func(t *testing.T) {
			f := newTeamFixture(t)
			f.team.rows = append(f.team.rows,
				store.Member{ID: "r-a", TenantID: "org-a", UserID: "u-two", Email: "a@example.test", Role: c.had},
				store.Member{ID: "r-b", TenantID: "org-a", UserID: "u-two", Email: "b@example.test", Role: c.had})
			f.refused = "b@example.test"
			code, body := f.invite("a@example.test", c.asked)
			recorded := c.had
			for _, change := range f.changes {
				if change.Change.Email == "a@example.test" {
					recorded = change.Change.Role
				}
			}
			page := f.roleOf("org-a", "u-two")
			if code != http.StatusConflict || page != c.had || recorded != page {
				t.Errorf("%d %s; the record has %q for the first address, the page %q; want 409 and %q", code, body, recorded, page, c.had)
			}
		})
	}
}

// The way back gives a developer the Environments again that another role took
// away; where they cannot be read, nothing is changed.
func TestTeam_TheWayBackGivesTheEnvironmentsAgain(t *testing.T) {
	two := func(f *teamFixture) {
		f.team.rows = append(f.team.rows,
			store.Member{ID: "r-a", TenantID: "org-a", UserID: "u-two", Email: "a@example.test", Role: orgmembers.RoleMember},
			store.Member{ID: "r-b", TenantID: "org-a", UserID: "u-two", Email: "b@example.test", Role: orgmembers.RoleMember})
		f.people = []orgmembers.RecordPerson{{Email: "a@example.test", Environments: []string{"acme-dev"}}, {Email: "b@example.test"}}
		f.refused = "b@example.test"
	}
	f := newTeamFixture(t)
	two(f)
	if code, body := f.invite("a@example.test", orgmembers.RoleViewer); code != http.StatusConflict {
		t.Errorf("%d %s, want 409", code, body)
	}
	want := orgmembers.RecordChange{TenantID: "org-a", Email: "a@example.test", Role: orgmembers.RoleMember, Joined: true, Environments: &[]string{"acme-dev"}}
	if got := f.changes[len(f.changes)-1].Change; len(f.changes) != 3 || !reflect.DeepEqual(got, want) {
		t.Errorf("%d changes, the last %+v, want %+v", len(f.changes), got, want)
	}

	f = newTeamFixture(t)
	two(f)
	f.listing = http.StatusServiceUnavailable
	if code, body := f.invite("a@example.test", orgmembers.RoleViewer); code != http.StatusBadGateway || len(f.changes) != 0 {
		t.Errorf("%d %s with %d changes, want 502 and none", code, body, len(f.changes))
	}
}

// An address that was left out of the record is not put into it by the way back.
func TestTeam_TheWayBackNamesOnlyWhatTheRecordTook(t *testing.T) {
	f := newTeamFixture(t)
	for id, email := range []string{"a@example.test", "c@localhost", "b@example.test"} {
		f.team.rows = append(f.team.rows, store.Member{ID: fmt.Sprintf("r-%d", id), TenantID: "org-a", UserID: "u-two", Email: email, Role: orgmembers.RoleViewer})
	}
	f.refused = "b@example.test"
	if code, body := f.invite("a@example.test", orgmembers.RoleAdmin); code != http.StatusConflict {
		t.Errorf("%d %s, want 409", code, body)
	}
	f.wantSteps("record a@example.test", "record b@example.test", "record a@example.test")
}

// Where the role before the refusal cannot be put back, the answer is no refusal:
// it says that the state is not certain.
func TestTeam_ARoleThatIsNotPutBackIsNotCalledRefused(t *testing.T) {
	for _, fails := range []int{http.StatusServiceUnavailable, http.StatusConflict} {
		f := newTeamFixture(t)
		f.team.rows = append(f.team.rows,
			store.Member{ID: "r-a", TenantID: "org-a", UserID: "u-two", Email: "a@example.test", Role: orgmembers.RoleViewer},
			store.Member{ID: "r-b", TenantID: "org-a", UserID: "u-two", Email: "b@example.test", Role: orgmembers.RoleViewer})
		f.refused, f.afterRefusal = "b@example.test", fails
		code, body := f.invite("a@example.test", orgmembers.RoleAdmin)
		if code != http.StatusBadGateway || !strings.Contains(body, "It is not certain that the new role was recorded") {
			t.Errorf("the way back is answered with %d: %d %s, want 502", fails, code, body)
		}
		f.wantSteps("record a@example.test", "record b@example.test", "record a@example.test")
	}
}

func TestTeam_WhatTheRecordDoesNotTakeIsNotShownAsDone(t *testing.T) {
	t.Run("refused invitation leaves no row", func(t *testing.T) {
		f := newTeamFixture(t)
		f.answer, f.body = http.StatusConflict, `{"error":"is-owner","detail":"This person owns the organization."}`
		code, body := f.invite("new@example.test", "member")
		if code != http.StatusConflict || !strings.Contains(body, "This person owns the organization.") || f.has("new@example.test") {
			t.Errorf("%d %s rows %+v", code, body, f.team.rows)
		}
	})
	t.Run("failed invitation stays on the list and is said", func(t *testing.T) {
		f := newTeamFixture(t)
		f.answer = http.StatusServiceUnavailable
		code, body := f.invite("new@example.test", "member")
		if code != http.StatusBadGateway || !strings.Contains(body, "cannot sign in to the applications yet") || !f.has("new@example.test") {
			t.Errorf("%d %s rows %+v", code, body, f.team.rows)
		}
		f.answer = http.StatusOK
		if code, body := f.invite("new@example.test", "member"); code != http.StatusCreated {
			t.Errorf("again: %d %s", code, body)
		}
		if n := len(rowsOf(f.team.rows, "new@example.test")); n != 1 {
			t.Errorf("%d rows after the second invitation, want 1", n)
		}
	})
	t.Run("failed role change keeps the old role", func(t *testing.T) {
		f := newTeamFixture(t)
		f.answer = http.StatusTooManyRequests
		if code, _ := f.invite("viewer@example.test", "admin"); code != http.StatusBadGateway {
			t.Errorf("answered %d, want 502", code)
		}
		if role, _ := f.team.GetMemberRole(context.Background(), "org-a", "u-viewer"); role != "viewer" {
			t.Errorf("role = %s, want viewer", role)
		}
	})
	t.Run("failed removal keeps the person on the list", func(t *testing.T) {
		f := newTeamFixture(t)
		f.answer = http.StatusBadGateway
		code, body := f.remove("u-viewer")
		if code != http.StatusBadGateway || !strings.Contains(body, "still has access") || !f.has("viewer@example.test") {
			t.Errorf("%d %s rows %+v", code, body, f.team.rows)
		}
	})
}

func TestTeam_WhoMayNotAndWhoCannot(t *testing.T) {
	f := newTeamFixture(t)
	for name, got := range map[string]func() (int, string){
		"400 owner by invitation": func() (int, string) { return f.invite("new@example.test", "owner") },
		"400 unknown role":        func() (int, string) { return f.invite("new@example.test", "root") },
		"400 no address":          func() (int, string) { return f.invite(" ", "member") },
		"400 display name":        func() (int, string) { return f.invite("New <new@example.test>", "member") },
		"409 the owner's address": func() (int, string) { return f.invite("OWNER@example.test", "viewer") },
		"403 the owner":           func() (int, string) { return f.remove("u-owner") },
		"403 a viewer invites": func() (int, string) {
			return f.call(f.bearer("u-viewer", "viewer@example.test"), "POST", "/organizations/org-a/members", `{"email":"new@example.test"}`)
		},
		"403 a stranger removes": func() (int, string) {
			return f.call(f.bearer("u-stranger", "stranger@example.test"), "DELETE", "/organizations/org-a/members/u-viewer", "")
		},
	} {
		if code, body := got(); fmt.Sprint(code) != name[:3] {
			t.Errorf("%s: answered %d %s", name, code, body)
		}
	}
	f.wantSteps()
}

func TestTeam_TheInvitedPersonFindsTheOrganizationAtTheFirstSignIn(t *testing.T) {
	invitation := store.Member{ID: "r-new", TenantID: "org-a", Email: "new@example.test", Role: "member"}
	for _, path := range []string{"/organizations", "/organizations/org-a/members"} {
		f := newTeamFixture(t)
		f.team.rows = append(f.team.rows, invitation)
		if code, body := f.call(f.bearer("u-other", "other@example.test"), "GET", path, ""); strings.Contains(body, "org-a") || (code != 200 && code != 403) {
			t.Errorf("%s of another person: %d %s", path, code, body)
		}
		if code, body := f.call(f.bearer("u-new", "New@example.test"), "GET", path, ""); code != http.StatusOK || !strings.Contains(body, "org-a") {
			t.Errorf("%s of the invited person: %d %s", path, code, body)
		}
		if role, _ := f.team.GetMemberRole(context.Background(), "org-a", "u-new"); role != "member" {
			t.Errorf("%s: the row is not the person's, role %q", path, role)
		}
	}
	// A member with a role keeps that one row.
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows, store.Member{ID: "r-x", TenantID: "org-a", Email: "viewer@example.test", Role: "admin"})
	f.call(f.bearer("u-viewer", "viewer@example.test"), "GET", "/organizations", "")
	if f.team.rows[3].UserID != "" {
		t.Errorf("a second row was bound: %+v", f.team.rows[3])
	}
}
