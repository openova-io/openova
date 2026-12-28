package signinapp

import (
	"regexp"
	"strings"
)

// origin reads scheme, host and port of an address that may stand in a link: a
// full lower-case host name behind https, and after it the end or a path. The
// host is spelled out letter by letter, so a wildcard, a user part, a backslash,
// an encoded or a foreign letter leaves no match, and an address is never
// repaired. What follows the first slash is not used.
var origin = regexp.MustCompile(`^(https://(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z](?:[a-z0-9-]*[a-z0-9])?(?::[1-9][0-9]{0,4})?)(?:/.*)?$`)

// ownMachine reads the address of a program on a person's own machine, such as a
// command line that waits for the answer of the sign-in. It is no page.
var ownMachine = regexp.MustCompile(`^http://(?:localhost|127\.0\.0\.1)(?::[1-9][0-9]{0,4})?(?:/.*)?$`)

// brokerStep reads the step at which one realm hands a sign-in on to another. Its
// host is the identity server, whose start page belongs to its administrators.
var brokerStep = regexp.MustCompile(`/realms/[^/]+/broker/[^/]+/endpoint`)

// address returns the page of the application behind these registered redirect
// addresses, or nothing. A registered path is a step of the sign-in and no page,
// so the link goes to the start page of the host.
//
// An application registers several addresses, one for each step. They give a
// link only when they all name one host. With several hosts, or with a wildcard
// for a host, the realm does not say which of them the person came from, and a
// link to the wrong one leads to somebody else's page. Only an address of the
// person's own machine may stand beside it; any other one ends in no link.
func address(registered []string) string {
	page := ""
	for _, uri := range registered {
		if ownMachine.MatchString(uri) {
			continue
		}
		found := origin.FindStringSubmatch(uri)
		if found == nil || brokerStep.MatchString(uri) {
			return ""
		}
		start := strings.TrimSuffix(found[1], ":443") + "/"
		if page != "" && page != start {
			return ""
		}
		page = start
	}
	return page
}
