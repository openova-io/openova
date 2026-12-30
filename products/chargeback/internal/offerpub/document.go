// Package offerpub builds the offer of the engine, the one document of the
// public packages route, the console's matrix and the published offer, and
// publishes it (publish.go).
package offerpub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strings"

	"github.com/openova-io/openova/products/chargeback/internal/rating"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The document is the one of the routes GET /public/packages and GET
// /pricebooks/{id}/packages, whose contract is the comment PACKAGES AND THE
// ENTITLEMENT MATRIX of internal/api/packages.go.
//
// The fields of the offer contract (docs/contracts/commerce-offer.schema.json)
// come first. Build fills schema and currency_decimals, Load the seller and
// the content hash; version and published_at are those of a publication
// (publish.go) and absent from the document a route serves.
type Document struct {
	Schema           string `json:"schema"`
	Version          *int64 `json:"version,omitempty"`
	ContentHash      string `json:"content_hash"`
	PublishedAt      string `json:"published_at,omitempty"`
	Seller           string `json:"seller"`
	CurrencyDecimals int    `json:"currency_decimals"`

	Currency   string           `json:"currency"`
	PriceBook  string           `json:"price_book"`
	PricesAsOf string           `json:"prices_as_of"`
	Groups     []groupDoc       `json:"groups"`
	Floor      []floorItem      `json:"floor"`
	Packages   []packageDoc     `json:"packages"`
	Features   []packageFeature `json:"features"`
}

// iconDoc is an icon as the document names it (DESIGN.md §22.10): src is a
// PATH relative to the origin that serves the document — the console and the
// storefront resolve it against the document's URL — alt is the name of the
// thing it stands for, bg the tile colour behind it (features only, and only
// when set). Absent when nothing is set: never null, never "".
type iconDoc struct {
	Src string `json:"src"`
	Alt string `json:"alt"`
	BG  string `json:"bg,omitempty"`
}

// iconOf is the published icon of an item, or nil when it has none.
func iconOf(id, alt, bg string) *iconDoc {
	if id == "" {
		return nil
	}
	return &iconDoc{Src: store.IconSrc(id), Alt: alt, BG: bg}
}

// groupDoc is one group heading, with its icon when one is set.
type groupDoc struct {
	Key  string   `json:"key"`
	Name string   `json:"name"`
	Icon *iconDoc `json:"icon,omitempty"`
}

type floorItem struct {
	Key   string   `json:"key"`
	Name  string   `json:"name"`
	Blurb string   `json:"blurb,omitempty"`
	Icon  *iconDoc `json:"icon,omitempty"`
}

// packageShape is the vCPU and memory headline with the guaranteed floors
// under it, and the disk — the package settings, empty when none are written.
// Numbers on the wire.
type packageShape struct {
	VCPU               *store.Decimal `json:"vcpu,omitempty"`
	MemoryGB           *store.Decimal `json:"memory_gb,omitempty"`
	VCPUGuaranteed     *store.Decimal `json:"vcpu_guaranteed,omitempty"`
	MemoryGBGuaranteed *store.Decimal `json:"memory_gb_guaranteed,omitempty"`
	DiskGB             *store.Decimal `json:"disk_gb,omitempty"`
}

// packageStepUp is the step-up rule of one package against the next.
type packageStepUp struct {
	NextSKU               string   `json:"next_sku"`
	NextName              string   `json:"next_name"`
	GapMonth              string   `json:"gap_month"`
	BundledAddonKeys      []string `json:"bundled_addon_keys"`
	BundledAddonsSumMonth string   `json:"bundled_addons_sum_month"`
	RuleHolds             bool     `json:"rule_holds"`
}

