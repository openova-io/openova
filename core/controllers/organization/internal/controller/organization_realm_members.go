package controller

// The accounts of an Organization's realm (ADR-0069).
//
// A realm holds two kinds of people. The members are the Organization's
// roster: this controller makes their accounts, places them and removes them.
// Everybody else is an application's own user, a bank's customer for example:
// the application made that account and answers for it, and nothing here
// deletes it or gives it a member group. One that holds an owner's address is
// switched off and parted from the owner's sign-in (switchOff). A link to an
// owner that stands on any account but the owner's own goes too (links). The
// account of a program is never switched off: it is no person's, Keycloak lets
// nobody sign in to it, and the program would stop.
//
// The mark tells them apart: the attribute organizationAttribute, set in the
// request that creates the account. The realm's user profile lets only an
// administrator see or change it (userProfile), so nobody puts it on or takes
// it off their own account. Nothing else is evidence, a member group neither:
// somebody else may have made it the group every new account gets.
//
// An account that this controller switched off carries a second mark of the same
// kind (switchedOffAttribute), until it is on again. It tells it from an account
// that somebody else switched off, also after the address has left the roster.
//
// A member's account goes with its person when the address changes
// (organization_realm_address.go).
//
// The realm carries the first mark too. In a realm without it an account without the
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
	// take over, and a realm holds one account per address. switchOff adds what
	// became of the account and what the Organization does next.
	errAddressTaken = errors.New("an account that an application of the Organization made already holds this address in the Organization's realm, and this person gets no access")

	// errNameTaken refuses a member whose address another account carries as its
	// user name: a realm holds one account per user name, and that account is
	// another person's.
	errNameTaken = errors.New("another account in the Organization's realm has this address as its user name: " +
		"it is left as it is and this person gets no access until whoever runs the application that made it, or a sovereign-admin in that realm, gives it another user name or removes it")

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
// removed only for a reason the roster or the address gives, and never because
// its person's address changed, on whichever side first (follow, leaves).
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

	var keep map[string]bool
	leave := func(u kcUser) { p.remove(ctx, u, in) }
	if p.marked {
		f := p.follow(ctx, want, accounts, in)
		keep, leave = f.keep, func(u kcUser) { f.leaves(ctx, u, in) }
		p.links(ctx, want, accounts, keep)
	}
	settled := map[string]bool{} // the addresses that need no new account
	var stay, left []kcUser
	for _, id := range slices.Sorted(maps.Keys(accounts)) {
		u := accounts[id]
		m, known := want[u.address()]
		switch {
		case keep[id]:
			settled[u.address()] = true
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
		for _, u := range left {
			leave(u)
		}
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
		for _, u := range left {
			leave(u)
		}
	case len(left) > 0:
		p.refused = append(p.refused, fmt.Errorf("no owner has an account in the Organization's realm yet: "+
			"%d of people who are no longer owners stay until one has", len(left)))
	}
	if p.marked {
		return nil
	}
	return p.markRealm(ctx, standing)
}

// links makes the links to the Sovereign's realm agree with the addresses. After
// the first sign-in Keycloak goes by the link alone, whatever address either side
// has by then, and the roster goes by the address. So the link of an owner's
// identity stands on the owner's own account or nowhere, and the owner's account
// is linked to nobody else. An address can move on both sides: an application
// gives its customer another one, a sovereign-admin gives one to another person.
//
// An account parted here is left on: it does not hold the owner's address, or it
// is the owner's. One that holds it and is a customer's is addMember's to judge.
//
// An account made here whose address is not on the roster keeps its link, and so
// do the accounts of keep (follow): the link says whose it is.
func (p *realmPass) links(ctx context.Context, want map[string]RealmMember, accounts map[string]kcUser, keep map[string]bool) {
	own := map[string]kcUser{}
	for id, u := range accounts {
		if p.made(u) && !keep[id] {
			own[u.address()] = u
		}
	}
	for _, email := range slices.Sorted(maps.Keys(want)) {
		if m := want[email]; m.Held || m.Unproven {
			continue
		}
		if err := p.linksOf(ctx, want, email, own[email], keep); err != nil {
			p.refuse(email, fmt.Errorf("the links to the Sovereign's sign-in could not be compared with this owner's address, every pass tries again: %w", err))
		}
	}
}

