package handlers

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"time"

	"github.com/openova-io/openova/core/services/catalog/store"
)

// SeedIfEmpty checks whether the apps collection is empty and, if so,
// populates the database with default catalog data.
// It also ensures all expected add-ons exist (upserts missing ones).
func (h *Handler) SeedIfEmpty(ctx context.Context) {
	apps, err := h.Store.ListApps(ctx)
	if err != nil {
		slog.Error("seed: failed to check apps", "error", err)
		return
	}

	if len(apps) > 0 {
		slog.Info("seed: catalog already populated, checking migrations")
		h.migrateAppsTo27(ctx)
		h.dedupBySlug(ctx)
		h.seedMissingAddOns(ctx)
		h.migratePlans(ctx)
		h.seedMissingSandboxPlans(ctx)
		h.seedSystemApps(ctx)
		h.migrateAppDependencies(ctx)
		h.migrateAppDeployable(ctx)
		h.migrateAppPublished(ctx)
		return
	}

	slog.Info("seed: catalog is empty, seeding default data")
	h.seedAllData(ctx)

	// D27 fix (2026-05-17 t138 bug fix): on FRESH seed the rows are inserted
	// with zero-value Bool fields — Published=false, Deployable=false.
	// Marketplace storefront filters with ?published=true so it sees [],
	// and the UI renders a blank app grid. Founder caught on t136:
	// "https://marketplace.t136.../apps/ — list of applications are blank".
	//
	// The migrations that flip these to the expected defaults were ONLY
	// being called on the "already populated" path. Call them after
	// seedAllData so a fresh Sovereign + marketplace.enabled=true renders
	// every row of storefront.generated.json published+deployable out of the box.
	h.seedSystemApps(ctx)
	h.migrateAppDeployable(ctx)
	h.migrateAppPublished(ctx)
}

// seedAllData inserts the complete catalog: apps, industries, plans, addons, bundles.
func (h *Handler) seedAllData(ctx context.Context) {
	now := time.Now().UTC()

	// -----------------------------------------------------------------------
	// Apps — the rows of storefront.generated.json, one per sold Blueprint
	// -----------------------------------------------------------------------
	seedApps := seedAppRows(now)

	for i := range seedApps {
		if err := h.Store.CreateApp(ctx, &seedApps[i]); err != nil {
			slog.Error("seed: failed to create app", "slug", seedApps[i].Slug, "error", err)
		}
	}
	slog.Info("seed: created apps", "count", len(seedApps))

	// -----------------------------------------------------------------------
	// Industries
	// -----------------------------------------------------------------------
	seedIndustries := []store.Industry{
		{Slug: "restaurant", Name: "Restaurant", Emoji: "\U0001F37D", Description: "Restaurants, cafes, and food service businesses", DisplayOrder: 1, SuggestedApps: []string{"wordpress", "cal-com", "chatwoot", "invoiceshelf", "umami"}, BundleID: "starter-pack"},
		{Slug: "retail", Name: "Retail", Emoji: "\U0001F6D2", Description: "Shops, e-commerce, and retail businesses", DisplayOrder: 2, SuggestedApps: []string{"erpnext", "medusa", "chatwoot", "invoiceshelf", "umami"}, BundleID: "business-suite"},
		{Slug: "legal", Name: "Legal", Emoji: "\u2696\uFE0F", Description: "Law firms and legal services", DisplayOrder: 3, SuggestedApps: []string{"nextcloud", "bookstack", "vaultwarden", "cal-com", "stalwart-mail"}, BundleID: "business-suite"},
		{Slug: "healthcare", Name: "Healthcare", Emoji: "\U0001FA7A", Description: "Clinics, hospitals, and healthcare providers", DisplayOrder: 4, SuggestedApps: []string{"nextcloud", "cal-com", "rocket-chat", "jitsi-meet", "vaultwarden"}, BundleID: "comms-hub"},
		{Slug: "education", Name: "Education", Emoji: "\U0001F393", Description: "Schools, universities, and training centers", DisplayOrder: 5, SuggestedApps: []string{"nextcloud", "bookstack", "jitsi-meet", "plane", "rocket-chat"}, BundleID: "comms-hub"},
		{Slug: "finance", Name: "Finance", Emoji: "\U0001F4B0", Description: "Banks, insurance, and financial services", DisplayOrder: 6, SuggestedApps: []string{"erpnext", "vaultwarden", "nocodb", "umami", "stalwart-mail"}, BundleID: "business-suite"},
		{Slug: "real-estate", Name: "Real Estate", Emoji: "\U0001F3E0", Description: "Property management and real estate agencies", DisplayOrder: 7, SuggestedApps: []string{"twenty", "wordpress", "cal-com", "chatwoot", "invoiceshelf"}, BundleID: "starter-pack"},
		{Slug: "technology", Name: "Technology", Emoji: "\U0001F4BB", Description: "Software companies and tech startups", DisplayOrder: 8, SuggestedApps: []string{"gitea", "uptime-kuma", "plane", "librechat", "dify"}, BundleID: "business-suite"},
		{Slug: "manufacturing", Name: "Manufacturing", Emoji: "\U0001F3ED", Description: "Factories, production, and supply chain", DisplayOrder: 9, SuggestedApps: []string{"erpnext", "nocodb", "nextcloud", "uptime-kuma", "bookstack"}, BundleID: "business-suite"},
		{Slug: "creative-agency", Name: "Creative Agency", Emoji: "\U0001F3A8", Description: "Design studios, marketing agencies, and creative firms", DisplayOrder: 10, SuggestedApps: []string{"nextcloud", "rocket-chat", "wordpress", "immich", "cal-com"}, BundleID: "comms-hub"},
	}

	for i := range seedIndustries {
		if err := h.Store.CreateIndustry(ctx, &seedIndustries[i]); err != nil {
			slog.Error("seed: failed to create industry", "slug", seedIndustries[i].Slug, "error", err)
		}
	}
	slog.Info("seed: created industries", "count", len(seedIndustries))

	// -----------------------------------------------------------------------
	// Plans
	// -----------------------------------------------------------------------
	seedPlans := seedPlanRows()

	for i := range seedPlans {
		if err := h.Store.CreatePlan(ctx, &seedPlans[i]); err != nil {
			slog.Error("seed: failed to create plan", "slug", seedPlans[i].Slug, "error", err)
		}
	}
	slog.Info("seed: created plans", "count", len(seedPlans))

	// -----------------------------------------------------------------------
	// Add-Ons
	// -----------------------------------------------------------------------
	seedAddOns := expectedAddOns()

	for i := range seedAddOns {
		if err := h.Store.CreateAddOn(ctx, &seedAddOns[i]); err != nil {
			slog.Error("seed: failed to create addon", "slug", seedAddOns[i].Slug, "error", err)
		}
	}
	slog.Info("seed: created addons", "count", len(seedAddOns))

	// -----------------------------------------------------------------------
	// Bundles
	// -----------------------------------------------------------------------
	seedBundles := []store.Bundle{
		{Slug: "starter-pack", Name: "Starter Pack", Tagline: "Everything you need to get online", Apps: []string{"wordpress", "stalwart-mail", "chatwoot", "cal-com", "umami"}, Discount: 10, RecommendedSize: "s"},
		{Slug: "comms-hub", Name: "Comms Hub", Tagline: "Unified team communication", Apps: []string{"rocket-chat", "jitsi-meet", "stalwart-mail", "cal-com", "nextcloud"}, Discount: 15, RecommendedSize: "m"},
		{Slug: "business-suite", Name: "Business Suite", Tagline: "Complete business operations stack", Apps: []string{"erpnext", "twenty", "nextcloud", "invoiceshelf", "plane", "nocodb", "bookstack"}, Discount: 20, RecommendedSize: "l"},
	}

	for i := range seedBundles {
		if err := h.Store.CreateBundle(ctx, &seedBundles[i]); err != nil {
			slog.Error("seed: failed to create bundle", "slug", seedBundles[i].Slug, "error", err)
		}
	}
	slog.Info("seed: created bundles", "count", len(seedBundles))

	slog.Info("seed: catalog seeding complete")
}

