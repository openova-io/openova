package senderdomain

import (
	"context"
	"errors"
	"net"
	"regexp"
	"strings"
)

// What the last check found in DNS for one record.
const (
	Found     = "found"
	Missing   = "missing"
	Different = "different" // there is a record, and it is not the one asked for
	Unread    = "unread"    // DNS gave no answer
)

// suggestedPolicy is the DMARC record a domain without one is asked for: only
// a mail signed with the key of this very domain passes.
const suggestedPolicy = "v=DMARC1; p=reject; adkim=s"

// maxDomain leaves room for the selector in front: a DNS name has 253 bytes.
const maxDomain = 200

var domainForm = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])$`)

// notPublic are the endings that no public DNS serves. A cluster answers for
// some of them itself, so a record there proves nothing.
var notPublic = []string{"arpa", "internal", "invalid", "local", "localdomain", "localhost", "onion"}

// DNS reads the TXT records of a full name.
type DNS interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// SystemDNS asks the name servers of the Pod.
func SystemDNS() DNS { return &net.Resolver{PreferGo: true} }

// normal returns the domain in its one written form.
func normal(domain string) (string, bool) {
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if len(domain) > maxDomain || !domainForm.MatchString(domain) {
		return "", false
	}
	for _, ending := range notPublic {
		if within(domain, ending) {
			return "", false
		}
	}
	return domain, true
}

// within says whether domain is the other one or a name below it.
func within(domain, other string) bool {
	return domain == other || strings.HasSuffix(domain, "."+other)
}

// lookup reads one name and lets judge say what its records are.
func lookup(ctx context.Context, dns DNS, name string, judge func([]string) string) string {
	// The dot at the end keeps the search list of the Pod out of it.
	values, err := dns.LookupTXT(ctx, name+".")
	var answer *net.DNSError
	switch {
	case errors.As(err, &answer) && answer.IsNotFound:
		return Missing
	case err != nil:
		return Unread
	}
	return judge(values)
}

// sameKey wants the one record with this product's own key. Spaces and the last
// semicolon do not count: DNS consoles change them.
func sameKey(want string) func([]string) string {
	bare := func(s string) string { return strings.TrimRight(strings.Join(strings.Fields(s), ""), ";") }
	return func(values []string) string {
		switch {
		case len(values) == 0:
			return Missing
		case len(values) == 1 && bare(values[0]) == bare(want):
			return Found
		}
		return Different
	}
}

// policy wants one DMARC record with a policy; which one is the owner's choice.
func policy(values []string) string {
	records, valid := 0, false
	for _, value := range values {
		tags := strings.Split(value, ";")
		if strings.Join(strings.Fields(tags[0]), "") != "v=DMARC1" {
			continue // another record of the same name
		}
		records++
		for _, tag := range tags[1:] {
			switch strings.ToLower(strings.Join(strings.Fields(tag), "")) {
			case "p=none", "p=quarantine", "p=reject":
				valid = true
			}
		}
	}
	switch {
	case records == 0:
		return Missing
	case records == 1 && valid:
		return Found
	}
	return Different
}
