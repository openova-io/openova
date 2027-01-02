package main

// team_page_test.go — the Team page and the routes it calls (ACC-656), against
// the routes, the sign-in check and the store this service really runs with.
// Only the two sides outside the service are stand-ins: the sign-in, whose
// token the test signs, and catalyst-api, which keeps the Organization's record.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

const teamPageSecret = "team-page-test-secret"

// record is the people an Organization's record names, as catalyst-api keeps
// them: the address and the role, for an invitation its last day, and of a
// member the Environments.
type record struct {
	mu     sync.Mutex
	people map[string]string
	until  map[string]string
	given  map[string][]string
}

func (r *record) change(edit func(map[string]string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	edit(r.people)
}

func (r *record) names() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.people)
}

// silent is a broker that takes every event.
type silent struct{}

func (silent) Publish(context.Context, string, *events.Event) error { return nil }
func (silent) Close()                                               {}

// teamPage is the running service with one Organization, whose id is org.
type teamPage struct {
	org     string
	service http.Handler
	router  *http.ServeMux
	record  *record
}

// newTeamPage starts the service over the tables. Its people are an
// owner, an administrator, a member and a viewer, each with the address
// <role>@one.example and the id u-<role>.
func newTeamPage(t *testing.T) *teamPage {
	t.Helper()
	fatal := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	address := storetest.Database(t)
	db := storetest.Pool(t, address)
	tables := store.NewTables(db)
	fatal(tables.CreateSchema(t.Context()))
	_, err := db.ExecContext(t.Context(), `INSERT INTO organizations_moved (moved_at) VALUES (now())`)
	fatal(err)
	documents, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1"))
	fatal(err)
	t.Cleanup(func() { _ = documents.Disconnect(context.Background()) })
	inUse, err := store.ChooseStore(t.Context(), documents, "tenants", silent{},
		func() (*sql.DB, error) { return sql.Open("postgres", address) }, boot.DefaultWait)
	fatal(err)

	p := &teamPage{record: &record{people: map[string]string{}, until: map[string]string{}, given: map[string][]string{}}}
	mux := http.NewServeMux()
	answer := func(edit func(map[string]string, orgmembers.RecordChange)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var change orgmembers.RecordChange
			if err := json.NewDecoder(r.Body).Decode(&change); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			p.record.change(func(people map[string]string) { edit(people, change) })
			w.WriteHeader(http.StatusAccepted)
		}
	}
	mux.HandleFunc("POST "+orgmembers.RecordSet("acme"), answer(func(people map[string]string, c orgmembers.RecordChange) {
		if _, named := people[c.Email]; (!named || p.record.until[c.Email] != "") && !c.Joined {
			p.record.until[c.Email] = orgmembers.LastDay(time.Now())
		}
		people[c.Email] = c.Role
		if c.Environments != nil {
			p.record.given[c.Email] = *c.Environments
		}
	}))
	environments, _, _ := strings.Cut(orgmembers.RecordEnvironments("acme", ""), "?")
	mux.HandleFunc("GET "+environments, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(orgmembers.OrganizationEnvironments{Environments: []string{"dev", "prod"}})
	})
	mux.HandleFunc("POST "+orgmembers.RecordRemove("acme"), answer(func(people map[string]string, c orgmembers.RecordChange) {
		delete(people, c.Email)
		delete(p.record.until, c.Email)
	}))
	mux.HandleFunc("POST "+orgmembers.RecordAccept("acme"), func(w http.ResponseWriter, r *http.Request) {
		var change orgmembers.RecordChange
		if err := json.NewDecoder(r.Body).Decode(&change); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		status, code := http.StatusAccepted, ""
		p.record.change(func(people map[string]string) {
			if _, named := people[change.Email]; !named {
				status, code = http.StatusNotFound, orgmembers.NotInvited
			} else if orgmembers.Ended(p.record.until[change.Email], time.Now()) {
				status, code = http.StatusConflict, orgmembers.InvitationEnded
			} else {
				delete(p.record.until, change.Email)
			}
		})
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
	})
	mux.HandleFunc("GET "+orgmembers.RecordSet("acme"), func(w http.ResponseWriter, _ *http.Request) {
		answer := orgmembers.RecordPeople{}
		p.record.change(func(people map[string]string) {
			for email := range people {
				answer.People = append(answer.People, orgmembers.RecordPerson{Email: email, InvitedUntil: p.record.until[email], Environments: p.record.given[email]})
			}
		})
		_ = json.NewEncoder(w).Encode(answer)
	})
	catalystAPI := httptest.NewServer(mux)
	t.Cleanup(catalystAPI.Close)
	token := filepath.Join(t.TempDir(), "token")
	fatal(os.WriteFile(token, []byte("organizations-sa-token"), 0o600))

	h := &handlers.Handler{
		JWTSecret: []byte(teamPageSecret), Producer: silent{}, Rehearsal: inUse.Rehearsal(),
		TeamRecord: handlers.TeamRecord{URL: catalystAPI.URL, TokenFile: token},
	}
	h.WorkOn(inUse)
	acme := &store.Tenant{Name: "Acme", Subdomain: "acme", Slug: "acme", OwnerID: "u-owner", OwnerEmail: "owner@one.example", Status: "active"}
	fatal(tables.CreateOwned(t.Context(), acme))
	p.org = acme.ID
	for _, role := range []string{"admin", "member", "viewer"} {
		fatal(tables.AddMember(t.Context(), &store.Member{TenantID: p.org, UserID: "u-" + role, Email: role + "@one.example", Role: role}))
		p.record.people[role+"@one.example"] = role
	}

	var ready atomic.Bool
	ready.Store(true)
	p.service = routes(h, []byte(teamPageSecret), nil, "*", &ready)
	router, ok := h.Routes().(*http.ServeMux)
	if !ok {
		t.Fatalf("handlers.Routes is a %T, want *http.ServeMux", h.Routes())
	}
	p.router = router
	return p
}

