package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

const (
	statusProvisioning = "provisioning"
	statusActive       = "active"
	statusFailed       = "failed"
	statusDeleted      = "deleted"
)

// The words a customer reads when his payment is refused because of the state
// of the order. Billing passes them on as they are.
const (
	paymentRefusedPaid    = "This order is already paid."
	paymentRefusedDeleted = "This Organization was deleted."
	paymentRefusedSetUp   = "This Organization is already set up; there is nothing to pay."
)

// paymentRefusal says why nothing may be paid for this tenant, "" when its
// order waits for a payment.
func paymentRefusal(t *store.Tenant) string {
	switch {
	case t.Status == statusPendingPayment:
		return ""
	case t.Status == statusDeleted:
		return paymentRefusedDeleted
	case t.OrderID != "":
		return paymentRefusedPaid
	default:
		return paymentRefusedSetUp
	}
}

// launchStore is the part of the store a launch needs.
type launchStore interface {
	LaunchTenant(ctx context.Context, id, from, to, run string, c store.Commerce) (*store.Tenant, error)
	LaunchAnnounced(ctx context.Context, id, run string) error
	TakeOverAnnouncement(ctx context.Context, id, launched string, c store.Commerce) (*store.Tenant, error)
	TakeBackLaunch(ctx context.Context, t *store.Tenant, to, reason string) (bool, error)
	EndLaunch(ctx context.Context, id, from, run, to, reason string) (bool, error)
	GiveUpLaunch(ctx context.Context, id, run, reason string, is store.LaunchStatuses) (string, error)
}

// announceTime is how long the announcement of a launch may take; it ends
// before another caller may take it over (store.AnnounceLimit).
const announceTime = 20 * time.Second

// launchFrom launches a tenant that has the status `from`: the status and the
// purchase change in one conditional call, then the events go out for the
// record as that call left it. nil without an error: another call was
// first, or the tenant has another status. An error says "unknown", never "not
// launched": the caller asks again and gets what holds then.
//
// The settledOrder is the rule of the start (settled_order.go).
//
// Every launch after the first has a mark, written onto the record and carried
// by its events: what an earlier launch still sends does not end this one.
func (h *Handler) launchFrom(ctx context.Context, s launchStore, id, from string, order settledOrder) (*store.Tenant, error) {
	if err := order.check(); err != nil {
		return nil, err
	}
	run, back := "", from
	if from != statusPendingPayment {
		run, back = store.NewLaunchRun(time.Now()), statusFailed
	}
	t, err := s.LaunchTenant(ctx, id, from, statusProvisioning, run, order.purchase)
	if err != nil || t == nil {
		return nil, err
	}
	return t, h.announceLaunch(ctx, s, t, back)
}

// announceLaunch sends the events of the launch that is written on the record,
// also when the caller has hung up meanwhile: nobody else knows of it.
//
// When the broker does not take every event, the tenant gets the status
// `back` and the caller an error, so the next attempt (billing's reconciler, or
// the administrator) launches it. Otherwise it would stay at provisioning with
// nobody working on it. A tenant that was at provisioning already gets failed:
// nothing ends the launch that was just given up. When another process has taken
// the announcement over meanwhile, the launch is its own and stays.
//
// When only installs of the cart were not taken (errCartNotSent), the
// Organization is being made already and the launch stays. It is not noted as
// announced either, so the next offer of the order announces all of it again
// (finishLaunch); what arrived the first time is known by its key and number.
func (h *Handler) announceLaunch(ctx context.Context, s launchStore, t *store.Tenant, back string) error {
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), announceTime)
	defer cancel()
	pubErr := h.launchTenantRun(sendCtx, t, t.LaunchRun)

	noteCtx, cancelNote := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelNote()
	if pubErr == nil {
		// Without the note the launch is announced a second time, and its
		// receivers know it by its key.
		if err := s.LaunchAnnounced(noteCtx, t.ID, t.LaunchRun); err != nil {
			slog.Warn("launch: announced, but not noted", "tenant_id", t.ID, "error", err)
		}
		return nil
	}
	if errors.Is(pubErr, errCartNotSent) {
		slog.Error("launch: the Organization is announced, not all its applications are; the next offer of the order sends them",
			"tenant_id", t.ID, "error", pubErr)
		return pubErr
	}
	if _, err := s.TakeBackLaunch(noteCtx, t, back, "the launch could not be announced"); err != nil {
		slog.Error("launch: not announced and not taken back; the next offer of the order announces it",
			"tenant_id", t.ID, "error", err)
	}
	return pubErr
}

