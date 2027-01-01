package auth

import "testing"

func TestPeek(t *testing.T) {
	enc := func(s string) string { return b64([]byte(s)) }
	for _, c := range []struct {
		name, token, kid, subject, id string
	}{
		{"a person", enc(`{"kid":"k1"}`) + "." + enc(`{"sub":"alice"}`) + ".sig", "k1", "alice", ""},
		{"an agent", enc(`{"kid":"k2"}`) + "." + enc(`{"org_id":"acme","agent":"helper","jti":"j-1"}`) + ".sig", "k2", "agent:acme/helper", "j-1"},
		{"claims that do not parse", enc(`{"kid":"k3"}`) + ".%%%.sig", "k3", "", ""},
		{"not three parts", "forged", "", "", ""},
		{"nothing", "", "", "", ""},
	} {
		if kid, subject, id := Peek(c.token); kid != c.kid || subject != c.subject || id != c.id {
			t.Errorf("%s: kid %q subject %q id %q, want %q %q %q", c.name, kid, subject, id, c.kid, c.subject, c.id)
		}
	}
}
