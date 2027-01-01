package controller

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// account is a member's account in which the person signed in, or nobody yet.
func (s *simRealm) account(id, name, email, group, person string) {
	a := &simAccount{name: name, email: email, mark: "bank", groups: []string{group}, person: person, offline: []string{"of-" + id}}
	if person != "" {
		a.links = []string{brokerAlias}
	}
	if s.accounts == nil {
		s.accounts = map[string]*simAccount{}
	}
	s.accounts[id] = a
}

// whose maps each person to the account the sign-in leads to and its state.
func (s *simRealm) whose() map[string]string {
	out := map[string]string{}
	for id, a := range s.accounts {
		if slices.Contains(a.links, brokerAlias) {
			out[a.person] = fmt.Sprintf("%s <%s> %s", id, a.email, strings.Join(a.groups, "+"))
			if a.off {
				out[a.person] += "off"
			}
		}
	}
	return out
}

// Nobody of the roster, an owner or a member of any role, gets an account that a
// customer has by the address or by the user name. The refusal says what to do
// and who can, and the customer's account is not the member's afterwards either.
func TestNobodyOfTheRosterSharesACustomersAccount(t *testing.T) {
	const email = "person@bank.example"
	for _, role := range []string{"owner", "developer", "viewer"} {
		for what, tc := range map[string]struct {
			customer simAccount
			refused  error
		}{
			"the address":               {simAccount{name: "customer", email: email}, errAddressTaken},
			"the user name":             {simAccount{name: email, email: "customer@mail.example"}, errNameTaken},
			"the user name in capitals": {simAccount{name: "Person@Bank.example", email: "customer@mail.example"}, errNameTaken},
		} {
			customer := tc.customer
			s := &simRealm{accounts: map[string]*simAccount{"c": &customer}, people: map[string]string{email: "p1"}}
			for range 2 {
				err := s.pass(t, true, RealmMember{Email: "Person@bank.example", Group: groupOfRole(role)})
				if !errors.Is(err, tc.refused) || !strings.Contains(err.Error(), email) ||
					!strings.Contains(err.Error(), "whoever runs the application") || !strings.Contains(err.Error(), "a sovereign-admin") {
					t.Errorf("%s with %s of a customer: %v", role, what, err)
				}
				if len(s.accounts) != 1 || customer.mark != "" || len(customer.groups) > 0 {
					t.Errorf("%s with %s of a customer: %d accounts, the customer's is %+v", role, what, len(s.accounts), customer)
				}
			}
		}
	}
}

