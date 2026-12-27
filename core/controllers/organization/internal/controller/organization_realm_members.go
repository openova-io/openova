package controller

// The accounts of an Organization's realm (ADR-0050).
//
// A realm holds two kinds of people. The members are the Organization's
// roster: this controller makes their accounts, places them and removes them.
// Everybody else is an application's own user, a bank's customer for example:
// the application made that account and answers for it, and nothing here
// deletes it or gives it a member group.
//
// The mark tells them apart: the attribute organizationAttribute, set in the
// request that creates the account. The realm's user profile lets only an
// administrator see or change it (userProfile), so nobody puts it on or takes
// it off their own account.
//
// The realm carries the mark too. One without it was made before the mark
// existed, and for such a realm alone the member groups are the evidence: the
// controller of that time created every account inside its group and removed
// whoever was not on the roster. An account in a member group is therefore
// this controller's and is marked or removed; an account in none cannot be told
// from a customer's and is left alone. The realm gets its mark once each of its
// members was judged, and the groups are no evidence from then on.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// errAddressTaken refuses a member whose address an application's own user
// already holds in the realm: that account is not this controller's to take
// over, and a realm holds one account per address.
var errAddressTaken = errors.New("an account that an application of the Organization made already holds this address in the Organization's realm: " +
	"it is left as it is and this owner gets no access until the Organization gives that account another address or removes it")

// refuse notes what was refused to one account. The pass goes on with everybody
// else and reports it at its end.
func (p *realmPass) refuse(email string, err error) {
	p.refused = append(p.refused, &accountError{Email: email, Err: err})
}

// made reports whether this controller made the account for a member.
func (p *realmPass) made(u kcUser) bool {
	return slices.Equal(u.Attributes[organizationAttribute], []string{p.want.Slug})
}

// memberAccounts reads the accounts this pass judges: those that carry the
// mark, in a group or not, and those in a member group. in says which account
// is in which group.
func (p *realmPass) memberAccounts(ctx context.Context) (accounts map[string]kcUser, in map[string]map[string]bool, err error) {
	accounts, in = map[string]kcUser{}, map[string]map[string]bool{}
	marked, err := p.master.accounts(ctx, p.masterTok, p.base+"/users?q="+url.QueryEscape(organizationAttribute+":"+p.want.Slug))
	if err != nil {
		return nil, nil, err
	}
	for _, u := range marked {
		if p.made(u) {
			accounts[u.ID] = u
		}
	}
	for _, group := range realmGroups {
		users, err := p.master.groupMembers(ctx, p.masterTok, p.base, p.groupIDs[group])
		if err != nil {
			return nil, nil, err
		}
		in[group] = make(map[string]bool, len(users))
		for _, u := range users {
			in[group][u.ID] = true
			accounts[u.ID] = u
		}
	}
	return accounts, in, nil
}

// members makes the members' accounts exactly the roster, each in the one group
// of its role. Whoever left the roster goes first, and what is refused to one
// account holds nobody else's: it is noted and reported at the end of the pass.
//
// A member's account that is not on the roster, or whose address is not
// verified, is removed: this realm keeps nothing of its own in it, and a person
// on the roster gets a new one at once, linked again at the next sign-in.
func (p *realmPass) members(ctx context.Context) error {
	want := make(map[string]RealmMember, len(p.want.Members))
	for _, m := range p.want.Members {
		m.Email = strings.ToLower(strings.TrimSpace(m.Email))
		want[m.Email] = m
	}
	accounts, in, err := p.memberAccounts(ctx)
	if err != nil {
		return err
	}

	placed := map[string]bool{} // the addresses that need no new account
	var stay []kcUser
	for _, id := range slices.Sorted(maps.Keys(accounts)) {
		u := accounts[id]
		if p.marked && !p.made(u) {
			p.leaveGroups(ctx, u, "", in)
			continue
		}
		if _, known := want[u.address()]; known && u.EmailVerified {
			stay = append(stay, u)
			placed[u.address()] = true
			continue
		}
		if err := p.write(ctx, http.MethodDelete, "/users/"+url.PathEscape(u.ID), nil); err != nil && !hasStatus(err, http.StatusNotFound) {
			p.refuse(u.address(), err)
			placed[u.address()] = true
		}
	}
	for _, u := range stay {
		p.place(ctx, u, want[u.address()].Group, in)
	}
	judged := len(p.refused) == 0
	for _, email := range slices.Sorted(maps.Keys(want)) {
		if placed[email] || want[email].Held {
			continue
		}
		if err := p.addMember(ctx, email, want[email].Group); err != nil {
			p.refuse(email, err)
		}
	}
	if p.marked || !judged {
		return nil
	}
	return p.write(ctx, http.MethodPut, "", map[string]any{
		"attributes": overlay(p.realmAttributes, map[string]any{organizationAttribute: p.want.Slug}),
	})
}