// finishLaunch announces a launch that was written and never announced: its
// process ended in between. It announces what the settled order bought, which is
// written onto the record again: the record may have been changed since the launch. nil
// without an error: there is none.
func (h *Handler) finishLaunch(ctx context.Context, s launchStore, id string, order settledOrder) (*store.Tenant, error) {
	if err := order.check(); err != nil {
		return nil, err
	}
	t, err := s.TakeOverAnnouncement(ctx, id, statusProvisioning, order.again().purchase)
	if err != nil || t == nil {
		return nil, err
	}
	back := statusFailed
	if t.LaunchRun == "" || t.LaunchGivenUp {
		back = statusPendingPayment
	}
	return t, h.announceLaunch(ctx, s, t, back)
}

// launchTenantRun fires the provisioning triggers for a tenant: the
// `tenant.created` event (→ provisioning mints the Organization CR → the
// org-controller renders the boundary ns + vCluster + network policies) and the
// funnel cart-install (→ the customer's purchased Applications land in the
// per-Org gitops tree).
//
// #4956 — this is the SINGLE place an Organization is provisioned from, and
// only announceLaunch calls it, for a launch that a settled order wrote onto
// the record. owner_email is read off the persisted tenant: the settlement runs
// server-to-server with no user context.
//
// run is the mark of this launch; "" is the first one. Provisioning installs a
// cart application once per key, so a launch
// that is repeated after a failure needs keys of its own. And its
// tenant.created carries the mark and the applications: provisioning starts
// the workflow that says when the Organization is ready from it. The first
// launch has that workflow from billing's order.placed, which is not sent
// again because it also mails the receipt.
//
// An error means that not everything went out. The launch is announced again as a
// whole then; what did go out is known by its order and its keys. The error is
// errCartNotSent when tenant.created went out and an install of the cart did
// not: the Organization is being made.
func (h *Handler) launchTenantRun(ctx context.Context, t *store.Tenant, run string) error {
	if t == nil {
		return nil
	}
	// #3687 (fold #3690/#3673): emit the ONE canonical
	// events.TenantCreatedPayload — the same struct the provisioning consumer
	// decodes into and the bootstrap-API funnel maps onto. Tier / BillingMode
	// stay empty here (the Organization-pool wizard default); the consumer
	// applies the canonical defaults (tier→"org", billing→"real").
	//
	// #4176/#4179: ParentDomain is carried through so the provisioning consumer
	// can create the per-Org `console.<slug>.<parent_domain>` record + HTTPRoute.
	//
	// #6971 item 8: the purchase rides along — package sku, the BSS add-on
	// SKUs (events.BSSAddonSKUs filters the catalog ids out of the cart's one
	// list), price provenance and the order id — so the provisioning consumer
	// stamps spec.commerce on the Organization CR. All read off the PERSISTED
	// store.Tenant record: on the deferred path LaunchTenant wrote the paid
	// order into it. Legacy records carry none → `omitempty` keeps the wire
	// bytes identical to before.
	payload := events.NewTenantCreatedPayload(
		t.ID, t.Slug, t.Name, t.OwnerID, t.OwnerEmail,
		t.PlanID, "", "", t.ParentDomain).
		WithCommerce(events.TenantCommerce{
			PackageSKU:  t.PackageSKU,
			Addons:      t.AddOns,
			PriceSource: t.PriceSource,
			OrderID:     t.OrderID,
			// Overage (founder model 2026-10-10) — same rule: legacy records
			// carry none, so the wire bytes stay as before.
			OverageMode:     t.OverageMode,
			GrowCeiling:     t.GrowCeiling,
			SpendLimitMonth: t.SpendLimitMonth,
			PrepaidAmount:   t.PrepaidAmount,
		})
	if run != "" {
		payload.LaunchRun, payload.Apps = run, t.Apps
	}
	payload.AppRequest = t.LaunchAppRequest()
	evt, err := events.NewEvent("tenant.created", "tenant-service", t.ID, payload)
	if err != nil {
		return fmt.Errorf("tenant.created for %s: %w", t.ID, err)
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := h.Producer.Publish(pubCtx, "org.tenant.events", evt); err != nil {
		return fmt.Errorf("publish tenant.created for %s: %w", t.ID, err)
	}

	// Funnel cart-placement (#4360): render each deployable cart app into the
	// per-Org gitops tree. Absent here, the customer's purchased apps never land
	// (the vcluster/apps tree carried only networkpolicy.yaml).
	if err := h.dispatchFunnelCartInstall(ctx, t, run); err != nil {
		return fmt.Errorf("%w for %s: %w", errCartNotSent, t.ID, err)
	}
	return nil
}

// errCartNotSent: the broker took tenant.created and not every install of the cart.
var errCartNotSent = errors.New("not every application of the order was sent")

// InternalLaunchTenant transitions a DEFERRED (pending_payment) Org to
// provisioning and fires its launch — the settlement gate for #4956. It is
// called SERVER-TO-SERVER by the billing service once a checkout settles
// (credit-only OR Stripe webhook), so an Org launches iff its order was
// actually placed.
//
// Security: this lives under `/tenant/internal/*`, to which the gateway
// answers 404 (see main.go's JWT-bypass note), and which admits only billing's
// service-account token (internal_caller.go). So the customer CANNOT
// self-launch to skip payment; only billing (post-settlement) can.
//
// Idempotent: the pending_payment→provisioning transition is a conditional
// store call, so settlement dispatches launch once, also two in the same moment
// (store.LaunchTenant). A tenant already past pending_payment is a benign 200
// no-op, except when its launch was never announced: this offer announces it.
// The downstream tenant.created (409 AlreadyExists) + cart-install
// (idempotency-key) dedups are the defence-in-depth backstop.
//
// The body carries the settled order (launchRequest). Billing is the only
// caller and the order is the source: what is launched is what was paid, also
// when the unpaid order was taken up again with another cart meanwhile. A
// call that names no order, also because its body cannot be read, settles none
// (settled_order.go): 409, nothing is changed, and billing offers the order
// again.
func (h *Handler) InternalLaunchTenant(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		respond.Error(w, http.StatusBadRequest, "tenant id is required")
		return
	}
	launch := decodeLaunchRequest(r.Body, id)

	h.launchPaid(w, r, h.Store, id, launch)
}

