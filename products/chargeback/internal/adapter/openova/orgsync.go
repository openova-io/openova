package openova

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// OrganizationGVR is the Organization CRD's group/version/resource
// (products/catalyst/chart/crds/organization.yaml).
var OrganizationGVR = schema.GroupVersionResource{Group: "orgs.openova.io", Version: "v1", Resource: "organizations"}

// SourceKindOrg is the cost-source kind of the auto-created per-Organization
// platform source the platform collector writes into.
const SourceKindOrg = store.SourceKindOrg

// SourceKindPlatform is the kind of the ONE internal source the Sovereign's
// own platform footprint is recorded on (no customer).
const SourceKindPlatform = store.SourceKindPlatform

// OrgSync lists+watches Organization CRs and mirrors them into the
// chargeback application's customers (ADR-0014 D2): slug = Org slug,
// kind = organization, billing_mode from spec.billingMode, admin_email from
// the owner roster (blank-pending when absent), plan_slug from spec.planSlug
// (DESIGN.md §2.8 "Plan revenue"). spec.costSources[] become cost_sources
// rows that stay pending until their credential is entered through the
// engine's API or console; the sync never reads a Kubernetes Secret. A
// deleted Organization SUSPENDS its customer — history is billing data and is
// never deleted.
//
// The Sovereign's OWN Organization (spec.kind = internal) is NOT a customer
// (DESIGN.md §2): it gets no customer row; its platform footprint is
// recorded on the internal openova-platform source, which only Allocation
// reads. A customer an earlier version synced it as is retired to a plain
// external customer (its cloud sources stay).
//
// It also owns the TWO platform rate cards, one per billing shape (DESIGN.md
// §2.9a): "OpenOva plans" for a committed plan (s/m/l/xl) and "Organization
// PAYG" for the uncapped flexi plan, which has no bundle to sell and is
// billed off its k8s.* meters instead. Each is created once when absent, and
// an Organization's openova-org SOURCE is pointed at the one its plan calls
// for. Neither is ever re-created or re-priced, and a source an operator put
// on some other book is never re-assigned.
//
// When the Organization was created from a marketplace order it carries
// spec.commerce (#6971 item 8, DESIGN.md §22.9): the package SKU, the add-on
// SKUs bought with it, and the order's provenance. The sync attaches the
// platform source to those add-ons through the entitlement matrix and, when
// spec.planSlug is absent, takes the plan from the package.
type OrgSync struct {
	Dyn     dynamic.Interface
	Repo    Repository
	Metrics *metrics.Registry
	Resync  time.Duration // informer resync period; 0 = 1h

	// OverheadSink receives the slug of the Sovereign's OWN Organization
	// (spec.kind = internal) when one is observed. The platform collector
	// uses it to attribute unlabelled platform namespaces to the
	// platform-overhead line instead of dropping them (ADR-0014 D3 case 3,
	// #6850). Optional — nil disables overhead attribution entirely.
	OverheadSink interface{ SetOverheadOrg(string) }

	// Decisions keeps the outcome of the entitlement decisions: the sync
	// marks applied the decision an Organization carries by id (its
	// annotations catalyst.openova.io/decision-id and decision-seq) and
	// superseded the earlier ones it overtook, and a sweep marks again what
	// the store did not take, then hands NotApplied the newest decision of an
	// Organization neither applied nor superseded DecisionWait after it was
	// recorded. Optional — nil tracks nothing.
	Decisions DecisionTracker
	// NotApplied tells the operators about a decision not applied in time;
	// an error releases the claim, so the next sweep tries again. nil logs
	// the decision only.
	NotApplied func(ctx context.Context, d store.Decision, wait time.Duration) error
	// DecisionWait is how long a decision may wait to be applied; 0 = 15
	// minutes.
	DecisionWait time.Duration

	// Now is the clock (tests); nil = time.Now.
	Now func() time.Time

	loggedAbsent bool

	// sweepEvery is how often the sweep runs (tests); 0 = decisionSweepEvery.
	sweepEvery time.Duration
	// unmarked holds, per Organization, the decision it carries that the
	// store did not take as applied. The sweep marks it again before it looks
	// for decisions not applied, and never claims a notice for a decision an
	// Organization is known to carry, so a store outage is not reported as a
	// decision not applied.
	mu       sync.Mutex
	unmarked map[string]carried
}

// carried is the decision an Organization carries: its id and its sequence
// (0 when the annotation is absent or no positive integer).
type carried struct {
	id  string
	seq int64
}

// covers reports whether carrying c settles d, so no notice is owed for it: d
// is the decision carried (applied), or an earlier one c's sequence overtakes
// (superseded). Without an id nothing is settled: store.MarkDecisionsCarried
// marks the same.
func (c carried) covers(d store.Decision) bool {
	return c.id != "" && (c.id == d.ID || (c.seq > 0 && d.Sequence <= c.seq))
}

// DecisionTracker is the part of the store that keeps the outcome of an
// entitlement decision (internal/store/events.go).
type DecisionTracker interface {
	MarkDecisionsCarried(ctx context.Context, orgSlug, decisionID string, seq int64, at time.Time) (applied, superseded int64, err error)
	DecisionsNotApplied(ctx context.Context, createdBefore time.Time) ([]store.Decision, error)
	ClaimDecisionNotice(ctx context.Context, orgSlug string, seq int64, at time.Time) (bool, error)
	ReleaseDecisionNotice(ctx context.Context, orgSlug string, seq int64, at time.Time) error
}

// The annotations the receiver of a decision writes into the Organization
// (catalyst-api internal/intent/entitlement.go); Flux puts them on the CR.
const (
	decisionIDAnnotation  = "catalyst.openova.io/decision-id"
	decisionSeqAnnotation = "catalyst.openova.io/decision-seq"
)

// The metrics of the decision outcome.
const (
	metricDecisionsCarried = "chargeback_adapter_decisions_carried_total"
	metricDecisionNotices  = "chargeback_adapter_decision_notices_total"
)

// decisionSweepEvery is how often the sweep looks for decisions not applied.
const decisionSweepEvery = time.Minute

func (s *OrgSync) decisionWait() time.Duration {
	if s.DecisionWait > 0 {
		return s.DecisionWait
	}
	return 15 * time.Minute
}

func (s *OrgSync) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *OrgSync) metricsReg() *metrics.Registry {
	if s.Metrics != nil {
		return s.Metrics
	}
	return metrics.Default
}

func (s *OrgSync) resync() time.Duration {
	if s.Resync > 0 {
		return s.Resync
	}
	return time.Hour
}

// Run blocks until ctx is done. When the Organization CRD is not served
// (the standalone D5 placement, or a Sovereign mid-bootstrap) it logs once
// and idles, probing every five minutes until the CRD appears. With Decisions
// set the sweep of decisions not applied runs alongside, until ctx is done.
func (s *OrgSync) Run(ctx context.Context) {
	if s.Decisions != nil {
		go s.sweepDecisions(ctx)
	}
	for ctx.Err() == nil {
		if err := s.probe(ctx); err != nil {
			if !s.loggedAbsent {
				slog.Info("openova adapter: Organization CRD is not served; the Organization sync idles until it appears", "gvr", OrganizationGVR.String(), "error", err)
				s.loggedAbsent = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Minute):
			}
			continue
		}
		s.loggedAbsent = false
		s.runInformer(ctx)
	}
}