// A person keeps the account when the address changes: on both sides at once, by
// an exchange, or with the roster a pass behind. Whoever has the old address by
// then gets another account. Each state is left unwritten by the next pass.
func TestAnAccountGoesWithItsPerson(t *testing.T) {
	const old, now, second = "old@bank.example", "now@bank.example", "second@bank.example"
	on := func(emails ...string) (roster []RealmMember) {
		for _, email := range emails {
			roster = append(roster, RealmMember{Email: email, Group: realmGroupAdmins})
		}
		return roster
	}
	type state struct {
		people map[string]string // what the Sovereign says by then
		roster []RealmMember
		want   map[string]string
		waits  bool
		doubts string // the address that is not verified there
	}
	set := func(s string, states ...state) []state {
		for i := range states[:len(states)-1] {
			states[i].doubts = s
		}
		return states
	}
	p1now := map[string]string{now: "p1"}
	for name, tc := range map[string]struct {
		second   string // the address of the second account, "" for none
		customer string // the address of a customer's account
		states   []state
	}{
		"both sides changed": {states: []state{
			{p1now, on(now), map[string]string{"p1": "a <" + now + "> admins"}, false, ""}}},
		"the roster is behind, then follows": {states: []state{
			{map[string]string{now: "p1", old: "p2"}, on(old), map[string]string{"p1": "a <> off"}, true, ""},
			{map[string]string{now: "p1", old: "p2"}, on(old, now), map[string]string{"p1": "a <" + now + "> admins"}, false, ""}}},
		"the roster drops the old address first": {states: []state{
			{map[string]string{now: "p1", old: "p2"}, on(old), map[string]string{"p1": "a <> off"}, true, ""},
			{p1now, on(second), map[string]string{"p1": "a <> off"}, true, ""},
			{p1now, on(now), map[string]string{"p1": "a <" + now + "> admins"}, false, ""}}},
		"the address of somebody whose account is named so": {second: second, states: []state{
			{map[string]string{now: "p1", second: "p2"}, on(now, second), map[string]string{"p1": "a <" + now + "> admins", "p2": "b <" + second + "> admins"}, false, ""},
			{map[string]string{now: "p1", old: "p2"}, on(now, old), map[string]string{"p1": "a <" + now + "> admins", "p2": "b <" + old + "> admins"}, false, ""}}},
		"two persons exchange their addresses": {second: second, states: []state{
			{map[string]string{old: "p2", second: "p1"}, on(old, second), map[string]string{"p1": "a <" + second + "> admins", "p2": "b <" + old + "> admins"}, false, ""}}},
		"a customer has the new address": {customer: now, states: []state{
			{p1now, on(now), map[string]string{"p1": "a <" + old + "> admins"}, false, ""}}},
		"a customer has the new one and the old one goes on": {customer: now, states: []state{
			{map[string]string{now: "p1", old: "p2"}, on(now, old), map[string]string{"p1": "a <> admins"}, false, ""}}},
		// The Sovereign has not verified the new address: whichever of the two
		// the roster names, the account waits for its person, and nobody else
		// gets it.
		"a new address nobody proved, the old one listed": {states: set(now,
			state{map[string]string{now: "p1", old: "p2"}, on(old), map[string]string{"p1": "a <> off"}, true, ""},
			state{map[string]string{now: "p1", old: "p2"}, on(old, now), map[string]string{"p1": "a <" + now + "> admins"}, false, ""})},
		"a new address nobody proved, both listed": {states: set(now,
			state{map[string]string{now: "p1", old: "p2"}, append(on(old), RealmMember{Email: now, Group: realmGroupAdmins, Unproven: true}), map[string]string{"p1": "a <> off"}, true, ""},
			state{map[string]string{now: "p1", old: "p2"}, on(old, now), map[string]string{"p1": "a <" + now + "> admins"}, false, ""})},
		"a new address nobody proved, that one listed": {second: second, states: set(now,
			state{map[string]string{now: "p1", second: "p2"}, append(on(second), RealmMember{Email: now, Group: realmGroupAdmins, Unproven: true}), map[string]string{"p1": "a <> off", "p2": "b <" + second + "> admins"}, true, ""},
			state{map[string]string{now: "p1", second: "p2"}, on(second, now), map[string]string{"p1": "a <" + now + "> admins", "p2": "b <" + second + "> admins"}, false, ""})},
		"an exchange, one of the two not proven": {second: second, states: set(second,
			state{map[string]string{old: "p2", second: "p1"}, append(on(old), RealmMember{Email: second, Group: realmGroupAdmins, Unproven: true}), map[string]string{"p1": "a <> off", "p2": "b <" + old + "> admins"}, true, ""},
			state{map[string]string{old: "p2", second: "p1"}, on(old, second), map[string]string{"p1": "a <" + second + "> admins", "p2": "b <" + old + "> admins"}, false, ""})},
		"the address changes twice": {states: []state{
			{map[string]string{"between@bank.example": "p1", old: "p2"}, on(old), map[string]string{"p1": "a <> off"}, true, ""},
			{map[string]string{now: "p1", old: "p2"}, on(old, now), map[string]string{"p1": "a <" + now + "> admins"}, false, ""}}},
		"set aside, then the old address is its person's again": {states: []state{
			{map[string]string{now: "p1", old: "p2"}, on(old), map[string]string{"p1": "a <> off"}, true, ""},
			{map[string]string{old: "p1"}, on(old), map[string]string{"p1": "a <" + old + "> admins"}, false, ""}}},
		// The roster changes first. The controller's groups' step has made a
		// second person for the new address by then; a sovereign-admin removes
		// that one and gives the address to the person.
		"the roster is ahead": {states: []state{
			{map[string]string{old: "p1", now: "p3"}, on(now), map[string]string{"p1": "a <> off"}, true, ""},
			{p1now, on(now), map[string]string{"p1": "a <" + now + "> admins"}, false, ""}}},
		"the roster is ahead, beside another owner": {second: second, states: []state{
			{map[string]string{old: "p1", now: "p3", second: "p2"}, on(now, second), map[string]string{"p1": "a <> off", "p2": "b <" + second + "> admins"}, true, ""},
			{map[string]string{now: "p1", second: "p2"}, on(now, second), map[string]string{"p1": "a <" + now + "> admins", "p2": "b <" + second + "> admins"}, false, ""}}},
		"the roster is ahead and the new address not proven": {second: second, states: []state{
			{map[string]string{old: "p1", second: "p2"}, append(on(second), RealmMember{Email: now, Group: realmGroupAdmins, Unproven: true}), map[string]string{"p1": "a <> off", "p2": "b <" + second + "> admins"}, true, ""},
			{map[string]string{now: "p1", second: "p2"}, on(now, second), map[string]string{"p1": "a <" + now + "> admins", "p2": "b <" + second + "> admins"}, false, ""}}},
		"the roster is ahead and goes back": {states: []state{
			{map[string]string{old: "p1", now: "p3"}, on(now), map[string]string{"p1": "a <> off"}, true, ""},
			{map[string]string{old: "p1", now: "p3"}, on(old), map[string]string{"p1": "a <" + old + "> admins"}, false, ""}}},
		"the roster is ahead and somebody else gets the old address": {states: []state{
			{map[string]string{old: "p1", now: "p3"}, on(now), map[string]string{"p1": "a <> off"}, true, ""},
			{map[string]string{old: "p4", second: "p1", now: "p3"}, on(now, old), map[string]string{"p1": "a <> off"}, true, ""},
			{map[string]string{old: "p4", second: "p1", now: "p3"}, on(now, old, second), map[string]string{"p1": "a <" + second + "> admins"}, false, ""}}},
		"the roster gets the new address and loses the old one later": {states: []state{
			{map[string]string{old: "p1", now: "p3"}, on(old, now), map[string]string{"p1": "a <" + old + "> admins"}, false, ""},
			{map[string]string{old: "p1", now: "p3"}, on(now), map[string]string{"p1": "a <> off"}, true, ""},
			{p1now, on(now), map[string]string{"p1": "a <" + now + "> admins"}, false, ""}}},
		"both persons' addresses are ahead at once": {second: second, states: []state{
			{map[string]string{old: "p1", second: "p2"}, on(now, "other@bank.example"), map[string]string{"p1": "a <> off", "p2": "b <> off"}, true, ""},
			{map[string]string{now: "p2", "other@bank.example": "p1"}, on(now, "other@bank.example"), map[string]string{"p1": "a <other@bank.example> admins", "p2": "b <" + now + "> admins"}, false, ""}}},
		// Somebody else came for the person. Nothing says so, and the account
		// waits until a sovereign-admin removes it, or the person at the
		// Sovereign.
		"replaced by another person": {second: second, states: []state{
			{map[string]string{old: "p1", now: "p3", second: "p2"}, on(now, second), map[string]string{"p1": "a <> off", "p2": "b <" + second + "> admins"}, true, ""},
			{map[string]string{old: "p1", now: "p3", second: "p2"}, on(second), map[string]string{"p1": "a <> off", "p2": "b <" + second + "> admins"}, true, ""},
			{map[string]string{now: "p3", second: "p2"}, on(second), map[string]string{"p2": "b <" + second + "> admins"}, false, ""}}},
		"the person left": {second: second, states: []state{
			{map[string]string{old: "p1", second: "p2"}, on(second), map[string]string{"p2": "b <" + second + "> admins"}, false, ""}}},
		"the person left and has another address": {second: second, states: []state{
			{map[string]string{now: "p1", second: "p2"}, on(second), map[string]string{"p2": "b <" + second + "> admins"}, false, ""}}},
		"the address is on the roster and nobody proved it": {states: []state{
			{p1now, []RealmMember{{Email: now, Unproven: true}}, map[string]string{"p1": "a <" + old + "> admins"}, false, ""}}},
		"the Sovereign has not answered for the old one": {states: []state{
			{p1now, []RealmMember{{Email: old, Held: true}}, map[string]string{"p1": "a <" + old + "> admins"}, false, ""}}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &simRealm{}
			s.account("a", old, old, "admins", "p1")
			if tc.second != "" {
				s.account("b", tc.second, tc.second, "admins", "p2")
			}
			if tc.customer != "" {
				s.accounts["c"] = &simAccount{name: "customer", email: tc.customer}
			}
			for i, st := range tc.states {
				s.people, s.doubted = st.people, st.doubts
				for pass := range 2 {
					s.wrote = nil
					err, waiting := s.passAll(t, true, st.roster...)
					if tc.customer != "" != errors.Is(err, errAddressTaken) || tc.customer == "" && err != nil {
						t.Errorf("state %d: refused %v", i, err)
					}
					if (waiting != nil) != st.waits || waiting != nil && (strings.Contains(waiting.Error(), "@") || !strings.Contains(waiting.Error(), setAsideAttribute)) {
						t.Errorf("state %d: waits %v, want %v", i, waiting, st.waits)
					}
					if got := s.whose(); !reflect.DeepEqual(got, st.want) {
						t.Errorf("state %d: the persons' accounts are %v, want %v", i, got, st.want)
					}
					if pass == 1 && tc.customer == "" && len(s.wrote) > 0 {
						t.Errorf("state %d: the second pass wrote %v", i, s.wrote)
					}
				}
				if a := s.accounts["a"]; a != nil && a.aside != "" && (a.name != "a" || a.email != "") {
					t.Errorf("state %d: the account set aside keeps %q and %q", i, a.name, a.email)
				}
				for _, m := range st.roster {
					var holders []string
					for id, a := range s.accounts {
						if a.email == m.Email {
							holders = append(holders, id)
						}
					}
					if len(holders) != 1 && !m.Held && !m.Unproven {
						t.Errorf("state %d: %s is the address of %v, want one account", i, m.Email, holders)
					}
				}
			}
		})
	}
}

