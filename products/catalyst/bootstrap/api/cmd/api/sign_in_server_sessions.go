package main

import (
	"cmp"
	"context"
	"os"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/realmclient"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store/supportsessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/userstanding"
)

// endRealmSessions ends a person's sessions at the sign-in server, with the
// service account that the sign-in by code uses (realmclient.CodeSecret).
func endRealmSessions(ctx context.Context, email string) error {
	secret, err := realmclient.CodeSecret()
	if err != nil {
		return err
	}
	return keycloak.New(
		cmp.Or(os.Getenv("CATALYST_OPENOVA_KC_ADDR"), os.Getenv("CATALYST_KC_ADDR"), "http://keycloak-zero.keycloak-zero.svc.cluster.local"),
		cmp.Or(os.Getenv("CATALYST_OPENOVA_KC_REALM"), os.Getenv("CATALYST_KC_REALM"), "openova"),
		cmp.Or(os.Getenv("CATALYST_OPENOVA_KC_SA_CLIENT_ID"), os.Getenv("CATALYST_KC_SA_CLIENT_ID"), "catalyst-zero-server"),
		secret,
	).EndUserSessions(ctx, email)
}

// newStanding asks the sign-in server whether a person may still hold a session
// and keeps what ended on the API's volume.
func newStanding() *auth.Standing {
	return auth.NewStanding(userstanding.FromEnvironment().Refusal, endSupportSessions, realmUsers{},
		supportsessions.Directory(env("CATALYST_SUPPORT_SESSIONS_DIR", "/var/lib/catalyst/support-sessions")))
}

// realmUsers names the users of the Sovereign's realm, where the
// sovereign-admins are and whose ids the console writes into a grant.
type realmUsers struct{}

func (realmUsers) UserIDByEmail(ctx context.Context, email string) (string, error) {
	realm, err := realmclient.Sovereign()
	if err != nil {
		return "", err
	}
	return realm.UserIDByEmail(ctx, email)
}

func (realmUsers) UserEmail(ctx context.Context, userID string) (string, error) {
	realm, err := realmclient.Sovereign()
	if err != nil {
		return "", err
	}
	return realm.UserEmail(ctx, userID)
}

// endSupportSessions ends a support user's sessions in the Sovereign's realm,
// where the support users are.
func endSupportSessions(ctx context.Context, email string) error {
	realm, err := realmclient.Sovereign()
	if err != nil {
		return err
	}
	return realm.EndUserSessions(ctx, email)
}