// probe checks the Organization resource is served at all.
func (s *OrgSync) probe(ctx context.Context) error {
	_, err := s.Dyn.Resource(OrganizationGVR).List(ctx, metav1.ListOptions{Limit: 1})
	return err
}

// runInformer drives the list+watch until ctx is done.
func (s *OrgSync) runInformer(ctx context.Context) {
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(s.Dyn, s.resync(), metav1.NamespaceAll, nil)
	inf := factory.ForResource(OrganizationGVR).Informer()
	handle := func(obj any) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return
		}
		if err := s.SyncOrganization(ctx, u); err != nil {
			slog.Warn("openova adapter: organization sync failed; the watch continues", "org", u.GetName(), "error", err)
			s.metricsReg().Inc("chargeback_adapter_org_sync_total", "Organization sync events by result", map[string]string{"result": "error"}, 1)
			return
		}
		s.metricsReg().Inc("chargeback_adapter_org_sync_total", "Organization sync events by result", map[string]string{"result": "ok"}, 1)
	}
	_, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    handle,
		UpdateFunc: func(_, newObj any) { handle(newObj) },
		DeleteFunc: func(obj any) {
			if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = d.Obj
			}
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				return
			}
			if err := s.SuspendOrganization(ctx, u); err != nil {
				slog.Warn("openova adapter: suspend on organization delete failed", "org", u.GetName(), "error", err)
				s.metricsReg().Inc("chargeback_adapter_org_sync_total", "Organization sync events by result", map[string]string{"result": "suspend-error"}, 1)
				return
			}
			s.metricsReg().Inc("chargeback_adapter_org_sync_total", "Organization sync events by result", map[string]string{"result": "suspended"}, 1)
		},
	})
	if err != nil {
		slog.Error("openova adapter: register organization handler", "error", err)
		return
	}
	slog.Info("openova adapter: organization sync started", "gvr", OrganizationGVR.String(), "resync", s.resync())
	inf.Run(ctx.Done())
}

// trackDecision marks the decision the Organization carries, read from its
// annotations: the decision of that id applied, and every earlier decision
// about the Organization the sequence overtakes superseded. Without a
// decision-id nothing is marked. A failure is logged and counted and the
// decision kept for the sweep to mark again; the sync goes on.
func (s *OrgSync) trackDecision(ctx context.Context, u *unstructured.Unstructured, slug string) {
	if s.Decisions == nil {
		return
	}
	ann := u.GetAnnotations()
	id := strings.TrimSpace(ann[decisionIDAnnotation])
	if id == "" {
		return
	}
	var seq int64
	if raw := strings.TrimSpace(ann[decisionSeqAnnotation]); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			slog.Warn("openova adapter: the Organization's decision-seq is not a positive integer; only its decision-id is marked", "org", slug, "decision_seq", raw)
		} else {
			seq = n
		}
	}
	c := carried{id: id, seq: seq}
	ok := s.markCarried(ctx, slug, c)
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok {
		delete(s.unmarked, slug)
		return
	}
	if s.unmarked == nil {
		s.unmarked = map[string]carried{}
	}
	s.unmarked[slug] = c
}

// decisionsCarriedHelp is the help text of metricDecisionsCarried.
const decisionsCarriedHelp = "Entitlement decisions marked applied (marked) or superseded by a later decision of another id (superseded), by result"

// markCarried marks the decision c an Organization carries applied and the
// earlier ones it overtook superseded, logs and counts the result, and
// reports whether the store took it.
func (s *OrgSync) markCarried(ctx context.Context, slug string, c carried) bool {
	applied, superseded, err := s.Decisions.MarkDecisionsCarried(ctx, slug, c.id, c.seq, s.now())
	if err != nil {
		slog.Warn("openova adapter: marking the decision the Organization carries failed; the sweep tries again", "org", slug, "decision_id", c.id, "sequence", c.seq, "error", err)
		s.metricsReg().Inc(metricDecisionsCarried, decisionsCarriedHelp, map[string]string{"result": "error"}, 1)
		return false
	}
	if applied > 0 || superseded > 0 {
		slog.Info("openova adapter: the Organization carries its entitlement decision", "org", slug, "decision_id", c.id, "sequence", c.seq, "applied", applied, "superseded", superseded)
	}
	if applied > 0 {
		s.metricsReg().Inc(metricDecisionsCarried, decisionsCarriedHelp, map[string]string{"result": "marked"}, float64(applied))
	}
	if superseded > 0 {
		s.metricsReg().Inc(metricDecisionsCarried, decisionsCarriedHelp, map[string]string{"result": "superseded"}, float64(superseded))
	}
	return true
}

// markUnmarked marks again each decision an Organization carries that the
// store did not take, and returns those it still did not take.
func (s *OrgSync) markUnmarked(ctx context.Context) map[string]carried {
	s.mu.Lock()
	todo := make(map[string]carried, len(s.unmarked))
	for slug, c := range s.unmarked {
		todo[slug] = c
	}
	s.mu.Unlock()
	left := map[string]carried{}
	for slug, c := range todo {
		if s.markCarried(ctx, slug, c) {
			s.mu.Lock()
			if s.unmarked[slug] == c {
				delete(s.unmarked, slug)
			}
			s.mu.Unlock()
			continue
		}
		left[slug] = c
	}
	return left
}

// sweepDecisions runs CheckDecisions every decisionSweepEvery until ctx is
// done.
func (s *OrgSync) sweepDecisions(ctx context.Context) {
	every := decisionSweepEvery
	if s.sweepEvery > 0 {
		every = s.sweepEvery
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.CheckDecisions(ctx)
		}
	}
}

