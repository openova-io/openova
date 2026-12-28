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
//	200, 201   the Organization is committed and nothing of it waits: ack. An
//	           initial Application refused for good is recorded as a failed Job
//	           with its reason (refused_applications.go)
//	202        the Organization is committed, some Applications are not yet: nak,
//	           and the same order is sent again (catalyst-api commits nothing twice)
//	400, 409,  the order is refused with a sentence; a new delivery cannot change
//	413, 422   it: ack, and the event provision.org_create_failed carries the sentence
//	any other  (401, 403, 5xx, no answer, a timeout) nak: the same order is sent
//	           again; this service never writes the Organization itself
//
// A day-2 install or uninstall goes the same way (changeApplications): POST
// /api/v1/internal/organizations/<slug>/applications with {"product": ...}
// adds the product's Application, DELETE .../applications/<product> removes
// it. catalyst-api commits nothing when the Application is already there (or
// already gone), so a product has one install however often it is asked for.
// A transient answer (transientChange) leaves the change's Job open and naks
// the event, which comes again with backoff until catalyst-api commits it or
// Day2GiveUpAfter has passed. This service writes no Git: the Applications of
// an Organization have one writer, catalyst-api.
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
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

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
}

// applicationRequest is the body of POST
// /api/v1/internal/organizations/<slug>/applications.
type applicationRequest struct {
	Product string `json:"product"`
}

// handleTenantCreated is the consumer of `tenant.created`: it creates the
// Organization once per event (handleOnce). A returned error naks the event,
// so the broker delivers the same order again.
func (h *Handler) handleTenantCreated(ctx context.Context, event *events.Event) error {
	var data tenantCreatedPayload
	malformed := json.Unmarshal(event.Data, &data)
	org := strings.TrimSpace(data.ID)
	if org == "" {
		org = event.TenantID
	}
	return h.handleOnce(ctx, event, org, func(ctx context.Context) (*events.Event, error) {
		if malformed != nil {
			// Poison pill: say so, then ack it.
			slog.Error("tenant.created consumer: malformed payload", "tenant_id", event.TenantID, "event_id", event.ID, "error", malformed)
			return events.NewEvent("provision.org_create_failed", "provisioning", event.TenantID, map[string]string{
				"event_id": event.ID,
				"error":    fmt.Sprintf("malformed tenant.created payload: %v", malformed),
			})
		}
		// An Organization that was deleted stays deleted, however late its
		// creation comes: nobody would own a new one, its record is gone. An
		// earlier delivery of this event may have created it all the same and
		// have failed to delete it again.
		gone, err := h.deletedMeanwhile(ctx, org, data.Slug)
		if err != nil {
			return nil, err
		}
		if gone {
			return nil, h.removeCreated(ctx, org, data.Slug)
		}
		answer, err := h.createOrganization(ctx, event.ID, data)
		if err != nil {
			return nil, err
		}
		// The deletion may have come to another process during the create and
		// have found nothing to delete.
		gone, err = h.deletedMeanwhile(ctx, org, data.Slug)
		if err != nil {
			return nil, err
		}
		if gone {
			return nil, h.removeCreated(ctx, org, data.Slug)
		}
		return answer, nil
	})
}

// deletedMeanwhile reports whether this service has received the deletion of
// the Organization with the tenant id org.
func (h *Handler) deletedMeanwhile(ctx context.Context, org, slug string) (bool, error) {
	if org == "" {
		return false, nil
	}
	gone, err := h.outboxStore().ReceivedFor(ctx, org, "tenant.deleted")
	if err != nil {
		return false, fmt.Errorf("read whether the Organization %s was deleted: %w", slug, err)
	}
	if gone {
		slog.Warn("tenant.created consumer: the Organization was deleted meanwhile, it is not created", "slug", slug, "tenant_id", org)
	}
	return gone, nil
}

