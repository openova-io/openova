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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/core/services/shared/orgpool"
	"github.com/openova-io/openova/core/services/shared/orgslug"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/shared/tokenreview"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// tenantSlugRE mirrors the guard in services/provisioning/handlers/consumer.go
// so bad slugs are rejected at the tenant-service input boundary (CreateOrg)
// rather than only downstream in provisioning. Security-critical: the slug
// becomes a filesystem path component in clusters/.../tenants/<slug>/ so
// anything but [a-z0-9-] opens a path-traversal vector. Issue #105 (extended).
var tenantSlugRE = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)

// planSlug is the form an Organization's plan field is stored in: the slug
// of a plan package of the committed offer, trimmed and lower-cased. A
// caller that sends the package sku ("plan.m") is stored as its slug ("m").
// The install's capacity check refuses a stored value that is not the slug
// of a plan of the offer (409 plan-unknown).
func planSlug(planID string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(planID)), catalog.PlanPrefix)
}

// validTenantSlug returns true iff s is a safe tenant slug that is not
// reserved for the platform.
func validTenantSlug(s string) bool {
	return tenantSlugRE.MatchString(s) && !orgslug.Reserved(s)
}

// slugTakenMessage answers a slug the platform keeps for itself. It is not the
// text of the 409 of a slug another Organization holds: the storefront answers
// that one by trying the next free suffix by itself, and a refusal here is for
// the customer to read.
const slugTakenMessage = "this name is taken: the platform keeps it for itself, please choose another one"

// reservedSlug returns true iff s, whatever its letter case, is a slug the
// platform keeps for itself: a word of orgslug, or the name of this
// Sovereign's own sign-in realm.
func (h *Handler) reservedSlug(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return s != "" && (orgslug.Reserved(s) || s == strings.ToLower(h.SignInRealm))
}

// refuseSlug answers a slug no Organization may take when one is made (an
// update never changes it: errAddressIsSet), and returns true when it answered:
// 422 for a slug the platform keeps for itself or whose zone under
// parentDomain is the Sovereign's or another pool domain's, 400 for a malformed
// one.
func (h *Handler) refuseSlug(w http.ResponseWriter, slug, parentDomain string) bool {
	// A reserved slug names a platform namespace, a role, a realm or a host (orgslug).
	if h.reservedSlug(slug) {
		respond.Error(w, http.StatusUnprocessableEntity, slugTakenMessage)
		return true
	}
	// A domain outside the pool gives "" here and is refused by CreateOrg's own
	// Pool.Resolve.
	chosen, _ := h.Pool.Resolve(parentDomain)
	if msg := orgslug.Refusal(slug, chosen, h.SovereignFQDN, h.Pool...); msg != "" {
		respond.Error(w, http.StatusUnprocessableEntity, "slug is reserved: "+msg)
		return true
	}
	// Slug becomes a DNS subdomain AND a filesystem path component in
	// clusters/.../tenants/<slug>/ — it MUST match a tight regex or we
	// open a path-traversal vector (slug="../etc/passwd" would have the
	// provisioning consumer write outside the tenants directory). Same
	// regex the provisioning-side guard in #105 enforces. Security fix
	// caught by dod-chaos scenario1_apiBoundaries test 1b.
	if !validTenantSlug(slug) {
		respond.Error(w, http.StatusBadRequest,
			"slug must be 3-31 chars, lowercase alphanumeric with hyphens, starting with a letter (e.g. 'acme-co')")
		return true
	}
	return false
}

// Handler holds dependencies for tenant HTTP handlers.
type Handler struct {
	// JWTSecret checks the session token that proves a corrected address
	// (owner_correction.go). Empty: nothing is proven, and no address changes.
	JWTSecret []byte
	Store     records
	// InternalReviewer judges the bearer of the internal routes with a
	// TokenReview (internal_caller.go). A nil reviewer refuses every token.
	InternalReviewer tokenreview.TokenReviewer
	// OlderBillingRuns tells whether a billing Pod of a release without the
	// internal routes' token still exists (older_billing.go). While it does, an
	// internal call that carries no Authorization header at all is admitted.
	// Nil: a token is demanded.
	OlderBillingRuns func(context.Context) (bool, error)
	// Producer is the broker publisher used to emit tenant lifecycle
	// events (tenant.created, tenant.deleted, tenant.app_install_requested,
	// tenant.app_uninstall_requested). Type is the BrokerPublisher
	// interface so main.go can wire a MultiPublisher (NATS + Redpanda)
	// per ADR-0001 §6 — see core/services/shared/events/bridge.go for
	// why the legacy Redpanda-only Producer was insufficient on
	// Sovereigns (no Redpanda exists there).
	Producer events.BrokerPublisher
	// Catalog is optional; when unset the day-2 app install/uninstall
	// endpoints return 501. Provisioning-time creation does not need it
	// because the marketplace already validated capacity at checkout.
	Catalog *catalog.Client
	// Offer reads the committed commerce offer from billing: the plan
	// packages whose shape caps a day-2 install. An Organization's plan
	// field holds the slug of one of them (the sku without "plan.").
	Offer *catalog.Offer
	// ProvisioningURL is the internal base URL for provisioning-service
	// (e.g. http://provisioning.org-services.svc.cluster.local:8084). Tenant calls
	// it directly for day-2 install/uninstall so the pipeline works even
	// when the event bus is unavailable.
	ProvisioningURL string
	// ProvisioningTokenFile is this service's projected token for the internal
	// route of provisioning (applicationsReady). It is read at every call.
	ProvisioningTokenFile string
	// BillingURL is the internal base URL of billing, which alone knows whether
	// an order is paid (paidOrder). Empty: billing inside the cluster.
	BillingURL string
	// BillingTokenFile holds the service-account token this service shows
	// billing when it asks with its own identity (name_payment.go). Empty:
	// DefaultBillingTokenFile.
	BillingTokenFile string

	// Pool is the installation's domain pool: the domains a customer's address
	// can be made in. The storefront offers exactly these (the
	// chart renders both from the same values) and CreateOrg refuses any other.
	Pool orgpool.Pool

	// SignInRealm is the name of this Sovereign's own sign-in realm (env
	// CATALYST_KC_REALM), which no Organization may take. Empty adds nothing to
	// the words of orgslug, which hold the default name.
	SignInRealm string

	// SovereignFQDN is the Sovereign's own name (env SOVEREIGN_FQDN). No new
	// Organization takes a slug whose zone is or holds it (orgslug.Refusal);
	// empty refuses the words of the platform alone.
	SovereignFQDN string
}

