// Package mailaddr holds the two questions the API asks about a mail address
// that a caller typed: has it the shape of one, and is it exactly one.
package mailaddr

import (
	"net/mail"
	"strings"
)

// RFC 5321 section 4.5.3.1: a path holds 256 octets with its angle brackets, so
// an address has 254 at most, of which 64 stand before the "@".
const (
	maxAddressOctets   = 254
	maxLocalPartOctets = 64
)

// HasAddressShape is a minimal check: a local part, "@", and a domain with at
// least one dot. It is no RFC 5322 validator; a role assignment uses it to
// refuse a value such as "badformat".
func HasAddressShape(s string) bool {
	at := strings.Index(s, "@")
	return at >= 1 && strings.Contains(s[at+1:], ".")
}

// IsBare reports whether s is exactly one mail address and nothing else: the
// whole string is what the parser reads as the address, so a display name,
// angle brackets, a comment, a quoted local part, a second address or a line
// break makes it none. The domain needs a dot and is a name, not an address
// literal such as [192.0.2.1]. Whether the mailbox exists is not known here;
// only the code that arrives there proves it.
func IsBare(s string) bool {
	if len(s) > maxAddressOctets || !HasAddressShape(s) {
		return false
	}
	parsed, err := mail.ParseAddress(s)
	if err != nil || parsed.Address != s {
		return false
	}
	at := strings.LastIndex(s, "@")
	return at <= maxLocalPartOctets && s[at+1] != '['
}