// An account that somebody else switched off is not switched on by its person's
// new address, and the sign-in by a new address before the roster has it loses
// nothing: the account's user name says for whom it was made.
func TestANewAddressSwitchesNothingOn(t *testing.T) {
	const old, now = "old@bank.example", "now@bank.example"
	s := &simRealm{people: map[string]string{now: "p1", old: "p2"}}
	s.account("a", old, now, "admins", "p1")
	s.accounts["a"].off = true
	if _, waiting := s.passAll(t, true, RealmMember{Email: old, Group: realmGroupAdmins}); waiting == nil || s.accounts["a"] == nil {
		t.Fatalf("the account the roster is behind for: waiting %v, %+v", waiting, s.accounts["a"])
	}

	s = &simRealm{people: map[string]string{now: "p1"}}
	s.account("a", old, old, "admins", "p1")
	s.accounts["a"].off = true
	if err := s.pass(t, true, RealmMember{Email: now, Group: realmGroupAdmins}); err != nil || !s.accounts["a"].off || s.accounts["a"].email != now {
		t.Errorf("an account somebody switched off: refused %v, %+v", err, s.accounts["a"])
	}
}

// An account that somebody else switched off is set aside and comes back with its
// person: off still. One that was on comes back on. Who switches an account on
// that is set aside has decided too: it is on when it comes back.
func TestAnAccountSetAsideComesBackAsItWas(t *testing.T) {
	const old, now = "old@bank.example", "now@bank.example"
	for name, tc := range map[string]struct{ before, touched, off bool }{
		"on before": {}, "switched off before": {before: true, off: true}, "switched on meanwhile": {before: true, touched: true},
	} {
		s := &simRealm{people: map[string]string{now: "p1", old: "p2"}}
		s.account("a", old, old, "admins", "p1")
		a := s.accounts["a"]
		a.off = tc.before
		for pass := range 2 {
			if _, waiting := s.passAll(t, true, RealmMember{Email: old, Group: realmGroupAdmins}); waiting == nil || !a.off || a.aside != "bank" || (a.before != "") != (tc.before && (pass == 0 || !tc.touched)) {
				t.Errorf("%s: waiting %v, set aside %+v", name, waiting, a)
			}
			a.off = !tc.touched
		}
		for range 2 {
			refused, waiting := s.passAll(t, true, RealmMember{Email: now, Group: realmGroupAdmins})
			if refused != nil || waiting != nil || s.accounts["a"] != a || a.off != tc.off || a.email != now || a.aside != "" || a.before != "" {
				t.Errorf("%s: refused %v, waiting %v, come back %+v", name, refused, waiting, a)
			}
		}
	}
}

