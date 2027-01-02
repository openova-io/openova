package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// groupMembersPage is the page size of a list of accounts.
const groupMembersPage = 100

// kcUser is the part of a Keycloak user this file reads.
type kcUser struct {
	ID            string              `json:"id"`
	Username      string              `json:"username"`
	Email         string              `json:"email"`
	EmailVerified bool                `json:"emailVerified"`
	Enabled       bool                `json:"enabled"`
	Attributes    map[string][]string `json:"attributes"`
}

// GroupMember is one person of an Organization's group.
type GroupMember struct {
	ID            string // the subject of the person's sign-in
	Email         string
	EmailVerified bool
}

// GroupMembers returns every member of the group, or an error; never a part
// of them.
func (k *LiveKeycloak) GroupMembers(ctx context.Context, groupID string) ([]GroupMember, error) {
	if strings.TrimSpace(groupID) == "" {
		return nil, fmt.Errorf("keycloak: group members: the group id is empty")
	}
	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return nil, err
	}
	users, err := k.groupMembers(ctx, tok, url.PathEscape(k.realm), groupID)
	if err != nil {
		return nil, err
	}
	out := make([]GroupMember, 0, len(users))
	for _, u := range users {
		out = append(out, GroupMember{ID: u.ID, Email: u.Email, EmailVerified: u.EmailVerified})
	}
	return out, nil
}

// address is the account's e-mail as the roster is compared with it.
func (u kcUser) address() string { return strings.ToLower(strings.TrimSpace(u.Email)) }

// errAddressNotProven refuses an account that carries an address nobody has
// proven. Whoever holds such an account may have typed the address in, so a
// right given to it is a right given to a stranger.
var errAddressNotProven = errors.New("keycloak: the account with this owner's e-mail address has not proven that it owns the mailbox, " +
	"so it gets no access: a sovereign-admin gives that account its own address back or removes it, and the owner then gets an account of their own")

// errProgramsAddress refuses an owner whose address the account of a program
// carries. A program is no person: its account gets no person's right, and it is
// left as it is, because switching it off stops the program.
var errProgramsAddress = errors.New("keycloak: the account of a program (a client that signs in by itself) carries this owner's e-mail address: " +
	"it is left as it is, and this owner gets no access until an administrator of that sign-in realm takes the address off the program's account")

// programUser begins the user name Keycloak gives the account of a client that
// signs in by itself. The client's id follows, in lower case.
const programUser = "service-account-"

// programs reports whether the account belongs to a program. The user name alone
// is no evidence, a person may carry one that looks like it: the client has to
// name the account as its own.
func (k *LiveKeycloak) programs(ctx context.Context, tok, realm string, u kcUser) (bool, error) {
	id, looks := strings.CutPrefix(strings.ToLower(u.Username), programUser)
	if !looks || id == "" {
		return false, nil
	}
	// The search finds the id in any case, and longer ones that contain it.
	for first := 0; ; first += groupMembersPage {
		var clients []struct {
			ID              string `json:"id"`
			ClientID        string `json:"clientId"`
			ServiceAccounts bool   `json:"serviceAccountsEnabled"`
		}
		if err := k.adminGet(ctx, tok, realm+"/clients?search=true&clientId="+url.QueryEscape(id)+
			"&first="+strconv.Itoa(first)+"&max="+strconv.Itoa(groupMembersPage), &clients); err != nil {
			return false, err
		}
		for _, c := range clients {
			if !c.ServiceAccounts || !strings.EqualFold(c.ClientID, id) {
				continue
			}
			var own kcUser
			if err := k.adminGet(ctx, tok, realm+"/clients/"+url.PathEscape(c.ID)+"/service-account-user", &own); err != nil {
				return false, err
			}
			if own.ID == u.ID {
				return true, nil
			}
		}
		if len(clients) < groupMembersPage {
			return false, nil
		}
	}
}

// accountError is the refusal of one account. It says whose, so the caller can
// go on with everybody else.
type accountError struct {
	Email string
	Err   error
}

func (e *accountError) Error() string { return e.Email + ": " + e.Err.Error() }
func (e *accountError) Unwrap() error { return e.Err }

// ownerEmails returns the e-mail of every entry of the owner roster of org.
func ownerEmails(org *orgapi.Organization) []string {
	people := org.Spec.People()
	emails := make([]string, 0, len(people))
	for _, o := range people {
		emails = append(emails, o.Email)
	}
	return emails
}

