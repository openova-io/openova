package handlers

// The caller of a checkout owns the Organization the order is for.
//
// An order starts the Organization it names: order.placed makes the
// provisioning service install it, and the settlement launch marks it active.
// The tenant_id of the body is therefore only a claim. The membership lives in
// the tenant service, so billing asks it, with the caller's own bearer token,
// at the path its router serves (shared/orgroutes). The form is the one of the
// provisioning service's day-2 changes (provisioning/handlers/caller.go).
//
//	no verified caller                          401
//	not owner or admin of the Organization      403
//	the tenant service cannot answer            502
//	owner or admin                              the checkout goes on
//
// A foreign and a nonexistent Organization get the same 403, so the answer
// does not tell which ids exist. Every refusal comes before the first write.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgroutes"
)

// DefaultTenantURL is the tenant service as the chart deploys it
// (products/catalyst/chart/templates/org-services/configmap.yaml, TENANT_URL).
const DefaultTenantURL = "http://organizations.org-services.svc.cluster.local:8083"

const (
	msgNotMember         = "not a member of this organization"
	msgTenantUnavailable = "your organization could not be checked right now; no order was placed, please try again"
)

// callerRefusal is why a request is refused before it writes anything. msg is
// shown to the customer: it carries no internal detail.
type callerRefusal struct {
	status int
	msg    string
}

// refuseUnlessOwner is nil when the verified caller of r is owner or admin of
// the Organization tenantID, and the refusal otherwise.
func (h *Handler) refuseUnlessOwner(r *http.Request, tenantID string) *callerRefusal {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		return &callerRefusal{http.StatusUnauthorized, "missing user identity"}
	}
	status, members, err := readMembers(r.Context(),
		h.tenantBase()+orgroutes.Path(orgroutes.Members, tenantID), r.Header.Get("Authorization"))
	switch {
	case err != nil:
		slog.Error("checkout: the tenant service cannot answer who owns the organization",
			"error", err, "tenant_id", tenantID, "userID", userID)
		return &callerRefusal{http.StatusBadGateway, msgTenantUnavailable}
	case status == http.StatusUnauthorized:
		return &callerRefusal{http.StatusUnauthorized, "the sign-in was not accepted; please sign in again"}
	case status != http.StatusOK:
		return &callerRefusal{http.StatusForbidden, msgNotMember}
	}
	for _, m := range members {
		if m.UserID != userID {
			continue
		}
		if m.Role == "owner" || m.Role == "admin" {
			return nil
		}
		return &callerRefusal{http.StatusForbidden, "owner or admin role required"}
	}
	return &callerRefusal{http.StatusForbidden, msgNotMember}
}

// tenantBase is the address of the tenant service without a trailing slash.
func (h *Handler) tenantBase() string {
	if base := strings.TrimRight(h.TenantURL, "/"); base != "" {
		return base
	}
	return DefaultTenantURL
}

type orgMember struct {
	UserID string `json:"user_id"`
	Role   string `json:"role"`
}

// readMembers asks the tenant service for the members of one Organization. The
// status is 200 (members read), 401, 403 or 404; anything else is an error.
func readMembers(ctx context.Context, address, bearer string) (int, []orgMember, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return resp.StatusCode, nil, nil
	default:
		return 0, nil, fmt.Errorf("the tenant service answered %d", resp.StatusCode)
	}
	var members []orgMember
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&members); err != nil {
		return 0, nil, fmt.Errorf("the tenant service answer is not read: %w", err)
	}
	return http.StatusOK, members, nil
}

// errTenantUnavailable: the tenant service did not say whether an Organization
// is deleted.
var errTenantUnavailable = errors.New("the tenant service cannot answer")

// goneOrganizations returns the Organizations of the customer's other orders of
// this purchase that are deleted now. Billing hears of a deletion by an event,
// but an Organization may be set back afterwards, and an event may come late or
// twice; so the owner of that state is asked when the answer decides whether the
// customer pays again. Without an answer the order is refused: an Organization
// taken for deleted that lives would let him pay twice without a question.
// living are the reported ones that exist after all.
func (h *Handler) goneOrganizations(ctx context.Context, order *store.Order) (gone, living []string, err error) {
	reported, err := h.Store.ReportedDeleted(ctx, order)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, id := range reported {
		deleted, err := h.isDeleted(ctx, h.tenantBase()+"/tenant/internal/tenants/"+url.PathEscape(id)+"/subdomain")
		if err != nil {
			return nil, nil, fmt.Errorf("%w: organization %s: %w", errTenantUnavailable, id, err)
		}
		if deleted {
			gone = append(gone, id)
		} else {
			living = append(living, id)
		}
	}
	return gone, living, nil
}

// isDeleted reads one Organization from the tenant service's internal route:
// deleted by its status, or its row is gone (404). Only the service's own answer
// counts: a 404 without its JSON error comes from something else, and an answer
// without a status from a version that does not say it.
func (h *Handler) isDeleted(ctx context.Context, address string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return false, err
	}
	resp, err := h.callTenant(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return false, fmt.Errorf("the tenant service answered %d", resp.StatusCode)
	}
	var answer struct {
		Status *string `json:"status"`
		Error  string  `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer); err != nil {
		return false, fmt.Errorf("the tenant service answer is not read: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound && answer.Error != "":
		return true, nil
	case resp.StatusCode == http.StatusOK && answer.Status != nil:
		return *answer.Status == "deleted", nil
	}
	return false, fmt.Errorf("the tenant service answered %d without a status", resp.StatusCode)
}
