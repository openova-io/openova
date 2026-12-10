// Package packages is the billing service's reader of the committed commerce
// offer: the document a Sovereign keeps in the ConfigMap
// catalyst-system/commerce-offer and catalyst-api serves, public and
// sessionless, at
//
//	GET <COMMERCE_OFFER_URL>   (in-cluster: …/api/v1/commerce/offer)
//
// The rules are the contract docs/contracts/commerce-offer.schema.json. Parse
// mirrors core/controllers/pkg/offer, which this module cannot import (its
// image is built from core/services alone); both tests read the shared
// core/controllers/pkg/offer/testdata/verdicts.json, which holds the two
// parsers equal. Money is parsed exactly, with integers, into thousandths
// (StorageDecimals); a price finer than that is valid but Unchargeable.
package packages

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// SchemaID is the value of the document's field schema.
const SchemaID = "openova.io/commerce-offer/v1"

// MaxBytes is the largest document (rule 6).
const MaxBytes = 512 << 10

// DefaultTTL is the longest time one fetched document is used.
const DefaultTTL = 60 * time.Second

// StorageDecimals is the scale billing stores every amount at: thousandths
// of the currency unit (the *_baisa columns).
const StorageDecimals = 3

// FailureHoldOff is how long a failed read is answered as it is, so an
// unreachable catalyst-api is not read once per waiting checkout.
const FailureHoldOff = 2 * time.Second

// OfferVersionHeader carries the document's version beside its ETag. The ETag
// leaves the version out, so a 304 alone cannot say the version is unchanged.
const OfferVersionHeader = "X-Offer-Version"

// AddonSKUPrefix marks an order add-on identifier as an offer add-on SKU;
// any other identifier stays on the order at no price.
const AddonSKUPrefix = "addon."

// PlanSKUPrefix is the prefix of a package sku: an order that names no
// package_sku is priced as PlanSKUPrefix + its plan id.
const PlanSKUPrefix = "plan."

// Cell states, as the contract spells them.
const (
	StateIncluded   = "included"
	StateOptional   = "optional"
	StateNotOffered = "not_offered"
	// StateTeaser is shown greyed on the storefront with an upgrade prompt;
	// like not_offered it cannot be bought on the package.
	StateTeaser = "teaser"
)

// ErrUnavailable: the offer cannot be read (no URL, a failed request, an
// answer other than 200 or 304, a body off the contract). Callers answer 503.
var ErrUnavailable = errors.New("offer unavailable")

// IsAddonSKU reports whether an order add-on identifier is an offer add-on SKU.
func IsAddonSKU(id string) bool { return strings.HasPrefix(id, AddonSKUPrefix) }

// ---------------------------------------------------------------------------
// Money — exact minor units.
// ---------------------------------------------------------------------------

// MinorUnits parses a money string exactly into minor units at the given
// decimals ("1.5" → 1500 at 3); anything else is an error.
func MinorUnits(s string, decimals int) (int64, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return 0, fmt.Errorf("money: empty amount")
	}
	whole, frac := raw, ""
	if i := strings.IndexByte(raw, '.'); i >= 0 {
		whole, frac = raw[:i], raw[i+1:]
		if strings.IndexByte(frac, '.') >= 0 {
			return 0, fmt.Errorf("money: %q has more than one decimal point", s)
		}
		if frac == "" {
			return 0, fmt.Errorf("money: %q ends in a decimal point", s)
		}
	}
	if whole == "" {
		return 0, fmt.Errorf("money: %q has no whole part", s)
	}
	if !digitsOnly(whole) || !digitsOnly(frac) {
		return 0, fmt.Errorf("money: %q is not an unsigned decimal", s)
	}
	if len(frac) > decimals {
		return 0, fmt.Errorf("money: %q has more than %d decimals", s, decimals)
	}
	frac += strings.Repeat("0", decimals-len(frac))
	digits := strings.TrimLeft(whole+frac, "0")
	if digits == "" {
		return 0, nil
	}
	if len(digits) > 18 {
		return 0, fmt.Errorf("money: %q is out of range", s)
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("money: %q: %w", s, err)
	}
	return n, nil
}

func digitsOnly(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// FormatMinor renders minor units as a money string (10500 → "10.500" at 3).
func FormatMinor(n int64, decimals int) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= decimals {
		s = strings.Repeat("0", decimals-len(s)+1) + s
	}
	out := s[:len(s)-decimals] + "." + s[len(s)-decimals:]
	if neg {
		out = "-" + out
	}
	return out
}

