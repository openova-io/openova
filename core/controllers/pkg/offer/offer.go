// Package offer is the commerce offer of a Sovereign: its price list and the
// package shapes the organization-controller renders as quota. The document
// and its rules 1 to 7 are the contract docs/contracts/commerce-offer.schema.json
// (the rules are listed in its description); the carrier ConfigMap is the one
// of docs/adr/0028-commerce-and-billing.md (B5). default-offer.json, embedded here, is the offer a Sovereign has before it
// publishes its own. Standard library only.
package offer

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// SchemaID is the value of the field schema.
const SchemaID = "openova.io/commerce-offer/v1"

// MaxBytes is the largest document (rule 6).
const MaxBytes = 512 << 10

// The carrier of the contract: one ConfigMap, these names, these annotations.
const (
	ConfigMapName       = "commerce-offer"
	ConfigMapNamespace  = "catalyst-system"
	DataKey             = "offer.json"
	ChangeIDAnnotation  = "catalyst.openova.io/change-id"
	VersionAnnotation   = "commerce.openova.io/offer-version"
	HashAnnotation      = "commerce.openova.io/offer-hash"
	ManagedByLabel      = "app.kubernetes.io/managed-by"
	ManagedByLabelValue = "flux"
)

//go:embed default-offer.json
var defaultBody []byte

// Document is the parsed offer. Field names follow the JSON of the schema.
type Document struct {
	Schema           string
	Version          int64
	ContentHash      string
	PublishedAt      time.Time
	Seller           string
	Currency         string
	CurrencyDecimals int
	PriceBook        string
	PricesAsOf       string
	Packages         []Package
	Features         []Feature
	Raw              []byte // the exact bytes that were parsed
}

// Package is one package of the offer.
type Package struct {
	SKU        string // "plan.m"
	Slug       string // "m": SKU without the "plan." prefix
	Name       string
	PriceMinor int64  // price_month in minor units
	VCPU       string // decimal string, cores
	MemoryGB   string // decimal string, GiB
	DiskGB     string // decimal string, GiB
	Grow       *Grow  // nil when the package has no grow block
}

// Grow is the grow block of a package.
type Grow struct {
	Allowed                               bool
	VCPU, MemoryGB, DiskGB, BandwidthMbps string // "" when the ceiling does not set the dimension
}

// Feature is one row of the comparison.
type Feature struct {
	Key, Name, Kind, AddonSKU string
	Levels                    []string
	Cells                     map[string]Cell // key: a package sku
}

// Cell is a feature on one package.
type Cell struct {
	State, AddonSKU, PriceMonth, IncludedFrom, Quantity, Overage string
	Level                                                        *int // nil when the cell has no level
}

