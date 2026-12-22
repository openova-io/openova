package offerpub

// The import of the committed offer: an engine whose plans book carries no
// package (a fresh database, a restored one without the offer) adopts the
// offer the cluster holds — the commerce-offer ConfigMap a previous engine
// published — instead of writing the default offer over it. The document is
// read back into the default offer's form (offer.Offer) and the store writes
// it once (store.AdoptCommittedOffer); the committed version becomes this
// engine's newest, so its next publication is the version after it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/chargeback/internal/offer"
	"github.com/openova-io/openova/products/chargeback/internal/rating"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The committed offer's place in the cluster. They are the constants of
// core/controllers/pkg/offer (ConfigMapName, ConfigMapNamespace, DataKey,
// VersionAnnotation, HashAnnotation, MaxBytes), which the engine does not
// import: catalyst-api commits this ConfigMap to the Sovereign's intent after
// a publication, and the engine only reads it (internal/adapter/openova).
const (
	ConfigMapName      = "commerce-offer"
	ConfigMapNamespace = "catalyst-system"
	DataKey            = "offer.json"
	VersionAnnotation  = "commerce.openova.io/offer-version"
	HashAnnotation     = "commerce.openova.io/offer-hash"
	MaxBytes           = 512 << 10
)

// Committed is the offer the cluster holds: its version and content hash (the
// ConfigMap's annotations) and the document's bytes.
type Committed struct {
	Version int64
	Hash    string
	Body    []byte
}

// IsDefault reports whether the cluster holds the platform's default offer:
// version 0, which catalyst-api commits while no offer was ever published.
// There is nothing to import: the engine takes its own default offer and
// publishes version 1.
func (c Committed) IsDefault() bool { return c.Version == 0 }

// CommittedFrom reads the committed offer from the ConfigMap's annotations and
// data; false when it holds none (no version or a negative one, no hash, no
// document). Version 0 is the default offer (IsDefault) only when the document
// is version 0 too and is the one hashed: a published document under a wrong
// annotation is not read as an offer never published.
func CommittedFrom(annotations, data map[string]string) (Committed, bool) {
	v, err := strconv.ParseInt(strings.TrimSpace(annotations[VersionAnnotation]), 10, 64)
	if err != nil || v < 0 {
		return Committed{}, false
	}
	h := strings.TrimSpace(annotations[HashAnnotation])
	body := data[DataKey]
	if h == "" || strings.TrimSpace(body) == "" {
		return Committed{}, false
	}
	c := Committed{Version: v, Hash: h, Body: []byte(body)}
	if c.IsDefault() && !holdsVersionZero(c) {
		return Committed{}, false
	}
	return c, true
}

// holdsVersionZero reports whether c's document says version 0 and hashes to
// c's hash.
func holdsVersionZero(c Committed) bool {
	if h, err := hashOf(c.Body); err != nil || h != c.Hash {
		return false
	}
	var head struct {
		Version *int64 `json:"version"`
	}
	return json.Unmarshal(c.Body, &head) == nil && head.Version != nil && *head.Version == 0
}

// OfferOf reads the committed document back into the offer the store writes,
// for a plans book of the given annual divisor and currency, and returns the
// SKUs whose price the document states. It refuses a document that is not
// the one committed (its version or content hash differ), is not this
// contract, or is priced in another currency.
//
// What the document does not carry comes from the default offer: a plan's
// annual price where the published monthly figure is the default's, each
// item's unit and description, a quantity feature's meter, the meters no
// package states. A price the document states and the default offer does not
// is restored from its monthly figure (annual = monthly × divisor ÷ 730),
// refused when that figure does not read back. An icon not of the engine's
// own set is dropped.
func OfferOf(c Committed, divisor int, currency string) (offer.Offer, map[string]bool, error) {
	o, stated, err := offerOf(c, divisor, currency)
	if err != nil {
		return offer.Offer{}, nil, fmt.Errorf("committed offer version %d: %w", c.Version, err)
	}
	return o, stated, nil
}

