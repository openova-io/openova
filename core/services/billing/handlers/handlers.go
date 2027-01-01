package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/core/services/billing/packages"
	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgapps"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

// #2941 (2026-06-03): per-customer rate-limit on /checkout to mitigate
// voucher-spam patterns flagged by UAT Wave-2 ATTACK#10. The single-use
// + transactional checkout already prevents double-spend; this guards
// against denial-of-service via repeated invalid-promo attempts.
//
// Token bucket: 5 requests per 60s per userID. Process-local (each
// pod has its own bucket); for multi-replica deployments the gateway
// already enforces a global per-IP limit, so this is a per-pod
// per-user backstop.
//
// Threshold (5 req/min) chosen to be generous enough that legitimate
// retries (1-2 per minute on form errors) never trip, but cheap enough
// that an attacker spamming codes is throttled to <1% of unlimited rate.

type checkoutRateLimiter struct {
	mu       sync.Mutex
	buckets  map[string]*checkoutBucket
	max      int
	window   time.Duration
	lastSwap time.Time
}

type checkoutBucket struct {
	count       int
	windowStart time.Time
}

var globalCheckoutRateLimiter = &checkoutRateLimiter{
	buckets: make(map[string]*checkoutBucket),
	max:     5,
	window:  60 * time.Second,
}

