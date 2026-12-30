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
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgroutes"
)

// DefaultTenantURL is the tenant service as the chart deploys it
// (products/catalyst/chart/templates/org-services/configmap.yaml, TENANT_URL).
const DefaultTenantURL = "http://organizations.org-services.svc.cluster.local:8083"

// NeedsIdentity: the path is served only to a verified caller (main.go wraps
// it in middleware.JWTAuth) — the admin and start endpoints and the day-2
// changes.
func NeedsIdentity(path string) bool {
	return strings.HasPrefix(path, "/provisioning/admin/") || path == "/provisioning/start" ||
		path == "/provisioning/apps/install" || path == "/provisioning/apps/uninstall" ||
		path == "/provisioning/jobs"
}

// Serve is the /provisioning/ handler main.go mounts: a path NeedsIdentity
// names passes middleware.JWTAuth(jwtSecret) first; status and tenant lookups
// stay public (the frontend polls them) and know their caller when he brings
// a valid token, because the record goes only to a member (provision_reads.go).
func Serve(routes http.Handler, jwtSecret []byte) http.Handler {
	gated := middleware.JWTAuth(jwtSecret)(routes)
	known := identified(routes, jwtSecret)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if NeedsIdentity(r.URL.Path) {
			gated.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/provisioning/status/") || strings.HasPrefix(r.URL.Path, "/provisioning/tenant/") {
			known.ServeHTTP(w, r)
			return
		}
		routes.ServeHTTP(w, r)
	})
}

// identified serves next to everybody, with the claims of the caller in the
// context when middleware.JWTAuth accepts his token and without them otherwise.
func identified(next http.Handler, jwtSecret []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accepted := r
		middleware.JWTAuth(jwtSecret)(http.HandlerFunc(func(_ http.ResponseWriter, withClaims *http.Request) {
			accepted = withClaims
		})).ServeHTTP(unsent{http.Header{}}, r)
		next.ServeHTTP(w, accepted)
	})
}

// unsent takes the refusal of a check that decides nothing but who the caller
// is; it goes to nobody.
type unsent struct{ header http.Header }

func (u unsent) Header() http.Header         { return u.header }
func (u unsent) Write(b []byte) (int, error) { return len(b), nil }
func (u unsent) WriteHeader(int)             {}

// callerRefusal is why a day-2 change is refused before it runs.
type callerRefusal struct {
	status int
	msg    string
}

// callerOrganization is the slug of the Organization orgID when the verified
// caller of r is its owner or admin and bodySlug, when given, is that slug.
func (h *Handler) callerOrganization(r *http.Request, orgID, bodySlug string) (string, *callerRefusal) {
	role, refusal := h.callerRole(r, orgID)
	if refusal != nil {
		return "", refusal
	}
	if role != "owner" && role != "admin" {
		return "", &callerRefusal{http.StatusForbidden, "owner or admin role required"}
	}

	var record struct {
		Subdomain string `json:"subdomain"`
	}
	if refusal := askTenant(r.Context(), h.tenantBase()+orgroutes.Path(orgroutes.Organization, orgID), r.Header.Get("Authorization"), &record); refusal != nil {
		return "", refusal
	}
	if record.Subdomain == "" {
		return "", &callerRefusal{http.StatusBadGateway, "the tenant service gave the Organization no subdomain"}
	}
	if bodySlug != "" && bodySlug != record.Subdomain {
		return "", &callerRefusal{http.StatusForbidden, "tenant_slug names another Organization than tenant_id"}
	}
	return record.Subdomain, nil
}

// askTenant reads one answer of the tenant service into v. The service's own
// 401 and 403 are the caller's; anything else but 200 is a 502.
func askTenant(ctx context.Context, address, bearer string, v any) *callerRefusal {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return &callerRefusal{http.StatusBadGateway, err.Error()}
	}
	req.Header.Set("Authorization", bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return &callerRefusal{http.StatusBadGateway, fmt.Sprintf("the tenant service is not reached: %v", err)}
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return &callerRefusal{http.StatusUnauthorized, "the tenant service did not accept the caller"}
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound:
		return &callerRefusal{http.StatusForbidden, "not a member of this organization"}
	case resp.StatusCode != http.StatusOK:
		return &callerRefusal{http.StatusBadGateway, fmt.Sprintf("the tenant service answered %d", resp.StatusCode)}
	}
	if err := json.Unmarshal(body, v); err != nil {
		return &callerRefusal{http.StatusBadGateway, fmt.Sprintf("the tenant service answer is not read: %v", err)}
	}
	return nil
}

// tenantBase is the address of the tenant service.
func (h *Handler) tenantBase() string {
	if base := strings.TrimRight(h.TenantURL, "/"); base != "" {
		return base
	}
	return DefaultTenantURL
}

// callerRole is the role the verified caller of r has in the Organization
// orgID, never empty: a caller who is not a member of it is refused.
func (h *Handler) callerRole(r *http.Request, orgID string) (string, *callerRefusal) {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		return "", &callerRefusal{http.StatusUnauthorized, "missing user identity"}
	}
	if strings.TrimSpace(orgID) == "" {
		return "", &callerRefusal{http.StatusBadRequest, "tenant_id is required"}
	}
	var members []struct {
		UserID string `json:"user_id"`
		Role   string `json:"role"`
	}
	if refusal := askTenant(r.Context(), h.tenantBase()+orgroutes.Path(orgroutes.Members, orgID), r.Header.Get("Authorization"), &members); refusal != nil {
		return "", refusal
	}
	for _, m := range members {
		if m.UserID == userID && m.Role != "" {
			return m.Role, nil
		}
	}
	return "", &callerRefusal{http.StatusForbidden, "not a member of this organization"}
}
