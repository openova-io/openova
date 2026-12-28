// Package userstanding asks the sign-in server whether a person may still hold
// a session, and holds the rule of who is an admin of the Sovereign.
package userstanding

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentadmission"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/realmclient"
)

// sovereignAdminsGroup is the canonical KC group whose
// membership confers console admin (mirrors the realm import's
// /sovereign-admins group + every app's groups-claim JMESPath).
const sovereignAdminsGroup = "/sovereign-admins"

// The reasons a person may no longer hold a session.
const (
	refusalDeleted  = "the user was deleted"
	refusalDisabled = "the user is disabled"
	refusalRole     = "the user lost the role"
)

var (
	errRealmUnset = errors.New("the realm of a realm token is not known: CATALYST_KC_REALM is not set")
	errNamesNoOne = errors.New("the realm token names no user: it has no subject and no address")
)

// Users is what the questions need of the Keycloak client.
type Users interface {
	UserState(ctx context.Context, userID string) (keycloak.UserState, error)
	UserIDByEmail(ctx context.Context, email string) (string, error)
	UserStateByEmail(ctx context.Context, email string) (keycloak.UserState, error)
	UserGroupPaths(ctx context.Context, email string) ([]string, error)
	ListUserEffectiveRealmRoles(ctx context.Context, userID string) ([]keycloak.RealmRole, error)
}

// Check reads the users of the realm of the sign-in by code and of the
// Sovereign's realm. An id of one realm is unknown to the other.
type Check struct {
	Code, Sovereign func() (Users, error)
}

// FromEnvironment is the Check with the clients that sign the users in.
func FromEnvironment() Check {
	return Check{Code: users(realmclient.Code), Sovereign: users(realmclient.Sovereign)}
}

func users(client func() (*keycloak.Client, error)) func() (Users, error) {
	return func() (Users, error) { return client() }
}

// Refusal says why p may no longer hold the session, or "" when the user
// exists, is enabled and has the role the session claims. It is the question
// of auth.NewStanding.
func (c Check) Refusal(ctx context.Context, p auth.Person) (refusal string, err error) {
	if p.RealmToken && os.Getenv("CATALYST_KC_REALM") == "" {
		// The validator and the client below then name two realms by default:
		// the user of one is not missing because the other does not know it.
		return "", errRealmUnset
	}
	if p.Initiator != "" {
		if refusal, err = c.initiator(ctx, p.Initiator); refusal != "" || err != nil {
			return refusal, err
		}
	}
	if p.RealmToken && p.RealmUser == "" {
		if p.RealmUser, err = c.userID(ctx, p.Email); err != nil {
			return "", err
		}
		if p.RealmUser == "" {
			return refusalDeleted, nil
		}
	}
	if refusal, err = c.user(ctx, p); refusal != "" || err != nil {
		return refusal, err
	}
	switch {
	case p.Admin:
		return c.admin(ctx, p.Email)
	case p.RealmToken && p.Roles != "":
		return c.realmRoles(ctx, p)
	}
	return "", nil
}

// userID finds the user of a realm token that has no subject. The sign-in
// server wrote the token for a user, so none of its address ("") is a deletion.
func (c Check) userID(ctx context.Context, email string) (string, error) {
	if email == "" {
		return "", errNamesNoOne
	}
	kc, err := c.Sovereign()
	if err != nil {
		return "", err
	}
	return kc.UserIDByEmail(ctx, email)
}