// Allow returns whether the userID is within the budget, and — when it is NOT —
// how many whole seconds remain before the window rolls over.
//
// #5634 (UAT row 92): the retry window is returned rather than kept private
// because the funnel has to TELL the customer how long to wait. Before this the
// handler answered 429 with no window at all, the marketplace fell back to its
// 10s default, and the customer was advised to retry ~50s early into a 60s
// window — which re-trips this very limiter and makes the throttling worse.
// Should be called once per checkout request. Concurrent-safe.
func (rl *checkoutRateLimiter) Allow(userID string) (bool, int) {
	if userID == "" {
		return true, 0 // unauth requests get blocked elsewhere (401)
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	b, ok := rl.buckets[userID]
	if !ok || now.Sub(b.windowStart) > rl.window {
		rl.buckets[userID] = &checkoutBucket{count: 1, windowStart: now}
		return true, 0
	}
	b.count++
	if b.count <= rl.max {
		return true, 0
	}
	// Round UP the remaining window: advising a shorter wait than the limiter
	// enforces guarantees the next attempt is rejected too.
	remaining := int(math.Ceil((rl.window - now.Sub(b.windowStart)).Seconds()))
	if remaining < 1 {
		remaining = 1
	}
	return false, remaining
}

// Handler holds dependencies for billing HTTP handlers.
type Handler struct {
	Store     *store.Store
	TenantURL string // internal URL to tenant service (to dispatch provisioning without broker)
	// TenantTokenFile is the projected service-account token every call to
	// TenantURL carries (tenant_caller.go). Empty sends none.
	TenantTokenFile string

	// Packages reads the committed commerce offer every order is priced
	// from; nil, unconfigured or unreadable answers 503 "offer-unavailable".
	Packages *packages.Client

	// NotificationURL is the internal URL of the notification service's
	// POST /notification/send endpoint. Default in main.go is
	// `http://notification.org-services.svc.cluster.local:8087/notification/send`.
	// Used by IssueVoucher (#D28) to deliver the voucher gifting email to
	// the recipient.
	NotificationURL string

	// SovereignFQDN is the per-Sovereign apex domain (e.g. "omani.works")
	// used to build the public redeem landing URL in voucher-issued
	// emails. NEVER hardcoded; org-billing reads it from chart env
	// `billing.sovereignFQDN`. Empty = best-effort fallback that omits the
	// redeem URL (the template handles it).
	SovereignFQDN string

	// NotificationClient is the HTTP client used to call the notification
	// service. Production wires a 5s-timeout default; tests substitute a
	// round-tripper that captures requests without network I/O.
	NotificationClient *http.Client

	// WalletReviewer judges the bearer of POST /billing/metering/record (the
	// debit port) with a TokenReview; WalletCaller is the one account it
	// admits (setting WALLET_CALLER). A nil reviewer refuses every call.
	WalletReviewer tokenreview.TokenReviewer
	WalletCaller   string

	// InternalReviewer judges the bearer of the routes below InternalPrefix
	// with a TokenReview (internal_caller.go). A nil reviewer refuses every call.
	InternalReviewer tokenreview.TokenReviewer

	// ErasureOptional are the services of an erasure that a Sovereign may run
	// without (erasure_installed.go).
	ErasureOptional OptionalServices

	// JWTSecret is the raw bytes of `org-services-secrets/JWT_SECRET` — the SAME
	// Secret value the notification service reads via secretKeyRef on
	// `org-services-secrets/JWT_SECRET` (see chart templates/org-services/{billing,
	// notification}.yaml). Used to mint a short-lived HS256 service token
	// on the billing→notification hop so notification's JWTAuth middleware
	// (core/services/shared/middleware/jwt.go) accepts the request.
	//
	// Pre-#1999 the billing→notification POST carried only Content-Type
	// and the JSON body, so notification's HS256 gate 401'd every voucher
	// email dispatch. Symptom on t38 (TBD-V8): voucher row persisted,
	// HTTP 200 to operator, no email delivery.
	//
	// Optional — empty bytes mean billing falls back to the legacy
	// no-Authorization-header dispatch. Production wires the real bytes
	// in main.go via the same JWT_SECRET env the inbound JWTAuth
	// middleware already consumes; tests may leave it nil to assert the
	// fallback path or supply test bytes to exercise the mint path.
	JWTSecret []byte

	// emailDispatchWG tracks in-flight fire-and-forget voucher-email
	// goroutines (#3057). IssueVoucher detaches the notification dispatch
	// onto a background context so a slow mothership-relay handshake can't
	// 502 the API; tests Wait() on this to make the detached send
	// deterministic before asserting. Production never Wait()s — the field
	// is inert there.
	emailDispatchWG sync.WaitGroup
}

// ---------------------------------------------------------------------------
// POST /billing/checkout
// ---------------------------------------------------------------------------

type checkoutRequest struct {
	PlanID    string   `json:"plan_id"`
	Apps      []string `json:"apps"`
	Addons    []string `json:"addons"`
	TenantID  string   `json:"tenant_id"`
	PromoCode string   `json:"promo_code"`
	// Topology is the BCP topology chosen on the marketplace /bcp step, in
	// the canonical vocabulary ("single-region" | "active-hot-standby").
	// Empty = single-region. Priced from the package's dr_topology cell
	// in the committed offer (#5104 facet B).
	Topology string `json:"topology"`
	// PackageSKU is the package chosen on the storefront ("plan.m"); empty =
	// `plan.<plan_id>`. Every order is priced from the committed offer.
	PackageSKU string `json:"package_sku"`
	// Overage (founder model 2026-10-10) — only on a package order.
	// OverageMode is "capped" (default when empty: nothing billed beyond the
	// package) or "grow" (quota raised to a ceiling, usage above the package
	// allowance billed in arrears). GrowCeiling: per dimension, 0 or omitted
	// means the package's grow ceiling; only with grow. SpendLimitMonth: an
	// optional monthly overage spend limit (money string, > 0); only with grow.
	OverageMode     string              `json:"overage_mode"`
	GrowCeiling     *events.GrowCeiling `json:"grow_ceiling"`
	SpendLimitMonth string              `json:"spend_limit_month"`
	// AsksOnly makes the request a question about its Idempotency-Key: it
	// never pays, and it closes a key that has not paid (checkout_key.go).
	// Without tenant_id it asks whether the caller already ordered this
	// purchase, needs no key and writes nothing (answerWhetherOrdered).
	AsksOnly bool `json:"asks_only,omitempty"`
	// BesidesOrder names the order the customer was shown when this same
	// purchase was refused as already ordered, and wants one more besides.
	BesidesOrder string `json:"besides_order,omitempty"`
	// ExpectedTotalBaisa is the total the customer was shown and agreed to:
	// amount_baisa of the quote. An order is taken only at it (checkout_total.go).
	ExpectedTotalBaisa *int64 `json:"expected_total_baisa,omitempty"`
	// ExpectedCurrency is the quote's currency: a total is one only with it.
	ExpectedCurrency string `json:"expected_currency,omitempty"`
	// ExpectedOfferVersion is the quote's offer_version. A grow order needs it:
	// its usage is billed at rates that are in no total.
	ExpectedOfferVersion *int64 `json:"expected_offer_version,omitempty"`
	// Change is present on an order that changes an Organization that runs. Apps
	// are then the applications it shall have, Addons replace the add-ons it
	// has, and Change names the applications it gives up.
	Change *orderChange `json:"change,omitempty"`
}

// pricing builds the pricing request from the body.
func (req checkoutRequest) pricing(topology string) pricingRequest {
	return pricingRequest{
		PlanID: req.PlanID, PackageSKU: req.PackageSKU, Apps: req.Apps, Addons: req.Addons, Topology: topology,
		OverageMode: req.OverageMode, GrowCeiling: req.GrowCeiling, SpendLimitMonth: req.SpendLimitMonth,
	}
}

// order is the paid order this request asks for, at its price. AmountOMR is the
// whole-OMR view (see pricedOrder.WholeOMR for the rounding rule); TotalBaisa is
// the exact total the order row, the response and the ledger debit carry.
func (req checkoutRequest) order(customerID, topology string, priced *pricedOrder) *store.Order {
	appsJSON, _ := json.Marshal(req.Apps)
	addonsJSON, _ := json.Marshal(req.Addons)
	return &store.Order{
		CustomerID: customerID, TenantID: req.TenantID, PlanID: req.PlanID,
		Apps: appsJSON, Addons: addonsJSON, Topology: topology,
		AmountOMR: priced.WholeOMR(), AmountBaisa: priced.TotalBaisa, Status: "completed",
		PromoCode:   req.PromoCode,
		PriceSource: priced.PriceSource, OfferVersion: priced.OfferVersion,
		PackageSKU: priced.PackageSKU, AddonLines: priced.linesJSON(),
		OverageMode: priced.OverageMode, GrowCeiling: priced.growCeilingJSON(), SpendLimitMonth: priced.SpendLimitMonth,
		PrepaidBaisa: priced.PrepaidBaisa,
		Setup:        store.OrderSetup{Currency: moneyOf(0, priced.Currency).currency},
	}
}

type checkoutResponse struct {
	OrderID       string `json:"order_id,omitempty"`
	PaidByCredit  bool   `json:"paid_by_credit,omitempty"`
	CreditBalance int    `json:"credit_balance,omitempty"`
	// The priced lines the order row persisted (#6971) — price_source,
	// package_sku, lines, amount_baisa — so the receipt shows what was billed.
	*QuoteResponse
}

// checkoutCustomer finds the caller's customer row, or makes it. tenantID is an
// Organization the caller was checked to be owner or admin of, or "" when nobody
// checked that (answerQuestion). A row made without one gets it here, at the
// first order.
func (h *Handler) checkoutCustomer(ctx context.Context, userID, tenantID string) (*store.Customer, error) {
	cust, err := h.Store.GetCustomerByUserID(ctx, userID)
	if err != nil || (cust != nil && (cust.TenantID != "" || tenantID == "")) {
		return cust, err
	}
	claims, _ := middleware.ClaimsFromContext(ctx)
	email, _ := claims["email"].(string)
	cust = &store.Customer{UserID: userID, TenantID: tenantID, Email: email}
	return cust, h.Store.CreateCustomer(ctx, cust)
}

// Checkout creates an order the wallet's credit covers in full, or refuses.
//
// The order is for an Organization the caller is owner or admin of; for any
// other the answer is 403 and nothing is written (caller.go). A question about a
// key (asks_only) needs no Organization, see answerQuestion.
//
// A promo code is redeemed as credit inside the checkout transaction, before
// the balance is read under the customer lock — it only adds credit. There is
// no card payment: when the balance is short of the total the answer is 402
// {"error":"insufficient-credit","missing_micro":n,"currency":c}, n the exact
// shortfall in millionths of c, and the transaction rolls back: no order, no debit, and the
// voucher is not redeemed.
//
// A repeated request is paid once and gets the first one's answer
// (checkout_key.go). An order is taken only at the total the customer was
// shown (checkout_total.go).
func (h *Handler) Checkout(w http.ResponseWriter, r *http.Request) {
	var req checkoutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	beforeOrganization := req.AsksOnly && req.TenantID == ""
	if req.PlanID == "" || req.TenantID == "" && !beforeOrganization {
		respond.Error(w, http.StatusBadRequest, "plan_id and tenant_id are required")
		return
	}
	if msg := orgapps.Check(req.Apps); msg != "" {
		respond.Error(w, http.StatusUnprocessableEntity, msg+nothingChargedNow)
		return
	}

	sentKey, err := sentCheckoutKey(r)
	if err != nil {
		respond.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.AsksOnly && !beforeOrganization && sentKey == "" {
		respond.Error(w, http.StatusBadRequest, "asks_only needs an Idempotency-Key")
		return
	}

	ctx := r.Context()
	userID := middleware.UserIDFromContext(ctx)
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "missing user identity")
		return
	}

	// A read of the caller's own orders does not count as a checkout attempt.
	if beforeOrganization {
		h.answerWhetherOrdered(w, r, req)
		return
	}

	// #2941 (2026-06-03): per-customer rate-limit (5 req/60s).
	// #5634 (UAT row 92): answer with the retry window in BOTH places a caller
	// may look — the standard `Retry-After` header (RFC 9110 §10.2.3, which is
	// also what any intermediary in front of us would send) and the JSON body,
	// matching the gateway limiter's `retry_after` shape. The marketplace funnel
	// renders it as "wait N seconds"; with no window it guessed, and guessed low.
	if allowed, retryAfter := globalCheckoutRateLimiter.Allow(userID); !allowed {
		slog.Warn("checkout: rate-limit exceeded", "userID", userID, "retryAfter", retryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		respond.JSON(w, http.StatusTooManyRequests, map[string]any{
			"error":       "checkout rate-limit exceeded — please wait before retrying",
			"retry_after": retryAfter,
		})
		return
	}

	if req.AsksOnly {
		h.answerQuestion(w, r, req, userID, sentKey)
		return
	}

	// The order starts the Organization it names, so the caller must be its
	// owner or admin. A refusal comes before every write (caller.go).
	if refusal := h.refuseUnlessOwner(r, req.TenantID); refusal != nil {
		slog.Warn("checkout: refused", "status", refusal.status, "reason", refusal.msg,
			"userID", userID, "tenant_id", req.TenantID)
		respond.Error(w, refusal.status, refusal.msg)
		return
	}

	// Price from the committed offer FIRST, before the customer row and
	// the promo counter (#93): an order the offer refuses writes nothing.
	//
	// The previous order was: redeem promo → compute total. That meant a
	// request that failed pricing (missing plan, stale addon ID, etc.)
	// still burned a promo_redemption slot and incremented times_redeemed.
	// The user saw a 400, retried, and discovered their "one-per-customer"
	// promo was already consumed with no order to show for it.
	//
	// New order: compute total → validate → then redeem. If pricing fails,
	// the promo stays untouched. The admin's redemption cap accounting
	// matches the number of orders that actually exist.
	topology, err := normalizeTopology(req.Topology)
	if err != nil {
		slog.Error("checkout: invalid topology", "error", err, "topology", req.Topology)
		respond.Error(w, http.StatusBadRequest, err.Error())
		return
	}

	// A repeat of a paid checkout is answered before the offer is read again.
	key, err := req.checkoutKey(sentKey, topology)
	if err != nil {
		slog.Error("checkout: build key", "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to read the order")
		return
	}
	if sentKey != "" {
		if err := h.Store.FindCheckout(ctx, userID, req.TenantID, key); err != nil {
			if !answerRepeatedCheckout(w, err) {
				slog.Error("checkout: find key", "error", err)
				respond.Error(w, http.StatusInternalServerError, "failed to look up the order")
			}
			return
		}
	}

	priced, err := h.priceOrder(ctx, req.pricing(topology))
	if err != nil {
		status, body := pricingErrorResponse(err)
		slog.Error("checkout: price order", "error", err, "status", status,
			"plan_id", req.PlanID, "package_sku", req.PackageSKU)
		respond.JSON(w, status, body)
		return
	}
	quote := priced.response(req.PlanID)
	if refuseAnotherTotal(w, req, quote) || refuseUsageInAnotherCurrency(w, quote) {
		return
	}

	// The order still waits for a payment, its address is made as it is sold and
	// the catalog holds its applications, or nothing is charged: asked before the
	// customer row is written, and again directly before the debit.
	order := req.order("", topology, priced)
	if req.Change == nil && !h.mayBePaid(w, r, order, req.BesidesOrder, req.Apps) {
		return
	}
	// A change of an Organization that runs is judged by that Organization's
	// service instead, which knows what it has (order_check.go).
	if req.Change != nil && h.orderAccepted(w, r, req, topology) == nil {
		return
	}

	cust, err := h.checkoutCustomer(ctx, userID, req.TenantID)
	if err != nil {
		slog.Error("checkout: customer", "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to look up customer")
		return
	}

	// The checkout is ONE transaction (CreditOnlyCheckout): the customer row
	// lock, the voucher redemption (only after pricing succeeded, so a pricing
	// failure cannot burn a redemption slot, #93), the balance read, the order
	// and the debit. The order and the debit land together or not at all
	// (#92). The balance is compared exactly (#6971): a BSS-priced order can
	// carry a sub-OMR total (plan M + backup = 10.500); the balance covers it
	// only when it is at least total × 1000 micro-OMR, and the debit is that
	// exact total, so 11 against 10.500 leaves 0.500.
	//
	// Short of the total there is no card payment to fall back to: the answer
	// names the exact shortfall in micro-OMR, and the transaction rolls back,
	// so no order, no debit, and the voucher is not redeemed. The balance
	// never goes below zero.
	order.Change = req.Change.column()
	order.CustomerID = cust.ID
	// Asked before the transaction, so that no request to another service runs
	// under the customer's row lock.
	var living []string
	if req.Change == nil {
		key.Gone, living, err = h.goneOrganizations(ctx, order)
	}
	if err != nil {
		slog.Error("checkout: look for the same purchase", "error", err, "tenant_id", req.TenantID)
		if errors.Is(err, errTenantUnavailable) {
			respond.Error(w, http.StatusBadGateway, msgTenantUnavailable)
			return
		}
		respond.Error(w, http.StatusInternalServerError, "failed to look up your orders")
		return
	}
	// Read before the transaction for the same reason, for the order.placed
	// event, which is written with the order.
	order.Setup.AppConfigs = h.lookupTenantAppConfigs(req.TenantID)
	// credit_balance is the whole-OMR view of what is left after the debit,
	// read under the customer lock, rounded down.
	var answer []byte
	key.Answer = func(orderID string, balanceAfterMicro int64) ([]byte, error) {
		var err error
		answer, err = json.Marshal(checkoutResponse{
			OrderID: orderID, PaidByCredit: true,
			CreditBalance: int(store.FloorDiv(balanceAfterMicro, store.MicroPerOMR)),
			QuoteResponse: quote,
		})
		return answer, err
	}
	// Asked once more directly before the debit: the questions above take their
	// time, and the Organization can be deleted meanwhile. What is left between
	// this answer and the debit, the open order covers: it is paid back
	// (store.CloseDeletedOrder). A refusal because this very request was paid
	// meanwhile, by its repeat, gets the answer of that payment.
	//
	// The event is kept for good and provisioning refuses one without an
	// address; neither answer passes one that is empty.
	if req.Change != nil {
		org := h.orderAccepted(w, r, req, topology)
		if org == nil {
			return
		}
		order.Setup.Subdomain, order.AppliedOrder = org.Slug, &org.OrderID
	} else {
		address, refusal := h.paymentRefusal(ctx, req.TenantID, nil)
		if refusal != nil {
			if sentKey != "" && answerRepeatedCheckout(w, h.Store.FindCheckout(ctx, userID, req.TenantID, key)) {
				return
			}
			h.refusePayment(w, r, order, req.BesidesOrder, refusal)
			return
		}
		order.Setup.Subdomain = address.Subdomain
	}
	balanceAfter, err := h.Store.CreditOnlyCheckout(ctx, order, key)
	if err != nil {
		if answerRepeatedCheckout(w, err, living...) {
			return
		}
		var invalid *store.PromoCodeError
		if errors.As(err, &invalid) {
			slog.Info("checkout: promo not redeemed",
				"customer_id", cust.ID, "code", req.PromoCode, "reason", invalid.Error())
			respond.Error(w, http.StatusBadRequest, "invalid promo code: "+invalid.Error())
			return
		}
		var pending *store.OrderPendingError
		if errors.As(err, &pending) {
			slog.Info("checkout: an earlier order is not applied yet",
				"tenant_id", req.TenantID, "order_id", pending.OrderID)
			respond.JSON(w, http.StatusConflict, map[string]any{
				"code": "order-pending",
				"error": "An earlier order of this Organization is paid and is still being applied. " +
					"Nothing was charged now. Order again when the plan shows it; if it does not, contact support.",
			})
			return
		}
		var other *store.CreditCurrencyError
		if errors.As(err, &other) {
			answerAnotherCurrency(w, quote, other.Currency, wrongCurrencyMessage(quote, other))
			return
		}
		var short *store.InsufficientCreditError
		if errors.As(err, &short) {
			slog.Info("checkout: insufficient credit",
				"customer_id", cust.ID, "total_baisa", priced.TotalBaisa,
				"missing_micro", short.MissingMicro, "promo_code", req.PromoCode)
			respond.JSON(w, http.StatusPaymentRequired, map[string]any{
				"error": "insufficient-credit", "missing_micro": short.MissingMicro, "currency": quote.Currency,
			})
			return
		}
		if errors.Is(err, store.ErrOrderAlreadyPaid) {
			slog.Warn("checkout: refused, the order is already paid — nothing charged",
				"tenant_id", req.TenantID, "customer_id", cust.ID)
			respond.Error(w, http.StatusConflict, orderAlreadyPaid+nothingChargedNow)
			return
		}
		slog.Error("checkout: credit-only checkout", "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to complete credit-only checkout")
		return
	}
	launch, launchErr := h.launchPaidOrg(order)
	recordLaunch(context.WithoutCancel(ctx), h.Store, order, launch, launchErr)

	slog.Info("checkout: settled from credit",
		"customer_id", cust.ID, "order_id", order.ID,
		"total_baisa", priced.TotalBaisa, "credit_after_micro_omr", balanceAfter,
		"promo_code", req.PromoCode)

	writeCheckoutAnswer(w, answer)
}

// ---------------------------------------------------------------------------
// POST /billing/quote
// ---------------------------------------------------------------------------

// Quote prices an order without creating one. Public — the marketplace
// /review page quotes before the customer has signed in — and it never
// touches the store: same body as /billing/checkout (tenant_id and
// promo_code are ignored), same pricing seam (priceOrder), same 422 / 503
// answers, so the number the customer sees on /review and /checkout is the
// number Checkout bills (#6971).
func (h *Handler) Quote(w http.ResponseWriter, r *http.Request) {
	var req checkoutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.PlanID == "" && req.PackageSKU == "" {
		respond.Error(w, http.StatusBadRequest, "plan_id or package_sku is required")
		return
	}
	topology, err := normalizeTopology(req.Topology)
	if err != nil {
		respond.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	priced, err := h.priceOrder(r.Context(), req.pricing(topology))
	if err != nil {
		status, body := pricingErrorResponse(err)
		slog.Warn("quote: price order", "error", err, "status", status,
			"plan_id", req.PlanID, "package_sku", req.PackageSKU)
		respond.JSON(w, status, body)
		return
	}
	respond.OK(w, priced.response(req.PlanID))
}

// ---------------------------------------------------------------------------
// Credits
// ---------------------------------------------------------------------------

// GetBalance returns the current credit balance for the signed-in user along
// with the most recent ledger entries so the Console billing page can show the
// history inline.
func (h *Handler) GetBalance(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := middleware.UserIDFromContext(ctx)
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "missing user identity")
		return
	}
	cust, err := h.Store.GetCustomerByUserID(ctx, userID)
	if err != nil || cust == nil {
		// #85 — emit both legacy (credit_omr) + canonical (credit_baisa).
		respond.OK(w, map[string]any{
			"credit_omr":   0,
			"credit_baisa": 0,
			"credit_micro": 0,
			"credits":      []any{},
			"entries":      []any{},
		})
		return
	}
	balances, err := h.Store.CreditBalances(ctx, cust.ID)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get balance")
		return
	}
	// credits has every currency, and each entry names its own; the fields beside
	// them are the ones in store.CreditCurrency alone.
	type creditView struct {
		Currency string `json:"currency"`
		Baisa    int64  `json:"credit_baisa"`
		Micro    int64  `json:"credit_micro"`
	}
	var bal int64
	credits := make([]creditView, 0, len(balances))
	for _, b := range balances {
		if b.Currency == store.CreditCurrency {
			bal = b.Micro
		}
		credits = append(credits, creditView{b.Currency, store.FloorDiv(b.Micro, store.MicroPerBaisa), b.Micro})
	}
	entries, err := h.Store.ListCreditEntries(ctx, cust.ID, 20)
	if err != nil {
		slog.Warn("list credit entries failed", "error", err)
		entries = nil
	}
	// #85 — emit per-entry amount_baisa alongside the legacy amount_omr so UI
	// clients can normalize to the canonical unit. A row's value is its whole
	// units plus its exact micro-OMR amount (a checkout debit carries only the
	// latter); both views are that value rounded down, in the row's currency.
	type legacyEntry struct {
		ID          string    `json:"id"`
		AmountOMR   int64     `json:"amount_omr"`
		AmountBaisa int64     `json:"amount_baisa"`
		Currency    string    `json:"currency"`
		Reason      string    `json:"reason"`
		OrderID     string    `json:"order_id,omitempty"`
		CreatedAt   time.Time `json:"created_at"`
	}
	view := make([]legacyEntry, 0, len(entries))
	for _, e := range entries {
		view = append(view, legacyEntry{
			ID:          e.ID,
			AmountOMR:   store.FloorDiv(e.Micro(), store.MicroPerOMR),
			AmountBaisa: store.FloorDiv(e.Micro(), store.MicroPerBaisa),
			Currency:    e.Currency,
			Reason:      e.Reason,
			OrderID:     e.OrderID,
			CreatedAt:   e.CreatedAt,
		})
	}
	// credit_micro is the exact balance; credit_omr and credit_baisa are it
	// rounded down to whole units and to baisa.
	respond.OK(w, map[string]any{
		"credit_omr":   store.FloorDiv(bal, store.MicroPerOMR),
		"credit_baisa": store.FloorDiv(bal, store.MicroPerBaisa),
		"credit_micro": bal,
		"credits":      credits,
		"entries":      view,
	})
}