// The wire form. A pointer is a required field (nil: absent); Parse refuses
// any JSON null, so nil never means null.
type (
	quantity string // a JSON string, or a JSON number read as its text
	icon     struct {
		Src *string `json:"src"`
		Alt *string `json:"alt"`
		Bg  string  `json:"bg"`
	}
	wireDoc struct {
		Schema           *string        `json:"schema"`
		Version          *int64         `json:"version"`
		ContentHash      *string        `json:"content_hash"`
		PublishedAt      *string        `json:"published_at"`
		Seller           *string        `json:"seller"`
		Currency         *string        `json:"currency"`
		CurrencyDecimals *int           `json:"currency_decimals"`
		PriceBook        *string        `json:"price_book"`
		PricesAsOf       *string        `json:"prices_as_of"`
		Packages         *[]wirePackage `json:"packages"`
		Features         *[]wireFeature `json:"features"`
		Groups           *[]wireGroup   `json:"groups"`
		Floor            *[]wireGroup   `json:"floor"`
	}
	wireGroup struct { // an item of groups (no blurb) or of floor
		Key   *string `json:"key"`
		Name  *string `json:"name"`
		Blurb *string `json:"blurb"`
		Icon  *icon   `json:"icon"`
	}
	wirePackage struct {
		SKU              *string              `json:"sku"`
		Name             *string              `json:"name"`
		Tagline          *string              `json:"tagline"`
		PriceMonth       *string              `json:"price_month"`
		Recommended      *bool                `json:"recommended"`
		AnnualMonthsFree *int                 `json:"annual_months_free"`
		Shape            *wireShape           `json:"shape"`
		StepUp           *wireStepUp          `json:"step_up"`
		Includes         *map[string]quantity `json:"includes"`
		Icon             *icon                `json:"icon"`
		Accent           string               `json:"accent"`
		Badge            string               `json:"badge"`
		Grow             *wireGrow            `json:"grow"`
	}
	wireShape struct {
		VCPU               *quantity `json:"vcpu"`
		MemoryGB           *quantity `json:"memory_gb"`
		DiskGB             *quantity `json:"disk_gb"`
		VCPUGuaranteed     *quantity `json:"vcpu_guaranteed"`
		MemoryGBGuaranteed *quantity `json:"memory_gb_guaranteed"`
	}
	wireStepUp struct {
		NextSKU               *string   `json:"next_sku"`
		NextName              *string   `json:"next_name"`
		GapMonth              *string   `json:"gap_month"`
		BundledAddonKeys      *[]string `json:"bundled_addon_keys"`
		BundledAddonsSumMonth *string   `json:"bundled_addons_sum_month"`
		RuleHolds             *bool     `json:"rule_holds"`
	}
	wireGrow struct {
		Allowed *bool `json:"allowed"`
		Ceiling *struct {
			VCPU          *quantity `json:"vcpu"`
			MemoryGB      *quantity `json:"memory_gb"`
			DiskGB        *quantity `json:"disk_gb"`
			BandwidthMbps *quantity `json:"bandwidth_mbps"`
		} `json:"ceiling"`
		OverageRates *[]struct {
			Key        *string `json:"key"`
			SKU        *string `json:"sku"`
			Unit       *string `json:"unit"`
			PriceMonth *string `json:"price_month"`
		} `json:"overage_rates"`
	}
	wireFeature struct {
		Key      *string              `json:"key"`
		Name     *string              `json:"name"`
		Blurb    string               `json:"blurb"`
		Group    *string              `json:"group"`
		Kind     *string              `json:"kind"`
		Unit     *string              `json:"unit"`
		Levels   *[]string            `json:"levels"`
		AddonSKU *string              `json:"addon_sku"`
		Teaser   *bool                `json:"teaser"`
		Icon     *icon                `json:"icon"`
		Cells    *map[string]wireCell `json:"cells"`
	}
	wireCell struct {
		State          *string   `json:"state"`
		AddonSKU       string    `json:"addon_sku"`
		PriceMonth     *string   `json:"price_month"`
		IncludedFrom   string    `json:"included_from"`
		Quantity       *quantity `json:"quantity"`
		Overage        string    `json:"overage"`
		Level          *int      `json:"level"`
		NextLevelAddon *struct {
			AddonSKU   *string `json:"addon_sku"`
			PriceMonth *string `json:"price_month"`
		} `json:"next_level_addon"`
		Note     string `json:"note"`
		GrowOnly bool   `json:"grow_only"`
	}
)

func (q *quantity) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*q = quantity(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("a quantity is a decimal string or a number, not %s", b)
	}
	*q = quantity(n)
	return nil
}

var (
	reHash     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	reCurrency = regexp.MustCompile(`^[A-Z]{3}$`)
	rePlanSKU  = regexp.MustCompile(`^plan\.[a-z0-9][a-z0-9-]{0,30}$`)
	reKey      = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)
	reAddonSKU = regexp.MustCompile(`^addon\.[a-z0-9][a-z0-9_.-]*$`)
	reMoney    = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,4})?$`)
	reQuantity = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,6})?$`)
	kinds      = map[string]bool{"boolean": true, "quantity": true, "level": true, "access": true}
	states     = map[string]bool{"included": true, "optional": true, "not_offered": true, "teaser": true}
	overages   = map[string]bool{"metered": true, "hard_cap": true, "unlimited": true}
)

// checker collects every violation of one document, in document order.
type checker struct{ errs []string }

func (c *checker) fail(format string, a ...any) { c.errs = append(c.errs, fmt.Sprintf(format, a...)) }

func (c *checker) need(path string, present bool) bool {
	if !present {
		c.fail("%s: required", path)
	}
	return present
}

func (c *checker) match(path string, re *regexp.Regexp, s *string) {
	if c.need(path, s != nil) && !re.MatchString(*s) {
		c.fail("%s: %q does not match %s", path, *s, re)
	}
}

func (c *checker) nonEmpty(path string, s *string) {
	if c.need(path, s != nil) && *s == "" {
		c.fail("%s: empty", path)
	}
}

func (c *checker) icon(path string, i *icon) {
	if i != nil {
		c.need(path+".src", i.Src != nil)
		c.need(path+".alt", i.Alt != nil)
	}
}

