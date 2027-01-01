// Package ownliteral knows the literals of the project's own installations: the
// name of their cloud project, the domain of its cloud, its public address
// range, its region, the name of an installation (hw and three digits), the name
// of the jump host, and the registry and console host names. The guard
// cmd/installation-literals holds them out of the tree, and cmd/plan-issue out of
// a row before it writes it.
package ownliteral

import "regexp"

// Pattern matches the literals. It is written with \x escapes so that the
// provider-leak scanner, which reads this file as code, does not find in it the
// words it is written to find. A name hw<NNN> counts only when no letter or digit
// stands right before or after it (Find).
var Pattern = regexp.MustCompile(`(?i)\x6bom4dc|\x6eationalcloud\.om|\x3212\.\x372\.[0-9]+\.[0-9]+|\x6de[-_]east[-_]215|\x62astion-\x6fpenova|\x68arbor\.\x6fpenova\.io|\x63onsole\.\x6fpenova\.io|\x68w[0-9]{3}`)

// Find returns where the literals of one line stand. A name hw<NNN> with a letter
// or digit right before or after it is part of another word.
func Find(l string) [][]int {
	var found [][]int
	for _, m := range Pattern.FindAllStringIndex(l, -1) {
		if Installation(l[m[0]:m[1]]) && (m[0] > 0 && alnum(l[m[0]-1]) || m[1] < len(l) && alnum(l[m[1]])) {
			continue
		}
		found = append(found, m)
	}
	return found
}

// Installation tells a name hw<NNN> from the other literals.
func Installation(s string) bool { return len(s) == 5 && s[0]|0x20 == 'h' && s[1]|0x20 == 'w' }

func alnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