// recordChanger is what changeOrganization needs of the Organizations (changing).
type recordChanger interface {
	UpdateTenant(ctx context.Context, id string, edit func(*store.Tenant) error) (*store.Tenant, error)
}

// changeOrganization writes what edit decides on the record as it is at the
// moment of the write. A refusal of edit comes back in refused, for the caller
// to answer. Every other failure is answered here: with missing when there is
// no record, with failed when the store did not say that the change is written.
// nil and a nil refused: the answer is written.
func changeOrganization(w http.ResponseWriter, r *http.Request, s recordChanger, id, missing, failed string,
	edit func(*store.Tenant) error) (written *store.Tenant, refused error) {
	wait, cancel := personWait(r)
	defer cancel()
	written, err := s.UpdateTenant(wait, id, func(t *store.Tenant) error {
		refused = edit(t)
		return refused
	})
	switch {
	case err == nil || refused != nil:
	case errors.Is(err, store.ErrTenantNotFound):
		respond.Error(w, http.StatusNotFound, missing)
	case waitedInVain(wait, err):
		stillChanging(w, id, err)
	default:
		slog.Error("the Organization could not be changed", "tenant_id", id, "error", err)
		storeFailed(w, err, failed)
	}
	return written, refused
}

// membershipReader is the narrow slice of the store memberRole needs.
type membershipReader interface {
	GetMemberRole(ctx context.Context, tenantID, userID string) (string, error)
	GetTenant(ctx context.Context, id string) (*store.Tenant, error)
}

// memberRole returns the user's role in the tenant, or "" where there is none. A
// record whose deletion is ordered gives no role: its member rows stay until the
// deletion is reported, so that a refused deletion leaves the owner his access.
func memberRole(ctx context.Context, s membershipReader, tenantID, userID string) (string, error) {
	role, err := s.GetMemberRole(ctx, tenantID, userID)
	if err != nil || role == "" {
		return "", err
	}
	tenant, err := s.GetTenant(ctx, tenantID)
	if err != nil {
		return "", err
	}
	if tenant != nil && tenant.Status == "deleted" {
		return "", nil
	}
	return role, nil
}

// requireMembership checks that the calling user is a member of the tenant
// and returns the role. Returns empty string and writes an error response if
// the user is not a member.
func (h *Handler) requireMembership(w http.ResponseWriter, r *http.Request, tenantID string) (string, bool) {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "missing user identity")
		return "", false
	}
	role, err := memberRole(r.Context(), h.organizations(), tenantID, userID)
	if err != nil {
		storeFailed(w, err, "failed to check membership")
		return "", false
	}
	if role == "" {
		respond.Error(w, http.StatusForbidden, "not a member of this organization")
		return "", false
	}
	return role, true
}

// requireOwnerOrAdmin checks that the calling user has owner or admin role in the tenant.
func (h *Handler) requireOwnerOrAdmin(w http.ResponseWriter, r *http.Request, tenantID string) (string, bool) {
	role, ok := h.requireMembership(w, r, tenantID)
	if !ok {
		return "", false
	}
	if role != "owner" && role != "admin" {
		respond.Error(w, http.StatusForbidden, "owner or admin role required")
		return "", false
	}
	return role, true
}

// requireOwnerToDelete checks that the calling user is the owner by the stored
// member row, also of a record that already says "deleted", where memberRole
// gives no role: the deletion is written before it is ordered, and an order that
// was lost is sent only by the owner's repeated deletion. The row goes once the
// deletion is reported. For DeleteOrg alone; every other route asks memberRole.
func (h *Handler) requireOwnerToDelete(w http.ResponseWriter, r *http.Request, tenantID string) bool {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "missing user identity")
		return false
	}
	role, err := h.organizations().GetMemberRole(r.Context(), tenantID, userID)
	switch {
	case err != nil:
		storeFailed(w, err, "failed to check membership")
	case role == "":
		respond.Error(w, http.StatusForbidden, "not a member of this organization")
	case role != "owner":
		respond.Error(w, http.StatusForbidden, "owner role required")
	default:
		return true
	}
	return false
}

// requireSuperadmin checks that the request was made by a superadmin.
func requireSuperadmin(r *http.Request) bool {
	return middleware.RoleFromContext(r.Context()) == "superadmin"
}

// callProvisioning POSTs a JSON payload to the provisioning service with the
// caller's own Authorization: provisioning takes the Organization of a day-2
// change from that verified identity, never from the payload (its caller.go).
// Used by day-2 app install/uninstall next to the tenant.app_*_requested event.
// Returns nil on any 2xx; logs and returns an error otherwise. A 5s timeout
// keeps the tenant API responsive if provisioning is slow.
func (h *Handler) callProvisioning(ctx context.Context, path, authorization string, payload any) error {
	if h.ProvisioningURL == "" {
		return fmt.Errorf("provisioning URL not configured")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, h.ProvisioningURL+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("provisioning %s returned %d: %s", path, resp.StatusCode, string(respBody))
	}
	return nil
}

// ---------------------------------------------------------------------------
// Tenant CRUD
// ---------------------------------------------------------------------------

// statusPendingPayment is the state a DEFERRED-launch funnel Org sits in
// between CreateOrg (shell persisted) and billing settlement (which calls the
// internal launch endpoint). No provisioning triggers fire while a tenant is in
// this state, so a checkout that 400s / is abandoned never leaves a provisioned
// Org behind (#4956). The launch endpoint transitions it to "provisioning".
const statusPendingPayment = "pending_payment"