// CheckDecisions hands NotApplied, once, the newest decision of each
// Organization that is not applied DecisionWait after it was recorded, and
// returns how many it reported (logged, and sent when NotApplied is set). The
// notice is claimed in the store first,
// so of two replicas one tells; a notice that fails is given back for the
// next sweep. It first marks again what the sync saw carried but could not
// mark, and never reports a decision an Organization is known to carry.
func (s *OrgSync) CheckDecisions(ctx context.Context) int {
	if s.Decisions == nil {
		return 0
	}
	unmarked := s.markUnmarked(ctx)
	wait := s.decisionWait()
	late, err := s.Decisions.DecisionsNotApplied(ctx, s.now().Add(-wait))
	if err != nil {
		slog.Warn("openova adapter: listing the decisions not applied failed", "error", err)
		s.metricsReg().Inc(metricDecisionNotices, "Notices of decisions not applied in time, by result", map[string]string{"result": "error"}, 1)
		return 0
	}
	sent := 0
	for _, d := range late {
		if c, ok := unmarked[d.OrgSlug]; ok && c.covers(d) {
			continue
		}
		at := s.now()
		claimed, err := s.Decisions.ClaimDecisionNotice(ctx, d.OrgSlug, d.Sequence, at)
		if err != nil {
			slog.Warn("openova adapter: claiming the notice of a decision not applied failed", "org", d.OrgSlug, "decision_id", d.ID, "error", err)
			s.metricsReg().Inc(metricDecisionNotices, "Notices of decisions not applied in time, by result", map[string]string{"result": "error"}, 1)
			continue
		}
		if !claimed {
			continue
		}
		slog.Warn("openova adapter: an entitlement decision is not applied in time", "org", d.OrgSlug, "decision", d.Decision, "decision_id", d.ID, "sequence", d.Sequence, "recorded", d.CreatedAt, "wait", wait)
		result := "logged"
		if s.NotApplied != nil {
			if err := s.NotApplied(ctx, d, wait); err != nil {
				slog.Warn("openova adapter: the notice of a decision not applied was not sent; the next sweep tries again", "org", d.OrgSlug, "decision_id", d.ID, "error", err)
				if err := s.Decisions.ReleaseDecisionNotice(ctx, d.OrgSlug, d.Sequence, at); err != nil {
					slog.Warn("openova adapter: giving back the notice claim failed", "org", d.OrgSlug, "decision_id", d.ID, "error", err)
				}
				s.metricsReg().Inc(metricDecisionNotices, "Notices of decisions not applied in time, by result", map[string]string{"result": "failed"}, 1)
				continue
			}
			result = "sent"
		}
		s.metricsReg().Inc(metricDecisionNotices, "Notices of decisions not applied in time, by result", map[string]string{"result": result}, 1)
		sent++
	}
	return sent
}

// tenantIDLabel carries the Organization's own id. Whoever creates the
// Organization stamps it, and a restored copy keeps it.
const tenantIDLabel = "openova.io/tenant-id"

// orgFields is the subset of an Organization CR the sync reads.
type orgFields struct {
	Slug string
	// Identity tells this Organization from an earlier one of the same name
	// (DESIGN.md §4.2).
	Identity    store.OrganizationIdentity
	DisplayName string
	BillingMode string
	AdminEmail  string
	CostSources []costSourceSpec
	// Internal marks the Sovereign's OWN Organization (spec.kind = internal)
	// as opposed to a tenant Organization. ADR-0014 D3 case 3 puts the
	// Sovereign's own platform consumption on a platform-overhead line rather
	// than a tenant Org row, and this is the discriminator (#6850).
	Internal bool
	// PlanSlug is spec.planSlug lower-cased; empty defaults to "s" exactly as
	// the org-controller's planQuota renderer does — unless spec.commerce
	// names a package, in which case the package's plan is used (DESIGN.md
	// §22.9: an Organization the storefront created with only the commerce
	// block still bills what it bought). The Sovereign's own Organization
	// buys no plan from itself, so Internal forces "" (no plan line, and the
	// pool it feeds is never inflated by a plan).
	PlanSlug string
	// PlanFromPackage reports that PlanSlug came from spec.commerce.packageSKU
	// because spec.planSlug was absent.
	PlanFromPackage bool
	// FlexiRetired reports that spec.planSlug named the retired flexi plan
	// and PlanSlug is "s" in its place.
	FlexiRetired bool
	// Commerce is spec.commerce, the order the Organization was created from.
	Commerce commerceSpec
}

// commerceSpec is spec.commerce — the marketplace purchase an Organization
// was created from (#6971 item 8). The block is OPTIONAL: absent on the
// sovereign-admin door (no order) and on every Organization that predates
// the field, and the organization-controller does not reconcile it. Every
// field inside it is optional too. The sync reads it tolerantly — a missing
// or malformed block is "nothing to attach", never an error.
type commerceSpec struct {
	// Present is true when spec.commerce exists on the CR at all.
	Present bool
	// PackageSKU is the BSS package the customer chose, e.g. "plan.m".
	PackageSKU string
	// Addons are the BSS add-on SKUs bought with the package, e.g.
	// "addon.backup" — trimmed, deduplicated, in CR order. The emitters put
	// BSS SKUs only here (catalog add-on ids are filtered out upstream).
	Addons []string
	// PriceSource says what priced the order: "catalog" or
	// "bss:<price_book>@<prices_as_of>". Provenance only.
	PriceSource string
	// OrderID is the billing order row the Organization came from.
	// Provenance only.
	OrderID string
	// OverageMode is the customer's choice at the package's allowance
	// (DESIGN.md §22.11): "capped" or "grow", "" when the block says
	// nothing. GrowCeiling is the ceiling the order resolved (nil values
	// leave the package's), SpendLimitMonth the monthly spend limit.
	OverageMode     string
	GrowCeiling     *store.GrowCeiling
	SpendLimitMonth *store.Decimal
	// PrepaidAmount is what the checkout collected for the package and its
	// add-ons, credited on the Source's first statement (DESIGN.md §22.11);
	// nil when the block says nothing.
	PrepaidAmount *store.Decimal
	// LaterOrder is true when the block is that of an order placed after the
	// one the Organization was created from (orderedAtAnnotation).
	LaterOrder bool
	// Payments is what every order of the Organization paid, from its first
	// later order on (orderPaymentsAnnotation); empty before that.
	Payments []orderPayment
}

// orderPayment is what one order paid at its checkout; First marks the order
// the Organization was created from.
type orderPayment struct {
	Order  string        `json:"order"`
	Amount store.Decimal `json:"amount"`
	First  bool          `json:"first"`
}

// orderedAtAnnotation is written by the control plane when an order changes
// the purchase of an Organization that exists.
const orderedAtAnnotation = "catalyst.openova.io/ordered-at"

// acceptedOrderAnnotation is written with it: "order <id>" is the order the
// Organization was created from, any other value says that it was created
// without one.
const acceptedOrderAnnotation = "catalyst.openova.io/accepted-order"

// orderPaymentsAnnotation is written with it: a JSON list of orderPayment. The
// commerce block names the newest order only, so the payment of an order that
// another one followed before this sync ran stands nowhere else.
const orderPaymentsAnnotation = "catalyst.openova.io/order-payments"

