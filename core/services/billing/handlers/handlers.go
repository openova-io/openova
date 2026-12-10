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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stripe/stripe-go/v81"
	billingportal "github.com/stripe/stripe-go/v81/billingportal/session"
	checkoutsession "github.com/stripe/stripe-go/v81/checkout/session"
	stripecustomer "github.com/stripe/stripe-go/v81/customer"
	"github.com/stripe/stripe-go/v81/webhook"

	"github.com/openova-io/openova/core/services/billing/packages"
	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/respond"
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
	Store *store.Store
	// Producer is the broker publisher used to emit billing lifecycle
	// events (order.placed, payment events). Type is the BrokerPublisher
	// interface so main.go can wire a MultiPublisher (NATS + Redpanda)
	// per ADR-0001 §6 — see core/services/shared/events/bridge.go.
	// On Sovereigns the NATS leg is the authoritative path; the
	// Redpanda leg is intentionally nil because no Redpanda exists.
	Producer   events.BrokerPublisher
	SuccessURL string
	CancelURL  string
	TenantURL  string // internal URL to tenant service (to dispatch provisioning without broker)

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
	WalletReviewer TokenReviewer
	WalletCaller   string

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
}

// pricing builds the pricing request from the body.
func (req checkoutRequest) pricing(topology string) pricingRequest {
	return pricingRequest{
		PlanID: req.PlanID, PackageSKU: req.PackageSKU, Apps: req.Apps, Addons: req.Addons, Topology: topology,
		OverageMode: req.OverageMode, GrowCeiling: req.GrowCeiling, SpendLimitMonth: req.SpendLimitMonth,
	}
}

type checkoutResponse struct {
	SessionURL    string `json:"session_url,omitempty"`
	OrderID       string `json:"order_id,omitempty"`
	PaidByCredit  bool   `json:"paid_by_credit,omitempty"`
	CreditBalance int    `json:"credit_balance,omitempty"`
	// The priced lines the order row persisted (#6971) — price_source,
	// package_sku, lines, amount_baisa — so the receipt shows what was billed.
	*QuoteResponse
}