func offerOf(c Committed, divisor int, currency string) (offer.Offer, map[string]bool, error) {
	doc, err := committedDocument(c, currency)
	if err != nil {
		return offer.Offer{}, nil, err
	}
	def, err := offer.Default()
	if err != nil {
		return offer.Offer{}, nil, err
	}
	icons, err := iconFiles()
	if err != nil {
		return offer.Offer{}, nil, err
	}
	icon := func(ic *iconDoc) *offer.Icon {
		if ic == nil {
			return nil
		}
		file, ok := icons[ic.Src]
		if !ok {
			return nil
		}
		return &offer.Icon{File: file, Alt: ic.Alt, BG: ic.BG}
	}
	digits := store.MinorUnitDigits(currency)
	p := newPricing(def, divisor, digits)

	out := offer.Document{Currency: doc.Currency, PriceBook: doc.PriceBook, Groups: []offer.Group{}, Floor: []offer.FloorItem{}, Packages: []offer.Package{}, Features: []offer.Feature{}}
	for _, g := range doc.Groups {
		out.Groups = append(out.Groups, offer.Group{Key: g.Key, Name: g.Name, Icon: icon(g.Icon)})
	}
	for _, f := range doc.Floor {
		out.Floor = append(out.Floor, offer.FloorItem{Key: f.Key, Name: f.Name, Blurb: f.Blurb, Icon: icon(f.Icon)})
	}
	// The packages: each a stated plan price, its meters stated by its grow.
	meterOf := map[string]string{} // overage-rate key → meter SKU
	seen := map[string]bool{}
	for _, pd := range doc.Packages {
		if seen[pd.SKU] {
			return offer.Offer{}, nil, fmt.Errorf("package %s appears twice", pd.SKU)
		}
		seen[pd.SKU] = true
		if !strings.HasPrefix(pd.SKU, offer.PlanPrefix) {
			return offer.Offer{}, nil, fmt.Errorf("package %s is not a plan", pd.SKU)
		}
		if strings.TrimSpace(pd.PriceMonth) == "" {
			return offer.Offer{}, nil, fmt.Errorf("package %s states no price", pd.SKU)
		}
		if err := p.state(pd.SKU, pd.PriceMonth, pd.Name); err != nil {
			return offer.Offer{}, nil, err
		}
		op := offer.Package{SKU: pd.SKU, Name: pd.Name, Tagline: pd.Tagline, PriceMonth: pd.PriceMonth, Recommended: pd.Recommended,
			AnnualMonthsFree: pd.AnnualMonthsFree, Includes: map[string]json.Number{}, Icon: icon(pd.Icon), Accent: pd.Accent, Badge: pd.Badge,
			Shape: offer.Shape{VCPU: numberOf(pd.Shape.VCPU), MemoryGB: numberOf(pd.Shape.MemoryGB), VCPUGuaranteed: numberOf(pd.Shape.VCPUGuaranteed),
				MemoryGBGuaranteed: numberOf(pd.Shape.MemoryGBGuaranteed), DiskGB: numberOf(pd.Shape.DiskGB)}}
		for k, v := range pd.Includes {
			op.Includes[k] = json.Number(TrimDec(v))
		}
		if s := pd.StepUp; s != nil {
			op.StepUp = &offer.StepUp{NextSKU: s.NextSKU, NextName: s.NextName, GapMonth: s.GapMonth, BundledAddonKeys: append([]string{}, s.BundledAddonKeys...),
				BundledAddonsSumMonth: s.BundledAddonsSumMonth, RuleHolds: s.RuleHolds}
		}
		if g := pd.Grow; g != nil {
			og := &offer.Grow{Allowed: g.Allowed, OverageRates: []offer.OverageRate{}, Ceiling: offer.Ceiling{VCPU: numberOf(g.Ceiling.VCPU),
				MemoryGB: numberOf(g.Ceiling.MemoryGB), DiskGB: numberOf(g.Ceiling.DiskGB), BandwidthMbps: numberOf(g.Ceiling.BandwidthMbps)}}
			for _, r := range g.OverageRates {
				sku, meter, ok := overageSKU(r.Key)
				if !ok || r.SKU != sku {
					return offer.Offer{}, nil, fmt.Errorf("package %s: overage rate %q at %q is not one this engine rates", pd.SKU, r.Key, r.SKU)
				}
				if meter {
					// Disk and bandwidth are the book's meters; vCPU and memory
					// are the package's own rates (its settings).
					if err := p.state(r.SKU, r.PriceMonth, ""); err != nil {
						return offer.Offer{}, nil, err
					}
					meterOf[r.Key] = r.SKU
				}
				og.OverageRates = append(og.OverageRates, offer.OverageRate{Key: r.Key, SKU: r.SKU, Unit: r.Unit, PriceMonth: r.PriceMonth})
			}
			op.Grow = og
		}
		out.Packages = append(out.Packages, op)
	}
	// The features: each add-on a cell prices is stated.
	defFeature := map[string]offer.Feature{}
	for _, f := range def.Document.Features {
		defFeature[f.Key] = f
	}
	features := map[string]bool{}
	for _, f := range doc.Features {
		if features[f.Key] {
			return offer.Offer{}, nil, fmt.Errorf("feature %s appears twice", f.Key)
		}
		features[f.Key] = true
		of := offer.Feature{Key: f.Key, Name: f.Name, Blurb: f.Blurb, Group: f.Group, Kind: f.Kind, Unit: f.Unit, Levels: append([]string(nil), f.Levels...),
			AddonSKU: f.AddonSKU, Teaser: f.Teaser, Icon: icon(f.Icon), Cells: map[string]offer.Cell{}}
		for sku := range f.Cells {
			if !seen[sku] {
				return offer.Offer{}, nil, fmt.Errorf("cell %s × %s is of no package", sku, f.Key)
			}
		}
		metered := false
		for _, pd := range doc.Packages {
			sku := pd.SKU
			c, ok := f.Cells[sku]
			if !ok {
				continue
			}
			oc := offer.Cell{State: c.State, AddonSKU: c.AddonSKU, PriceMonth: c.PriceMonth, IncludedFrom: c.IncludedFrom, Quantity: numberOf(c.Quantity),
				Overage: c.Overage, Note: c.Note, GrowOnly: c.GrowOnly}
			if c.Level != nil {
				l := *c.Level
				oc.Level = &l
			}
			if c.NextLevelAddon != nil {
				oc.NextLevelAddon = &offer.NextLevelAddon{AddonSKU: c.NextLevelAddon.AddonSKU, PriceMonth: c.NextLevelAddon.PriceMonth}
			}
			// The store prices a cell's add-on at its feature's: a cell
			// naming another is not what this engine publishes.
			for _, a := range []struct{ sku, price string }{{c.AddonSKU, c.PriceMonth}, {nextAddon(c), nextAddonPrice(c)}} {
				if a.sku == "" {
					continue
				}
				if a.sku != f.AddonSKU {
					return offer.Offer{}, nil, fmt.Errorf("cell %s × %s names add-on %s, its feature %q", sku, f.Key, a.sku, f.AddonSKU)
				}
				if a.price == "" {
					p.need(a.sku)
					continue
				}
				if err := p.state(a.sku, a.price, f.Name); err != nil {
					return offer.Offer{}, nil, err
				}
			}
			if f.Kind == store.FeatureKindQuantity && c.State == store.EntitlementIncluded && (c.Overage == "" || c.Overage == store.OverageMetered) {
				metered = true
			}
			of.Cells[sku] = oc
		}
		if f.Kind == store.FeatureKindQuantity && of.AddonSKU == "" {
			// The document names no meter for a quantity feature (the
			// contract's addon_sku is an add-on): the store's is the default
			// offer's, or the meter its overage rate names.
			if d, ok := defFeature[f.Key]; ok && d.AddonSKU != "" {
				of.AddonSKU = d.AddonSKU
			} else if m, ok := meterOf[f.Key]; ok {
				of.AddonSKU = m
			} else if metered {
				return offer.Offer{}, nil, fmt.Errorf("feature %s is metered above its included quantity, and no meter is known for it", f.Key)
			}
		}
		out.Features = append(out.Features, of)
	}
	// The meters every package rates above its allowance, at the default
	// offer's price where no package states one.
	for _, it := range def.PriceItems {
		if !strings.HasPrefix(it.SKU, offer.PlanPrefix) && !strings.HasPrefix(it.SKU, addonPrefix) {
			p.need(it.SKU)
		}
	}
	// An add-on named by a feature alone (no cell sells it, so the document
	// prices it nowhere): the default offer's price, or no add-on.
	for i, f := range out.Features {
		if f.AddonSKU == "" || p.known(f.AddonSKU) {
			continue
		}
		if _, ok := p.def[f.AddonSKU]; ok {
			p.need(f.AddonSKU)
		} else {
			out.Features[i].AddonSKU = ""
		}
	}
	items, err := p.items(c.Version)
	if err != nil {
		return offer.Offer{}, nil, err
	}
	o := offer.Offer{Comment: []string{fmt.Sprintf("imported from the committed offer version %d", c.Version)}, PriceItems: items, Document: out}
	b, err := json.Marshal(o)
	if err != nil {
		return offer.Offer{}, nil, err
	}
	if o, err = offer.Parse(b); err != nil {
		return offer.Offer{}, nil, err
	}
	stated := map[string]bool{}
	for sku := range p.stated {
		stated[sku] = true
	}
	return o, stated, nil
}