// packageIncludedFeatures is what EVERY package includes, in the order the
// National Cloud workbook lists them (NC-OO-Pricing.xlsx, Packages sheet,
// 2026-06-28). Nothing here is invented: no user counts, no SLA figures, no
// support tiers beyond what the sheet names.
var packageIncludedFeatures = []string{
	"Applications",
	"Databases",
	"Mail server (unlimited accounts)",
	"Unlimited free SSL",
	"SSO",
	"Standard DDoS protection",
	"Malware scanner",
	"Web application firewall",
	"24/7 customer support",
}

// packageXLFeatures is what XL includes on top of packageIncludedFeatures.
var packageXLFeatures = []string{
	"Backup",
	"AI SEO ready",
	"AI website builder",
	"Domain",
}

func withXLFeatures() []string {
	out := make([]string, 0, len(packageIncludedFeatures)+len(packageXLFeatures))
	out = append(out, packageIncludedFeatures...)
	return append(out, packageXLFeatures...)
}

// seedPlanRows returns the plan rows a FRESH Sovereign is seeded with, and the
// rows an EXISTING Sovereign is converged onto on every start (upsertSeedPlans).
//
// The numbers are the founder-approved SME packages from the National Cloud
// workbook (NC-OO-Pricing.xlsx, 2026-06-28) \u2014 the same sheet the
// organization-controller's planQuotaTable (core/controllers/organization/
// internal/gitops/manifests.go) takes its headline shapes from: S 1 vCPU /
// 2 GB / 25 GB at 2.490 OMR, M 2 / 4 / 50 at 4.490, L 4 / 8 / 100 at 7.990,
// XL 8 / 16 / 250 at 13.990. Prices are set in baisa (PriceBaisa); the
// decimal price_omr on the wire is derived by NormalizePrice.
//
// Extracted from seedAllData (#5920) to mirror seedAppRows: a pure function
// with no store, so the retired-product assertions in retired_products_test.go
// can read what a fresh Sovereign would actually be sold.
func seedPlanRows() []store.Plan {
	plans := []store.Plan{
		{Slug: "s", Name: "S", Description: "For a first site or a small team", CPU: "1 vCPU", Memory: "2 GB", Storage: "25 GB", PriceBaisa: 2490, Popular: false, SortOrder: 1,
			Features: append([]string(nil), packageIncludedFeatures...)},
		{Slug: "m", Name: "M", Description: "For a growing business", CPU: "2 vCPU", Memory: "4 GB", Storage: "50 GB", PriceBaisa: 4490, Popular: true, SortOrder: 2,
			Features: append([]string(nil), packageIncludedFeatures...)},
		{Slug: "l", Name: "L", Description: "For a busy business running several applications", CPU: "4 vCPU", Memory: "8 GB", Storage: "100 GB", PriceBaisa: 7990, Popular: false, SortOrder: 3,
			Features: append([]string(nil), packageIncludedFeatures...)},
		{Slug: "xl", Name: "XL", Description: "For the largest workloads, with backup and a domain included", CPU: "8 vCPU", Memory: "16 GB", Storage: "250 GB", PriceBaisa: 13990, Popular: false, SortOrder: 4,
			Features: withXLFeatures()},
		// Flexi is retired (founder model 2026-10-10, products/chargeback
		// DESIGN.md §22.11): grow mode on any package is pay as you go above
		// a commitment, and an Organization still on flexi is reconciled as
		// S in grow mode. A fresh Sovereign is not sold it.
	}
	for i := range plans {
		plans[i].NormalizePrice()
	}

	// Sandbox product plans \u2014 PR #1633 added the Sandbox app to seedApps but
	// never wired the matching plan rows, so the marketplace checkout hit
	// "plan_id not found" the moment a customer picked Sandbox. Sandbox plans
	// are product-scoped (ProductSlug="sandbox") and carry IncludedQuotas the
	// orchestrator (#1639) reads via the `openova.io/plan-id` annotation.
	//
	// #5920: Sandbox was RETIRED on 2026-06-30. Its App row is already gone
	// from seedAppRows and seedMissingSandboxPlans already refuses to re-create
	// these tiers on an existing Sovereign \u2014 with the note "retiring the product
	// retires its price list with it". This call site was the other half of that
	// same decision and was left unguarded, so every FRESH Sovereign was still
	// seeded with sandbox-free / sandbox-pro (9 OMR, Popular) / sandbox-ent
	// (49 OMR) and served them on the public GET /catalog/plans.
	//
	// One switch (RetiredAppSlugs) now governs both paths, so un-retiring the
	// product would restore both without a second edit.
	if _, retired := RetiredAppSlugs()["sandbox"]; !retired {
		plans = append(plans, expectedSandboxPlans()...)
	}

	return plans
}