// ---------------------------------------------------------------------------
// Admin — Settings
// ---------------------------------------------------------------------------

// GetAdminSettings returns the billing settings: the publishable Stripe key
// and the time of the last change. No payment-provider credential is held
// in the database, so none is reported, masked or otherwise.
func (h *Handler) GetAdminSettings(w http.ResponseWriter, r *http.Request) {
	if err := requireAdmin(r); err != nil {
		respond.Error(w, http.StatusForbidden, err.Error())
		return
	}
	s, err := h.Store.GetSettings(r.Context())
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to load settings")
		return
	}
	respond.OK(w, map[string]any{
		"stripe_public_key": s.StripePublicKey,
		"updated_at":        s.UpdatedAt,
	})
}

// unknownFieldPrefix starts the error encoding/json returns when a decoder
// that disallows unknown fields meets a field the target type lacks.
const unknownFieldPrefix = "json: unknown field "

// settingsInput is the whole body the settings PUT accepts: the publishable
// key. The value is held raw so that a body naming any other field is
// answered 422 whatever the type of the key; the key's type is checked after.
type settingsInput struct {
	StripePublicKey json.RawMessage `json:"stripe_public_key"`
}

// UpdateAdminSettings accepts the publishable Stripe key. Empty string =
// clear. A body that carries any other field, a payment-provider credential
// among them, is refused whole with 422 "unknown-field" and nothing is
// written: the credentials no longer live in the database. The body is one
// JSON object: a second value after it, or any text that is not white
// space, refuses the body with 400 (422 when that value names another field).
func (h *Handler) UpdateAdminSettings(w http.ResponseWriter, r *http.Request) {
	if err := requireAdmin(r); err != nil {
		respond.Error(w, http.StatusForbidden, err.Error())
		return
	}
	var in, next settingsInput
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(&in)
	if err == nil {
		if err = dec.Decode(&next); err == nil {
			err = errors.New("a second value follows the object")
		} else if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	var key string
	if err == nil && len(in.StripePublicKey) > 0 {
		err = json.Unmarshal(in.StripePublicKey, &key)
	}
	if err != nil {
		if strings.HasPrefix(err.Error(), unknownFieldPrefix) {
			respond.Error(w, http.StatusUnprocessableEntity, "unknown-field")
			return
		}
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := h.Store.UpdateSettings(r.Context(), &store.Settings{StripePublicKey: key}); err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to save settings")
		return
	}
	respond.OK(w, map[string]bool{"ok": true})
}

// ---------------------------------------------------------------------------
// Admin — Promo Codes
// ---------------------------------------------------------------------------

func (h *Handler) AdminListPromos(w http.ResponseWriter, r *http.Request) {
	if err := requireVoucherIssuer(r); err != nil {
		respond.Error(w, http.StatusForbidden, err.Error())
		return
	}
	list, err := h.Store.ListPromoCodes(r.Context())
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to list promos")
		return
	}
	respond.OK(w, list)
}

