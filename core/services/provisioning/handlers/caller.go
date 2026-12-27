package handlers

// The caller of a day-2 change owns the Organization it changes.
//
// /provisioning/apps/install and /provisioning/apps/uninstall change the
// Applications of an Organization. The Organization of the change is not what
// the body says: it is the one the VERIFIED caller is owner or admin of. The
// form is the tenant service's own for the same change — JWTAuth on the route
// (tenant/main.go), then requireOwnerOrAdmin on the Organization id
// (tenant/handlers/handlers.go requireOwnerOrAdmin, used by InstallApp and
// UninstallApp in tenant/handlers/apps.go). The membership lives in the tenant
// service, so this service asks it, with the caller's own bearer token, at the
// paths its router serves (shared/orgroutes, held against the tenant service's
// real routes by its orgroutes_test.go):
//
//	GET {tenant}/tenant/orgs/{id}/members  the caller's role in the Organization
//	GET {tenant}/tenant/orgs/{id}          its subdomain, the slug of the change
//
// The answers:
//
//	no verified caller                            401, nothing runs
//	the caller is not owner or admin of {id}      403, nothing runs
//	the body names another Organization's slug    403, nothing runs
//	the tenant service cannot answer              502, nothing runs
//	owner or admin                                the change runs on the slug
//	                                              the tenant service gives

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgroutes"
)

// msgTenantUnavailable is the 502 the customer reads. The cause carries an
// address inside the cluster or a raw error, so it goes to the log only.
const msgTenantUnavailable = "your organization could not be checked right now; nothing was changed, please try again"

// NeedsIdentity: the path is served only to a verified caller (main.go wraps
// it in middleware.JWTAuth) — the admin and start endpoints and the day-2
// changes.
func NeedsIdentity(path string) bool {
	return strings.HasPrefix(path, "/provisioning/admin/") || path == "/provisioning/start" ||
		path == "/provisioning/apps/install" || path == "/provisioning/apps/uninstall"
}

// Serve is the /provisioning/ handler main.go mounts: a path NeedsIdentity
// names passes middleware.JWTAuth(jwtSecret) first; status and tenant lookups
// stay public (the frontend polls them).
func Serve(routes http.Handler, jwtSecret []byte) http.Handler {
	gated := middleware.JWTAuth(jwtSecret)(routes)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if NeedsIdentity(r.URL.Path) {
			gated.ServeHTTP(w, r)
			return
		}
		routes.ServeHTTP(w, r)
	})
}

// callerRefusal is why a day-2 change is refused before it runs.
type callerRefusal struct {
	status int
	msg    string
}

// callerOrganization is the slug of the Organization orgID when the verified
// caller of r is its owner or admin and bodySlug, when given, is that slug.
func (h *Handler) callerOrganization(r *http.Request, orgID, bodySlug string) (string, *callerRefusal) {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		return "", &callerRefusal{http.StatusUnauthorized, "missing user identity"}
	}
	if strings.TrimSpace(orgID) == "" {
		return "", &callerRefusal{http.StatusBadRequest, "tenant_id is required"}
	}
	bearer := r.Header.Get("Authorization")
	base := strings.TrimRight(h.TenantURL, "/")
	if base == "" {
		base = orgroutes.DefaultURL
	}

	var members []struct {
		UserID string `json:"user_id"`
		Role   string `json:"role"`
	}
	if refusal := askTenant(r.Context(), base+orgroutes.Path(orgroutes.Members, orgID), bearer, &members); refusal != nil {
		return "", refusal
	}
	role := ""
	for _, m := range members {
		if m.UserID == userID {
			role = m.Role
		}
	}
	if role != "owner" && role != "admin" {
		return "", &callerRefusal{http.StatusForbidden, "owner or admin role required"}
	}

	var record struct {
		Subdomain string `json:"subdomain"`
	}
	if refusal := askTenant(r.Context(), base+orgroutes.Path(orgroutes.Organization, orgID), bearer, &record); refusal != nil {
		return "", refusal
	}
	if record.Subdomain == "" {
		return "", tenantUnavailable("the organization has no subdomain", "tenant_id", orgID)
	}
	if bodySlug != "" && bodySlug != record.Subdomain {
		return "", &callerRefusal{http.StatusForbidden, "tenant_slug names another Organization than tenant_id"}
	}
	return record.Subdomain, nil
}

// tenantUnavailable logs why the tenant service gave no usable answer and is
// the refusal the customer gets for it.
func tenantUnavailable(cause string, detail ...any) *callerRefusal {
	slog.Error("day-2 change: the tenant service cannot answer: "+cause, detail...)
	return &callerRefusal{http.StatusBadGateway, msgTenantUnavailable}
}

// askTenant reads one answer of the tenant service into v. The service's own
// 401 and 403 are the caller's; anything else but 200 is a 502.
func askTenant(ctx context.Context, address, bearer string, v any) *callerRefusal {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return tenantUnavailable("the request is not built", "error", err)
	}
	req.Header.Set("Authorization", bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return tenantUnavailable("not reached", "error", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return &callerRefusal{http.StatusUnauthorized, "the tenant service did not accept the caller"}
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound:
		return &callerRefusal{http.StatusForbidden, "not a member of this organization"}
	case resp.StatusCode != http.StatusOK:
		return tenantUnavailable("unexpected status", "url", address, "status", resp.StatusCode)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return tenantUnavailable("the answer is not read", "url", address, "error", err)
	}
	return nil
}