// launchPaid launches the paid order, or finishes the launch it has already.
func (h *Handler) launchPaid(w http.ResponseWriter, r *http.Request, s paidStore, id string, launch launchRequest) {
	paid, err := settledBy(launch)
	if err != nil {
		slog.Error("internal launch: the call names no order", "tenant_id", id)
		respond.Error(w, http.StatusConflict, orderNotSettled)
		return
	}
	t, err := h.launchFrom(r.Context(), s, id, statusPendingPayment, paid)
	if err == nil && t == nil {
		t, err = h.finishLaunch(r.Context(), s, id, paid)
	}
	if err != nil {
		slog.Error("internal launch: not launched, billing tries again",
			"tenant_id", id, "order_id", launch.OrderID, "error", err)
		// Billing keeps `announced`: from then on the customer may have used the
		// Organization, and no money goes back by itself.
		respond.JSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":     "the Organization could not be launched, try again",
			"announced": errors.Is(err, errCartNotSent),
		})
		return
	}
	if t != nil {
		slog.Info("internal launch: billing settlement — launching deferred Org (#4956)",
			"tenant_id", id, "slug", t.Slug, "apps", t.Apps,
			"order_id", t.OrderID, "package_sku", t.PackageSKU)
		respond.JSON(w, http.StatusOK, map[string]any{
			"id": id, "launched": true, "status": t.Status,
		})
		return
	}

	t, err = s.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to fetch tenant")
		return
	}
	if t == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}
	// Already launched by a prior settlement — benign.
	slog.Info("internal launch: tenant not in pending_payment — no-op",
		"tenant_id", id, "status", t.Status)
	respond.JSON(w, http.StatusOK, map[string]any{
		"id": id, "launched": false, "status": t.Status,
	})
}

// paidStore is what a settlement needs of the store.
type paidStore interface {
	launchStore
	GetTenant(ctx context.Context, id string) (*store.Tenant, error)
}

// launchRequest is the POST /tenant/internal/tenants/{id}/launch
// body billing sends at settlement (#6971 item 8): the settled order's
// purchase. Wire names match the order.placed event and the tenant.created
// payload so the same fields read the same everywhere.
type launchRequest struct {
	OrderID     string   `json:"order_id"`
	PackageSKU  string   `json:"package_sku"`
	PriceSource string   `json:"price_source"`
	Addons      []string `json:"addons"`
	// Overage — billing sends overage_mode on every package order ("capped"
	// explicit), and grow_ceiling / spend_limit_month in grow mode.
	OverageMode     string              `json:"overage_mode"`
	GrowCeiling     *events.GrowCeiling `json:"grow_ceiling"`
	SpendLimitMonth string              `json:"spend_limit_month"`
	// PrepaidAmount — what the checkout collected for the package and its
	// BSS add-on lines ("5.990"), on a package order; BSS credits it on the
	// Organization's first statement.
	PrepaidAmount string `json:"prepaid_amount"`
	// Cart is everything the order bought. Absent from a billing service of
	// an earlier release.
	Cart *launchCart `json:"cart"`
}

