package signinapp

import (
	"net/url"
	"regexp"
	"strings"
)

// origin reads scheme, host and port of an address that may stand in a link: a
// full lower-case host name behind https, and after it the end or a path. The
// host is spelled out letter by letter, so a wildcard, a user part, a backslash,
// an encoded or a foreign letter leaves no match, and an address is never
// repaired. What follows the first slash is the second group.
var origin = regexp.MustCompile(`^(https://(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z](?:[a-z0-9-]*[a-z0-9])?(?::[1-9][0-9]{0,4})?)(/.*)?$`)

// ownMachine reads the address of a program on a person's own machine, such as a
// command line that waits for the answer of the sign-in. It is no page.
var ownMachine = regexp.MustCompile(`^http://(?:localhost|127\.0\.0\.1)(?::[1-9][0-9]{0,4})?(?:/.*)?$`)

// realmPath reads a path of the identity server's realms, such as the step at
// which one realm hands a sign-in on to another. Its host is the identity server,
// whose pages belong to its administrators.
var realmPath = regexp.MustCompile(`(?i)/realms(?:[/*?#]|$)`)

// pagePath reads the path of a page: plain words between single slashes. A dot
// stands only inside a word, as in a version, so a query, a mark, a step upwards,
// a hidden file and an encoded letter leave no match.
var pagePath = regexp.MustCompile(`^/(?:` + pageWord + `/)*(?:` + pageWord + `)?$`)

const pageWord = `[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*`

// address returns the public page that the registration of an application names,
// or nothing. The page must lie on the one host of the registered redirect
// addresses, and that host below the Sovereign's own domain: without a domain
// there is no link.
func address(named string, registered []string, domain string) string {
	found := origin.FindStringSubmatch(named)
	if found == nil || !pagePath.MatchString(found[2]) || realmPath.MatchString(found[2]) {
		return ""
	}
	start := strings.TrimSuffix(found[1], ":443")
	if registeredOrigin(registered) != start || !below(start, domain) {
		return ""
	}
	return start + found[2]
}

// registeredOrigin returns scheme, host and port of these redirect addresses when
// they all have the same, or nothing. With several hosts, or with a wildcard for a
// host, the realm does not say which of them the person came from. Only an address
// of the person's own machine may stand beside it.
func registeredOrigin(registered []string) string {
	one := ""
	for _, uri := range registered {
		if ownMachine.MatchString(uri) {
			continue
		}
		found := origin.FindStringSubmatch(uri)
		if found == nil || realmPath.MatchString(found[2]) {
			return ""
		}
		start := strings.TrimSuffix(found[1], ":443")
		if one != "" && one != start {
			return ""
		}
		one = start
	}
	return one
}

// below says whether the host of this origin lies below the domain.
func below(start, domain string) bool {
	domain = strings.ToLower(strings.Trim(strings.TrimSpace(domain), "."))
	u, err := url.Parse(start)
	return err == nil && domain != "" && strings.HasSuffix(u.Hostname(), "."+domain)
}