// committedDocument decodes the committed bytes, refusing anything but the
// document committed under c's version and hash.
func committedDocument(c Committed, currency string) (Document, error) {
	if len(c.Body) > MaxBytes {
		return Document{}, fmt.Errorf("the document is %d bytes, above %d", len(c.Body), MaxBytes)
	}
	h, err := hashOf(c.Body)
	if err != nil {
		return Document{}, fmt.Errorf("the document: %w", err)
	}
	if h != c.Hash {
		return Document{}, fmt.Errorf("the document hashes to %s, committed as %s", h, c.Hash)
	}
	var doc Document
	dec := json.NewDecoder(bytes.NewReader(c.Body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return Document{}, fmt.Errorf("the document: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Document{}, fmt.Errorf("the document: data after the document")
	}
	switch {
	case doc.Schema != Schema:
		return Document{}, fmt.Errorf("the document's schema is %q, not %q", doc.Schema, Schema)
	case doc.Version == nil || *doc.Version != c.Version:
		return Document{}, fmt.Errorf("the document is not version %d", c.Version)
	case doc.ContentHash != c.Hash:
		return Document{}, fmt.Errorf("the document's content_hash %q is not the committed %q", doc.ContentHash, c.Hash)
	case doc.Currency != currency:
		return Document{}, fmt.Errorf("the document is priced in %q, the plans book in %q", doc.Currency, currency)
	case doc.CurrencyDecimals != store.MinorUnitDigits(currency):
		return Document{}, fmt.Errorf("the document states %d decimals for %s, the engine %d", doc.CurrencyDecimals, currency, store.MinorUnitDigits(currency))
	}
	return doc, nil
}

// iconFiles maps the published src of each icon of the engine's own set to
// its file: an icon's id is the SHA-256 of its bytes.
func iconFiles() (map[string]string, error) {
	entries, err := fs.ReadDir(offer.Files, "icons")
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".svg") {
			continue
		}
		b, err := offer.IconBytes(e.Name())
		if err != nil {
			return nil, err
		}
		src := store.IconSrc(store.IconID(b))
		if _, ok := out[src]; !ok {
			out[src] = e.Name()
		}
	}
	return out, nil
}