// EnsureGroupMembers makes the members of the group exactly the people of
// emails. The group is what the `groups` claim of a sign-in carries, and a
// workspace's sign-in gate admits by that claim, so a person missing here is
// refused there and a person left here after leaving the roster still passes.
//
// A person with no account yet gets one: no later event would add them, and
// the account opens only with the PIN sent to that mailbox. The account has no
// required action for the same reason: sign-in is by PIN, not by password.
//
// An account whose address is not verified is nobody's on the roster: it loses
// the group, and an owner's place is refused to it (errAddressNotProven). The
// account of a program is no person's: the same holds for it (errProgramsAddress).
//
// Every account is judged, also after one was refused: who leaves the roster is
// removed first, and one owner's refusal holds nobody else's place or removal.
// What was refused comes back together, each as an accountError; any other
// error means that the group was not looked at.
//
// A write that lost a race (the account was created, or the member left,
// between the read and the write) is an error or a re-read here and settles at
// the next reconcile.
func (k *LiveKeycloak) EnsureGroupMembers(ctx context.Context, groupID string, emails []string) error {
	if strings.TrimSpace(groupID) == "" {
		return fmt.Errorf("keycloak: group members: the group id is empty")
	}
	want := map[string]bool{}
	order := make([]string, 0, len(emails))
	for _, e := range emails {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" || want[e] {
			continue
		}
		want[e] = true
		order = append(order, e)
	}

	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return fmt.Errorf("keycloak: group members: %w", err)
	}
	realm := url.PathEscape(k.realm)
	members, err := k.groupMembers(ctx, tok, realm, groupID)
	if err != nil {
		return err
	}

	var refused []error
	refuse := func(email string, err error) { refused = append(refused, &accountError{Email: email, Err: err}) }
	have := map[string]bool{}
	for _, m := range members {
		if want[m.address()] && m.EmailVerified {
			program, err := k.programs(ctx, tok, realm, m)
			if err != nil {
				// Whose account it is was not answered: it stays as it is.
				refuse(m.address(), err)
			}
			if !program {
				have[m.address()] = true
				continue
			}
		}
		if _, err := k.adminDo(ctx, tok, http.MethodDelete, membershipPath(realm, m.ID, groupID), nil); err != nil {
			refuse(m.address(), err)
		}
	}
	for _, email := range order {
		if have[email] {
			continue
		}
		id, err := k.ensureUser(ctx, tok, realm, email)
		if err != nil {
			refuse(email, err)
			continue
		}
		if _, err := k.adminDo(ctx, tok, http.MethodPut, membershipPath(realm, id, groupID), nil); err != nil {
			refuse(email, err)
		}
	}
	return errors.Join(refused...)
}

// membershipPath is the Admin REST path of one user's place in one group.
func membershipPath(realm, userID, groupID string) string {
	return realm + "/users/" + url.PathEscape(userID) + "/groups/" + url.PathEscape(groupID)
}

// groupMembers reads every member of the group, page by page.
func (k *LiveKeycloak) groupMembers(ctx context.Context, tok, realm, groupID string) ([]kcUser, error) {
	return k.accounts(ctx, tok, realm+"/groups/"+url.PathEscape(groupID)+"/members")
}

// accounts reads a list of accounts to its end, page by page. list may carry a
// query.
func (k *LiveKeycloak) accounts(ctx context.Context, tok, list string) ([]kcUser, error) {
	var all []kcUser
	sep := "?"
	if strings.Contains(list, "?") {
		sep = "&"
	}
	for {
		path := list + sep + "first=" + strconv.Itoa(len(all)) + "&max=" + strconv.Itoa(groupMembersPage)
		var page []kcUser
		if err := k.adminGet(ctx, tok, path, &page); err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < groupMembersPage {
			return all, nil
		}
	}
}

// ensureUser returns the id of the account with this e-mail and creates the
// account when there is none. An account that has not proven the address and a
// program's are refused, never adopted.
func (k *LiveKeycloak) ensureUser(ctx context.Context, tok, realm, email string) (string, error) {
	id, err := k.userIDByEmail(ctx, tok, realm, email)
	if err != nil || id != "" {
		return id, err
	}
	account := map[string]any{
		"username":        email,
		"email":           email,
		"emailVerified":   true,
		"enabled":         true,
		"requiredActions": []string{},
	}
	_, createErr := k.adminDo(ctx, tok, http.MethodPost, realm+"/users", account)
	// Read back in both cases: the create answers no body, and a refused one
	// may have lost to a sign-in that created the same account.
	id, err = k.userIDByEmail(ctx, tok, realm, email)
	switch {
	case err != nil:
		return "", err
	case id != "":
		return id, nil
	case createErr != nil:
		return "", createErr
	}
	return "", fmt.Errorf("keycloak: the account created for an owner is not found by its e-mail")
}

// userIDByEmail returns the id of the account with exactly this e-mail, or "".
// It fails with errAddressNotProven when that account's address is not verified,
// and with errProgramsAddress when the account is a program's.
func (k *LiveKeycloak) userIDByEmail(ctx context.Context, tok, realm, email string) (string, error) {
	var users []kcUser
	if err := k.adminGet(ctx, tok, realm+"/users?exact=true&email="+url.QueryEscape(email), &users); err != nil {
		return "", err
	}
	for _, u := range users {
		if !strings.EqualFold(u.Email, email) {
			continue
		}
		if program, err := k.programs(ctx, tok, realm, u); err != nil {
			return "", err
		} else if program {
			return "", errProgramsAddress
		}
		if !u.EmailVerified {
			return "", errAddressNotProven
		}
		return u.ID, nil
	}
	return "", nil
}

// adminGet reads path and decodes the answer into out.
func (k *LiveKeycloak) adminGet(ctx context.Context, tok, path string, out any) error {
	body, err := k.adminDo(ctx, tok, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("keycloak: decode %s: %w", path, err)
	}
	return nil
}