// expectedSandboxPlans returns the canonical set of Sandbox product plans.
// Shared by seedAllData (fresh catalog) and seedMissingSandboxPlans
// (existing Sovereigns whose catalog was populated before PR #1633's
// Sandbox seedApps addition). Three tiers, all ProductSlug="sandbox":
//
//   - sandbox-free (0 OMR) — 1 session, 1 agent, 5 GB, BYOS
//   - sandbox-pro  (9 OMR) — 3 sessions, 6 agents, 50 GB, BYOS (Popular)
//   - sandbox-ent (49 OMR) — unlimited sessions, all agents, 500 GB, BYOS
//
// IncludedQuotas is the contract between catalog and the
// sandbox-orchestrator: the orchestrator stamps `openova.io/plan-id` on
// the Sandbox CR and the controller derives quota.{cpu,memory,storage,
// concurrentSessions} from these named knobs. "0" on concurrent_sessions
// signals unlimited (controller: <=0 means unbounded).
func expectedSandboxPlans() []store.Plan {
	return []store.Plan{
		{
			Slug: "sandbox-free", Name: "Sandbox Free",
			Description: "1 session, 1 agent — bring your own LLM key",
			CPU:         "0.5 vCPU", Memory: "1 GB", Storage: "5 GB",
			PriceBaisa:  0,
			SortOrder:   10,
			ProductSlug: "sandbox",
			Features: []string{
				"1 concurrent session",
				"1 coding agent",
				"5 GB persistent storage",
				"BYOS — bring your own LLM key",
				"Browser TUI + mobile card-stream",
			},
			IncludedQuotas: map[string]string{
				"concurrent_sessions": "1",
				"agents":              "1",
				"storage_gb":          "5",
				"byos":                "true",
				"cpu":                 "500m",
				"memory":              "1Gi",
			},
		},
		{
			Slug: "sandbox-pro", Name: "Sandbox Pro",
			Description: "3 sessions, all 6 agents, 50 GB — for working developers",
			CPU:         "2 vCPU", Memory: "4 GB", Storage: "50 GB",
			PriceBaisa:  9000,
			Popular:     true,
			SortOrder:   11,
			ProductSlug: "sandbox",
			Features: []string{
				"3 concurrent sessions",
				"All 6 agents (Claude Code, Cursor, Qwen, Aider, Opencode, Little-Coder)",
				"50 GB persistent storage",
				"BYOS — bring your own LLM key",
				"openova-sandbox-mcp cluster primitives",
				"Preview deploys at <pr>.<app>.<sb-owner>.<sov>",
			},
			IncludedQuotas: map[string]string{
				"concurrent_sessions": "3",
				"agents":              "6",
				"storage_gb":          "50",
				"byos":                "true",
				"cpu":                 "2",
				"memory":              "4Gi",
			},
		},
		{
			Slug: "sandbox-ent", Name: "Sandbox Ent",
			Description: "Unlimited sessions, all agents, 500 GB — for teams",
			CPU:         "8 vCPU", Memory: "16 GB", Storage: "500 GB",
			PriceBaisa:  49000,
			SortOrder:   12,
			ProductSlug: "sandbox",
			Features: []string{
				"Unlimited concurrent sessions",
				"All 6 agents + custom agent slots",
				"500 GB persistent storage",
				"BYOS — bring your own LLM key",
				"Dedicated org-scoped namespace",
				"Audit logs + SSO",
				"Priority support",
			},
			IncludedQuotas: map[string]string{
				"concurrent_sessions": "0",
				"agents":              "6",
				"storage_gb":          "500",
				"byos":                "true",
				"cpu":                 "8",
				"memory":              "16Gi",
			},
		},
	}
}

// expectedAddOns returns the canonical set of catalog add-ons \u2014 the rows a
// fresh Sovereign is seeded with and an existing one is converged onto
// (upsertSeedAddOns).
//
// Every row is FREE (#6971). The prices these rows used to carry (Daily
// Backup 3 OMR, Dedicated IP 5, Log Management 3, \u2026) were invented: the
// National Cloud workbook (NC-OO-Pricing.xlsx, 2026-06-28) prices add-ons per
// PACKAGE, and those prices live in Catalyst BSS and reach the storefront as
// the `addon.*` SKUs of the public packages document \u2014 the catalog's rows
// are twinned to them by slug (core/marketplace/src/lib/packages.ts
// CATALOG_ADDON_TWINS) and hidden when the document is present. A catalog
// add-on therefore never carries a number, and its description names no
// retention, response time or SLA either. "Priority Support \u2014 4h response
// SLA" is gone with its number: the workbook's support line is "24/7 customer
// support", included on every package (packageIncludedFeatures).
//
// App marks the rows that are applications the Sovereign installs
// (CrowdSec, Trivy, Grafana Loki) rather than commercial
// entitlements; the storefront lists those with the applications.
func expectedAddOns() []store.AddOn {
	return []store.AddOn{
		{Slug: "daily-backup", Name: "Daily Backup", Description: "Automated daily backups of your applications and data", Included: false, Category: "reliability"},
		{Slug: "custom-domain", Name: "Custom Domain", Description: "Bring your own domain \u2014 DNS configuration with automatic TLS", Included: true, Category: "networking"},
		{Slug: "api-access", Name: "API Access", Description: "Full REST API for integration, automation, and custom workflows", Included: false, Category: "developer"},
		{Slug: "dedicated-ip", Name: "Dedicated IP", Description: "Dedicated IPv4 address with reverse DNS (PTR) registration", Included: false, Category: "networking"},
		{Slug: "waf", Name: "Web Application Firewall", Description: "Block attacks before they reach your apps \u2014 OWASP Core Rule Set", Included: true, Category: "security", App: true},
		{Slug: "ips", Name: "Intrusion Prevention", Description: "Community-powered threat intelligence \u2014 CrowdSec", Included: true, Category: "security", App: true},
		{Slug: "vuln-scan", Name: "Vulnerability Scanning", Description: "Find vulnerabilities before attackers do \u2014 Trivy", Included: true, Category: "security", App: true},
		{Slug: "log-management", Name: "Log Management", Description: "Search and analyze all your app logs \u2014 Grafana Loki", Included: false, Category: "monitoring", App: true},
	}
}