// overageSKU is the SKU an overage rate's key is rated at, and whether it is a
// meter of the book (true) or a rate of the package's settings (false).
func overageSKU(key string) (sku string, meter, ok bool) {
	switch key {
	case "vcpu":
		return store.SKUVCPU, false, true
	case "memory":
		return store.SKUMem, false, true
	case "disk":
		return store.SKUPVC, true, true
	case "bandwidth":
		return store.SKUBandwidth, true, true
	}
	return "", false, false
}

func nextAddon(c packageCell) string {
	if c.NextLevelAddon == nil {
		return ""
	}
	return c.NextLevelAddon.AddonSKU
}

func nextAddonPrice(c packageCell) string {
	if c.NextLevelAddon == nil {
		return ""
	}
	return c.NextLevelAddon.PriceMonth
}

// numberOf is a document decimal as the offer's number, "" when absent.
func numberOf(d *store.Decimal) json.Number {
	if d == nil {
		return ""
	}
	return json.Number(TrimDec(*d))
}

const addonPrefix = "addon."

// pricing collects the price items of an imported offer: the prices the
// document states and the default offer's items it needs.
type pricing struct {
	def     map[string]offer.PriceItem
	order   []string // default items first, in the default offer's order
	divisor int
	digits  int
	stated  map[string]string // SKU → the monthly price the document states
	names   map[string]string // SKU → what the document calls it
	needed  map[string]bool   // SKU → named without a price
	seen    []string          // SKUs in first-use order
}