// linksOf does it for one owner. own is the owner's account, empty when there is
// none yet.
func (p *realmPass) linksOf(ctx context.Context, want map[string]RealmMember, email string, own kcUser, keep map[string]bool) error {
	person, err := p.sovereign.userIDByEmail(ctx, p.sovereignTok, url.PathEscape(p.sovereign.realm), email)
	if errors.Is(err, errAddressNotProven) || errors.Is(err, errProgramsAddress) {
		// Whose address it is nobody has shown, so there is nothing to compare
		// with. The groups' step reports it, and the provider lets nobody in.
		return nil
	} else if err != nil {
		return err
	}
	var look []kcUser
	if person != "" {
		if err := p.get(ctx, "/users?idpAlias="+brokerAlias+"&idpUserId="+url.QueryEscape(person), &look); err != nil {
			return err
		}
		look = slices.DeleteFunc(look, func(u kcUser) bool {
			_, listed := want[u.address()]
			return keep[u.ID] || u.address() == email || p.made(u) && !listed
		})
	}
	if own.ID != "" {
		look = append(look, own)
	}
	for _, u := range look {
		path := "/users/" + url.PathEscape(u.ID)
		linked, err := p.linkedTo(ctx, path)
		if err != nil {
			return err
		}
		if linked == "" || (linked == person) == (u.ID == own.ID) {
			continue
		}
		// The sessions go before the link too: without the link no later pass
		// finds the account, so a refusal here has to leave it.
		if err := p.endSessions(ctx, path); err != nil {
			return err
		}
		if err := p.part(ctx, path); err != nil {
			return err
		}
	}
	return nil
}

