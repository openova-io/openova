package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// A checkout reaches this service at least once: a customer presses the button
// twice, or a client repeats a request whose answer was lost. Checkout is
// therefore an idempotent receiver. A client names its attempt in the header
// Idempotency-Key; the key is kept with the order and the debit in one
// transaction (store/checkout_key.go), for the caller and the Organization.
//
//   - the same key and the same content: the first answer again, no second order
//   - the same key and another content: 422 with the code
//     idempotency-key-reused, nothing written; the key has paid an order
//   - a key whose attempt was refused or failed: runs as if it were new
//   - a question (asks_only), for a client that no longer holds the content or
//     must not pay again: 422 as above when the key has paid, and 409 with the
//     code already-ordered as below when the caller paid for this Organization
//     without a key, as an earlier release of this service did. Otherwise the key
//     is closed and the answer is 409 with the code order-not-placed; so is the
//     answer to every later request under the key, the first one included when
//     it arrives late. "Not placed" is therefore final, and the customer can
//     order anew without paying twice. It is answered also when the Organization
//     is gone or no longer the caller's
//   - no key: a repeat of the same content within unkeyedCheckoutKept is the
//     same order
//   - another key, or none, for a purchase the customer already ordered
//     (store/same_purchase.go): two tabs, a second device or a browser whose
//     storage was cleared do not know the key of the first sending. 409 with the
//     code already-ordered, the newest order whose Organization is not deleted
//     and that Organization, and the older ones; nothing written. A customer who
//     wants one more sends besides_order with the order named here. The same
//     answer when another of its people already ordered the Organization. Whether
//     an Organization that was reported as deleted still is, the tenant service
//     says (goneOrganizations); while it cannot, 502 and nothing written. The
//     answer names in living the reported ones that exist after all, so that a
//     client whose own list misses one does not take it for deleted
//   - a question (asks_only) without an Organization: 409 as above when the
//     caller already ordered this purchase, else 200 {"already_ordered":false}.
//     A client asks it before it creates an Organization that the order would
//     then not need
const (
	idempotencyKeyHeader = "Idempotency-Key"
	maxIdempotencyKey    = 255

	// sentCheckoutKeyKept is how long a client may repeat a request it sent
	// with a key: a year, because a customer may come back to an unanswered
	// order much later, and a forgotten key would pay it a second time. The
	// customer's next paid checkout removes the keys past it.
	sentCheckoutKeyKept = 365 * 24 * time.Hour
	// unkeyedCheckoutKept is how long the same content without a key counts as
	// a repeat that gets the first answer again: long enough for a double click
	// and a client's retry after a timeout. Later it is refused as already
	// ordered.
	unkeyedCheckoutKept = 2 * time.Minute
)

var errIdempotencyKey = errors.New("Idempotency-Key must be 1 to 255 visible ASCII characters")

// sentCheckoutKey reads the client's key; "" when it sent none.
func sentCheckoutKey(r *http.Request) (string, error) {
	key := r.Header.Get(idempotencyKeyHeader)
	if len(key) > maxIdempotencyKey {
		return "", errIdempotencyKey
	}
	for i := 0; i < len(key); i++ {
		if key[i] <= ' ' || key[i] > '~' {
			return "", errIdempotencyKey
		}
	}
	return key, nil
}

// checkoutKey is the key this request is paid under. The fingerprint covers
// every field of the body that says what is ordered, with an absent list equal
// to an empty one and the topology in its canonical form. The price the customer
// agreed to (total, currency, offer version) is a condition of the order and
// not a part of it: a release that does not know the fields gives the same
// fingerprint. The prefix keeps a key a client sends apart from one made here.
func (req checkoutRequest) checkoutKey(sent, topology string) (*store.CheckoutKey, error) {
	req.Topology = topology
	req.ExpectedTotalBaisa, req.ExpectedCurrency, req.ExpectedOfferVersion = nil, "", nil
	if req.Apps == nil {
		req.Apps = []string{}
	}
	if req.Addons == nil {
		req.Addons = []string{}
	}
	content, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(content)
	fingerprint := hex.EncodeToString(sum[:])
	if sent == "" {
		return &store.CheckoutKey{Key: "same:" + fingerprint, Fingerprint: fingerprint, Keep: unkeyedCheckoutKept, BesidesOrder: req.BesidesOrder}, nil
	}
	return &store.CheckoutKey{Key: "sent:" + sent, Fingerprint: fingerprint, Keep: sentCheckoutKeyKept, BesidesOrder: req.BesidesOrder}, nil
}

