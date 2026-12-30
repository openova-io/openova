package orgintake

import (
	"regexp"

	"github.com/openova-io/openova/core/services/shared/orgname"
)

// createSubdomainRE matches RFC 1123 label rules: 1-63 chars, lowercase
// alphanumerics + hyphens, can't start/end with hyphen.
var createSubdomainRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// CheckCreateFields judges what the administrator's create says about the new
// Organization itself: its subdomain, its first owner's address and its name.
// It returns the error code and the sentence of the 400 answer, or two empty
// strings when the create may go on.
func CheckCreateFields(subdomain, email, name string) (code, detail string) {
	if subdomain == "" {
		return "subdomain-required", "subdomain is required"
	}
	if !createSubdomainRE.MatchString(subdomain) {
		return "subdomain-invalid",
			"subdomain must match RFC 1123 label rules (lowercase, alphanumerics + hyphens, 1-63 chars)"
	}
	if msg := orgname.CheckAddress(email); msg != "" {
		return "admin-email-invalid", msg
	}
	if msg := orgname.Check(name); msg != "" {
		return "name-invalid", msg
	}
	return "", ""
}