func (h *Handler) AdminUpsertPromo(w http.ResponseWriter, r *http.Request) {
	if err := requireVoucherIssuer(r); err != nil {
		respond.Error(w, http.StatusForbidden, err.Error())
		return
	}
	var p store.PromoCode
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if p.Code == "" || p.CreditOMR <= 0 {
		respond.Error(w, http.StatusBadRequest, "code and credit_omr are required")
		return
	}
	// #2941 (2026-06-03): minimum-entropy validation. An operator
	// issuing a 4-char code like "ACME" allows brute-force across
	// ~456K combinations via the unauthenticated /redeem-preview
	// endpoint. Enforce minimum 16 chars + alphanumeric so the
	// search-space is at least 36^16 ≈ 8e24. Existing redemptions
	// of pre-#2941 short codes continue to work; this only gates
	// NEW codes at the admin-upsert boundary.
	const minPromoCodeLength = 16
	if len(p.Code) < minPromoCodeLength {
		respond.Error(w, http.StatusBadRequest, fmt.Sprintf("code must be at least %d characters (anti-bruteforce)", minPromoCodeLength))
		return
	}
	for _, r := range p.Code {
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			respond.Error(w, http.StatusBadRequest, "code must contain only alphanumeric characters, '-', or '_'")
			return
		}
	}
	if !creditCurrencyOf(w, &p) {
		return
	}
	if err := h.Store.UpsertPromoCode(r.Context(), &p); err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to save promo")
		return
	}
	respond.OK(w, p)
}

func (h *Handler) AdminDeletePromo(w http.ResponseWriter, r *http.Request) {
	if err := requireVoucherIssuer(r); err != nil {
		respond.Error(w, http.StatusForbidden, err.Error())
		return
	}
	code := r.PathValue("code")
	if code == "" {
		respond.Error(w, http.StatusBadRequest, "code path parameter is required")
		return
	}
	if err := h.Store.DeletePromoCode(r.Context(), code, revokingPerson(r)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			respond.Error(w, http.StatusNotFound, "promo code not found")
			return
		}
		slog.Error("admin delete promo failed", "code", code, "err", err.Error())
		respond.Error(w, http.StatusInternalServerError, "failed to delete promo")
		return
	}
	respond.OK(w, map[string]bool{"ok": true})
}

func (h *Handler) AdminRevenue(w http.ResponseWriter, r *http.Request) {
	// #4274 — widened from superadmin-only to superadmin OR sovereign-admin
	// so a franchised Sovereign's operator can read the revenue rollup that
	// backs the console's native /billing/revenue page. This is a read-only
	// aggregate (no PII, no Stripe keys, no per-customer rows) — the same
	// policy precedent the voucher list/issue/revoke surface set in #117
	// (requireVoucherIssuer). Stripe-settings + per-customer mutations stay
	// superadmin-only.
	if err := requireVoucherIssuer(r); err != nil {
		respond.Error(w, http.StatusForbidden, err.Error())
		return
	}
	summary, err := h.Store.GetRevenueSummary(r.Context())
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get revenue summary")
		return
	}
	// #85 — emit the canonical baisa value alongside the legacy total_mrr
	// (integer OMR). UI clients that understand baisa pick total_mrr_baisa;
	// stale cached clients fall back to total_mrr * 1000.
	respond.OK(w, map[string]any{
		"total_mrr":            summary.TotalMRR,
		"total_mrr_baisa":      store.OMRToBaisa(summary.TotalMRR),
		"total_customers":      summary.TotalCustomers,
		"new_this_month":       summary.NewThisMonth,
		"active_subscriptions": summary.ActiveSubscriptions,
	})
}

func (h *Handler) AdminOrders(w http.ResponseWriter, r *http.Request) {
	// #4274 — widened from superadmin-only to superadmin OR sovereign-admin
	// so a franchised Sovereign's operator can read the recent-orders ledger
	// that backs the console's native /billing/orders page. Read-only
	// aggregate of orders the operator already provisions; same precedent as
	// requireVoucherIssuer (#117). Stripe-settings stay superadmin-only.
	if err := requireVoucherIssuer(r); err != nil {
		respond.Error(w, http.StatusForbidden, err.Error())
		return
	}
	orders, err := h.Store.ListRecentOrders(r.Context())
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to list orders")
		return
	}
	respond.OK(w, orders)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func requireAdmin(r *http.Request) error {
	if middleware.RoleFromContext(r.Context()) != "superadmin" {
		return fmt.Errorf("superadmin role required")
	}
	return nil
}

// requireVoucherIssuer permits both `superadmin` (Catalyst-Zero / direct
// OpenOva operations) and `sovereign-admin` (Franchisee operations on a
// franchised Sovereign) to issue, list, and revoke vouchers. The franchise
// model in docs/FRANCHISE-MODEL.md treats voucher issuance as a per-Sovereign
// `sovereign-admin` action; this helper is the policy gate on the API side
// matching the UI gating in core/admin/src/components/BillingPage.svelte.
//
// Other admin endpoints (Stripe settings, revenue rollups, order lists)
// remain superadmin-only — only the promo CRUD surface is widened.
func requireVoucherIssuer(r *http.Request) error {
	role := middleware.RoleFromContext(r.Context())
	if role == "superadmin" || role == "sovereign-admin" {
		return nil
	}
	return fmt.Errorf("superadmin or sovereign-admin role required")
}

// Canonical BCP topology vocabulary (docs/GLOSSARY); its price is the
// package's dr_topology cell in the committed offer.
const (
	topologySingleRegion     = "single-region"
	topologyActiveHotStandby = "active-hot-standby"
)

// normalizeTopology maps the request field to the canonical vocabulary,
// fail-closed: empty means single-region (free), anything unrecognized is an
// error — a typo must never grant an unbilled paid topology (#5104 facet B).
func normalizeTopology(t string) (string, error) {
	switch t {
	case "", topologySingleRegion:
		return topologySingleRegion, nil
	case topologyActiveHotStandby:
		return topologyActiveHotStandby, nil
	default:
		return "", fmt.Errorf("unknown topology %q (want %q or %q)", t, topologySingleRegion, topologyActiveHotStandby)
	}
}

// ---------------------------------------------------------------------------
// Pricing (#6971) — one source of money per order.
// ---------------------------------------------------------------------------

// pricingRequest is what an order is priced from: the plan id the
// subscription is keyed on, the optional package sku (empty = the package
// `plan.<plan_id>`), the add-on identifiers (`addon.*` SKUs priced from the
// offer; any other id rides on the order unpriced) and the canonical
// topology.
type pricingRequest struct {
	PlanID     string
	PackageSKU string
	Apps       []string
	Addons     []string
	Topology   string
	// Overage — as the checkout body carries them, not yet validated.
	OverageMode     string
	GrowCeiling     *events.GrowCeiling
	SpendLimitMonth string
}

// pricedOrder is an order with every amount settled, in thousandths.
type pricedOrder struct {
	Currency string
	// Decimals is the currency's decimals per the offer: the Stripe scale.
	Decimals int
	// PriceSource is "offer:<version>"; OfferVersion is that version.
	PriceSource   string
	OfferVersion  int64
	PackageSKU    string
	PackageName   string
	Topology      string
	PlanBaisa     int64
	TopologyBaisa int64
	Lines         []store.OrderLine
	TotalBaisa    int64
	// OverageMode is "capped" or "grow", always set. GrowCeiling is the
	// RESOLVED ceiling (all four dimensions), nil when capped.
	// SpendLimitMonth is normalised to three decimals, "" when unset.
	// OverageRates are the chosen package's grow rates (both modes, so the
	// storefront can show what grow would cost); nil when the package offers
	// no grow.
	OverageMode     string
	GrowCeiling     *events.GrowCeiling
	SpendLimitMonth string
	OverageRates    []packages.OverageRate
	// PrepaidBaisa is what the checkout collects for the PACKAGE and its
	// add-on lines (#6971): PlanBaisa plus every non-redundant addon.* line,
	// capped at TotalBaisa — never the topology price. BSS credits it on the
	// Organization's first statement (spec.commerce.prepaidAmount).
	PrepaidBaisa int64
}

