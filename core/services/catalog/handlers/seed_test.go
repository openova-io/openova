package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/catalog/store"
)

// TestExpectedSandboxPlans_Shape locks the Sandbox plan triple shipped
// alongside PR #1633's Sandbox seedApp. Marketplace checkout dies with
// "plan_id not found" the moment any of these slugs drift from
// sandbox-{free,pro,ent}, and the sandbox-orchestrator (#1639) can't
// derive spec.quota when IncludedQuotas lacks concurrent_sessions,
// agents, or storage_gb. Test guards the contract on both ends.
func TestExpectedSandboxPlans_Shape(t *testing.T) {
	plans := expectedSandboxPlans()
	wantSlugs := []string{"sandbox-free", "sandbox-pro", "sandbox-ent"}
	if len(plans) != len(wantSlugs) {
		t.Fatalf("expectedSandboxPlans count = %d, want %d", len(plans), len(wantSlugs))
	}
	bySlug := make(map[string]int, len(plans))
	for i, p := range plans {
		bySlug[p.Slug] = i
	}
	for _, slug := range wantSlugs {
		if _, ok := bySlug[slug]; !ok {
			t.Errorf("expected plan slug %q missing from expectedSandboxPlans", slug)
		}
	}

	// Every Sandbox plan MUST carry ProductSlug="sandbox" so the
	// marketplace plan-picker can filter by app. An empty ProductSlug
	// would surface the row as a generic compute tier next to S/M/L/XL.
	for _, p := range plans {
		if p.ProductSlug != "sandbox" {
			t.Errorf("plan %q ProductSlug = %q, want %q", p.Slug, p.ProductSlug, "sandbox")
		}
	}

	// Every Sandbox plan MUST carry the three quota keys the
	// orchestrator consumes. Missing knobs would silently degrade to
	// orchestrator defaults — paid tiers would inherit free-tier
	// resources, the bug we shipped this PR to fix.
	requiredQuota := []string{"concurrent_sessions", "agents", "storage_gb", "byos"}
	for _, p := range plans {
		if p.IncludedQuotas == nil {
			t.Errorf("plan %q IncludedQuotas is nil", p.Slug)
			continue
		}
		for _, key := range requiredQuota {
			if _, ok := p.IncludedQuotas[key]; !ok {
				t.Errorf("plan %q IncludedQuotas missing %q", p.Slug, key)
			}
		}
		if p.IncludedQuotas["byos"] != "true" {
			t.Errorf("plan %q byos = %q, want %q", p.Slug, p.IncludedQuotas["byos"], "true")
		}
	}

	// Price ladder: Free=0, Pro=9, Ent=49 OMR/mo — in baisa, the field the
	// money is computed from (#6971). Locked in so a future "Sandbox Lite"
	// swap doesn't silently dump the founder's pricing intent.
	priceBySlug := map[string]int{}
	for _, p := range plans {
		priceBySlug[p.Slug] = p.PriceBaisa
	}
	wantPrices := map[string]int{"sandbox-free": 0, "sandbox-pro": 9000, "sandbox-ent": 49000}
	for slug, want := range wantPrices {
		if got := priceBySlug[slug]; got != want {
			t.Errorf("plan %q PriceBaisa = %d, want %d", slug, got, want)
		}
	}

	// Quota ladder: Free → 1/1/5, Pro → 3/6/50, Ent → 0(unlimited)/6/500.
	wantQuotas := map[string]map[string]string{
		"sandbox-free": {"concurrent_sessions": "1", "agents": "1", "storage_gb": "5"},
		"sandbox-pro":  {"concurrent_sessions": "3", "agents": "6", "storage_gb": "50"},
		"sandbox-ent":  {"concurrent_sessions": "0", "agents": "6", "storage_gb": "500"},
	}
	for slug, want := range wantQuotas {
		got := plans[bySlug[slug]].IncludedQuotas
		for k, v := range want {
			if got[k] != v {
				t.Errorf("plan %q quota %q = %q, want %q", slug, k, got[k], v)
			}
		}
	}

	// Exactly one plan must carry Popular=true; that's the marketplace
	// plan picker's default selection. Pro is the intended default.
	popular := []string{}
	for _, p := range plans {
		if p.Popular {
			popular = append(popular, p.Slug)
		}
	}
	if len(popular) != 1 || popular[0] != "sandbox-pro" {
		t.Errorf("popular Sandbox plan want [sandbox-pro], got %v", popular)
	}
}