// The roster is ahead and its one new owner gets no account yet: the account that
// stands stays as it is, so that nobody is shut out. What cannot be set aside is
// said and has no role any more. One that nobody signed in to goes.
func TestTheRosterAheadShutsNobodyOut(t *testing.T) {
	const old, now, second = "old@bank.example", "now@bank.example", "second@bank.example"
	ahead := RealmMember{Email: now, Group: realmGroupAdmins}
	s := &simRealm{people: map[string]string{old: "p1"}}
	s.account("a", old, old, "admins", "p1")
	err := s.pass(t, true, RealmMember{Email: now, Group: realmGroupAdmins, Unproven: true})
	if got := s.whose()["p1"]; err == nil || !strings.Contains(err.Error(), "no owner has an account") || got != "a <"+old+"> admins" {
		t.Errorf("no other owner yet: refused %v, the account is %s", err, got)
	}

	s = &simRealm{people: map[string]string{old: "p1", now: "p3"}, refuse: "PUT /users/a"}
	s.account("a", old, old, "admins", "p1")
	s.account("n", second, second, "admins", "")
	if err = s.pass(t, true, ahead); err == nil || !strings.HasPrefix(err.Error(), old+": this person's account") || s.whose()["p1"] != "a <"+old+"> " || s.accounts["n"] != nil {
		t.Errorf("not set aside: refused %v, the account is %q, the unused one %+v", err, s.whose()["p1"], s.accounts["n"])
	}
	// The new account stands since, and the next pass loses nothing either.
	s.refuse = ""
	if err = s.pass(t, true, ahead); err != nil || s.whose()["p1"] != "a <> off" {
		t.Errorf("the next pass: refused %v, the account is %q", err, s.whose()["p1"])
	}
}