type packageDoc struct {
	SKU              string                   `json:"sku"`
	Name             string                   `json:"name"`
	Tagline          string                   `json:"tagline"`
	PriceMonth       string                   `json:"price_month"`
	Recommended      bool                     `json:"recommended"`
	AnnualMonthsFree int                      `json:"annual_months_free"`
	Shape            packageShape             `json:"shape"`
	StepUp           *packageStepUp           `json:"step_up,omitempty"`
	Includes         map[string]store.Decimal `json:"includes"`
	// Icon, Accent and Badge brand the column (DESIGN.md §22.10), each
	// omitted when unset.
	Icon   *iconDoc `json:"icon,omitempty"`
	Accent string   `json:"accent,omitempty"`
	Badge  string   `json:"badge,omitempty"`
	// Grow is the package's grow mode (DESIGN.md §22.11), omitted when the
	// package does not allow it.
	Grow *growDoc `json:"grow,omitempty"`
}

// growDoc is what grow mode means on one package: the ceiling the quota may
// be raised to and the rates the usage above the allowance is billed at —
// the package's own compute rates, the book's flat disk and bandwidth meter
// prices.
type growDoc struct {
	Allowed      bool              `json:"allowed"`
	Ceiling      store.GrowCeiling `json:"ceiling"`
	OverageRates []overageRateDoc  `json:"overage_rates"`
}

// overageRateDoc is one rate above the allowance, per unit per month at the
// currency's minor unit — the hourly unit price × 730, rounded once.
type overageRateDoc struct {
	Key        string `json:"key"`
	SKU        string `json:"sku"`
	Unit       string `json:"unit"`
	PriceMonth string `json:"price_month"`
}

type packageFeature struct {
	Key      string                 `json:"key"`
	Name     string                 `json:"name"`
	Blurb    string                 `json:"blurb,omitempty"`
	Group    string                 `json:"group"`
	Kind     string                 `json:"kind"`
	Unit     string                 `json:"unit,omitempty"`
	Levels   []string               `json:"levels,omitempty"`
	AddonSKU string                 `json:"addon_sku,omitempty"`
	Teaser   bool                   `json:"teaser"`
	Icon     *iconDoc               `json:"icon,omitempty"`
	Cells    map[string]packageCell `json:"cells"`
}

// nextLevelAddon is the purchasable next level of a level feature on one
// package: the add-on SKU and its price per month.
type nextLevelAddon struct {
	AddonSKU   string `json:"addon_sku"`
	PriceMonth string `json:"price_month,omitempty"`
}

type packageCell struct {
	State          string          `json:"state"`
	AddonSKU       string          `json:"addon_sku,omitempty"`
	PriceMonth     string          `json:"price_month,omitempty"`
	IncludedFrom   string          `json:"included_from,omitempty"`
	Quantity       *store.Decimal  `json:"quantity,omitempty"`
	Overage        string          `json:"overage,omitempty"`
	Level          *int            `json:"level,omitempty"`
	NextLevelAddon *nextLevelAddon `json:"next_level_addon,omitempty"`
	Note           string          `json:"note,omitempty"`
	// GrowOnly: the feature (or, on a level, the next level) is available
	// on this package only in grow mode, billed as usage — state optional,
	// no add-on, no price (DESIGN.md §22.11).
	GrowOnly bool `json:"grow_only,omitempty"`
}

// CellStateTeaser is the published state of a not-offered cell on a teaser
// feature: "available on <included_from>" rather than a dash.
const CellStateTeaser = "teaser"

// TrimDec drops the trailing zeros of a decimal ("50.000000" → "50").
func TrimDec(d store.Decimal) store.Decimal {
	s := strings.TrimSpace(string(d))
	if !strings.Contains(s, ".") {
		return store.Decimal(s)
	}
	s = strings.TrimRight(s, "0")
	return store.Decimal(strings.TrimSuffix(s, "."))
}

func trimDecPtr(d *store.Decimal) *store.Decimal {
	if d == nil || strings.TrimSpace(string(*d)) == "" {
		return nil
	}
	t := TrimDec(*d)
	return &t
}