// createOrgRequest is the POST /tenant/orgs body. Named (rather than an
// anonymous struct inside CreateOrg) so the decode contract — in particular
// the #6971 commerce fields being optional — is unit-testable without a
// store. Decoded with encoding/json defaults (no DisallowUnknownFields), so
// a newer storefront talking to an older server is ignored, never 400'd.
type createOrgRequest struct {
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	OrgType  string `json:"org_type"`
	Industry string `json:"industry"`
	// PlanID is the slug of the chosen plan package of the committed offer
	// (the package sku without "plan.", e.g. "m"). It is stored trimmed and
	// lower-cased; empty means no plan (no cap).
	PlanID string   `json:"plan_id"`
	Apps   []string `json:"apps"`
	// AddOns is the cart's ONE add-on list: BSS add-on SKUs
	// ("addon.backup") when the Add-ons step offered the package's optional
	// features (#6971). Kept verbatim on the store.Tenant record.
	AddOns []string `json:"addons"`
	// PackageSKU — #6971 item 8. The BSS package sku ("plan.m") the
	// storefront sends beside `plan_id` (the same plan's slug). Persisted
	// so the Organization CR minted on launch
	// carries spec.commerce.packageSKU. Tolerated empty (legacy deck, older
	// clients) — then no commerce block is minted.
	PackageSKU string `json:"package_sku"`
	// PriceSource + OrderID — order provenance. Normally EMPTY on this
	// request (the storefront creates the Org shell BEFORE checkout) and
	// supplied by billing's settlement launch body, which wins; accepted
	// here so a caller that already holds an order (a replay, a BSS-side
	// create) can stamp them at create time. Tolerated empty.
	PriceSource string `json:"price_source"`
	OrderID     string `json:"order_id"`
	// Overage (founder model 2026-10-10) — the mode the customer chose
	// ("capped" | "grow"), the grow ceiling and the monthly spend limit, like
	// package_sku: kept on the record, and replaced by the settled order's
	// values at launch. Billing validates them; tolerated empty.
	OverageMode     string              `json:"overage_mode"`
	GrowCeiling     *events.GrowCeiling `json:"grow_ceiling"`
	SpendLimitMonth string              `json:"spend_limit_month"`
	// PrepaidAmount — what the checkout collected for the package and its
	// BSS add-ons ("5.990"); like overage_mode, replaced by the settled
	// order's value at launch. Tolerated empty.
	PrepaidAmount string `json:"prepaid_amount"`
	// ParentDomain — the org-pool parent apex the customer chose at
	// the /addons step (e.g. "omani.works"). #4176/#4179: the per-Org
	// console lives at `console.<slug>.<parent_domain>`. On a Sovereign
	// whose marketplace runs on the Sovereign domain (omantel.biz) while
	// Orgs provision on a SEPARATE pool domain (omani.works), this is the
	// ONLY signal that carries the chosen pool apex. A domain outside the
	// installation's pool refuses the order (422). Empty means no choice: the
	// Organization gets the pool's first domain.
	ParentDomain string `json:"parent_domain"`
	// TBD-V18-D follow-up to PR #2038 — per-app configSchema
	// values, keyed by app SLUG. Each inner map is `ConfigField.Key`
	// → field-typed primitive (int / string / bool). Persisted on
	// `store.Tenant.AppConfigs`; round-trips on the `tenant.created`
	// event payload via the *store.Tenant embed (no separate
	// wrapper field needed). The downstream HelmRelease-values
	// binding is gated on TBD-V26 (#2040) Path A/B; this field
	// threads the SHAPE end-to-end so flipping the binding switch
	// works without a second upstream change. Tolerated empty.
	AppConfigs map[string]map[string]any `json:"app_configs"`
}