// linkedTo is the id of the person of the Sovereign's realm the account is
// linked to, or "".
func (p *realmPass) linkedTo(ctx context.Context, path string) (string, error) {
	var links []struct {
		IdentityProvider string `json:"identityProvider"`
		UserID           string `json:"userId"`
	}
	if err := p.get(ctx, path+"/federated-identity", &links); err != nil {
		return "", err
	}
	for _, link := range links {
		if link.IdentityProvider == brokerAlias {
			return link.UserID, nil
		}
	}
	return "", nil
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

// switchOff refuses the address the account holds, switches the account off and
// parts it from the owner's sign-in. Left on, it would take the owner in at the
// first sign-in through the Sovereign's realm: Keycloak links the two by the
// address and calls it proven, and whoever has the account's password would
// share it with the owner. In a realm without the mark the account may be a
// member's, so nothing is changed. A program's account is refused and left as it
// is, in every realm; so is one of which Keycloak does not say whose it is.
//
// The order matters: an account that is on could be linked again at once. Every
// pass repeats the parting while the account holds the address, also for one
// somebody else switched off: nothing in Keycloak tells whether an earlier pass
// came to its end.
func (p *realmPass) switchOff(ctx context.Context, u kcUser) error {
	if program, err := p.master.programs(ctx, p.masterTok, p.base, u); err != nil {
		return err
	} else if program {
		return errProgramsAddress
	}
	if !p.marked {
		return errAddressTaken
	}
	path := "/users/" + url.PathEscape(u.ID)
	if u.Enabled {
		var account map[string]any
		err := p.get(ctx, path, &account)
		if err == nil {
			// In one request: no account is off without the mark that says why.
			attributes, _ := account["attributes"].(map[string]any)
			account["attributes"] = overlay(attributes, map[string]any{switchedOffAttribute: []string{p.want.Slug}})
			account["enabled"] = false
			err = p.write(ctx, http.MethodPut, path, account)
		}
		if err != nil {
			return fmt.Errorf("%w: that account is on still, every pass tries again; one that breaks the realm's user profile "+
				"has to get valid attributes first, or be removed: %w", errAddressTaken, err)
		}
	}
	if err := p.part(ctx, path); err != nil {
		return fmt.Errorf("%w: that account is switched off, but its link to the Sovereign's sign-in or its sessions are there still, "+
			"every pass tries again and it stays off until then: %w", errAddressTaken, err)
	}
	return fmt.Errorf("%w: that account is switched off until whoever runs the application, or a sovereign-admin in that realm, gives it another address, "+
		"and another user name where that is the address too, and switches it on again, or removes it", errAddressTaken)
}

// switchedOffAttribute marks an account that switchOff switched off, with the
// slug of the Organization.
const switchedOffAttribute = "openova.switched-off"

// switchedOff reads the accounts this controller switched off and says how many
// wait for a person: the members' that are set aside (setAsideAttribute), and the
// customers'. An address that an owner still has was refused by name in
// this pass (addMember); the others would be forgotten: their owner was taken off
// the roster. None is switched on here, since nothing in the realm shows whose
// its password is. One that is on again loses the mark.
func (p *realmPass) switchedOff(ctx context.Context) error {
	if !p.marked {
		return nil // nobody is switched off in such a realm
	}
	marked := func(mark string) ([]kcUser, error) {
		return p.master.accounts(ctx, p.masterTok, p.base+"/users?q="+url.QueryEscape(mark+":"+p.want.Slug))
	}
	members, err := marked(setAsideAttribute)
	if err != nil {
		return err
	}
	accounts, err := marked(switchedOffAttribute)
	if err != nil {
		return err
	}
	if aside := len(members) - len(slices.DeleteFunc(slices.Clone(members), p.setAside)); aside > 0 {
		p.waiting = append(p.waiting, fmt.Errorf("%d of the members' accounts are set aside and switched off, because the address in spec.owners is not the one the person has at the Sovereign, or that one is not verified there: "+
			"with the same verified address on both sides each goes on with its data; if the person left, a sovereign-admin removes the account, found in the Organization's realm by the attribute %s (runbook 2.13)", aside, setAsideAttribute))
	}
	named := map[string]bool{}
	for _, m := range p.want.Members {
		named[strings.ToLower(strings.TrimSpace(m.Email))] = !m.Held && !m.Unproven
	}
	waiting := 0
	for _, u := range accounts {
		switch {
		case !slices.Equal(u.Attributes[switchedOffAttribute], []string{p.want.Slug}):
		case u.Enabled:
			if err := p.unmark(ctx, u); err != nil {
				p.waiting = append(p.waiting, fmt.Errorf("the mark %s could not be taken off an account that is on again, every pass tries again: %w", switchedOffAttribute, err))
			}
		case !named[u.address()]:
			waiting++
		}
	}
	if waiting > 0 {
		p.waiting = append(p.waiting, fmt.Errorf("%d of the accounts that applications of the Organization made are switched off still, because an owner's address stood on them: "+
			"a sovereign-admin finds them in the Organization's realm by the attribute %s, settles whose each is and switches it on, or removes it (runbook 2.13)", waiting, switchedOffAttribute))
	}
	return nil
}

// unmark takes the mark off an account that is on again. Whether it is on is left
// out of the request: who switches it off between the read and the write keeps it
// off.
func (p *realmPass) unmark(ctx context.Context, u kcUser) error {
	path := "/users/" + url.PathEscape(u.ID)
	var account map[string]any
	if err := p.get(ctx, path, &account); err != nil {
		if hasStatus(err, http.StatusNotFound) {
			return nil
		}
		return err
	}
	attributes, _ := account["attributes"].(map[string]any)
	delete(attributes, switchedOffAttribute)
	delete(account, "enabled")
	if err := p.write(ctx, http.MethodPut, path, account); err != nil && !hasStatus(err, http.StatusNotFound) {
		return err
	}
	return nil
}

// part takes the account's link to the Sovereign's realm away and ends its
// sessions. With the link the owner would sign in to this account whatever
// address it has by then, and a session from before would live again as soon as
// the account is on.
func (p *realmPass) part(ctx context.Context, path string) error {
	linked, err := p.linkedTo(ctx, path)
	if err != nil {
		return err
	}
	if linked != "" {
		if err := p.write(ctx, http.MethodDelete, path+"/federated-identity/"+brokerAlias, nil); err != nil && !hasStatus(err, http.StatusNotFound) {
			return err
		}
	}
	return p.endSessions(ctx, path)
}

// endSessions ends the account's sessions, the offline ones too.
func (p *realmPass) endSessions(ctx context.Context, path string) error {
	if err := p.write(ctx, http.MethodPost, path+"/logout", nil); err != nil {
		return err
	}
	return p.endOffline(ctx, path)
}

// endOffline ends the account's offline sessions, which a logout leaves. The
// list of consents names the clients that hold one; the consents stay.
func (p *realmPass) endOffline(ctx context.Context, path string) error {
	var consents []struct {
		AdditionalGrants []struct {
			Client string `json:"client"`
		} `json:"additionalGrants"`
	}
	if err := p.get(ctx, path+"/consents", &consents); err != nil {
		return err
	}
	for _, consent := range consents {
		for _, grant := range consent.AdditionalGrants {
			var sessions []struct {
				ID string `json:"id"`
			}
			if err := p.get(ctx, path+"/offline-sessions/"+url.PathEscape(grant.Client), &sessions); err != nil {
				return err
			}
			for _, session := range sessions {
				err := p.write(ctx, http.MethodDelete, "/sessions/"+url.PathEscape(session.ID)+"?isOffline=true", nil)
				if err != nil && !hasStatus(err, http.StatusNotFound) {
					return err
				}
			}
		}
	}
	return nil
}

// freeName makes sure that no account has the address as its user name. One made
// here has it from before its person's address changed: it is named by its id
// from now on. Any other account is left alone.
func (p *realmPass) freeName(ctx context.Context, email string) error {
	u, err := p.named(ctx, email)
	if err != nil || u == nil {
		return err
	}
	if !p.marked || !p.made(*u) {
		return errNameTaken
	}
	path := "/users/" + url.PathEscape(u.ID)
	var account map[string]any
	if err := p.get(ctx, path, &account); err != nil {
		return err
	}
	account["username"] = u.ID
	return p.write(ctx, http.MethodPut, path, account)
}

// named returns the realm's account with this user name, or nil.
func (p *realmPass) named(ctx context.Context, name string) (*kcUser, error) {
	var users []kcUser
	if err := p.get(ctx, "/users?exact=true&username="+url.QueryEscape(name), &users); err != nil {
		return nil, err
	}
	for _, u := range users {
		if strings.EqualFold(u.Username, name) {
			return &u, nil
		}
	}
	return nil, nil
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