// stripeUnitAmount rescales from the storage scale to the currency's
// decimals; the offer states no finer price, so no digit of money drops.
func stripeUnitAmount(minor int64, decimals int) int64 {
	for d := packages.StorageDecimals; d < decimals; d++ {
		minor *= 10
	}
	for d := decimals; d < packages.StorageDecimals; d++ {
		minor /= 10
	}
	return minor
}

// growCeilingJSON is the resolved ceiling as the orders.grow_ceiling JSONB
// column takes it; nil (SQL NULL) when capped.
func (p *pricedOrder) growCeilingJSON() json.RawMessage {
	if p.GrowCeiling == nil {
		return nil
	}
	b, err := json.Marshal(p.GrowCeiling)
	if err != nil {
		return nil
	}
	return b
}

// overageRateJSON is one overage rate on the quote response — the document's
// own shape, so the storefront reads the same object from either.
type overageRateJSON struct {
	Key        string `json:"key"`
	SKU        string `json:"sku"`
	Unit       string `json:"unit"`
	PriceMonth string `json:"price_month"`
}

// WholeOMR is the legacy whole-OMR view of the total. orders.amount_omr
// predates sub-OMR prices; a BSS total can be fractional (plan M + backup =
// 10.500), and its whole-OMR view is rounded UP. The exact figure is
// TotalBaisa — what the order row (amount_baisa), the response (amount_baisa)
// and the credit-ledger debit (amount_micro_omr = TotalBaisa × 1000) carry.
func (p *pricedOrder) WholeOMR() int { return int((p.TotalBaisa + 999) / 1000) }

// linesJSON is the add-on lines as the orders.addon_lines JSONB column takes them.
func (p *pricedOrder) linesJSON() json.RawMessage {
	b, err := json.Marshal(p.lines())
	if err != nil {
		return json.RawMessage(`[]`)
	}
	return b
}

func (p *pricedOrder) lines() []store.OrderLine {
	if p.Lines == nil {
		return []store.OrderLine{}
	}
	return p.Lines
}

// QuoteResponse is a priced order as the API returns it — alone on
// POST /billing/quote and embedded in the checkout response — so the
// storefront renders exactly the lines the order row persisted.
type QuoteResponse struct {
	Currency string `json:"currency"`
	// PriceSource is "offer:<version>"; OfferVersion is that version.
	PriceSource         string            `json:"price_source"`
	OfferVersion        int64             `json:"offer_version"`
	PackageSKU          string            `json:"package_sku,omitempty"`
	PlanID              string            `json:"plan_id,omitempty"`
	PlanAmountBaisa     int64             `json:"plan_amount_baisa"`
	Topology            string            `json:"topology"`
	TopologyAmountBaisa int64             `json:"topology_amount_baisa"`
	Lines               []store.OrderLine `json:"lines"`
	// AmountBaisa is the exact total; AmountOMR the whole-OMR view (WholeOMR).
	AmountBaisa int64 `json:"amount_baisa"`
	AmountOMR   int   `json:"amount_omr"`
	// OverageMode is always present ("capped" by default). GrowCeiling is the
	// resolved ceiling (omitted when capped); SpendLimitMonth omitted when
	// unset; OverageRates the chosen package's rates (omitted when the
	// package offers no grow).
	OverageMode     string              `json:"overage_mode"`
	GrowCeiling     *events.GrowCeiling `json:"grow_ceiling,omitempty"`
	SpendLimitMonth string              `json:"spend_limit_month,omitempty"`
	OverageRates    []overageRateJSON   `json:"overage_rates,omitempty"`
}

func (p *pricedOrder) response(planID string) *QuoteResponse {
	var rates []overageRateJSON
	for _, r := range p.OverageRates {
		rates = append(rates, overageRateJSON{Key: r.Key, SKU: r.SKU, Unit: r.Unit, PriceMonth: r.PriceMonth()})
	}
	mode := p.OverageMode
	if mode == "" {
		mode = store.OverageModeCapped
	}
	return &QuoteResponse{
		OverageMode:         mode,
		GrowCeiling:         p.GrowCeiling,
		SpendLimitMonth:     p.SpendLimitMonth,
		OverageRates:        rates,
		Currency:            p.Currency,
		PriceSource:         p.PriceSource,
		OfferVersion:        p.OfferVersion,
		PackageSKU:          p.PackageSKU,
		PlanID:              planID,
		PlanAmountBaisa:     p.PlanBaisa,
		Topology:            p.Topology,
		TopologyAmountBaisa: p.TopologyBaisa,
		Lines:               p.lines(),
		AmountBaisa:         p.TotalBaisa,
		AmountOMR:           p.WholeOMR(),
	}
}

// orderInvalidError is an order body that breaks the order rules (no plan
// or package, bad overage fields): 400 with the sentence as `error`.
type orderInvalidError struct{ msg string }

func (e *orderInvalidError) Error() string { return e.msg }

func invalidOrder(format string, args ...any) error {
	return &orderInvalidError{msg: fmt.Sprintf(format, args...)}
}

// pricingErrorResponse maps a pricing failure to its HTTP status and body:
// 409 offer_package_required (billing never guesses a package), 400 for the
// order rules, 422 naming the add-on and package the offer refuses, 503
// "offer-unavailable", anything else 400.
func pricingErrorResponse(err error) (int, map[string]any) {
	var refused *packages.RefusedError
	var invalid *orderInvalidError
	switch {
	case errors.Is(err, errPackageRequired):
		return http.StatusConflict, map[string]any{"error": errPackageRequired.Error(), "code": codePackageRequired}
	case errors.As(err, &invalid):
		return http.StatusBadRequest, map[string]any{"error": invalid.Error()}
	case errors.As(err, &refused):
		return http.StatusUnprocessableEntity, map[string]any{
			"error":       refused.Error(),
			"addon_sku":   refused.AddonSKU,
			"package_sku": refused.PackageSKU,
		}
	case errors.Is(err, packages.ErrUnavailable):
		return http.StatusServiceUnavailable, map[string]any{"error": "offer-unavailable"}
	default:
		return http.StatusBadRequest, map[string]any{
			"error": "failed to compute order total: " + err.Error(),
		}
	}
}

// errPackageRequired: no package_sku, and the plan_id is no offer package.
var errPackageRequired = errors.New("this plan is not in the published offer; choose a package")

// codePackageRequired is the machine-readable code of errPackageRequired.
const codePackageRequired = "offer_package_required"

// planPackageSKU is a plan_id's offer package: " M " → plan.m.
func planPackageSKU(planID string) string {
	return packages.PlanSKUPrefix + strings.ToLower(strings.TrimSpace(planID))
}

// priceOrder is the one pricing seam of Checkout and Quote. A package_sku
// decides the package; without one, a plan_id that is an offer package key is
// that package, and any other is errPackageRequired. The overage fields are
// checked first: a wrong one is a 400 whatever the offer says.
func (h *Handler) priceOrder(ctx context.Context, req pricingRequest) (*pricedOrder, error) {
	derived := req.PackageSKU == ""
	if derived && strings.TrimSpace(req.PlanID) == "" {
		return nil, invalidOrder("plan_id or package_sku is required")
	}
	ov, err := checkOverage(req)
	if err != nil {
		return nil, err
	}
	doc, err := h.Packages.Get(ctx)
	if err != nil {
		return nil, err // wraps packages.ErrUnavailable → 503
	}
	if derived {
		sku := planPackageSKU(req.PlanID)
		if _, ok := doc.Package(sku); !ok {
			return nil, errPackageRequired
		}
		req.PackageSKU = sku
	}
	return priceFromOffer(doc, req, ov)
}

// overageRequest is the overage part of an order after the body-level rules:
// mode is "capped" or "grow", ceiling is what the body gave (nil when it gave
// nothing), spendLimit is normalised to three decimals ("" when unset).
type overageRequest struct {
	mode       string
	ceiling    *events.GrowCeiling
	spendLimit string
}

// checkOverage applies the rules that need no offer:
//   - overage_mode is "capped" (or empty) or "grow";
//   - a grow ceiling and a spend limit need grow mode;
//   - a spend limit is a money amount above zero, at most three decimals.
func checkOverage(req pricingRequest) (overageRequest, error) {
	ov := overageRequest{mode: strings.ToLower(strings.TrimSpace(req.OverageMode))}
	switch ov.mode {
	case "":
		ov.mode = store.OverageModeCapped
	case store.OverageModeCapped, store.OverageModeGrow:
	default:
		return ov, invalidOrder("overage_mode %q is not one of \"capped\" or \"grow\"", req.OverageMode)
	}
	ceilingGiven := !req.GrowCeiling.IsZero()
	spend := strings.TrimSpace(req.SpendLimitMonth)
	if ov.mode == store.OverageModeCapped && ceilingGiven {
		return ov, invalidOrder("grow_ceiling applies only in grow mode; this order is capped")
	}
	if ov.mode == store.OverageModeCapped && spend != "" {
		return ov, invalidOrder("spend_limit_month applies only in grow mode; this order is capped")
	}
	if spend != "" {
		minor, err := packages.MinorUnits(spend, packages.StorageDecimals)
		if err != nil {
			return ov, invalidOrder("spend_limit_month %q is not an amount with at most %d decimals", req.SpendLimitMonth, packages.StorageDecimals)
		}
		if minor <= 0 {
			return ov, invalidOrder("spend_limit_month must be more than zero")
		}
		ov.spendLimit = packages.FormatMinor(minor, packages.StorageDecimals)
	}
	if ceilingGiven {
		c := *req.GrowCeiling
		ov.ceiling = &c
	}
	return ov, nil
}

