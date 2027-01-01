package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/catalog"
)

// planOfOffer reads the plan sent from the committed offer. It returns false,
// having answered the request, for an empty plan, a value that is not a plan of
// the offer (422) and an offer that cannot be read (502).
func (h *Handler) planOfOffer(ctx context.Context, w http.ResponseWriter, sent string) (*catalog.Package, bool) {
	slug := planSlug(sent)
	if slug == "" {
		refuseWish(w, "plan-required", "An organization needs a plan of the offer. Please choose a plan.")
		return nil, false
	}
	if h.Offer == nil {
		slog.Error("plan check: no offer reader configured", "plan_id", sent)
		respond.Error(w, http.StatusBadGateway, "failed to look up plan")
		return nil, false
	}
	pkg, err := h.Offer.PlanBySlug(ctx, slug)
	if err != nil {
		slog.Error("plan check: read offer", "error", err, "plan_id", sent)
		respond.Error(w, http.StatusBadGateway, "failed to look up plan")
		return nil, false
	}
	if pkg == nil {
		refuseWish(w, "plan-unknown", fmt.Sprintf("The plan %q is not a plan of the offer.", sent))
		return nil, false
	}
	return pkg, true
}

// checkOrderWish checks the plan and the add-ons of a new Organization against
// the committed offer and stores them in body in their one form: the plan's
// slug, the offer's sku of it, the add-on skus. They stay a wish: the settled
// order replaces them (launchCommerce). It returns false, having answered the
// request, when one of them is not offered.
func (h *Handler) checkOrderWish(ctx context.Context, w http.ResponseWriter, body *createOrgRequest) bool {
	sent := body.PlanID
	if planSlug(sent) == "" {
		sent = body.PackageSKU
	} else if sku := planSlug(body.PackageSKU); sku != "" && sku != planSlug(sent) {
		refuseWish(w, "plan-mismatch", "plan_id and package_sku name different plans.")
		return false
	}
	pkg, ok := h.planOfOffer(ctx, w, sent)
	if !ok {
		return false
	}

	// Ids that are not add-on skus are not a purchase and are dropped, as the
	// billing service does with the same list.
	addons := events.BSSAddonSKUs(body.AddOns)
	for _, sku := range addons {
		if !slices.Contains(pkg.Addons, sku) {
			refuseWish(w, "addon-unknown", fmt.Sprintf("The add-on %q is not offered with the plan %q.", sku, planSlug(sent)))
			return false
		}
	}

	body.PlanID = planSlug(sent)
	body.PackageSKU = strings.ToLower(strings.TrimSpace(pkg.SKU))
	body.AddOns = addons
	return true
}

func refuseWish(w http.ResponseWriter, code, message string) {
	respond.JSON(w, http.StatusUnprocessableEntity, map[string]any{"error": code, "message": message})
}