// TestDeployableAppSlugs_StalwartEnabledOpenclawRetired asserts that
// stalwart-mail IS deployable (the generic provisioning generator emits its
// HelmRelease overlay, #4307) and that openclaw and newapi are NOT (#10245):
// Deployable=true admits an app through the funnel cart filter (#4364
// dispatches ONLY deployable apps), so a retired product left here would be
// written for a new cart.
func TestDeployableAppSlugs_StalwartEnabledOpenclawRetired(t *testing.T) {
	d := DeployableAppSlugs()
	if !d["stalwart-mail"] {
		t.Errorf("stalwart-mail must be deployable: the generic generator emits its HelmRelease overlay (#4307)")
	}
	for _, slug := range []string{"openclaw", "newapi"} {
		if d[slug] {
			t.Errorf("%q is retired (#10245) and must not be deployable", slug)
		}
	}
}

// TestDeployableAppSlugs_StableShape locks the map's exported keys so a
// rename (or accidental delete) of a deployable slug fails the test
// instead of silently flipping a marketplace card to COMING SOON.
func TestDeployableAppSlugs_StableShape(t *testing.T) {
	d := DeployableAppSlugs()
	expected := []string{
		// The products of the sold Blueprints (storefront.generated.json,
		// BSS-170): bp-wordpress-tenant and bp-stalwart-tenant. ghost, nextcloud,
		// bookstack, uptime-kuma, gitea, vaultwarden, umami, nocodb, cal-com,
		// invoiceshelf, formbricks and listmonk stood here although no Blueprint
		// installs them; TestStorefrontNoLongerSellsTheTwelve holds them out.
		// openclaw was listed beside stalwart-mail and is retired (#10245).
		"wordpress", "stalwart-mail",
		"postgres", "mysql", "redis",
		// `sandbox` was listed here as the Wave 4 marketplace catalog entry
		// and is deliberately GONE (#5920). The product was retired on
		// 2026-06-30; deployable=true is one of the two flags
		// store.ListPublishedApps requires, so leaving it here kept a
		// withdrawn product purchasable on the storefront. Its absence is now
		// asserted positively by TestRetiredProductIsNotDeployable in
		// retired_products_test.go — do not re-add it here without also
		// removing it from RetiredAppSlugs, which those tests would catch.
	}
	if got, want := len(d), len(expected); got != want {
		t.Errorf("deployable map size = %d, want %d", got, want)
	}
	for _, slug := range expected {
		if _, ok := d[slug]; !ok {
			t.Errorf("expected %q in deployable map, missing", slug)
		}
	}
	// The lock must also be exact in the other direction: a slug that is NOT
	// expected must not be present. Without this, the size check alone could be
	// satisfied by swapping one slug for another.
	for slug := range d {
		found := false
		for _, e := range expected {
			if e == slug {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("unexpected %q in deployable map — add it to `expected` "+
				"deliberately, or it is an accidental re-listing", slug)
		}
	}
}

// storefrontOnMain is testdata/storefront-on-main.json: the storefront main
// sold before BSS-170, copied from main's hand rows, never from the generated
// list under test.
type storefrontOnMain struct {
	Comment       string            `json:"comment"`
	SoldOnMain    []string          `json:"soldOnMain"`
	RowsThatStay  []storefrontRow   `json:"rowsThatStay"`
	RowsThatLeave map[string]string `json:"rowsThatLeave"`
}

// The reasons a product sold on main leaves the storefront: an offer no
// Blueprint can deliver.
const (
	leavesNoBlueprint        = "no Blueprint"
	leavesPlatformComponent  = "a platform component, not listed"
	blueprintCatalogFromHere = "../../../../products/catalyst/bootstrap/api/internal/catalog/blueprints.json"
)

func readStorefrontOnMain(t *testing.T) storefrontOnMain {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "storefront-on-main.json"))
	if err != nil {
		t.Fatalf("read the storefront main sold: %v", err)
	}
	var m storefrontOnMain
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode testdata/storefront-on-main.json: %v", err)
	}
	if len(m.SoldOnMain) != 14 || len(m.RowsThatStay) != 2 || len(m.RowsThatLeave) != 12 {
		t.Fatalf("testdata/storefront-on-main.json holds %d sold, %d staying, %d leaving; main sold 14, of which 2 stay and 12 leave",
			len(m.SoldOnMain), len(m.RowsThatStay), len(m.RowsThatLeave))
	}
	return m
}