// The new address was entered beside the old one, and the old one is taken out
// later. In that pass it does not come to light whose the new address's account
// is. The person's account is not removed on such a reading, and it goes on once
// the address is changed at the Sovereign.
func TestAFailedReadRemovesNobody(t *testing.T) {
	const old, now, second = "old@bank.example", "now@bank.example", "second@bank.example"
	listed := func(emails ...string) (out []RealmMember) {
		for _, email := range emails {
			out = append(out, RealmMember{Email: email, Group: realmGroupAdmins})
		}
		return out
	}
	for _, tc := range []struct{ name, person, refuse string }{
		{"every read answered", "", ""},
		{"the link is not read", "", "GET /users/n/federated-identity"},
		{"the person is not read", "p3", "GET person p3"},
	} {
		s := &simRealm{people: map[string]string{old: "p1", second: "p2", now: "p3"}}
		s.account("a", old, old, "admins", "p1")
		s.account("b", second, second, "admins", "p2")
		s.account("n", now, now, "admins", tc.person)
		if err := s.pass(t, true, listed(second, old, now)...); err != nil || s.accounts["n"] == nil {
			t.Fatalf("%s: precondition: refused %v, the new account %+v", tc.name, err, s.accounts["n"])
		}
		s.refuse = tc.refuse
		err := s.pass(t, true, listed(second, now)...)
		if got := s.whose()["p1"]; got != "a <> off" || s.accounts["n"] == nil {
			t.Errorf("%s: the person's account is %q, the new one %+v", tc.name, got, s.accounts["n"])
		}
		if said := err != nil && strings.HasPrefix(err.Error(), now+": this person's account"); said != (tc.refuse != "") {
			t.Errorf("%s: refused %v", tc.name, err)
		}
		s.refuse, s.people = "", map[string]string{now: "p1", second: "p2"}
		if err = s.pass(t, true, listed(second, now)...); err != nil || s.whose()["p1"] != "a <"+now+"> admins" {
			t.Errorf("%s: after the change at the Sovereign: refused %v, the account is %q", tc.name, err, s.whose()["p1"])
		}
	}
}