// readCommerce reads spec.commerce without ever failing: a block that is not
// a map, or a field of the wrong type, reads as absent.
func readCommerce(u *unstructured.Unstructured) commerceSpec {
	var c commerceSpec
	raw, found, err := unstructured.NestedFieldNoCopy(u.Object, "spec", "commerce")
	if err != nil || !found {
		return c
	}
	block, ok := raw.(map[string]any)
	if !ok {
		return c
	}
	c.Present = true
	c.LaterOrder = u.GetAnnotations()[orderedAtAnnotation] != ""
	if raw := u.GetAnnotations()[orderPaymentsAnnotation]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.Payments); err != nil {
			slog.Warn("openova adapter: the payments of the Organization's orders are not readable", "org", u.GetName(), "error", err)
			c.Payments = nil
		}
	}
	pkg, _ := block["packageSKU"].(string)
	c.PackageSKU = strings.TrimSpace(pkg)
	src, _ := block["priceSource"].(string)
	c.PriceSource = strings.TrimSpace(src)
	order, _ := block["orderID"].(string)
	c.OrderID = strings.TrimSpace(order)
	mode, _ := block["overageMode"].(string)
	c.OverageMode = strings.ToLower(strings.TrimSpace(mode))
	if !store.ValidOverageMode(c.OverageMode) {
		c.OverageMode = ""
	}
	if g, ok := block["growCeiling"].(map[string]any); ok {
		num := func(k string) *store.Decimal {
			var s string
			switch v := g[k].(type) {
			case float64:
				s = strconv.FormatFloat(v, 'f', -1, 64)
			case int64:
				s = strconv.FormatInt(v, 10)
			case int:
				s = strconv.Itoa(v)
			case string:
				s = strings.TrimSpace(v)
			default:
				return nil
			}
			if s == "" || s == "0" {
				return nil
			}
			d := store.Decimal(s)
			return &d
		}
		gc := store.GrowCeiling{VCPU: num("vcpu"), MemoryGB: num("memoryGB"), DiskGB: num("diskGB"), BandwidthMbps: num("bandwidthMbps")}
		if gc.VCPU != nil || gc.MemoryGB != nil || gc.DiskGB != nil || gc.BandwidthMbps != nil {
			c.GrowCeiling = &gc
		}
	}
	if sl, _ := block["spendLimitMonth"].(string); strings.TrimSpace(sl) != "" {
		d := store.Decimal(strings.TrimSpace(sl))
		c.SpendLimitMonth = &d
	}
	if pa, _ := block["prepaidAmount"].(string); strings.TrimSpace(pa) != "" {
		if r, ok := new(big.Rat).SetString(strings.TrimSpace(pa)); ok && r.Sign() > 0 {
			d := store.Decimal(strings.TrimSpace(pa))
			c.PrepaidAmount = &d
		}
	}
	addons, _ := block["addons"].([]any)
	seen := map[string]bool{}
	for _, a := range addons {
		sku, _ := a.(string)
		sku = strings.TrimSpace(sku)
		if sku == "" || seen[sku] {
			continue
		}
		seen[sku] = true
		c.Addons = append(c.Addons, sku)
	}
	return c
}

// planSlugOfPackage reads the plan a BSS package SKU names: "plan.m" → "m".
// Only a plan that produces a plan line is a package — flexi is pay per use
// and has none, and a SKU the offer contract's package pattern refuses is not
// a package — so anything else reports false and the caller keeps the
// controller's default. The engine holds no list of plans: a package the
// sovereign-admin made is a plan like any other.
func planSlugOfPackage(sku string) (string, bool) {
	sku = strings.ToLower(strings.TrimSpace(sku))
	if !strings.HasPrefix(sku, store.PlanSKUPrefix) {
		return "", false
	}
	slug := strings.TrimPrefix(sku, store.PlanSKUPrefix)
	if !store.ValidPlanSlug(slug) || !store.PlanBillable(slug) {
		return "", false
	}
	return slug, true
}

type costSourceSpec struct {
	Kind      string
	Region    string
	ProjectID string
}

// firstOrderID is the order the Organization was created from: that of its
// commerce block until a later order replaces the block, and what was noted
// then afterwards. A later order may be another owner's, who agreed to pay that
// order and not the invoices of the Organization.
func firstOrderID(u *unstructured.Unstructured) string {
	if first := u.GetAnnotations()[acceptedOrderAnnotation]; first != "" {
		if id, ok := strings.CutPrefix(first, "order "); ok {
			return strings.TrimSpace(id)
		}
		return ""
	}
	return readCommerce(u).OrderID
}

// OrderID names the billing order the Organization with this slug came
// from (firstOrderID), read live so an order recorded after the last sync is
// seen. "" with no error means no Organization carries the slug or it was not
// created by an order. The wallet debit uses it, so the
// billing service is always asked by order, never by slug.
func (s *OrgSync) OrderID(ctx context.Context, slug string) (string, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return "", nil
	}
	res := s.Dyn.Resource(OrganizationGVR)
	u, err := res.Get(ctx, slug, metav1.GetOptions{})
	switch {
	case err == nil && objectSlug(u) == slug:
		return firstOrderID(u), nil
	case err != nil && !apierrors.IsNotFound(err):
		return "", fmt.Errorf("get organization %s: %w", slug, err)
	}
	// spec.slug may differ from the object name.
	list, err := res.List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("list organizations: %w", err)
	}
	for i := range list.Items {
		if objectSlug(&list.Items[i]) == slug {
			return firstOrderID(&list.Items[i]), nil
		}
	}
	return "", nil
}

// objectSlug is the slug readOrg gives an Organization object.
func objectSlug(u *unstructured.Unstructured) string {
	slug, _, _ := unstructured.NestedString(u.Object, "spec", "slug")
	if slug == "" {
		slug = u.GetName()
	}
	return slug
}

func readOrg(u *unstructured.Unstructured) (orgFields, error) {
	var f orgFields
	f.Slug = objectSlug(u)
	if f.Slug == "" {
		return f, errors.New("organization has neither spec.slug nor a name")
	}
	f.Identity = store.OrganizationIdentity{TenantID: u.GetLabels()[tenantIDLabel], UID: string(u.GetUID()), CreatedAt: u.GetCreationTimestamp().Time}
	f.DisplayName, _, _ = unstructured.NestedString(u.Object, "spec", "displayName")
	if f.DisplayName == "" {
		f.DisplayName = f.Slug
	}
	orgKind, _, _ := unstructured.NestedString(u.Object, "spec", "kind")
	f.Internal = orgKind == "internal"
	f.Commerce = readCommerce(u)
	planSlug, _, _ := unstructured.NestedString(u.Object, "spec", "planSlug")
	f.PlanSlug = store.NormalizePlanSlug(planSlug)
	if f.PlanSlug == "" {
		// spec.planSlug stays the source of the plan. Only when it is absent
		// does the package the order names stand in for it (DESIGN.md
		// §22.9); otherwise the org-controller's default applies.
		if slug, ok := planSlugOfPackage(f.Commerce.PackageSKU); ok {
			f.PlanSlug, f.PlanFromPackage = slug, true
		} else {
			f.PlanSlug = "s" // the org-controller's default for a CR without spec.planSlug
		}
	}
	// The flexi plan is retired (DESIGN.md §22.11): grow on any package IS
	// pay as you go above a commitment. An Organization still on flexi is
	// billed as S in grow mode — the shape the org-controller renders for it
	// on reconcile — so nothing rates flexi any more. A mode the order
	// states wins; a block that states none takes grow.
	if f.PlanSlug == store.PlanFlexi {
		f.PlanSlug, f.FlexiRetired = "s", true
		if f.Commerce.OverageMode == "" {
			f.Commerce.OverageMode = store.OverageModeGrow
		}
	}
	if f.Internal {
		f.PlanSlug, f.PlanFromPackage, f.FlexiRetired = "", false, false
	}
	f.BillingMode, _, _ = unstructured.NestedString(u.Object, "spec", "billingMode")
	switch f.BillingMode {
	case "real", "chargeback", "showback":
	default:
		// Unknown or absent → showback: visibility without invoicing is
		// the safe floor; the CRD enum makes this unreachable via the API.
		f.BillingMode = "showback"
	}
	owners, _, _ := unstructured.NestedSlice(u.Object, "spec", "owners")
	first := ""
	for _, o := range owners {
		m, ok := o.(map[string]any)
		if !ok {
			continue
		}
		email, _ := m["email"].(string)
		role, _ := m["role"].(string)
		if email == "" {
			continue
		}
		if first == "" {
			first = email
		}
		if role == "owner" {
			f.AdminEmail = email
			break
		}
	}
	if f.AdminEmail == "" {
		f.AdminEmail = first // blank-pending when the roster is empty
	}
	srcs, _, _ := unstructured.NestedSlice(u.Object, "spec", "costSources")
	for _, raw := range srcs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		cs := costSourceSpec{}
		cs.Kind, _ = m["kind"].(string)
		cs.Region, _ = m["region"].(string)
		cs.ProjectID, _ = m["projectId"].(string)
		f.CostSources = append(f.CostSources, cs)
	}
	return f, nil
}