// Checkout creates an order and either (a) covers it fully from credit, or
// (b) creates a Stripe checkout session for any remaining amount.
//
// Promo codes are redeemed as credits before charging — they never bypass
// Stripe, they only add credit. If the total is larger than available credit
// and Stripe isn't configured, the request fails with a real error.
func (h *Handler) Checkout(w http.ResponseWriter, r *http.Request) {
	var req checkoutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.PlanID == "" || req.TenantID == "" {
		respond.Error(w, http.StatusBadRequest, "plan_id and tenant_id are required")
		return
	}

	ctx := r.Context()
	userID := middleware.UserIDFromContext(ctx)
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "missing user identity")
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
	priced, err := h.priceOrder(ctx, req.pricing(topology))
	if err != nil {
		status, body := pricingErrorResponse(err)
		slog.Error("checkout: price order", "error", err, "status", status,
			"plan_id", req.PlanID, "package_sku", req.PackageSKU)
		respond.JSON(w, status, body)
		return
	}
	// totalOMR is the whole-OMR view orders.amount_omr keeps (see
	// pricedOrder.WholeOMR for the rounding rule); priced.TotalBaisa is the
	// exact total the order row, the response and the ledger debit carry.
	totalOMR := priced.WholeOMR()
	quote := priced.response(req.PlanID)

	cust, err := h.Store.GetCustomerByUserID(ctx, userID)
	if err != nil {
		slog.Error("checkout: get customer", "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to look up customer")
		return
	}

	claims, _ := middleware.ClaimsFromContext(ctx)
	email, _ := claims["email"].(string)

	if cust == nil {
		cust = &store.Customer{UserID: userID, TenantID: req.TenantID, Email: email}
		if err := h.Store.CreateCustomer(ctx, cust); err != nil {
			slog.Error("checkout: create customer", "error", err)
			respond.Error(w, http.StatusInternalServerError, "failed to create customer")
			return
		}
	}

	// Redeem promo code → credit (if one was provided and valid). Runs only
	// after the total has been computed successfully, so a pricing failure
	// cannot burn a redemption slot (#93).
	//
	// TBD-V9 (#2000): voucher redemption MUST be transactionally tied to
	// order placement. Track `voucherRedeemed` so any downstream failure
	// (credit balance read error, "payment processor not configured" 503,
	// CreateOrder failure, Stripe customer / session creation failure)
	// compensates by calling RollbackPromoCodeRedemption — undoing the
	// times_redeemed bump, the promo_redemptions row, and the credit
	// ledger grant. The voucher counter only stays advanced once the
	// downstream order.placed event is actually dispatched (credit-only
	// settlement) or once the Stripe Checkout Session has been created
	// for the user to complete (Stripe path — webhook handles the rest).
	var voucherRedeemed bool
	rollbackVoucher := func(reason string) {
		if !voucherRedeemed {
			return
		}
		if err := h.Store.RollbackPromoCodeRedemption(ctx, cust.ID, req.PromoCode); err != nil {
			slog.Warn("checkout: voucher rollback failed — manual reconciliation may be needed",
				"customer_id", cust.ID, "code", req.PromoCode, "reason", reason, "error", err)
			return
		}
		slog.Info("checkout: voucher redemption rolled back",
			"customer_id", cust.ID, "code", req.PromoCode, "reason", reason)
	}
	if req.PromoCode != "" {
		credit, redeemErr := h.Store.RedeemPromoCode(ctx, cust.ID, req.PromoCode)
		if redeemErr != nil {
			slog.Info("checkout: promo not redeemed",
				"customer_id", cust.ID, "code", req.PromoCode, "reason", redeemErr.Error())
			// Invalid promo is not fatal — surface as error to user.
			respond.Error(w, http.StatusBadRequest, "invalid promo code: "+redeemErr.Error())
			return
		}
		voucherRedeemed = true
		slog.Info("checkout: promo redeemed",
			"customer_id", cust.ID, "code", req.PromoCode, "credit_omr", credit)
	}

	// Check available credit balance, exactly (micro-OMR).
	balanceMicro, err := h.Store.GetCreditBalanceMicroOMR(ctx, cust.ID)
	if err != nil {
		slog.Error("checkout: credit balance", "error", err)
		rollbackVoucher("get-credit-balance-failed")
		respond.Error(w, http.StatusInternalServerError, "failed to check credit balance")
		return
	}

	appsJSON, _ := json.Marshal(req.Apps)
	addonsJSON, _ := json.Marshal(req.Addons)

	// If credits cover the full order, settle in-place — no Stripe needed.
	//
	// This short-circuit MUST run BEFORE any Stripe-settings probe, since a
	// fully-covered order is exactly the path that has to keep working when
	// the operator has not yet pasted Stripe keys (early-stage Sovereigns
	// commonly run voucher-only for the first weeks). Without the explicit
	// "remaining ≤ 0" guard the handler would fall through to the "Stripe
	// not configured" 503 even though no payment processor is needed.
	//
	// #92 — the order insert, credit spend, and subscription insert are
	// wrapped in a single transaction via CreditOnlyCheckout so we cannot
	// leave the customer with debited credit and no subscription (or
	// vice-versa).
	//
	// #6971 — compared exactly: a BSS-priced order can carry a sub-OMR total
	// (plan M + backup = 10.500); the balance covers it only when the exact
	// balance in micro-OMR is at least total × 1000, and the debit is that
	// exact total, so 11 against 10.500 leaves 0.500. The balance can never
	// go negative here: an order the balance does not cover goes to Stripe.
	totalMicro := priced.TotalBaisa * store.MicroPerBaisa
	if totalMicro <= balanceMicro {
		order := &store.Order{
			CustomerID: cust.ID, TenantID: req.TenantID, PlanID: req.PlanID,
			Apps: appsJSON, Addons: addonsJSON, Topology: topology,
			AmountOMR: totalOMR, AmountBaisa: priced.TotalBaisa, Status: "completed",
			PromoCode:   req.PromoCode,
			PriceSource: priced.PriceSource, OfferVersion: priced.OfferVersion,
			PackageSKU: priced.PackageSKU, AddonLines: priced.linesJSON(),
			OverageMode: priced.OverageMode, GrowCeiling: priced.growCeilingJSON(), SpendLimitMonth: priced.SpendLimitMonth,
			PrepaidBaisa: priced.PrepaidBaisa,
		}
		sub := &store.Subscription{
			CustomerID: cust.ID, TenantID: req.TenantID, PlanID: req.PlanID, Status: "active",
		}
		if err := h.Store.CreditOnlyCheckout(ctx, order, sub); err != nil {
			slog.Error("checkout: credit-only checkout", "error", err)
			rollbackVoucher("credit-only-checkout-failed")
			respond.Error(w, http.StatusInternalServerError, "failed to complete credit-only checkout")
			return
		}
		// Voucher redemption is now "committed" — order is in the DB and
		// the order.placed event is about to fire. No further rollback.
		h.dispatchOrderPlaced(req.TenantID, order)

		slog.Info("checkout: settled from credit (no Stripe)",
			"customer_id", cust.ID, "order_id", order.ID,
			"total_baisa", priced.TotalBaisa, "credit_micro_omr", balanceMicro,
			"promo_code", req.PromoCode)

		// credit_balance is the whole-OMR view of what is left, rounded down.
		respond.OK(w, checkoutResponse{
			OrderID: order.ID, PaidByCredit: true,
			CreditBalance: int(store.FloorDiv(balanceMicro-totalMicro, store.MicroPerOMR)),
			QuoteResponse: quote,
		})
		return
	}
	// The whole-OMR view of the balance, rounded down, for the Stripe
	// metadata and the response below.
	creditBalance := int(store.FloorDiv(balanceMicro, store.MicroPerOMR))

	// Not covered — need Stripe. Load settings.
	settings, err := h.Store.GetSettings(ctx)
	if err != nil {
		slog.Error("checkout: get settings", "error", err)
		rollbackVoucher("get-settings-failed")
		respond.Error(w, http.StatusInternalServerError, "failed to load billing settings")
		return
	}
	if settings.StripeSecretKey == "" {
		// TBD-V9 (#2000): this is the canonical t38 walk failure mode —
		// voucher gets redeemed, total still exceeds credit, Stripe is
		// unconfigured, 503 fires, customer sees no order placed. The
		// rollback below is what makes the redemption transactional with
		// the order rather than a side-effect that survives the failure.
		rollbackVoucher("payment-processor-not-configured")
		respond.Error(w, http.StatusServiceUnavailable,
			"payment processor is not configured yet. Please contact support or use a promo code that covers the full amount.")
		return
	}

	// Pending order for Stripe.
	order := &store.Order{
		CustomerID: cust.ID, TenantID: req.TenantID, PlanID: req.PlanID,
		Apps: appsJSON, Addons: addonsJSON, Topology: topology,
		AmountOMR: totalOMR, AmountBaisa: priced.TotalBaisa, Status: "pending",
		PromoCode:   req.PromoCode,
		PriceSource: priced.PriceSource, OfferVersion: priced.OfferVersion,
		PackageSKU: priced.PackageSKU, AddonLines: priced.linesJSON(),
		OverageMode: priced.OverageMode, GrowCeiling: priced.growCeilingJSON(), SpendLimitMonth: priced.SpendLimitMonth,
		PrepaidBaisa: priced.PrepaidBaisa,
	}
	if err := h.Store.CreateOrder(ctx, order); err != nil {
		slog.Error("checkout: create order", "error", err)
		rollbackVoucher("create-order-failed")
		respond.Error(w, http.StatusInternalServerError, "failed to create order")
		return
	}

	// Stripe customer.
	stripe.Key = settings.StripeSecretKey
	if cust.StripeCustomerID == "" {
		cp := &stripe.CustomerParams{Email: stripe.String(cust.Email)}
		cp.AddMetadata("user_id", userID)
		cp.AddMetadata("tenant_id", req.TenantID)
		sc, err := stripecustomer.New(cp)
		if err != nil {
			slog.Error("checkout: create stripe customer", "error", err)
			rollbackVoucher("stripe-customer-rejected")
			respond.Error(w, http.StatusBadGateway, "payment processor rejected the request: "+err.Error())
			return
		}
		if err := h.Store.UpdateStripeCustomerID(ctx, cust.ID, sc.ID); err != nil {
			slog.Error("checkout: update stripe customer id", "error", err)
		}
		cust.StripeCustomerID = sc.ID
	}

	// The Stripe line carries the price the offer gave this order.
	params := &stripe.CheckoutSessionParams{
		Customer:            stripe.String(cust.StripeCustomerID),
		Mode:                stripe.String(string(stripe.CheckoutSessionModeSubscription)),
		AllowPromotionCodes: stripe.Bool(true),
		LineItems:           []*stripe.CheckoutSessionLineItemParams{priced.stripeLineItem()},
		SuccessURL:          stripe.String(h.SuccessURL + "?order_id=" + order.ID),
		CancelURL:           stripe.String(h.CancelURL + "?order_id=" + order.ID),
	}
	params.AddMetadata("order_id", order.ID)
	params.AddMetadata("tenant_id", req.TenantID)
	params.AddMetadata("credit_applied_omr", fmt.Sprintf("%d", creditBalance))

	sess, err := checkoutsession.New(params)
	if err != nil {
		slog.Error("checkout: create stripe session", "error", err)
		rollbackVoucher("stripe-session-rejected")
		respond.Error(w, http.StatusBadGateway, "payment processor rejected the request: "+err.Error())
		return
	}
	// Voucher redemption is now "committed" in the Stripe sense — the
	// Checkout Session URL is being handed back to the customer. From this
	// point, the redemption persists; if the customer abandons the session
	// or Stripe declines, the credit (already on the ledger from
	// RedeemPromoCode) stays on the customer's account and can be applied
	// to a subsequent order, mirroring how Stripe abandoned-cart credits
	// are conventionally handled.
	_ = h.Store.UpdateOrderStatus(ctx, order.ID, "pending", sess.ID)

	respond.OK(w, checkoutResponse{SessionURL: sess.URL, OrderID: order.ID, CreditBalance: creditBalance, QuoteResponse: quote})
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
// POST /billing/webhook
// ---------------------------------------------------------------------------

