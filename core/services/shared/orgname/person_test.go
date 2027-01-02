package orgname

import (
	"errors"
	"strings"
	"testing"
)

func TestTwoSpellingsAreOneAddress(t *testing.T) {
	for _, raw := range []string{"kim@example.com", " Kim@Example.COM ", "KIM@EXAMPLE.COM", "\tkim@example.com\n"} {
		got, ok := PersonAddress(raw)
		if !ok || got != "kim@example.com" {
			t.Errorf("PersonAddress(%q) = %q, %v", raw, got, ok)
		}
		if !SamePerson(raw, "kim@example.com") {
			t.Errorf("%q is another person than kim@example.com", raw)
		}
	}
	// The Kelvin sign and the long s are in lower case, or folded, an ASCII letter.
	for _, raw := range []string{"", "kim", "\u212aim@example.com", "\u017fam@example.com", "Kim <kim@example.com>", "a@example.com, b@example.com", "kim@example.com\nx"} {
		if got, ok := PersonAddress(raw); ok {
			t.Errorf("PersonAddress(%q) = %q, want a refusal", raw, got)
		}
	}
	for _, pair := range [][2]string{{"\u212aim@example.com", "kim@example.com"}, {"\u017fam@example.com", "sam@example.com"}, {"kim@example.com", "tim@example.com"}} {
		if SamePerson(pair[0], pair[1]) {
			t.Errorf("%q and %q are one person", pair[0], pair[1])
		}
	}
	if odd := "\u212aim@example.com"; !SamePerson(odd, odd+" ") {
		t.Error("an address is not the same as itself")
	}
}

func TestALogLineHoldsNoAddress(t *testing.T) {
	for in, want := range map[string]string{
		"":                                   "",
		"connection refused":                 "connection refused",
		"550 <kim@example.com>: unknown":     "550 <" + AddressRemoved + ">: unknown",
		`mail: "kim+x@example.com", not "a"`: `mail: "` + AddressRemoved + `", not "a"`,
		"kim@example.com":                    AddressRemoved,
		"to=kim@example.com;sam@example.com done": AddressRemoved + ";" + AddressRemoved + " done",
		"\u00fc@example.com zwei":                 AddressRemoved + " zwei",
	} {
		if got := WithoutAddresses(in); got != want {
			t.Errorf("WithoutAddresses(%q) = %q, want %q", in, got, want)
		}
	}
	if got := RedactedError(errors.New("RCPT TO:<kim@example.com> refused")); strings.Contains(got, "@") {
		t.Errorf("the error still names an address: %q", got)
	}
	if got := RedactedError(nil); got != "" {
		t.Errorf("no error is %q", got)
	}
}
