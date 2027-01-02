package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
)

// simGroupKC is a Keycloak that holds accounts and the members of one group.
type simGroupKC struct {
	mu         sync.Mutex
	users      map[string]string // e-mail -> id
	members    []string          // e-mails, in order
	created    []map[string]any
	writes     int
	raceOn     string // a create of this e-mail answers 409: a sign-in was first
	refuse     string // a request whose "METHOD path" starts with it answers 403
	pagesRead  int
	unverified map[string]bool // the addresses whose account has not proven them
	program    string          // the address of the account of the client "robot"
}

// user is the account with the address.
func (s *simGroupKC) user(email string) kcUser {
	u := kcUser{ID: s.users[email], Email: email, EmailVerified: !s.unverified[email]}
	if s.program != "" && email == s.program {
		u.Username = "service-account-robot"
	}
	return u
}

func (s *simGroupKC) emailOf(id string) string {
	for e, i := range s.users {
		if i == id {
			return e
		}
	}
	return ""
}

func (s *simGroupKC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.URL.Path == "/realms/sovereign/protocol/openid-connect/token" {
		answer(map[string]string{"access_token": "t"})
		return
	}
	if s.refuse != "" && strings.HasPrefix(r.Method+" "+r.URL.Path, s.refuse) {
		http.Error(w, "refused", http.StatusForbidden)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/admin/realms/sovereign")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && path == "/groups/g1/members":
		s.pagesRead++
		first, _ := strconv.Atoi(r.URL.Query().Get("first"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("max"))
		out := []kcUser{}
		for i := first; i < len(s.members) && i < first+limit; i++ {
			out = append(out, s.user(s.members[i]))
		}
		answer(out)
	case r.Method == http.MethodGet && path == "/users":
		out := []kcUser{}
		if email := r.URL.Query().Get("email"); s.users[email] != "" && r.URL.Query().Get("exact") == "true" {
			out = append(out, s.user(email))
		}
		answer(out)
	case r.Method == http.MethodGet && path == "/clients":
		answer([]map[string]any{{"id": "c1", "clientId": "robot", "serviceAccountsEnabled": true}})
	case r.Method == http.MethodGet && path == "/clients/c1/service-account-user":
		answer(s.user(s.program))
	case r.Method == http.MethodPost && path == "/users":
		s.writes++
		var u map[string]any
		_ = json.NewDecoder(r.Body).Decode(&u)
		email, _ := u["email"].(string)
		s.users[email] = "id-" + email
		if s.raceOn == email {
			http.Error(w, "exists", http.StatusConflict)
			return
		}
		s.created = append(s.created, u)
		w.WriteHeader(http.StatusCreated)
	case len(parts) == 4 && parts[0] == "users" && parts[2] == "groups" && parts[3] == "g1":
		s.writes++
		email := s.emailOf(parts[1])
		if r.Method == http.MethodPut {
			s.members = append(s.members, email)
		} else {
			s.members = slices.DeleteFunc(s.members, func(m string) bool { return m == email })
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
	}
}

func newSimGroupKC(t *testing.T, members ...string) (*simGroupKC, *LiveKeycloak) {
	t.Helper()
	s := &simGroupKC{users: map[string]string{}}
	for _, m := range members {
		s.users[m] = "id-" + m
		s.members = append(s.members, m)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, NewLiveKeycloak(srv.URL, "sovereign", "org-controller", "secret")
}

func TestEnsureGroupMembers_MakesTheGroupTheRoster(t *testing.T) {
	t.Parallel()
	s, kc := newSimGroupKC(t, "stays@acme.example", "left@acme.example")
	s.users["known@acme.example"] = "id-known@acme.example"

	roster := []string{" Stays@acme.example", "known@acme.example", "new@acme.example", "NEW@acme.example", ""}
	if err := kc.EnsureGroupMembers(context.Background(), "g1", roster); err != nil {
		t.Fatalf("EnsureGroupMembers: %v", err)
	}
	want := []string{"stays@acme.example", "known@acme.example", "new@acme.example"}
	if !slices.Equal(s.members, want) {
		t.Errorf("members = %v, want %v", s.members, want)
	}
	if len(s.created) != 1 {
		t.Fatalf("created %d accounts, want 1 (only the person without one)", len(s.created))
	}
	u := s.created[0]
	if u["username"] != "new@acme.example" || u["enabled"] != true || u["emailVerified"] != true {
		t.Errorf("created account = %v", u)
	}

	// Steady state: a second pass writes nothing.
	before := s.writes
	if err := kc.EnsureGroupMembers(context.Background(), "g1", roster); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if s.writes != before {
		t.Errorf("a second pass made %d writes, want 0", s.writes-before)
	}
}

func TestEnsureGroupMembers_ReadsEveryPage(t *testing.T) {
	t.Parallel()
	var people []string
	for i := range groupMembersPage + 3 {
		people = append(people, fmt.Sprintf("p%03d@acme.example", i))
	}
	s, kc := newSimGroupKC(t, people...)
	// Only the last one leaves: it is on the second page.
	if err := kc.EnsureGroupMembers(context.Background(), "g1", people[:len(people)-1]); err != nil {
		t.Fatalf("EnsureGroupMembers: %v", err)
	}
	if s.pagesRead != 2 || s.writes != 1 || len(s.members) != len(people)-1 {
		t.Errorf("pages read %d, writes %d, members %d; want 2, 1, %d", s.pagesRead, s.writes, len(s.members), len(people)-1)
	}
}

func TestEnsureGroupMembers_AccountCreatedByASignInMeanwhile(t *testing.T) {
	t.Parallel()
	s, kc := newSimGroupKC(t)
	s.raceOn = "new@acme.example"
	if err := kc.EnsureGroupMembers(context.Background(), "g1", []string{"new@acme.example"}); err != nil {
		t.Fatalf("EnsureGroupMembers: %v", err)
	}
	if !slices.Equal(s.members, []string{"new@acme.example"}) {
		t.Errorf("members = %v", s.members)
	}
}

// A person of the Sovereign may have written another person's address into the
// own account. Such an account is never taken for the owner's.
func TestEnsureGroupMembers_AnAddressNotProvenIsRefused(t *testing.T) {
	t.Parallel()
	s, kc := newSimGroupKC(t)
	s.users["owner@acme.example"] = "id-somebody-else"
	s.unverified = map[string]bool{"owner@acme.example": true}
	err := kc.EnsureGroupMembers(context.Background(), "g1", []string{"owner@acme.example"})
	if !errors.Is(err, errAddressNotProven) || !strings.Contains(err.Error(), "owner@acme.example") {
		t.Errorf("error = %v, want the refusal with the address", err)
	}
	if s.writes != 0 || len(s.members) != 0 {
		t.Errorf("writes %d, members %v; want none", s.writes, s.members)
	}
}

func TestEnsureGroupMembers_AMemberWithAnAddressNotProvenLeaves(t *testing.T) {
	t.Parallel()
	s, kc := newSimGroupKC(t, "owner@acme.example", "stays@acme.example")
	s.unverified = map[string]bool{"owner@acme.example": true}
	err := kc.EnsureGroupMembers(context.Background(), "g1", []string{"owner@acme.example", "stays@acme.example"})
	if !errors.Is(err, errAddressNotProven) {
		t.Errorf("error = %v, want the refusal", err)
	}
	if !slices.Equal(s.members, []string{"stays@acme.example"}) {
		t.Errorf("members = %v, want the account without a proven address gone", s.members)
	}
}

// The account of a program that carries an owner's address gets no owner's
// right, and loses one it has: a program is no person of the list.
func TestEnsureGroupMembers_AProgramIsNoOwner(t *testing.T) {
	t.Parallel()
	for name, members := range map[string][]string{"it is no member": nil, "it is a member already": {"owner@acme.example"}} {
		s, kc := newSimGroupKC(t, members...)
		s.users["owner@acme.example"] = "id-robot"
		s.program = "owner@acme.example"
		err := kc.EnsureGroupMembers(context.Background(), "g1", []string{"owner@acme.example", "other@acme.example"})
		if !errors.Is(err, errProgramsAddress) || !strings.Contains(err.Error(), "owner@acme.example") {
			t.Errorf("%s: error = %v, want the refusal with the address", name, err)
		}
		if !slices.Equal(s.members, []string{"other@acme.example"}) {
			t.Errorf("%s: members = %v, want the other owner alone", name, s.members)
		}
	}
	// Keycloak does not say whose account it is: a member stays.
	s, kc := newSimGroupKC(t, "owner@acme.example")
	s.program, s.refuse = "owner@acme.example", "GET /admin/realms/sovereign/clients"
	if err := kc.EnsureGroupMembers(context.Background(), "g1", []string{"owner@acme.example"}); err == nil || s.writes != 0 {
		t.Errorf("the client could not be read: error = %v, writes %d; want an error and no write", err, s.writes)
	}
}

// One account that is refused holds nobody else's: whoever left goes, whoever
// came is added, and every refusal is reported.
func TestEnsureGroupMembers_ARefusalHoldsNobodyElse(t *testing.T) {
	t.Parallel()
	s, kc := newSimGroupKC(t, "held@acme.example", "left@acme.example")
	s.users["owner@acme.example"] = "id-somebody-else"
	s.unverified = map[string]bool{"owner@acme.example": true}
	s.refuse = "DELETE /admin/realms/sovereign/users/id-held"
	err := kc.EnsureGroupMembers(context.Background(), "g1", []string{"owner@acme.example", "new@acme.example"})
	if !errors.Is(err, errAddressNotProven) || !strings.Contains(err.Error(), "owner@acme.example") ||
		!strings.Contains(err.Error(), "held@acme.example") {
		t.Errorf("error = %v, want both refusals with their addresses", err)
	}
	if want := []string{"held@acme.example", "new@acme.example"}; !slices.Equal(s.members, want) {
		t.Errorf("members = %v, want %v", s.members, want)
	}
}

func TestEnsureGroupMembers_EveryRefusalIsAnError(t *testing.T) {
	t.Parallel()
	for name, refuse := range map[string]string{
		"read members": "GET /admin/realms/sovereign/groups/",
		"find account": "GET /admin/realms/sovereign/users",
		"create":       "POST /admin/realms/sovereign/users",
		"add":          "PUT /admin/realms/sovereign/users/",
		"remove":       "DELETE /admin/realms/sovereign/users/",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, kc := newSimGroupKC(t, "left@acme.example")
			s.refuse = refuse
			err := kc.EnsureGroupMembers(context.Background(), "g1", []string{"new@acme.example"})
			if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
				t.Errorf("error = %v, want the refusal of Keycloak", err)
			}
		})
	}
	_, kc := newSimGroupKC(t)
	if err := kc.EnsureGroupMembers(context.Background(), " ", nil); err == nil {
		t.Error("an empty group id was accepted")
	}
}

