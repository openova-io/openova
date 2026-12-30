package orgintake

import (
	"net/http"

	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// CheckCreateFields judges what the administrator's create says about the new
// Organization itself: its subdomain (the funnel's own rule, reserved names
// included), its first owner's address and its name. It returns the status and
// the body of the refusal, or a nil body when the create may go on.
func CheckCreateFields(subdomain, email, name string) (int, map[string]string) {
	if status, refusal := intent.RefusedOrganizationSubdomain(subdomain); refusal != nil {
		return status, refusal
	}
	if msg := orgname.CheckAddress(email); msg != "" {
		return http.StatusBadRequest, map[string]string{"error": "admin-email-invalid", "detail": msg}
	}
	if msg := orgname.Check(name); msg != "" {
		return http.StatusBadRequest, map[string]string{"error": "name-invalid", "detail": msg}
	}
	return 0, nil
}
