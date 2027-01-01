package orgname

import (
	"strings"
	"testing"
)

// PlainAddress judges the form alone. An address that the identity server's
// rule refuses for its domain or for the length of its name is still one bare
// address: a route that knows the person already may go on with it.
func TestPlainAddress_JudgesTheFormAlone(t *testing.T) {
	for _, address := range []string{
		"a@b.test", "owner+x@acme.example", "info@müller.example",
		"o@a_b.example", "o@-a.example", "o@acme", strings.Repeat("o", 65) + "@a.example", "o@" + strings.Repeat("a", 64) + ".example",
	} {
		if !PlainAddress(address) {
			t.Errorf("PlainAddress(%q) = false, want one bare address", address)
		}
	}
	for _, address := range []string{
		"", "@", "x@", "@a.example", "o p@a.example", " o@a.example", "o@a.example ", "o@a.example\n",
		"Owner <o@a.example>", "<o@a.example>", `"o p"@a.example`, "o@a.example (note)", "o@a.example, p@a.example",
		"o$(x)@a.example", "o${x}@a.example", "o\u2028@a.example", "o@\U00020000.example", "o@" + strings.Repeat("abcdefg.", 32) + "example",
	} {
		if PlainAddress(address) {
			t.Errorf("PlainAddress(%q) = true, want it refused for its form", address)
		}
		if got := CheckAddress(address); got != NotAnAddress {
			t.Errorf("CheckAddress(%q) = %q, want %q: what is refused for its form is refused as an address", address, got, NotAnAddress)
		}
	}
}