func (c *checker) qty(path string, q *quantity, required bool) {
	if q == nil {
		c.need(path, !required)
		return
	}
	if s := string(*q); !reQuantity.MatchString(s) {
		c.fail("%s: %q does not match %s", path, s, reQuantity)
	}
}

// money checks a money string: the pattern, and at most decimals digits after
// the point (rule 3).
func (c *checker) money(path string, s *string, decimals int) {
	c.match(path, reMoney, s)
	if s != nil {
		if i := strings.IndexByte(*s, '.'); i >= 0 && len(*s)-i-1 > decimals {
			c.fail("%s: %q has more than currency_decimals (%d) digits after the point (rule 3)", path, *s, decimals)
		}
	}
}

// Parse validates body against every rule of the contract and returns the
// document: the schema, the content hash, and rules 1 to 7. The error names
// every violation.
func Parse(body []byte) (*Document, error) {
	if len(body) > MaxBytes {
		return nil, fmt.Errorf("offer: %d bytes, more than %d (rule 6)", len(body), MaxBytes)
	}
	if !utf8.Valid(body) {
		return nil, errors.New("offer: not UTF-8")
	}
	if err := noNull(body); err != nil {
		return nil, err
	}
	var w wireDoc
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&w); err != nil {
		return nil, fmt.Errorf("offer: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("offer: data after the document")
	}
	c := &checker{}
	d := &Document{Raw: append([]byte(nil), body...)}
	if c.need("schema", w.Schema != nil) {
		if d.Schema = *w.Schema; d.Schema != SchemaID {
			c.fail("schema: %q, want %q", d.Schema, SchemaID)
		}
	}
	if c.need("version", w.Version != nil) {
		if d.Version = *w.Version; d.Version < 0 {
			c.fail("version: %d is below 0", d.Version)
		}
	}
	c.match("content_hash", reHash, w.ContentHash)
	if w.ContentHash != nil {
		d.ContentHash = *w.ContentHash
		if h, err := Hash(body); err != nil || h != d.ContentHash {
			c.fail("content_hash: %s is not the hash of the document, %s", d.ContentHash, h)
		}
	}
	if c.need("published_at", w.PublishedAt != nil) {
		t, err := time.Parse(time.RFC3339, *w.PublishedAt)
		if err != nil {
			c.fail("published_at: %q is not an RFC 3339 date-time", *w.PublishedAt)
		}
		d.PublishedAt = t
	}
	if c.need("seller", w.Seller != nil) {
		if d.Seller = *w.Seller; utf8.RuneCountInString(d.Seller) > 253 {
			c.fail("seller: longer than 253 characters")
		}
	}
	if w.Currency != nil {
		d.Currency = *w.Currency
	}
	c.match("currency", reCurrency, w.Currency)
	if c.need("currency_decimals", w.CurrencyDecimals != nil) {
		if d.CurrencyDecimals = *w.CurrencyDecimals; d.CurrencyDecimals < 0 || d.CurrencyDecimals > 4 {
			c.fail("currency_decimals: %d is not between 0 and 4", d.CurrencyDecimals)
		}
	}
	if c.need("price_book", w.PriceBook != nil) {
		if d.PriceBook = *w.PriceBook; utf8.RuneCountInString(d.PriceBook) > 128 {
			c.fail("price_book: longer than 128 characters")
		}
	}
	if c.need("prices_as_of", w.PricesAsOf != nil) {
		d.PricesAsOf = *w.PricesAsOf
		if _, err := time.Parse(time.DateOnly, d.PricesAsOf); err != nil {
			c.fail("prices_as_of: %q is not a date", d.PricesAsOf)
		}
	}
	if d.Version == 0 && d.Seller != "" {
		c.fail("seller: %q with version 0; the default offer has no seller (rule 5)", d.Seller)
	}
	for _, list := range []struct {
		name  string
		items *[]wireGroup
	}{{"groups", w.Groups}, {"floor", w.Floor}} {
		if !c.need(list.name, list.items != nil) {
			continue
		}
		for i, g := range *list.items {
			p := fmt.Sprintf("%s[%d]", list.name, i)
			if list.name == "groups" {
				c.match(p+".key", reKey, g.Key)
				if g.Blurb != nil {
					c.fail("%s.blurb: not a field of a group", p)
				}
			} else {
				c.need(p+".key", g.Key != nil)
			}
			c.nonEmpty(p+".name", g.Name)
			c.icon(p+".icon", g.Icon)
		}
	}
	c.need("packages", w.Packages != nil)
	if w.Packages != nil {
		if len(*w.Packages) == 0 {
			c.fail("packages: empty")
		}
		d.Packages = c.packages(*w.Packages, d.CurrencyDecimals)
	}
	if c.need("features", w.Features != nil) {
		d.Features = c.features(*w.Features, d.Packages, d.CurrencyDecimals)
	}
	if len(c.errs) > 0 {
		return nil, fmt.Errorf("offer: %s", strings.Join(c.errs, "; "))
	}
	return d, nil
}

