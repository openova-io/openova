package orgintake

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// orderBody is the purchase as it stands after the order, never a difference.
type orderBody struct {
	PlanSlug  string          `json:"planSlug"`
	Commerce  json.RawMessage `json:"commerce"`
	OrderedAt time.Time       `json:"orderedAt"`
}

// HandleOrder serves a settled order for Organization {id}, which exists:
//
//	PUT /api/v1/internal/organizations/{id}/order?tenant=<id in the tenant service>
//
// It acts only for the id the Organization's label carries, and never on the
// platform's own Organization (owned, owner.go). The plan and the commerce
// block are committed to the Organization's file in one commit
// (intent.ApplyOrder); 202 with the change. An order the file already holds
// commits nothing, and one that a later order overtook commits its payment
// alone; both answer 200 once the cluster shows the file and 202 until then.
func (rt *Route) HandleOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		refuse(w, http.StatusMethodNotAllowed, "method-not-allowed", "this route accepts PUT only")
		return
	}
	if !rt.authenticate(w, r) {
		return
	}
	slug := chi.URLParam(r, "id")
	if !slugRE.MatchString(slug) {
		refuse(w, http.StatusUnprocessableEntity, "invalid-slug", fmt.Sprintf("%q is not the name of an Organization; nothing was committed", slug))
		return
	}
	order, ok := parseOrder(w, r, slug)
	if !ok {
		return
	}
	d, err := intent.OrganizationsReady(r.Context(), rt.orgs)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	if !rt.owned(w, r, d, slug) {
		return
	}
	out, err := intent.ApplyOrder(r.Context(), d, order)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	rt.log.Info("internal organization order", "organization", slug, "order", order.Commerce["orderID"], "plan", order.PlanSlug, "noop", out.Noop)
	intent.Answer(w, out, intent.OfferRepo, 0, nil)
}

// parseOrder reads and checks the body. A refusal is written here.
func parseOrder(w http.ResponseWriter, r *http.Request, slug string) (intent.Order, bool) {
	var body orderBody
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		refuse(w, http.StatusRequestEntityTooLarge, "body-too-large", fmt.Sprintf("the request is larger than %d bytes; nothing was committed", MaxBody))
		return intent.Order{}, false
	}
	if err == nil {
		err = json.Unmarshal(raw, &body)
	}
	if err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", fmt.Sprintf("the body is not one JSON object of this route: %v; nothing was committed", err))
		return intent.Order{}, false
	}
	commerce, status, code, msg := commerceOf(body.Commerce, "")
	if code == "" && commerce == nil {
		status, code, msg = http.StatusUnprocessableEntity, "commerce-without-order", "the order has no commerce block"
	}
	if code != "" {
		refuse(w, status, code, msg+"; nothing was committed")
		return intent.Order{}, false
	}
	if body.OrderedAt.IsZero() {
		refuse(w, http.StatusUnprocessableEntity, "order-without-time", "orderedAt is required: a later order wins over an earlier one; nothing was committed")
		return intent.Order{}, false
	}
	// Which plans there are is the offer's to say, and billing priced this one
	// from it. A list here would refuse a plan the sovereign-admin added after
	// the customer paid for it.
	if strings.TrimSpace(body.PlanSlug) == "" {
		refuse(w, http.StatusUnprocessableEntity, "order-without-plan", "planSlug is required: the plan after the order; nothing was committed")
		return intent.Order{}, false
	}
	return intent.Order{Organization: slug, PlanSlug: body.PlanSlug, Commerce: commerce, OrderedAt: body.OrderedAt}, true
}
