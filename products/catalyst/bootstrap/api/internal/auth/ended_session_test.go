package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
)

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
	var none *Config
	if none.EndSessions(r) != nil {
		t.Error("an installation without sessions refuses a sign-out")
	}
}