func (c *checker) packages(in []wirePackage, decimals int) []Package {
	out := make([]Package, 0, len(in))
	seen := map[string]bool{}
	for i, w := range in {
		p := fmt.Sprintf("packages[%d]", i)
		var pk Package
		c.match(p+".sku", rePlanSKU, w.SKU)
		if w.SKU != nil {
			pk.SKU, pk.Slug = *w.SKU, strings.TrimPrefix(*w.SKU, "plan.")
			if seen[pk.SKU] {
				c.fail("%s.sku: %q is not unique (rule 1)", p, pk.SKU)
			}
			seen[pk.SKU] = true
		}
		c.nonEmpty(p+".name", w.Name)
		if w.Name != nil {
			pk.Name = *w.Name
		}
		c.need(p+".tagline", w.Tagline != nil)
		c.money(p+".price_month", w.PriceMonth, decimals)
		if w.PriceMonth != nil && reMoney.MatchString(*w.PriceMonth) {
			minor, err := minorUnits(*w.PriceMonth, decimals)
			if err != nil {
				c.fail("%s.price_month: %v", p, err)
			}
			pk.PriceMinor = minor
		}
		c.need(p+".recommended", w.Recommended != nil)
		if c.need(p+".annual_months_free", w.AnnualMonthsFree != nil) && (*w.AnnualMonthsFree < 0 || *w.AnnualMonthsFree > 11) {
			c.fail("%s.annual_months_free: %d is not between 0 and 11", p, *w.AnnualMonthsFree)
		}
		if c.need(p+".shape", w.Shape != nil) {
			s := w.Shape
			for _, dim := range []struct {
				name string
				q    *quantity
				into *string
			}{{"vcpu", s.VCPU, &pk.VCPU}, {"memory_gb", s.MemoryGB, &pk.MemoryGB}, {"disk_gb", s.DiskGB, &pk.DiskGB}} {
				c.qty(p+".shape."+dim.name, dim.q, true)
				if dim.q != nil {
					*dim.into = string(*dim.q)
					if strings.Trim(strings.Replace(*dim.into, ".", "", 1), "0") == "" {
						c.fail("%s.shape.%s: %q is not greater than zero (rule 7)", p, dim.name, *dim.into)
					}
				}
			}
			c.qty(p+".shape.vcpu_guaranteed", s.VCPUGuaranteed, false)
			c.qty(p+".shape.memory_gb_guaranteed", s.MemoryGBGuaranteed, false)
		}
		if su := w.StepUp; su != nil {
			c.need(p+".step_up.next_sku", su.NextSKU != nil)
			c.need(p+".step_up.next_name", su.NextName != nil)
			c.money(p+".step_up.gap_month", su.GapMonth, decimals)
			c.need(p+".step_up.bundled_addon_keys", su.BundledAddonKeys != nil)
			c.money(p+".step_up.bundled_addons_sum_month", su.BundledAddonsSumMonth, decimals)
			c.need(p+".step_up.rule_holds", su.RuleHolds != nil)
		}
		if c.need(p+".includes", w.Includes != nil) {
			for _, k := range sortedKeys(*w.Includes) {
				q := (*w.Includes)[k]
				c.qty(p+".includes."+k, &q, true)
			}
		}
		c.icon(p+".icon", w.Icon)
		if g := w.Grow; g != nil {
			pk.Grow = &Grow{}
			if c.need(p+".grow.allowed", g.Allowed != nil) {
				pk.Grow.Allowed = *g.Allowed
			}
			if c.need(p+".grow.ceiling", g.Ceiling != nil) {
				for _, dim := range []struct {
					name string
					q    *quantity
					into *string
				}{{"vcpu", g.Ceiling.VCPU, &pk.Grow.VCPU}, {"memory_gb", g.Ceiling.MemoryGB, &pk.Grow.MemoryGB},
					{"disk_gb", g.Ceiling.DiskGB, &pk.Grow.DiskGB}, {"bandwidth_mbps", g.Ceiling.BandwidthMbps, &pk.Grow.BandwidthMbps}} {
					c.qty(p+".grow.ceiling."+dim.name, dim.q, false)
					if dim.q != nil {
						*dim.into = string(*dim.q)
					}
				}
			}
			if c.need(p+".grow.overage_rates", g.OverageRates != nil) {
				for j, r := range *g.OverageRates {
					rp := fmt.Sprintf("%s.grow.overage_rates[%d]", p, j)
					c.need(rp+".key", r.Key != nil)
					c.need(rp+".sku", r.SKU != nil)
					c.need(rp+".unit", r.Unit != nil)
					c.money(rp+".price_month", r.PriceMonth, decimals)
				}
			}
		}
		out = append(out, pk)
	}
	return out
}

