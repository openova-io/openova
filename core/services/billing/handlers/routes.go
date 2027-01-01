package handlers

import "net/http"

// Routes returns an http.Handler with all billing endpoints registered.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()

	// Checkout — creates an order the wallet's credit covers in full, or
	// refuses with 402 insufficient-credit and the exact shortfall.
	mux.HandleFunc("POST /billing/checkout", h.Checkout)

	// Purchase — semantic alias for /billing/checkout. The DoD validator
	// + customer-journey "Purchase" button (CheckoutStep.svelte:722) speak
	// the verb "purchase"; the in-cluster service has always named the
	// handler "checkout". Registering an alias here closes TBD-C15 (#1750)
	// without renaming the canonical handler or migrating every existing
	// caller. The handler is identical — same promo-code application, same
	// settlement from credit, same insufficient-credit refusal. See
	// `Checkout` in handlers.go for the full wire contract.
	mux.HandleFunc("POST /billing/purchase", h.Checkout)

	// Quote — prices the same body as /billing/checkout without creating an
	// order (#6971). PUBLIC (no JWT; see main.go publicBillingPaths and the
	// gateway route table): the marketplace /review and /checkout pages
	// render their totals from this answer, before the customer signs in,
	// so the table, the review, the checkout and the receipt show one number.
	mux.HandleFunc("POST /billing/quote", h.Quote)

	// Offer — the committed offer billing prices every order from, exactly
	// as billing read it (ETag = its content hash, X-Offer-Version). PUBLIC:
	// the storefront shows the same prices the quote and the order use.
	mux.HandleFunc("GET /billing/offer", h.Offer)

	// Balance — current user's credit balance.
	mux.HandleFunc("GET /billing/balance", h.GetBalance)

	// The order an Organization has paid: its customer and a superadmin.
	mux.HandleFunc("GET /billing/tenants/{id}/paid-order", h.PaidOrder)
	// What became of its money when the order was paid back: the same two.
	mux.HandleFunc("GET /billing/tenants/{id}/paid-back", h.PaidBackOrder)

	// What the organizations service asks with its own identity.
	internal := http.NewServeMux()
	internal.HandleFunc("GET "+InternalPrefix+"organizations/{id}/paid", h.InternalPaid)
	mux.Handle(InternalPrefix, h.internalOnly(internal))

	// Admin — settings (Stripe keys).
	mux.HandleFunc("GET /billing/admin/settings", h.GetAdminSettings)
	mux.HandleFunc("PUT /billing/admin/settings", h.UpdateAdminSettings)

	// Admin: the erasure of a customer, its report and the keeping time.
	mux.HandleFunc("GET /billing/admin/erasure-settings", h.GetErasureSettings)
	mux.HandleFunc("PUT /billing/admin/erasure-settings", h.PutErasureSettings)
	mux.HandleFunc("POST /billing/admin/erasures", h.RequestErasure)
	mux.HandleFunc("GET /billing/admin/erasures/{id}", h.GetErasure)

	// Admin — promo codes (legacy URL surface; kept for the existing
	// admin UI until it migrates to the /billing/vouchers/... namespace
	// added by #117).
	mux.HandleFunc("GET /billing/admin/promos", h.AdminListPromos)
	mux.HandleFunc("POST /billing/admin/promos", h.AdminUpsertPromo)
	mux.HandleFunc("DELETE /billing/admin/promos/{code}", h.AdminDeletePromo)

	// Vouchers (#117) — the franchise-aligned URL surface. Same store
	// for issue/list/revoke; superadmin OR sovereign-admin per
	// requireVoucherIssuer. `redeem-preview` is the public landing
	// validation endpoint (no auth, see docs/FRANCHISE-MODEL.md §3);
	// the actual redemption happens transactionally inside
	// POST /billing/checkout via the existing `promo_code` field.
	mux.HandleFunc("POST /billing/vouchers/issue", h.IssueVoucher)
	mux.HandleFunc("GET /billing/vouchers/list", h.ListVouchers)
	mux.HandleFunc("POST /billing/vouchers/revoke", h.RevokeVoucherByBody)
	mux.HandleFunc("DELETE /billing/vouchers/revoke/{code}", h.RevokeVoucher)
	mux.HandleFunc("POST /billing/vouchers/redeem-preview", h.RedeemVoucherPreview)

	// Admin — revenue + orders.
	mux.HandleFunc("GET /billing/admin/revenue", h.AdminRevenue)
	mux.HandleFunc("GET /billing/admin/orders", h.AdminOrders)
	mux.HandleFunc("GET /billing/admin/orders/{id}/pay-back", h.LookAtPayBack)
	mux.HandleFunc("POST /billing/admin/orders/{id}/pay-back", h.PayBackOrder)

	// The debit port (BSS-124): the engine debits the wallet of the order
	// that created the Organization; no overdraft; idempotent on
	// metadata.request_id. Auth: the engine's projected ServiceAccount
	// token, judged by a TokenReview (shared/tokenreview); main.go serves this
	// path outside the session JWT check.
	mux.HandleFunc("POST /billing/metering/record", h.RecordMetering)

	return mux
}