// Webhook handles Stripe callbacks. Public (no JWT) — auth via signature.
//
// Error semantics (contract with Stripe):
//   - 200: event was either fresh and processed, or a confirmed duplicate.
//   - 400: malformed body or invalid signature — Stripe will not retry.
//   - 500: transient error (DB failure). Stripe WILL retry, and the
//     idempotency guard (#77) ensures the retry is safe.
//
// The body is read, verified, recorded as processed atomically, and ONLY
// THEN dispatched to the type-specific handler. Each handler returns an
// error; a non-nil error propagates to a 500 so Stripe retries (fixes #80).
func (h *Handler) Webhook(w http.ResponseWriter, r *http.Request) {
	const maxBodyBytes = 65536
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		respond.Error(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	settings, err := h.Store.GetSettings(r.Context())
	if err != nil || settings.StripeWebhookSecret == "" {
		slog.Warn("webhook: secret not configured", "err", err)
		respond.Error(w, http.StatusServiceUnavailable, "webhook not configured")
		return
	}

	sig := r.Header.Get("Stripe-Signature")
	// IgnoreAPIVersionMismatch: Stripe webhook endpoints are pinned to whatever
	// API version was active when they were created in the Stripe dashboard.
	// We don't use any API-version-specific fields in the handlers below
	// (only id, type, customer, amount_paid, currency, metadata), so the
	// version mismatch warning the SDK emits by default is noise that would
	// flip genuine deliveries to 400. Signature + timestamp tolerance still
	// enforced.
	event, err := webhook.ConstructEventWithOptions(body, sig, settings.StripeWebhookSecret,
		webhook.ConstructEventOptions{IgnoreAPIVersionMismatch: true})
	if err != nil {
		slog.Warn("webhook: invalid signature", "error", err)
		respond.Error(w, http.StatusBadRequest, "invalid webhook signature")
		return
	}

	ctx := r.Context()

	// Idempotency (#77): record the event atomically. If the insert conflicts
	// (duplicate delivery), return 200 without re-running side effects.
	fresh, err := h.Store.MarkWebhookEventProcessed(ctx, event.ID, string(event.Type))
	if err != nil {
		slog.Error("webhook: idempotency record failed",
			"event_id", event.ID, "event_type", event.Type, "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to record event")
		return
	}
	if !fresh {
		slog.Info("webhook: duplicate event ignored",
			"event_id", event.ID, "event_type", event.Type)
		w.WriteHeader(http.StatusOK)
		return
	}

	var handlerErr error
	switch event.Type {
	case "checkout.session.completed":
		handlerErr = h.handleCheckoutCompleted(ctx, event)
	case "invoice.paid":
		handlerErr = h.handleInvoicePaid(ctx, event)
	case "customer.subscription.updated":
		handlerErr = h.handleSubscriptionUpdated(ctx, event)
	case "customer.subscription.deleted":
		handlerErr = h.handleSubscriptionDeleted(ctx, event)
	default:
		slog.Debug("webhook: unhandled event type", "type", event.Type)
	}

	if handlerErr != nil {
		// The event row was inserted before the handler ran. Remove it so
		// Stripe's retry hits the handler cleanly instead of short-circuiting
		// as a "duplicate".
		if delErr := h.Store.DeleteWebhookEvent(ctx, event.ID); delErr != nil {
			slog.Error("webhook: failed to clear event after handler error",
				"event_id", event.ID, "original_error", handlerErr, "delete_error", delErr)
		}
		slog.Error("webhook: handler failed",
			"event_id", event.ID, "event_type", event.Type, "error", handlerErr)
		respond.Error(w, http.StatusInternalServerError, "webhook handler failed")
		return
	}

	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleCheckoutCompleted(ctx context.Context, event stripe.Event) error {
	var sess stripe.CheckoutSession
	if err := json.Unmarshal(event.Data.Raw, &sess); err != nil {
		slog.Error("webhook: unmarshal checkout session", "event_id", event.ID, "error", err)
		// Malformed event body is not retryable; swallow so Stripe sees 200.
		return nil
	}
	orderID := sess.Metadata["order_id"]
	tenantID := sess.Metadata["tenant_id"]

	if orderID != "" {
		if err := h.Store.UpdateOrderStatus(ctx, orderID, "completed", sess.ID); err != nil {
			slog.Error("webhook: update order status",
				"event_id", event.ID, "order_id", orderID, "error", err)
			return err
		}
	}

	var stripeCustID string
	if sess.Customer != nil {
		stripeCustID = sess.Customer.ID
	}
	if stripeCustID == "" {
		return nil
	}
	cust, err := h.Store.GetCustomerByStripeID(ctx, stripeCustID)
	if err != nil {
		slog.Error("webhook: get customer by stripe id",
			"event_id", event.ID, "stripe_customer_id", stripeCustID, "error", err)
		return err
	}
	if cust == nil {
		slog.Error("webhook: customer not found",
			"event_id", event.ID, "stripe_customer_id", stripeCustID)
		return nil
	}

	var subID string
	if sess.Subscription != nil {
		subID = sess.Subscription.ID
	}
	sub := &store.Subscription{
		CustomerID: cust.ID, TenantID: tenantID,
		StripeSubscriptionID: subID, Status: "active",
	}
	if err := h.Store.CreateSubscription(ctx, sub); err != nil {
		slog.Error("webhook: create subscription",
			"event_id", event.ID, "customer_id", cust.ID, "error", err)
		return err
	}

	if orderID != "" {
		order, err := h.Store.GetOrder(ctx, orderID)
		if err != nil {
			slog.Error("webhook: get order for dispatch",
				"event_id", event.ID, "order_id", orderID, "error", err)
			return err
		}
		if order != nil {
			h.dispatchOrderPlaced(tenantID, order)
		}
	}
	return nil
}

func (h *Handler) handleInvoicePaid(ctx context.Context, event stripe.Event) error {
	var inv stripe.Invoice
	if err := json.Unmarshal(event.Data.Raw, &inv); err != nil {
		slog.Error("webhook: unmarshal invoice", "event_id", event.ID, "error", err)
		return nil
	}
	var cid string
	if inv.Customer != nil {
		cid = inv.Customer.ID
	}
	if cid == "" {
		return nil
	}
	cust, err := h.Store.GetCustomerByStripeID(ctx, cid)
	if err != nil {
		slog.Error("webhook: get customer for invoice",
			"event_id", event.ID, "stripe_customer_id", cid, "error", err)
		return err
	}
	if cust == nil {
		slog.Error("webhook: invoice customer not found",
			"event_id", event.ID, "stripe_customer_id", cid)
		return nil
	}

	// Currency sanity check. Stripe emits the currency as a lower-case ISO
	// code. We only support OMR today; anything else is a config/pricing bug
	// and the amount should NOT be trusted as a baisa value.
	currency := strings.ToLower(string(inv.Currency))
	if currency != "" && currency != "omr" {
		slog.Error("webhook: unexpected invoice currency — refusing to store",
			"event_id", event.ID, "stripe_invoice_id", inv.ID, "currency", currency)
		// Not retryable — it will always be the wrong currency.
		return nil
	}

	// #78 fix: Stripe returns AmountPaid in the smallest currency unit
	// (baisa, 1/1000 OMR). Store baisa as authoritative and derive the
	// whole-OMR view for legacy consumers.
	baisa := inv.AmountPaid
	if err := h.Store.CreateInvoice(ctx, &store.Invoice{
		CustomerID: cust.ID, TenantID: cust.TenantID,
		StripeInvoiceID: inv.ID,
		AmountBaisa:     baisa,
		AmountOMR:       int(baisa / 1000),
		Currency:        "omr",
		Status:          "paid",
		PeriodStart:     time.Unix(inv.PeriodStart, 0),
		PeriodEnd:       time.Unix(inv.PeriodEnd, 0),
		PDFURL:          inv.InvoicePDF,
	}); err != nil {
		slog.Error("webhook: create invoice",
			"event_id", event.ID, "stripe_invoice_id", inv.ID, "error", err)
		return err
	}
	return nil
}

func (h *Handler) handleSubscriptionUpdated(ctx context.Context, event stripe.Event) error {
	var sub stripe.Subscription
	if err := json.Unmarshal(event.Data.Raw, &sub); err != nil {
		slog.Error("webhook: unmarshal subscription (updated)", "event_id", event.ID, "error", err)
		return nil
	}
	var cid string
	if sub.Customer != nil {
		cid = sub.Customer.ID
	}
	if cid == "" {
		return nil
	}
	cust, err := h.Store.GetCustomerByStripeID(ctx, cid)
	if err != nil {
		slog.Error("webhook: get customer for sub-updated",
			"event_id", event.ID, "stripe_customer_id", cid, "error", err)
		return err
	}
	if cust == nil {
		return nil
	}
	existing, err := h.Store.GetSubscriptionByTenant(ctx, cust.TenantID)
	if err != nil {
		slog.Error("webhook: get existing sub", "event_id", event.ID, "error", err)
		return err
	}
	if existing == nil {
		return nil
	}
	fields := map[string]any{
		"status":                 string(sub.Status),
		"stripe_subscription_id": sub.ID,
		"current_period_start":   time.Unix(sub.CurrentPeriodStart, 0),
		"current_period_end":     time.Unix(sub.CurrentPeriodEnd, 0),
	}
	if len(sub.Items.Data) > 0 {
		fields["plan_id"] = sub.Items.Data[0].Price.ID
	}
	if err := h.Store.UpdateSubscription(ctx, existing.ID, fields); err != nil {
		slog.Error("webhook: update subscription",
			"event_id", event.ID, "subscription_id", existing.ID, "error", err)
		return err
	}
	return nil
}

func (h *Handler) handleSubscriptionDeleted(ctx context.Context, event stripe.Event) error {
	var sub stripe.Subscription
	if err := json.Unmarshal(event.Data.Raw, &sub); err != nil {
		slog.Error("webhook: unmarshal subscription (deleted)", "event_id", event.ID, "error", err)
		return nil
	}
	var cid string
	if sub.Customer != nil {
		cid = sub.Customer.ID
	}
	if cid == "" {
		return nil
	}
	cust, err := h.Store.GetCustomerByStripeID(ctx, cid)
	if err != nil {
		slog.Error("webhook: get customer for sub-deleted",
			"event_id", event.ID, "stripe_customer_id", cid, "error", err)
		return err
	}
	if cust == nil {
		return nil
	}
	existing, err := h.Store.GetSubscriptionByTenant(ctx, cust.TenantID)
	if err != nil {
		slog.Error("webhook: get existing sub (deleted)", "event_id", event.ID, "error", err)
		return err
	}
	if existing == nil {
		return nil
	}
	if err := h.Store.UpdateSubscription(ctx, existing.ID, map[string]any{"status": "canceled"}); err != nil {
		slog.Error("webhook: cancel subscription",
			"event_id", event.ID, "subscription_id", existing.ID, "error", err)
		return err
	}
	return nil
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
			"entries":      []any{},
		})
		return
	}
	bal, err := h.Store.GetCreditBalanceMicroOMR(ctx, cust.ID)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get balance")
		return
	}
	entries, err := h.Store.ListCreditEntries(ctx, cust.ID, 20)
	if err != nil {
		slog.Warn("list credit entries failed", "error", err)
		entries = nil
	}
	// #85 — emit per-entry amount_baisa alongside the legacy amount_omr so UI
	// clients can normalize to the canonical unit. A row's value is its whole
	// units plus its exact micro-OMR amount (a checkout debit carries only the
	// latter); both views are that value rounded down.
	type legacyEntry struct {
		ID          string    `json:"id"`
		AmountOMR   int64     `json:"amount_omr"`
		AmountBaisa int64     `json:"amount_baisa"`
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
		"entries":      view,
	})
}

