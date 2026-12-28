package controller

// The accounts of an Organization's realm (ADR-0050).
//
// A realm holds two kinds of people. The members are the Organization's
// roster: this controller makes their accounts, places them and removes them.
// Everybody else is an application's own user, a bank's customer for example:
// the application made that account and answers for it, and nothing here
// deletes it or gives it a member group. One that holds an owner's address is
// switched off (switchOff).
//
// The mark tells them apart: the attribute organizationAttribute, set in the
// request that creates the account. The realm's user profile lets only an
// administrator see or change it (userProfile), so nobody puts it on or takes
// it off their own account. Nothing else is evidence, a member group neither:
// somebody else may have made it the group every new account gets.
//
// The realm carries the mark too. In a realm without it an account without the
// mark may be anybody's, a former member's too. There the controller removes
// nobody, touches no account but those it made, and is not done until a
// sovereign-admin has looked at the others and marked the realm
// (docs/RUNBOOKS.md 2.13). A realm that holds no other account needs nobody to
// look: the controller marks it itself.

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

var (
	// errAddressTaken refuses a member whose address an application's own user
	// already holds in a marked realm: that account is not this controller's to
	// take over, and a realm holds one account per address.
	errAddressTaken = errors.New("an account that an application of the Organization made already holds this address in the Organization's realm: " +
		"it is switched off and this owner gets no access until the Organization gives that account another address and switches it on again, or removes it")

	// errNameTaken refuses a member whose address another account carries as its
	// user name: a realm holds one account per user name, and that account is
	// another person's.
	errNameTaken = errors.New("another account in the Organization's realm has this address as its user name: " +
		"it is left as it is and this owner gets no access until the Organization removes that account; its application makes it again under another user name")

	// errNoOwners refuses an empty roster: it is a mistake in the Organization's
	// object far more often than a wish, and the accounts it would remove do not
	// come back with their sign-ins to the applications.
	errNoOwners = errors.New("the Organization names no owner (spec.owners is empty): no account was made or removed, name at least one owner")
)

// refuse notes what was refused to one account. The pass goes on with everybody
// else and reports it at its end.
func (p *realmPass) refuse(email string, err error) {
	p.refused = append(p.refused, &accountError{Email: email, Err: err})
}

// made reports whether this controller made the account for a member.
func (p *realmPass) made(u kcUser) bool {
	return slices.Equal(u.Attributes[organizationAttribute], []string{p.want.Slug})
}

// memberAccounts reads the accounts this pass looks at: those that carry the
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
// of its role. What is refused to one account holds nobody else's: it is noted
// and reported at the end of the pass.
//
// A member's account whose address is not verified is replaced by a new one,
// linked again at the person's next sign-in. An application that knows people
// by the account's id takes the new one for a new person, so an account is
// removed only for a reason the roster or the address gives.
//
// Whoever left the roster goes first, but the last account goes only once
// another owner has one: a roster that is wrong as a whole shuts nobody out.
func (p *realmPass) members(ctx context.Context) error {
	if len(p.want.Members) == 0 {
		p.refused = append(p.refused, errNoOwners)
		return nil
	}
	want := make(map[string]RealmMember, len(p.want.Members))
	for _, m := range p.want.Members {
		m.Email = strings.ToLower(strings.TrimSpace(m.Email))
		want[m.Email] = m
	}
	accounts, in, err := p.memberAccounts(ctx)
	if err != nil {
		return err
	}

	settled := map[string]bool{} // the addresses that need no new account
	var stay, left []kcUser
	for _, id := range slices.Sorted(maps.Keys(accounts)) {
		u := accounts[id]
		m, known := want[u.address()]
		switch {
		case !p.made(u):
			if p.marked {
				p.leaveGroups(ctx, u, "", in)
			}
		case !known:
			left = append(left, u)
		case u.EmailVerified && !m.Unproven:
			stay = append(stay, u)
			settled[u.address()] = true
		default:
			settled[u.address()] = !p.remove(ctx, u, in)
		}
	}
	for _, u := range stay {
		p.place(ctx, u, want[u.address()].Group, in)
	}
	standing := len(stay)
	if standing > 0 {
		p.removeAll(ctx, left, in)
		left = nil
	}
	for _, email := range slices.Sorted(maps.Keys(want)) {
		if m := want[email]; settled[email] || m.Held || m.Unproven {
			continue
		}
		err := p.addMember(ctx, email, want[email].Group)
		switch {
		case err == nil:
			standing++
		case !p.marked && (errors.Is(err, errAddressTaken) || errors.Is(err, errNameTaken)):
			// One of the accounts markRealm counts.
		default:
			p.refuse(email, err)
		}
	}
	switch {
	case standing > 0:
		p.removeAll(ctx, left, in)
	case len(left) > 0:
		p.refused = append(p.refused, fmt.Errorf("no owner has an account in the Organization's realm yet: "+
			"%d of people who are no longer owners stay until one has", len(left)))
	}
	if p.marked {
		return nil
	}
	return p.markRealm(ctx, standing)
}

