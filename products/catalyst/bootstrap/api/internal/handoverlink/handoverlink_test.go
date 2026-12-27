package handoverlink

import (
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// A Sovereign gives the owner no link to itself, however its own name is
// written; a parent, and an installation without a name, gives it.
func TestEntitled_OwnNameSpelling(t *testing.T) {
	const owner, record = "owner@example.com", "sovereign.example.com"
	for _, tc := range []struct {
		name, ownFQDN string
		want          bool
	}{
		{"own name", "sovereign.example.com", false},
		{"own name with a trailing dot", "sovereign.example.com.", false},
		{"own name with a trailing dot and blanks", " sovereign.example.com. ", false},
		{"own name in upper case", "SOVEREIGN.EXAMPLE.COM", false},
		{"own name in upper case with a trailing dot", "SOVEREIGN.EXAMPLE.COM.", false},
		{"another name", "parent.example.com", true},
		{"another name with a trailing dot", "parent.example.com.", true},
		{"a lone dot is no name", ".", true},
		{"empty", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Entitled(&auth.Claims{Email: owner}, owner, record, tc.ownFQDN); got != tc.want {
				t.Errorf("Entitled(owner, own name %q) = %v, want %v", tc.ownFQDN, got, tc.want)
			}
			if Entitled(&auth.Claims{Email: "other@example.com"}, owner, record, tc.ownFQDN) {
				t.Errorf("own name %q: a reader who is not the owner got the link", tc.ownFQDN)
			}
		})
	}
}