// migrateAppsTo27 checks if the catalog has the old set of apps (with slugs like
// "stalwart" instead of "stalwart-mail") and replaces them with the rows of
// storefront.generated.json (the name dates from the 27 hand rows BSS-170 removed).
func (h *Handler) migrateAppsTo27(ctx context.Context) {
	// Check if we already have the correct slugs.
	app, err := h.Store.GetApp(ctx, "stalwart-mail")
	if err != nil {
		slog.Error("seed: failed to check for stalwart-mail", "error", err)
		return
	}
	if app != nil {
		slog.Info("seed: apps already migrated to v2 slugs")
		return
	}

	slog.Info("seed: migrating apps to v2 (the generated storefront rows)")

	// Delete all existing apps.
	existing, err := h.Store.ListApps(ctx)
	if err != nil {
		slog.Error("seed: failed to list apps for migration", "error", err)
		return
	}
	for _, a := range existing {
		if err := h.Store.DeleteApp(ctx, a.ID); err != nil {
			slog.Error("seed: failed to delete old app", "slug", a.Slug, "error", err)
		}
	}

	// Delete all existing industries (they reference old slugs).
	existingInd, err := h.Store.ListIndustries(ctx)
	if err != nil {
		slog.Error("seed: failed to list industries for migration", "error", err)
		return
	}
	for _, ind := range existingInd {
		if err := h.Store.DeleteIndustry(ctx, ind.ID); err != nil {
			slog.Error("seed: failed to delete old industry", "slug", ind.Slug, "error", err)
		}
	}

	// Delete all existing bundles (they reference old slugs).
	existingBun, err := h.Store.ListBundles(ctx)
	if err != nil {
		slog.Error("seed: failed to list bundles for migration", "error", err)
		return
	}
	for _, b := range existingBun {
		if err := h.Store.DeleteBundle(ctx, b.ID); err != nil {
			slog.Error("seed: failed to delete old bundle", "slug", b.Slug, "error", err)
		}
	}

	// Delete all existing plans and addons to avoid duplicates when seedAllData re-creates them.
	existingPlans, _ := h.Store.ListPlans(ctx)
	for _, p := range existingPlans {
		_ = h.Store.DeletePlan(ctx, p.ID)
	}
	existingAddOns, _ := h.Store.ListAddOns(ctx)
	for _, a := range existingAddOns {
		_ = h.Store.DeleteAddOn(ctx, a.ID)
	}

	// Re-seed everything.
	h.seedAllData(ctx)
}

// addonUpserter is the slice of the store upsertSeedAddOns needs, so the
// convergence can be proven against an in-memory store without FerretDB.
type addonUpserter interface {
	ListAddOns(ctx context.Context) ([]store.AddOn, error)
	CreateAddOn(ctx context.Context, a *store.AddOn) error
	UpdateAddOn(ctx context.Context, id string, a *store.AddOn) error
	DeleteAddOn(ctx context.Context, id string) error
}

// seedOwnedAddOnFields is the projection of an add-on row the seed OWNS:
// everything but the row identity. Two rows equal through it need no write.
func seedOwnedAddOnFields(a store.AddOn) store.AddOn {
	a.ID = ""
	a.NormalizePrice()
	return a
}

// upsertSeedAddOns converges the live add-on rows onto `want` BY SLUG: a
// missing slug is created, a row whose seed-owned fields differ (price,
// description, included, category, app) is rewritten under its ID, a row
// that matches is left alone, and a row for a slug the seed no longer
// carries is DELETED — the catalog add-on list is wholly seed-owned (unlike
// the plan ladder, where an operator-created plan is kept). It runs on every
// catalog start (SeedIfEmpty → seedMissingAddOns), so the #6971 change — every
// add-on free, Priority Support withdrawn — reaches an already-seeded
// Sovereign on its next roll. Idempotent on converged rows.
func upsertSeedAddOns(ctx context.Context, s addonUpserter, want []store.AddOn) (created, updated, deleted int, err error) {
	existing, err := s.ListAddOns(ctx)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("list addons: %w", err)
	}
	bySlug := make(map[string]*store.AddOn, len(existing))
	for i := range existing {
		bySlug[existing[i].Slug] = &existing[i]
	}
	wanted := make(map[string]bool, len(want))
	for i := range want {
		w := want[i]
		w.NormalizePrice()
		wanted[w.Slug] = true
		cur, ok := bySlug[w.Slug]
		if !ok {
			if cerr := s.CreateAddOn(ctx, &w); cerr != nil {
				slog.Error("seed: failed to add missing addon", "slug", w.Slug, "error", cerr)
				continue
			}
			created++
			slog.Info("seed: added missing addon", "slug", w.Slug)
			continue
		}
		if reflect.DeepEqual(seedOwnedAddOnFields(*cur), seedOwnedAddOnFields(w)) {
			continue
		}
		next := w
		next.ID = cur.ID
		if uerr := s.UpdateAddOn(ctx, cur.ID, &next); uerr != nil {
			slog.Error("seed: failed to update addon", "slug", w.Slug, "error", uerr)
			continue
		}
		updated++
		slog.Info("seed: updated addon to the seeded row", "slug", w.Slug,
			"price_baisa", fmt.Sprintf("%d -> %d", cur.PriceBaisa, next.PriceBaisa),
			"included", next.Included, "app", next.App)
	}
	for _, a := range existing {
		if wanted[a.Slug] {
			continue
		}
		if derr := s.DeleteAddOn(ctx, a.ID); derr != nil {
			slog.Error("seed: failed to remove stale addon", "slug", a.Slug, "error", derr)
			continue
		}
		deleted++
		slog.Info("seed: removed stale addon", "slug", a.Slug)
	}
	return created, updated, deleted, nil
}

// seedMissingAddOns converges the add-on rows onto expectedAddOns on every
// start (upsertSeedAddOns).
func (h *Handler) seedMissingAddOns(ctx context.Context) {
	created, updated, deleted, err := upsertSeedAddOns(ctx, h.Store, expectedAddOns())
	if err != nil {
		slog.Error("seed: addon convergence failed", "error", err)
		return
	}
	if created > 0 || updated > 0 || deleted > 0 {
		slog.Info("seed: addon convergence complete", "created", created, "updated", updated, "deleted", deleted)
	}
}

// planUpserter is the slice of the store upsertSeedPlans needs, so the
// convergence can be proven against an in-memory store (seed_plans_upsert_test.go)
// without FerretDB.
type planUpserter interface {
	ListPlans(ctx context.Context) ([]store.Plan, error)
	CreatePlan(ctx context.Context, p *store.Plan) error
	UpdatePlan(ctx context.Context, id string, p *store.Plan) error
}

// seedOwnedPlanFields is the projection of a plan row the seed OWNS: every
// field except the row identity (ID) and the operator-wired Stripe price id,
// which the seed never sets and must never erase. Comparing two rows through
// it decides whether an UpdatePlan is needed.
func seedOwnedPlanFields(p store.Plan) store.Plan {
	p.ID = ""
	p.StripePriceID = ""
	p.NormalizePrice()
	if len(p.Features) == 0 {
		p.Features = nil
	}
	if len(p.IncludedQuotas) == 0 {
		p.IncludedQuotas = nil
	}
	return p
}

