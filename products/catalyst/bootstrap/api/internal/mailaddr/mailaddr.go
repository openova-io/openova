// Package mailaddr holds the check a role assignment makes of the subject a
// caller typed: has it the shape of a mail address.
package mailaddr

import "strings"

// HasAddressShape is a minimal check: a local part, "@", and a domain with at
// least one dot. It is no RFC 5322 validator; a role assignment uses it to
// refuse a value such as "badformat".
func HasAddressShape(s string) bool {
	at := strings.Index(s, "@")
	return at >= 1 && strings.Contains(s[at+1:], ".")
}