// A sign-in wrote a person's new address into the account, and the user name is
// the old one still. Another person gets the old address as theirs.
func TestAnEarlierUserNameIsFreed(t *testing.T) {
	const old, now = "old@bank.example", "now@bank.example"
	for _, second := range []string{"", "second@bank.example"} {
		s := &simRealm{people: map[string]string{now: "p1", old: "p2"}}
		s.account("a", old, now, "admins", "p1")
		if second != "" {
			s.account("b", second, second, "admins", "p2")
		}
		roster := []RealmMember{{Email: now, Group: realmGroupAdmins}, {Email: old, Group: realmGroupAdmins}}
		for range 2 {
			s.wrote = nil
			if err := s.pass(t, true, roster...); err != nil {
				t.Errorf("second account %q: refused %v", second, err)
			}
		}
		if a := s.accounts["a"]; len(s.accounts) != 2 || a == nil || a.name != now || a.email != now || a.off || len(s.wrote) > 0 {
			t.Errorf("second account %q: %+v of %d, the second pass wrote %v", second, a, len(s.accounts), s.wrote)
		}
	}
}

// An account nobody signed in to has another roster address as its user name:
// it gives that up, and both are served.
func TestAnotherRosterAddressAsUserNameIsFreed(t *testing.T) {
	const first, second = "first@bank.example", "second@bank.example"
	s := &simRealm{people: map[string]string{first: "p1", second: "p2"}}
	s.account("a", first, second, "admins", "")
	if err := s.pass(t, true, RealmMember{Email: first, Group: realmGroupAdmins}, RealmMember{Email: second, Group: realmGroupAdmins}); err != nil {
		t.Errorf("refused %v", err)
	}
	if a := s.accounts["a"]; len(s.accounts) != 2 || a == nil || a.name != "a" || a.email != second {
		t.Errorf("%+v of %d accounts", a, len(s.accounts))
	}
}

// What cannot be read or written leaves the account with its person, is said and
// is done by a later pass. An exchange that is cut in the middle too.
func TestAnAccountThatCannotFollowStays(t *testing.T) {
	const old, now, second = "old@bank.example", "now@bank.example", "second@bank.example"
	all := []RealmMember{{Email: now, Group: realmGroupAdmins}, {Email: second, Group: realmGroupAdmins}}
	for _, refuse := range []string{"GET person p1", "GET /users/a/federated-identity", "GET /users/a", "PUT /users/a"} {
		s := &simRealm{people: map[string]string{now: "p1", second: "p2"}, refuse: refuse}
		s.account("a", old, old, "admins", "p1")
		s.account("b", second, second, "admins", "p2")
		if err := s.pass(t, true, all...); err == nil || !strings.HasPrefix(err.Error(), old+": this person's account") && !strings.HasPrefix(err.Error(), now+": this person's account") {
			t.Errorf("refused %q: %v, want the account named", refuse, err)
		}
		if a := s.accounts["a"]; a == nil || a.off || !slices.Equal(a.links, []string{brokerAlias}) || len(a.offline) != 1 {
			t.Errorf("refused %q: the account is %+v", refuse, a)
		}
		s.refuse = ""
		if err := s.pass(t, true, all...); err != nil {
			t.Errorf("after %q: refused %v", refuse, err)
		}
		if got, want := s.whose(), map[string]string{"p1": "a <" + now + "> admins", "p2": "b <" + second + "> admins"}; !reflect.DeepEqual(got, want) || len(s.accounts) != 2 {
			t.Errorf("after %q: %v, want %v, accounts %v", refuse, got, want, slices.Sorted(maps.Keys(s.accounts)))
		}
	}

	s := &simRealm{people: map[string]string{old: "p2", second: "p1"}, refuse: "PUT /users/a"}
	s.account("a", old, old, "admins", "p1")
	s.account("b", second, second, "admins", "p2")
	both := []RealmMember{{Email: old, Group: realmGroupAdmins}, {Email: second, Group: realmGroupAdmins}}
	if err := s.pass(t, true, both...); err == nil {
		t.Error("an exchange that was cut is not said")
	}
	s.refuse = ""
	if err := s.pass(t, true, both...); err != nil {
		t.Errorf("after the cut: refused %v", err)
	}
	if got, want := s.whose(), map[string]string{"p1": "a <" + second + "> admins", "p2": "b <" + old + "> admins"}; !reflect.DeepEqual(got, want) || len(s.accounts) != 2 {
		t.Errorf("after the cut: %v, want %v", got, want)
	}
}
