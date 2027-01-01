package mailaddr

import "testing"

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