// upsertSeedPlans converges the live plan rows onto `want` BY SLUG: a slug
// with no row is created; a row whose seed-owned fields differ (price, shape,
// description, features, popularity, order) is rewritten in place, keeping
// its ID (the plan UUID orders and subscriptions are keyed on) and its
// StripePriceID; a row that already matches is left alone. Rows for slugs the
// seed does not know (operator-created plans) are never touched.
//
// It runs on EVERY catalog start (SeedIfEmpty → migratePlans), so a price or
// shape change in seedPlanRows reaches an already-seeded Sovereign on its next
// roll — this is what carries the National Cloud package numbers (#6971) onto
// Sovereigns seeded with the previous ladder. Idempotent: a second pass over
// converged rows writes nothing (created == updated == 0).
func upsertSeedPlans(ctx context.Context, s planUpserter, want []store.Plan) (created, updated int, err error) {
	existing, err := s.ListPlans(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("list plans: %w", err)
	}
	bySlug := make(map[string]*store.Plan, len(existing))
	for i := range existing {
		bySlug[existing[i].Slug] = &existing[i]
	}
	for i := range want {
		w := want[i]
		w.NormalizePrice()
		cur, ok := bySlug[w.Slug]
		if !ok {
			if cerr := s.CreatePlan(ctx, &w); cerr != nil {
				slog.Error("seed: failed to create plan", "slug", w.Slug, "error", cerr)
				continue
			}
			created++
			slog.Info("seed: created plan", "slug", w.Slug, "price_baisa", w.PriceBaisa)
			continue
		}
		if reflect.DeepEqual(seedOwnedPlanFields(*cur), seedOwnedPlanFields(w)) {
			continue
		}
		next := w
		next.ID = cur.ID
		next.StripePriceID = cur.StripePriceID
		if uerr := s.UpdatePlan(ctx, cur.ID, &next); uerr != nil {
			slog.Error("seed: failed to update plan", "slug", w.Slug, "error", uerr)
			continue
		}
		updated++
		slog.Info("seed: updated plan to the seeded row", "slug", w.Slug,
			"price_baisa", fmt.Sprintf("%d -> %d", cur.PriceBaisa, next.PriceBaisa),
			"cpu", fmt.Sprintf("%q -> %q", cur.CPU, next.CPU),
			"memory", fmt.Sprintf("%q -> %q", cur.Memory, next.Memory))
	}
	return created, updated, nil
}

// migratePlans converges an existing Sovereign's plan ladder onto
// seedPlanRows on every start (upsertSeedPlans), after retiring the
// pre-2026 XS tier the ladder no longer carries. It replaced three ad-hoc
// passes (the XS→S/M/L/XL rename, a RAM-ratio fixer and a features
// backfill) that each pinned their own copy of the numbers and could not
// carry a price change: the seed rows are now the single source and every
// seed-owned field converges, not only the ones a past migration remembered.
func (h *Handler) migratePlans(ctx context.Context) {
	existing, err := h.Store.ListPlans(ctx)
	if err != nil {
		slog.Error("seed: failed to list plans for migration", "error", err)
		return
	}
	for _, p := range existing {
		if p.Slug != "xs" {
			continue
		}
		if err := h.Store.DeletePlan(ctx, p.ID); err != nil {
			slog.Error("seed: failed to delete XS plan", "error", err)
		} else {
			slog.Info("seed: deleted XS plan")
		}
	}
	created, updated, err := upsertSeedPlans(ctx, h.Store, seedPlanRows())
	if err != nil {
		slog.Error("seed: plan convergence failed", "error", err)
		return
	}
	if created > 0 || updated > 0 {
		slog.Info("seed: plan convergence complete", "created", created, "updated", updated)
	}
}

// seedMissingSandboxPlans backfills Sandbox product plans on Sovereigns
// whose catalog was already populated when PR #1633 (Sandbox app) and
// this PR (Sandbox plans) landed. Idempotent: each plan slug is GET'd
// first and only inserted when absent. Also patches existing rows whose
// ProductSlug or IncludedQuotas drifted from the canonical set, since
// before this PR the Plan struct didn't even have those fields and any
// hand-inserted sandbox-* row would be missing the quota knobs the
// orchestrator reads.
func (h *Handler) seedMissingSandboxPlans(ctx context.Context) {
	// Sandbox is retired (#5920). This routine ran on EVERY seed pass and
	// re-created any sandbox-* tier that was missing, so taking the product off
	// sale while leaving this active would have quietly restored its priced
	// tiers on the next catalyst-api start. Retiring the product retires its
	// price list with it.
	if _, retired := RetiredAppSlugs()["sandbox"]; retired {
		return
	}
	want := expectedSandboxPlans()
	existing, err := h.Store.ListPlans(ctx)
	if err != nil {
		slog.Error("seed: failed to list plans for sandbox plan migration", "error", err)
		return
	}
	bySlug := make(map[string]*store.Plan, len(existing))
	for i := range existing {
		bySlug[existing[i].Slug] = &existing[i]
	}
	added, patched := 0, 0
	for i := range want {
		cur, ok := bySlug[want[i].Slug]
		if !ok {
			if err := h.Store.CreatePlan(ctx, &want[i]); err != nil {
				slog.Error("seed: failed to create sandbox plan", "slug", want[i].Slug, "error", err)
				continue
			}
			added++
			slog.Info("seed: created missing sandbox plan", "slug", want[i].Slug)
			continue
		}
		// Patch ProductSlug and IncludedQuotas when missing — the
		// catalog ListPlans handler returns them straight into the
		// marketplace plan picker and the sandbox-orchestrator's
		// quota derivation, so absence breaks both paths.
		needPatch := false
		if cur.ProductSlug != "sandbox" {
			cur.ProductSlug = "sandbox"
			needPatch = true
		}
		if len(cur.IncludedQuotas) == 0 {
			cur.IncludedQuotas = want[i].IncludedQuotas
			needPatch = true
		}
		if len(cur.Features) == 0 {
			cur.Features = want[i].Features
			needPatch = true
		}
		if needPatch {
			if err := h.Store.UpdatePlan(ctx, cur.ID, cur); err != nil {
				slog.Error("seed: failed to patch sandbox plan", "slug", cur.Slug, "error", err)
				continue
			}
			patched++
			slog.Info("seed: patched sandbox plan", "slug", cur.Slug)
		}
	}
	if added > 0 || patched > 0 {
		slog.Info("seed: sandbox plan migration complete", "added", added, "patched", patched)
	}
}