// removeCreated deletes what a creation of the deleted Organization org left.
// It may run any number of times: catalyst-api answers success when nothing is
// left or when the name belongs to another Organization.
func (h *Handler) removeCreated(ctx context.Context, org, slug string) error {
	slug = strings.TrimSpace(slug)
	if !validTenantSlug(slug) {
		return nil // createOrganization refuses such a name
	}
	if h.OrganizationAPI == nil {
		return fmt.Errorf("tenant.created %s: the catalyst-api client is not configured", slug)
	}
	return h.OrganizationAPI.deleteOrganization(ctx, slug, org)
}

// createOrganization asks catalyst-api to create the Organization of data,
// delivered by the event eventID, and returns the event that reports the
// outcome. An error: there is no outcome yet, ask again.
func (h *Handler) createOrganization(ctx context.Context, eventID string, data tenantCreatedPayload) (*events.Event, error) {
	slug := strings.TrimSpace(data.Slug)
	if !validTenantSlug(slug) {
		return failOrgCreate(data.ID, slug, fmt.Sprintf("invalid slug %q (must match [a-z][a-z0-9-]{2,30})", slug))
	}
	if strings.TrimSpace(data.OwnerEmail) == "" {
		return failOrgCreate(data.ID, slug, "missing owner_email — cannot create an Organization without an owner")
	}
	// The plan is never guessed and never looked up: the tenant service stores
	// the slug of a plan package of the committed offer (the sku without
	// "plan."), and it goes to catalyst-api as it is, which refuses a plan the
	// offer does not hold with a sentence.
	plan := strings.ToLower(strings.TrimSpace(data.PlanID))
	parentDomain := resolveOrgParentDomain(h.AppsParentDomain, h.PoolDomains, data.ParentDomain)
	if pd := strings.ToLower(strings.TrimSpace(data.ParentDomain)); pd != "" && pd != parentDomain {
		slog.Warn("tenant.created consumer: payload parent_domain is not a served pool zone — fell back to the Sovereign apps pool (#4999)",
			"slug", slug, "payload_parent_domain", pd, "resolved_parent_domain", parentDomain)
	}
	body := organizationRequest{
		Slug: slug, DisplayName: strings.TrimSpace(data.Name), OwnerEmail: strings.TrimSpace(data.OwnerEmail),
		ParentDomain: parentDomain, PlanSlug: plan, Tier: strings.TrimSpace(data.Tier),
		BillingMode: strings.TrimSpace(data.BillingMode), TenantID: strings.TrimSpace(data.ID),
		EventID: strings.TrimSpace(eventID),
	}
	if block, ok := organizationCommerceBlock(data); ok {
		body.Commerce = block
	}
	if h.OrganizationAPI == nil {
		return nil, fmt.Errorf("tenant.created %s: the catalyst-api client is not configured", slug)
	}
	status, answer, err := h.OrganizationAPI.create(ctx, body)
	if err != nil {
		slog.Error("tenant.created consumer: catalyst-api not reached — the order is sent again", "slug", slug, "tenant_id", data.ID, "error", err)
		return nil, fmt.Errorf("create Organization %s: %w", slug, err)
	}
	switch status {
	case http.StatusOK, http.StatusCreated:
		slog.Info("tenant.created consumer: Organization committed by catalyst-api", "slug", slug, "tenant_id", data.ID,
			"order_id", data.OrderID, "plan_slug", plan, "status", answer["status"])
		if err := h.recordRefusedApplications(ctx, data, answer); err != nil {
			return nil, err
		}
		return events.NewEvent("provision.org_created", "provisioning", data.ID, map[string]string{
			"slug":          slug,
			"tier":          body.Tier,
			"plan_slug":     plan,
			"package_sku":   strings.ToLower(strings.TrimSpace(data.PackageSKU)),
			"order_id":      strings.TrimSpace(data.OrderID),
			"parent_domain": parentDomain,
			"sovereign":     h.SovereignFQDN,
		})
	case http.StatusBadRequest, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return failOrgCreate(data.ID, slug, fmt.Sprintf("catalyst-api refused the Organization (%d %v): %v", status, answer["error"], answer["detail"]))
	default:
		slog.Warn("tenant.created consumer: the Organization is not complete — the order is sent again", "slug", slug, "status", status, "answer", answer)
		return nil, fmt.Errorf("create Organization %s: catalyst-api answered %d: %v", slug, status, answer["detail"])
	}
}

