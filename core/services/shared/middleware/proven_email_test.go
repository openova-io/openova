package middleware

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestProvenEmail(t *testing.T) {
	secret := []byte("test-only")
	soon, past := time.Now().Add(time.Minute).Unix(), time.Now().Add(-time.Minute).Unix()
	sign := func(key []byte, claims jwt.MapClaims) string {
		s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"email": "a@b.example", "typ": "session", "exp": soon}).
		SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	good := sign(secret, jwt.MapClaims{"email": "a@b.example", "typ": "session", "exp": soon})
	for name, tc := range map[string]struct {
		secret []byte
		token  string
		want   string
	}{
		"a session":               {secret, good, "a@b.example"},
		"no secret is configured": {nil, sign([]byte{}, jwt.MapClaims{"email": "a@b.example", "typ": "session", "exp": soon}), ""},
		"no token":                {secret, "", ""},
		"another secret":          {[]byte("other"), good, ""},
		"no signature":            {secret, unsigned, ""},
		"an ended session":        {secret, sign(secret, jwt.MapClaims{"email": "a@b.example", "typ": "session", "exp": past}), ""},
		"a session without end":   {secret, sign(secret, jwt.MapClaims{"email": "a@b.example", "typ": "session"}), ""},
		"a personal access token": {secret, sign(secret, jwt.MapClaims{"email": "a@b.example", "typ": "pat", "exp": soon}), ""},
		"a session of no address": {secret, sign(secret, jwt.MapClaims{"typ": "session", "exp": soon}), ""},
	} {
		if got := ProvenEmail(tc.secret, tc.token); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
