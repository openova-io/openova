// Package orgname holds the checks of what a person types about a new
// Organization: its display name and its first owner's address. Every route
// that takes one of them answers it the same way.
//
// The checks are for new values only: an Organization keeps the name and the
// address it has.
package orgname

import (
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// unstorable are the signs a name or an address is refused for.
var unstorable = []string{"$(", "${"}

// maxName is the maxLength of spec.displayName in the Organization definition.
const maxName = 128

const (
	// OneLine is the sentence for a name with a line break or a control character.
	OneLine = "The name must stand on one line, without control characters."
	// TooLong is the sentence for a name above maxName characters.
	TooLong = "The name must have at most 128 characters."
	// NotAnAddress is the sentence for an address CheckAddress refuses.
	NotAnAddress = "This is not a mail address the platform can use. Please write it like name@example.com."
)

// domainRE is a mail domain of at least two labels. Letters of every script of
// Unicode's basic plane are taken.
var domainRE = regexp.MustCompile(`^[\pL\pM\pN](?:[\pL\pM\pN-]{0,61}[\pL\pM\pN])?(?:\.[\pL\pM\pN](?:[\pL\pM\pN-]{0,61}[\pL\pM\pN])?)+$`)

// Refusal is the sentence for a name that cannot be stored with sign in it.
func Refusal(sign string) string {
	return fmt.Sprintf("The name cannot be stored with %q in it. Please write it without these signs.", sign)
}

// Check returns "" for a name an Organization may be given, and otherwise the
// sentence that tells the person what to change. An empty name is not judged
// here: each route has its own rule for it.
func Check(name string) string {
	if strings.ContainsFunc(name, breaksLine) {
		return OneLine
	}
	if utf8.RuneCountInString(strings.TrimSpace(name)) > maxName {
		return TooLong
	}
	if sign := firstUnstorable(name); sign != "" {
		return Refusal(sign)
	}
	return ""
}

// CheckAddress returns "" for a mail address an Organization's first owner may
// have, and otherwise the sentence that tells the person what to change. It
// takes the plain form only: no display name, no comment, no quoted part. The
// identity server takes every address this check takes, and refuses every one
// it refuses but for the few testdata/addresses.txt marks as stricter.
func CheckAddress(address string) string {
	if !PlainAddress(address) {
		return NotAnAddress
	}
	at := strings.LastIndexByte(address, '@')
	local, domain := address[:at], address[at+1:]
	if len(local) > 64 || !domainRE.MatchString(domain) || !resolves(domain) {
		return NotAnAddress
	}
	return ""
}

// PlainAddress reports whether address is one bare mail address in the plain
// form: no display name, no comment, no quoted part, no blank around it, no
// control character, at most 254 bytes. It judges the form alone. Whether the
// identity server takes the address is CheckAddress's question, and a route
// may answer that one differently for a person it already knows.
func PlainAddress(address string) bool {
	parsed, err := mail.ParseAddress(address)
	return err == nil && parsed.Address == address && strings.TrimSpace(address) == address && len(address) <= 254 && firstUnstorable(address) == "" &&
		!strings.ContainsFunc(address, breaksLine) && !strings.ContainsFunc(address, above('\uffff'))
}

func firstUnstorable(s string) string {
	for _, sign := range unstorable {
		if strings.Contains(s, sign) {
			return sign
		}
	}
	return ""
}

func above(last rune) func(rune) bool {
	return func(r rune) bool { return r > last }
}

// breaksLine reports a control character, one of Unicode's two line breaks or
// one of the two code points of the basic plane's end that are no characters.
func breaksLine(r rune) bool {
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || r == '\ufffe' || r == '\uffff'
}