// create posts body and returns the status and the decoded answer. An error
// is a call that got no answer.
func (a *OrganizationAPI) create(ctx context.Context, body organizationRequest) (int, map[string]any, error) {
	return a.call(ctx, http.MethodPost, internalOrganizationsPath, body)
}

// Day2GiveUpAfter is how long a day-2 change stays open while catalyst-api
// gives it a transient answer (transientChange). A change made while
// catalyst-api rolls, or is down, is asked again on every redelivery of its
// event until catalyst-api commits it; only a change still open this long
// after it was asked for ends failed, with the last answer as its reason. The
// subscriber keeps redelivering for longer (RedeliverFor).
const Day2GiveUpAfter = 6 * time.Hour

// changeError is a day-2 change catalyst-api did not commit. transient: the
// same request can succeed later, so the change stays open (transientChange).
type changeError struct {
	msg       string
	transient bool
}

func (e *changeError) Error() string { return e.msg }

// transientChange reports whether err leaves a day-2 change open: a call that
// got no answer, a 5xx (503 included), a 404 or 405 for the route itself (an
// older catalyst-api without the route answers it in plain text, without the
// "error" field catalyst-api's own answers carry). catalyst-api's own 404
// (no-organization included: the Organization is gone) is final.
func transientChange(err error) bool {
	var ce *changeError
	return errors.As(err, &ce) && ce.transient
}

// changeApplication adds (op "install") or removes (op "uninstall") the
// Application of the catalogue product in the Organization slug through
// catalyst-api, with one call. nil: catalyst-api committed the change, or had
// nothing to commit (the Application was already there, or already gone).
// Any other answer, or none, is a *changeError with catalyst-api's code and
// sentence; transientChange tells whether it is final.
func (a *OrganizationAPI) changeApplication(ctx context.Context, op, slug, product string) error {
	path := internalOrganizationsPath + "/" + url.PathEscape(slug) + "/applications"
	method := http.MethodPost
	var body any = applicationRequest{Product: product}
	switch op {
	case "install":
	case "uninstall":
		method, path, body = http.MethodDelete, path+"/"+url.PathEscape(product), nil
	default:
		return fmt.Errorf("unknown Application change %q", op)
	}
	status, answer, err := a.call(ctx, method, path, body)
	return changeAnswer(fmt.Sprintf("%s %s in %s", op, product, slug), status, answer, err)
}

// deleteOrganization removes the Organization slug of the tenant tenantID,
// with its Environments and the Applications they hold, through catalyst-api's
// internal route, the path that owns them: one call. nil: catalyst-api
// committed the deletion, or that Organization was already absent (200
// absent), also when the name belongs to another tenant's Organization by now.
// An empty tenantID names an Organization that carries no tenant id. Any other
// answer, or none, is a *changeError.
func (a *OrganizationAPI) deleteOrganization(ctx context.Context, slug, tenantID string) error {
	status, answer, err := a.call(ctx, http.MethodDelete,
		internalOrganizationsPath+"/"+url.PathEscape(slug)+"?tenant="+url.QueryEscape(tenantID), nil)
	return changeAnswer("delete the Organization "+slug, status, answer, err)
}

// changeAnswer is the outcome of one call of a change to catalyst-api: nil on
// 200, 201 or 202; otherwise a *changeError, transient when catalyst-api was
// not reached, answered a 5xx, or does not have the route yet (an old
// catalyst-api: a 404 or 405 without its own JSON error); final for any other
// answer, catalyst-api's own 404 no-organization included, so a change to an
// Organization deleted meanwhile fails at once instead of after Day2GiveUpAfter.
func changeAnswer(what string, status int, answer map[string]any, err error) error {
	if err != nil {
		return &changeError{msg: fmt.Sprintf("%s: catalyst-api not reached: %v", what, err), transient: true}
	}
	if status == http.StatusOK || status == http.StatusCreated || status == http.StatusAccepted {
		return nil
	}
	_, own := answer["error"]
	return &changeError{
		msg: fmt.Sprintf("%s: catalyst-api answered %d %s", what, status, answerSentence(answer)),
		transient: status >= 500 ||
			((status == http.StatusNotFound || status == http.StatusMethodNotAllowed) && !own),
	}
}