// seedSystemApps inserts mysql, postgres, and redis as system catalog apps
// (hidden from the marketplace but selectable as dependencies in the admin UI).
// Idempotent: re-runs every startup and only creates missing entries, and
// promotes any existing entry with the same slug to System=true.
func (h *Handler) seedSystemApps(ctx context.Context) {
	now := time.Now().UTC()
	replicasField := store.ConfigField{Key: "replicas", Label: "Replicas", Type: "int", Default: 1, Min: intPtr(1), Max: intPtr(5), Description: "Number of database instances in the cluster.", Advanced: false}
	diskField := store.ConfigField{Key: "disk_gb", Label: "Storage (GB)", Type: "int", Default: 5, Min: intPtr(1), Max: intPtr(500), Description: "Persistent volume size per replica.", Advanced: false}
	backupField := store.ConfigField{Key: "backups_enabled", Label: "Daily backups", Type: "bool", Default: false, Description: "Enable daily backups to object storage.", Advanced: true}
	// Pillar-3 active-hot-standby (TBD-V17 #2068). When the customer
	// flips active_hot_standby on AND picks distinct primary/replica
	// regions, the provisioning gitops emit the bp-cnpg-pair
	// HelmRelease shape instead of the single-Pod legacy postgres
	// Deployment — primary + replica CNPG Cluster CRs across two
	// regions with synchronous WAL streaming over Cilium ClusterMesh.
	// Default-OFF so every existing customer keeps the historical
	// single-cluster shape with zero regression.
	activeHotStandbyField := store.ConfigField{Key: "active_hot_standby", Label: "Active-hot-standby (multi-region DR)", Type: "bool", Default: false, Description: "Primary + replica Postgres across two regions with synchronous replication. Requires distinct primary_region and replica_region.", Advanced: true}
	primaryRegionField := store.ConfigField{Key: "primary_region", Label: "Primary region", Type: "string", Description: "Region key for the primary Cluster (e.g. hz-fsn-rtz-prod). Required when active_hot_standby=true.", Advanced: true}
	replicaRegionField := store.ConfigField{Key: "replica_region", Label: "Replica region", Type: "string", Description: "Region key for the replica Cluster — MUST differ from primary_region.", Advanced: true}

	systemApps := []store.App{
		{Slug: "mysql", Name: "MySQL", Tagline: "Relational database engine", Description: "Managed MySQL backing store. Provisioned automatically when required by an app dependency.", Category: "database", Icon: "\U0001F5C4", IconBg: "#00758F", System: true, Kind: "service", Shareable: true, Free: true, RamMB: 256, CpuMilli: 200, DiskGB: 5, HelmChart: "mysql", HelmRepo: "https://charts.bitnami.com/bitnami", ConfigSchema: []store.ConfigField{replicasField, diskField, backupField}, CreatedAt: now, UpdatedAt: now},
		{Slug: "postgres", Name: "PostgreSQL", Tagline: "Advanced open-source relational database", Description: "Managed PostgreSQL backing store. Provisioned automatically when required by an app dependency.", Category: "database", Icon: "\U0001F418", IconBg: "#336791", System: true, Kind: "service", Shareable: true, Free: true, RamMB: 256, CpuMilli: 200, DiskGB: 5, HelmChart: "postgresql", HelmRepo: "https://charts.bitnami.com/bitnami", ConfigSchema: []store.ConfigField{replicasField, diskField, backupField, activeHotStandbyField, primaryRegionField, replicaRegionField}, CreatedAt: now, UpdatedAt: now},
		{Slug: "redis", Name: "Redis", Tagline: "In-memory key-value cache", Description: "Managed Redis backing cache. Provisioned automatically when required by an app dependency.", Category: "database", Icon: "R", IconBg: "#DC382D", System: true, Kind: "service", Shareable: true, Free: true, RamMB: 128, CpuMilli: 100, DiskGB: 1, HelmChart: "redis", HelmRepo: "https://charts.bitnami.com/bitnami", ConfigSchema: []store.ConfigField{{Key: "replicas", Label: "Replicas", Type: "int", Default: 1, Min: intPtr(1), Max: intPtr(3), Description: "Number of Redis instances.", Advanced: false}, {Key: "persistence", Label: "Persistence", Type: "bool", Default: true, Description: "Persist data to disk (disable for pure cache).", Advanced: true}}, CreatedAt: now, UpdatedAt: now},
	}

	created, promoted := 0, 0
	for i := range systemApps {
		existing, err := h.Store.GetApp(ctx, systemApps[i].Slug)
		if err != nil {
			slog.Error("seed: failed to check system app", "slug", systemApps[i].Slug, "error", err)
			continue
		}
		if existing == nil {
			if err := h.Store.CreateApp(ctx, &systemApps[i]); err != nil {
				slog.Error("seed: failed to create system app", "slug", systemApps[i].Slug, "error", err)
				continue
			}
			created++
			continue
		}
		changed := false
		if !existing.System {
			existing.System = true
			existing.Category = "database"
			changed = true
		}
		if existing.Kind != "service" {
			existing.Kind = "service"
			changed = true
		}
		if !existing.Shareable {
			existing.Shareable = true
			changed = true
		}
		if len(existing.ConfigSchema) == 0 && len(systemApps[i].ConfigSchema) > 0 {
			existing.ConfigSchema = systemApps[i].ConfigSchema
			changed = true
		}
		if changed {
			if err := h.Store.UpdateApp(ctx, existing.ID, existing); err != nil {
				slog.Error("seed: failed to promote app to system", "slug", existing.Slug, "error", err)
				continue
			}
			promoted++
		}
	}
	if created > 0 {
		slog.Info("seed: created system apps", "count", created)
	}
	if promoted > 0 {
		slog.Info("seed: promoted apps to system", "count", promoted)
	}
}

// migrateAppDependencies fills in the Dependencies field on existing catalog
// apps from the rows of storefront.generated.json (the dependencies each
// Blueprint's storefront block declares). Idempotent — re-applies on every
// startup and only updates when the current Dependencies differ. A row that
// declares none is not touched, as before.
func (h *Handler) migrateAppDependencies(ctx context.Context) {
	knownDeps := map[string][]string{}
	for _, r := range mustStorefrontRows() {
		if len(r.App.Dependencies) > 0 {
			knownDeps[r.App.Slug] = r.App.Dependencies
		}
	}

	updated := 0
	for slug, deps := range knownDeps {
		app, err := h.Store.GetApp(ctx, slug)
		if err != nil || app == nil {
			continue
		}
		if sameStrings(app.Dependencies, deps) {
			continue
		}
		app.Dependencies = deps
		if err := h.Store.UpdateApp(ctx, app.ID, app); err != nil {
			slog.Error("seed: failed to update app dependencies", "slug", slug, "error", err)
			continue
		}
		updated++
	}
	if updated > 0 {
		slog.Info("seed: app dependencies migration complete", "updated", updated)
	}
}

