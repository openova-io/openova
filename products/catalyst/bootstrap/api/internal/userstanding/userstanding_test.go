package userstanding

import (
	"context"
	"errors"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
)

// fakeUsers is a sign-in server with one user, u-1. Its groups and roles are
// those of the user asked about; support@example.com is always an admin.
type fakeUsers struct {
	groups   []string
	err      error // of the reads of groups and of roles
	state    keycloak.UserState
	stateErr error
	roles    []keycloak.RealmRole
}

func (f *fakeUsers) UserState(_ context.Context, id string) (keycloak.UserState, error) {
	if f.stateErr != nil {
		return keycloak.UserUnknown, f.stateErr
	}
	switch id {
	case "u-1":
		return f.state, nil
	case "support":
		return keycloak.UserEnabled, nil
	}
	return keycloak.UserMissing, nil
}

func (f *fakeUsers) UserIDByEmail(_ context.Context, email string) (string, error) {
	if f.stateErr != nil {
		return "", f.stateErr
	}
	if email != "ada@example.com" || f.state == keycloak.UserMissing {
		return "", nil
	}
	return "u-1", nil
}

func (f *fakeUsers) UserStateByEmail(ctx context.Context, email string) (keycloak.UserState, error) {
	if email != "ada@example.com" {
		return keycloak.UserMissing, f.stateErr
	}
	return f.UserState(ctx, "u-1")
}

func (f *fakeUsers) ListUserEffectiveRealmRoles(_ context.Context, id string) ([]keycloak.RealmRole, error) {
	if id != "u-1" {
		return nil, errors.New("no user of the id " + id)
	}
	return f.roles, f.err
}

func (f *fakeUsers) UserGroupPaths(_ context.Context, email string) ([]string, error) {
	if email == "support@example.com" {
		return []string{sovereignAdminsGroup}, nil
	}
	return f.groups, f.err
}

// check asks code about the sign-in by code and sovereign about the rest.
func check(code, sovereign *fakeUsers) Check {
	return Check{Code: func() (Users, error) { return code, nil }, Sovereign: func() (Users, error) { return sovereign, nil }}
}

