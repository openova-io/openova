// organization_api.go — the storefront's Organization goes through
// catalyst-api (CTL-205).
//
// On `tenant.created` the provisioning service asks catalyst-api to create the
// Organization of the order: POST /api/v1/internal/organizations, with its
// ServiceAccount token as the bearer (catalyst-api reviews it with a
// TokenReview and admits only this service). catalyst-api commits the
// Organization's file, with the order's commerce block as it is sent here,
// and the files of the plan's initial Applications; Flux applies them. This
// service writes no object of the cluster.
//
// The answer decides what happens to the event:
//
//	200, 201   the Organization and its initial Applications are committed: ack
//	202        the Organization is committed, some Applications are not yet: nak,
//	           and the same order is sent again (catalyst-api commits nothing twice)
//	400, 409,  the order is refused with a sentence; a new delivery cannot change
//	413, 422   it: ack, and the event provision.org_create_failed carries the sentence
//	any other  (401, 403, 5xx, no answer, a timeout) nak: the same order is sent
//	           again; this service never writes the Organization itself
package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/gitops"
	"github.com/openova-io/openova/core/services/shared/events"
)

const (
	// DefaultCatalystAPIURL is the in-cluster address of catalyst-api.
	DefaultCatalystAPIURL = "http://catalyst-api.catalyst-system.svc.cluster.local:8080"
	// DefaultServiceAccountIdentityFile is the projected ServiceAccount token
	// this service presents to catalyst-api.
	DefaultServiceAccountIdentityFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	// internalOrganizationsPath is the route of catalyst-api.
	internalOrganizationsPath = "/api/v1/internal/organizations"
	// organizationAPITimeout bounds one call: catalyst-api waits for Flux to
	// apply the Organization and each initial Application.
	organizationAPITimeout = 3 * time.Minute
)

// OrganizationAPI is the client of catalyst-api's internal create route.
type OrganizationAPI struct {
	URL       string       // catalyst-api's base address
	TokenFile string       // the ServiceAccount token, read at every call (it rotates)
	Client    *http.Client // nil: a client with organizationAPITimeout
}

// tenantCreatedPayload is the wire shape of `tenant.created`: the ONE
// canonical struct of the shared module (#3687).
type tenantCreatedPayload = events.TenantCreatedPayload

// organizationRequest is the body of POST /api/v1/internal/organizations.
type organizationRequest struct {
	Slug         string `json:"slug"`
	DisplayName  string `json:"displayName,omitempty"`
	OwnerEmail   string `json:"ownerEmail"`
	ParentDomain string `json:"parentDomain,omitempty"`
	PlanSlug     string `json:"planSlug"`
	Tier         string `json:"tier,omitempty"`
	BillingMode  string `json:"billingMode,omitempty"`
	TenantID     string `json:"tenantID"`
	// EventID is the id of the tenant.created event (events.Event.ID). A
	// commerce block without an orderID is accepted once per event: catalyst-api
	// keys it on this id, which it stores in the Organization's file.
	EventID  string         `json:"eventID,omitempty"`
	Commerce map[string]any `json:"commerce,omitempty"`
	// InstalledByProvisioning: what this service installs itself from the cart.
	InstalledByProvisioning []string `json:"installedByProvisioning,omitempty"`
}