func newPricing(def offer.Offer, divisor, digits int) *pricing {
	p := &pricing{def: map[string]offer.PriceItem{}, divisor: divisor, digits: digits, stated: map[string]string{}, names: map[string]string{},
		needed: map[string]bool{}}
	for _, it := range def.PriceItems {
		p.def[it.SKU] = it
		p.order = append(p.order, it.SKU)
	}
	return p
}

func (p *pricing) known(sku string) bool { return p.stated[sku] != "" || p.needed[sku] }

func (p *pricing) use(sku string) {
	if !p.known(sku) {
		p.seen = append(p.seen, sku)
	}
}

// priceRE is a published price: a plain non-negative decimal.
var priceRE = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// state records the monthly price the document states for sku; two different
// prices for one SKU are refused.
func (p *pricing) state(sku, monthly, name string) error {
	if !priceRE.MatchString(monthly) {
		return fmt.Errorf("%s is priced at %q, not a price", sku, monthly)
	}
	if cur := p.stated[sku]; cur != "" {
		c, err := rating.CompareDecimals(store.Decimal(cur), store.Decimal(monthly))
		if err != nil {
			return err
		}
		if c != 0 {
			return fmt.Errorf("%s is priced at %s and at %s", sku, cur, monthly)
		}
		return nil
	}
	p.use(sku)
	p.stated[sku] = monthly
	if name != "" {
		p.names[sku] = name
	}
	return nil
}

// need records a SKU the offer names without a price.
func (p *pricing) need(sku string) {
	p.use(sku)
	p.needed[sku] = true
}