// ask sends the request as person, whose address is <person>@one.example; ""
// is nobody.
func (p *teamPage) ask(t *testing.T, person, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if person != "" {
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": "u-" + person, "email": person + "@one.example", "role": "member", "typ": "session", "sid": "s-" + person,
			"exp": time.Now().Add(time.Minute).Unix(),
		}).SignedString([]byte(teamPageSecret))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	p.service.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// Every call of the console's list is served; without a sign-in it is refused;
// somebody who does not belong to the Organization is refused; and one that
// changes something is refused to who only reads, and stands in the contract of
// the mutating routes.
func TestTheConsolesCalls_AreServedWithTheRightOfTheService(t *testing.T) {
	raw, err := os.ReadFile("../../console/src/lib/organization-calls.json")
	if err != nil {
		t.Fatal(err)
	}
	var calls []struct{ Call, Method, Path string }
	if err := json.Unmarshal(raw, &calls); err != nil || len(calls) == 0 {
		t.Fatalf("the console lists %d calls: %v", len(calls), err)
	}
	contract, err := os.ReadFile("../../../docs/contracts/C9-mutating-routes.yaml")
	if err != nil {
		t.Fatal(err)
	}
	p := newTeamPage(t)
	for _, c := range calls {
		t.Run(c.Call, func(t *testing.T) {
			c.Path = strings.Replace(c.Path, "/org-a", "/"+p.org, 1)
			_, pattern := p.router.Handler(httptest.NewRequest(c.Method, c.Path, nil))
			_, route, served := strings.Cut(pattern, " ")
			if !served {
				t.Fatalf("%s %s is not served", c.Method, c.Path)
			}
			if code, answer := p.ask(t, "", c.Method, c.Path, "{}"); code != http.StatusUnauthorized {
				t.Errorf("without a sign-in: %d %s, want 401", code, answer)
			}
			code, answer := p.ask(t, "stranger", c.Method, c.Path, "{}")
			if route == "/organizations" {
				if code != http.StatusOK || strings.Contains(answer, p.org) {
					t.Errorf("a stranger lists %d %s, want no Organization", code, answer)
				}
				return
			}
			if code != http.StatusForbidden {
				t.Errorf("a stranger: %d %s, want 403", code, answer)
			}
			if c.Method == http.MethodGet {
				return
			}
			if code, answer := p.ask(t, "viewer", c.Method, c.Path, "{}"); code != http.StatusForbidden {
				t.Errorf("a viewer: %d %s, want 403", code, answer)
			}
			row := regexp.MustCompile(`(?m)^\s*- \{component: tenant, method: ` + c.Method + `, path: "` + regexp.QuoteMeta(route) + `",`)
			if !row.Match(contract) {
				t.Errorf("%s %s changes something and has no row in C9-mutating-routes.yaml", c.Method, route)
			}
		})
	}
}