// ---------------------------------------------------------------------------
// The document.
// ---------------------------------------------------------------------------

// Document is the parsed offer, every price in thousandths.
type Document struct {
	Version     int64
	ContentHash string
	Currency    string
	// Decimals is the document's currency_decimals, the payment's scale.
	Decimals   int
	PriceBook  string
	PricesAsOf string
	Packages   []Package
	Features   []Feature
	// Raw is the exact bytes that were parsed; GET /billing/offer serves them.
	Raw []byte
}

// Package is one column of the table.
type Package struct {
	SKU        string
	Name       string
	PriceMinor int64
	// Includes is the package HEADLINE — the resources the package price
	// buys, keyed by dimension (DimVCPU …): vcpu, memory_gb and disk_gb from
	// the package shape, bandwidth_mbps from includes when stated.
	Includes Resources
	// Grow is the package's grow-mode offer; nil when the document has no
	// grow block on the package or does not allow grow on it.
	Grow *Grow
}

// Resource dimensions, as the document's shape, includes and grow.ceiling
// key them. Dimensions is their canonical order.
const (
	DimVCPU          = "vcpu"
	DimMemoryGB      = "memory_gb"
	DimDiskGB        = "disk_gb"
	DimBandwidthMbps = "bandwidth_mbps"
)

// Dimensions lists every resource dimension a grow ceiling may carry.
var Dimensions = []string{DimVCPU, DimMemoryGB, DimDiskGB, DimBandwidthMbps}

// Resources is a quantity per dimension. A missing key is "not stated".
type Resources map[string]float64

// Grow is a package's grow-mode offer: quota up to Ceiling, and usage above
// the allowance billed in arrears at OverageRates.
type Grow struct {
	Allowed bool
	// Ceiling holds the dimensions the document's grow.ceiling states.
	Ceiling Resources
	// OverageRates are the pay-per-use rates this package's overage is billed
	// at, in document order.
	OverageRates []OverageRate
}

// OverageRate is one pay-per-use rate a grow-mode overage is billed at.
type OverageRate struct {
	Key        string
	SKU        string
	Unit       string
	PriceMinor int64
	// Text is the rate as the document states it.
	Text string
}

// PriceMonth is the rate as a money string ("1.796"): the document's own
// text, or PriceMinor in thousandths when no text is set.
func (r OverageRate) PriceMonth() string {
	if r.Text != "" {
		return r.Text
	}
	return FormatMinor(r.PriceMinor, StorageDecimals)
}

// Feature is one row of the table; Cells is keyed by package SKU.
type Feature struct {
	Key  string
	Name string
	Kind string
	// Levels is a kind-level feature's ordered labels; Cell.Level indexes it.
	Levels []string
	// AddonSKU sells the feature; a package that includes it prices it at 0.
	AddonSKU string
	Cells    map[string]Cell
}

// Cell is how one feature is sold on one package.
type Cell struct {
	State        string
	AddonSKU     string
	PriceMinor   int64
	HasPrice     bool // the cell states price_month
	IncludedFrom string
	// Level is the index into Feature.Levels; nil when the cell carries none.
	Level *int
	// GrowOnly marks a feature available on this package ONLY in grow mode,
	// billed as usage (overage) and never as an add-on.
	GrowOnly bool
	// NextLevelAddon lifts an included level one step; nil when none.
	NextLevelAddon *NextLevelAddon
}

// NextLevelAddon is the add-on of a cell's next_level_addon.
type NextLevelAddon struct {
	AddonSKU   string
	PriceMinor int64
	HasPrice   bool // the document states price_month
}

// The wire form: a pointer is a required field; Parse refuses any null.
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
	states     = map[string]bool{StateIncluded: true, StateOptional: true, StateNotOffered: true, StateTeaser: true}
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

// money checks a money string's pattern and decimals (rule 3).
func (c *checker) money(path string, s *string, decimals int) {
	c.match(path, reMoney, s)
	if s != nil {
		if i := strings.IndexByte(*s, '.'); i >= 0 && len(*s)-i-1 > decimals {
			c.fail("%s: %q has more than currency_decimals (%d) digits after the point (rule 3)", path, *s, decimals)
		}
	}
}

