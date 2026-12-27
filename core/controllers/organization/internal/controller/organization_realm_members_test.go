package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// simAccount is one account of simRealm.
type simAccount struct {
	email    string
	unproven bool
	mark     string
	groups   []string
}

// simRealm is the realm "bank" of a Keycloak, as far as its accounts go.
type simRealm struct {
	mu         sync.Mutex
	accounts   map[string]*simAccount // by id
	attributes map[string]string      // the realm's own
	refuse     string                 // "METHOD path" answered with 403
	wrote      []string
	created    int
}

func (s *simRealm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/admin/realms/bank")
	if r.Method != http.MethodGet {
		s.wrote = append(s.wrote, r.Method+" "+path)
	}
	if s.refuse == r.Method+" "+path {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var in struct {
		Email      string         `json:"email"`
		Groups     []string       `json:"groups"`
		Attributes map[string]any `json:"attributes"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	mark := ""
	if v, ok := in.Attributes[organizationAttribute].([]any); ok && len(v) == 1 {
		mark = fmt.Sprint(v[0])
	}
	part := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "" && r.Method == http.MethodPut:
		s.attributes = map[string]string{}
		for k, v := range in.Attributes {
			s.attributes[k] = fmt.Sprint(v)
		}
	case path == "/users" && r.Method == http.MethodPost:
		s.created++
		s.accounts[fmt.Sprintf("created-%d", s.created)] = &simAccount{email: in.Email, mark: mark}
		w.WriteHeader(http.StatusCreated)
	case path == "/users":
		q := r.URL.Query()
		s.list(w, func(a *simAccount) bool {
			if q.Has("email") {
				return a.email == q.Get("email")
			}
			return q.Get("q") == organizationAttribute+":"+a.mark
		})
	case part[0] == "groups" && len(part) == 3:
		s.list(w, func(a *simAccount) bool { return slices.Contains(a.groups, part[1]) })
	case part[0] != "users" || len(part) < 2 || s.accounts[part[1]] == nil:
		w.WriteHeader(http.StatusNotFound)
	case len(part) == 4 && r.Method == http.MethodPut:
		a := s.accounts[part[1]]
		if !slices.Contains(a.groups, part[3]) {
			a.groups = append(a.groups, part[3])
		}
	case len(part) == 4:
		a := s.accounts[part[1]]
		a.groups = slices.DeleteFunc(a.groups, func(g string) bool { return g == part[3] })
	case r.Method == http.MethodDelete:
		delete(s.accounts, part[1])
	case r.Method == http.MethodPut:
		s.accounts[part[1]].mark = mark
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"id": part[1], "email": s.accounts[part[1]].email})
	}
}

func (s *simRealm) list(w http.ResponseWriter, match func(*simAccount) bool) {
	out := []kcUser{}
	for _, id := range slices.Sorted(maps.Keys(s.accounts)) {
		if a := s.accounts[id]; match(a) {
			u := kcUser{ID: id, Email: a.email, EmailVerified: !a.unproven}
			if a.mark != "" {
				u.Attributes = map[string][]string{organizationAttribute: {a.mark}}
			}
			out = append(out, u)
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

// holds compares the accounts by address: the groups of each, and whether it
// is marked as a member's.
func (s *simRealm) holds(t *testing.T, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	for _, a := range s.accounts {
		got[a.email] = strings.Join(a.groups, "+")
		if a.mark == "bank" {
			got[a.email] += " marked"
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the realm holds %v, want %v", got, want)
	}
}

// pass keeps the realm's accounts to the roster once and returns the refusals.
func (s *simRealm) pass(t *testing.T, marked bool, roster ...RealmMember) error {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	p := &realmPass{
		LiveOrganizationRealms: &LiveOrganizationRealms{master: NewLiveKeycloak(srv.URL, "master", "it", "it")},
		base:                   "bank", masterTok: "t", marked: marked,
		realmAttributes: map[string]any{"kept": "yes"},
		groupIDs:        map[string]string{realmGroupAdmins: "admins", realmGroupOps: "ops", realmGroupViewers: "viewers"},
		want:            OrganizationRealm{Slug: "bank", Members: roster},
	}
	if err := p.members(context.Background()); err != nil {
		t.Fatalf("members: %v", err)
	}
	return errors.Join(p.refused...)
}

// The customers of an Organization's applications sign in through its realm.
// They are not on the roster: none is removed and none gets a member's group.
func TestTheCustomersInARealmAreLeftAlone(t *testing.T) {
	s := &simRealm{accounts: map[string]*simAccount{
		"m1": {email: "owner@bank.example", mark: "bank", groups: []string{"admins"}},
		"m2": {email: "left@bank.example", mark: "bank", groups: []string{"ops"}},
		"m3": {email: "cut-off@bank.example", mark: "bank"},
		"m4": {email: "unproven@bank.example", mark: "bank", unproven: true, groups: []string{"ops"}},
		"c1": {email: "customer@mail.example"},
		"c2": {email: "unproven@mail.example", unproven: true},
		"c3": {email: "promoted@mail.example", groups: []string{"admins"}},
		"c4": {email: "partner@mail.example", mark: "somebody-else"},
	}}
	if err := s.pass(t, true, RealmMember{Email: "Owner@bank.example ", Group: realmGroupAdmins}); err != nil {
		t.Errorf("refused: %v", err)
	}
	s.holds(t, map[string]string{
		"owner@bank.example": "admins marked", "customer@mail.example": "", "unproven@mail.example": "",
		"promoted@mail.example": "", "partner@mail.example": "",
	})
	s.wrote = nil
	if err := s.pass(t, true, RealmMember{Email: "owner@bank.example", Group: realmGroupAdmins}); err != nil || len(s.wrote) > 0 {
		t.Errorf("a settled realm: refused %v, written %v", err, s.wrote)
	}
}

// A realm holds one account per address. A customer who has an owner's keeps
// the account and gets no right by it, and the other owners are served.
func TestACustomersAccountNeverBecomesAMembers(t *testing.T) {
	s := &simRealm{accounts: map[string]*simAccount{"c1": {email: "a-owner@bank.example"}}}
	err := s.pass(t, true,
		RealmMember{Email: "a-owner@bank.example", Group: realmGroupAdmins},
		RealmMember{Email: "b-owner@bank.example", Group: realmGroupOps})
	if !errors.Is(err, errAddressTaken) || !strings.Contains(err.Error(), "a-owner@bank.example") {
		t.Errorf("refused = %v, want the taken address named", err)
	}
	s.holds(t, map[string]string{"a-owner@bank.example": "", "b-owner@bank.example": "ops marked"})
}

// A realm without the mark was made before accounts were marked. Its member
// groups say which accounts were made for members, until each was judged once.
func TestARealmFromBeforeTheMark(t *testing.T) {
	s := &simRealm{accounts: map[string]*simAccount{
		"m1": {email: "owner@bank.example", groups: []string{"admins"}},
		"m2": {email: "left@bank.example", groups: []string{"ops"}},
		"c1": {email: "customer@mail.example"},
	}}
	owner := RealmMember{Email: "owner@bank.example", Group: realmGroupAdmins}

	s.refuse = "DELETE /users/m2"
	if err := s.pass(t, false, owner); err == nil {
		t.Error("the refused removal is not reported")
	}
	if s.attributes != nil {
		t.Errorf("the realm was marked %v while the account of a person who left still stands", s.attributes)
	}

	s.refuse = ""
	if err := s.pass(t, false, owner); err != nil {
		t.Errorf("refused: %v", err)
	}
	s.holds(t, map[string]string{"owner@bank.example": "admins marked", "customer@mail.example": ""})
	if want := map[string]string{"kept": "yes", organizationAttribute: "bank"}; !reflect.DeepEqual(s.attributes, want) {
		t.Errorf("the realm's attributes are %v, want %v", s.attributes, want)
	}
}

// What is refused to one account holds nobody else's.
func TestARefusedRemovalInARealmHoldsNobodyElse(t *testing.T) {
	s := &simRealm{refuse: "DELETE /users/a", accounts: map[string]*simAccount{
		"a": {email: "a@bank.example", mark: "bank", groups: []string{"ops"}},
		"b": {email: "b@bank.example", mark: "bank", groups: []string{"ops"}},
		"c": {email: "c@bank.example", mark: "bank", groups: []string{"viewers"}},
		"d": {email: "d@bank.example", mark: "bank", groups: []string{"ops"}},
	}}
	err := s.pass(t, true,
		RealmMember{Email: "c@bank.example", Group: realmGroupOps},
		RealmMember{Email: "d@bank.example", Group: realmGroupOps, Held: true},
		RealmMember{Email: "held@bank.example", Group: realmGroupOps, Held: true},
		RealmMember{Email: "new@bank.example", Group: realmGroupViewers})
	var one *accountError
	if !errors.As(err, &one) || one.Email != "a@bank.example" || strings.Contains(err.Error(), "\n") {
		t.Errorf("refused = %v, want the one removal", err)
	}
	s.holds(t, map[string]string{
		"a@bank.example": "ops marked", "c@bank.example": "ops marked", "d@bank.example": "ops marked",
		"new@bank.example": "viewers marked",
	})
}

func TestRosterAfter(t *testing.T) {
	a := RealmMember{Email: "a@acme.example", Group: realmGroupAdmins}
	b := RealmMember{Email: "b@acme.example", Group: realmGroupOps}
	held := func(m RealmMember) RealmMember { m.Held = true; return m }
	unproven := &accountError{Email: a.Email, Err: errAddressNotProven}
	refused := &accountError{Email: b.Email, Err: errors.New("HTTP 403")}
	nobody := errors.New("no answer")
	for name, tc := range map[string]struct {
		err  error
		want []RealmMember
	}{
		"no refusal":                 {nil, []RealmMember{a, b}},
		"nobody was looked at":       {nobody, []RealmMember{held(a), held(b)}},
		"an address not proven":      {unproven, []RealmMember{b}},
		"another refusal":            {refused, []RealmMember{a, held(b)}},
		"both":                       {errors.Join(unproven, refused), []RealmMember{held(b)}},
		"one refused, then a break":  {errors.Join(unproven, nobody), []RealmMember{held(b)}},
		"one refusal, still a joint": {errors.Join(unproven), []RealmMember{b}},
	} {
		if got := rosterAfter([]RealmMember{a, b}, tc.err); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

// recordingRealms notes each roster it is asked to keep a realm to.
type recordingRealms struct {
	OrganizationRealms
	rosters [][]RealmMember
}

func (c *recordingRealms) EnsureRealm(_ context.Context, w OrganizationRealm) (string, error) {
	c.rosters = append(c.rosters, w.Members)
	return w.Slug, nil
}

// While one owner is refused the realm is still kept to the roster, so whoever
// left loses the account there. The Organization is not ready and is retried.
func TestReconcile_ARefusedOwnerDoesNotHoldTheRealm(t *testing.T) {
	r, _, kc := makeReconciler(t, sampleOrg())
	c := &recordingRealms{}
	r.PerOrgRealmEnabled, r.Realms = true, c
	kc.membersErr = errors.Join(&accountError{Email: "ceo@acme.com", Err: errAddressNotProven})
	var res ctrl.Result
	for range 4 {
		res = reconcileOnce(t, r)
	}
	want := []RealmMember{{Email: "ops@acme.com", Group: realmGroupAdmins}}
	if len(c.rosters) == 0 || !reflect.DeepEqual(c.rosters[len(c.rosters)-1], want) {
		t.Errorf("the realm was kept to %+v, want %+v", c.rosters, want)
	}
	conditions := getAcme(t, r).Status.Conditions
	if !slices.ContainsFunc(conditions, func(c orgapi.Condition) bool {
		return c.Type == "Ready" && c.Status == "False" && c.Reason == "KeycloakGroupMembersFailed" &&
			strings.Contains(c.Message, "ceo@acme.com")
	}) {
		t.Errorf("conditions = %+v, want Ready=False naming the refused owner", conditions)
	}
	if res.RequeueAfter == 0 {
		t.Error("the refused owner is not tried again")
	}
}

// An Organization that carries the name of one of the platform's own realms
// says so on its status and can be deleted. That realm is never called.
func TestReconcile_AnOrganizationWithARealmsNameCanBeDeleted(t *testing.T) {
	for _, slug := range []string{"sovereign", "master"} {
		org := sampleOrg()
		org.Name, org.Spec.Slug = slug, slug
		r, _, _ := makeReconciler(t, org)
		kc, realms := refusingRealms(t, nil, &registrarBook{})
		r.PerOrgRealmEnabled, r.Realms = true, realms
		ctx, key := context.Background(), client.ObjectKey{Name: slug}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: slug}}
		for range 4 {
			_, _ = r.Reconcile(ctx, req)
		}
		var got orgapi.Organization
		if err := r.Get(ctx, key, &got); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(got.Status.Conditions, func(c orgapi.Condition) bool {
			return c.Type == "Ready" && c.Status == "False" && strings.Contains(c.Message, errReservedRealm.Error())
		}) {
			t.Errorf("%s: conditions = %+v, want Ready=False with the plain reason", slug, got.Status.Conditions)
		}
		if err := r.Delete(ctx, &got); err != nil {
			t.Fatal(err)
		}
		for range 10 {
			_, _ = r.Reconcile(ctx, req)
		}
		got = orgapi.Organization{}
		if err := r.Get(ctx, key, &got); err == nil {
			t.Errorf("%s: still there after 10 passes, finalizers %v, conditions %+v", slug, got.Finalizers, got.Status.Conditions)
		}
		if len(kc.seen) > 0 {
			t.Errorf("%s: the platform's realm was called: %v", slug, kc.seen)
		}
	}
}