// ceilingDim reads / writes one dimension of a GrowCeiling by its document key.
func ceilingDim(c *events.GrowCeiling, dim string) *float64 {
	switch dim {
	case packages.DimVCPU:
		return &c.VCPU
	case packages.DimMemoryGB:
		return &c.MemoryGB
	case packages.DimDiskGB:
		return &c.DiskGB
	default:
		return &c.BandwidthMbps
	}
}

func formatQuantity(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// resolveGrowCeiling validates the ceiling the order gave against the
// package and fills every dimension: a given value must be at least the
// package headline (when the document states it) and at most the package's
// grow ceiling; an omitted (0) value is the package's grow ceiling.
func resolveGrowCeiling(pkg packages.Package, given *events.GrowCeiling) (*events.GrowCeiling, error) {
	out := &events.GrowCeiling{}
	if given == nil {
		given = &events.GrowCeiling{}
	}
	for _, dim := range packages.Dimensions {
		max := pkg.Grow.Ceiling[dim]
		v := *ceilingDim(given, dim)
		switch {
		case v == 0:
			v = max
		case v < 0:
			return nil, invalidOrder("grow ceiling %s %s on the %s package cannot be negative", dim, formatQuantity(v), pkg.Name)
		default:
			head, hasHead := pkg.Includes[dim]
			if hasHead && (v < head || v > max) {
				return nil, invalidOrder("grow ceiling %s %s on the %s package must be between %s (the package allowance) and %s",
					dim, formatQuantity(v), pkg.Name, formatQuantity(head), formatQuantity(max))
			}
			if v > max {
				return nil, invalidOrder("grow ceiling %s %s on the %s package must be at most %s",
					dim, formatQuantity(v), pkg.Name, formatQuantity(max))
			}
		}
		*ceilingDim(out, dim) = v
	}
	return out, nil
}

// priceFromOffer prices an order from the committed offer: the package's
// price_month, each `addon.*` SKU from its feature cell (any other id gets no
// line) and the active-hot-standby topology (drTopologyBaisa).
func priceFromOffer(doc *packages.Document, req pricingRequest, ov overageRequest) (*pricedOrder, error) {
	var skus []string
	for _, id := range req.Addons {
		if packages.IsAddonSKU(id) {
			skus = append(skus, id)
		}
	}
	q, err := doc.Price(req.PackageSKU, skus)
	if err != nil {
		return nil, err // *packages.RefusedError
	}
	p := &pricedOrder{
		Currency:     q.Currency,
		Decimals:     doc.Decimals,
		PriceSource:  q.PriceSource,
		OfferVersion: doc.Version,
		PackageSKU:   q.PackageSKU,
		PackageName:  q.PackageName,
		Topology:     req.Topology,
		PlanBaisa:    q.PlanMinor,
		Lines:        []store.OrderLine{},
	}
	for _, l := range q.Lines {
		p.Lines = append(p.Lines, store.OrderLine{SKU: l.SKU, Name: l.Name, AmountBaisa: l.PriceMinor, Redundant: l.Redundant})
	}
	// Apps are free for now (an app record has no price field). Checkout has
	// had them checked against the catalog (orderAccepted).

	// Overage (founder model 2026-10-10). The package's rates ride on the
	// quote in both modes when it offers grow, so the storefront can show
	// what grow would cost; grow itself must be offered, and the ceiling is
	// resolved against the package.
	pkg, _ := doc.Package(req.PackageSKU) // Price above proved it exists
	p.OverageMode = ov.mode
	if pkg.Grow != nil {
		p.OverageRates = pkg.Grow.OverageRates
	}
	if ov.mode == store.OverageModeGrow {
		if pkg.Grow == nil {
			return nil, invalidOrder("the %s package does not offer grow mode", pkg.Name)
		}
		ceiling, err := resolveGrowCeiling(pkg, ov.ceiling)
		if err != nil {
			return nil, err
		}
		p.GrowCeiling = ceiling
		p.SpendLimitMonth = ov.spendLimit
	}

	if req.Topology == topologyActiveHotStandby {
		t, err := drTopologyBaisa(doc, pkg, p.Lines, ov.mode == store.OverageModeGrow)
		if err != nil {
			return nil, err
		}
		p.TopologyBaisa = t
	}
	p.TotalBaisa = p.PlanBaisa + p.TopologyBaisa
	for _, l := range p.Lines {
		p.TotalBaisa += l.AmountBaisa
	}
	if err := stripeTakes(p); err != nil {
		return nil, err
	}
	p.PrepaidBaisa = prepaidBaisa(p)
	return p, nil
}

// stripeThreeDecimal are the currencies Stripe takes only in multiples of
// 10 minor units: the last of the three decimals must be 0. Source to be
// confirmed in the validation phase: Stripe's page "Supported currencies"
// (https://docs.stripe.com/currencies), as served to the build host on
// 2026-12-10, has no section on three-decimal currencies.
var stripeThreeDecimal = map[string]bool{"BHD": true, "JOD": true, "KWD": true, "OMR": true, "TND": true}

// stripeTakes refuses at the quote a total Stripe cannot charge (4.495
// OMR), before any customer row, promo or payment.
func stripeTakes(p *pricedOrder) error {
	if !stripeThreeDecimal[strings.ToUpper(p.Currency)] || stripeUnitAmount(p.TotalBaisa, p.Decimals)%10 == 0 {
		return nil
	}
	return packages.Refused(p.PackageSKU, "", fmt.Sprintf(
		"the order total %s %s cannot be charged: Stripe takes %s only in multiples of 10 minor units (the last of the three decimals must be 0)",
		packages.FormatMinor(p.TotalBaisa, packages.StorageDecimals), p.Currency, p.Currency))
}

// drTopologyBaisa is what active-passive adds on package pkg, read from its
// dr_topology cell: 0 when the package's own level is active-passive, or on a
// grow_only cell in grow mode (the standby is billed as overage); else the
// price of the next-level add-on when that level is active-passive, in capped
// mode too (0 when the order carries it already); otherwise refused.
func drTopologyBaisa(doc *packages.Document, pkg packages.Package, lines []store.OrderLine, grow bool) (int64, error) {
	dr, known := doc.DRTopology(pkg.SKU)
	switch {
	case !known:
		return 0, packages.Refused(pkg.SKU, "", fmt.Sprintf("the offer does not say whether package %q (%s) carries the active-passive topology", pkg.SKU, pkg.Name))
	case dr.Label == packages.DRActivePassive:
		return 0, nil
	case dr.NextLabel != packages.DRActivePassive:
		above := "no DR level above it"
		if dr.NextLabel != "" {
			above = fmt.Sprintf("%q above it", dr.NextLabel)
		}
		return 0, packages.Refused(pkg.SKU, "", fmt.Sprintf("the active-passive topology is not the next DR level of package %q (%s); the offer sells %s", pkg.SKU, pkg.Name, above))
	case dr.GrowOnly && grow:
		return 0, nil
	case dr.Next != nil && dr.Next.HasPrice:
		for _, l := range lines {
			if l.SKU == dr.Next.AddonSKU && !l.Redundant {
				return 0, nil
			}
		}
		if dr.Next.PriceMinor == packages.Unchargeable {
			return 0, packages.Unpriceable(pkg.SKU, dr.Next.AddonSKU, fmt.Sprintf("the next-level add-on %q", dr.Next.AddonSKU))
		}
		return dr.Next.PriceMinor, nil
	case dr.GrowOnly:
		return 0, packages.Refused(pkg.SKU, "", fmt.Sprintf("the active-passive topology is available on package %q (%s) only in grow mode, where the standby's resources are billed as overage; choose grow mode or the package that includes it", pkg.SKU, pkg.Name))
	default:
		return 0, packages.Refused(pkg.SKU, "", fmt.Sprintf("the active-passive topology is not offered on package %q (%s); it is included from the package whose DR topology is active-passive", pkg.SKU, pkg.Name))
	}
}

// prepaidBaisa is the part of a package order BSS bills as the package and
// its add-ons — the plan plus every non-redundant addon.* line — capped at
// the order total. The topology price is not an add-on line, so it is not
// credited there.
func prepaidBaisa(p *pricedOrder) int64 {
	if p == nil || p.PackageSKU == "" {
		return 0
	}
	sum := p.PlanBaisa
	for _, l := range p.Lines {
		if l.Redundant || !packages.IsAddonSKU(l.SKU) {
			continue
		}
		sum += l.AmountBaisa
	}
	if sum > p.TotalBaisa {
		sum = p.TotalBaisa
	}
	if sum < 0 {
		return 0
	}
	return sum
}

// Offer serves billing's copy of the committed offer byte for byte, the
// content hash as ETag and the version in X-Offer-Version: 304 when
// If-None-Match names it, 503 "offer-unavailable" when it cannot be read.
func (h *Handler) Offer(w http.ResponseWriter, r *http.Request) {
	doc, err := h.Packages.Get(r.Context())
	if err != nil {
		slog.Warn("offer: the committed offer cannot be read", "error", err)
		respond.JSON(w, http.StatusServiceUnavailable, map[string]any{"error": "offer-unavailable"})
		return
	}
	etag := `"` + doc.ContentHash + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Offer-Version", strconv.FormatInt(doc.Version, 10))
	w.Header().Set("Cache-Control", "no-cache")
	if etagListed(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(doc.Raw)
}

// etagListed reports whether If-None-Match names etag (weak; "*" matches).
func etagListed(header, etag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimPrefix(strings.TrimSpace(t), "W/")
		if t == "*" || t == etag {
			return true
		}
	}
	return false
}

// launchPaidOrg launches the Organization of a settled order. The order.placed
// event is not sent here: the store writes it into the outbox in the order's
// own transaction. It returns what came of the launch, for recordLaunch.
func (h *Handler) launchPaidOrg(order *store.Order) (launchOutcome, error) {
	// #4956 — settlement gate. launchPaidOrg is the SINGLE point the
	// settlement path (the credit-only checkout) reaches once the order is
	// committed, so this is where a funnel Org that was
	// parked at `pending_payment` (defer_launch) is finally launched. Without
	// this the marketplace funnel would never provision a paid Org, since on a
	// Sovereign the order.placed event is only a no-op observer. No-op for
	// tenants that already launched immediately (non-funnel callers) — the
	// endpoint is idempotent. This is the ONLY caller that can launch a deferred
	// Org (the endpoint 401s externally), so a failed/abandoned checkout — which
	// never reaches this function — leaves the Org un-provisioned.
	//
	// #6242 — the error is deliberately NOT propagated into the checkout
	// response. By this point the money is spent and the order row is
	// committed, so failing the HTTP response would tell the customer their
	// purchase did not happen when it did. The recovery is the settlement-launch
	// reconciler (settlement_launch_reconciler.go), which re-offers this same
	// call from the durable orders table until it lands.
	return h.launchTenant(context.Background(), order)
}

// launchBody is the JSON the settlement launch POSTs to core/services/tenant
// (#6971 item 8): the settled order's purchase, so the Organization launched
// from it carries spec.commerce. Wire names match that service's
// launchRequest, the order.placed payload and the tenant.created payload.
type launchBody struct {
	OrderID     string   `json:"order_id"`
	PackageSKU  string   `json:"package_sku,omitempty"`
	PriceSource string   `json:"price_source,omitempty"`
	Addons      []string `json:"addons,omitempty"`
	// OverageMode is set whenever the order carries a package ("capped" made
	// explicit); omitted for an order row written without one. GrowCeiling and
	// SpendLimitMonth only in grow mode.
	OverageMode     string              `json:"overage_mode,omitempty"`
	GrowCeiling     *events.GrowCeiling `json:"grow_ceiling,omitempty"`
	SpendLimitMonth string              `json:"spend_limit_month,omitempty"`
	// PrepaidAmount is what the checkout collected for the package and its
	// BSS add-on lines, three decimals ("5.990"); only on a package order,
	// omitted when zero. The Organization CR receives it as
	// spec.commerce.prepaidAmount and BSS credits it on the first statement.
	PrepaidAmount string `json:"prepaid_amount,omitempty"`
	// Cart is everything the order bought. The tenant service launches this
	// and not the cart of its own record: the unpaid order may have been taken
	// up again with another cart after this one was priced.
	Cart launchCart `json:"cart"`
	// OrderedAt is when the order was paid: of two orders of one Organization
	// the later one counts.
	OrderedAt *time.Time `json:"ordered_at,omitempty"`
	// Change is the order's change of an Organization that runs, left out on
	// every other order.
	Change json.RawMessage `json:"change,omitempty"`
}

// launchCart is the paid cart. The lists are never null; Addons is the whole
// list of the order, catalog ids and priced SKUs.
type launchCart struct {
	PlanID   string   `json:"plan_id"`
	Apps     []string `json:"apps"`
	Addons   []string `json:"addons"`
	Topology string   `json:"topology"`
}

// orderList reads a JSON list of an order row; never nil.
func orderList(orderID, column string, raw json.RawMessage) []string {
	list := []string{}
	if len(raw) == 0 {
		return list
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		slog.Error("settlementLaunchBody: the order's list is not a JSON string array — launching without it",
			"order_id", orderID, "column", column, "error", err)
		return []string{}
	}
	if list == nil { // the column holds null: nothing was chosen
		return []string{}
	}
	return list
}

// settlementLaunchBody builds the launch body from an order. Addons carries
// the BSS add-on SKUs ONLY (events.BSSAddonSKUs over the order's `addons`
// JSON array) — the other add-on ids the storefront mixes into the same
// list are not a purchase BSS can attach a line to, so they stay off the
// Organization CR; Cart carries the whole list. A malformed `addons` column (never written by this
// service) yields no SKUs rather than a failed launch.
func settlementLaunchBody(order *store.Order) launchBody {
	b := launchBody{
		OrderID:     order.ID,
		PackageSKU:  strings.ToLower(strings.TrimSpace(order.PackageSKU)),
		PriceSource: strings.TrimSpace(order.PriceSource),
		Cart: launchCart{
			PlanID:   order.PlanID,
			Apps:     orderList(order.ID, "apps", order.Apps),
			Addons:   orderList(order.ID, "addons", order.Addons),
			Topology: order.Topology,
		},
		Change: order.Change,
	}
	b.Addons = events.BSSAddonSKUs(b.Cart.Addons)
	if !order.CreatedAt.IsZero() {
		at := order.CreatedAt.UTC()
		b.OrderedAt = &at
	}
	if b.PackageSKU != "" {
		b.OverageMode = events.NormaliseOverageMode(order.OverageMode)
		if b.OverageMode == "" {
			b.OverageMode = store.OverageModeCapped
		}
		b.SpendLimitMonth = strings.TrimSpace(order.SpendLimitMonth)
		prepaid := order.PrepaidBaisa
		if order.AmountBaisa > 0 && prepaid > order.AmountBaisa {
			prepaid = order.AmountBaisa
		}
		b.PrepaidAmount = events.FormatBaisa(prepaid)
		if len(order.GrowCeiling) > 0 {
			var c events.GrowCeiling
			if err := json.Unmarshal(order.GrowCeiling, &c); err != nil {
				slog.Warn("settlementLaunchBody: order grow_ceiling column is not a ceiling object — launching without it",
					"order_id", order.ID, "error", err)
			} else if !c.IsZero() {
				b.GrowCeiling = &c
			}
		}
	}
	return b
}

// launchTenant asks the tenant service to launch a DEFERRED (pending_payment)
// Org once its checkout has settled (#4956). Server-to-server POST to the
// cluster-internal launch endpoint — the same in-cluster tenant URL + path
// family fetchTenantAddress already uses. Idempotent on the tenant side:
// InternalLaunchTenant CAS-transitions only from `pending_payment`, so a repeat
// call on an already-launched Org is a benign 200 no-op.
//
// #6242 — this RETURNS its failure instead of logging it into the void. It used
// to be `func(string)` with every failure path ending in a bare `return`, which
// meant no caller could tell a delivered launch from a lost one, and so nothing
// could retry it. A lost call left a PAID order beside an Organization parked at
// `pending_payment` with no producer that would ever move it again. The error is
// still not fatal to settlement — see launchPaidOrg — but it is now
// observable, which is what the reconciler needs to do its job.
//
// #6971 item 8 — the POST carries the settled order's purchase as its JSON
// body (settlementLaunchBody) so core/services/tenant persists package sku,
// BSS add-on SKUs, price provenance and order id BEFORE it emits
// tenant.created, and the Organization CR minted from that event carries
// spec.commerce.
//
// The answer says what the Organization is now (readLaunchAnswer).
func (h *Handler) launchTenant(ctx context.Context, order *store.Order) (launchOutcome, error) {
	if h.TenantURL == "" || order == nil || order.TenantID == "" {
		return launchNotAsked, nil
	}
	tenantID := order.TenantID
	body, err := json.Marshal(settlementLaunchBody(order))
	if err != nil {
		return launchWaits, fmt.Errorf("marshal launch body for tenant %s: %w", tenantID, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	url := h.TenantURL + "/tenant/internal/tenants/" + tenantID + "/launch"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return launchWaits, fmt.Errorf("build launch request for tenant %s: %w", tenantID, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.callTenant(req)
	if err != nil {
		return launchWaits, fmt.Errorf("tenant launch call for %s failed: %w", tenantID, err)
	}
	defer resp.Body.Close()
	change := ""
	if len(order.Change) > 0 {
		change = order.ID
	}
	outcome, err := readLaunchAnswer(resp, change)
	if err != nil {
		return outcome, fmt.Errorf("tenant launch for %s: %w", tenantID, err)
	}
	return outcome, nil
}

// lookupTenantAppConfigs fetches the tenant's per-app configSchema values
// from the tenant service (TBD-V27 #2042). Returns nil when the lookup
// fails or the tenant has no AppConfigs — the provisioning consumer
// treats nil/empty as "use defaults" so a transient tenant-service blip
// doesn't fail-fast the whole checkout.
//
// Short timeout (2s) so we don't block the checkout HTTP response on
// this best-effort enrichment.
func (h *Handler) lookupTenantAppConfigs(tenantID string) map[string]map[string]any {
	if h.TenantURL == "" || tenantID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		h.TenantURL+"/tenant/internal/tenants/"+tenantID+"/app-configs", nil)
	if err != nil {
		return nil
	}
	resp, err := h.callTenant(req)
	if err != nil {
		slog.Warn("lookupTenantAppConfigs: tenant fetch", "tenant_id", tenantID, "error", err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Warn("lookupTenantAppConfigs: non-200", "tenant_id", tenantID, "status", resp.StatusCode)
		return nil
	}
	var t struct {
		AppConfigs map[string]map[string]any `json:"app_configs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		slog.Warn("lookupTenantAppConfigs: the answer cannot be read, every application starts with its defaults",
			"tenant_id", tenantID, "error", err)
		return nil
	}
	return t.AppConfigs
}

// tenantAddress is what the tenant service says about an Organization's
// address (GET /tenant/internal/tenants/{id}/subdomain).
type tenantAddress struct {
	Subdomain string `json:"subdomain"`
	// Status is the state of the Organization; "" in an answer that is not
	// about one.
	Status string `json:"status"`
	// Refusal is the sentence for the customer when the address of an order
	// that is not paid yet cannot be made as sold; "" when it can.
	Refusal string `json:"address_refusal"`
	// PaymentRefusal is the sentence for the customer when nothing may be
	// paid for this Organization: its order is paid, it is set up, or it was
	// deleted. "" when its order waits for a payment.
	PaymentRefusal string `json:"payment_refusal"`
	// AppsRefusal is the sentence for the customer when the applications that
	// were asked about cannot be sold; "" when they can.
	AppsRefusal string `json:"apps_refusal"`
}

// The words of a second payment. orderAlreadyPaid is also what the tenant
// service answers for a paid order.
const (
	orderAlreadyPaid  = "This order is already paid."
	nothingChargedNow = " Nothing was charged now."
)

// organizationGone is the answer to a payment for an Organization that the
// tenant service does not hold.
const organizationGone = "This Organization does not exist any more. Nothing was charged."

// organizationWithoutAddress is the answer to a payment for an Organization
// that has no address. Asking again changes nothing, so it does not say so.
const organizationWithoutAddress = "This Organization has no address, so it cannot be set up. Choose a name and order again. Nothing was charged."

// errTenantUnknown: the tenant service holds no Organization of that id.
var errTenantUnknown = errors.New("the tenant service does not know this Organization")

// errAppsUnchecked: the catalog does not answer, so the tenant service cannot
// say whether the applications of the order can be sold.
var errAppsUnchecked = errors.New("the applications cannot be checked: the catalog does not answer")

// fetchTenantAddress asks the tenant service for the address, with billing's
// token (callTenant), and whether apps can be sold with it. Short timeout so we
// don't block the checkout's answer.
func (h *Handler) fetchTenantAddress(ctx context.Context, tenantID string, apps []string) (tenantAddress, error) {
	var address tenantAddress
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		h.tenantBase()+"/tenant/internal/tenants/"+url.PathEscape(tenantID)+"/subdomain?"+url.Values{"app": apps}.Encode(), nil)
	if err != nil {
		return address, err
	}
	resp, err := h.callTenant(req)
	if err != nil {
		return address, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return address, json.NewDecoder(resp.Body).Decode(&address)
	case http.StatusNotFound:
		return address, errTenantUnknown
	case http.StatusBadGateway:
		var answer struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&answer)
		if strings.HasPrefix(answer.Error, "The applications ") {
			return address, errAppsUnchecked
		}
		return address, fmt.Errorf("tenant service answered %d %s", resp.StatusCode, answer.Error)
	default:
		return address, fmt.Errorf("tenant service answered %d", resp.StatusCode)
	}
}

// mayBePaid answers the checkout's question before money moves: does the order
// wait for a payment, can the installation make the address it sells, and does
// the catalog hold its applications? It writes the refusal itself and returns
// false when the checkout must stop. Two payments at the same moment both pass
// here; CreditOnlyCheckout lets one of them through.
func (h *Handler) mayBePaid(w http.ResponseWriter, r *http.Request, order *store.Order, besides string, apps []string) bool {
	_, refusal := h.paymentRefusal(r.Context(), order.TenantID, apps)
	if refusal != nil {
		h.refusePayment(w, r, order, besides, refusal)
	}
	return refusal == nil
}

// noPayment is why an order may not be paid.
type noPayment struct {
	status int
	reason string
	// code tells a client what it can rely on, "" when there is only the reason.
	code string
	// deleted: the Organization was deleted, so the customer may have the same
	// purchase in another order.
	deleted bool
}

// refusePayment answers a refusal. For a deleted Organization the customer is
// shown the order he already has, when there is one.
func (h *Handler) refusePayment(w http.ResponseWriter, r *http.Request, order *store.Order, besides string, refusal *noPayment) {
	if refusal.deleted {
		living, err := h.findSamePurchase(r.Context(), order, besides)
		if answerSamePurchase(w, err, living) {
			return
		}
	}
	if refusal.code == "" {
		respond.Error(w, refusal.status, refusal.reason)
		return
	}
	respond.JSON(w, refusal.status, map[string]string{"error": refusal.reason, "code": refusal.code})
}

// orderUnchecked is the code of a 503 to an order that was looked up under its
// key and not placed, because what it asks for could not be checked. A 503
// without it may come from something in front of this service.
const orderUnchecked = "order-unchecked"

const orderNotChecked = "Your order could not be checked just now. Nothing was charged. Please try again in a moment."

// paymentRefusal is why nothing may be paid for this Organization, nil when its
// order may be. "Try again" (503) is only for a tenant service that did not
// answer about the Organization. What it did answer is final and is judged by
// the state first: a deleted Organization, or one whose order is paid, may well
// name no address. An Organization that waits for its payment and has none
// cannot be set up after it is paid. The address is the one the answer is about.
func (h *Handler) paymentRefusal(ctx context.Context, tenantID string, apps []string) (tenantAddress, *noPayment) {
	address, err := h.fetchTenantAddress(ctx, tenantID, apps)
	if err == nil && address == (tenantAddress{}) {
		err = errors.New("the tenant service's answer is not about an Organization")
	}
	switch {
	case errors.Is(err, errTenantUnknown):
		slog.Warn("checkout: refused, there is no such Organization — nothing charged", "tenant_id", tenantID)
		return address, &noPayment{status: http.StatusConflict, reason: organizationGone}
	case errors.Is(err, errAppsUnchecked):
		slog.Error("checkout: applications not checked — nothing charged", "tenant_id", tenantID, "error", err)
		return address, &noPayment{status: http.StatusServiceUnavailable, code: orderUnchecked,
			reason: "The list of applications cannot be read just now, so your order was not placed. Nothing was charged. Please try again in a moment."}
	case err != nil:
		slog.Error("checkout: order not confirmed — nothing charged", "tenant_id", tenantID, "error", err)
		return address, &noPayment{status: http.StatusServiceUnavailable, code: orderUnchecked,
			reason: orderNotChecked}
	case address.PaymentRefusal != "" && address.Status == "pending_payment":
		// The record has waited too long for its payment, or so it seems there:
		// whether the order was paid, only billing knows.
		return address, h.lateRefusal(ctx, tenantID, address.PaymentRefusal)
	case address.PaymentRefusal != "":
		slog.Warn("checkout: refused, nothing to pay for this Organization — nothing charged",
			"tenant_id", tenantID, "reason", address.PaymentRefusal)
		return address, &noPayment{status: http.StatusConflict, reason: address.PaymentRefusal + nothingChargedNow}
	case address.Status == "deleted":
		slog.Warn("checkout: refused, the Organization is deleted — nothing charged", "tenant_id", tenantID)
		return address, &noPayment{status: http.StatusConflict, reason: organizationGone, deleted: true}
	case address.Refusal != "":
		slog.Warn("checkout: refused, the address cannot be made as sold — nothing charged", "tenant_id", tenantID, "reason", address.Refusal)
		return address, &noPayment{status: http.StatusUnprocessableEntity, reason: address.Refusal + " Nothing was charged."}
	case address.Subdomain == "":
		slog.Error("checkout: refused, the Organization has no address — nothing charged", "tenant_id", tenantID, "status", address.Status)
		return address, &noPayment{status: http.StatusUnprocessableEntity, reason: organizationWithoutAddress}
	case address.AppsRefusal != "":
		slog.Warn("checkout: refused, the applications cannot be sold — nothing charged", "tenant_id", tenantID, "reason", address.AppsRefusal)
		return address, &noPayment{status: http.StatusUnprocessableEntity, reason: address.AppsRefusal + nothingChargedNow}
	}
	return address, nil
}

// lateRefusal is why the order of an Organization that still waits for its
// payment cannot be paid any more: it is paid and was not launched yet, or
// reason.
func (h *Handler) lateRefusal(ctx context.Context, tenantID, reason string) *noPayment {
	paid, err := h.Store.HoldsPayment(ctx, tenantID)
	if err != nil {
		slog.Error("checkout: paid order is not read — nothing charged", "tenant_id", tenantID, "error", err)
		return &noPayment{status: http.StatusServiceUnavailable, code: orderUnchecked, reason: orderNotChecked}
	}
	if paid {
		reason = orderAlreadyPaid
	}
	slog.Warn("checkout: refused, the order waits for no payment — nothing charged", "tenant_id", tenantID, "reason", reason)
	return &noPayment{status: http.StatusConflict, reason: reason + nothingChargedNow}
}

// The caller check of the debit port (POST /billing/metering/record). The
// engine presents a projected service-account token as `Authorization:
// Bearer`; the shared tokenreview package asks the Kubernetes API whose it is,
// and the route admits only the account named by the setting WALLET_CALLER.

// WalletAudience is the audience the engine's projected token carries and the
// TokenReview asks for.
const WalletAudience = "billing-wallet"

// DefaultWalletCaller is the account the debit port admits when WALLET_CALLER
// is unset: the engine, bp-chargeback in namespace chargeback.
const DefaultWalletCaller = "system:serviceaccount:chargeback:chargeback"

// ErrTokenRejected is the review's answer to a token the cluster does not
// accept: the caller is unauthenticated (401).
var ErrTokenRejected = tokenreview.ErrTokenRejected

// walletCallerRefusal judges the caller of the debit port (refuseCaller).
func (h *Handler) walletCallerRefusal(r *http.Request) (int, string) {
	return refuseCaller(r, h.WalletReviewer, h.WalletCaller)
}