// CreateOrg stores a new organization for the authenticated user. It starts
// none: a new Organization has no settled order yet, so it waits at
// pending_payment for billing's settlement (settled_order.go), whoever asks and
// whatever the body says. The storefront still sends `defer_launch: true`, which
// was once the caller's own word for that and is read no more.
func (h *Handler) CreateOrg(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "missing user identity")
		return
	}

	var body createOrgRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if body.Slug == "" || body.Name == "" {
		respond.Error(w, http.StatusBadRequest, "slug and name are required")
		return
	}
	if h.refuseSlug(w, body.Slug, body.ParentDomain) {
		return
	}
	if msg := orgname.Check(body.Name); msg != "" {
		respond.Error(w, http.StatusBadRequest, msg)
		return
	}
	// Owner email is derived from the caller's JWT claim and persisted on the
	// tenant so the DEFERRED-launch path (#4956) can emit tenant.created with a
	// non-empty owner_email once billing settles — the launch is triggered
	// server-to-server by billing, long after these request claims are gone.
	claims, _ := middleware.ClaimsFromContext(r.Context())
	ownerEmail, _ := claims["email"].(string)
	if msg := orgname.CheckAddress(ownerEmail); ownerEmail != "" && msg != "" {
		respond.Error(w, http.StatusBadRequest, msg)
		return
	}

	// The address is made as it is sold, or the order is refused here: before
	// the Organization is stored and long before it is paid. A pick outside the
	// pool is never replaced by another domain.
	parentDomain, err := h.Pool.Resolve(body.ParentDomain)
	if err != nil {
		slog.Warn("CreateOrg: refused an address outside the domain pool",
			"slug", body.Slug, "parent_domain", body.ParentDomain, "pool", h.Pool)
		respond.Error(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	if refused := h.readCatalogNames(r.Context(), body.Apps).refuse(body.Apps, nil); refused != nil {
		respond.Error(w, refused.status, refused.message)
		return
	}

	// Check slug uniqueness. The name may be taken by the caller himself: his
	// order that was never paid holds it, and is taken up again.
	named, err := h.organizations().TenantsBySlug(r.Context(), body.Slug)
	if err != nil {
		storeFailed(w, err, "failed to check slug availability")
		return
	}
	parked, ended, refusal := nameOrder{
		userID: userID, parentDomain: parentDomain, offered: h.domainOffered,
	}.judge(named, time.Now())
	if refusal != "" {
		respond.Error(w, http.StatusConflict, refusal)
		return
	}
	// The name may be held by an Organization that has no row here. The caller's
	// own unpaid order launched nothing, so it is asked for too.
	taken, err := h.organizationNameTaken(r.Context(), body.Slug, r.Header.Get("Authorization"))
	if err != nil {
		slog.Error("organization name check failed", "slug", body.Slug, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, nameNotChecked)
		return
	}
	if taken {
		respond.Error(w, http.StatusConflict, slugTaken)
		return
	}
	if !h.endOrders(w, r, ended) {
		return
	}

	tenant := &store.Tenant{
		Slug:         body.Slug,
		Name:         body.Name,
		OrgType:      body.OrgType,
		Industry:     body.Industry,
		OwnerID:      userID,
		OwnerEmail:   ownerEmail,
		PlanID:       planSlug(body.PlanID),
		Apps:         body.Apps,
		AddOns:       body.AddOns,
		AppConfigs:   body.AppConfigs,
		Subdomain:    body.Slug,
		ParentDomain: parentDomain,
		Status:       statusPendingPayment,
		// #6971 item 8 — persisted now so the launch emits them on
		// tenant.created and the Organization CR carries spec.commerce. Empty on legacy callers → no block minted.
		PackageSKU:  strings.ToLower(strings.TrimSpace(body.PackageSKU)),
		PriceSource: strings.TrimSpace(body.PriceSource),
		OrderID:     strings.TrimSpace(body.OrderID),
		// Overage — normalised the same way the order's values are at launch.
		OverageMode:     events.NormaliseOverageMode(body.OverageMode),
		GrowCeiling:     nonZeroCeiling(body.GrowCeiling),
		SpendLimitMonth: strings.TrimSpace(body.SpendLimitMonth),
		PrepaidAmount:   strings.TrimSpace(body.PrepaidAmount),
	}

	if parked != nil {
		tenant.ID, tenant.CreatedAt = parked.ID, parked.CreatedAt
		r, done := oneWait(r)
		defer done()
		won, err := h.organizations().TakeUp(r.Context(), tenant, statusPendingPayment)
		if errors.Is(err, store.ErrStillChanging) || errors.Is(err, store.ErrAnotherChange) ||
			errors.Is(err, context.DeadlineExceeded) {
			stillChanging(w, tenant.ID, err)
			return
		}
		if err != nil {
			slog.Error("CreateOrg: the unpaid order was not taken up", "tenant_id", tenant.ID, "error", err)
			respond.Error(w, http.StatusServiceUnavailable, orderNotSaved)
			return
		}
		if !won {
			respond.Error(w, http.StatusConflict, slugTaken)
			return
		}
		slog.Info("CreateOrg: the owner's unpaid order is taken up again",
			"tenant_id", tenant.ID, "slug", tenant.Slug, "plan_id", tenant.PlanID)
		respond.JSON(w, http.StatusOK, orderView(tenant))
		return
	}

	if err := h.organizations().CreateOwned(r.Context(), tenant); err != nil {
		slog.Error("CreateOrg: the Organization was not created", "slug", tenant.Slug, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, orderNotSaved)
		return
	}
	if err := h.keepsName(r.Context(), tenant); err != nil {
		if errors.Is(err, errNameShared) {
			slog.Info("CreateOrg: refused", "error", err)
			respond.Error(w, http.StatusConflict, slugTaken)
			return
		}
		slog.Error("CreateOrg: whether the name is the order's alone is not known", "error", err)
		respond.Error(w, http.StatusServiceUnavailable, orderNotSaved)
		return
	}

	slog.Info("CreateOrg: the Organization waits for its order to be settled (#4956)",
		"tenant_id", tenant.ID, "slug", tenant.Slug, "apps", tenant.Apps)

	// #4176/#4179: return the server-authoritative customer console host so
	// the marketplace redirects to `console.<slug>.<parent_domain>` (the
	// chosen pool apex) instead of re-deriving it from the marketplace host
	// (which on marketplace.omantel.biz yields the unreachable
	// console.<slug>.omantel.biz). We embed the full Tenant so every existing
	// client field is unchanged and add `console_host` as a sibling. When the
	// caller omitted parent_domain (single-domain Sovereign back-compat),
	// console_host is empty and the client keeps its host-splice fallback.
	respond.JSON(w, http.StatusCreated, orderView(tenant))
}

// dispatchFunnelCartInstall renders the customer's selected cart apps into the
// per-Org gitops tree at signup time (#4360, Refs #4272 #4307 #4322 #4179).
//
// The marketplace funnel (CreateOrg) persists the chosen `Apps` on the Tenant
// and emits `tenant.created`, which mints ONLY the Organization CR — the
// org-controller then renders the boundary namespace + vCluster + network
// policies, but NOT the cart Applications. This helper closes that gap by
// dispatching the SAME day-2 install path InstallApp uses for each deployable
// cart app, so the provisioning service commits the Applications into the
// per-Org `vcluster/apps/` tree (the applyTenantChange → GenerateAllWithPassword
// path Flux reconciles into the Org boundary once it is up). It is the funnel
// analogue of the BSS door's Step-6 cart placement.
//
// A catalog miss or a non-deployable slug is logged loud and skipped: sending it
// again changes nothing. An install that the broker does not take comes back as
// an error, after the others were sent, and the launch is announced again
// (announceLaunch). `sandbox`, the withdrawn product,
// is excluded (no Application template). When the Catalog client is unwired
// (capacity was validated at checkout, the consumer resolves slugs itself) the
// helper still dispatches the raw cart slugs so provisioning can render them.
//
// run marks a repeated launch (launchTenantRun): it makes the keys new.
func (h *Handler) dispatchFunnelCartInstall(ctx context.Context, t *store.Tenant, run string) error {
	if t == nil || len(t.Apps) == 0 {
		return nil
	}
	var notSent error

	// Resolve the catalog so we can (a) filter to deployable apps and (b) map
	// slug↔ID. When the Catalog is unwired we cannot filter, so we fall back to
	// dispatching the raw cart entries (minus sandbox) and let the provisioning
	// consumer resolve + skip non-deployable slugs.
	var bySlug map[string]*catalog.App
	var byID map[string]*catalog.App
	if h.Catalog != nil {
		if apps, err := h.Catalog.ListApps(ctx); err == nil {
			bySlug = make(map[string]*catalog.App, len(apps))
			byID = make(map[string]*catalog.App, len(apps))
			for i := range apps {
				bySlug[apps[i].Slug] = &apps[i]
				byID[apps[i].ID] = &apps[i]
			}
		} else {
			slog.Warn("funnel cart-install: catalog list failed — dispatching raw cart slugs",
				"tenant_id", t.ID, "slug", t.Slug, "error", err)
		}
	}

	for _, entry := range t.Apps {
		// Cart entries may be catalog IDs or slugs depending on the marketplace
		// build. Normalize to (slug, id) via whichever index hits.
		slug, id := entry, ""
		if byID != nil {
			if a, ok := byID[entry]; ok {
				slug, id = a.Slug, a.ID
			} else if a, ok := bySlug[entry]; ok {
				slug, id = a.Slug, a.ID
			}
		}
		// The withdrawn Sandbox product (decision record 0023) has no provisioning
		// Deployment template — never push it through the app-install path.
		if slug == "sandbox" {
			continue
		}
		// Filter to deployable apps when the catalog is available. A catalog entry
		// that is listed-but-not-deployable (e.g. openclaw/stalwart-mail, which
		// need HelmRelease overlays the one-Deployment generator can't emit) is
		// skipped with a loud log rather than dispatched to fail downstream.
		if bySlug != nil {
			a, ok := bySlug[slug]
			if !ok {
				slog.Warn("funnel cart-install: cart app not in catalog — skipping",
					"tenant_id", t.ID, "slug", t.Slug, "app", slug)
				continue
			}
			if !a.Deployable {
				slog.Warn("funnel cart-install: cart app not deployable yet — skipping (day-2 page can retry once the template ships)",
					"tenant_id", t.ID, "slug", t.Slug, "app", slug)
				continue
			}
		}

		// Mirror InstallApp's dispatch shape exactly so the provisioning service
		// dedups + renders identically across the funnel and day-2 doors.
		idempotencyKey := t.ID + ":cart:" + slug
		if run != "" {
			idempotencyKey += ":" + run
		}
		payload := map[string]any{
			"tenant_id":       t.ID,
			"tenant_slug":     t.Slug,
			"plan_id":         t.PlanID,
			"app_slug":        slug,
			"app_id":          id,
			"idempotency_key": idempotencyKey,
			"app_request":     t.LaunchAppRequest(),
			"deploy_ids":      []string{},
			"deploy_slugs":    []string{slug},
			"apps":            t.Apps,
			// #4999: carry the Org's chosen (already-resolved) pool zone so the
			// provisioning apps generator renders app hosts under the SAME zone as
			// the per-Org console (console==apps invariant under the honored TLD).
			"parent_domain": t.ParentDomain,
		}
		// The cart install has no signed-in caller to forward, so it travels by
		// the tenant.app_install_requested event alone (provisioning's HTTP
		// change routes take the Organization from the caller's identity).
		evt, err := events.NewEvent("tenant.app_install_requested", "tenant-service", t.ID, payload)
		if err == nil {
			pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			err = h.Producer.Publish(pubCtx, "org.tenant.events", evt)
			cancel()
		}
		if err != nil {
			slog.Error("funnel cart-install: event publish failed",
				"tenant_id", t.ID, "app", slug, "error", err)
			notSent = errors.Join(notSent, fmt.Errorf("install of %s: %w", slug, err))
			continue
		}
		slog.Info("funnel cart-install: dispatched cart app",
			"tenant_id", t.ID, "slug", t.Slug, "app", slug)
	}
	return notSent
}

// deriveTenantConsoleHost composes the per-Org customer console host:
//
//	console.<slug>.<parent_domain>   (org-pool Sovereign — the funnel)
//
// Returns "" when the parent apex is unknown (legacy / single-domain
// Sovereigns), in which case the marketplace client falls back to splicing
// the slug onto the marketplace host. Mirrors the bootstrap-API
// organization_provisioning.go::deriveConsoleHost contract so both org-create
// doors emit the identical host. #4176/#4179.
func deriveTenantConsoleHost(t *store.Tenant) string {
	if t == nil {
		return ""
	}
	sub := strings.ToLower(strings.TrimSpace(t.Slug))
	parent := strings.ToLower(strings.TrimSpace(t.ParentDomain))
	if sub == "" || parent == "" {
		return ""
	}
	return "console." + sub + "." + parent
}

// containsSlug returns true iff slug appears in slugs.
func containsSlug(slugs []string, slug string) bool {
	for _, s := range slugs {
		if s == slug {
			return true
		}
	}
	return false
}

// ListOrgs returns all organizations where the authenticated user is a member.
func (h *Handler) ListOrgs(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "missing user identity")
		return
	}

	tenants, err := h.organizations().ListTenantsByOwner(r.Context(), userID)
	if err != nil {
		storeFailed(w, err, "failed to list organizations")
		return
	}
	// #4176/#4179: enrich each Org with its server-derived console_host so
	// the marketplace "returning visitor / cache" redirect path (CheckoutStep
	// matches an existing Org from getMyOrgs) lands on the same correct
	// `console.<slug>.<parent_domain>` host as a fresh create.
	respond.OK(w, withConsoleHost(tenants))
}