func TestRefusal(t *testing.T) {
	down := errors.New("down")
	admins := []string{"/openova-users", "/Sovereign-Admins"}
	byCode := auth.Person{Email: "ada@example.com", CodeUser: "u-1"}
	admin := auth.Person{Email: "ada@example.com", CodeUser: "u-1", Admin: true}
	owner := auth.Person{Email: "owner@example.com", CodeUser: "u-1", Admin: true}
	handover := auth.Person{Email: "ada@example.com", RealmUser: "u-1", Admin: true}
	unnamed := auth.Person{Email: "ada@example.com"}
	stranger := auth.Person{Email: "tool@example.com"}
	realm := auth.Person{Email: "ada@example.com", RealmUser: "u-1", RealmToken: true, Roles: "catalyst-admin catalyst-viewer"}
	noSubject := auth.Person{Email: "ada@example.com", RealmToken: true, Roles: "catalyst-admin"}
	support := auth.Person{Email: "support@example.com", RealmUser: "support", Admin: true, Initiator: "ada@example.com"}
	supportUnnamed := auth.Person{Email: "support@example.com", Initiator: "ada@example.com"}
	supportOfOwner := auth.Person{Email: "support@example.com", RealmUser: "support", Admin: true, Initiator: "owner@example.com"}

	for name, tc := range map[string]struct {
		person   auth.Person
		state    keycloak.UserState
		stateErr error
		groups   []string
		groupErr error
		roles    []string
		noRealm  bool
		want     string
		unknown  bool
	}{
		"user enabled":                    {person: byCode, state: keycloak.UserEnabled},
		"user deleted":                    {person: byCode, state: keycloak.UserMissing, want: refusalDeleted},
		"user disabled":                   {person: byCode, state: keycloak.UserDisabled, want: refusalDisabled},
		"server down":                     {person: byCode, stateErr: down, unknown: true},
		"admin in the group":              {person: admin, state: keycloak.UserEnabled, groups: admins},
		"admin taken out of the group":    {person: admin, state: keycloak.UserEnabled, groups: admins[:1], want: refusalRole},
		"admin, groups unknown":           {person: admin, state: keycloak.UserEnabled, groupErr: down, unknown: true},
		"configured owner, not in group":  {person: owner, state: keycloak.UserEnabled},
		"configured owner, disabled":      {person: owner, state: keycloak.UserDisabled, want: refusalDisabled},
		"hand-over, in the group":         {person: handover, state: keycloak.UserEnabled, groups: admins},
		"hand-over, taken out":            {person: handover, state: keycloak.UserEnabled, want: refusalRole},
		"hand-over, deleted":              {person: handover, state: keycloak.UserMissing, want: refusalDeleted},
		"names no user, disabled":         {person: unnamed, state: keycloak.UserDisabled, want: refusalDisabled},
		"names no user, none exists":      {person: stranger, state: keycloak.UserEnabled},
		"realm token, roles held":         {person: realm, state: keycloak.UserEnabled, roles: []string{"catalyst-viewer", "catalyst-admin", "x"}},
		"realm token, a role taken away":  {person: realm, state: keycloak.UserEnabled, roles: []string{"catalyst-viewer"}, want: refusalRole},
		"realm token, user deleted":       {person: realm, state: keycloak.UserMissing, want: refusalDeleted},
		"realm token, realm not declared": {person: realm, state: keycloak.UserMissing, noRealm: true, unknown: true},

		"no subject, role held":       {person: noSubject, state: keycloak.UserEnabled, roles: []string{"catalyst-admin"}},
		"no subject, role taken away": {person: noSubject, state: keycloak.UserEnabled, want: refusalRole},
		"no subject, user deleted":    {person: noSubject, state: keycloak.UserMissing, want: refusalDeleted},
		"no subject, user disabled":   {person: noSubject, state: keycloak.UserDisabled, want: refusalDisabled},
		"no subject, server down":     {person: noSubject, stateErr: down, unknown: true},
		"no subject and no address":   {person: auth.Person{RealmToken: true}, state: keycloak.UserEnabled, unknown: true},

		"support session, its admin in the group":      {person: support, state: keycloak.UserEnabled, groups: admins},
		"support session, its admin by a realm role":   {person: support, state: keycloak.UserEnabled, roles: []string{"catalyst-owner"}},
		"support session, its admin taken out":         {person: support, state: keycloak.UserEnabled, groups: admins[:1], roles: []string{"catalyst-viewer"}, want: refusalRole},
		"support session, its admin deleted":           {person: support, state: keycloak.UserMissing, want: refusalDeleted},
		"support session, its admin disabled":          {person: support, state: keycloak.UserDisabled, groups: admins, want: refusalDisabled},
		"support session, groups unknown":              {person: support, state: keycloak.UserEnabled, groupErr: down, unknown: true},
		"support session of the configured owner":      {person: supportOfOwner, state: keycloak.UserEnabled},
		"support session, no user named, admin gone":   {person: supportUnnamed, state: keycloak.UserMissing, want: refusalDeleted},
		"support session, no user named, admin stands": {person: supportUnnamed, state: keycloak.UserEnabled, groups: admins},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OPERATOR_EMAIL", "owner@example.com")
			t.Setenv("CATALYST_KC_REALM", "sovereign")
			if tc.noRealm {
				t.Setenv("CATALYST_KC_REALM", "")
			}
			kc := &fakeUsers{groups: tc.groups, err: tc.groupErr, state: tc.state, stateErr: tc.stateErr}
			for _, role := range tc.roles {
				kc.roles = append(kc.roles, keycloak.RealmRole{Name: role})
			}
			got, err := check(kc, kc).Refusal(t.Context(), tc.person)
			if got != tc.want || (err != nil) != tc.unknown {
				t.Errorf("Refusal = %q, %v; want %q, unknown %v", got, err, tc.want, tc.unknown)
			}
		})
	}
}

// TestRefusal_LooksUpAnIDInItsOwnRealm: the two clients may name two
// realms, and an id of one is unknown to the other.
func TestRefusal_LooksUpAnIDInItsOwnRealm(t *testing.T) {
	known, other := &fakeUsers{state: keycloak.UserEnabled}, &fakeUsers{state: keycloak.UserMissing}
	if got, err := check(known, other).Refusal(t.Context(), auth.Person{CodeUser: "u-1"}); got != "" || err != nil {
		t.Errorf("a sign-in by code: %q, %v", got, err)
	}
	if got, err := check(other, known).Refusal(t.Context(), auth.Person{RealmUser: "u-1"}); got != "" || err != nil {
		t.Errorf("a hand-over: %q, %v", got, err)
	}
}
