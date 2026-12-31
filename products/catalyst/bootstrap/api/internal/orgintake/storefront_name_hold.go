package orgintake

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"
)

// nameCheckBudget: the tenant service itself asks the platform about the name
// and gives that 5 seconds.
const nameCheckBudget = 8 * time.Second

// RefuseHeldName answers the console's create of the Organization name when an
// order of the storefront holds the name (409) or nobody can tell (503), and
// says whether it did.
//
// The storefront's order asks this service about its Organizations
// (HandleExists); here this service asks about the storefront's orders,
// through the same public check a customer's browser uses, at the
// Organization gateway. Every other answer of that check is about what the
// create already judges itself. A Sovereign without the storefront's services
// has no such orders: its create does not ask.
func RefuseHeldName(w http.ResponseWriter, r *http.Request, gateway, name string) bool {
	held, err := heldByAnOrder(r.Context(), gateway, name)
	if err != nil {
		slog.Error("org create: the storefront's orders cannot be asked about the name", "subdomain", name, "error", err)
		refuse(w, http.StatusServiceUnavailable, "name-check-unavailable", "the name cannot be checked right now, please try again")
		return true
	}
	if held {
		refuse(w, http.StatusConflict, "subdomain-taken", fmt.Sprintf("the name %q is held by an order of the storefront; please choose another name", name))
	}
	return held
}

// heldByAnOrder asks the storefront's name check whether an order holds the
// name.
func heldByAnOrder(ctx context.Context, gateway, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, nameCheckBudget)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		gateway+"/api/tenant/check-slug/"+url.PathEscape(name), nil)
	if err != nil {
		return false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("the name check answered %d", resp.StatusCode)
	}
	var answer struct {
		Available *bool  `json:"available"`
		Reason    string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&answer); err != nil {
		return false, fmt.Errorf("read the name check: %w", err)
	}
	if answer.Available == nil {
		return false, fmt.Errorf("the name check gave no answer")
	}
	return !*answer.Available && answer.Reason == "held", nil
}
