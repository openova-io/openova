package handlers

// The caller of a change owns the Organization it changes.
//
// /provisioning/start launches the paid order of an Organization,
// /provisioning/apps/install and /provisioning/apps/uninstall change its
// Applications. The Organization of the change is not what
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
// Whether an order is paid is billing's to say, never this service's or the
// caller's. A start asks it, with the same bearer token:
//
//	GET {billing}/billing/tenants/{id}/paid-order  the paid order and what was bought
//
// The answers:
//
//	no verified caller                            401, nothing runs
//	the caller is not owner or admin of {id}      403, nothing runs
//	the body names another Organization's slug    403, nothing runs
//	billing names no paid order, or another one   403, nothing runs
//	the tenant service or billing cannot answer   502, nothing runs
//	owner or admin                                the change runs on the slug
//	                                              the tenant service gives

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgroutes"
)

// DefaultTenantURL is the tenant service as the chart deploys it
// (products/catalyst/chart/templates/org-services/configmap.yaml, TENANT_URL).
const DefaultTenantURL = "http://organizations.org-services.svc.cluster.local:8083"

// DefaultBillingURL is the billing service as the chart deploys it.
const DefaultBillingURL = "http://billing.org-services.svc.cluster.local:8085"

// The two services a caller is held against, by the name a refusal gives them.
const (
	tenantService  = "the tenant service"
	billingService = "billing"
)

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

// callerRefusal is why a change is refused before it runs.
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
		base = DefaultTenantURL
	}

	var members []struct {
		UserID string `json:"user_id"`
		Role   string `json:"role"`
	}
	if refusal := ask(r.Context(), tenantService, base+orgroutes.Path(orgroutes.Members, orgID), bearer, notAMember, &members); refusal != nil {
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
	if refusal := ask(r.Context(), tenantService, base+orgroutes.Path(orgroutes.Organization, orgID), bearer, notAMember, &record); refusal != nil {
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

// paidOrder is what billing holds as paid for an Organization.
type paidOrder struct {
	OrderID string `json:"order_id"`
	Cart    struct {
		PlanID string   `json:"plan_id"`
		Apps   []string `json:"apps"`
	} `json:"cart"`
}

// paidOrderOf is the paid order of orgID when billing says that orderID is it.
func (h *Handler) paidOrderOf(r *http.Request, orgID, orderID string) (*paidOrder, *callerRefusal) {
	base := strings.TrimRight(h.BillingURL, "/")
	if base == "" {
		base = DefaultBillingURL
	}
	var paid paidOrder
	address := base + "/billing/tenants/" + url.PathEscape(orgID) + "/paid-order"
	if refusal := ask(r.Context(), billingService, address, r.Header.Get("Authorization"), notPaid, &paid); refusal != nil {
		return nil, refusal
	}
	if paid.OrderID == "" || paid.OrderID != orderID {
		return nil, &callerRefusal{http.StatusForbidden, notPaid}
	}
	return &paid, nil
}

const (
	notAMember = "not a member of this organization"
	notPaid    = "this order is not paid"
)

// ask reads one answer of service into v. Its own 401 and 403 are the
// caller's, a 404 is a refusal too, both in the words of refused; anything
// else but 200 is a 502.
func ask(ctx context.Context, service, address, bearer, refused string, v any) *callerRefusal {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return &callerRefusal{http.StatusBadGateway, err.Error()}
	}
	req.Header.Set("Authorization", bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return &callerRefusal{http.StatusBadGateway, fmt.Sprintf("%s is not reached: %v", service, err)}
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return &callerRefusal{http.StatusUnauthorized, service + " did not accept the caller"}
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound:
		return &callerRefusal{http.StatusForbidden, refused}
	case resp.StatusCode != http.StatusOK:
		return &callerRefusal{http.StatusBadGateway, fmt.Sprintf("%s answered %d", service, resp.StatusCode)}
	}
	if err := json.Unmarshal(body, v); err != nil {
		return &callerRefusal{http.StatusBadGateway, fmt.Sprintf("the answer of %s is not read: %v", service, err)}
	}
	return nil
}