func (c *checker) features(in []wireFeature, pkgs []Package, decimals int) []Feature {
	skus := map[string]bool{}
	for _, p := range pkgs {
		skus[p.SKU] = true
	}
	out := make([]Feature, 0, len(in))
	for i, w := range in {
		p := fmt.Sprintf("features[%d]", i)
		var f Feature
		c.match(p+".key", reKey, w.Key)
		c.nonEmpty(p+".name", w.Name)
		c.need(p+".group", w.Group != nil)
		c.need(p+".teaser", w.Teaser != nil)
		c.icon(p+".icon", w.Icon)
		if w.Key != nil {
			f.Key = *w.Key
		}
		if w.Name != nil {
			f.Name = *w.Name
		}
		if c.need(p+".kind", w.Kind != nil) {
			if f.Kind = *w.Kind; !kinds[f.Kind] {
				c.fail("%s.kind: %q is not one of boolean, quantity, level, access", p, f.Kind)
			}
		}
		if f.Kind == "quantity" && w.Unit == nil {
			c.fail("%s.unit: required when kind is quantity", p)
		}
		if w.Levels != nil {
			f.Levels = *w.Levels
		}
		if f.Kind == "level" && len(f.Levels) < 2 {
			c.fail("%s.levels: at least two when kind is level", p)
		}
		if w.AddonSKU != nil {
			c.match(p+".addon_sku", reAddonSKU, w.AddonSKU)
			f.AddonSKU = *w.AddonSKU
		}
		if !c.need(p+".cells", w.Cells != nil) {
			out = append(out, f)
			continue
		}
		f.Cells = make(map[string]Cell, len(*w.Cells))
		for _, k := range sortedKeys(*w.Cells) {
			wc, cp := (*w.Cells)[k], fmt.Sprintf("%s.cells[%q]", p, k)
			if !skus[k] {
				c.fail("%s: %q is not the sku of a package of this document (rule 2)", cp, k)
			}
			cell := Cell{AddonSKU: wc.AddonSKU, IncludedFrom: wc.IncludedFrom, Overage: wc.Overage, Level: wc.Level}
			if c.need(cp+".state", wc.State != nil) {
				if cell.State = *wc.State; !states[cell.State] {
					c.fail("%s.state: %q is not one of included, optional, not_offered, teaser", cp, cell.State)
				}
			}
			if wc.PriceMonth != nil {
				c.money(cp+".price_month", wc.PriceMonth, decimals)
				cell.PriceMonth = *wc.PriceMonth
			}
			if wc.Quantity != nil {
				c.qty(cp+".quantity", wc.Quantity, true)
				cell.Quantity = string(*wc.Quantity)
			}
			if wc.Overage != "" && !overages[wc.Overage] {
				c.fail("%s.overage: %q is not one of metered, hard_cap, unlimited", cp, wc.Overage)
			}
			if wc.Level != nil && (*wc.Level < 0 || *wc.Level >= len(f.Levels)) {
				c.fail("%s.level: %d is not an index into the %d levels (rule 4)", cp, *wc.Level, len(f.Levels))
			}
			if n := wc.NextLevelAddon; n != nil {
				c.need(cp+".next_level_addon.addon_sku", n.AddonSKU != nil)
				if n.PriceMonth != nil {
					c.money(cp+".next_level_addon.price_month", n.PriceMonth, decimals)
				}
			}
			f.Cells[k] = cell
		}
		out = append(out, f)
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// noNull refuses a document with a JSON null anywhere: no field of the schema
// allows one.
func noNull(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("offer: %w", err)
		}
		if tok == nil {
			return errors.New("offer: a null value; no field of the offer may be null")
		}
	}
}

