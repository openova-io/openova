package sessions

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

func TestEndedSessionNamesTheSession(t *testing.T) {
	now := time.Now().Unix()
	realm := Stamp{Kind: TypAccess, RealmSession: "s1", ID: "t1", IssuedAt: now, Expires: now + 300}
	refreshed := realm
	refreshed.ID = "t2"
	if a, b := realm.EndedSession("a"), refreshed.EndedSession("b"); a.ID != b.ID || time.Until(a.Expires) < 7*time.Hour {
		t.Errorf("a refreshed realm token: %+v and %+v; want one session, ended for the longest life", a, b)
	}
	own := Stamp{Kind: "session", ID: "t1", Expires: now + 300}
	if got := own.EndedSession("a"); got.ID != "jti:t1" || got.Expires.Unix() != now+300 || !got.IssuedAt.IsZero() {
		t.Errorf("the API's own token: %+v", got)
	}
	own.RealmSession = "in-1" // an Organization's console session, opened by a sign-in there
	if got := own.EndedSession("a"); got.ID != "sid:in-1" || time.Until(got.Expires) < 29*24*time.Hour {
		t.Errorf("a session of a sign-in at the Organization services: %+v", got)
	}
	var bare Stamp
	if a, b := bare.EndedSession("a"), bare.EndedSession("b"); a.ID == b.ID || a.ID == "" {
		t.Errorf("tokens without an id: %q and %q; want two different names", a.ID, b.ID)
	}
}

// A client that is not configured matches no token, also not one without a
// client.
func TestRealmTokenWithoutAConfiguredClient(t *testing.T) {
	s := Stamp{Issuer: realmIssuer, Kind: "Bearer", Expires: time.Now().Add(time.Hour).Unix()}
	if err := s.realmToken([]string{realmIssuer}, "", time.Now()); err == nil {
		t.Error("a realm token without a client accepted with no client configured")
	}
}

// TestCheckOwnSession: the OpenID provider of the API signs a person in from
// a session only, never from an agent token.
func TestCheckOwnSession(t *testing.T) {
	now := time.Now().Unix()
	base := claims{"iss": ownIssuer, "email": "a@b.example", "typ": "session", "iat": now, "exp": now + 60}
	for name, c := range map[string]struct {
		claims claims
		ok     bool
	}{
		"session":              {base, true},
		"agent token":          {base.with(claims{"typ": "agent", "aud": "catalyst-api"}), false},
		"no kind":              {base.with(claims{"typ": nil}), false},
		"no expiry":            {base.with(claims{"exp": nil}), false},
		"another issuer":       {base.with(claims{"iss": "https://x.example"}), false},
		"operator owner token": {base.with(claims{"typ": nil, "tier": "owner", "realm_access": map[string]any{"roles": []string{"catalyst-owner"}}}), true},
	} {
		payload, err := json.Marshal(c.claims)
		if err != nil {
			t.Fatal(err)
		}
		raw := "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".c2ln"
		if err := CheckOwnSession(raw, ownIssuer); (err == nil) != c.ok {
			t.Errorf("%s: %v, want accepted=%v", name, err, c.ok)
		}
	}
}