// tenantWithConsoleHost embeds a Tenant and adds the server-authoritative
// `console_host` sibling field (empty for legacy / single-domain Orgs).
// #4176/#4179. OwnerEmailProblem is the sentence of an order that waits for a
// corrected address (PUT with owner_email). LaunchRun is the mark of the launch
// the order is in, absent for the first one: provisioning's record of that
// launch carries the same mark, so the storefront knows it from an earlier one.
type tenantWithConsoleHost struct {
	*store.Tenant
	ConsoleHost       string `json:"console_host,omitempty"`
	OwnerEmailProblem string `json:"owner_email_problem,omitempty"`
	LaunchRun         string `json:"launch_run,omitempty"`
	// Message says when a new Organization starts.
	Message string `json:"message,omitempty"`
}

// newOrgView is t as every route answers it.
func newOrgView(t *store.Tenant) tenantWithConsoleHost {
	return tenantWithConsoleHost{
		Tenant:            t,
		ConsoleHost:       deriveTenantConsoleHost(t),
		OwnerEmailProblem: ownerEmailProblem(t),
		LaunchRun:         t.LaunchRun,
	}
}

// orderView is the answer to an order: with the sentence that says when the
// Organization starts.
func orderView(t *store.Tenant) tenantWithConsoleHost {
	v := newOrgView(t)
	v.Message = startsWhenSettled
	return v
}

// withConsoleHost wraps a slice of Tenants, attaching each Org's derived
// console host. Used by ListOrgs so the response shape matches CreateOrg.
func withConsoleHost(tenants []store.Tenant) []tenantWithConsoleHost {
	out := make([]tenantWithConsoleHost, 0, len(tenants))
	for i := range tenants {
		t := tenants[i]
		out = append(out, newOrgView(&t))
	}
	return out
}

// GetOrg returns a single organization by ID (membership required).
func (h *Handler) GetOrg(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.requireMembership(w, r, id); !ok {
		return
	}

	tenant, err := h.organizations().GetTenant(r.Context(), id)
	if err != nil {
		storeFailed(w, err, "failed to get organization")
		return
	}
	if tenant == nil {
		respond.Error(w, http.StatusNotFound, "organization not found")
		return
	}
	// #4176/#4179: same console_host enrichment as ListOrgs/CreateOrg.
	respond.OK(w, newOrgView(tenant))
}

// UpdateOrg updates an organization (owner/admin only).
func (h *Handler) UpdateOrg(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	role, ok := h.requireOwnerOrAdmin(w, r, id)
	if !ok {
		return
	}

	var body orgUpdate
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	r, done := oneWait(r)
	defer done()
	if body.OwnerEmail != nil {
		orgs := h.organizations()
		order, err := orgs.GetTenant(r.Context(), id)
		if err != nil {
			storeFailed(w, err, "failed to get organization")
			return
		}
		if order == nil {
			respond.Error(w, http.StatusNotFound, "organization not found")
			return
		}
		h.over(orgs.Events()).correctOwner(w, r, orgs, role, order, body)
		return
	}
	var planID *string
	if body.PlanID != nil {
		t, err := h.organizations().GetTenant(r.Context(), id)
		if err != nil {
			slog.Error("update organization: read the record", "tenant_id", id, "error", err)
			storeFailed(w, err, "failed to update organization")
			return
		}
		// A bought plan is not looked up: updateOrganization lets it pass when it
		// is the stored one and refuses any other.
		if t == nil || !boughtPlan(t) {
			// A refused plan answers here and the store is never written.
			var ok bool
			if planID, ok = h.checkOrgPlan(r.Context(), w, body); !ok {
				return
			}
		}
	}
	body.catalog = h.readCatalogNames(r.Context(), body.Apps)
	updateOrganization(w, r, h.changing(nil), id, body, planID)
}