// ---------------------------------------------------------------------------
// GET /billing/subscription/{tenantId}
// GET /billing/invoices/{tenantId}
// POST /billing/portal/{tenantId}
// ---------------------------------------------------------------------------

func (h *Handler) GetSubscription(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("tenantId")
	sub, err := h.Store.GetSubscriptionByTenant(r.Context(), tenantID)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get subscription")
		return
	}
	if sub == nil {
		respond.Error(w, http.StatusNotFound, "no subscription found")
		return
	}
	respond.OK(w, sub)
}

func (h *Handler) ListInvoices(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("tenantId")
	invoices, err := h.Store.ListInvoicesByTenant(r.Context(), tenantID)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to list invoices")
		return
	}
	respond.OK(w, invoices)
}

func (h *Handler) CreatePortalSession(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("tenantId")
	ctx := r.Context()
	sub, err := h.Store.GetSubscriptionByTenant(ctx, tenantID)
	if err != nil || sub == nil {
		respond.Error(w, http.StatusNotFound, "no subscription found")
		return
	}
	cust, err := h.Store.GetCustomerByUserID(ctx, middleware.UserIDFromContext(ctx))
	if err != nil || cust == nil || cust.StripeCustomerID == "" {
		respond.Error(w, http.StatusNotFound, "customer not found")
		return
	}
	settings, err := h.Store.GetSettings(ctx)
	if err != nil || settings.StripeSecretKey == "" {
		respond.Error(w, http.StatusServiceUnavailable, "payment processor not configured")
		return
	}
	stripe.Key = settings.StripeSecretKey
	sess, err := billingportal.New(&stripe.BillingPortalSessionParams{
		Customer:  stripe.String(cust.StripeCustomerID),
		ReturnURL: stripe.String(h.SuccessURL),
	})
	if err != nil {
		respond.Error(w, http.StatusBadGateway, "failed to create portal session")
		return
	}
	respond.OK(w, map[string]string{"portal_url": sess.URL})
}