// organizationCustomer finds the billing record of THIS Organization. The
// record of an earlier Organization of the same name is closed first, so the
// name reads as never synced (ErrNotFound); one that cannot be decided is
// reported on the record and left exactly as it is.
func (s *OrgSync) organizationCustomer(ctx context.Context, f orgFields) (c store.Customer, undecided bool, err error) {
	if c, err = s.Repo.GetCustomerBySlug(ctx, f.Slug); err != nil {
		return c, false, err
	}
	switch c.CompareOrganization(f.Identity) {
	case store.IdentityOther:
		// ErrNotFound: another replica closed it between the two calls. Then
		// the name is free; a record that still holds it was not closed.
		if err := s.Repo.CloseOrganizationCustomer(ctx, c.ID); err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				return c, false, fmt.Errorf("close the customer of the earlier Organization: %w", err)
			}
			if held, gerr := s.Repo.GetCustomerBySlug(ctx, f.Slug); gerr == nil && held.ID == c.ID {
				return c, false, fmt.Errorf("the customer of the earlier Organization still holds the name %s", f.Slug)
			}
		}
		slog.Info("openova adapter: the name belongs to a new Organization; the earlier one's customer is closed and kept", "org", f.Slug, "customer", c.ID)
		return store.Customer{}, false, store.ErrNotFound
	case store.IdentityUndecided:
		if err := s.Repo.MarkOrganizationUndecided(ctx, c, f.Identity); err != nil {
			return c, false, fmt.Errorf("record the undecided Organization: %w", err)
		}
		slog.Warn("openova adapter: the customer of this name cannot be shown to be this Organization's; nothing is metered until a sovereign-admin decides on the customer's page", "org", f.Slug, "customer", c.ID)
		return c, true, nil
	}
	if err := s.Repo.AdoptOrganizationIdentity(ctx, c, f.Identity); err != nil {
		return c, false, fmt.Errorf("record the Organization's identity: %w", err)
	}
	return c, false, nil
}

// SyncOrganization upserts the customer + sources for one Organization CR.
func (s *OrgSync) SyncOrganization(ctx context.Context, u *unstructured.Unstructured) error {
	f, err := readOrg(u)
	if err != nil {
		return err
	}
	s.trackDecision(ctx, u, f.Slug)
	if f.Internal {
		return s.syncInternalOrganization(ctx, f)
	}
	// spec.planSlug sizes the boundary and IS the plan; spec.commerce.
	// packageSKU is the package the order says it bought. When the two
	// disagree the plan slug wins and the disagreement is said once per sync
	// — never corrected here, because the controller's quota is rendered
	// from the plan slug and the bill must follow the same number.
	if sku := f.Commerce.PackageSKU; sku != "" && !strings.EqualFold(store.PlanSKU(f.PlanSlug), sku) {
		slog.Warn("openova adapter: spec.commerce.packageSKU disagrees with spec.planSlug; the plan slug stays the plan", "org", f.Slug, "plan", f.PlanSlug, "package_sku", sku, "order", f.Commerce.OrderID)
	}
	// The two platform rate cards, one per billing shape: the plans book
	// prices the plan.<slug> line a sized Organization carries, the
	// pay-per-use book prices the k8s.* meters a flexi Organization carries
	// instead. Both are ensured on every sync (one indexed lookup by name
	// each) so a book the operator removed comes back on the next event; a
	// failure here is logged and leaves the source on whatever book it
	// already had rather than blocking the customer itself.
	books := s.ensurePlatformBooks(ctx, f.Slug)
	resumed := false
	c, undecided, err := s.organizationCustomer(ctx, f)
	switch {
	case undecided:
		return nil
	case errors.Is(err, store.ErrNotFound):
		c, err = s.Repo.CreateCustomer(ctx, store.CustomerInput{
			Slug:        f.Slug,
			Name:        f.DisplayName,
			AdminEmail:  f.AdminEmail,
			Kind:        "organization",
			OrgSlug:     f.Slug,
			BillingMode: f.BillingMode,
			PlanSlug:    f.PlanSlug,

			Organization: f.Identity,
		})
		if err != nil {
			return fmt.Errorf("create customer: %w", err)
		}
		if err := s.Repo.SetCustomerStatus(ctx, c.ID, "active"); err != nil {
			return fmt.Errorf("activate customer: %w", err)
		}
		if f.Commerce.Present {
			// Provenance of the purchase. The store has no free field on
			// the customer or its Source for an order id, so the order is
			// recorded here, once, when the customer first appears.
			slog.Info("openova adapter: organization synced as new customer", "org", f.Slug, "customer", c.ID, "billing_mode", f.BillingMode, "plan", f.PlanSlug, "plan_from_package", f.PlanFromPackage, "package_sku", f.Commerce.PackageSKU, "price_source", f.Commerce.PriceSource, "order", f.Commerce.OrderID)
		} else {
			slog.Info("openova adapter: organization synced as new customer", "org", f.Slug, "customer", c.ID, "billing_mode", f.BillingMode, "plan", f.PlanSlug)
		}
	case err != nil:
		return fmt.Errorf("get customer: %w", err)
	default:
		p := store.CustomerPatch{}
		changed := false
		if c.Name != f.DisplayName {
			p.Name, changed = &f.DisplayName, true
		}
		if f.AdminEmail != "" && !strings.EqualFold(c.AdminEmail, f.AdminEmail) {
			p.AdminEmail, changed = &f.AdminEmail, true
		}
		// DESIGN.md §8: billing_mode is now DERIVED from the commercial
		// fields, and CustomerInput/CustomerPatch translate this legacy
		// value through store.CommercialFromBillingMode — the same mapping
		// the migration used. Comparing the derived value keeps the CR
		// authoritative over the coarse mode while leaving a finer operator
		// choice inside it (stripe gateway vs bank transfer) alone.
		if c.BillingMode != f.BillingMode {
			p.BillingMode, changed = &f.BillingMode, true
		}
		if c.OrgSlug == nil || *c.OrgSlug != f.Slug {
			p.OrgSlug, changed = &f.Slug, true
		}
		if c.PlanSlug != f.PlanSlug {
			p.PlanSlug, changed = &f.PlanSlug, true
		}
		if changed {
			if c, err = s.Repo.UpdateCustomer(ctx, c.ID, p); err != nil {
				return fmt.Errorf("update customer: %w", err)
			}
		}
		// On every sync: a payment can make a closed customer active first.
		if err := s.Repo.ReopenCustomer(ctx, c.ID); err != nil {
			return fmt.Errorf("reopen customer: %w", err)
		}
		if c.Status != "active" {
			// The CR exists (again) — a suspended or pending customer
			// resumes; its history was kept across the suspension.
			resumed = c.Status == "suspended"
			if err := s.Repo.SetCustomerStatus(ctx, c.ID, "active"); err != nil {
				return fmt.Errorf("reactivate customer: %w", err)
			}
		}
	}

	// The Organization's owner is the customer-owner of its customer
	// (DESIGN.md §10): one idempotent grant on every sync, so an owner who
	// signs in at the Sovereign SSO lands on its own costs with no invite. A
	// binding is only ever ADDED here — a previous owner, or anyone the
	// operator granted, keeps access until it is revoked through the Users
	// tab or the access API; the sync is not the place that takes access
	// away. A failure is logged and does not fail the sync: the customer's
	// billing does not depend on who may read it.
	if f.AdminEmail != "" {
		if _, err := s.Repo.UpsertRoleBinding(ctx, store.RoleBinding{SubjectEmail: f.AdminEmail, Role: store.RoleCustomerOwner, ScopeKind: store.ScopeKindCustomer, CustomerID: &c.ID, GrantedBy: "org-sync"}); err != nil {
			slog.Warn("openova adapter: owner binding not granted; the customer still syncs", "org", f.Slug, "customer", c.ID, "email", f.AdminEmail, "error", err)
		}
	}

	// The per-Organization platform source (one auto-created; the platform
	// collector writes into it). Nothing external to verify — it is marked
	// verified so `collecting` reads true. Bookless → the plan book; an
	// explicit assignment (any platform book, including a clone the operator
	// negotiated) is never touched.
	src, _, err := s.Repo.UpsertSource(ctx, c.ID, SourceKindOrg, "", f.Slug)
	if err != nil {
		return fmt.Errorf("upsert platform source: %w", err)
	}
	// A disabled source stays disabled: a resync must never undo the
	// operator's decommission.
	if src.Status != "verified" && src.Status != store.StatusDisabled {
		if err := s.Repo.SetSourceVerified(ctx, src.ID, ""); err != nil {
			return fmt.Errorf("verify platform source: %w", err)
		}
	}
	if err := s.assignPlatformBook(ctx, f, src, books); err != nil {
		return err
	}
	if resumed {
		// A suspended Organization had no pods and paid no plan; the
		// collector recomputes from the source's collection stamp, so
		// moving the stamp to the resume instant keeps the suspended gap
		// out of the ledger instead of billing the plan across it.
		if err := s.Repo.SetSourceCollected(ctx, src.ID, s.now()); err != nil {
			return fmt.Errorf("stamp platform source on resume: %w", err)
		}
		slog.Info("openova adapter: organization resumed; platform collection restarts now", "org", f.Slug, "customer", c.ID)
	}
	// What the order bought, attached to the Source now that it is on its
	// book and its customer is on its plan — both of which SetSourceAddons
	// checks every key against. Never a sync failure.
	s.attachCommerce(ctx, f, c, src)
	s.attachOverage(ctx, f, c, src)
	s.attachPrepaid(ctx, f, c, src)

	for _, cs := range f.CostSources {
		if err := s.syncCostSource(ctx, c, f.Slug, cs); err != nil {
			slog.Warn("openova adapter: cost source sync failed; continuing with the next one", "org", f.Slug, "project", cs.ProjectID, "error", err)
		}
	}
	return nil
}