// installedByProvisioning are the catalogue ids of the products the per-Org
// writer installs from appSlugs (applyTenantChangePerOrg →
// gitops.GeneratePerOrgAppsTree): a Deployment for each renderable app, a
// HelmRelease for each HelmRelease app and the ones it implies.
func installedByProvisioning(appSlugs []string) []string {
	set := map[string]bool{}
	for _, a := range appSlugs {
		if gitops.AppIsRenderable(a) {
			set[a] = true
		}
	}
	for _, doc := range gitops.PerOrgHostHelmReleaseAppDocs(appSlugs) {
		set[strings.TrimSuffix(strings.TrimPrefix(doc, "app-"), ".yaml")] = true
	}
	var out []string
	for a := range set {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// handleTenantCreated is the consumer of `tenant.created`. A returned error
// naks the event, so the broker delivers the same order again.
func (h *Handler) handleTenantCreated(ctx context.Context, event *events.Event) error {
	var data tenantCreatedPayload
	if err := json.Unmarshal(event.Data, &data); err != nil {
		// Poison pill: ack it, and say so.
		slog.Error("tenant.created consumer: malformed payload", "tenant_id", event.TenantID, "event_id", event.ID, "error", err)
		h.publishEvent(ctx, "provision.org_create_failed", event.TenantID, map[string]string{
			"event_id": event.ID,
			"error":    fmt.Sprintf("malformed tenant.created payload: %v", err),
		})
		return nil
	}
	return h.createOrganization(ctx, event.ID, data)
}

// createOrganization asks catalyst-api to create the Organization of data,
// delivered by the event eventID.
func (h *Handler) createOrganization(ctx context.Context, eventID string, data tenantCreatedPayload) error {
	slug := strings.TrimSpace(data.Slug)
	if !validTenantSlug(slug) {
		return h.failOrgCreate(ctx, data.ID, slug, fmt.Sprintf("invalid slug %q (must match [a-z][a-z0-9-]{2,30})", slug))
	}
	if strings.TrimSpace(data.OwnerEmail) == "" {
		return h.failOrgCreate(ctx, data.ID, slug, "missing owner_email — cannot create an Organization without an owner")
	}
	// The plan is never guessed: a catalog that cannot be read now is a retry;
	// a plan the catalog does not hold goes to catalyst-api as it is, which
	// refuses it with a sentence.
	plan, reachable := h.lookupPlanSlug(ctx, data.PlanID)
	switch {
	case !reachable && h.CatalogURL != "":
		return fmt.Errorf("tenant.created %s: the catalog could not be read to resolve the plan %q; the order is sent again", slug, data.PlanID)
	case !reachable || plan == "":
		plan = strings.TrimSpace(data.PlanID)
	}
	parentDomain := resolveOrgParentDomain(h.AppsParentDomain, h.PoolDomains, data.ParentDomain)
	if pd := strings.ToLower(strings.TrimSpace(data.ParentDomain)); pd != "" && pd != parentDomain {
		slog.Warn("tenant.created consumer: payload parent_domain is not a served pool zone — fell back to the Sovereign apps pool (#4999)",
			"slug", slug, "payload_parent_domain", pd, "resolved_parent_domain", parentDomain)
	}
	body := organizationRequest{
		Slug: slug, DisplayName: strings.TrimSpace(data.Name), OwnerEmail: strings.TrimSpace(data.OwnerEmail),
		ParentDomain: parentDomain, PlanSlug: plan, Tier: strings.TrimSpace(data.Tier),
		BillingMode: strings.TrimSpace(data.BillingMode), TenantID: strings.TrimSpace(data.ID),
		EventID: strings.TrimSpace(eventID), InstalledByProvisioning: installedByProvisioning(h.resolveAppSlugs(ctx, data.Apps)),
	}
	if block, ok := organizationCommerceBlock(data); ok {
		body.Commerce = block
	}
	if h.OrganizationAPI == nil {
		return fmt.Errorf("tenant.created %s: the catalyst-api client is not configured", slug)
	}
	status, answer, err := h.OrganizationAPI.create(ctx, body)
	if err != nil {
		slog.Error("tenant.created consumer: catalyst-api not reached — the order is sent again", "slug", slug, "tenant_id", data.ID, "error", err)
		return fmt.Errorf("create Organization %s: %w", slug, err)
	}
	switch status {
	case http.StatusOK, http.StatusCreated:
		slog.Info("tenant.created consumer: Organization committed by catalyst-api", "slug", slug, "tenant_id", data.ID,
			"order_id", data.OrderID, "plan_slug", plan, "status", answer["status"])
		h.publishEvent(ctx, "provision.org_created", data.ID, map[string]string{
			"slug":          slug,
			"tier":          body.Tier,
			"plan_slug":     plan,
			"package_sku":   strings.ToLower(strings.TrimSpace(data.PackageSKU)),
			"order_id":      strings.TrimSpace(data.OrderID),
			"parent_domain": parentDomain,
			"sovereign":     h.SovereignFQDN,
		})
		return nil
	case http.StatusBadRequest, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return h.failOrgCreate(ctx, data.ID, slug, fmt.Sprintf("catalyst-api refused the Organization (%d %v): %v", status, answer["error"], answer["detail"]))
	default:
		slog.Warn("tenant.created consumer: the Organization is not complete — the order is sent again", "slug", slug, "status", status, "answer", answer)
		return fmt.Errorf("create Organization %s: catalyst-api answered %d: %v", slug, status, answer["detail"])
	}
}

// create posts body and returns the status and the decoded answer. An error
// is a call that got no answer.
func (a *OrganizationAPI) create(ctx context.Context, body organizationRequest) (int, map[string]any, error) {
	token, err := os.ReadFile(a.TokenFile)
	if err != nil {
		return 0, nil, fmt.Errorf("read the ServiceAccount token: %w", err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.URL, "/")+internalOrganizationsPath, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: organizationAPITimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer := map[string]any{}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if json.Unmarshal(b, &answer) != nil {
		answer["detail"] = strings.TrimSpace(string(b))
	}
	return resp.StatusCode, answer, nil
}

// organizationCommerceBlock renders the payload's purchase (#6971 item 8)
// as the Organization's `spec.commerce` object — the field paths the
// chargeback OpenOva adapter reads:
//
//	packageSKU   ← package_sku   (lower-cased, trimmed)
//	addons[]     ← addons        (events.BSSAddonSKUs: BSS SKUs only, no catalog ids)
//	priceSource  ← price_source  (trimmed)
//	orderID      ← order_id      (trimmed)
//	overageMode  ← overage_mode  ("capped" | "grow"; anything else dropped)
//	growCeiling  ← grow_ceiling  ({vcpu, memoryGB, diskGB, bandwidthMbps}, non-zero only)
//	spendLimitMonth ← spend_limit_month (trimmed)
//	prepaidAmount ← prepaid_amount (trimmed; what the checkout collected for
//	                the package and its BSS add-ons, credited by BSS on the
//	                first statement)
//
// Returns ok=false when nothing is set, so the request carries no block.
// catalyst-api writes the block it receives unchanged.
func organizationCommerceBlock(data tenantCreatedPayload) (map[string]any, bool) {
	// Normalise through the shared helper so the consumer and every producer
	// agree on exactly one shape (WithCommerce is the producer-side twin).
	p := events.TenantCreatedPayload{}.WithCommerce(events.TenantCommerce{
		PackageSKU:  data.PackageSKU,
		Addons:      data.Addons,
		PriceSource: data.PriceSource,
		OrderID:     data.OrderID,
		// Overage (founder model 2026-10-10).
		OverageMode:     data.OverageMode,
		GrowCeiling:     data.GrowCeiling,
		SpendLimitMonth: data.SpendLimitMonth,
		PrepaidAmount:   data.PrepaidAmount,
	})
	if !p.HasCommerce() {
		return nil, false
	}
	block := map[string]any{}
	if p.OverageMode != "" {
		block["overageMode"] = p.OverageMode
	}
	if !p.GrowCeiling.IsZero() {
		ceiling := map[string]any{}
		for _, d := range []struct {
			key string
			v   float64
		}{
			{"vcpu", p.GrowCeiling.VCPU},
			{"memoryGB", p.GrowCeiling.MemoryGB},
			{"diskGB", p.GrowCeiling.DiskGB},
			{"bandwidthMbps", p.GrowCeiling.BandwidthMbps},
		} {
			if d.v != 0 {
				ceiling[d.key] = d.v
			}
		}
		block["growCeiling"] = ceiling
	}
	if p.SpendLimitMonth != "" {
		block["spendLimitMonth"] = p.SpendLimitMonth
	}
	if p.PrepaidAmount != "" {
		block["prepaidAmount"] = p.PrepaidAmount
	}
	if p.PackageSKU != "" {
		block["packageSKU"] = p.PackageSKU
	}
	if len(p.Addons) > 0 {
		block["addons"] = p.Addons
	}
	if p.PriceSource != "" {
		block["priceSource"] = p.PriceSource
	}
	if p.OrderID != "" {
		block["orderID"] = p.OrderID
	}
	return block, true
}

// resolveOrgParentDomain picks the org-pool parent zone of the Organization's
// spec.tenantPublic.parentDomain (#4999, superseding #4421), lowercased and
// trimmed. It MIRRORS the tenant-service resolver of the same name so both
// doors and the apps generator agree on ONE zone per Org: it honours the
// customer's served pick (payloadParentDomain ∈ poolDomains) and otherwise
// falls back to appsParentDomain (the EFFECTIVE pool, non-empty on any real
// Sovereign), so it never provisions under a zone the Sovereign cannot serve.
// Only a degenerate Sovereign with no apps pool falls through to the raw pick.
// An empty poolDomains serves no pick (SOV-330).
func resolveOrgParentDomain(appsParentDomain string, poolDomains []string, payloadParentDomain string) string {
	pick := normalizePoolZone(payloadParentDomain)
	if pick != "" && isServedPoolDomain(pick, poolDomains) {
		return pick
	}
	if primary := normalizePoolZone(appsParentDomain); primary != "" {
		return primary
	}
	return pick
}

// failOrgCreate logs and publishes `provision.org_create_failed` and returns
// nil so the broker acks: the input is refused and a new delivery cannot
// change that. The slug may be empty when the slug itself was refused.
func (h *Handler) failOrgCreate(ctx context.Context, tenantID, slug, reason string) error {
	slog.Error("tenant.created consumer: Organization create rejected", "tenant_id", tenantID, "slug", slug, "reason", reason)
	h.publishEvent(ctx, "provision.org_create_failed", tenantID, map[string]string{
		"slug":   slug,
		"reason": reason,
	})
	return nil
}