// items are the offer's price items: the default offer's order first, then
// the SKUs the default offer does not know, in the order the document names
// them.
func (p *pricing) items(version int64) ([]offer.PriceItem, error) {
	var order []string
	for _, sku := range p.order {
		if p.known(sku) {
			order = append(order, sku)
		}
	}
	for _, sku := range p.seen {
		if _, ok := p.def[sku]; !ok {
			order = append(order, sku)
		}
	}
	var out []offer.PriceItem
	for _, sku := range order {
		def, isDefault := p.def[sku]
		monthly := p.stated[sku]
		if monthly == "" {
			if !isDefault {
				// Only a cell's add-on reaches here (a feature's alone is
				// dropped before): sold, and priced nowhere.
				return nil, fmt.Errorf("add-on %s is sold and priced nowhere", sku)
			}
			out = append(out, def)
			continue
		}
		if isDefault {
			same, err := p.reads(def.AnnualPrice, monthly)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", sku, err)
			}
			if same {
				out = append(out, def)
				continue
			}
		}
		annual, err := p.annualOf(monthly)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", sku, err)
		}
		it := offer.PriceItem{SKU: sku, AnnualPrice: annual, Unit: def.Unit, Description: describe(sku, p.names[sku], version)}
		if !isDefault {
			if !strings.HasPrefix(sku, offer.PlanPrefix) && !strings.HasPrefix(sku, addonPrefix) {
				return nil, fmt.Errorf("meter %s is not one this engine knows", sku)
			}
			it.Unit = "plan-hour"
		}
		out = append(out, it)
	}
	return out, nil
}

// reads reports whether an annual price publishes as the monthly figure.
func (p *pricing) reads(annual, monthly string) (bool, error) {
	up, err := rating.UnitPrice(annual, p.divisor)
	if err != nil {
		return false, err
	}
	m, err := rating.MonthlyAt(up, p.digits)
	if err != nil {
		return false, err
	}
	c, err := rating.CompareDecimals(m, store.Decimal(monthly))
	if err != nil {
		return false, err
	}
	return c == 0, nil
}

// annualOf is the annual price a monthly figure is published from: monthly ×
// divisor ÷ 730 (the hours of a month), refused when it does not publish as
// that figure again.
func (p *pricing) annualOf(monthly string) (string, error) {
	r, ok := new(big.Rat).SetString(monthly)
	if !ok {
		return "", fmt.Errorf("%q is not a price", monthly)
	}
	r.Mul(r, big.NewRat(int64(p.divisor), 730))
	annual := string(TrimDec(store.Decimal(r.FloatString(8))))
	same, err := p.reads(annual, monthly)
	if err != nil {
		return "", err
	}
	if !same {
		return "", fmt.Errorf("no annual price publishes as %s a month", monthly)
	}
	return annual, nil
}

// describe is the description of an item the import prices: what it is, never
// its price (the book holds the price).
func describe(sku, name string, version int64) string {
	what := name
	switch {
	case what == "":
		what = sku
	case strings.HasPrefix(sku, offer.PlanPrefix):
		what = what + " package"
	default:
		what = what + " add-on"
	}
	return fmt.Sprintf("%s, as the committed offer version %d prices it", what, version)
}

// Import adopts the committed offer c into the store (store.AdoptCommittedOffer)
// when the store wants it, with the plans book's divisor and currency: the
// book's own when it exists, the built-in ones when it does not (the adoption
// creates it). The book is only read here, never created: a waiting engine
// writes no price before the import starts.
func Import(ctx context.Context, st *store.Store, c Committed, actor string) (store.DefaultOfferResult, error) {
	divisor, currency := store.PlanBookDivisor, "OMR"
	pb, err := st.GetPriceBookByName(ctx, store.PlanBookName)
	switch {
	case err == nil:
		currency = pb.Currency
		if pb.AnnualDivisor != 0 {
			divisor = pb.AnnualDivisor
		}
	case !errors.Is(err, store.ErrNotFound):
		return store.DefaultOfferResult{}, fmt.Errorf("the plans book: %w", err)
	}
	o, stated, err := OfferOf(c, divisor, currency)
	if err != nil {
		return store.DefaultOfferResult{}, err
	}
	return st.AdoptCommittedOffer(ctx, store.CommittedOffer{Version: c.Version, Hash: c.Hash, Document: json.RawMessage(c.Body), Offer: o, Stated: stated}, actor)
}