// IncludesKey is the key a quantity feature's included quantity sits under in
// a package's `includes`: the feature key and its unit, lower-case
// ("bandwidth" + "Mbps" → bandwidth_mbps).
func IncludesKey(f store.Feature) string {
	unit := strings.ToLower(strings.TrimSpace(f.Unit))
	var b strings.Builder
	for _, c := range unit {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	if u := strings.Trim(b.String(), "_"); u != "" {
		return f.Key + "_" + u
	}
	return f.Key
}

// packageShapeOf is a package's shape: its settings, nothing else. A package
// without settings has no shape, and Complete refuses to publish it.
func packageShapeOf(ps *store.PackageSettings) packageShape {
	if ps == nil {
		return packageShape{}
	}
	return packageShape{
		VCPU:               trimDecPtr(ps.VCPU),
		MemoryGB:           trimDecPtr(ps.MemoryGB),
		VCPUGuaranteed:     trimDecPtr(ps.VCPUGuaranteed),
		MemoryGBGuaranteed: trimDecPtr(ps.MemoryGBGuaranteed),
		DiskGB:             trimDecPtr(ps.DiskGB),
	}
}

// Build builds the one document from a book, its matrix cells,
// its package settings, the features in matrix order and the icon of each
// group that has one. Only features with at least one cell in the book appear
// (floor items always do, as the floor); a plan with no cell for a feature
// reads not_offered.
func Build(pb store.PriceBook, features []store.Feature, cells []store.Entitlement, settings map[string]store.PackageSettings, groupIcons map[string]string) (Document, error) {
	digits := store.MinorUnitDigits(pb.Currency)
	doc := Document{Schema: Schema, CurrencyDecimals: digits, Currency: pb.Currency, PriceBook: pb.Name, PricesAsOf: pb.UpdatedAt.UTC().Format("2006-01-02"), Groups: []groupDoc{}, Floor: []floorItem{}, Packages: []packageDoc{}, Features: []packageFeature{}}
	for _, g := range store.FeatureGroups {
		doc.Groups = append(doc.Groups, groupDoc{Key: g.Key, Name: g.Name, Icon: iconOf(groupIcons[g.Key], g.Name, "")})
	}
	items := map[string]store.PriceItem{}
	for _, it := range pb.Items {
		items[it.SKU] = it
	}
	monthly := func(sku string) (string, error) {
		it, priced := items[sku]
		if !priced {
			return "", nil
		}
		m, err := rating.MonthlyAt(it.UnitPrice, digits)
		if err != nil {
			return "", fmt.Errorf("%s: %w", sku, err)
		}
		return string(m), nil
	}
	// The packages: the book's plan items, cheapest first.
	type plan struct {
		sku, slug string
		monthly   store.Decimal
	}
	var plans []plan
	for _, it := range pb.Items {
		if !strings.HasPrefix(it.SKU, store.PlanSKUPrefix) {
			continue
		}
		slug := strings.TrimPrefix(it.SKU, store.PlanSKUPrefix)
		if !store.PlanBillable(slug) || strings.Contains(slug, ".") {
			continue
		}
		m, err := rating.MonthlyAt(it.UnitPrice, digits)
		if err != nil {
			return doc, fmt.Errorf("plan %s: %w", it.SKU, err)
		}
		plans = append(plans, plan{sku: it.SKU, slug: slug, monthly: m})
	}
	sort.SliceStable(plans, func(i, j int) bool {
		a, _ := rating.CompareDecimals(plans[i].monthly, plans[j].monthly)
		return a < 0
	})
	cellOf := map[string]map[string]store.Entitlement{} // feature id → plan sku → cell
	for _, e := range cells {
		if cellOf[e.FeatureID] == nil {
			cellOf[e.FeatureID] = map[string]store.Entitlement{}
		}
		cellOf[e.FeatureID][e.PlanSKU] = e
	}
	// The shape and the `includes` of each plan: the shape (its settings)
	// plus every quantity feature the package includes.
	shapes := map[string]packageShape{}
	includes := map[string]map[string]store.Decimal{}
	for _, p := range plans {
		var ps *store.PackageSettings
		if s, ok := settings[p.sku]; ok {
			ps = &s
		}
		sh := packageShapeOf(ps)
		shapes[p.sku] = sh
		inc := map[string]store.Decimal{}
		if sh.VCPU != nil {
			inc["vcpu"] = *sh.VCPU
		}
		if sh.MemoryGB != nil {
			inc["memory_gb"] = *sh.MemoryGB
		}
		includes[p.sku] = inc
	}
	// The published cells per plan, kept for the step-up rule below.
	published := map[string]map[string]packageCell{} // feature key → plan sku → cell
	kinds := map[string]store.Feature{}
	for _, f := range features {
		if f.Group == store.FeatureGroupFloor {
			doc.Floor = append(doc.Floor, floorItem{Key: f.Key, Name: f.Name, Blurb: f.Blurb, Icon: iconOf(f.IconID, f.Name, f.IconBG)})
			continue
		}
		byPlan := cellOf[f.ID]
		if len(byPlan) == 0 {
			continue
		}
		kinds[f.Key] = f
		// included_from: the cheapest package that includes the feature; for
		// a level feature, the first package at a level above the cell's.
		firstIncluded := ""
		for _, p := range plans {
			if c, ok := byPlan[p.sku]; ok && c.State == store.EntitlementIncluded {
				firstIncluded = p.sku
				break
			}
		}
		firstLevelAbove := func(level int) string {
			for _, p := range plans {
				if c, ok := byPlan[p.sku]; ok && c.State != store.EntitlementNotOffered && c.Level != nil && *c.Level > level {
					return p.sku
				}
			}
			return ""
		}
		pf := packageFeature{Key: f.Key, Name: f.Name, Blurb: f.Blurb, Group: f.Group, Kind: f.Kind, Unit: f.Unit, Levels: f.Levels, AddonSKU: f.AddonSKU, Teaser: f.Teaser, Icon: iconOf(f.IconID, f.Name, f.IconBG), Cells: map[string]packageCell{}}
		if f.Kind == store.FeatureKindQuantity {
			// A quantity feature's SKU is the meter its included quantity is
			// an allowance on, never an add-on: the units above it are usage
			// (overage metered), priced by the package's grow.overage_rates.
			// The offer contract's addon_sku names an add-on (^addon\.), so
			// the document names none for it; the store keeps the meter.
			pf.AddonSKU = ""
		}
		published[f.Key] = map[string]packageCell{}
		for _, p := range plans {
			cell := packageCell{State: store.EntitlementNotOffered}
			c, has := byPlan[p.sku]
			if has {
				cell.State = c.State
				cell.Note = c.Note
			}
			switch f.Kind {
			case store.FeatureKindQuantity:
				if has && c.State == store.EntitlementIncluded {
					if c.IncludedQuantity != nil {
						q := TrimDec(*c.IncludedQuantity)
						cell.Quantity = &q
						includes[p.sku][IncludesKey(f)] = q
					}
					cell.Overage = c.Overage
					if cell.Overage == "" {
						cell.Overage = store.OverageMetered
					}
				}
			case store.FeatureKindLevel:
				if has && c.State != store.EntitlementNotOffered && c.Level != nil {
					lvl := *c.Level
					cell.Level = &lvl
					if c.GrowOnly {
						// The next level comes with grow mode: published
						// optional, grow-only, with no add-on and no price.
						cell.State, cell.GrowOnly = store.EntitlementOptional, true
						break
					}
					if c.State == store.EntitlementOptional && f.AddonSKU != "" {
						pm, err := monthly(f.AddonSKU)
						if err != nil {
							return doc, fmt.Errorf("add-on %w", err)
						}
						cell.NextLevelAddon = &nextLevelAddon{AddonSKU: f.AddonSKU, PriceMonth: pm}
					}
					// A level is always something the package has: the
					// published state is included, the next level the add-on.
					cell.State = store.EntitlementIncluded
				}
			default: // boolean, access
				if has && c.State == store.EntitlementOptional && c.GrowOnly {
					cell.GrowOnly = true
				} else if has && c.State == store.EntitlementOptional && f.AddonSKU != "" {
					cell.AddonSKU = f.AddonSKU
					pm, err := monthly(f.AddonSKU)
					if err != nil {
						return doc, fmt.Errorf("add-on %w", err)
					}
					cell.PriceMonth = pm
				}
			}
			// The hint, and the teaser.
			switch {
			case f.Kind == store.FeatureKindLevel && cell.Level != nil:
				cell.IncludedFrom = firstLevelAbove(*cell.Level)
			case f.Kind == store.FeatureKindLevel:
				cell.IncludedFrom = firstLevelAbove(-1)
			case cell.State != store.EntitlementIncluded:
				cell.IncludedFrom = firstIncluded
			}
			if cell.State == store.EntitlementNotOffered && f.Teaser && cell.IncludedFrom != "" {
				cell.State = CellStateTeaser
			}
			pf.Cells[p.sku] = cell
			published[f.Key][p.sku] = cell
		}
		doc.Features = append(doc.Features, pf)
	}
	// The packages, with their settings and the step-up rule against the next.
	for i, p := range plans {
		pd := packageDoc{SKU: p.sku, Name: store.PlanName(p.slug), PriceMonth: string(p.monthly), Shape: shapes[p.sku], Includes: includes[p.sku]}
		if s, ok := settings[p.sku]; ok {
			pd.Tagline, pd.Recommended, pd.AnnualMonthsFree = s.Tagline, s.Recommended, s.AnnualMonthsFree
			pd.Icon, pd.Accent, pd.Badge = iconOf(s.IconID, pd.Name, ""), s.Accent, s.Badge
			g, err := growDocOf(s, pb, items, digits)
			if err != nil {
				return doc, fmt.Errorf("package %s: %w", p.sku, err)
			}
			pd.Grow = g
		}
		if i+1 < len(plans) {
			n := plans[i+1]
			gap := new(big.Rat).Sub(ratOf(n.monthly), ratOf(p.monthly))
			sum := new(big.Rat)
			keys := []string{}
			for _, pf := range doc.Features {
				cp, cn := published[pf.Key][p.sku], published[pf.Key][n.sku]
				f := kinds[pf.Key]
				bundled, price := false, ""
				switch f.Kind {
				case store.FeatureKindBoolean:
					// A grow-only feature is not an add-on: nothing is
					// bundled by the step.
					bundled = cp.State == store.EntitlementOptional && !cp.GrowOnly && cn.State == store.EntitlementIncluded
					price = cp.PriceMonth
				case store.FeatureKindLevel:
					if cp.NextLevelAddon != nil && cp.Level != nil && cn.Level != nil && *cn.Level > *cp.Level {
						bundled, price = true, cp.NextLevelAddon.PriceMonth
					}
				}
				if !bundled {
					continue
				}
				keys = append(keys, pf.Key)
				if price != "" {
					sum.Add(sum, ratOf(store.Decimal(price)))
				}
			}
			// The rule: what the next package bundles is worth at least the
			// step. A step that bundles nothing makes no such claim, and
			// holds.
			pd.StepUp = &packageStepUp{
				NextSKU: n.sku, NextName: store.PlanName(n.slug),
				GapMonth:              gap.FloatString(digits),
				BundledAddonKeys:      keys,
				BundledAddonsSumMonth: sum.FloatString(digits),
				RuleHolds:             len(keys) == 0 || sum.Cmp(gap) >= 0,
			}
		}
		doc.Packages = append(doc.Packages, pd)
	}
	return doc, nil
}

// growDocOf is a package's grow block, nil when the package does not allow
// grow. The compute rates are the package's own (its settings, per unit per
// month, converted as every book item is: annual = × 12, unit through the
// book's divisor); disk and bandwidth are the book's flat meter prices. Each
// price_month is the unit price × 730 rounded once, so the storefront shows
// the figure the statement rates at.
func growDocOf(s store.PackageSettings, pb store.PriceBook, items map[string]store.PriceItem, digits int) (*growDoc, error) {
	if !s.GrowAllowed {
		return nil, nil
	}
	g := &growDoc{Allowed: true, OverageRates: []overageRateDoc{},
		Ceiling: store.GrowCeiling{VCPU: s.GrowCeilingVCPU, MemoryGB: s.GrowCeilingMemoryGB, DiskGB: s.GrowCeilingDiskGB, BandwidthMbps: s.GrowCeilingBandwidthMbps}}
	compute := func(key, sku, unit string, monthly *store.Decimal) error {
		if monthly == nil {
			return nil
		}
		annual, err := rating.Amount(*monthly, "12")
		if err != nil {
			return err
		}
		up, err := rating.UnitPrice(string(annual), pb.AnnualDivisor)
		if err != nil {
			return err
		}
		m, err := rating.MonthlyAt(up, digits)
		if err != nil {
			return err
		}
		g.OverageRates = append(g.OverageRates, overageRateDoc{Key: key, SKU: sku, Unit: unit, PriceMonth: string(m)})
		return nil
	}
	if err := compute("vcpu", store.SKUVCPU, "vCPU", s.OverageVCPUMonth); err != nil {
		return nil, err
	}
	if err := compute("memory", store.SKUMem, "GB", s.OverageMemGBMonth); err != nil {
		return nil, err
	}
	for _, m := range []struct{ key, sku, unit string }{{"disk", store.SKUPVC, "GB"}, {"bandwidth", store.SKUBandwidth, "Mbps"}} {
		it, ok := items[m.sku]
		if !ok {
			continue
		}
		pm, err := rating.MonthlyAt(it.UnitPrice, digits)
		if err != nil {
			return nil, err
		}
		g.OverageRates = append(g.OverageRates, overageRateDoc{Key: m.key, SKU: m.sku, Unit: m.unit, PriceMonth: string(pm)})
	}
	return g, nil
}

func ratOf(d store.Decimal) *big.Rat {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(string(d)))
	if !ok {
		return new(big.Rat)
	}
	return r
}