// minorUnits converts a money string that matches the money pattern into
// minor units of a currency with the given decimals.
func minorUnits(s string, decimals int) (int64, error) {
	whole, frac, _ := strings.Cut(s, ".")
	if len(frac) > decimals {
		return 0, fmt.Errorf("%q has more than %d digits after the point", s, decimals)
	}
	n, err := strconv.ParseInt(whole+frac+strings.Repeat("0", decimals-len(frac)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is out of range", s)
	}
	return n, nil
}

var defaultDoc, defaultErr = Parse(defaultBody)

// Default returns the embedded default offer (version 0). It never fails: a
// broken file fails the package's tests. The document is shared: read it, do
// not change it.
func Default() *Document {
	if defaultErr != nil {
		panic("offer: the embedded default offer is invalid: " + defaultErr.Error())
	}
	return defaultDoc
}

// PackageBySlug returns the package whose sku is "plan."+slug. Slug is
// lower-cased and trimmed first.
func (d *Document) PackageBySlug(slug string) (Package, bool) {
	sku := "plan." + strings.ToLower(strings.TrimSpace(slug))
	for _, p := range d.Packages {
		if p.SKU == sku {
			return p, true
		}
	}
	return Package{}, false
}

// Smallest returns the package with the lowest PriceMinor; ties are broken by
// sku in ascending order.
func (d *Document) Smallest() Package {
	best := d.Packages[0]
	for _, p := range d.Packages[1:] {
		if p.PriceMinor < best.PriceMinor || (p.PriceMinor == best.PriceMinor && p.SKU < best.SKU) {
			best = p
		}
	}
	return best
}

// Hash returns "sha256:<hex>" of the canonical JSON of body without its
// top-level fields version, content_hash and published_at. Canonical: object
// keys sorted by their bytes at every level, no white space between tokens,
// numbers as written, strings as encoding/json writes them with HTML escaping
// off (only the quote, the backslash, control characters, U+2028 and U+2029
// are escaped). The key order and the white space of body do not change it.
func Hash(body []byte) (string, error) {
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return "", fmt.Errorf("offer: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", errors.New("offer: data after the document")
	}
	delete(doc, "version")
	delete(doc, "content_hash")
	delete(doc, "published_at")
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return "", fmt.Errorf("offer: %w", err)
	}
	sum := sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ConfigMap renders the carrier object of the contract for a document, with
// keys sorted, as gitwrite expects. offer.json holds d.Raw byte for byte: as a
// literal block when its text allows one, else as a double-quoted string.
func ConfigMap(d *Document, changeID string) ([]byte, error) {
	if changeID == "" {
		return nil, errors.New("offer: a ConfigMap needs a change id")
	}
	var b bytes.Buffer
	b.WriteString("apiVersion: v1\ndata:\n  " + DataKey + ":")
	raw := string(d.Raw)
	if body, chomp, ok := literalBlock(raw); ok {
		b.WriteString(" |" + chomp + "\n")
		for _, line := range strings.Split(body, "\n") {
			if line != "" {
				b.WriteString("    " + line)
			}
			b.WriteByte('\n')
		}
	} else {
		b.WriteString(" " + strconv.QuoteToASCII(raw) + "\n")
	}
	fmt.Fprintf(&b, "kind: ConfigMap\nmetadata:\n  annotations:\n    %s: %s\n    %s: %s\n    %s: %s\n",
		ChangeIDAnnotation, strconv.QuoteToASCII(changeID),
		HashAnnotation, strconv.QuoteToASCII(d.ContentHash),
		VersionAnnotation, strconv.Quote(strconv.FormatInt(d.Version, 10)))
	fmt.Fprintf(&b, "  labels:\n    %s: %s\n  name: %s\n  namespace: %s\n", ManagedByLabel, ManagedByLabelValue, ConfigMapName, ConfigMapNamespace)
	return b.Bytes(), nil
}

// literalBlock returns the lines of raw for a YAML literal block and its
// chomping indicator, or false when the block could not hold raw exactly: a
// carriage return, a character YAML reads as a line break or does not allow,
// a first character that is a space, or more than one final line break.
func literalBlock(raw string) (body, chomp string, ok bool) {
	if raw == "" || raw[0] == ' ' || strings.HasSuffix(raw, "\n\n") {
		return "", "", false
	}
	for _, r := range raw {
		if r != '\n' && r != '\t' && (r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x2028 || r == 0x2029 || r == 0xfeff) {
			return "", "", false
		}
	}
	if strings.HasSuffix(raw, "\n") {
		return strings.TrimSuffix(raw, "\n"), "", true
	}
	return raw, "-", true
}
