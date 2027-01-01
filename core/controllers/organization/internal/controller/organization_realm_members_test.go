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
	off      bool
	mark     string
	waits    string // the mark of an account that was switched off
	aside    string // the mark of one that waits for its person's new address
	before   string // and was switched off before that
	groups   []string
	links    []string // identity providers
	person   string   // whom the link to the Sovereign's realm names
	name     string   // the user name, where it matters
	offline  []string // offline sessions, all of the client "app"
}

// simRealm is the realm "bank" of a Keycloak, as far as its accounts go.
type simRealm struct {
	mu         sync.Mutex
	accounts   map[string]*simAccount // by id
	people     map[string]string      // the Sovereign's realm: ids by address
	doubted    string                 // the address there that nobody proved
	programs   map[string]string      // ids of accounts by the client they belong to
	attributes map[string]string      // the realm's own
	refuse     string                 // "METHOD path" answered with 403
	wrote      []string
	created    int
}

func (s *simRealm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.URL.Path == "/admin/realms/sovereign/users" && r.Method == http.MethodGet {
		out, email := []kcUser{}, r.URL.Query().Get("email")
		if id := s.people[email]; id != "" {
			out = append(out, kcUser{ID: id, Email: email, EmailVerified: email != s.doubted, Enabled: true})
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	if id, one := strings.CutPrefix(r.URL.Path, "/admin/realms/sovereign/users/"); one {
		for email, person := range s.people {
			if s.refuse == "GET person "+id {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if person == id {
				_ = json.NewEncoder(w).Encode(kcUser{ID: id, Email: email, EmailVerified: email != s.doubted, Enabled: true})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/admin/realms/bank")
	if r.Method != http.MethodGet {
		s.wrote = append(s.wrote, r.Method+" "+path)
	}
	if s.refuse == r.Method+" "+path {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var in struct {
		Username   string         `json:"username"`
		Email      string         `json:"email"`
		Enabled    *bool          `json:"enabled"`
		Groups     []string       `json:"groups"`
		Attributes map[string]any `json:"attributes"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	one := func(name string) string {
		if v, ok := in.Attributes[name].([]any); ok && len(v) == 1 {
			return fmt.Sprint(v[0])
		}
		return ""
	}
	mark := one(organizationAttribute)
	part := strings.Split(strings.Trim(path, "/"), "/")
	// Keycloak refuses an address or a user name that another account has as
	// either of the two.
	if r.Method == http.MethodPost && path == "/users" || r.Method == http.MethodPut && part[0] == "users" && len(part) == 2 {
		for id, a := range s.accounts {
			for _, has := range []string{a.name, a.email} {
				if id != part[len(part)-1] && has != "" && (strings.EqualFold(has, in.Username) || strings.EqualFold(has, in.Email)) {
					w.WriteHeader(http.StatusConflict)
					return
				}
			}
		}
	}
	switch {
	case path == "" && r.Method == http.MethodPut:
		s.attributes = map[string]string{}
		for k, v := range in.Attributes {
			s.attributes[k] = fmt.Sprint(v)
		}
	case path == "/users" && r.Method == http.MethodPost:
		s.created++
		s.accounts[fmt.Sprintf("created-%d", s.created)] = &simAccount{name: in.Username, email: in.Email, mark: mark}
		w.WriteHeader(http.StatusCreated)
	case path == "/users":
		q := r.URL.Query()
		s.list(w, func(a *simAccount) bool {
			if q.Has("email") {
				return a.email == q.Get("email")
			}
			if q.Has("username") {
				return strings.EqualFold(a.name, q.Get("username"))
			}
			if q.Has("idpUserId") {
				return slices.Contains(a.links, q.Get("idpAlias")) && a.person == q.Get("idpUserId")
			}
			return q.Get("q") == organizationAttribute+":"+a.mark || q.Get("q") == switchedOffAttribute+":"+a.waits || q.Get("q") == setAsideAttribute+":"+a.aside
		})
	case path == "/clients":
		out := []map[string]any{}
		for _, id := range slices.Sorted(maps.Keys(s.programs)) {
			if strings.Contains(strings.ToLower(id), r.URL.Query().Get("clientId")) {
				out = append(out, map[string]any{"id": "of-" + id, "clientId": id, "serviceAccountsEnabled": s.programs[id] != ""})
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case part[0] == "clients" && len(part) == 3 && part[2] == "service-account-user":
		_ = json.NewEncoder(w).Encode(s.user(s.programs[strings.TrimPrefix(part[1], "of-")]))
	case path == "/users/count":
		_ = json.NewEncoder(w).Encode(len(s.accounts))
	case part[0] == "groups" && len(part) == 3:
		s.list(w, func(a *simAccount) bool { return slices.Contains(a.groups, part[1]) })
	case part[0] == "sessions" && r.URL.Query().Get("isOffline") == "true":
		for _, a := range s.accounts {
			a.offline = slices.DeleteFunc(a.offline, func(id string) bool { return id == part[1] })
		}
	case part[0] != "users" || len(part) < 2 || s.accounts[part[1]] == nil:
		w.WriteHeader(http.StatusNotFound)
	case len(part) > 2 && part[2] != "groups":
		s.signIns(w, r.Method, s.accounts[part[1]], part[2:])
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
		// Keycloak takes the representation for the whole account, but one
		// that does not say whether it is on leaves that as it is.
		a := s.accounts[part[1]]
		a.name, a.email, a.mark, a.waits, a.aside, a.before = in.Username, in.Email, mark, one(switchedOffAttribute), one(setAsideAttribute), one(offBeforeAttribute)
		if in.Enabled != nil {
			a.off = !*in.Enabled
		}
	default:
		_ = json.NewEncoder(w).Encode(s.user(part[1]))
	}
}

// signIns answers what Keycloak keeps of an account's sign-ins.
func (s *simRealm) signIns(w http.ResponseWriter, method string, a *simAccount, part []string) {
	out := []map[string]any{}
	switch what := strings.Join(part, "/"); {
	case what == "federated-identity":
		for _, alias := range a.links {
			link := map[string]any{"identityProvider": alias, "userId": "elsewhere"}
			if alias == brokerAlias {
				link["userId"] = a.person
			}
			out = append(out, link)
		}
	case part[0] == "federated-identity" && method == http.MethodDelete:
		a.links = slices.DeleteFunc(a.links, func(alias string) bool { return alias == part[1] })
	case what == "consents":
		out = append(out, map[string]any{"clientId": "consented"})
		if len(a.offline) > 0 {
			out = append(out, map[string]any{"clientId": "app", "additionalGrants": []map[string]any{{"client": "app-id", "key": "Offline Token"}}})
		}
	case what == "offline-sessions/app-id":
		for _, id := range a.offline {
			out = append(out, map[string]any{"id": id})
		}
	case what == "logout" && method == http.MethodPost:
	default:
		w.WriteHeader(http.StatusNotFound)
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (s *simRealm) user(id string) kcUser {
	a := s.accounts[id]
	u := kcUser{ID: id, Username: a.name, Email: a.email, EmailVerified: !a.unproven, Enabled: !a.off}
	for name, value := range map[string]string{organizationAttribute: a.mark, switchedOffAttribute: a.waits, setAsideAttribute: a.aside, offBeforeAttribute: a.before} {
		if value != "" {
			if u.Attributes == nil {
				u.Attributes = map[string][]string{}
			}
			u.Attributes[name] = []string{value}
		}
	}
	return u
}

func (s *simRealm) list(w http.ResponseWriter, match func(*simAccount) bool) {
	out := []kcUser{}
	for _, id := range slices.Sorted(maps.Keys(s.accounts)) {
		if match(s.accounts[id]) {
			out = append(out, s.user(id))
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

// holds compares the accounts by address: the groups of each, and whether it
// is marked as a member's or switched off.
func (s *simRealm) holds(t *testing.T, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	for _, a := range s.accounts {
		got[a.email] = strings.Join(a.groups, "+")
		if a.mark == "bank" {
			got[a.email] += " marked"
		}
		if a.off {
			got[a.email] += " off"
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the realm holds %v, want %v", got, want)
	}
}

// pass keeps the realm's accounts to the roster once and returns the refusals.
func (s *simRealm) pass(t *testing.T, marked bool, roster ...RealmMember) error {
	t.Helper()
	refused, _ := s.passAll(t, marked, roster...)
	return refused
}

// passAll is pass, and what waits for a person too.
func (s *simRealm) passAll(t *testing.T, marked bool, roster ...RealmMember) (refused, waiting error) {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	p := &realmPass{
		LiveOrganizationRealms: &LiveOrganizationRealms{
			master: NewLiveKeycloak(srv.URL, "master", "it", "it"), sovereign: NewLiveKeycloak(srv.URL, "sovereign", "it", "it"),
		},
		base: "bank", masterTok: "t", sovereignTok: "s", marked: marked,
		realmAttributes: map[string]any{"kept": "yes"},
		groupIDs:        map[string]string{realmGroupAdmins: "admins", realmGroupOps: "ops", realmGroupViewers: "viewers"},
		want:            OrganizationRealm{Slug: "bank", Members: roster},
	}
	if err := p.members(context.Background()); err != nil {
		t.Fatalf("members: %v", err)
	}
	if err := p.switchedOff(context.Background()); err != nil {
		t.Fatalf("switched-off accounts: %v", err)
	}
	return errors.Join(p.refused...), errors.Join(p.waiting...)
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

// A realm holds one account per address. A customer's account with an owner's
// address is switched off, whoever marked it, and gets no right; the other
// owners are served. Its link to the Sovereign's realm and its sessions go with
// it, also when somebody else switched it off; a link to another realm stays.
// The Organization switches it on again once it has another address, not before.
func TestACustomersAccountNeverBecomesAMembers(t *testing.T) {
	s := &simRealm{accounts: map[string]*simAccount{
		"c1": {email: "a-owner@bank.example", mark: "somebody-else"}, "c2": {email: "customer@mail.example"},
	}}
	roster := []RealmMember{
		{Email: "a-owner@bank.example", Group: realmGroupAdmins}, {Email: "b-owner@bank.example", Group: realmGroupOps},
	}
	held := map[string]string{"a-owner@bank.example": " off", "b-owner@bank.example": "ops marked", "customer@mail.example": ""}
	refused := func() {
		t.Helper()
		s.wrote = nil
		err := s.pass(t, true, roster...)
		if !errors.Is(err, errAddressTaken) || !strings.Contains(err.Error(), "a-owner@bank.example") {
			t.Errorf("refused = %v, want the taken address named", err)
		}
		s.holds(t, held)
	}
	refused()
	c1 := s.accounts["c1"]
	parted := []string{"DELETE /users/c1/federated-identity/" + brokerAlias, "POST /users/c1/logout", "DELETE /sessions/one", "DELETE /sessions/two"}
	for _, off := range []bool{false, true} {
		want := parted
		if !off {
			want = append([]string{"PUT /users/c1"}, parted...)
		}
		c1.off, c1.links, c1.person, c1.offline = off, []string{"elsewhere", brokerAlias}, "p1", []string{"one", "two"}
		refused()
		if !slices.Equal(s.wrote, want) || !slices.Equal(c1.links, []string{"elsewhere"}) || c1.mark != "somebody-else" {
			t.Errorf("an account that was off = %v: %+v, written %v, want %v", off, c1, s.wrote, want)
		}
	}
	refused()
	if !slices.Equal(s.wrote, []string{"POST /users/c1/logout"}) {
		t.Errorf("an account that is off and parted: written %v", s.wrote)
	}

	s.accounts["c1"].off, s.accounts["c1"].email = false, "renamed@mail.example"
	if err := s.pass(t, true, roster...); err != nil {
		t.Errorf("refused: %v", err)
	}
	s.holds(t, map[string]string{
		"a-owner@bank.example": "admins marked", "b-owner@bank.example": "ops marked",
		"renamed@mail.example": "", "customer@mail.example": "",
	})
}

// A program's account with an owner's address is left as it is, in a realm with
// the mark and in one without: the program goes on, the owner is refused by name
// and the other owners are served. A person whose user name only looks like a
// program's is a customer like any other.
func TestAProgramsAccountIsNeverSwitchedOff(t *testing.T) {
	const owner, other = "owner@bank.example", "other@bank.example"
	roster := []RealmMember{{Email: owner, Group: realmGroupAdmins}, {Email: other, Group: realmGroupOps}}
	for _, marked := range []bool{true, false} {
		s := &simRealm{
			programs: map[string]string{"Robot": "r", "robot-two": "r2", "other-robot": ""},
			accounts: map[string]*simAccount{
				"r": {email: owner, name: "service-account-robot", offline: []string{"one"}}, "r2": {name: "service-account-robot-two"},
			},
		}
		for range 2 {
			s.wrote = nil
			err := s.pass(t, marked, roster...)
			if !errors.Is(err, errProgramsAddress) || !strings.Contains(err.Error(), owner) || strings.Contains(err.Error(), other) {
				t.Errorf("marked %v: refused = %v, want the program's address alone", marked, err)
			}
			for _, call := range s.wrote {
				if strings.Contains(call, "/users/r") {
					t.Errorf("marked %v: the program's account was written: %s", marked, call)
				}
			}
		}
		if r := s.accounts["r"]; r.off || len(r.offline) != 1 || len(r.groups) > 0 {
			t.Errorf("marked %v: the program's account is %+v", marked, r)
		}
	}

	for name, answer := range map[string]string{"a client of that name without an account": "", "its account is another": "elsewhere"} {
		s := &simRealm{programs: map[string]string{"robot": answer}, accounts: map[string]*simAccount{
			"c": {email: owner, name: "service-account-robot"}, "elsewhere": {email: "robot@mail.example"},
		}}
		if err := s.pass(t, true, roster...); !errors.Is(err, errAddressTaken) || !s.accounts["c"].off {
			t.Errorf("%s: refused = %v, the customer's account %+v; want it off", name, err, s.accounts["c"])
		}
	}

	// Keycloak does not say whose account it is: nothing is changed.
	s := &simRealm{refuse: "GET /clients", programs: map[string]string{"robot": "r"}, accounts: map[string]*simAccount{"r": {email: owner, name: "service-account-robot"}}}
	if err := s.pass(t, true, roster[:1]...); err == nil || s.accounts["r"].off || len(s.wrote) > 0 {
		t.Errorf("the client could not be read: refused = %v, written %v", err, s.wrote)
	}
}

// An owner was entered with the address of a customer's account and taken out
// again. The account says by its mark who switched it off; the Organization says
// that one waits, without its address, until it is on again. One that was off
// already has no mark and is neither named nor changed.
func TestAnAccountSwitchedOffHereIsNamedUntilItIsOn(t *testing.T) {
	const wrong, off = "wrong@mail.example", "blocked@mail.example"
	s := &simRealm{accounts: map[string]*simAccount{
		"c": {email: wrong, mark: "somebody-else"}, "b": {email: off, off: true}, "x": {email: "x@mail.example", off: true, waits: "another"},
	}}
	owner := RealmMember{Email: "owner@bank.example", Group: realmGroupAdmins}
	refused, waiting := s.passAll(t, true, owner, RealmMember{Email: wrong, Group: realmGroupOps}, RealmMember{Email: off, Group: realmGroupOps})
	if !errors.Is(refused, errAddressTaken) || waiting != nil {
		t.Errorf("while the owner stands there: refused %v, waiting %v; want the refusal alone", refused, waiting)
	}
	c, b := s.accounts["c"], s.accounts["b"]
	if !c.off || c.waits != "bank" || c.mark != "somebody-else" || !b.off || b.waits != "" {
		t.Fatalf("switched off here: %+v; off before: %+v", c, b)
	}
	held := RealmMember{Email: wrong, Group: realmGroupOps, Held: true}
	for name, roster := range map[string][]RealmMember{"out of the list": {owner}, "nobody judged the owner": {owner, held}} {
		for range 2 {
			s.wrote = nil
			refused, waiting = s.passAll(t, true, roster...)
			if refused != nil || waiting == nil || !strings.HasPrefix(waiting.Error(), "1 of ") || strings.Contains(waiting.Error(), "@") {
				t.Errorf("%s: refused %v, waiting %v; want one account and no address", name, refused, waiting)
			}
			if len(s.wrote) > 0 || !c.off || c.waits != "bank" {
				t.Errorf("%s: written %v, the account %+v", name, s.wrote, c)
			}
		}
	}

	c.off = false
	if refused, waiting = s.passAll(t, true, owner); refused != nil || waiting != nil || c.off || c.waits != "" || c.mark != "somebody-else" || c.email != wrong {
		t.Errorf("on again: refused %v, waiting %v, the account %+v", refused, waiting, c)
	}
	s.wrote = nil
	if refused, waiting = s.passAll(t, true, owner); refused != nil || waiting != nil || len(s.wrote) > 0 {
		t.Errorf("settled: refused %v, waiting %v, written %v", refused, waiting, s.wrote)
	}
	// Somebody else switches it off: that is not this controller's.
	c.off = true
	if _, waiting = s.passAll(t, true, owner); waiting != nil {
		t.Errorf("switched off by somebody else: waiting %v", waiting)
	}

	// The mark that cannot be taken off is said, and holds nobody.
	c.off, c.waits, s.refuse = false, "bank", "PUT /users/c"
	if refused, waiting = s.passAll(t, true, owner); refused != nil || waiting == nil || c.off {
		t.Errorf("the mark cannot be taken off: refused %v, waiting %v", refused, waiting)
	}
}

// The refusal says what became of the account: one that could not be switched
// off is on still, one that could not be parted from the sign-ins is off.
func TestAHeldAddressSaysWhatIsLeftToDo(t *testing.T) {
	const on, linked, done = "on still", "its link to the Sovereign's sign-in or its sessions are there still", "switches it on again"
	for refuse, want := range map[string]struct{ says, holds string }{
		"":              {done, " off"},
		"PUT /users/c1": {on, ""},
		"DELETE /users/c1/federated-identity/" + brokerAlias: {linked, " off"},
		"POST /users/c1/logout":                              {linked, " off"},
		"GET /users/c1/consents":                             {linked, " off"},
		"DELETE /sessions/one":                               {linked, " off"},
	} {
		s := &simRealm{refuse: refuse, accounts: map[string]*simAccount{
			"c1": {email: "owner@bank.example", links: []string{brokerAlias}, person: "p1", offline: []string{"one"}},
		}}
		err := s.pass(t, true, RealmMember{Email: "owner@bank.example", Group: realmGroupAdmins})
		if !errors.Is(err, errAddressTaken) {
			t.Fatalf("refused %q: %v, want the taken address", refuse, err)
		}
		for _, sentence := range []string{on, linked, done} {
			if strings.Contains(err.Error(), sentence) != (sentence == want.says) {
				t.Errorf("refused %q: %v, want only %q", refuse, err, want.says)
			}
		}
		if strings.Contains(err.Error(), "\n") {
			t.Errorf("refused %q: more than one line: %v", refuse, err)
		}
		s.holds(t, map[string]string{"owner@bank.example": want.holds})
	}
}

// After the first sign-in Keycloak goes by the link and not by the address. The
// link of an owner's identity stands on the owner's own account or nowhere, and
// that account is linked to nobody else, whichever side's address has moved.
func TestALinkFollowsTheAddress(t *testing.T) {
	const owner, second = "owner@bank.example", "second@bank.example"
	roster := []RealmMember{{Email: owner, Group: realmGroupAdmins}, {Email: second, Group: realmGroupOps}}
	broker := func() []string { return []string{brokerAlias} }
	member := func(email, group, person string) *simAccount {
		a := &simAccount{email: email, mark: "bank", groups: []string{group}, person: person, offline: []string{"of-" + email}}
		if person != "" {
			a.links = broker()
		}
		return a
	}
	customer := func(person string) *simAccount {
		return &simAccount{email: "customer@mail.example", links: append(broker(), "elsewhere"), person: person, offline: []string{"one"}}
	}
	for name, tc := range map[string]struct {
		accounts map[string]*simAccount
		held     bool
		doubted  string
		parted   []string // the accounts that lose the link and the sessions
	}{
		"each has the own":                      {accounts: map[string]*simAccount{"a": member(owner, "admins", "p1"), "b": member(second, "ops", "p2")}},
		"nobody signed in yet":                  {accounts: map[string]*simAccount{"a": member(owner, "admins", ""), "b": member(second, "ops", "")}},
		"a customer's account has the owner's":  {accounts: map[string]*simAccount{"c": customer("p1"), "b": member(second, "ops", "p2")}, parted: []string{"c"}},
		"beside the owner's own account":        {accounts: map[string]*simAccount{"c": customer("p1"), "a": member(owner, "admins", ""), "b": member(second, "ops", "")}, parted: []string{"c"}},
		"a customer who is no owner":            {accounts: map[string]*simAccount{"c": customer("p9"), "a": member(owner, "admins", "p1"), "b": member(second, "ops", "")}},
		"the address went to another person":    {accounts: map[string]*simAccount{"a": member(owner, "admins", "p9"), "b": member(second, "ops", "p2")}, parted: []string{"a"}},
		"the Sovereign has not answered for it": {accounts: map[string]*simAccount{"c": customer("p1"), "a": member(owner, "admins", "p9"), "b": member(second, "ops", "")}, held: true},
		"nobody proved the address there":       {accounts: map[string]*simAccount{"c": customer("p1"), "a": member(owner, "admins", "p9"), "b": member(second, "ops", "")}, doubted: owner},
	} {
		t.Run(name, func(t *testing.T) {
			s := &simRealm{accounts: tc.accounts, people: map[string]string{owner: "p1", second: "p2"}, doubted: tc.doubted}
			on := slices.Clone(roster)
			on[0].Held = tc.held
			was := map[string]simAccount{}
			for id, a := range s.accounts {
				was[id] = simAccount{links: slices.Clone(a.links), offline: slices.Clone(a.offline)}
			}
			if err := s.pass(t, true, on...); err != nil {
				t.Errorf("refused: %v", err)
			}
			for id, before := range was {
				a := s.accounts[id]
				if slices.Contains(tc.parted, id) {
					before.links = slices.DeleteFunc(before.links, func(alias string) bool { return alias == brokerAlias })
					before.offline = nil
				}
				if a == nil || a.off || !slices.Equal(a.links, before.links) || !slices.Equal(a.offline, before.offline) {
					t.Errorf("account %s is %+v, want it on with the links %v and the sessions %v", id, a, before.links, before.offline)
				}
			}
			s.wrote = nil
			if err := s.pass(t, true, on...); err != nil || len(s.wrote) > 0 && s.created == 0 {
				t.Errorf("the next pass: refused %v, written %v", err, s.wrote)
			}
		})
	}
}

// An owner's address changed at the Sovereign and on the roster. The account from
// before is the only way in until the new one is made: a pass that is refused the
// new one leaves it whole, and the next one that can gives it the new address.
func TestAnOwnersEarlierAccountStaysWhole(t *testing.T) {
	const now = "owner@bank.example"
	earlier := &simAccount{email: "before@bank.example", mark: "bank", groups: []string{"admins"}, links: []string{brokerAlias}, person: "p1", offline: []string{"one"}}
	s := &simRealm{
		accounts: map[string]*simAccount{"a": earlier, "c": {email: now}},
		people:   map[string]string{now: "p1"},
	}
	owner := RealmMember{Email: now, Group: realmGroupAdmins}
	for range 2 {
		if err := s.pass(t, true, owner); !errors.Is(err, errAddressTaken) {
			t.Errorf("a customer holds the address: %v, want %v", err, errAddressTaken)
		}
		if s.accounts["a"] != earlier || earlier.off || !slices.Equal(earlier.links, []string{brokerAlias}) || !slices.Equal(earlier.offline, []string{"one"}) {
			t.Fatalf("the only owner has no way in: %+v", earlier)
		}
	}
	delete(s.accounts, "c")
	if err := s.pass(t, true, owner); err != nil {
		t.Errorf("refused: %v", err)
	}
	if len(s.accounts) != 1 || s.accounts["a"] != earlier || earlier.email != now {
		t.Errorf("the realm holds %v, the owner's account is %+v, want it alone with the new address", slices.Collect(maps.Keys(s.accounts)), earlier)
	}
}

// Without the link no later pass finds the account. So the link stays until the
// sessions have ended, and what is refused is reported and done by a later pass.
func TestALinkStaysUntilTheSessionsHaveEnded(t *testing.T) {
	c := &simAccount{email: "customer@mail.example", links: []string{brokerAlias}, person: "p1", offline: []string{"one"}}
	s := &simRealm{accounts: map[string]*simAccount{"c": c}, people: map[string]string{"owner@bank.example": "p1"}}
	owner := RealmMember{Email: "owner@bank.example", Group: realmGroupAdmins}
	for _, refuse := range []string{"POST /users/c/logout", "GET /users/c/consents", "DELETE /sessions/one", "DELETE /users/c/federated-identity/" + brokerAlias} {
		s.refuse = refuse
		err := s.pass(t, true, owner)
		var one *accountError
		if !errors.As(err, &one) || one.Email != owner.Email || strings.Contains(err.Error(), "\n") {
			t.Errorf("refused %q: %v, want one line that names the owner", refuse, err)
		}
		if !slices.Equal(c.links, []string{brokerAlias}) {
			t.Errorf("refused %q: the link is gone and nothing finds the account again", refuse)
		}
	}
	s.refuse = ""
	if err := s.pass(t, true, owner); err != nil || len(c.links)+len(c.offline) > 0 || c.off {
		t.Errorf("the next pass: %v, the account %+v", err, c)
	}
}

// In a realm without the mark nothing says whose an account is, a member group
// neither. Nobody is removed there and no account but the controller's own is
// touched; what cannot be judged is counted, without an address.
func TestARealmWithoutTheMarkIsLeftToASovereignAdmin(t *testing.T) {
	s := &simRealm{accounts: map[string]*simAccount{
		"m1": {email: "owner@bank.example", groups: []string{"admins"}},
		"m2": {email: "left@bank.example", groups: []string{"ops"}},
		"c1": {email: "customer@mail.example", groups: []string{"viewers"}},
		"o1": {email: "gone@bank.example", mark: "bank", groups: []string{"ops"}},
	}}
	roster := []RealmMember{
		{Email: "owner@bank.example", Group: realmGroupAdmins}, {Email: "new@bank.example", Group: realmGroupOps},
	}
	for range 2 {
		err := s.pass(t, false, roster...)
		if err == nil || !strings.Contains(err.Error(), "holds 4 accounts it cannot judge") || strings.Contains(err.Error(), "@") {
			t.Errorf("refused = %v, want the count of the accounts and no address", err)
		}
		s.holds(t, map[string]string{
			"owner@bank.example": "admins", "left@bank.example": "ops", "customer@mail.example": "viewers",
			"gone@bank.example": " marked", "new@bank.example": "ops marked",
		})
		if s.attributes != nil {
			t.Fatalf("the realm was marked: %v", s.attributes)
		}
	}

	// The sovereign-admin removes the two old accounts and marks the realm.
	delete(s.accounts, "m1")
	delete(s.accounts, "m2")
	if err := s.pass(t, true, roster...); err != nil {
		t.Errorf("refused: %v", err)
	}
	s.holds(t, map[string]string{
		"owner@bank.example": "admins marked", "new@bank.example": "ops marked", "customer@mail.example": "",
	})
}

// A realm without the mark in which nobody else has an account has nothing a
// person must look at.
func TestARealmOfTheMembersAloneIsMarked(t *testing.T) {
	s := &simRealm{accounts: map[string]*simAccount{}}
	if err := s.pass(t, false, RealmMember{Email: "owner@bank.example", Group: realmGroupAdmins}); err != nil {
		t.Errorf("refused: %v", err)
	}
	if want := map[string]string{"kept": "yes", organizationAttribute: "bank"}; !reflect.DeepEqual(s.attributes, want) {
		t.Errorf("the realm's attributes are %v, want %v", s.attributes, want)
	}
}

// An Organization's object may name no owner. That removes nobody and is
// reported.
func TestAnEmptyRosterRemovesNobody(t *testing.T) {
	for _, marked := range []bool{true, false} {
		s := &simRealm{accounts: map[string]*simAccount{
			"a": {email: "a@bank.example", mark: "bank", groups: []string{"admins"}},
			"c": {email: "customer@mail.example"},
		}}
		if err := s.pass(t, marked); !errors.Is(err, errNoOwners) {
			t.Errorf("marked %v: refused = %v, want %v", marked, err, errNoOwners)
		}
		if s.wrote != nil {
			t.Errorf("marked %v: the pass wrote %v", marked, s.wrote)
		}
	}
}

// The last owner's account goes only once another owner has one.
func TestTheLastOwnersAccountOutlivesItsRosterEntry(t *testing.T) {
	last := func() *simRealm {
		return &simRealm{accounts: map[string]*simAccount{"a": {email: "a@bank.example", mark: "bank", groups: []string{"admins"}}}}
	}
	next := RealmMember{Email: "b@bank.example", Group: realmGroupAdmins}

	s := last()
	s.refuse = "POST /users"
	if err := s.pass(t, true, next); err == nil || !strings.Contains(err.Error(), "no owner has an account") {
		t.Errorf("refused = %v, want the reason the last account stays", err)
	}
	s.holds(t, map[string]string{"a@bank.example": "admins marked"})

	s = last()
	held := next
	held.Held = true
	if err := s.pass(t, true, held); err == nil {
		t.Error("the account that stays is not reported")
	}
	s.holds(t, map[string]string{"a@bank.example": "admins marked"})

	s = last()
	if err := s.pass(t, true, next); err != nil {
		t.Errorf("refused: %v", err)
	}
	s.holds(t, map[string]string{"b@bank.example": "admins marked"})
	if made, gone := slices.Index(s.wrote, "POST /users"), slices.Index(s.wrote, "DELETE /users/a"); made < 0 || gone < made {
		t.Errorf("wrote %v, want the new account before the old one goes", s.wrote)
	}
}

// Somebody else may stand behind an address that is not proven: that account
// goes, also as the last one.
func TestTheAccountOfAnUnprovenAddressGoes(t *testing.T) {
	s := &simRealm{accounts: map[string]*simAccount{"a": {email: "a@bank.example", mark: "bank", groups: []string{"admins"}}}}
	if err := s.pass(t, true, RealmMember{Email: "a@bank.example", Group: realmGroupAdmins, Unproven: true}); err != nil {
		t.Errorf("refused: %v", err)
	}
	s.holds(t, map[string]string{})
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
	goes := func(m RealmMember) RealmMember { m.Unproven = true; return m }
	unproven := &accountError{Email: a.Email, Err: errAddressNotProven}
	refused := &accountError{Email: b.Email, Err: errors.New("HTTP 403")}
	nobody := errors.New("no answer")
	for name, tc := range map[string]struct {
		err  error
		want []RealmMember
	}{
		"no refusal":                 {nil, []RealmMember{a, b}},
		"nobody was looked at":       {nobody, []RealmMember{held(a), held(b)}},
		"an address not proven":      {unproven, []RealmMember{goes(a), b}},
		"another refusal":            {refused, []RealmMember{a, held(b)}},
		"both":                       {errors.Join(unproven, refused), []RealmMember{goes(a), held(b)}},
		"one refused, then a break":  {errors.Join(unproven, nobody), []RealmMember{goes(a), held(b)}},
		"one refusal, still a joint": {errors.Join(unproven), []RealmMember{goes(a), b}},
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
	want := []RealmMember{
		{Email: "ceo@acme.com", Group: realmGroupAdmins, Unproven: true}, {Email: "ops@acme.com", Group: realmGroupAdmins},
	}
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