// Schema is the value of the field schema of the offer contract.
const Schema = "openova.io/commerce-offer/v1"

// Source is what Load reads of the store (store.Store).
type Source interface {
	ListFeatures(ctx context.Context) ([]store.Feature, error)
	PackageCells(ctx context.Context, priceBookID string) ([]store.Entitlement, error)
	PackageSettingsOf(ctx context.Context, priceBookID string) (map[string]store.PackageSettings, error)
	FeatureGroupIcons(ctx context.Context) (map[string]string, error)
}

// Load builds the document of one book, its items included, with the seller
// and the content hash. It is the document of both routes and of a
// publication.
func Load(ctx context.Context, src Source, pb store.PriceBook, seller string) (Document, error) {
	features, err := src.ListFeatures(ctx)
	if err != nil {
		return Document{}, err
	}
	cells, err := src.PackageCells(ctx, pb.ID)
	if err != nil {
		return Document{}, err
	}
	settings, err := src.PackageSettingsOf(ctx, pb.ID)
	if err != nil {
		return Document{}, err
	}
	groupIcons, err := src.FeatureGroupIcons(ctx)
	if err != nil {
		return Document{}, err
	}
	doc, err := Build(pb, features, cells, settings, groupIcons)
	if err != nil {
		return Document{}, err
	}
	doc.Seller = seller
	doc.ContentHash, err = contentHash(doc)
	return doc, err
}

// SellerOf is the seller of the offer: the Sovereign's FQDN of the
// CloudEvents source chargeback/<sovereign-fqdn> (EVENT_SOURCE), or "" when
// the source names none.
func SellerOf(source string) string {
	s, ok := strings.CutPrefix(source, "chargeback/")
	if !ok || strings.Contains(s, "/") {
		return ""
	}
	return s
}

// contentHash is content_hash of the offer contract: "sha256:" and the hex
// SHA-256 of the canonical JSON of the document without version,
// content_hash and published_at; object keys sorted at every level, no white
// space, numbers as written, no HTML escaping. It is the hash of offer.Hash
// in core/controllers/pkg/offer, which the engine does not import: the test
// of catalyst-api's consumer parses this package's testdata with it.
func contentHash(d Document) (string, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return "", err
	}
	return hashOf(raw)
}

// hashOf is the content hash of a document's bytes, as the offer contract
// defines it: refused when anything but white space follows the document.
func hashOf(raw []byte) (string, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return "", err
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", fmt.Errorf("data after the document")
	}
	delete(m, "version")
	delete(m, "content_hash")
	delete(m, "published_at")
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return "", err
	}
	sum := sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}
