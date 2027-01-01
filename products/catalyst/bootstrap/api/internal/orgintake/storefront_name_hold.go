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

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// nameCheckBudget: the tenant service itself asks the platform about the name
// and gives that 5 seconds.
const nameCheckBudget = 8 * time.Second

// NameFree is binding.NameFree for the console's create of the Organization
// name; it refuses as well while an order of the storefront holds the name
// (409) or nobody can tell (503).
//
// The storefront's order asks this service about its Organizations
// (HandleExists); here this service asks about the storefront's orders,
// through the same public check a customer's browser uses, at the
// Organization gateway. Every other answer of that check is about what the
// create already judges itself. A Sovereign without the storefront's services
// has no such orders: its create does not ask.
func NameFree(ctx context.Context, d intent.Deps, idx capability.Index, storefront bool, gateway, name string) *binding.Refusal {
	if ref := binding.NameFree(ctx, d, idx, name); ref != nil || !storefront {
		return ref
	}
	held, err := heldByAnOrder(ctx, gateway, name)
	if err != nil {
		slog.Error("org create: the storefront's orders cannot be asked about the name", "subdomain", name, "error", err)
		return &binding.Refusal{Status: http.StatusServiceUnavailable, Code: "name-check-unavailable",
			Message: "the name cannot be checked right now, please try again"}
	}
	if held {
		return &binding.Refusal{Status: http.StatusConflict, Code: "subdomain-taken",
			Message: fmt.Sprintf("the name %q is held by an order of the storefront; please choose another name", name)}
	}
	return nil
}

// heldByAnOrder asks the storefront's name check whether an order holds the
// name.
func heldByAnOrder(ctx context.Context, gateway, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, nameCheckBudget)
	defer cancel()
	// naming-guard: alias — the gateway serves the public name check only at
	// its legacy path (one-release deprecation); this call moves with it.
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