func TestReconcile_OwnersAreTheMembersOfTheGroup(t *testing.T) {
	t.Parallel()
	r, _, kc := makeReconciler(t, sampleOrg())
	kc.groupID = "kc-acme"
	kc.groupPath = "/acme"
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if want := []string{"ceo@acme.com", "ops@acme.com"}; !slices.Equal(kc.members["kc-acme"], want) {
		t.Errorf("members of the group = %v, want the owners %v", kc.members["kc-acme"], want)
	}
}

func TestReconcile_GroupMembersRefused(t *testing.T) {
	t.Parallel()
	r, _, kc := makeReconciler(t, sampleOrg())
	kc.membersErr = errors.New("keycloak says no")
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}
	res, err := r.Reconcile(context.Background(), req)
	if err != nil || res.RequeueAfter == 0 {
		t.Errorf("reconcile = %+v, %v; want another try", res, err)
	}
	ready := getAcme(t, r).Status.Conditions[0]
	if ready.Type != "Ready" || ready.Status != "False" || ready.Reason != "KeycloakGroupMembersFailed" || ready.Message != "keycloak says no" {
		t.Errorf("condition = %+v, want Ready=False with the refusal", ready)
	}
}

// TestGroupMembers_AllOrAnError: the Git server's members are made equal to
// this list, so a part of it would shut the rest out.
func TestGroupMembers_AllOrAnError(t *testing.T) {
	t.Parallel()
	var people []string
	for i := range groupMembersPage + 1 {
		people = append(people, fmt.Sprintf("p%03d@acme.example", i))
	}
	last := people[len(people)-1]
	s, kc := newSimGroupKC(t, people...)
	s.unverified = map[string]bool{}
	for _, p := range people[:len(people)-1] {
		s.unverified[p] = true
	}

	got, err := kc.GroupMembers(context.Background(), "g1")
	if err != nil || len(got) != len(people) {
		t.Fatalf("read %d members, %v; want %d", len(got), err, len(people))
	}
	if want := (GroupMember{ID: "id-" + last, Email: last, EmailVerified: true}); got[len(got)-1] != want || got[0].EmailVerified {
		t.Errorf("first = %+v, last = %+v, want last %+v and only it verified", got[0], got[len(got)-1], want)
	}

	if got, err := kc.GroupMembers(context.Background(), " "); err == nil || got != nil {
		t.Errorf("no group id: %v, %v; want an error", got, err)
	}
	s.refuse = "GET /admin/realms/sovereign/groups"
	if got, err := kc.GroupMembers(context.Background(), "g1"); err == nil || got != nil {
		t.Errorf("a refused read: %v, %v; want an error and no list", got, err)
	}
}
