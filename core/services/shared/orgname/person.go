package orgname

import (
	"strings"
	"unicode"
)

// AddressRemoved stands in a log line where a person's address stood.
const AddressRemoved = "<address>"

// PersonAddress returns the address of a person of a team in its one form:
// without blanks around it, in lower case. Every place that stores, compares
// or looks for an invited person takes it from here. ok is false for what is
// not one bare address, and for an address with a letter outside ASCII: some
// of those become an ASCII letter in lower case, and the address then would be
// another person's.
func PersonAddress(raw string) (address string, ok bool) {
	raw = strings.TrimSpace(raw)
	if !ascii(raw) {
		return "", false
	}
	address = strings.ToLower(raw)
	return address, PlainAddress(address)
}

// SamePerson reports whether two addresses are one person's by the rule of
// PersonAddress: only the case of ASCII letters and blanks around an address
// make no difference. A record may hold an address PersonAddress refuses; that
// one is the same as itself alone.
func SamePerson(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a == b || ascii(a) && ascii(b) && strings.EqualFold(a, b)
}

func ascii(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r > unicode.MaxASCII })
}

// WithoutAddresses returns a text for a log line, without the mail addresses in
// it: every run of signs around an "@" goes. A mail server or a parser
// repeats in its error the address it was given.
func WithoutAddresses(text string) string {
	if !strings.Contains(text, "@") {
		return text
	}
	var out strings.Builder
	for text != "" {
		i := strings.IndexFunc(text, func(r rune) bool { return !edge(r) })
		if i < 0 {
			i = len(text)
		}
		out.WriteString(text[:i])
		text = text[i:]
		end := strings.IndexFunc(text, edge)
		if end < 0 {
			end = len(text)
		}
		if word := text[:end]; strings.Contains(word, "@") {
			out.WriteString(AddressRemoved)
		} else {
			out.WriteString(word)
		}
		text = text[end:]
	}
	return out.String()
}

// edge reports a sign that ends an address in a text.
func edge(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(`<>"(),;:[]\`, r)
}

// RedactedError returns err as a text for a log line, without the addresses in it.
func RedactedError(err error) string {
	if err == nil {
		return ""
	}
	return WithoutAddresses(err.Error())
}
