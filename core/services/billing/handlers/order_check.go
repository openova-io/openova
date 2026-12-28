package handlers

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/orgroutes"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// orderChange is what an order for a running Organization takes away. The
// customer names the applications given up; one that is only missing from the
// order's list is never removed, because the settled order can reach the
// Organization hours later, after another application was installed.
type orderChange struct {
	RemoveApps []string `json:"remove_apps"`
}

// column is the change as the order row keeps it, nil when there is none.
func (c *orderChange) column() json.RawMessage {
	if c == nil {
		return nil
	}
	b, _ := json.Marshal(orderChange{RemoveApps: append([]string{}, c.RemoveApps...)})
	return b
}

// orderCheck is the body of orgroutes.OrderCheck.
type orderCheck struct {
	PackageSKU string       `json:"package_sku"`
	Apps       []string     `json:"apps"`
	Addons     []string     `json:"addons"`
	Change     *orderChange `json:"change,omitempty"`
}

var orderCheckClient = &http.Client{Timeout: 10 * time.Second}

const orderNotChecked = "your organization could not be checked right now; no order was placed, please try again"

// orderAccepted asks the Organization's service, with the caller's own token,
// whether the caller may place this order for the Organization it names and
// whether the order can be delivered: its applications are in the catalog and
// fit the plan, its add-ons are offered with it. It answers the request itself
// and returns false on every other answer than a yes, an unreadable one
// included: nothing is debited on a guess.
func (h *Handler) orderAccepted(w http.ResponseWriter, r *http.Request, req checkoutRequest) bool {
	base := strings.TrimRight(h.TenantURL, "/")
	if base == "" {
		slog.Error("checkout: the organization service's address is not set")
		respond.Error(w, http.StatusBadGateway, orderNotChecked)
		return false
	}
	sku := strings.ToLower(strings.TrimSpace(req.PackageSKU))
	if sku == "" {
		sku = "plan." + strings.ToLower(strings.TrimSpace(req.PlanID))
	}
	body, _ := json.Marshal(orderCheck{PackageSKU: sku, Apps: req.Apps, Addons: req.Addons, Change: req.Change})
	ask, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
		base+orgroutes.Path(orgroutes.OrderCheck, req.TenantID), bytes.NewReader(body))
	if err != nil {
		slog.Error("checkout: build order check", "error", err)
		respond.Error(w, http.StatusBadGateway, orderNotChecked)
		return false
	}
	ask.Header.Set("Content-Type", "application/json")
	ask.Header.Set("Authorization", r.Header.Get("Authorization"))
	resp, err := orderCheckClient.Do(ask)
	if err != nil {
		slog.Error("checkout: order check", "tenant_id", req.TenantID, "error", err)
		respond.Error(w, http.StatusBadGateway, orderNotChecked)
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		slog.Error("checkout: read order check", "tenant_id", req.TenantID, "error", err)
		respond.Error(w, http.StatusBadGateway, orderNotChecked)
		return false
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return true
	case http.StatusUnauthorized:
		respond.Error(w, http.StatusUnauthorized, "your sign-in was not accepted; please sign in again")
	case http.StatusForbidden, http.StatusNotFound:
		// The same answer for both: whether an Organization exists is not told
		// to a person who has no part in it.
		respond.Error(w, http.StatusForbidden, "only an owner or admin of the organization can order for it")
	case http.StatusConflict, http.StatusUnprocessableEntity:
		if !json.Valid(answer) {
			respond.Error(w, http.StatusBadGateway, orderNotChecked)
			return false
		}
		slog.Info("checkout: order refused by the organization service",
			"tenant_id", req.TenantID, "status", resp.StatusCode, "answer", string(answer))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(answer)
	default:
		slog.Error("checkout: order check", "tenant_id", req.TenantID, "status", resp.StatusCode)
		respond.Error(w, http.StatusBadGateway, orderNotChecked)
	}
	return false
}