// place brings the account of one member into the group of its role alone. The
// new group comes before the old one goes: whoever is cut off between the two
// has a group too many, never none.
func (p *realmPass) place(ctx context.Context, u kcUser, group string, in map[string]map[string]bool) {
	if !p.made(u) {
		if err := p.markAccount(ctx, u.ID); err != nil {
			p.refuse(u.address(), err)
			return
		}
	}
	if !in[group][u.ID] {
		if err := p.write(ctx, http.MethodPut, p.membership(u.ID, group), nil); err != nil {
			p.refuse(u.address(), err)
			return
		}
	}
	p.leaveGroups(ctx, u, group, in)
}

// leaveGroups takes the account out of every member group but keep.
func (p *realmPass) leaveGroups(ctx context.Context, u kcUser, keep string, in map[string]map[string]bool) {
	for _, group := range realmGroups {
		if group == keep || !in[group][u.ID] {
			continue
		}
		if err := p.write(ctx, http.MethodDelete, p.membership(u.ID, group), nil); err != nil {
			p.refuse(u.address(), err)
		}
	}
}

// markAccount puts the mark on an account made before the mark existed. The
// whole account is written back: Keycloak drops the attributes a write leaves
// out.
func (p *realmPass) markAccount(ctx context.Context, id string) error {
	path := "/users/" + url.PathEscape(id)
	var account map[string]any
	if err := p.get(ctx, path, &account); err != nil {
		return err
	}
	return p.write(ctx, http.MethodPut, path, overlay(account, map[string]any{
		"attributes": map[string]any{organizationAttribute: []string{p.want.Slug}},
	}))
}

// addMember makes the account of one member, marked and in its group from the
// start. An account that already holds the address without the mark is an
// application's own user and is not adopted.
func (p *realmPass) addMember(ctx context.Context, email, group string) error {
	if u, err := p.accountOf(ctx, email); err != nil {
		return err
	} else if u != nil && !p.made(*u) {
		return errAddressTaken
	}
	createErr := p.write(ctx, http.MethodPost, "/users", map[string]any{
		"username":        email,
		"email":           email,
		"emailVerified":   true,
		"enabled":         true,
		"requiredActions": []string{},
		"groups":          []string{group},
		"attributes":      map[string]any{organizationAttribute: []string{p.want.Slug}},
	})
	// Read back in both cases: the create answers no body, and a refused one
	// may have lost to another writer.
	u, err := p.accountOf(ctx, email)
	switch {
	case err != nil:
		return err
	case u == nil && createErr != nil:
		return createErr
	case u == nil:
		return fmt.Errorf("the account created for an owner is not found by its e-mail")
	case !p.made(*u):
		return errAddressTaken
	}
	return p.write(ctx, http.MethodPut, p.membership(u.ID, group), nil)
}

// accountOf returns the realm's account with exactly this address, or nil.
func (p *realmPass) accountOf(ctx context.Context, email string) (*kcUser, error) {
	var users []kcUser
	if err := p.get(ctx, "/users?exact=true&email="+url.QueryEscape(email), &users); err != nil {
		return nil, err
	}
	for _, u := range users {
		if u.address() == email {
			return &u, nil
		}
	}
	return nil, nil
}

// membership is the path of one account's place in one of the realm's groups.
func (p *realmPass) membership(userID, group string) string {
	return "/users/" + url.PathEscape(userID) + "/groups/" + url.PathEscape(p.groupIDs[group])
}