// ---------------------------------------------------------------------------
// Admin — Settings
// ---------------------------------------------------------------------------

// GetAdminSettings returns Stripe key config.  Secret values are masked except
// for the last 4 characters so the admin can verify a key is present.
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
		"stripe_secret_key_configured":     s.StripeSecretKey != "",
		"stripe_webhook_secret_configured": s.StripeWebhookSecret != "",
		"stripe_secret_key_last4":          last4(s.StripeSecretKey),
		"stripe_webhook_secret_last4":      last4(s.StripeWebhookSecret),
		"stripe_public_key":                s.StripePublicKey,
		"updated_at":                       s.UpdatedAt,
	})
}

// UpdateAdminSettings accepts new Stripe keys. Empty string = clear.
func (h *Handler) UpdateAdminSettings(w http.ResponseWriter, r *http.Request) {
	if err := requireAdmin(r); err != nil {
		respond.Error(w, http.StatusForbidden, err.Error())
		return
	}
	var in store.Settings
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := h.Store.UpdateSettings(r.Context(), &in); err != nil {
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
	if err := h.Store.DeletePromoCode(r.Context(), code); err != nil {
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

func last4(s string) string {
	if len(s) <= 4 {
		return ""
	}
	return s[len(s)-4:]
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

// stripeLineItem is the order as one monthly Stripe line, priced inline at
// the order's own total: Stripe charges the number the offer gave.
func (p *pricedOrder) stripeLineItem() *stripe.CheckoutSessionLineItemParams {
	name := p.PackageName
	if name == "" {
		name = p.PackageSKU
	}
	return &stripe.CheckoutSessionLineItemParams{
		Quantity: stripe.Int64(1),
		PriceData: &stripe.CheckoutSessionLineItemPriceDataParams{
			Currency:    stripe.String(strings.ToLower(p.Currency)),
			UnitAmount:  stripe.Int64(stripeUnitAmount(p.TotalBaisa, p.Decimals)),
			Recurring:   &stripe.CheckoutSessionLineItemPriceDataRecurringParams{Interval: stripe.String("month")},
			ProductData: &stripe.CheckoutSessionLineItemPriceDataProductDataParams{Name: stripe.String(name)},
		},
	}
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
	// Apps are free for now (an app record has no price field).
	_ = req.Apps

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

// dispatchOrderPlaced publishes the order.placed event. Best-effort: the
// caller doesn't depend on delivery, since the marketplace frontend also
// triggers /provisioning/start directly for paid-by-credit flows.
//
// Enriches the payload with the tenant's subdomain (looked up from the
// tenant service) because store.Order doesn't carry it and provisioning's
// orderPlacedData has a `subdomain` field. Without this enrichment the
// field arrives empty and the manifest generator produces paths like
// `clusters/.../tenants//namespace.yaml` that GitHub rejects with HTTP 422
// "tree.path contains a malformed path component". Issue #105.
func (h *Handler) dispatchOrderPlaced(tenantID string, order *store.Order) {
	if h.Producer == nil {
		return
	}
	subdomain := h.lookupTenantSubdomain(tenantID)
	// TBD-V27 (#2042): pull the tenant's per-app configSchema values
	// (Tenant.AppConfigs, persisted by PR #2043) and attach to the
	// order.placed event so provisioning can thread them into the
	// rendered manifests (replicas / disk_gb / backups_enabled for the
	// canonical Postgres-backed backing service). Empty map when the
	// cart predates V18-D or no in-cart app shipped a configSchema —
	// the consumer treats absence as "use defaults" without erroring.
	appConfigs := h.lookupTenantAppConfigs(tenantID)
	payload := map[string]any{
		"id":           order.ID,
		"customer_id":  order.CustomerID,
		"tenant_id":    order.TenantID,
		"plan_id":      order.PlanID,
		"apps":         order.Apps,
		"addons":       order.Addons,
		"topology":     order.Topology,
		"amount_omr":   order.AmountOMR,
		"amount_baisa": order.AmountBaisa,
		"status":       order.Status,
		"subdomain":    subdomain,
		"app_configs":  appConfigs,
		// #6971 — price provenance, so a downstream BSS hand-over can match
		// the order's lines against the offer version it was priced from.
		"price_source":  order.PriceSource,
		"offer_version": order.OfferVersion,
		"package_sku":   order.PackageSKU,
		"addon_lines":   order.AddonLines,
		// Overage (founder model 2026-10-10): the mode, the resolved grow
		// ceiling (null when capped) and the spend limit ("" when unset).
		"overage_mode":      order.OverageMode,
		"grow_ceiling":      order.GrowCeiling,
		"spend_limit_month": order.SpendLimitMonth,
		// What the checkout collected for the package and its BSS add-ons,
		// "" when nothing (#6971) — credited on the first BSS statement.
		"prepaid_amount": events.FormatBaisa(order.PrepaidBaisa),
	}
	evt, err := events.NewEvent("order.placed", "billing", tenantID, payload)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := h.Producer.Publish(ctx, "org.order.events", evt); err != nil {
		slog.Warn("dispatch order.placed", "error", err)
	}

	// #4956 — settlement gate. dispatchOrderPlaced is the SINGLE point both
	// settlement paths (credit-only checkout AND the Stripe checkout.session
	// .completed webhook) converge on, so this is where a funnel Org that was
	// parked at `pending_payment` (defer_launch) is finally launched. Without
	// this the marketplace funnel would never provision a paid Org, since on a
	// Sovereign the order.placed event above is only a no-op observer. No-op for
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
	if err := h.launchTenant(context.Background(), order); err != nil {
		slog.Error("dispatchOrderPlaced: settlement launch did not land — the reconciler will retry it (#6242)",
			"tenant_id", tenantID, "order_id", order.ID, "error", err)
	}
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
}

// settlementLaunchBody builds the launch body from an order. Addons carries
// the BSS add-on SKUs ONLY (events.BSSAddonSKUs over the order's `addons`
// JSON array) — the other add-on ids the storefront mixes into the same
// list are not a purchase BSS can attach a line to, so they stay off the
// Organization CR. A malformed `addons` column (never written by this
// service) yields no SKUs rather than a failed launch.
func settlementLaunchBody(order *store.Order) launchBody {
	b := launchBody{
		OrderID:     order.ID,
		PackageSKU:  strings.ToLower(strings.TrimSpace(order.PackageSKU)),
		PriceSource: strings.TrimSpace(order.PriceSource),
	}
	if len(order.Addons) > 0 {
		var cart []string
		if err := json.Unmarshal(order.Addons, &cart); err != nil {
			slog.Warn("settlementLaunchBody: order addons column is not a JSON string array — launching with no add-on SKUs",
				"order_id", order.ID, "error", err)
		} else {
			b.Addons = events.BSSAddonSKUs(cart)
		}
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
// family lookupTenantSubdomain already uses. Idempotent on the tenant side:
// InternalLaunchTenant CAS-transitions only from `pending_payment`, so a repeat
// call on an already-launched Org is a benign 200 no-op.
//
// #6242 — this RETURNS its failure instead of logging it into the void. It used
// to be `func(string)` with every failure path ending in a bare `return`, which
// meant no caller could tell a delivered launch from a lost one, and so nothing
// could retry it. A lost call left a PAID order beside an Organization parked at
// `pending_payment` with no producer that would ever move it again. The error is
// still not fatal to settlement — see dispatchOrderPlaced — but it is now
// observable, which is what the reconciler needs to do its job.
//
// #6971 item 8 — the POST carries the settled order's purchase as its JSON
// body (settlementLaunchBody) so core/services/tenant persists package sku,
// BSS add-on SKUs, price provenance and order id BEFORE it emits
// tenant.created, and the Organization CR minted from that event carries
// spec.commerce. An older build of that service that does not read the body
// still launches exactly as before (it never decoded one).
func (h *Handler) launchTenant(ctx context.Context, order *store.Order) error {
	if h.TenantURL == "" || order == nil || order.TenantID == "" {
		return nil
	}
	tenantID := order.TenantID
	body, err := json.Marshal(settlementLaunchBody(order))
	if err != nil {
		return fmt.Errorf("marshal launch body for tenant %s: %w", tenantID, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	url := h.TenantURL + "/tenant/internal/tenants/" + tenantID + "/launch"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build launch request for tenant %s: %w", tenantID, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("tenant launch call for %s failed: %w", tenantID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tenant launch for %s returned HTTP %d", tenantID, resp.StatusCode)
	}
	slog.Info("launchTenant: settlement launch dispatched", "tenant_id", tenantID)
	return nil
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
	resp, err := http.DefaultClient.Do(req)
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
		return nil
	}
	return t.AppConfigs
}

// lookupTenantSubdomain fetches the tenant's subdomain from the tenant
// service. Returns "" if the call fails — the provisioning consumer's
// validTenantSlug guard will then refuse the event rather than producing a
// malformed git path. Short timeout so we don't block checkout response.
func (h *Handler) lookupTenantSubdomain(tenantID string) string {
	if h.TenantURL == "" || tenantID == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		h.TenantURL+"/tenant/internal/tenants/"+tenantID+"/subdomain", nil)
	if err != nil {
		return ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("lookupTenantSubdomain: tenant fetch", "tenant_id", tenantID, "error", err)
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Warn("lookupTenantSubdomain: non-200", "tenant_id", tenantID, "status", resp.StatusCode)
		return ""
	}
	var t struct {
		Subdomain string `json:"subdomain"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return ""
	}
	return t.Subdomain
}
