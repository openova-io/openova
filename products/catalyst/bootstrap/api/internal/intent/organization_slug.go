package intent

import (
	"fmt"
	"log/slog"
	"net/http"
)

// RefuseSubdomain answers a request to create an Organization whose subdomain
// is empty (400) or a reserved name (422) and says whether it answered. The
// subdomain becomes the Organization's name, and with it the name of its
// namespace, its sign-in realm and its Gitea Org. The Organization itself is
// committed at a late step of the creation, so a door calls this before it
// makes anything under the name. Names it cannot check are refused (500).
func RefuseSubdomain(w http.ResponseWriter, log *slog.Logger, subdomain string) bool {
	refuse := func(status int, code, detail string) bool {
		writeJSON(w, status, map[string]string{"error": code, "detail": detail})
		return true
	}
	if subdomain == "" {
		return refuse(http.StatusBadRequest, "subdomain-required", "subdomain is required")
	}
	reserved, err := ReservedOrganizationSlug(subdomain)
	if err != nil {
		log.Error("intent: read the reserved Organization names", "err", err)
		return refuse(http.StatusInternalServerError, "reserved-names-unreadable",
			"the reserved Organization names cannot be read")
	}
	if reserved {
		return refuse(http.StatusUnprocessableEntity, "subdomain-reserved",
			fmt.Sprintf("the name %q is reserved for the platform; choose another subdomain", subdomain))
	}
	return false
}