// managedBook is one of the two platform rate cards the sync owns, in the
// order they are ensured.
type managedBook struct {
	Name   string
	Ensure func(context.Context) (store.PriceBook, bool, error)
}

func (s *OrgSync) managedBooks() []managedBook {
	return []managedBook{
		{Name: store.PlanBookName, Ensure: s.Repo.EnsurePlanBook},
		{Name: store.PAYGBookName, Ensure: s.Repo.EnsurePAYGBook},
	}
}

// platformBooks maps each managed book's name to its id. A name is absent
// when that book could not be ensured this pass.
type platformBooks map[string]string

// ensurePlatformBooks creates whichever of the two managed rate cards is
// missing and returns their ids. A book that cannot be ensured is logged and
// left out: the next sync tries again, and in the meantime a source keeps the
// book it already has rather than losing its rates.
func (s *OrgSync) ensurePlatformBooks(ctx context.Context, org string) platformBooks {
	out := platformBooks{}
	for _, b := range s.managedBooks() {
		pb, created, err := b.Ensure(ctx)
		if err != nil {
			slog.Warn("openova adapter: platform price book unavailable; the source keeps the book it has", "org", org, "book", b.Name, "error", err)
			continue
		}
		if created {
			slog.Info("openova adapter: platform price book created", "book", pb.Name, "id", pb.ID, "items", len(pb.Items))
		}
		if pb.Scope != store.LayerPlatform {
			// A book of the wrong scope can never be assigned to a platform
			// source (SetSourcePriceBook refuses it), and returning that
			// error here would wedge the whole Organization sync on every
			// event. Skip the book instead and name the fix: the source
			// keeps whatever it has, and everything else about the
			// Organization still syncs.
			slog.Warn("openova adapter: platform price book has the wrong scope and cannot be assigned; set its scope to platform", "book", pb.Name, "id", pb.ID, "scope", pb.Scope)
			continue
		}
		out[b.Name] = pb.ID
	}
	return out
}

// holds reports whether id is one of the managed books.
func (p platformBooks) holds(id string) bool {
	for _, v := range p {
		if v == id {
			return true
		}
	}
	return false
}

// assignPlatformBook points an Organization's platform source at the rate
// card its plan calls for: the plans book for a sized plan (and for an
// unknown or absent one, the fallback that was always there), the
// pay-per-use book for flexi. This is the whole of "never double charge" on
// the assignment side — a source can only ever be on ONE book, so a sized
// Organization is on the book where its meters carry no rate, and a flexi
// Organization is on the book where nothing prices a plan line it never
// emits.
//
// Three cases, in order:
//
//   - No book yet: assign the one the plan calls for.
//   - On the OTHER managed book: the Organization changed plan between flexi
//     and a sized plan, so re-point it. Without this the bill would not
//     follow the plan change.
//   - On any other book: an operator put it there — a negotiated clone, say —
//     and it is never touched.
func (s *OrgSync) assignPlatformBook(ctx context.Context, f orgFields, src store.CostSource, books platformBooks) error {
	name := store.BookForPlan(f.PlanSlug)
	want := books[name]
	if want == "" {
		return nil // not ensured this pass; the next sync assigns it
	}
	if src.PriceBookID != nil {
		if *src.PriceBookID == want {
			return nil
		}
		if !books.holds(*src.PriceBookID) {
			return nil // the operator chose this book; a resync does not overrule it
		}
	}
	if err := s.Repo.SetSourcePriceBook(ctx, src.ID, want); err != nil {
		return fmt.Errorf("assign the %q book to the platform source: %w", name, err)
	}
	slog.Info("openova adapter: platform source assigned its plan's price book", "org", f.Slug, "source", src.ID, "plan", f.PlanSlug, "book", name, "id", want)
	return nil
}