// answerRepeatedCheckout answers a request whose key already paid an order or
// was closed without one, and reports whether err was one of these. The first
// request published the order and started the Organization, so a repeat does
// neither. living are the Organizations of this purchase that were reported
// deleted and exist.
func answerRepeatedCheckout(w http.ResponseWriter, err error, living ...string) bool {
	var repeated *store.RepeatedCheckoutError
	var ordered *store.AlreadyOrderedError
	switch {
	case errors.As(err, &repeated):
		slog.Info("checkout: repeated request, first answer given again")
		writeCheckoutAnswer(w, repeated.Answer)
	case errors.Is(err, store.ErrCheckoutKeyReused):
		slog.Warn("checkout: key reused with another content")
		respond.JSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error": "This request was already used for another order. Nothing was ordered and nothing was paid now.",
			"code":  "idempotency-key-reused",
		})
	case errors.Is(err, store.ErrCheckoutKeyClosed):
		slog.Info("checkout: key closed without an order")
		respond.JSON(w, http.StatusConflict, map[string]string{
			"error": "This order was not placed and nothing was paid.",
			"code":  "order-not-placed",
		})
	case store.IsCustomerErased(err):
		slog.Info("checkout: refused, the customer is erased")
		respond.JSON(w, http.StatusConflict, map[string]string{
			"error": "this account was erased; nothing was ordered and nothing was paid",
			"code":  "order-not-placed",
		})
	case errors.As(err, &ordered):
		slog.Info("checkout: purchase already ordered", "order_id", ordered.OrderID)
		body := map[string]any{
			"error":     "this is already ordered; nothing was paid again",
			"code":      "already-ordered",
			"order_id":  ordered.OrderID,
			"tenant_id": ordered.TenantID,
		}
		if len(ordered.Older) > 0 {
			body["older"] = ordered.Older
		}
		if len(living) > 0 {
			body["living"] = living
		}
		respond.JSON(w, http.StatusConflict, body)
	default:
		return false
	}
	return true
}

// writeCheckoutAnswer writes the answer of a paid checkout, byte for byte the
// one kept with its key.
func writeCheckoutAnswer(w http.ResponseWriter, answer []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(answer); err != nil {
		slog.Warn("checkout: write answer", "error", err)
	}
}

// answerQuestion says for good what became of the caller's own key, and orders
// and starts nothing. It comes before the owner check: keys are looked up per
// customer, so it tells nobody anything about another one's, and an order whose
// Organization was deleted meanwhile would else never get an answer. For the
// same reason the customer row it may have to make names no Organization: the
// deletion of an Organization marks the ledger of the customers that name it
// (store.MarkCreditLedgerTenantDeleted).
func (h *Handler) answerQuestion(w http.ResponseWriter, r *http.Request, req checkoutRequest, userID, sentKey string) {
	ctx := r.Context()
	key, err := req.checkoutKey(sentKey, "")
	if err == nil {
		var cust *store.Customer
		if cust, err = h.checkoutCustomer(ctx, userID, ""); err == nil {
			err = h.Store.CloseCheckout(ctx, cust.ID, req.TenantID, key)
		}
	}
	if !answerRepeatedCheckout(w, err) {
		slog.Error("checkout: answer question", "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to look up the order")
	}
}

// findSamePurchase says whether the caller already ordered this purchase, or
// anything for its Organization: an AlreadyOrderedError, or nil. It writes
// nothing. living are the Organizations of the purchase that were reported
// deleted and exist.
func (h *Handler) findSamePurchase(ctx context.Context, order *store.Order, besides string) (living []string, err error) {
	cust, err := h.Store.GetCustomerByUserID(ctx, middleware.UserIDFromContext(ctx))
	if err != nil || cust == nil {
		return nil, err
	}
	order.CustomerID = cust.ID
	gone, living, err := h.goneOrganizations(ctx, order)
	if err != nil {
		return nil, err
	}
	return living, h.Store.FindSamePurchase(ctx, order, besides, gone)
}

// answerSamePurchase answers what findSamePurchase found or why it could not
// look. false: there is no such order, and nothing was answered.
func answerSamePurchase(w http.ResponseWriter, err error, living []string) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, errTenantUnavailable):
		slog.Error("checkout: look for the same purchase", "error", err)
		respond.Error(w, http.StatusBadGateway, msgTenantUnavailable)
	case !answerRepeatedCheckout(w, err, living...):
		slog.Error("checkout: look for the same purchase", "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to look up your orders")
	}
	return true
}

// answerWhetherOrdered says whether the caller already ordered this purchase, and
// writes nothing. It is priced like the order it stands for, so both compare the
// same normalised content and refuse the same purchases.
func (h *Handler) answerWhetherOrdered(w http.ResponseWriter, r *http.Request, req checkoutRequest) {
	ctx := r.Context()
	topology, err := normalizeTopology(req.Topology)
	if err != nil {
		respond.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	priced, err := h.priceOrder(ctx, req.pricing(topology))
	if err != nil {
		status, body := pricingErrorResponse(err)
		slog.Error("checkout: price question", "error", err, "status", status, "plan_id", req.PlanID)
		respond.JSON(w, status, body)
		return
	}
	living, err := h.findSamePurchase(ctx, req.order("", topology, priced), req.BesidesOrder)
	if !answerSamePurchase(w, err, living) {
		respond.JSON(w, http.StatusOK, map[string]bool{"already_ordered": false})
	}
}