// blueprintEntry is the part of the generated Blueprint catalog the leaving
// reasons are checked against.
type blueprintEntry struct {
	ID         string `json:"id"`
	Slug       string `json:"slug"`
	Visibility string `json:"visibility"`
	Class      string `json:"class"`
}

// readBlueprintCatalog FAILS when the catalog cannot be read: a skipped
// reason check would pass while asserting nothing.
func readBlueprintCatalog(t *testing.T) []blueprintEntry {
	t.Helper()
	raw, err := os.ReadFile(blueprintCatalogFromHere)
	if err != nil {
		t.Fatalf("read the Blueprint catalog: %v", err)
	}
	var doc struct {
		Blueprints []blueprintEntry `json:"blueprints"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode %s: %v", blueprintCatalogFromHere, err)
	}
	if len(doc.Blueprints) < 50 {
		t.Fatalf("%s holds %d Blueprints; the platform has more than fifty", blueprintCatalogFromHere, len(doc.Blueprints))
	}
	return doc.Blueprints
}

func generatedBySlug(t *testing.T) map[string]storefrontRow {
	t.Helper()
	out := map[string]storefrontRow{}
	for _, r := range mustStorefrontRows() {
		out[r.App.Slug] = r
	}
	return out
}

// differingFields names the json fields in which two catalog rows differ, so a
// difference reads as a finding instead of a wall of struct dump.
func differingFields(t *testing.T, got, want store.App) []string {
	t.Helper()
	var g, w map[string]any
	for _, p := range []struct {
		a   store.App
		dst *map[string]any
	}{{got, &g}, {want, &w}} {
		raw, err := json.Marshal(p.a)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, p.dst); err != nil {
			t.Fatal(err)
		}
	}
	var out []string
	for k := range w {
		if !reflect.DeepEqual(g[k], w[k]) {
			out = append(out, fmt.Sprintf("%s: generated %v, main %v", k, g[k], w[k]))
		}
	}
	for k := range g {
		if _, ok := w[k]; !ok {
			out = append(out, fmt.Sprintf("%s: generated %v, main has no such field", k, g[k]))
		}
	}
	sort.Strings(out)
	return out
}

// TestGeneratedStorefrontEqualsMainForTheRowsThatStay proves the generated
// rows equal the hand rows of main: wordpress (bp-wordpress-tenant) and stalwart-mail (bp-stalwart-tenant)
// reach the storefront exactly as main sold them, in every field the
// storefront and provisioning read — name, Blueprint, deployable, featured, the
// chart, the sizes, the dependencies — and with the same plans and prices.
func TestGeneratedStorefrontEqualsMainForTheRowsThatStay(t *testing.T) {
	sold := readStorefrontOnMain(t)
	generated := generatedBySlug(t)
	deployable := DeployableAppSlugs()
	for _, want := range sold.RowsThatStay {
		got, ok := generated[want.App.Slug]
		if !ok {
			t.Errorf("%s (%s) was sold on main and is no longer generated: a thirteenth product left the storefront", want.App.Slug, want.Blueprint)
			continue
		}
		if got.Blueprint != want.Blueprint {
			t.Errorf("%s is installed by %s, main installed it by %s", want.App.Slug, got.Blueprint, want.Blueprint)
		}
		// Deployable and Published are what the seed migrations converge every
		// row onto; the row the storefront serves carries them.
		app := got.App
		app.Deployable = deployable[app.Slug]
		app.Published = PublishedForSlug(app.Slug)
		if diff := differingFields(t, app, want.App); len(diff) > 0 {
			t.Errorf("%s differs from the row main sold:\n  %s", want.App.Slug, strings.Join(diff, "\n  "))
		}
	}

	// Plans and prices: main scoped no plan to either product, so both are
	// priced by the generic plans. A plan scoped to one of them would change
	// the price the storefront shows.
	plans := append(seedPlanRows(), expectedSandboxPlans()...)
	generic := 0
	for _, p := range plans {
		if p.ProductSlug == "" {
			generic++
		}
		for _, r := range sold.RowsThatStay {
			if p.ProductSlug == r.App.Slug {
				t.Errorf("plan %q is scoped to %s; on main no plan was, so its price changed", p.Slug, r.App.Slug)
			}
		}
	}
	if generic == 0 {
		t.Fatal("no generic plan is seeded — the staying products would have no price at all")
	}
}

// TestStorefrontNoLongerSellsTheTwelve holds the twelve products main sold
// although no Blueprint installs them out of the storefront: none is generated,
// seeded or deployable, and no other product main sold has left.
func TestStorefrontNoLongerSellsTheTwelve(t *testing.T) {
	sold := readStorefrontOnMain(t)
	generated := generatedBySlug(t)
	seeded := map[string]bool{}
	for _, a := range seedAppRows(time.Now().UTC()) {
		seeded[a.Slug] = true
	}
	deployable := DeployableAppSlugs()

	stays := map[string]bool{}
	for _, r := range sold.RowsThatStay {
		stays[r.App.Slug] = true
	}
	for _, slug := range sold.SoldOnMain {
		_, leaves := sold.RowsThatLeave[slug]
		if stays[slug] == leaves {
			t.Errorf("the fixture must say whether %s stays or leaves, exactly one of the two", slug)
		}
		if _, offered := generated[slug]; !leaves && !offered {
			t.Errorf("%s was sold on main, is not one of the twelve that leave, and is no longer generated", slug)
		}
	}
	for slug, reason := range sold.RowsThatLeave {
		if _, ok := generated[slug]; ok {
			t.Errorf("%s is offered again (%s): bring it back by removing it from rowsThatLeave with its Blueprint", slug, reason)
		}
		if seeded[slug] {
			t.Errorf("%s is still seeded although %s", slug, reason)
		}
		if deployable[slug] {
			t.Errorf("%s is still deployable although %s", slug, reason)
		}
	}
}

// TestTheLeavingReasonsHoldInTheBlueprintCatalog checks each reason a product
// leaves against the generated Blueprint catalog: "no Blueprint" means no
// Blueprint carries the product's name; gitea's Blueprint is a platform
// component that is not listed.
func TestTheLeavingReasonsHoldInTheBlueprintCatalog(t *testing.T) {
	sold := readStorefrontOnMain(t)
	byName := map[string]blueprintEntry{}
	for _, b := range readBlueprintCatalog(t) {
		byName[b.ID] = b
		byName[b.Slug] = b
	}
	for slug, reason := range sold.RowsThatLeave {
		b, hasBlueprint := byName["bp-"+slug]
		if !hasBlueprint {
			b, hasBlueprint = byName[slug]
		}
		switch reason {
		case leavesNoBlueprint:
			if hasBlueprint {
				t.Errorf("%s leaves for %q, but the Blueprint %s exists (%s, %s)", slug, reason, b.ID, b.Class, b.Visibility)
			}
		case leavesPlatformComponent:
			if !hasBlueprint || b.Class != "platform-component" || b.Visibility != "unlisted" {
				t.Errorf("%s leaves for %q, but its Blueprint is %+v", slug, reason, b)
			}
		default:
			t.Errorf("%s leaves for %q, which is not a reason a product leaves the storefront", slug, reason)
		}
	}
	for _, r := range mustStorefrontRows() {
		if b, ok := byName[r.Blueprint]; !ok || b.Visibility != "listed" {
			t.Errorf("the storefront sells %s through %s, which is not a listed Blueprint (%+v)", r.App.Slug, r.Blueprint, b)
		}
	}
}

// onboardingPick is the rule of the onboarding journey
// (tests/acceptance/sovereign/internal/suite/bss_org.go): of the apps
// GET /catalog/apps?published=true serves, a deployable non-service app,
// fewest dependencies first, then by slug.
func onboardingPick(apps []store.App) string {
	var picks []store.App
	for _, a := range apps {
		served := a.Published && !a.System && a.Deployable
		if served && a.Kind != "service" && a.ID != "" && a.Slug != "" {
			picks = append(picks, a)
		}
	}
	sort.SliceStable(picks, func(i, j int) bool {
		if len(picks[i].Dependencies) != len(picks[j].Dependencies) {
			return len(picks[i].Dependencies) < len(picks[j].Dependencies)
		}
		return picks[i].Slug < picks[j].Slug
	})
	if len(picks) == 0 {
		return ""
	}
	return picks[0].Slug
}

// TestOnboardingJourneyStillPicksStalwartMail: the journey's step that picks
// an application finds stalwart-mail on the generated storefront, as it does
// on the storefront main sold.
func TestOnboardingJourneyStillPicksStalwartMail(t *testing.T) {
	deployable := DeployableAppSlugs()
	var served []store.App
	for _, a := range seedAppRows(time.Now().UTC()) {
		a.ID = "inserted-" + a.Slug // the store assigns an id on insert
		a.Deployable = deployable[a.Slug]
		a.Published = PublishedForSlug(a.Slug)
		served = append(served, a)
	}
	if got := onboardingPick(served); got != "stalwart-mail" {
		t.Errorf("the onboarding journey picks %q from the generated storefront, want stalwart-mail", got)
	}

	var onMain []store.App
	for _, r := range readStorefrontOnMain(t).RowsThatStay {
		a := r.App
		a.ID = "inserted-" + a.Slug
		onMain = append(onMain, a)
	}
	if got := onboardingPick(onMain); got != "stalwart-mail" {
		t.Fatalf("CONTROL: the rule picks %q from main's rows, want stalwart-mail", got)
	}
}

// TestAgenityIsListedButNotSold: bp-agenity is a listed
// ai-service Blueprint, yet the storefront does not sell it, because it
// declares `storefront.sold: false` — every Organization receives Agenity as
// an initial Application instead. Main seeded an agenity row that was never
// deployable (UAT rows 219 / G9 asked for it to be sellable; the initial
// Applications answer that row).
func TestAgenityIsListedButNotSold(t *testing.T) {
	var agenity *blueprintEntry
	catalog := readBlueprintCatalog(t)
	for i := range catalog {
		if catalog[i].ID == "bp-agenity" {
			agenity = &catalog[i]
		}
	}
	if agenity == nil || agenity.Visibility != "listed" || agenity.Class != "ai-service" {
		t.Fatalf("bp-agenity is %+v; this test holds a listed ai-service Blueprint out of the storefront", agenity)
	}
	if _, ok := generatedBySlug(t)["agenity"]; ok {
		t.Error("the storefront sells agenity although bp-agenity declares storefront.sold: false")
	}
	for _, a := range seedAppRows(time.Now().UTC()) {
		if a.Slug == "agenity" {
			t.Error("agenity is seeded as a storefront product")
		}
	}
	if DeployableAppSlugs()["agenity"] {
		t.Error("agenity is deployable from the storefront")
	}
}

// TestStorefrontRows_EmbeddedListDecodes proves the list compiled into the
// service decodes, so mustStorefrontRows never panics at start.
func TestStorefrontRows_EmbeddedListDecodes(t *testing.T) {
	rows, err := storefrontRows(storefrontJSON)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r.App.Slug] = r.Blueprint
	}
	want := map[string]string{"wordpress": "bp-wordpress-tenant", "stalwart-mail": "bp-stalwart-tenant"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the embedded list sells %v, want %v", got, want)
	}
}

// TestStorefrontRows_RefusesABrokenList: each defect would seed a storefront
// other than the generated one, so the reader refuses it.
func TestStorefrontRows_RefusesABrokenList(t *testing.T) {
	row := func(bp, slug, name string) string {
		return fmt.Sprintf(`{"blueprint":%q,"app":{"slug":%q,"name":%q}}`, bp, slug, name)
	}
	list := func(rows ...string) string {
		return `{"writtenBy":"x","rows":[` + strings.Join(rows, ",") + `]}`
	}
	cases := []struct {
		name, raw, wantErr string
	}{
		{"unknown app field", `{"rows":[{"blueprint":"bp-a","app":{"slug":"a","name":"A","price":1}}]}`, "unknown field"},
		{"unknown top field", `{"rows":[` + row("bp-a", "a", "A") + `],"extra":1}`, "unknown field"},
		{"no row", list(), "holds no row"},
		{"no Blueprint", list(row("", "a", "A")), "names no Blueprint"},
		{"no product", list(row("bp-a", "", "A")), "names no Blueprint"},
		{"no name", list(row("bp-a", "a", "")), "names no Blueprint"},
		{"product twice", list(row("bp-a", "a", "A"), row("bp-b", "a", "B")), `the product "a" twice`},
		{"data after the list", list(row("bp-a", "a", "A")) + `{}`, "data after the list"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := storefrontRows([]byte(c.raw))
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error %v, want one containing %q", err, c.wantErr)
			}
		})
	}
	// CONTROL: a sound list decodes to its values.
	rows, err := storefrontRows([]byte(list(row("bp-a", "a", "A"), row("bp-b", "b", "B"))))
	if err != nil || len(rows) != 2 || rows[1].Blueprint != "bp-b" || rows[1].App.Name != "B" {
		t.Fatalf("a sound list decodes to %+v, %v", rows, err)
	}
}
