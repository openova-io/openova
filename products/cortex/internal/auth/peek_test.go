package auth

import "testing"

func TestPeek(t *testing.T) {
	enc := func(s string) string { return b64([]byte(s)) }
	for _, c := range []struct {
		name, token, kid, subject string
	}{
		{"a person", enc(`{"kid":"k1"}`) + "." + enc(`{"sub":"alice"}`) + ".sig", "k1", "alice"},
		{"an agent", enc(`{"kid":"k2"}`) + "." + enc(`{"org_id":"acme","agent":"helper"}`) + ".sig", "k2", "agent:acme/helper"},
		{"claims that do not parse", enc(`{"kid":"k3"}`) + ".%%%.sig", "k3", ""},
		{"not three parts", "forged", "", ""},
		{"nothing", "", "", ""},
	} {
		if kid, subject := Peek(c.token); kid != c.kid || subject != c.subject {
			t.Errorf("%s: kid %q subject %q, want %q %q", c.name, kid, subject, c.kid, c.subject)
		}
	}
}