// What the Team page does, call by call: it shows who belongs to the
// Organization, an invitation arrives in the list and in the record, and a
// removal leaves both.
func TestTheTeamPage_ShowsInvitesAndRemoves(t *testing.T) {
	p := newTeamPage(t)
	members := "/organizations/" + p.org + "/members"
	list := func() map[string]string {
		t.Helper()
		code, answer := p.ask(t, "owner", http.MethodGet, members, "")
		var rows []struct{ ID, Email, Role string }
		if err := json.Unmarshal([]byte(answer), &rows); code != http.StatusOK || err != nil {
			t.Fatalf("the members: %d %s (%v)", code, answer, err)
		}
		shown := map[string]string{}
		for _, m := range rows {
			if m.ID == "" {
				t.Errorf("the row of %s has no id, by which the page removes it", m.Email)
			}
			shown[m.Email] = m.Role + " " + m.ID
		}
		return shown
	}
	before := slices.Sorted(maps.Keys(list()))
	if want := []string{"admin@one.example", "member@one.example", "owner@one.example", "viewer@one.example"}; !slices.Equal(before, want) {
		t.Fatalf("the page shows %q, want %q", before, want)
	}
	if code, answer := p.ask(t, "owner", http.MethodPost, members, `{"email":"new@one.example","role":"viewer"}`); code != http.StatusCreated {
		t.Fatalf("the invitation: %d %s", code, answer)
	}
	role, id, _ := strings.Cut(list()["new@one.example"], " ")
	if role != "viewer" || p.record.names()["new@one.example"] != "viewer" {
		t.Fatalf("after the invitation the page shows %q and the record %v", list(), p.record.names())
	}
	if code, answer := p.ask(t, "owner", http.MethodDelete, members+"/"+id, ""); code != http.StatusOK {
		t.Fatalf("the removal: %d %s", code, answer)
	}
	if after := slices.Sorted(maps.Keys(list())); !slices.Equal(after, before) || p.record.names()["new@one.example"] != "" {
		t.Errorf("after the removal the page shows %q and the record %v", after, p.record.names())
	}
}

// An invitation that ended is refused with a sentence, and can be sent again
// (ACC-666): against the routes and the tables the service runs with.
func TestTheTeamPage_AnInvitationEndsAndIsSentAgain(t *testing.T) {
	p := newTeamPage(t)
	members := "/organizations/" + p.org + "/members"
	invite := func() {
		t.Helper()
		if code, answer := p.ask(t, "owner", http.MethodPost, members, `{"email":"new@one.example","role":"viewer"}`); code != http.StatusCreated {
			t.Fatalf("the invitation: %d %s", code, answer)
		}
	}
	shows := func(want string) {
		t.Helper()
		if code, answer := p.ask(t, "owner", http.MethodGet, members, ""); code != http.StatusOK || !strings.Contains(answer, want) {
			t.Errorf("the page: %d %s, want %s", code, answer, want)
		}
	}
	end := func(day time.Time) {
		p.record.change(func(map[string]string) { p.record.until["new@one.example"] = day.UTC().Format(time.DateOnly) })
	}
	invite()
	shows(`"invitation":{"state":"open","until":"` + orgmembers.LastDay(time.Now()) + `"}`)
	end(time.Now().AddDate(0, 0, -1))
	shows(`"invitation":{"state":"ended"`)
	if code, answer := p.ask(t, "new", http.MethodGet, members, ""); code != http.StatusForbidden || !strings.Contains(answer, orgmembers.InvitationEndedText) {
		t.Errorf("one day after: %d %s, want 403 with the sentence", code, answer)
	}
	invite()
	shows(`"invitation":{"state":"open"`)
	end(time.Now())
	if code, answer := p.ask(t, "new", http.MethodGet, members, ""); code != http.StatusOK {
		t.Errorf("on the last day: %d %s", code, answer)
	}
	if code, answer := p.ask(t, "owner", http.MethodGet, members, ""); code != http.StatusOK || strings.Contains(answer, `"invitation"`) {
		t.Errorf("after the acceptance: %d %s", code, answer)
	}
}

// TestServeTheTeamPage is no test: it is the service that the browser test
// core/console/playwright/team.spec.ts opens the page against; the head of that
// spec says how to start the two. It listens on TEAM_PAGE_LISTEN until POST /end.
// GET /record shows the people of the record.
func TestServeTheTeamPage(t *testing.T) {
	address := os.Getenv("TEAM_PAGE_LISTEN")
	if address == "" {
		t.Skip("TEAM_PAGE_LISTEN is not set: only the browser test starts this")
	}
	p := newTeamPage(t)
	ln, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", p.service)
	mux.HandleFunc("GET /record", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(p.record.names())
	})
	mux.HandleFunc("POST /end", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		go func() { _ = ln.Close() }()
	})
	fmt.Println("the service of the Team page listens")
	_ = (&http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}).Serve(ln)
}
