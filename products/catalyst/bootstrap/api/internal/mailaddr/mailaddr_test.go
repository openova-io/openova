package mailaddr

import (
	"strings"
	"testing"
)

func TestIsBare(t *testing.T) {
	domain := "@example.com"
	longest := strings.Repeat("a", 64) + "@" + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 57) + ".com"
	if len(longest) != 254 {
		t.Fatalf("the longest address of this test has %d octets, want 254", len(longest))
	}
	for in, want := range map[string]bool{
		"name@example.com":                       true,
		"first.last+tag@mail.example.com":        true,
		longest:                                  true,
		strings.Repeat("a", 64) + domain:         true,
		strings.Repeat("a", 65) + domain:         false,
		strings.Replace(longest, "d.", "dd.", 1): false,
		"":                                       false,
		"abc":                                    false,
		"name@example":                           false,
		"@example.com":                           false,
		"name@":                                  false,
		"Name <name@example.com>":                false,
		"<name@example.com>":                     false,
		"a@example.com, b@example.com":           false,
		"name@example.com (note)":                false,
		"name@example.com\r\nBcc: b@example.com": false,
		"name@[192.0.2.1]":                       false,
	} {
		if got := IsBare(in); got != want {
			t.Errorf("IsBare(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestHasAddressShape(t *testing.T) {
	for in, want := range map[string]bool{
		"name@example.com": true,
		"badformat":        false,
		"@example.com":     false,
		"name@":            false,
		"name@example":     false,
	} {
		if got := HasAddressShape(in); got != want {
			t.Errorf("HasAddressShape(%q) = %v, want %v", in, got, want)
		}
	}
}