// updateOrganization is UpdateOrg after its checks of the request.
func updateOrganization(w http.ResponseWriter, r *http.Request, s recordChanger, id string, body orgUpdate, planID *string) {
	updated, refused := changeOrganization(w, r, s, id, "organization not found", "failed to update organization",
		func(t *store.Tenant) error {
			// Only a new name is judged: an Organization that has carried its name
			// since before the check keeps it, and its other fields stay editable.
			if body.Name != nil && *body.Name != t.Name {
				if msg := orgname.Check(*body.Name); msg != "" {
					return nameRefused(msg)
				}
			}
			if body.Subdomain != nil && *body.Subdomain != t.Slug {
				return errAddressIsSet
			}
			if refused := body.catalog.refuse(body.Apps, t.Apps); refused != nil {
				return refused
			}
			if paidContentsChanged(t, body, planID) {
				return errPaidContents
			}
			if msg := fixedOrgField(t, body); msg != "" {
				return fixedField(msg)
			}
			body.applyTo(t, planID)
			return nil
		})
	var name nameRefused
	var fixed fixedField
	var apps *appsRefused
	switch {
	case errors.As(refused, &apps):
		respond.Error(w, apps.status, apps.message)
	case errors.Is(refused, errAddressIsSet), errors.As(refused, &name), errors.As(refused, &fixed):
		respond.Error(w, http.StatusBadRequest, refused.Error())
	case refused != nil:
		respond.Error(w, http.StatusConflict, refused.Error())
	case updated != nil:
		respond.OK(w, updated)
	}
}

// nameRefused is the sentence of the shared check (orgname.Check) for a new
// name the platform cannot store.
type nameRefused string

func (e nameRefused) Error() string { return string(e) }

// fixedField is the sentence of fixedOrgField.
type fixedField string

func (e fixedField) Error() string { return string(e) }

// errAddressIsSet refuses a change of the address. An Organization's address is
// set once, at its creation; an update that names the address it has is no
// change.
var errAddressIsSet = errors.New("the address of an Organization is set when it is created and cannot be changed. Nothing was changed")

// errPaidContents refuses a change of what was paid for and does not run yet.
var errPaidContents = errors.New("this Organization is paid for and does not run yet; its plan and its add-ons can be changed by an order once it runs. Nothing was changed")

// paidContentsChanged: the body changes the plan or the add-ons of an Organization whose
// paid order is launched and does not run yet. Such an order can be launched
// again, and it is launched with what was paid; a change accepted here would be
// lost without a word. planID is the checked plan of the body, nil when it was
// not looked up because the plan was a bought one when the request came.
func paidContentsChanged(t *store.Tenant, body orgUpdate, planID *string) bool {
	if planID == nil && body.PlanID != nil {
		slug := planSlug(*body.PlanID)
		planID = &slug
	}
	return namesAnOrder(t) && relaunchable(t) &&
		(planID != nil && *planID != t.PlanID || body.AddOns != nil && !slices.Equal(body.AddOns, t.AddOns))
}

// orgUpdate is the partial body of PUT /organizations/{id}: a nil or absent
// field is left as stored. The caller may set name, org_type, industry and
// custom_domains, and the plan of an Organization that did not buy one.
// Subdomain, apps, addons and the plan of a bought package are decoded only so
// that a changed value is refused aloud (errAddressIsSet, fixedOrgField).
type orgUpdate struct {
	Name          *string  `json:"name"`
	OrgType       *string  `json:"org_type"`
	Industry      *string  `json:"industry"`
	PlanID        *string  `json:"plan_id"`
	Apps          []string `json:"apps"`
	AddOns        []string `json:"addons"`
	Subdomain     *string  `json:"subdomain"`
	CustomDomains []string `json:"custom_domains"`
	// OwnerEmail corrects the address of an unfinished order that the identity
	// server refuses; it is sent alone (correctOwner).
	OwnerEmail *string `json:"owner_email"`
	// OwnerEmailProof is a session token of the corrected address: whoever
	// sends it has read the code in that mailbox.
	OwnerEmailProof *string `json:"owner_email_proof"`
	// catalog judges Apps; UpdateOrg reads it before the record is changed.
	catalog catalogNames
}

// fixedOrgField returns the sentence that refuses body when it changes a field
// an update may not change, and "" when it changes none. A value equal to the
// stored one passes, so a client may send the whole object back. The address has
// its own refusal (errAddressIsSet).
func fixedOrgField(t *store.Tenant, body orgUpdate) string {
	switch {
	case body.Apps != nil && !slices.Equal(body.Apps, t.Apps):
		return "The apps of an organization are changed by installing or uninstalling an app, not by this request."
	case body.AddOns != nil && !slices.Equal(body.AddOns, t.AddOns):
		return "The add-ons of an organization are changed by an order, not by this request."
	case body.PlanID != nil && boughtPlan(t) && planSlug(*body.PlanID) != planSlug(t.PlanID):
		return "The plan of this organization was bought with an order and is changed by an order, not by this request."
	}
	return ""
}

// boughtPlan: the plan of the record came with a package that was launched. An
// order that still waits for its launch is launched with what billing holds as
// paid, whatever plan the record names meanwhile.
func boughtPlan(t *store.Tenant) bool {
	return t.PackageSKU != "" && t.Status != statusPendingPayment && !relaunchable(t)
}

// checkOrgPlan checks a non-empty plan_id against the committed offer BEFORE any
// field is applied, and returns the slug to store; nil when the body names no
// plan. false: the update must not be written and the request is answered:
//
//   - a value that is not a plan of the offer answers 422 plan-unknown;
//   - an offer that cannot be read answers 502;
//   - a plan of the offer is stored as its slug ("plan.m" and "m" store "m").
//
// This is the way to give a plan to a row that holds an old catalog id and no
// package_sku (the 409 plan-unknown of an install names it).
func (h *Handler) checkOrgPlan(ctx context.Context, w http.ResponseWriter, body orgUpdate) (*string, bool) {
	if body.PlanID == nil {
		return nil, true
	}
	planID := planSlug(*body.PlanID)
	if planID == "" {
		return &planID, true
	}
	if h.Offer == nil {
		slog.Error("update organization: no offer reader configured", "plan_id", *body.PlanID)
		respond.Error(w, http.StatusBadGateway, "failed to look up plan")
		return nil, false
	}
	pkg, err := h.Offer.PlanBySlug(ctx, planID)
	if err != nil {
		slog.Error("update organization: read offer", "error", err, "plan_id", *body.PlanID)
		respond.Error(w, http.StatusBadGateway, "failed to look up plan")
		return nil, false
	}
	if pkg == nil {
		respond.JSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":   "plan-unknown",
			"message": fmt.Sprintf("The plan %q is not a plan of the offer.", *body.PlanID),
		})
		return nil, false
	}
	return &planID, true
}