// migrateAppDeployable marks catalog apps as deployable (real provisioning
// template + verified end-to-end install) or not. Issue #102. Before this
// flag, unknown slugs silently deployed an nginx:1-alpine placeholder that
// the UI reported as "installed OK" — a correctness bug worse than an
// outright failure because it fabricated working installs. InstallApp in the
// tenant service now refuses to queue day-2 work for non-deployable apps.
//
// The products in DeployableAppSlugs are the rows of storefront.generated.json:
// a product is deployable exactly when a sold Blueprint installs it (BSS-170).
// The hand list that stood here offered twelve products no Blueprint installs.
//
// Issue #941 (2026-05-05): openclaw + stalwart-mail were missing here even
// though both blueprints (bp-openclaw, bp-stalwart-sovereign) ship with
// visibility=listed in products/catalyst/bootstrap/api/internal/catalog/
// blueprints.json. The result on a fresh Sovereign was the marketplace UI
// drawing a "COMING SOON" overlay on every "AI" + "Communication" card —
// alice signup gates 4 (LLM) and 5 (mail) blocked before alice could click
// Install. Both are Organization-tenant-pipeline-installable per the per-tenant
// overlay templates emitted by org_tenant_gitops.go (bp-openclaw +
// bp-stalwart-tenant HelmRelease emit), so they MUST appear as Available
// to install. The marketplace shows the customer-app slug (`stalwart-mail`,
// the product of bp-stalwart-tenant's storefront block) — bp-stalwart-sovereign is the Sovereign-side
// realisation; bp-stalwart-tenant is the per-tenant one driven by the
// Organization-tenant orchestrator.
// DeployableAppSlugs returns the canonical map of catalog app slugs the
// Organization provisioning service / Organization-tenant orchestrator can install end to
// end. Apps NOT in this map are flagged with Deployable=false on the
// catalog rows so the marketplace UI overlays them with "COMING SOON"
// per issue #102. The map is exported as a function so unit tests can
// assert membership without invoking a Mongo store.
//
// Issue #941 (2026-05-05): added `openclaw` + `stalwart-mail` after
// C5-final hit "27 apps COMING SOON" on otech113 — both blueprints
// (bp-openclaw, bp-stalwart-{sovereign,tenant}) ship with visibility=
// listed in the embedded blueprints.json AND have working Organization-tenant
// overlay templates in org_tenant_gitops.go, but the catalog handler
// silently filtered them out because they were missing here.
func DeployableAppSlugs() map[string]bool {
	// Backing services are always deployable — they come bundled with
	// whichever business app needs them. Marking them true so the
	// catalog UI doesn't draw a 'Coming soon' overlay on them. #112.
	out := map[string]bool{
		"postgres": true,
		"mysql":    true,
		"redis":    true,
	}
	// Every product a sold Blueprint installs (storefront.generated.json,
	// BSS-170). `sandbox` (#1615) and openclaw (#4272) were here and are
	// REMOVED — see RetiredAppSlugs. migrateAppDeployable converges existing
	// rows onto this map, so a product that leaves the generated list flips
	// Deployable=false on Sovereigns that already carry its row.
	for _, r := range mustStorefrontRows() {
		out[r.App.Slug] = true
	}
	return out
}

// retiredByTheModelPlane is why openclaw and newapi are withdrawn: the
// sentence a sign-up cart answers when it asks for one of them.
const retiredByTheModelPlane = "this product is retired: the model plane of the Sovereign replaces it"

// RetiredAppSlugs maps a WITHDRAWN product's catalog slug to why it was
// withdrawn. A slug listed here must not be purchasable on the marketplace
// storefront: it is not seeded into the catalog, it is not deployable, and the
// publish migration actively unpublishes it (#5920).
//
// WHY THIS EXISTS SEPARATELY FROM THE BLUEPRINT'S `visibility`. There are two
// different catalogs, and only one of them is what a paying customer sees:
//
//   - platform/<x>/blueprint.yaml -> the generated catalog
//     (products/catalyst/bootstrap/{api/internal/catalog/blueprints.json,
//     ui/src/shared/constants/catalog.generated.ts}). That is the
//     SOVEREIGN-ADMIN console's catalog. Flipping `visibility: listed` ->
//     `unlisted` there delists the Blueprint from the admin surface.
//
//   - THIS service's App rows -> GET /catalog/apps?published=true, which is
//     what core/marketplace (the customer storefront) renders as the /apps
//     grid with the "Add to stack" button.
//
// Sandbox was retired by founder decision on 2026-06-30 and superseded by
// products/agenity + products/openova-mcp. Delisting its Blueprint does NOT
// remove it from the storefront, because the storefront never reads the
// Blueprint catalog. It was still on sale on hw292 six weeks later: a FREE
// card in the grid, counted in "16 available", with a live detail page at
// /app?slug=sandbox — and a source grep of core/marketplace/src returns only
// two incidental comments, so the sweep that should have caught it came back
// clean. The row is produced HERE.
//
// Retiring rather than deleting the Blueprint remains correct: bootstrap-kit
// slot 19a still auto-installs the sandbox controller and existing Sandbox CRs
// must keep resolving. What ends is the product being offered for sale.
func RetiredAppSlugs() map[string]string {
	return map[string]string{
		"sandbox": "retired 2026-06-30 by founder decision; superseded by " +
			"products/agenity (the per-Org Agenity workspace) and products/openova-mcp",
		// The per-Organization model gateway and the proxy shell (#10245): an
		// Organization that has one keeps it until it is uninstalled; none is
		// sold, so no new cart lists, features or deploys them.
		"openclaw": retiredByTheModelPlane,
		"newapi":   retiredByTheModelPlane,
	}
}

// PublishedForSlug is the Published value the catalog must converge on for a
// slug. Retired products converge on false; everything else keeps the #710
// opt-OUT default of true, so a newly added app is visible without an operator
// having to opt in.
func PublishedForSlug(slug string) bool {
	_, retired := RetiredAppSlugs()[slug]
	return !retired
}