// launchCart is the cart of the paid order. Addons is the whole list: catalog
// ids and priced SKUs.
type launchCart struct {
	PlanID   string   `json:"plan_id"`
	Apps     []string `json:"apps"`
	Addons   []string `json:"addons"`
	Topology string   `json:"topology"`
}

// nonZeroCeiling copies a ceiling that sets at least one dimension; nil else.
func nonZeroCeiling(c *events.GrowCeiling) *events.GrowCeiling {
	if c.IsZero() {
		return nil
	}
	out := *c
	return &out
}

// decodeLaunchRequest reads the launch body. Empty body → zero value.
// Malformed → zero value + a loud log. A zero value names no order.
func decodeLaunchRequest(body io.Reader, tenantID string) launchRequest {
	var req launchRequest
	if body == nil {
		return req
	}
	raw, err := io.ReadAll(io.LimitReader(body, 64<<10))
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return launchRequest{}
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		slog.Warn("internal launch: malformed settlement body — it names no order",
			"tenant_id", tenantID, "error", err)
		return launchRequest{}
	}
	return req
}

// launchCommerce turns the settled order into what LaunchTenant writes. It
// takes every value from the order and reads nothing of the tenant record: a
// value read there can be of another cart than the paid one.
func launchCommerce(req launchRequest) store.Commerce {
	c := store.Commerce{
		PackageSKU:    strings.ToLower(strings.TrimSpace(req.PackageSKU)),
		PriceSource:   strings.TrimSpace(req.PriceSource),
		OrderID:       strings.TrimSpace(req.OrderID),
		PrepaidAmount: strings.TrimSpace(req.PrepaidAmount),
		Addons:        events.BSSAddonSKUs(req.Addons),
	}
	if strings.HasPrefix(c.PackageSKU, catalog.PlanPrefix) {
		c.PlanID = planSlug(c.PackageSKU)
	}
	// Grow carries its ceiling and spend limit; a mode clears whatever an
	// earlier cart left of them, so the record never says capped beside a grow
	// ceiling.
	c.OverageMode = events.NormaliseOverageMode(req.OverageMode)
	c.ClearGrow = c.OverageMode != ""
	if c.OverageMode == events.OverageModeGrow {
		c.GrowCeiling = nonZeroCeiling(req.GrowCeiling)
		c.SpendLimitMonth = strings.TrimSpace(req.SpendLimitMonth)
	}
	if req.Cart == nil {
		return c
	}
	if c.PlanID == "" {
		c.PlanID = planSlug(req.Cart.PlanID)
	}
	addons := append([]string{}, req.Cart.Addons...)
	for _, sku := range c.Addons {
		if !containsSlug(addons, sku) {
			addons = append(addons, sku)
		}
	}
	c.Cart = &store.Cart{
		Apps:     append([]string{}, req.Cart.Apps...),
		AddOns:   addons,
		Topology: strings.TrimSpace(req.Cart.Topology),
	}
	return c
}

// launchedAlready is the purchase for an order whose first launch wrote it onto
// the record. The applications have no price and the owner may have added one
// since, so the record keeps its list; everything that is paid for comes from
// the order again.
func launchedAlready(c store.Commerce) store.Commerce {
	if c.Cart != nil {
		cart := *c.Cart
		cart.Apps = nil
		c.Cart = &cart
	}
	return c
}

// namesAnOrder: the record says that it was bought. Whether that is so, only
// billing knows.
func namesAnOrder(t *store.Tenant) bool { return t.OrderID != "" || t.PrepaidAmount != "" }

// relaunchable: the administrator may launch an Organization again whose
// launch failed or got stuck. The Organization resource is made once, however
// often it is asked for.
func relaunchable(t *store.Tenant) bool {
	return t.Status == statusFailed || t.Status == statusProvisioning
}

// adminRelaunch is the administrator's launch of an Organization that has the
// status `from`, with what its settled order bought.
func (h *Handler) adminRelaunch(w http.ResponseWriter, r *http.Request, s launchStore, id, from string, order settledOrder) {
	ctx, cancel := context.WithTimeout(r.Context(), userWait)
	defer cancel()
	t, err := h.launchFrom(ctx, s, id, from, order)
	if t == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, store.ErrAnotherChange)) {
		stillChanging(w, id, err)
		return
	}
	if err != nil {
		slog.Error("the Organization could not be launched again", "tenant_id", id, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, "the Organization could not be launched again, try again")
		return
	}
	if t == nil {
		respond.Error(w, http.StatusConflict, "the status of the Organization has just changed; read it again")
		return
	}
	slog.Info("the administrator launched the Organization again", "tenant_id", id, "from", from)
	respond.OK(w, t)
}
