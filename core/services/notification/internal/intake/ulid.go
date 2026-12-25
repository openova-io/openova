package intake

import "strings"

// ulid returns the ULID in its one spelling, and false when s is none.
func ulid(s string) (string, bool) {
	if len(s) != 26 || s[0] < '0' || s[0] > '7' {
		return "", false
	}
	s = strings.ToUpper(s)
	return s, strings.Trim(s, "0123456789ABCDEFGHJKMNPQRSTVWXYZ") == ""
}