// answerSentence is catalyst-api's code and sentence, "<error>: <detail>",
// without the part the answer does not have.
func answerSentence(answer map[string]any) string {
	var parts []string
	for _, key := range []string{"error", "detail"} {
		if v := strings.TrimSpace(fmt.Sprint(answer[key])); answer[key] != nil && v != "" {
			parts = append(parts, v)
		}
	}
	if len(parts) == 0 {
		return "with no reason"
	}
	return strings.Join(parts, ": ")
}

// day2Products are the catalogue products a day-2 change of data asks
// catalyst-api for: for an install, the app and the dependencies the tenant
// service resolved (DeploySlugs); for an uninstall, the app alone. Only a
// product with an Application (applicationOfProduct) installs: a dependency
// without one is left out, and a target without one is an error that names the
// products that do install.
func day2Products(data appChangeData, op string) ([]string, error) {
	target := strings.TrimSpace(data.AppSlug)
	if _, retired := retiredProducts[target]; retired {
		if op == "install" {
			return nil, fmt.Errorf("%q: %s", target, retiredSentence)
		}
		return []string{target}, nil
	}
	if _, ok := applicationOfProduct[target]; !ok {
		return nil, fmt.Errorf("%q has no Application on this Sovereign; the products that install are %s",
			target, strings.Join(installableProducts(), ", "))
	}
	if op != "install" {
		return []string{target}, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range append(append([]string{}, data.DeploySlugs...), target) {
		p = strings.TrimSpace(p)
		if _, retired := retiredProducts[p]; retired {
			return nil, fmt.Errorf("%q: %s", p, retiredSentence)
		}
		if _, ok := applicationOfProduct[p]; ok && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// installableProducts are the products of applicationOfProduct, sorted.
func installableProducts() []string {
	out := make([]string, 0, len(applicationOfProduct))
	for p := range applicationOfProduct {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// changeApplications asks catalyst-api for each product of the day-2 change
// (day2Products), in order, and stops at the first error.
func (h *Handler) changeApplications(ctx context.Context, data appChangeData, op string) error {
	products, err := day2Products(data, op)
	if err != nil {
		return err
	}
	if h.OrganizationAPI == nil {
		return fmt.Errorf("%s %s in %s: the catalyst-api client is not configured", op, data.AppSlug, data.TenantSlug)
	}
	for _, p := range products {
		if err := h.OrganizationAPI.changeApplication(ctx, op, data.TenantSlug, p); err != nil {
			return err
		}
	}
	return nil
}

// call sends body (none when nil) to catalyst-api's path with method and
// returns the status and the decoded answer. An error is a call that got no
// answer.
func (a *OrganizationAPI) call(ctx context.Context, method, path string, body any) (int, map[string]any, error) {
	token, err := os.ReadFile(a.TokenFile)
	if err != nil {
		return 0, nil, fmt.Errorf("read the ServiceAccount token: %w", err)
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(a.URL, "/")+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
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

// failOrgCreate logs a refused order and returns its
// `provision.org_create_failed`: the input is refused, and a new delivery
// cannot change that. The slug may be empty when the slug itself was refused.
func failOrgCreate(tenantID, slug, reason string) (*events.Event, error) {
	slog.Error("tenant.created consumer: Organization create rejected", "tenant_id", tenantID, "slug", slug, "reason", reason)
	return events.NewEvent("provision.org_create_failed", "provisioning", tenantID, map[string]string{
		"slug":   slug,
		"reason": reason,
	})
}