// applyTo applies the body to t, with the plan checkOrgPlan returned.
func (body orgUpdate) applyTo(t *store.Tenant, planID *string) {
	if body.Name != nil {
		t.Name = *body.Name
	}
	if body.OrgType != nil {
		t.OrgType = *body.OrgType
	}
	if body.Industry != nil {
		t.Industry = *body.Industry
	}
	if planID != nil {
		t.PlanID = *planID
	}
	if body.CustomDomains != nil {
		t.CustomDomains = body.CustomDomains
	}
}

// DeleteOrg soft-deletes an organization (owner only). Asked again, it orders
// the deletion again.
func (h *Handler) DeleteOrg(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !h.requireOwnerToDelete(w, r, id) {
		return
	}

	r, done := oneWait(r)
	defer done()
	// Soft delete: set status to "deleted".
	existing, _ := changeOrganization(w, r, h.changing(tenantDeleted), id, "organization not found", "failed to delete organization",
		func(t *store.Tenant) error {
			t.Status = statusDeleted
			return nil
		})
	if existing == nil {
		return
	}
	respond.JSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// ---------------------------------------------------------------------------
// Members
// ---------------------------------------------------------------------------

// ListMembers returns all members of an organization (membership required).
func (h *Handler) ListMembers(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.requireMembership(w, r, id); !ok {
		return
	}

	members, err := h.organizations().ListMembers(r.Context(), id)
	if err != nil {
		storeFailed(w, err, "failed to list members")
		return
	}
	respond.OK(w, members)
}

// InviteMember adds a new member to an organization (owner/admin only).
func (h *Handler) InviteMember(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		return
	}

	var body struct {
		Email  string `json:"email"`
		Role   string `json:"role"`
		UserID string `json:"user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if body.Email == "" {
		respond.Error(w, http.StatusBadRequest, "email is required")
		return
	}
	if body.Role == "" {
		body.Role = "member"
	}
	// Prevent adding a second owner.
	if body.Role == "owner" {
		respond.Error(w, http.StatusBadRequest, "cannot assign owner role via invitation")
		return
	}
	if body.Role != "admin" && body.Role != "member" && body.Role != "viewer" {
		respond.Error(w, http.StatusBadRequest, "role must be admin, member, or viewer")
		return
	}

	member := &store.Member{
		TenantID: id,
		UserID:   body.UserID,
		Email:    body.Email,
		Role:     body.Role,
		JoinedAt: time.Now().UTC(),
	}
	wait, cancel := personWait(r)
	defer cancel()
	if err := h.organizations().AddMember(wait, member); err != nil {
		if waitedInVain(wait, err) {
			stillChanging(w, id, err)
			return
		}
		storeFailed(w, err, "failed to add member")
		return
	}
	respond.JSON(w, http.StatusCreated, member)
}

// RemoveMember removes a member from an organization (owner/admin only, can't remove owner).
func (h *Handler) RemoveMember(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	targetUserID := r.PathValue("userId")

	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		return
	}

	// The target's role is asked at the moment of the removal: the owner stays.
	wait, cancel := personWait(r)
	defer cancel()
	asked := false
	err := h.organizations().RemoveMember(wait, id, targetUserID, func(role string) error {
		asked = true
		switch role {
		case "":
			return errNoMember
		case store.RoleOwner:
			return errIsOwner
		}
		return nil
	})
	switch {
	case err == nil:
		respond.JSON(w, http.StatusOK, map[string]string{"status": "removed"})
	case errors.Is(err, errNoMember):
		respond.Error(w, http.StatusNotFound, "member not found")
	case errors.Is(err, errIsOwner):
		respond.Error(w, http.StatusForbidden, "cannot remove the owner")
	case waitedInVain(wait, err):
		stillChanging(w, id, err)
	case !asked:
		storeFailed(w, err, "failed to check member role")
	default:
		storeFailed(w, err, "failed to remove member")
	}
}

// ---------------------------------------------------------------------------
// Slug check (public)
// ---------------------------------------------------------------------------

// CheckSlug tells the storefront while the customer types whether he can order
// the name, by the same records that decide his order (unavailable):
//
//	GET /tenant/check-slug/{slug} -> 200 {"available"} and, when false, "reason"
//
// Without a clear answer of the platform it is 503, never "available".
func (h *Handler) CheckSlug(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if slug == "" {
		respond.Error(w, http.StatusBadRequest, "slug is required")
		return
	}
	reason, err := h.unavailable(r.Context(), slug, r.Header.Get("Authorization"))
	if err != nil {
		slog.Error("name check failed", "slug", slug, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, nameNotChecked)
		return
	}
	if reason != "" {
		respond.OK(w, map[string]any{"available": false, "reason": reason})
		return
	}
	respond.OK(w, map[string]any{"available": true})
}

// ---------------------------------------------------------------------------
// Admin endpoints
// ---------------------------------------------------------------------------

// AdminListTenants returns a paginated list of all tenants (superadmin only).
func (h *Handler) AdminListTenants(w http.ResponseWriter, r *http.Request) {
	if !requireSuperadmin(r) {
		respond.Error(w, http.StatusForbidden, "superadmin role required")
		return
	}

	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}

	q := r.URL.Query().Get("q")
	if q != "" {
		tenants, err := h.organizations().SearchTenants(r.Context(), q)
		if err != nil {
			storeFailed(w, err, "failed to search tenants")
			return
		}
		respond.OK(w, map[string]any{"tenants": tenants, "total": len(tenants)})
		return
	}

	tenants, total, err := h.organizations().ListAllTenants(r.Context(), offset, limit)
	if err != nil {
		storeFailed(w, err, "failed to list tenants")
		return
	}
	respond.OK(w, map[string]any{"tenants": tenants, "total": total, "offset": offset, "limit": limit})
}

// AdminGetTenant returns any tenant by ID (superadmin only).
func (h *Handler) AdminGetTenant(w http.ResponseWriter, r *http.Request) {
	if !requireSuperadmin(r) {
		respond.Error(w, http.StatusForbidden, "superadmin role required")
		return
	}

	id := r.PathValue("id")
	tenant, err := h.organizations().GetTenant(r.Context(), id)
	if err != nil {
		storeFailed(w, err, "failed to get tenant")
		return
	}
	if tenant == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}
	respond.OK(w, tenant)
}

// AdminUpdateStatus changes a tenant's status (superadmin only). The status
// provisioning asks for a launch (setStatus). Any other status but deleted
// restores a deleted Organization, and its owner gets it back.
func (h *Handler) AdminUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if !requireSuperadmin(r) {
		respond.Error(w, http.StatusForbidden, "superadmin role required")
		return
	}

	id := r.PathValue("id")
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	validStatuses := map[string]bool{"active": true, "suspended": true, "provisioning": true, "deleted": true}
	if !validStatuses[body.Status] {
		respond.Error(w, http.StatusBadRequest, "status must be active, suspended, provisioning, or deleted")
		return
	}

	orgs := h.organizations()
	h.over(orgs.Events()).setStatus(w, r, administered{orgs.Launches(), changing{orgs, nil}}, id, body.Status)
}

// Refusals of an edit that its handler answers in its own words.
var (
	errAlreadyDeleted = errors.New("the Organization is deleted")
	errNoMember       = errors.New("the user is not a member")
	errIsOwner        = errors.New("the user is the owner")
)

// AdminDeleteTenant soft-deletes any tenant and publishes tenant.deleted
// (superadmin only, no membership check).
func (h *Handler) AdminDeleteTenant(w http.ResponseWriter, r *http.Request) {
	if !requireSuperadmin(r) {
		respond.Error(w, http.StatusForbidden, "superadmin role required")
		return
	}

	id := r.PathValue("id")
	r, done := oneWait(r)
	defer done()
	// Already soft-deleted — a subsequent DELETE request should 404, not
	// return 'deleted' status again. Caught by dod-chaos scenario8_negativeOps
	// on 2026-04-20: a second admin delete was quietly returning 200 which
	// would cause duplicate tenant.deleted events to fire and confuse audit
	// trails.
	tenant, refused := changeOrganization(w, r, h.changing(tenantDeleted), id, "tenant not found", "failed to delete tenant",
		func(t *store.Tenant) error {
			if t.Status == statusDeleted {
				return errAlreadyDeleted
			}
			t.Status = statusDeleted
			return nil
		})
	if refused != nil {
		respond.Error(w, http.StatusNotFound, "tenant already deleted")
		return
	}
	if tenant == nil {
		return
	}
	respond.JSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// InternalListOwnedOrganizations returns the Organizations the user owns and
// that are not deleted, whatever other state they are in. Billing refuses the
// erasure of a person while the list is not empty. The path lies outside every
// prefix the gateway forwards to this service (/api/tenant/ and
// /api/organizations), and internalOnly admits only billing.
func (h *Handler) InternalListOwnedOrganizations(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		respond.Error(w, http.StatusBadRequest, "user id is required")
		return
	}
	owned, err := h.organizations().ListOwnedOrganizations(r.Context(), id)
	if err != nil {
		slog.Error("list owned Organizations", "error", err)
		storeFailed(w, err, "failed to list the Organizations")
		return
	}
	respond.JSON(w, http.StatusOK, ownedOrganizationsBody(owned))
}

// ownedOrganizationsBody always carries the list: the caller takes a body
// without one as no answer.
func ownedOrganizationsBody(owned []store.Tenant) map[string][]map[string]string {
	list := make([]map[string]string, 0, len(owned))
	for _, t := range owned {
		list = append(list, map[string]string{"id": t.ID, "slug": t.Slug, "status": t.Status})
	}
	return map[string][]map[string]string{"organizations": list}
}

// InternalGetSubdomain returns the tenant's subdomain by ID. No auth — this
// route is only registered at the cluster-internal service IP and is used
// by billing: it enriches order.placed events with the subdomain that
// store.Order doesn't carry (#105), and it asks before a checkout whether the
// address can be made as sold (address_refusal, see addressRefusal) and whether
// anything is to be paid at all (payment_refusal, see orderPaymentRefusal), and
// whether the applications of the order (?app=, once for each) can be sold
// (apps_refusal). Its
// status tells billing whether an Organization it heard was deleted still is,
// before a customer pays the same purchase again. Only these fields are
// returned, which keeps the blast radius small even if the path were ever
// exposed at a gateway by accident.
func (h *Handler) InternalGetSubdomain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		respond.Error(w, http.StatusBadRequest, "tenant id is required")
		return
	}
	t, err := h.organizations().GetTenant(r.Context(), id)
	if err != nil {
		storeFailed(w, err, "failed to fetch tenant")
		return
	}
	if t == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}
	h.answerAddress(w, r, t)
}

// answerAddress is InternalGetSubdomain for the record it read.
func (h *Handler) answerAddress(w http.ResponseWriter, r *http.Request, t *store.Tenant) {
	apps, appsRefusal := r.URL.Query()["app"], ""
	if refused := h.readCatalogNames(r.Context(), apps).refuse(apps, t.Apps); refused != nil {
		if refused.status == http.StatusBadGateway {
			respond.Error(w, refused.status, refused.message)
			return
		}
		appsRefusal = refused.message
	}
	respond.JSON(w, http.StatusOK, map[string]string{
		"id":              t.ID,
		"subdomain":       t.Slug,
		"status":          t.Status,
		"address_refusal": h.addressRefusal(t),
		"payment_refusal": orderPaymentRefusal(t, time.Now()),
		"apps_refusal":    appsRefusal,
	})
}

// InternalGetAppConfigs returns the tenant's per-app configSchema values
// (Tenant.AppConfigs) keyed by app slug. No auth — same security model as
// InternalGetSubdomain: cluster-internal only. Billing calls this when
// dispatching order.placed so the provisioning consumer can thread the
// customer-chosen values (replicas, disk_gb, backups_enabled) into the
// rendered manifests for postgres/mysql/redis backing services.
//
// TBD-V27 (#2042) — closes the 10-step deterministic walk step that was
// dropping customer-picked configSchema values between the Tenant store
// (PR #2043 persisted them) and the materialised app manifest.
//
// Response shape: {"id": "<tid>", "app_configs": {"<slug>": {<key>: <val>}}}.
// Empty map (not null) when the tenant has no AppConfigs — keeps the
// caller's null-vs-{} branch simple.
func (h *Handler) InternalGetAppConfigs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		respond.Error(w, http.StatusBadRequest, "tenant id is required")
		return
	}
	t, err := h.organizations().GetTenant(r.Context(), id)
	if err != nil {
		storeFailed(w, err, "failed to fetch tenant")
		return
	}
	if t == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}
	cfg := t.AppConfigs
	if cfg == nil {
		cfg = map[string]map[string]any{}
	}
	respond.JSON(w, http.StatusOK, map[string]any{
		"id":          t.ID,
		"app_configs": cfg,
	})
}
