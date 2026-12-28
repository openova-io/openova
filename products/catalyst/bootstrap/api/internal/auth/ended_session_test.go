package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
)

func TestEndedSessionNamesTheSession(t *testing.T) {
	now := time.Now().Unix()
	realm := stamp{Kind: typAccess, RealmSession: "s1", ID: "t1", IssuedAt: now, Expires: now + 300}
	refreshed := realm
	refreshed.ID = "t2"
	if a, b := realm.endedSession("a"), refreshed.endedSession("b"); a.ID != b.ID || time.Until(a.Expires) < 7*time.Hour {
		t.Errorf("a refreshed realm token: %+v and %+v; want one session, ended for the longest life", a, b)
	}
	own := stamp{Kind: "session", ID: "t1", Expires: now + 300}
	if got := own.endedSession("a"); got.ID != "jti:t1" || got.Expires.Unix() != now+300 || !got.IssuedAt.IsZero() {
		t.Errorf("the API's own token: %+v", got)
	}
	own.RealmSession = "in-1" // an Organization's console session, opened by a sign-in there
	if got := own.endedSession("a"); got.ID != "sid:in-1" || time.Until(got.Expires) < 29*24*time.Hour {
		t.Errorf("a session of a sign-in at the Organization services: %+v", got)
	}
	var bare stamp
	if a, b := bare.endedSession("a"), bare.endedSession("b"); a.ID == b.ID || a.ID == "" {
		t.Errorf("tokens without an id: %q and %q; want two different names", a.ID, b.ID)
	}
}

func TestReturnHost(t *testing.T) {
	r := httptest.NewRequest(http.MethodDelete, "https://routed.example:8443/x", nil)
	for _, c := range []struct {
		name, fqdn, callback, requested string
		organization                    bool
		want                            string
	}{
		{"a Sovereign", "Sovereign.example", "", "evil.example", false, "console.sovereign.example"},
		{"a registered Organization", "sovereign.example", "", "console.acme.example", true, "console.acme.example"},
		{"the parent installation", "", "https://console.parent.example/auth/callback", "evil.example", false, "console.parent.example"},
		{"nothing configured", "", "", "evil.example", false, "routed.example"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", c.fqdn)
			t.Setenv("CATALYST_KC_REDIRECT_URI", c.callback)
			if got := ReturnHost(r, c.requested, c.organization); got != c.want {
				t.Errorf("ReturnHost = %q; want %q", got, c.want)
			}
		})
	}
}

// EndSessions reads both cookies of the name, and a token that is no session
// has nothing to end.
func TestEndSessionsReadsEveryCookie(t *testing.T) {
	r := httptest.NewRequest(http.MethodDelete, "/", nil)
	r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "a.b.c"})
	r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "d.e.f"})
	memory := endedsessionstest.NewMemory()
	c := &Config{Ended: endedsessions.New(memory)}
	if got := c.sessionTokens(r); len(got) != 2 {
		t.Errorf("sessionTokens = %q; want both", got)
	}
	if err := c.EndSessions(r); err != nil || memory.Len() != 0 {
		t.Errorf("EndSessions of invalid tokens = %v, %d entries", err, memory.Len())
	}
	memory.SetDown(true)
	if err := c.EndPerson(r.Context(), "ada@example.com"); !errors.Is(err, ErrSessionCheckUnavailable) {
		t.Errorf("EndPerson, store down = %v", err)
	}
	var none *Config
	if none.EndSessions(r) != nil || none.EndPerson(r.Context(), "ada") != nil {
		t.Error("an installation without sessions refuses a sign-out")
	}
}
