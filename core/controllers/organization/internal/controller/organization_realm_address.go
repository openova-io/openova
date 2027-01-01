package controller

// A person of the roster whose address changes (ADR-0069).
//
// The roster names people by their address; what an application keeps of a
// person hangs on the id of the account. The link to the Sovereign's realm says
// whose an account is, whatever address either side has by then. So an account
// made here goes with its person: it takes the address the person has at the
// Sovereign as soon as the roster names that one and it is verified there. Until
// then, and also where only the roster has changed yet (leaves), the account is set
// aside: switched off, without an address, named by its id
// and with the mark setAsideAttribute. Whoever has the old address by then gets an
// account of their own. Keycloak refuses an address also while another account has
// it as its user name, so the user name goes with the address.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// setAsideAttribute marks an account whose person has an address that the roster
// does not name yet, or that is not verified, with the slug of the Organization.
const setAsideAttribute = "openova.set-aside"

// offBeforeAttribute says of an account set aside that somebody had switched it
// off before. It stays off when it goes on with its person.
const offBeforeAttribute = "openova.off-before"

// errOthersAnswer is a read of one account that answered with another one.
var errOthersAnswer = errors.New("the Sovereign's sign-in answered with another account than the one asked for")

// follower takes the accounts made here after their persons, in one pass.
type follower struct {
	*realmPass
	roster   map[string]RealmMember
	accounts map[string]kcUser // as the pass goes on with them
	keep     map[string]bool   // no later step parts or removes these
	nobodys  map[string]bool   // nobody signed in to these, or the person is gone
	moving   map[string]string // the new address, by the account's id
	listed   map[string]bool   // the roster names the person's address
	doubted  map[string]bool   // the person's address is not verified
}

// follow changes accounts to what it wrote. What it returns keeps the accounts
// that no later step of the pass may part from their person or remove: those set
// aside, and those that could not be read or moved.
func (p *realmPass) follow(ctx context.Context, want map[string]RealmMember, accounts map[string]kcUser, in map[string]map[string]bool) *follower {
	f := &follower{p, want, accounts, map[string]bool{}, map[string]bool{}, map[string]string{}, map[string]bool{}, map[string]bool{}}
	ids := slices.Sorted(maps.Keys(accounts))
	for _, id := range ids {
		if p.made(accounts[id]) {
			f.judge(ctx, accounts[id])
		}
	}
	for _, id := range ids {
		if to := f.moving[id]; to != "" {
			f.move(ctx, id, to, in)
		}
	}
	for _, id := range ids {
		if u := accounts[id]; f.keep[id] && p.setAside(u) {
			p.leaveGroups(ctx, u, "", in)
		}
	}
	return f
}

// leaves takes the account of somebody whose address left the roster off the
// Organization. While the roster has an address whose account nobody has signed in
// to, or that has none yet, the two may be one person whose new address was
// entered before it was changed at the Sovereign. Nothing tells that from one
// person replaced by another, so the account is set aside and not removed. An
// account nobody signed in to, or whose person is gone, has nothing to lose.
//
// The unused account counts as none, so that a pass that was cut, or could not
// write, is made good by the next one.
func (f *follower) leaves(ctx context.Context, u kcUser, in map[string]map[string]bool) {
	used := map[string]bool{}
	for id, a := range f.accounts {
		if f.made(a) && !f.nobodys[id] {
			used[a.address()] = true
		}
	}
	joined := false
	for email := range f.roster {
		joined = joined || !used[email]
	}
	if !joined || f.nobodys[u.ID] {
		f.remove(ctx, u, in)
		return
	}
	f.putAside(ctx, u)
	f.leaveGroups(ctx, u, "", in)
}

// waits says how many accounts are set aside at the end of the pass, and why.
func (f *follower) waits() {
	unnamed, doubted := 0, 0
	for id, u := range f.accounts {
		switch {
		case !f.keep[id] || !f.setAside(u):
		case f.doubted[id]:
			doubted++
		case !f.listed[id]:
			unnamed++
		}
	}
	for _, kind := range []struct {
		count      int
		why, first string
	}{
		{doubted, "the address the person has at the Sovereign is not verified", "a sovereign-admin settles the address there and spec.owners names it"},
		{unnamed, "spec.owners does not name the address the person has at the Sovereign", "bring the two together"},
	} {
		if kind.count > 0 {
			f.waiting = append(f.waiting, fmt.Errorf("%d of the members' accounts are set aside and switched off, because %s: %s, and the account goes on with its data; "+
				"or, if the person left, a sovereign-admin removes it from the Organization's realm, where it carries the attribute %s (runbook 2.13)", kind.count, kind.why, kind.first, setAsideAttribute))
		}
	}
}

// judge says what becomes of one account.
func (f *follower) judge(ctx context.Context, u kcUser) {
	person, err := f.personOf(ctx, u)
	if err != nil {
		f.fails(u, err)
		return
	}
	now, aside := person.address(), f.setAside(u)
	moved := now != u.address() || strings.Contains(u.Username, "@") && !strings.EqualFold(u.Username, now)
	m, listed := f.roster[now]
	// Where the roster names the address the account was made for, it may only be
	// behind. A sign-in writes the new address into the account; the user name
	// stays.
	old, behind := f.roster[u.address()]
	if !behind {
		old, behind = f.roster[strings.ToLower(u.Username)]
	}
	proven := now != "" && person.EmailVerified
	f.listed[u.ID] = listed && !m.Unproven
	f.doubted[u.ID] = person.ID != "" && (!proven || m.Unproven)
	switch {
	case person.ID == "":
		f.nobodys[u.ID] = true
	case !moved && !aside:
	case proven && listed && !m.Held && !m.Unproven:
		f.keep[u.ID], f.moving[u.ID] = true, now
	case aside && !u.Enabled, proven && listed, m.Held, behind && old.Held:
		f.keep[u.ID] = true
	case aside || listed || behind:
		f.putAside(ctx, u)
	}
}

