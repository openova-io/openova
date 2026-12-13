package handlers

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/openova-io/openova/core/services/catalog/store"
)

// SeedIfEmpty checks whether the apps collection is empty and, if so,
// populates the database with default catalog data. Plans and add-ons are
// not catalog data: prices and packages come from the published offer.
func (h *Handler) SeedIfEmpty(ctx context.Context) {
	apps, err := h.Store.ListApps(ctx)
	if err != nil {
		slog.Error("seed: failed to check apps", "error", err)
		return
	}

	if len(apps) > 0 {
		slog.Info("seed: catalog already populated, checking migrations")
		h.migrateAppsTo27(ctx)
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

// seedAllData inserts the complete catalog: apps, industries, bundles.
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

	// Re-seed everything.
	h.seedAllData(ctx)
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