// initiator judges the sovereign-admin behind a support session, who must still
// pass the door of "Enter org": as the owner, by the group or by a realm role.
// That door exists only on a Sovereign, whose users are of one realm.
func (c Check) initiator(ctx context.Context, email string) (string, error) {
	kc, err := c.Sovereign()
	if err != nil {
		return "", err
	}
	id, err := kc.UserIDByEmail(ctx, email)
	if err != nil {
		return "", err
	}
	if id == "" {
		if adminByOwnership(email) {
			return "", nil
		}
		return refusalDeleted, nil
	}
	if refusal, err := c.user(ctx, auth.Person{RealmUser: id}); refusal != "" || err != nil {
		return refusal, err
	}
	if refusal, err := c.admin(ctx, email); refusal == "" || err != nil {
		return "", err
	}
	roles, err := kc.ListUserEffectiveRealmRoles(ctx, id)
	if err != nil {
		return "", err
	}
	var held auth.RealmAccess
	for _, role := range roles {
		held.Roles = append(held.Roles, role.Name)
	}
	if !orgaccess.HasAdminRole(&auth.Claims{RealmAccess: held}) {
		return refusalRole, nil
	}
	return "", nil
}

// user says whether the user still exists and is enabled. A session
// that names no user is looked up by its address: no user of that address is
// then no deletion, for not each such session had one.
func (c Check) user(ctx context.Context, p auth.Person) (string, error) {
	client, id := c.Sovereign, p.RealmUser
	if p.CodeUser != "" {
		client, id = c.Code, p.CodeUser
	}
	if id == "" && p.Email == "" {
		return "", nil
	}
	kc, err := client()
	if err != nil {
		return "", err
	}
	var state keycloak.UserState
	if id != "" {
		state, err = kc.UserState(ctx, id)
	} else {
		state, err = kc.UserStateByEmail(ctx, p.Email)
	}
	switch {
	case err != nil:
		return "", err
	case state == keycloak.UserDisabled:
		return refusalDisabled, nil
	case state == keycloak.UserMissing && id != "":
		return refusalDeleted, nil
	}
	return "", nil
}

// admin applies the rule by which the sign-in by code gives the admin tier,
// but tells "not an admin" from "nobody can say": only the first ends a session.
func (c Check) admin(ctx context.Context, email string) (string, error) {
	if adminByOwnership(email) {
		return "", nil
	}
	kc, err := c.Sovereign()
	if err != nil {
		return "", err
	}
	paths, err := kc.UserGroupPaths(ctx, email)
	if err != nil {
		return "", err
	}
	if !InSovereignAdmins(paths) {
		return refusalRole, nil
	}
	return "", nil
}

// adminByOwnership: an admin whom no group makes one.
func adminByOwnership(email string) bool {
	sovereign := strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != ""
	return parentadmission.IsAdminEmail(email, sovereign) || IsConfiguredOwner(email)
}

// realmRoles refuses a realm token that carries a role its user no
// longer has; the browser's next token comes without it.
func (c Check) realmRoles(ctx context.Context, p auth.Person) (string, error) {
	kc, err := c.Sovereign()
	if err != nil {
		return "", err
	}
	roles, err := kc.ListUserEffectiveRealmRoles(ctx, p.RealmUser)
	if err != nil {
		return "", err
	}
	for _, carried := range strings.Fields(p.Roles) {
		if !slices.ContainsFunc(roles, func(r keycloak.RealmRole) bool { return r.Name == carried }) {
			return refusalRole, nil
		}
	}
	return "", nil
}

// InSovereignAdmins says whether the group paths of a user hold
// /sovereign-admins.
func InSovereignAdmins(paths []string) bool {
	return slices.ContainsFunc(paths, func(path string) bool {
		return strings.EqualFold(strings.TrimSpace(path), sovereignAdminsGroup)
	})
}

// IsConfiguredOwner reports whether `email` (already lowercased +
// trimmed) is the exactly-configured Sovereign owner (OPERATOR_EMAIL /
// orgEmail). This is the ONE identity that is admin-by-ownership: their
// mailbox proved control of the Sovereign's mail domain at PIN-issue, and
// they are the franchise owner the deployment was provisioned for. Anything
// else returns false — a NON-owner is NEVER elevated by this check.
func IsConfiguredOwner(email string) bool {
	owner := strings.ToLower(strings.TrimSpace(os.Getenv("OPERATOR_EMAIL")))
	return owner != "" && owner == email
}