// putAside switches the account off and frees its address. The sessions go
// first: no later pass looks for those of an account that carries the mark.
func (f *follower) putAside(ctx context.Context, u kcUser) {
	f.keep[u.ID] = true
	if err := f.endSessions(ctx, "/users/"+url.PathEscape(u.ID)); err != nil {
		f.fails(u, err)
		return
	}
	u = f.note(u, true, !u.Enabled)
	u.Username, u.Email, u.EmailVerified, u.Enabled = u.ID, "", false, false
	f.edit(ctx, u)
}

// move gives the account the address its person has by now. Two persons can have
// changed theirs for each other's, so an address is freed first where another
// account made here has it.
func (f *follower) move(ctx context.Context, id, to string, in map[string]map[string]bool) {
	u := f.accounts[id]
	for _, other := range slices.Sorted(maps.Keys(f.accounts)) {
		h := f.accounts[other]
		if other == id || !f.made(h) || h.address() != to && !strings.EqualFold(h.Username, to) {
			continue
		}
		switch {
		case h.address() != to:
			h.Username = h.ID
			f.edit(ctx, h)
		case f.nobodys[other]:
			// Made for the new address before this account could follow.
			if f.remove(ctx, h, in) {
				delete(f.accounts, other)
			}
		case f.moving[other] != "":
			h.Username, h.Email, h.EmailVerified = h.ID, "", false
			f.edit(ctx, h)
		case !f.keep[other]:
			f.putAside(ctx, h)
		}
	}
	holder, err := f.accountOf(ctx, to)
	if err == nil && (holder == nil || holder.ID == id) {
		holder, err = f.named(ctx, to)
	}
	switch {
	case err != nil:
		f.fails(u, err)
		return
	case holder != nil && holder.ID != id:
		// An application's user has it: addMember refuses the address and says
		// what to do. The person goes on with this account until then, and the
		// old address is free for whoever the roster names with it.
		if _, listed := f.roster[u.address()]; listed && u.address() != to {
			u.Username, u.Email, u.EmailVerified = u.ID, "", false
			if !f.edit(ctx, u) {
				return
			}
		}
		if !f.setAside(u) {
			f.place(ctx, u, f.roster[to].Group, in)
		}
		return
	}
	// A user name that Keycloak gave at a first sign-in stays.
	if strings.Contains(u.Username, "@") || u.Username == u.ID {
		u.Username = to
	}
	// Only what was switched off here is switched on here.
	u.Email, u.EmailVerified, u.Enabled = to, true, u.Enabled || f.setAside(u) && len(u.Attributes[offBeforeAttribute]) == 0
	if f.edit(ctx, f.note(u, false, false)) {
		delete(f.keep, id)
	}
}

// note is the account with the marks of one set aside, or without them.
func (f *follower) note(u kcUser, aside, off bool) kcUser {
	u.Attributes = maps.Clone(u.Attributes)
	for name, on := range map[string]bool{setAsideAttribute: aside, offBeforeAttribute: off} {
		delete(u.Attributes, name)
		if on {
			u.Attributes[name] = []string{f.want.Slug}
		}
	}
	return u
}

// edit writes the names of an account, whether it is on, and its marks, in one
// request. It reports whether that was done.
func (f *follower) edit(ctx context.Context, u kcUser) bool {
	path := "/users/" + url.PathEscape(u.ID)
	var account map[string]any
	if err := f.get(ctx, path, &account); err != nil {
		f.fails(f.accounts[u.ID], err)
		return false
	}
	attributes, _ := account["attributes"].(map[string]any)
	attributes = overlay(attributes, nil)
	for _, name := range []string{setAsideAttribute, offBeforeAttribute} {
		delete(attributes, name)
		if mark := u.Attributes[name]; len(mark) > 0 {
			attributes[name] = mark
		}
	}
	account["attributes"] = attributes
	account["username"], account["email"], account["emailVerified"], account["enabled"] = u.Username, u.Email, u.EmailVerified, u.Enabled
	if err := f.write(ctx, http.MethodPut, path, account); err != nil {
		f.fails(f.accounts[u.ID], err)
		return false
	}
	f.accounts[u.ID] = u
	return true
}

// fails notes an account that stays as it is until a later pass.
func (f *follower) fails(u kcUser, err error) {
	f.keep[u.ID] = true
	f.refuse(cmp.Or(u.address(), u.Username), fmt.Errorf("this person's account could not be brought to the address the person has at the Sovereign, every pass tries again: %w", err))
}

func (p *realmPass) setAside(u kcUser) bool {
	return slices.Equal(u.Attributes[setAsideAttribute], []string{p.want.Slug})
}

// personOf reads the person of the Sovereign's realm the account is linked to.
// The answer is empty when there is none, or none any more.
func (p *realmPass) personOf(ctx context.Context, u kcUser) (kcUser, error) {
	id, err := p.linkedTo(ctx, "/users/"+url.PathEscape(u.ID))
	if err != nil || id == "" {
		return kcUser{}, err
	}
	var person kcUser
	err = p.sovereign.adminGet(ctx, p.sovereignTok, url.PathEscape(p.sovereign.realm)+"/users/"+url.PathEscape(id), &person)
	switch {
	case hasStatus(err, http.StatusNotFound):
		return kcUser{}, nil
	case err != nil:
		return kcUser{}, err
	case person.ID != id:
		return kcUser{}, errOthersAnswer
	}
	return person, nil
}