// markRealm marks a realm that holds only the standing accounts of the members.
// Any other account is counted, never named.
func (p *realmPass) markRealm(ctx context.Context, standing int) error {
	var accounts int
	if err := p.get(ctx, "/users/count", &accounts); err != nil {
		return err
	}
	if others := accounts - standing; others > 0 {
		p.refused = append(p.refused, fmt.Errorf("the realm was not made by this controller and holds %d accounts it cannot judge: "+
			"none was changed, a sovereign-admin looks at them once and then marks the realm (runbook 2.13)", others))
		return nil
	}
	return p.write(ctx, http.MethodPut, "", map[string]any{
		"attributes": overlay(p.realmAttributes, map[string]any{organizationAttribute: p.want.Slug}),
	})
}

// remove deletes an account this controller made and reports whether it is
// gone. In a realm without the mark nobody is deleted: the account loses its
// groups and counts among those a sovereign-admin looks at.
func (p *realmPass) remove(ctx context.Context, u kcUser, in map[string]map[string]bool) bool {
	if !p.marked {
		p.leaveGroups(ctx, u, "", in)
		return false
	}
	err := p.write(ctx, http.MethodDelete, "/users/"+url.PathEscape(u.ID), nil)
	if err != nil && !hasStatus(err, http.StatusNotFound) {
		p.refuse(u.address(), err)
		return false
	}
	return true
}

func (p *realmPass) removeAll(ctx context.Context, users []kcUser, in map[string]map[string]bool) {
	for _, u := range users {
		p.remove(ctx, u, in)
	}
}

// place brings the account of one member into the group of its role alone. The
// new group comes before the old one goes: whoever is cut off between the two
// has a group too many, never none.
func (p *realmPass) place(ctx context.Context, u kcUser, group string, in map[string]map[string]bool) {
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

// addMember makes the account of one member, marked and in its group from the
// start. An account that already holds the address without the mark is not
// adopted.
func (p *realmPass) addMember(ctx context.Context, email, group string) error {
	if u, err := p.accountOf(ctx, email); err != nil {
		return err
	} else if u != nil && !p.made(*u) {
		return p.switchOff(ctx, *u)
	} else if u == nil {
		if err := p.freeName(ctx, email); err != nil {
			return err
		}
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
		return p.switchOff(ctx, *u)
	}
	return p.write(ctx, http.MethodPut, p.membership(u.ID, group), nil)
}

// switchOff refuses the address the account holds and switches the account off.
// Left on, it would take the owner in at the first sign-in through the
// Sovereign's realm: Keycloak links the two by the address and calls it proven,
// and whoever has the account's password would share it with the owner. In a
// realm without the mark the account may be a member's, so nothing is changed.
func (p *realmPass) switchOff(ctx context.Context, u kcUser) error {
	if !p.marked || !u.Enabled {
		return errAddressTaken
	}
	path := "/users/" + url.PathEscape(u.ID)
	var account map[string]any
	if err := p.get(ctx, path, &account); err != nil {
		return errors.Join(errAddressTaken, fmt.Errorf("the account is not switched off yet: %w", err))
	}
	account["enabled"] = false
	if err := p.write(ctx, http.MethodPut, path, account); err != nil {
		return errors.Join(errAddressTaken, fmt.Errorf("the account is not switched off yet: %w", err))
	}
	return errAddressTaken
}

// freeName makes sure that no account has the address as its user name. One this
// controller made is the member's own with an address changed since: it goes, the
// member's new account follows at once. Any other account is left alone.
func (p *realmPass) freeName(ctx context.Context, email string) error {
	var users []kcUser
	if err := p.get(ctx, "/users?exact=true&username="+url.QueryEscape(email), &users); err != nil {
		return err
	}
	for _, u := range users {
		if !p.marked || !p.made(u) {
			return errNameTaken
		}
		if err := p.write(ctx, http.MethodDelete, "/users/"+url.PathEscape(u.ID), nil); err != nil && !hasStatus(err, http.StatusNotFound) {
			return err
		}
	}
	return nil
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