// Unchargeable is the PriceMinor of a price finer than thousandths: the
// contract allows it, Parse accepts it, pricing refuses it (never rounds).
const Unchargeable int64 = -1

// price checks a money string like money and converts it to thousandths:
// false when absent or invalid, Unchargeable when finer.
func (c *checker) price(path string, s *string, decimals int) (int64, bool) {
	before := len(c.errs)
	c.money(path, s, decimals)
	if len(c.errs) != before {
		return 0, false
	}
	t := *s
	if i := strings.IndexByte(t, '.'); i >= 0 && len(t)-i-1 > StorageDecimals {
		if strings.Trim(t[i+1+StorageDecimals:], "0") != "" {
			return Unchargeable, true
		}
		t = t[:i+1+StorageDecimals]
	}
	minor, err := MinorUnits(t, StorageDecimals)
	if err != nil {
		c.fail("%s: %v", path, err)
		return 0, false
	}
	return minor, true
}

// amount returns the value of a quantity that matched the quantity pattern.
func amount(q quantity) (float64, bool) {
	if !reQuantity.MatchString(string(q)) {
		return 0, false
	}
	v, err := strconv.ParseFloat(string(q), 64)
	return v, err == nil
}

// Parse validates body against every rule of the contract and returns the
// document in thousandths; the error names every violation.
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
	if c.need("schema", w.Schema != nil) && *w.Schema != SchemaID {
		c.fail("schema: %q, want %q", *w.Schema, SchemaID)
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
		if _, err := time.Parse(time.RFC3339, *w.PublishedAt); err != nil {
			c.fail("published_at: %q is not an RFC 3339 date-time", *w.PublishedAt)
		}
	}
	seller := ""
	if c.need("seller", w.Seller != nil) {
		if seller = *w.Seller; utf8.RuneCountInString(seller) > 253 {
			c.fail("seller: longer than 253 characters")
		}
	}
	if w.Currency != nil {
		d.Currency = *w.Currency
	}
	c.match("currency", reCurrency, w.Currency)
	if c.need("currency_decimals", w.CurrencyDecimals != nil) {
		if d.Decimals = *w.CurrencyDecimals; d.Decimals < 0 || d.Decimals > 4 {
			c.fail("currency_decimals: %d is not between 0 and 4", d.Decimals)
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
	if d.Version == 0 && seller != "" {
		c.fail("seller: %q with version 0; the default offer has no seller (rule 5)", seller)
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
	if c.need("packages", w.Packages != nil) {
		if len(*w.Packages) == 0 {
			c.fail("packages: empty")
		}
		d.Packages = c.packages(*w.Packages, d.Decimals)
	}
	if c.need("features", w.Features != nil) {
		d.Features = c.features(*w.Features, d.Packages, d.Decimals)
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
		pk := Package{Includes: Resources{}}
		c.match(p+".sku", rePlanSKU, w.SKU)
		if w.SKU != nil {
			pk.SKU = *w.SKU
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
		pk.PriceMinor, _ = c.price(p+".price_month", w.PriceMonth, decimals)
		c.need(p+".recommended", w.Recommended != nil)
		if c.need(p+".annual_months_free", w.AnnualMonthsFree != nil) && (*w.AnnualMonthsFree < 0 || *w.AnnualMonthsFree > 11) {
			c.fail("%s.annual_months_free: %d is not between 0 and 11", p, *w.AnnualMonthsFree)
		}
		if c.need(p+".shape", w.Shape != nil) {
			s := w.Shape
			for _, dim := range []struct {
				name string
				q    *quantity
			}{{DimVCPU, s.VCPU}, {DimMemoryGB, s.MemoryGB}, {DimDiskGB, s.DiskGB}} {
				c.qty(p+".shape."+dim.name, dim.q, true)
				if dim.q == nil {
					continue
				}
				if v, ok := amount(*dim.q); ok {
					pk.Includes[dim.name] = v
				}
				if strings.Trim(strings.Replace(string(*dim.q), ".", "", 1), "0") == "" {
					c.fail("%s.shape.%s: %q is not greater than zero (rule 7)", p, dim.name, string(*dim.q))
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
			if q, ok := (*w.Includes)[DimBandwidthMbps]; ok {
				if v, ok := amount(q); ok {
					pk.Includes[DimBandwidthMbps] = v
				}
			}
		}
		c.icon(p+".icon", w.Icon)
		if g := w.Grow; g != nil {
			grow := &Grow{Ceiling: Resources{}}
			if c.need(p+".grow.allowed", g.Allowed != nil) {
				grow.Allowed = *g.Allowed
			}
			if c.need(p+".grow.ceiling", g.Ceiling != nil) {
				for _, dim := range []struct {
					name string
					q    *quantity
				}{{DimVCPU, g.Ceiling.VCPU}, {DimMemoryGB, g.Ceiling.MemoryGB}, {DimDiskGB, g.Ceiling.DiskGB}, {DimBandwidthMbps, g.Ceiling.BandwidthMbps}} {
					c.qty(p+".grow.ceiling."+dim.name, dim.q, false)
					if dim.q == nil {
						continue
					}
					if v, ok := amount(*dim.q); ok {
						grow.Ceiling[dim.name] = v
					}
				}
			}
			if c.need(p+".grow.overage_rates", g.OverageRates != nil) {
				for j, r := range *g.OverageRates {
					rp := fmt.Sprintf("%s.grow.overage_rates[%d]", p, j)
					rate := OverageRate{}
					if c.need(rp+".key", r.Key != nil) {
						rate.Key = *r.Key
					}
					if c.need(rp+".sku", r.SKU != nil) {
						rate.SKU = *r.SKU
					}
					if c.need(rp+".unit", r.Unit != nil) {
						rate.Unit = *r.Unit
					}
					if rate.PriceMinor, _ = c.price(rp+".price_month", r.PriceMonth, decimals); r.PriceMonth != nil {
						rate.Text = *r.PriceMonth
					}
					grow.OverageRates = append(grow.OverageRates, rate)
				}
			}
			if grow.Allowed {
				pk.Grow = grow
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
			cell := Cell{AddonSKU: wc.AddonSKU, IncludedFrom: wc.IncludedFrom, Level: wc.Level, GrowOnly: wc.GrowOnly}
			if c.need(cp+".state", wc.State != nil) {
				if cell.State = *wc.State; !states[cell.State] {
					c.fail("%s.state: %q is not one of included, optional, not_offered, teaser", cp, cell.State)
				}
			}
			if wc.PriceMonth != nil {
				cell.PriceMinor, cell.HasPrice = c.price(cp+".price_month", wc.PriceMonth, decimals)
			}
			if wc.Quantity != nil {
				c.qty(cp+".quantity", wc.Quantity, true)
			}
			if wc.Overage != "" && !overages[wc.Overage] {
				c.fail("%s.overage: %q is not one of metered, hard_cap, unlimited", cp, wc.Overage)
			}
			if wc.Level != nil && (*wc.Level < 0 || *wc.Level >= len(f.Levels)) {
				c.fail("%s.level: %d is not an index into the %d levels (rule 4)", cp, *wc.Level, len(f.Levels))
			}
			if n := wc.NextLevelAddon; n != nil {
				next := &NextLevelAddon{}
				if c.need(cp+".next_level_addon.addon_sku", n.AddonSKU != nil) {
					next.AddonSKU = *n.AddonSKU
				}
				if n.PriceMonth != nil {
					next.PriceMinor, next.HasPrice = c.price(cp+".next_level_addon.price_month", n.PriceMonth, decimals)
				}
				cell.NextLevelAddon = next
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

// noNull refuses a JSON null anywhere in the document.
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

// Hash is the content_hash: "sha256:<hex>" of the canonical JSON of body
// (keys sorted, no white space, numbers as written, no HTML escaping)
// without version, content_hash and published_at.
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

// PriceSource is the provenance stamp an order priced from this document
// carries: "offer:<version>".
func (d *Document) PriceSource() string {
	return fmt.Sprintf("offer:%d", d.Version)
}

// Package returns the package with the given SKU.
func (d *Document) Package(sku string) (Package, bool) {
	for _, p := range d.Packages {
		if p.SKU == sku {
			return p, true
		}
	}
	return Package{}, false
}

// featureForAddon finds the feature that sells addonSKU on ANY package. That
// is how "not offered on this package" is told apart from "not in the offer
// at all".
func (d *Document) featureForAddon(addonSKU string) (Feature, bool) {
	for _, f := range d.Features {
		if f.AddonSKU == addonSKU {
			return f, true
		}
		for _, c := range f.Cells {
			if c.AddonSKU == addonSKU || (c.NextLevelAddon != nil && c.NextLevelAddon.AddonSKU == addonSKU) {
				return f, true
			}
		}
	}
	return Feature{}, false
}

// ---------------------------------------------------------------------------
// Pricing.
// ---------------------------------------------------------------------------

// Line is one add-on on a priced order.
type Line struct {
	SKU        string
	Name       string
	PriceMinor int64
	// Redundant is set when the chosen package already includes the feature
	// the add-on sells: the line is kept at 0 so the receipt shows what the
	// customer ticked, and it is never an error.
	Redundant bool
}

// Quote is an order priced from the document.
type Quote struct {
	Currency    string
	PriceSource string
	PackageSKU  string
	PackageName string
	PlanMinor   int64
	Lines       []Line
}

// Total is the plan plus every line.
func (q *Quote) Total() int64 {
	t := q.PlanMinor
	for _, l := range q.Lines {
		t += l.PriceMinor
	}
	return t
}

// RefusedError says why an order cannot be priced from this document. It is
// the customer's mistake or a stale table, not an outage: callers answer 422
// and the message names the add-on and the package.
type RefusedError struct {
	PackageSKU string
	AddonSKU   string
	msg        string
}

func (e *RefusedError) Error() string { return e.msg }

// Refused builds a RefusedError from outside the package (the handler refuses
// a topology the package does not carry with the same error the add-on path
// uses, so the same 422 mapping applies).
func Refused(packageSKU, addonSKU, msg string) *RefusedError {
	return &RefusedError{PackageSKU: packageSKU, AddonSKU: addonSKU, msg: msg}
}

// Unpriceable refuses an order charged an Unchargeable price.
func Unpriceable(packageSKU, addonSKU, what string) *RefusedError {
	return &RefusedError{PackageSKU: packageSKU, AddonSKU: addonSKU,
		msg: fmt.Sprintf("the offer states %s on package %q finer than thousandths; billing stores %d decimals and cannot charge it",
			what, packageSKU, StorageDecimals)}
}

// Price prices package packageSKU with add-on SKUs as the storefront's quote
// does. Per add-on, the first feature whose cell on the package matches it
// decides: an optional cell selling it → its price; an included cell whose
// next_level_addon it is → that price, named "<feature> · <next level>"; an
// included cell of a feature it sells → 0, redundant. Anything else →
// *RefusedError naming the add-on and the package.
func (d *Document) Price(packageSKU string, addonSKUs []string) (*Quote, error) {
	pkg, ok := d.Package(packageSKU)
	if !ok {
		return nil, &RefusedError{PackageSKU: packageSKU,
			msg: fmt.Sprintf("package %q is not in the offer", packageSKU)}
	}
	if pkg.PriceMinor == Unchargeable {
		return nil, Unpriceable(pkg.SKU, "", "the package price")
	}
	q := &Quote{
		Currency:    d.Currency,
		PriceSource: d.PriceSource(),
		PackageSKU:  pkg.SKU,
		PackageName: pkg.Name,
		PlanMinor:   pkg.PriceMinor,
		Lines:       []Line{},
	}
	for _, sku := range addonSKUs {
		line, err := d.priceAddon(pkg, sku)
		if err != nil {
			return nil, err
		}
		q.Lines = append(q.Lines, line)
	}
	return q, nil
}

func (d *Document) priceAddon(pkg Package, sku string) (Line, error) {
	for _, f := range d.Features {
		cell, has := f.Cells[pkg.SKU]
		if !has {
			continue
		}
		switch {
		case cell.State == StateOptional && cell.AddonSKU == sku:
			if !cell.HasPrice {
				return Line{}, d.noPrice(pkg, sku, f)
			}
			if cell.PriceMinor == Unchargeable {
				return Line{}, Unpriceable(pkg.SKU, sku, fmt.Sprintf("add-on %q", sku))
			}
			return Line{SKU: sku, Name: f.Name, PriceMinor: cell.PriceMinor}, nil
		case cell.State == StateIncluded && cell.NextLevelAddon != nil && cell.NextLevelAddon.AddonSKU == sku:
			if !cell.NextLevelAddon.HasPrice {
				return Line{}, d.noPrice(pkg, sku, f)
			}
			if cell.NextLevelAddon.PriceMinor == Unchargeable {
				return Line{}, Unpriceable(pkg.SKU, sku, fmt.Sprintf("add-on %q", sku))
			}
			return Line{SKU: sku, Name: levelUpName(f, cell), PriceMinor: cell.NextLevelAddon.PriceMinor}, nil
		case cell.State == StateIncluded && f.AddonSKU == sku:
			return Line{SKU: sku, Name: f.Name, Redundant: true}, nil
		}
	}
	feat, known := d.featureForAddon(sku)
	if !known {
		return Line{}, &RefusedError{PackageSKU: pkg.SKU, AddonSKU: sku,
			msg: fmt.Sprintf("add-on %q is not in the offer (package %q)", sku, pkg.SKU)}
	}
	return Line{}, &RefusedError{PackageSKU: pkg.SKU, AddonSKU: sku,
		msg: fmt.Sprintf("add-on %q (%s) is not offered on package %q (%s)", sku, feat.Name, pkg.SKU, pkg.Name)}
}

func (d *Document) noPrice(pkg Package, sku string, f Feature) *RefusedError {
	return &RefusedError{PackageSKU: pkg.SKU, AddonSKU: sku,
		msg: fmt.Sprintf("add-on %q (%s) states no price on package %q (%s)", sku, f.Name, pkg.SKU, pkg.Name)}
}

// levelUpName is "<feature> · <next level>" (the feature at the last level).
func levelUpName(f Feature, cell Cell) string {
	next := 1
	if cell.Level != nil {
		next = *cell.Level + 1
	}
	if next < len(f.Levels) {
		return f.Name + " · " + f.Levels[next]
	}
	return f.Name
}

// DRTopologyKey is the level feature that carries a package's DR topology.
const DRTopologyKey = "dr_topology"

// DRActivePassive is the level label of the two-region topology.
const DRActivePassive = "active-passive"

// DRCell is how one package carries the disaster-recovery topology.
type DRCell struct {
	// Label is the package's own level ("single region", "active-passive").
	Label string
	// GrowOnly: active-passive in grow mode only, the standby as overage.
	GrowOnly bool
	// Next lifts the package one level; nil when the cell names none.
	Next *NextLevelAddon
	// NextLabel is Levels[level+1], empty at the last level; Next prices
	// active-passive only when NextLabel is DRActivePassive.
	NextLabel string
}

// DRTopology returns package packageSKU's dr_topology cell, and whether
// the document states one.
func (d *Document) DRTopology(packageSKU string) (DRCell, bool) {
	for _, f := range d.Features {
		if f.Key != DRTopologyKey || f.Kind != "level" {
			continue
		}
		c, has := f.Cells[packageSKU]
		if !has || c.Level == nil || *c.Level < 0 || *c.Level >= len(f.Levels) {
			return DRCell{}, false
		}
		dc := DRCell{Label: f.Levels[*c.Level], GrowOnly: c.GrowOnly, Next: c.NextLevelAddon}
		if *c.Level+1 < len(f.Levels) {
			dc.NextLabel = f.Levels[*c.Level+1]
		}
		return dc, true
	}
	return DRCell{}, false
}

// ---------------------------------------------------------------------------
// The client — one copy, at most DefaultTTL old.
// ---------------------------------------------------------------------------

// Client reads the offer from OfferURL and keeps the last copy for at most
// TTL (≤ DefaultTTL), revalidated with If-None-Match; an expired copy is
// never used when a read fails. An empty OfferURL is not configured.
type Client struct {
	// OfferURL is the full document URL (…/api/v1/commerce/offer).
	OfferURL string
	HTTP     *http.Client
	TTL      time.Duration

	// now is the clock; tests move it.
	now func() time.Time

	mu      sync.Mutex
	doc     *Document
	etag    string
	fetched time.Time
	// flight is the read in progress, shared by every request that waits.
	flight *flight
	// failErr, the last failed read, is answered until failAt+FailureHoldOff.
	failErr error
	failAt  time.Time
}

// flight is one read of the offer; done is closed once doc or err is set.
type flight struct {
	done chan struct{}
	doc  *Document
	err  error
}

// defaultReadTimeout bounds a read when the HTTP client has no timeout.
const defaultReadTimeout = 5 * time.Second

// NewClient builds a client for offerURL; a nil httpClient gets a 5 s timeout.
func NewClient(offerURL string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultReadTimeout}
	}
	return &Client{
		OfferURL: strings.TrimSpace(offerURL),
		HTTP:     httpClient,
		TTL:      DefaultTTL,
		now:      time.Now,
	}
}

// Configured reports whether a URL is set. A nil *Client is not configured.
func (c *Client) Configured() bool { return c != nil && c.OfferURL != "" }

// URL is the full document URL.
func (c *Client) URL() string { return c.OfferURL }

// Get returns a copy younger than the TTL, else revalidates or replaces it;
// failures wrap ErrUnavailable, never with an expired copy. One read (run) is
// shared by every waiting request; each leaves early only on its own ctx.
func (c *Client) Get(ctx context.Context) (*Document, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("%w: the offer URL is not configured", ErrUnavailable)
	}
	c.mu.Lock()
	now := c.clock()()
	if c.doc != nil && now.Sub(c.fetched) < c.ttl() {
		doc := c.doc
		c.mu.Unlock()
		return doc, nil
	}
	if c.failErr != nil && now.Sub(c.failAt) < FailureHoldOff {
		err := c.failErr
		c.mu.Unlock()
		return nil, err
	}
	f := c.flight
	if f == nil {
		f = &flight{done: make(chan struct{})}
		c.flight = f
		go c.run(ctx, f, c.doc, c.etag)
	}
	c.mu.Unlock()
	select {
	case <-f.done:
		return f.doc, f.err
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, ctx.Err())
	}
}

// run is the shared read f, on a context bounded by the HTTP client's timeout,
// not by the request that started it. A failure is answered as it is for
// FailureHoldOff from the moment the read returns, a timed-out read included.
func (c *Client) run(ctx context.Context, f *flight, prev *Document, etag string) {
	timeout := c.httpClient().Timeout
	if timeout <= 0 {
		timeout = defaultReadTimeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	started := c.clock()()
	doc, newETag, err := c.fetch(ctx, prev, etag)

	c.mu.Lock()
	c.flight = nil
	if err != nil {
		f.err = fmt.Errorf("%w: %v", ErrUnavailable, err)
		c.failErr, c.failAt = f.err, c.clock()()
	} else {
		f.doc = doc
		// The copy's age counts from the read's start: never younger than it is.
		c.doc, c.etag, c.fetched = doc, newETag, started
		c.failErr = nil
	}
	c.mu.Unlock()
	close(f.done)
}

// fetch reads the document, revalidating prev by its ETag. A 304 renews prev
// only when OfferVersionHeader names prev's version (the ETag leaves the
// version out); any other 304 is read again once, without If-None-Match.
func (c *Client) fetch(ctx context.Context, prev *Document, etag string) (*Document, string, error) {
	conditional := prev != nil && etag != ""
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL(), nil)
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("Accept", "application/json")
		if conditional {
			req.Header.Set("If-None-Match", etag)
		}
		resp, err := c.httpClient().Do(req)
		if err != nil {
			return nil, "", fmt.Errorf("GET %s: %w", c.URL(), err)
		}
		switch resp.StatusCode {
		case http.StatusNotModified:
			_ = resp.Body.Close()
			if !conditional {
				return nil, "", fmt.Errorf("GET %s: HTTP 304 with no copy to renew", c.URL())
			}
			if resp.Header.Get(OfferVersionHeader) == strconv.FormatInt(prev.Version, 10) {
				return prev, etag, nil
			}
			conditional = false
			continue
		case http.StatusOK:
		default:
			_ = resp.Body.Close()
			return nil, "", fmt.Errorf("GET %s: HTTP %d", c.URL(), resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
		_ = resp.Body.Close()
		if err != nil {
			return nil, "", fmt.Errorf("GET %s: read body: %w", c.URL(), err)
		}
		doc, err := Parse(body)
		if err != nil {
			return nil, "", err
		}
		return doc, resp.Header.Get("ETag"), nil
	}
}

// ttl is the configured TTL, bounded by DefaultTTL.
func (c *Client) ttl() time.Duration {
	if c.TTL <= 0 || c.TTL > DefaultTTL {
		return DefaultTTL
	}
	return c.TTL
}

func (c *Client) clock() func() time.Time {
	if c.now == nil {
		return time.Now
	}
	return c.now
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}