// attachCommerce attaches the Organization's platform Source to the add-ons
// its order bought (#6971 item 8, DESIGN.md §22.9). Every SKU in
// spec.commerce.addons[] is mapped to the feature whose add-on SKU it is, and
// the Source's add-on set is replaced with those feature keys — ONLY when the
// resolved set differs from what the Source already has, so a resync writes
// nothing when nothing changed.
//
// The rule that keeps the console authoritative: an Organization whose block
// is absent, or whose addons list is absent or empty, drives NOTHING here —
// the add-ons a sovereign-admin set by hand through
// PUT /customers/{id}/sources/{sid}/addons stay exactly as they are. Only an
// explicit, non-empty spec.commerce.addons replaces the set. The same holds
// when none of the listed SKUs names a feature: there is nothing to apply, so
// nothing is written.
//
// An order that changed the purchase of an Organization that exists says the
// whole purchase, so its empty list does mean something: the customer gave up
// the last add-on, and it is billed no longer.
//
// Failures are WARNs, never a sync failure — the customer and its Source have
// already synced and billing must not hinge on an add-on. A SKU no feature
// carries is skipped and the rest applied. A key the store refuses — the
// package includes the feature already (redundant), does not offer it, or the
// Source is not yet on a book — is logged with the store's own sentence; the
// store's write is all-or-nothing, so the Source keeps the add-ons it had and
// the hourly resync tries again once the matrix or the plan has been fixed.
func (s *OrgSync) attachCommerce(ctx context.Context, f orgFields, c store.Customer, src store.CostSource) {
	cm := f.Commerce
	if len(cm.Addons) == 0 {
		if !cm.LaterOrder || len(src.Addons) == 0 {
			return
		}
		if _, err := s.Repo.SetSourceAddons(ctx, src.ID, nil); err != nil {
			slog.Warn("openova adapter: add-ons given up by a later order not taken off; the customer and its Source still sync", "org", f.Slug, "customer", c.ID, "source", src.ID, "addons", src.Addons, "order", cm.OrderID, "error", err)
			return
		}
		slog.Info("openova adapter: a later order gave up every add-on", "org", f.Slug, "customer", c.ID, "source", src.ID, "addons", src.Addons, "order", cm.OrderID)
		return
	}
	features, err := s.Repo.ListFeatures(ctx)
	if err != nil {
		slog.Warn("openova adapter: features unavailable; the order's add-ons are not attached this sync", "org", f.Slug, "customer", c.ID, "addon_skus", cm.Addons, "error", err)
		return
	}
	bySKU := map[string]store.Feature{}
	for _, ft := range features {
		if ft.AddonSKU == "" {
			continue
		}
		// Matrix order (sort order, then key) is the store's order, so a SKU
		// two features share resolves to the same one every sync.
		if _, dup := bySKU[ft.AddonSKU]; !dup {
			bySKU[ft.AddonSKU] = ft
		}
	}
	var want []string
	for _, sku := range cm.Addons {
		ft, ok := bySKU[sku]
		if !ok {
			slog.Warn("openova adapter: add-on SKU names no feature; skipped, the rest are applied", "org", f.Slug, "customer", c.ID, "addon_sku", sku, "order", cm.OrderID)
			continue
		}
		want = append(want, ft.Key)
	}
	if len(want) == 0 {
		return
	}
	if sameKeySet(src.Addons, want) {
		return
	}
	updated, err := s.Repo.SetSourceAddons(ctx, src.ID, want)
	if err != nil {
		slog.Warn("openova adapter: add-ons not attached; the customer and its Source still sync", "org", f.Slug, "customer", c.ID, "source", src.ID, "plan", f.PlanSlug, "addon_skus", cm.Addons, "features", want, "order", cm.OrderID, "error", err)
		return
	}
	slog.Info("openova adapter: platform source attached to the Organization's order", "org", f.Slug, "customer", c.ID, "source", src.ID, "plan", f.PlanSlug, "package_sku", cm.PackageSKU, "addons", updated.Addons, "price_source", cm.PriceSource, "order", cm.OrderID)
}

// attachOverage sets the Organization's platform Source to the overage mode
// its order chose (DESIGN.md §22.11): capped or grow, the grow ceiling and
// the spend limit, through SetSourceOverage — the console's own write, with
// the same refusals — and ONLY when the Source does not already carry it, so
// a resync writes nothing. An Organization whose block names no mode drives
// nothing: a mode a sovereign-admin set by hand stays. A refusal (the package
// does not offer grow, a ceiling outside the package's range) is a WARN
// carrying the store's sentence, never a sync failure.
func (s *OrgSync) attachOverage(ctx context.Context, f orgFields, c store.Customer, src store.CostSource) {
	cm := f.Commerce
	if cm.OverageMode == "" {
		return
	}
	var spend *store.Decimal
	var ceiling *store.GrowCeiling
	if cm.OverageMode == store.OverageModeGrow {
		spend, ceiling = cm.SpendLimitMonth, cm.GrowCeiling
	}
	if store.SameOverage(src, cm.OverageMode, ceiling, spend) {
		return
	}
	updated, err := s.Repo.SetSourceOverage(ctx, src.ID, store.OverageInput{Mode: cm.OverageMode, Ceiling: ceiling, SpendLimitMonth: spend})
	if err != nil {
		slog.Warn("openova adapter: overage mode not set; the customer and its Source still sync", "org", f.Slug, "customer", c.ID, "source", src.ID, "plan", f.PlanSlug, "overage_mode", cm.OverageMode, "order", cm.OrderID, "error", err)
		return
	}
	slog.Info("openova adapter: platform source set to the Organization's overage mode", "org", f.Slug, "customer", c.ID, "source", src.ID, "overage_mode", updated.OverageMode, "grow_ceiling", updated.GrowCeiling, "spend_limit_month", updated.SpendLimitMonth, "order", cm.OrderID)
}

// attachPrepaid records on the Organization's platform Source what its
// checkouts collected, so the statements credit it and the package is never
// charged twice (DESIGN.md §22.11): the payments the Organization lists, and
// that of its commerce block (spec.commerce.prepaidAmount) when the list does
// not hold it. Each is written once; a refusal is a WARN, never a sync failure.
func (s *OrgSync) attachPrepaid(ctx context.Context, f orgFields, c store.Customer, src store.CostSource) {
	cm := f.Commerce
	payments := cm.Payments
	if cm.PrepaidAmount != nil && !slices.ContainsFunc(payments, func(p orderPayment) bool { return p.Order == cm.OrderID }) {
		payments = append(slices.Clone(payments), orderPayment{Order: cm.OrderID, Amount: *cm.PrepaidAmount, First: !cm.LaterOrder})
	}
	for _, p := range payments {
		if p.First {
			s.attachFirstPayment(ctx, f, c, src, p)
			continue
		}
		// The first order's amount stays on the Source: its first statement
		// may still be to come.
		recorded, err := s.Repo.RecordSourcePayment(ctx, src.ID, p.Order, p.Amount, time.Now())
		switch {
		case err != nil:
			slog.Warn("openova adapter: payment of a later order not recorded; the customer and its Source still sync", "org", f.Slug, "customer", c.ID, "source", src.ID, "prepaid_amount", p.Amount, "order", p.Order, "error", err)
		case recorded:
			slog.Info("openova adapter: platform source records the payment of a later order", "org", f.Slug, "customer", c.ID, "source", src.ID, "prepaid_amount", p.Amount, "order", p.Order)
		}
	}
}

