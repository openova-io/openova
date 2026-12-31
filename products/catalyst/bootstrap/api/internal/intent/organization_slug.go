package intent

import (
	"net/http"
	"os"
	"regexp"
	"strings"
)

// OrganizationNameTaken is the sentence of a refused name the platform keeps for
// itself (ReservedOrganizationSlug).
const OrganizationNameTaken = "this name is taken: the platform keeps it for itself, please choose another one"

// ReservedOrganizationSlug returns true iff slug is a name no Organization may
// take: a word of the not.enum list of spec.slug in the embedded schema of the
// Organization kind, or the name of this installation's own sign-in realm (env
// CATALYST_KC_REALM), because the slug also names the Organization's realm.
// Every door that makes an Organization asks here first, so that the caller
// reads a sentence and not the schema's error. When the embedded schemas cannot
// be read the answer is false and the commit refuses by itself (Submit).
func ReservedOrganizationSlug(slug string) bool {
	if slug != "" && slug == strings.ToLower(strings.TrimSpace(os.Getenv("CATALYST_KC_REALM"))) {
		return true
	}
	for _, word := range reservedOrganizationSlugs() {
		if word == slug {
			return true
		}
	}
	return false
}

// organizationSubdomain matches RFC 1123 label rules: 1-63 chars, lowercase
// alphanumerics + hyphens, can't start/end with hyphen.
var organizationSubdomain = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// RefusedOrganizationSubdomain returns the status and the body of the answer to
// a subdomain no Organization may be made with, and a nil body for any other.
func RefusedOrganizationSubdomain(subdomain string) (int, map[string]string) {
	switch {
	case subdomain == "":
		return http.StatusBadRequest, map[string]string{"error": "subdomain-required", "detail": "subdomain is required"}
	case !organizationSubdomain.MatchString(subdomain):
		return http.StatusBadRequest, map[string]string{"error": "subdomain-invalid",
			"detail": "subdomain must match RFC 1123 label rules (lowercase, alphanumerics + hyphens, 1-63 chars)"}
	case ReservedOrganizationSlug(subdomain):
		return http.StatusUnprocessableEntity, map[string]string{"error": "subdomain-taken", "detail": OrganizationNameTaken}
	}
	return 0, nil
}

func reservedOrganizationSlugs() []any {
	all, err := loadSchemas()
	if err != nil || all["orgs.openova.io/v1/Organization"] == nil {
		return nil
	}
	not := all["orgs.openova.io/v1/Organization"].Properties["spec"].Properties["slug"].Not
	if not == nil {
		return nil
	}
	return not.Enum
}
