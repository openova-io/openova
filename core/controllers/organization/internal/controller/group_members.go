package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// groupMembersPage is the page size of the member list of a group.
const groupMembersPage = 100

// kcUser is the part of a Keycloak user this file reads.
type kcUser struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"emailVerified"`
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
		out = append(out, GroupMember(u))
	}
	return out, nil
}

// ownerEmails returns the e-mail of every entry of the owner roster of org.
func ownerEmails(org *orgapi.Organization) []string {
	emails := make([]string, 0, len(org.Spec.Owners))
	for _, o := range org.Spec.Owners {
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

	have := map[string]bool{}
	for _, m := range members {
		email := strings.ToLower(strings.TrimSpace(m.Email))
		if want[email] {
			have[email] = true
			continue
		}
		if _, err := k.adminDo(ctx, tok, http.MethodDelete, membershipPath(realm, m.ID, groupID), nil); err != nil {
			return err
		}
	}
	for _, email := range order {
		if have[email] {
			continue
		}
		id, err := k.ensureUser(ctx, tok, realm, email)
		if err != nil {
			return err
		}
		if _, err := k.adminDo(ctx, tok, http.MethodPut, membershipPath(realm, id, groupID), nil); err != nil {
			return err
		}
	}
	return nil
}

// membershipPath is the Admin REST path of one user's place in one group.
func membershipPath(realm, userID, groupID string) string {
	return realm + "/users/" + url.PathEscape(userID) + "/groups/" + url.PathEscape(groupID)
}

// groupMembers reads every member of the group, page by page.
func (k *LiveKeycloak) groupMembers(ctx context.Context, tok, realm, groupID string) ([]kcUser, error) {
	var all []kcUser
	for {
		path := realm + "/groups/" + url.PathEscape(groupID) + "/members?first=" +
			strconv.Itoa(len(all)) + "&max=" + strconv.Itoa(groupMembersPage)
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
// account when there is none.
func (k *LiveKeycloak) ensureUser(ctx context.Context, tok, realm, email string) (string, error) {
	id, err := k.userIDByEmail(ctx, tok, realm, email)
	if err != nil || id != "" {
		return id, err
	}
	_, createErr := k.adminDo(ctx, tok, http.MethodPost, realm+"/users", map[string]any{
		"username":        email,
		"email":           email,
		"emailVerified":   true,
		"enabled":         true,
		"requiredActions": []string{},
	})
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
func (k *LiveKeycloak) userIDByEmail(ctx context.Context, tok, realm, email string) (string, error) {
	var users []kcUser
	if err := k.adminGet(ctx, tok, realm+"/users?exact=true&email="+url.QueryEscape(email), &users); err != nil {
		return "", err
	}
	for _, u := range users {
		if strings.EqualFold(u.Email, email) {
			return u.ID, nil
		}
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