// attachFirstPayment writes the amount of the order the Organization was
// created from onto the Source, unless the Source carries the same figure.
func (s *OrgSync) attachFirstPayment(ctx context.Context, f orgFields, c store.Customer, src store.CostSource, p orderPayment) {
	if src.PrepaidAmount != nil {
		have, ok1 := new(big.Rat).SetString(string(*src.PrepaidAmount))
		want, ok2 := new(big.Rat).SetString(string(p.Amount))
		if ok1 && ok2 && have.Cmp(want) == 0 {
			return
		}
	}
	if err := s.Repo.SetSourcePrepaid(ctx, src.ID, p.Amount); err != nil {
		slog.Warn("openova adapter: prepaid amount not recorded; the customer and its Source still sync", "org", f.Slug, "customer", c.ID, "source", src.ID, "prepaid_amount", p.Amount, "order", p.Order, "error", err)
		return
	}
	slog.Info("openova adapter: platform source records the checkout's prepaid amount", "org", f.Slug, "customer", c.ID, "source", src.ID, "prepaid_amount", p.Amount, "order", p.Order)
}

// sameKeySet reports whether two key lists name the same set, whatever their
// order (the Source lists its add-ons in matrix order, the CR in cart order).
func sameKeySet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, k := range a {
		set[k] = true
	}
	for _, k := range b {
		if !set[k] {
			return false
		}
	}
	return len(set) == len(b)
}

// syncInternalOrganization handles the Sovereign's OWN Organization
// (spec.kind = internal), which is not a customer (DESIGN.md §2): it tells
// the platform collector which slug carries the overhead line (#6850),
// retires the customer an earlier version synced it as — the customer stays
// as a plain external one with its cloud sources, its openova-org source
// becomes the internal source — and ensures the internal openova-platform
// source exists (customer NULL, internal, verified) for the collector to
// write the Sovereign's footprint to.
func (s *OrgSync) syncInternalOrganization(ctx context.Context, f orgFields) error {
	if s.OverheadSink != nil {
		s.OverheadSink.SetOverheadOrg(f.Slug)
	}
	c, err := s.Repo.GetCustomerBySlug(ctx, f.Slug)
	switch {
	case err == nil && c.Kind == "organization":
		if err := s.Repo.RetireOrganizationCustomer(ctx, c.ID); err != nil {
			return fmt.Errorf("retire the Sovereign's own Organization customer %s: %w", f.Slug, err)
		}
		slog.Info("openova adapter: the Sovereign's own Organization is not a customer; its customer row is now a plain external customer and its platform source the internal source", "org", f.Slug, "customer", c.ID)
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("get customer: %w", err)
	}
	src, created, err := s.Repo.EnsureInternalSource(ctx, f.Slug)
	if err != nil {
		return fmt.Errorf("ensure internal platform source: %w", err)
	}
	if created {
		slog.Info("openova adapter: internal platform source created for the Sovereign's own footprint", "org", f.Slug, "source", src.ID)
	}
	return nil
}

// syncCostSource mirrors one spec.costSources[] entry into a cost_sources
// row. The row stays pending until its read-only credential is entered
// through the engine's API (POST /api/v1/sources/{id}/credential) or its
// console, which seal it with the engine's own key (ADR-0014 D8a). The sync
// never reads a Kubernetes Secret.
//
// The kind is one a registered collector serves (collector.Get). The
// adapter's own kinds are the sync's to create, never declared. Any other
// kind the definition admits (a name of its pattern) is kept as a row marked
// failed with "unknown source kind", so the operator sees the declaration
// instead of it vanishing.
func (s *OrgSync) syncCostSource(ctx context.Context, c store.Customer, slug string, cs costSourceSpec) error {
	region := strings.TrimSpace(cs.Region)
	projectID := strings.TrimSpace(cs.ProjectID)
	if adapterKind(cs.Kind) {
		return fmt.Errorf("unsupported cost source kind %q", cs.Kind)
	}
	if _, known := collector.Get(cs.Kind); !known {
		src, _, err := s.Repo.UpsertSource(ctx, c.ID, cs.Kind, region, projectID)
		if err != nil {
			return fmt.Errorf("upsert source: %w", err)
		}
		if err := s.Repo.SetSourceFailed(ctx, src.ID, unknownSourceKind); err != nil {
			return fmt.Errorf("mark source failed: %w", err)
		}
		slog.Warn("openova adapter: declared cost source of a kind no collector serves; marked failed", "org", slug, "kind", cs.Kind, "source", src.ID)
		return nil
	}
	if region == "" || projectID == "" {
		return errors.New("cost source needs region and projectId")
	}
	_, created, err := s.Repo.UpsertSource(ctx, c.ID, cs.Kind, region, projectID)
	if err != nil {
		return fmt.Errorf("upsert source: %w", err)
	}
	if created {
		slog.Info("openova adapter: declared cost source registered; it stays pending until its credential is entered", "org", slug, "region", region, "project", projectID)
	}
	return nil
}

// unknownSourceKind is the error a declared source of a kind no collector
// serves is marked failed with.
const unknownSourceKind = "unknown source kind"

// adapterKind reports whether kind is one of the kinds this adapter creates
// itself (the Organization's platform source, the Sovereign's internal one,
// a namespace).
func adapterKind(kind string) bool {
	switch kind {
	case store.SourceKindOrg, store.SourceKindPlatform, store.SourceKindNamespace:
		return true
	}
	return false
}

// SuspendOrganization marks the customer of a deleted Organization
// closed and suspended, also when it was suspended before for an unpaid
// invoice. Deletion never deletes — statements and the usage ledger are
// billing history. The Sovereign's own Organization has no customer.
func (s *OrgSync) SuspendOrganization(ctx context.Context, u *unstructured.Unstructured) error {
	f, err := readOrg(u)
	if err != nil {
		return err
	}
	if f.Internal {
		return nil
	}
	c, err := s.Repo.GetCustomerBySlug(ctx, f.Slug)
	if errors.Is(err, store.ErrNotFound) {
		return nil // never synced; nothing to suspend
	}
	if err != nil {
		return err
	}
	marked, err := s.Repo.MarkOrganizationDeleted(ctx, c, f.Identity)
	if err != nil {
		return err
	}
	if !marked {
		slog.Info("openova adapter: the deleted Organization is not the one this customer belongs to; nothing changes", "org", f.Slug, "customer", c.ID)
		return nil
	}
	// The closing date, kept from the first deletion seen: the erasure of the
	// record's people counts from it (erasure.go).
	if err := s.Repo.CloseCustomer(ctx, c.ID); err != nil {
		return err
	}
	slog.Info("openova adapter: organization deleted; customer suspended (history kept)", "org", f.Slug, "customer", c.ID)
	return nil
}