// appPublishAction is migrateAppPublished's per-row decision, split out so it
// can be tested without a Mongo store. Returns the value the row must converge
// on and whether a write is needed.
//
// The pre-#5920 loop was one-way — `if a.Published { continue }` — so it could
// only ever turn an app ON. That is why delisting a retired product could not
// take it off sale on a Sovereign that already had the row: the only path to
// published=false was an operator toggling it by hand, per Sovereign.
func appPublishAction(slug string, current bool) (want bool, change bool) {
	want = PublishedForSlug(slug)
	return want, current != want
}

func (h *Handler) migrateAppDeployable(ctx context.Context) {
	deployable := DeployableAppSlugs()
	apps, err := h.Store.ListApps(ctx)
	if err != nil {
		slog.Error("seed: list apps for deployable migration", "error", err)
		return
	}
	updated := 0
	for i := range apps {
		a := &apps[i]
		want := deployable[a.Slug]
		if a.Deployable == want {
			continue
		}
		a.Deployable = want
		if err := h.Store.UpdateApp(ctx, a.ID, a); err != nil {
			slog.Error("seed: failed to mark app deployable",
				"slug", a.Slug, "deployable", want, "error", err)
			continue
		}
		updated++
	}
	if updated > 0 {
		slog.Info("seed: app deployable flag migration complete", "updated", updated)
	}
}

// migrateAppPublished defaults Published=true on every existing app on
// the day Catalyst 1.3.x ships (#710 wave 2). Operators opt OUT of
// marketplace visibility per app, not IN — this is how a SaaS team
// curates a real storefront and prevents an empty marketplace from
// rendering on the day the flag lands.
//
// System apps stay invisible to marketplace via ListPublishedApps's
// `system: false` predicate regardless of this flag, so flipping
// Published=true on mysql/postgres/redis is harmless. Apps with
// Deployable=false are gated by the storefront filter too.
//
// One-shot: only writes to rows where Published is the zero-value AND
// updated_at has never seen a published-aware write. Idempotent on
// re-run because the second pass sees Published already true and skips.
func (h *Handler) migrateAppPublished(ctx context.Context) {
	apps, err := h.Store.ListApps(ctx)
	if err != nil {
		slog.Error("seed: list apps for published migration", "error", err)
		return
	}
	updated := 0
	for i := range apps {
		a := &apps[i]
		// Converge on the wanted value in BOTH directions. This loop used to
		// only ever flip false->true, which meant a retired product already
		// sitting in an existing Sovereign's catalog could never be taken off
		// sale by a release — dropping it from the seed only helps a Sovereign
		// provisioned after the change (#5920).
		want, change := appPublishAction(a.Slug, a.Published)
		if !change {
			continue
		}
		if err := h.Store.SetAppPublished(ctx, a.Slug, want); err != nil {
			slog.Error("seed: failed to set app published",
				"slug", a.Slug, "published", want, "error", err)
			continue
		}
		updated++
	}
	if updated > 0 {
		slog.Info("seed: app published flag migration complete", "updated", updated)
	}
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// dedupBySlug removes duplicate plans and addons (keeps the first occurrence of each slug).
func (h *Handler) dedupBySlug(ctx context.Context) {
	// Dedup plans
	plans, _ := h.Store.ListPlans(ctx)
	seenPlan := make(map[string]bool)
	removed := 0
	for _, p := range plans {
		if seenPlan[p.Slug] {
			_ = h.Store.DeletePlan(ctx, p.ID)
			removed++
		} else {
			seenPlan[p.Slug] = true
		}
	}
	if removed > 0 {
		slog.Info("seed: removed duplicate plans", "count", removed)
	}

	// Dedup addons
	addons, _ := h.Store.ListAddOns(ctx)
	seenAddon := make(map[string]bool)
	removed = 0
	for _, a := range addons {
		if seenAddon[a.Slug] {
			_ = h.Store.DeleteAddOn(ctx, a.ID)
			removed++
		} else {
			seenAddon[a.Slug] = true
		}
	}
	if removed > 0 {
		slog.Info("seed: removed duplicate addons", "count", removed)
	}
}

func intPtr(i int) *int { return &i }

// storefrontJSON is the storefront list: one row per Blueprint the storefront
// sells, written by `go run ./cmd/storefront-list` in tools/guards from the
// storefront block of each blueprint.yaml (BSS-170). It is the only source of
// the catalog's product rows; no row is written by hand here.
//
//go:embed storefront.generated.json
var storefrontJSON []byte

// storefrontRow is one row of storefront.generated.json: the Blueprint that
// installs the product and the catalog row the storefront shows for it.
type storefrontRow struct {
	Blueprint string    `json:"blueprint"`
	App       store.App `json:"app"`
}

// storefrontRows decodes the storefront list strictly. A key the catalog row
// does not have is an error, so a generator that writes a field this reader
// would drop fails the unit tests instead of losing the field; an empty list,
// a row without a Blueprint or product, and a product named twice are errors
// too, because each would seed a storefront other than the one generated.
func storefrontRows(raw []byte) ([]storefrontRow, error) {
	var doc struct {
		WrittenBy string          `json:"writtenBy"`
		Rows      []storefrontRow `json:"rows"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("storefront.generated.json: %w", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("storefront.generated.json: data after the list")
	}
	if len(doc.Rows) == 0 {
		return nil, fmt.Errorf("storefront.generated.json holds no row")
	}
	seen := map[string]bool{}
	for i, r := range doc.Rows {
		switch {
		case r.Blueprint == "" || r.App.Slug == "" || r.App.Name == "":
			return nil, fmt.Errorf("storefront.generated.json row %d names no Blueprint, product or name", i)
		case seen[r.App.Slug]:
			return nil, fmt.Errorf("storefront.generated.json names the product %q twice", r.App.Slug)
		}
		seen[r.App.Slug] = true
	}
	return doc.Rows, nil
}

// mustStorefrontRows decodes the embedded list afresh on every call, so no
// caller shares a slice with another. The list is fixed at build time and
// TestStorefrontRows_EmbeddedListDecodes proves it decodes, so a failure here
// is a binary built without its tests: the service stops rather than seed an
// empty storefront (the blank app grid of D27).
func mustStorefrontRows() []storefrontRow {
	rows, err := storefrontRows(storefrontJSON)
	if err != nil {
		panic(err)
	}
	return rows
}

// seedAppRows returns the catalog rows a fresh Sovereign is seeded with: the
// rows of storefront.generated.json. retired_products_test.go asserts the
// retirement invariants against these ACTUAL seeded rows (#5920).
func seedAppRows(now time.Time) []store.App {
	rows := mustStorefrontRows()
	apps := make([]store.App, 0, len(rows))
	for _, r := range rows {
		a := r.App
		a.CreatedAt, a.UpdatedAt = now, now
		apps = append(apps, a)
	}
	return apps
}
