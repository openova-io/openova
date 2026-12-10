package packages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The default offer catalyst-api serves until a sovereign-admin commits one.
// Its hash is written out here, not computed by the code under test.
const (
	defaultOfferPath = "../../../controllers/pkg/offer/default-offer.json"
	defaultOfferHash = "sha256:3fc0a4505fe5c4f28ef455aeb04658f70af55036b34f73cd2aa810541597846a"
)

type obj = map[string]any

func defaultOfferBytes(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(defaultOfferPath)
	if err != nil {
		t.Fatalf("read the default offer: %v", err)
	}
	return b
}

// readOffer is the default offer as a tree a test can change.
func readOffer(t *testing.T) obj {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(defaultOfferBytes(t)))
	dec.UseNumber()
	var m obj
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode the default offer: %v", err)
	}
	return m
}

func marshal(t *testing.T, m obj) []byte {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// seal sets content_hash to the hash of the changed document, as the
// publisher does, so a test reaches the rule it changes.
func seal(t *testing.T, m obj) []byte {
	t.Helper()
	h, err := Hash(marshal(t, m))
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	m["content_hash"] = h
	return marshal(t, m)
}

func pkgAt(m obj, i int) obj     { return m["packages"].([]any)[i].(obj) }
func featureAt(m obj, i int) obj { return m["features"].([]any)[i].(obj) }

// The contract's verdicts (core/controllers/pkg/offer/testdata/verdicts.json),
// read by the contract's own test too: billing cannot import the contract's
// parser (its own Go module and image), so this test holds the two parsers to
// the same verdict on every case and fails the day one of them differs.
const verdictsPath = "../../../controllers/pkg/offer/testdata/verdicts.json"

type verdictCase struct {
	Name   string                     `json:"name"`
	Set    map[string]json.RawMessage `json:"set"`
	Delete []string                   `json:"delete"`
	Accept bool                       `json:"accept"`
}

// parentOf walks a '/'-separated path to the node holding its last part.
func parentOf(t *testing.T, root any, path string) (any, string) {
	t.Helper()
	parts := strings.Split(path, "/")
	cur := root
	for _, p := range parts[:len(parts)-1] {
		switch n := cur.(type) {
		case obj:
			cur = n[p]
		case []any:
			i, err := strconv.Atoi(p)
			if err != nil || i < 0 || i >= len(n) {
				t.Fatalf("%s: no index %q", path, p)
			}
			cur = n[i]
		default:
			t.Fatalf("%s: %q is not an object or an array", path, p)
		}
	}
	return cur, parts[len(parts)-1]
}

func applyVerdict(t *testing.T, doc obj, c verdictCase) {
	t.Helper()
	for path, raw := range c.Set {
		var v any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("%s: %s: %v", c.Name, path, err)
		}
		switch n, key := parentOf(t, doc, path); p := n.(type) {
		case obj:
			p[key] = v
		case []any:
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(p) {
				t.Fatalf("%s: %s: no index", c.Name, path)
			}
			p[i] = v
		default:
			t.Fatalf("%s: %s: no parent", c.Name, path)
		}
	}
	for _, path := range c.Delete {
		n, key := parentOf(t, doc, path)
		p, ok := n.(obj)
		if _, has := p[key]; !ok || !has {
			t.Fatalf("%s: %s: nothing to delete", c.Name, path)
		}
		delete(p, key)
	}
}

func TestParseReachesTheContractsVerdicts(t *testing.T) {
	raw, err := os.ReadFile(verdictsPath)
	var f struct {
		Cases []verdictCase `json:"cases"`
	}
	if err = errors.Join(err, json.Unmarshal(raw, &f)); err != nil || len(f.Cases) < 20 {
		t.Fatalf("%d cases, %v", len(f.Cases), err)
	}
	for _, c := range f.Cases {
		m := readOffer(t)
		applyVerdict(t, m, c)
		if _, err := Parse(seal(t, m)); (err == nil) != c.Accept {
			t.Errorf("%s: the contract's verdict is accept=%v; billing's Parse said %v", c.Name, c.Accept, err)
		}
	}
}
func cellOf(m obj, f int, sku string) obj {
	return featureAt(m, f)["cells"].(obj)[sku].(obj)
}

// shop is the default offer plus a backup add-on sold four ways: not offered
// on S, optional at 5.500 on M, optional with no price on L, included on XL.
func shop(t *testing.T) obj {
	t.Helper()
	m := readOffer(t)
	m["features"] = append(m["features"].([]any), obj{
		"key": "backup", "name": "Backup", "group": "resilience", "kind": "boolean",
		"teaser": false, "addon_sku": "addon.backup",
		"cells": obj{
			"plan.s":  obj{"state": "not_offered"},
			"plan.m":  obj{"state": "optional", "addon_sku": "addon.backup", "price_month": "5.500"},
			"plan.l":  obj{"state": "optional", "addon_sku": "addon.backup"},
			"plan.xl": obj{"state": "included"},
		},
	})
	return m
}

func mustParse(t *testing.T, body []byte) *Document {
	t.Helper()
	d, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return d
}

func TestDefaultOfferParses(t *testing.T) {
	body := defaultOfferBytes(t)
	if h, err := Hash(body); err != nil || h != defaultOfferHash {
		t.Fatalf("Hash(default offer) = %q, %v; want %q", h, err, defaultOfferHash)
	}
	d := mustParse(t, body)
	if d.Version != 0 || d.ContentHash != defaultOfferHash || d.Currency != "OMR" || d.Decimals != 3 ||
		d.PriceBook != "default" || d.PricesAsOf != "2026-11-12" {
		t.Fatalf("header = %d %q %q %d %q %q", d.Version, d.ContentHash, d.Currency, d.Decimals, d.PriceBook, d.PricesAsOf)
	}
	if !bytes.Equal(d.Raw, body) {
		t.Fatal("Raw is not the parsed bytes")
	}
	if got := d.PriceSource(); got != "offer:0" {
		t.Fatalf("PriceSource = %q, want offer:0", got)
	}
	want := map[string]int64{"plan.s": 2490, "plan.m": 4490, "plan.l": 7990, "plan.xl": 13990}
	if len(d.Packages) != len(want) {
		t.Fatalf("%d packages, want %d", len(d.Packages), len(want))
	}
	for _, p := range d.Packages {
		if p.PriceMinor != want[p.SKU] || p.Grow != nil {
			t.Errorf("%s: price %d grow %v; want %d and no grow", p.SKU, p.PriceMinor, p.Grow, want[p.SKU])
		}
	}
	m, _ := d.Package("plan.m")
	if !reflect.DeepEqual(m.Includes, Resources{DimVCPU: 2, DimMemoryGB: 4, DimDiskGB: 50}) || m.Name != "M" {
		t.Fatalf("plan.m = %q %v", m.Name, m.Includes)
	}
	if _, ok := d.Package("plan.zz"); ok {
		t.Fatal("Package(plan.zz) found")
	}
}

func TestHashLeavesOutVersionAndDateButNotPrices(t *testing.T) {
	m := readOffer(t)
	m["version"] = json.Number("7")
	m["published_at"] = "2027-01-01T00:00:00Z"
	m["content_hash"] = "sha256:anything"
	if h, _ := Hash(marshal(t, m)); h != defaultOfferHash {
		t.Fatalf("hash with a new version and date = %q, want %q", h, defaultOfferHash)
	}
	pkgAt(m, 0)["price_month"] = "2.590"
	if h, _ := Hash(marshal(t, m)); h == defaultOfferHash {
		t.Fatal("a changed price kept the hash")
	}
	if _, err := Hash([]byte(`{} {}`)); err == nil || !strings.Contains(err.Error(), "data after the document") {
		t.Fatalf("Hash of two documents: %v", err)
	}
}

func TestParseRules(t *testing.T) {
	zeros := "sha256:" + strings.Repeat("0", 64)
	cases := []struct {
		name string
		// edit changes the default offer; raw, when set, makes the body.
		edit   func(m obj)
		unseal bool
		raw    func(sealed []byte) []byte
		want   []string // nil: Parse accepts it
	}{
		{name: "the default offer"},
		{name: "a seller with version 1", edit: func(m obj) { m["seller"] = "Acme"; m["version"] = json.Number("1") }},
		{name: "a currency of 4 decimals at 3-decimal prices", edit: func(m obj) { m["currency_decimals"] = json.Number("4") }},
		{name: "a seller on version 0", edit: func(m obj) { m["seller"] = "Acme" },
			want: []string{`seller: "Acme" with version 0; the default offer has no seller (rule 5)`}},
		{name: "a null", edit: func(m obj) { m["seller"] = nil },
			want: []string{"offer: a null value; no field of the offer may be null"}},
		{name: "an unknown field", edit: func(m obj) { m["discount"] = "10" }, want: []string{`unknown field "discount"`}},
		{name: "another schema", edit: func(m obj) { m["schema"] = "openova.io/commerce-offer/v2" },
			want: []string{`schema: "openova.io/commerce-offer/v2", want "openova.io/commerce-offer/v1"`}},
		{name: "a hash that is not the document's", edit: func(m obj) { m["content_hash"] = zeros }, unseal: true,
			want: []string{"content_hash: " + zeros + " is not the hash of the document, " + defaultOfferHash}},
		{name: "a price changed after sealing", edit: func(m obj) { pkgAt(m, 0)["price_month"] = "2.590" }, unseal: true,
			want: []string{"content_hash: " + defaultOfferHash + " is not the hash of the document"}},
		{name: "a version below 0", edit: func(m obj) { m["version"] = json.Number("-1") }, want: []string{"version: -1 is below 0"}},
		{name: "a date that is not a date-time", edit: func(m obj) { m["published_at"] = "yesterday" },
			want: []string{`published_at: "yesterday" is not an RFC 3339 date-time`}},
		{name: "currency_decimals 5", edit: func(m obj) { m["currency_decimals"] = json.Number("5") },
			want: []string{"currency_decimals: 5 is not between 0 and 4"}},
		{name: "every violation is named", edit: func(m obj) { m["currency_decimals"] = json.Number("5"); m["version"] = json.Number("-1") },
			want: []string{"version: -1 is below 0; ", "currency_decimals: 5 is not between 0 and 4"}},
		{name: "a duplicate sku", edit: func(m obj) { pkgAt(m, 1)["sku"] = "plan.s" },
			want: []string{`packages[1].sku: "plan.s" is not unique (rule 1)`}},
		{name: "a cell on no package", edit: func(m obj) { featureAt(m, 0)["cells"].(obj)["plan.zz"] = obj{"state": "included", "level": 0} },
			want: []string{`features[0].cells["plan.zz"]: "plan.zz" is not the sku of a package of this document (rule 2)`}},
		{name: "a level past the last", edit: func(m obj) { cellOf(m, 0, "plan.m")["level"] = json.Number("2") },
			want: []string{`features[0].cells["plan.m"].level: 2 is not an index into the 2 levels (rule 4)`}},
		{name: "a zero vcpu", edit: func(m obj) { pkgAt(m, 0)["shape"].(obj)["vcpu"] = "0.00" },
			want: []string{`packages[0].shape.vcpu: "0.00" is not greater than zero (rule 7)`}},
		{name: "a price finer than the currency", edit: func(m obj) { pkgAt(m, 0)["price_month"] = "2.4901" },
			want: []string{`packages[0].price_month: "2.4901" has more than currency_decimals (3) digits after the point (rule 3)`}},
		{name: "a 4-decimal price the contract allows", edit: func(m obj) {
			m["currency_decimals"] = json.Number("4")
			cellOf(m, 0, "plan.s")["next_level_addon"].(obj)["price_month"] = "5.0001"
		}},
		{name: "no packages", edit: func(m obj) { m["packages"] = []any{}; m["features"] = []any{} }, want: []string{"offer: packages: empty"}},
		{name: "a package without a tagline", edit: func(m obj) { delete(pkgAt(m, 0), "tagline") },
			want: []string{"packages[0].tagline: required"}},
		{name: "a year of free months", edit: func(m obj) { pkgAt(m, 0)["annual_months_free"] = json.Number("12") },
			want: []string{"packages[0].annual_months_free: 12 is not between 0 and 11"}},
		{name: "a kind that is not a kind", edit: func(m obj) { featureAt(m, 0)["kind"] = "tier" },
			want: []string{`features[0].kind: "tier" is not one of boolean, quantity, level, access`}},
		{name: "a state that is not a state", edit: func(m obj) { cellOf(m, 0, "plan.s")["state"] = "maybe" },
			want: []string{`features[0].cells["plan.s"].state: "maybe" is not one of included, optional, not_offered, teaser`}},
		{name: "a grow block without a ceiling", edit: func(m obj) { pkgAt(m, 0)["grow"] = obj{"allowed": true, "overage_rates": []any{}} },
			want: []string{"packages[0].grow.ceiling: required"}},
		{name: "an empty body", raw: func([]byte) []byte { return nil }, want: []string{"offer: EOF"}},
		{name: "data after the document", raw: func(b []byte) []byte { return append(b, " {}"...) },
			want: []string{"offer: data after the document"}},
		{name: "more than the size limit", raw: func(b []byte) []byte { return append(b, bytes.Repeat([]byte(" "), 524288)...) },
			want: []string{"bytes, more than 524288 (rule 6)"}},
		{name: "not UTF-8", raw: func(b []byte) []byte { return bytes.Replace(b, []byte("growing"), []byte("grow\xffng"), 1) },
			want: []string{"offer: not UTF-8"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := readOffer(t)
			if tc.edit != nil {
				tc.edit(m)
			}
			var body []byte
			if tc.unseal {
				body = marshal(t, m)
			} else {
				body = seal(t, m)
			}
			if tc.raw != nil {
				body = tc.raw(body)
			}
			d, err := Parse(body)
			if tc.want == nil {
				if err != nil || d == nil {
					t.Fatalf("Parse refused a valid offer: %v", err)
				}
				return
			}
			if err == nil || d != nil {
				t.Fatalf("Parse accepted it (doc %v); want %q", d != nil, tc.want)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q\n does not say %q", err, w)
				}
			}
		})
	}
}

func TestParseGrow(t *testing.T) {
	m := readOffer(t)
	rates := []any{obj{"key": "vcpu", "sku": "overage.vcpu", "unit": "vcpu-month", "price_month": "1.796"}}
	pkgAt(m, 1)["grow"] = obj{"allowed": true, "ceiling": obj{"vcpu": "8", "memory_gb": "16"}, "overage_rates": rates}
	pkgAt(m, 2)["grow"] = obj{"allowed": false, "ceiling": obj{"vcpu": "8"}, "overage_rates": rates}
	d := mustParse(t, seal(t, m))
	pm, _ := d.Package("plan.m")
	want := &Grow{Allowed: true, Ceiling: Resources{DimVCPU: 8, DimMemoryGB: 16},
		OverageRates: []OverageRate{{Key: "vcpu", SKU: "overage.vcpu", Unit: "vcpu-month", PriceMinor: 1796, Text: "1.796"}}}
	if !reflect.DeepEqual(pm.Grow, want) {
		t.Fatalf("plan.m grow = %+v, want %+v", pm.Grow, want)
	}
	if got := pm.Grow.OverageRates[0].PriceMonth(); got != "1.796" {
		t.Fatalf("PriceMonth = %q", got)
	}
	if got := (OverageRate{PriceMinor: 1796}).PriceMonth(); got != "1.796" {
		t.Fatalf("PriceMonth without text = %q", got)
	}
	for _, sku := range []string{"plan.s", "plan.l"} {
		if p, _ := d.Package(sku); p.Grow != nil {
			t.Errorf("%s: grow %+v, want none (absent or not allowed)", sku, p.Grow)
		}
	}
}

// A currency of 4 decimals: the contract accepts every price below, and so
// does Parse. A zero past the thousandths is priced exactly; a nonzero one is
// Unchargeable, and an order charged it is refused, never rounded.
func TestFourDecimalPrices(t *testing.T) {
	m := readOffer(t)
	m["currency_decimals"] = json.Number("4")
	pkgAt(m, 1)["price_month"] = "4.4901"
	pkgAt(m, 2)["price_month"] = "7.9900"
	cellOf(m, 0, "plan.s")["next_level_addon"].(obj)["price_month"] = "5.0001"
	rates := []any{obj{"key": "vcpu", "sku": "overage.vcpu", "unit": "vcpu-month", "price_month": "1.7961"}}
	pkgAt(m, 2)["grow"] = obj{"allowed": true, "ceiling": obj{"vcpu": "8"}, "overage_rates": rates}
	d := mustParse(t, seal(t, m))

	pl, _ := d.Package("plan.l")
	if pl.PriceMinor != 7990 || pl.Grow.OverageRates[0].PriceMinor != Unchargeable || pl.Grow.OverageRates[0].PriceMonth() != "1.7961" {
		t.Fatalf("plan.l = %d, rate %+v", pl.PriceMinor, pl.Grow.OverageRates[0])
	}
	q, err := d.Price("plan.l", []string{"addon.dr-active-passive"})
	if err != nil || q.Total() != 12990 {
		t.Fatalf("plan.l + active-passive = %+v, %v; want 12990", q, err)
	}
	for _, tc := range []struct{ sku, addon, says string }{
		{"plan.m", "", "the package price"},
		{"plan.s", "addon.dr-active-passive", `add-on "addon.dr-active-passive"`},
	} {
		addons := []string{}
		if tc.addon != "" {
			addons = append(addons, tc.addon)
		}
		_, err := d.Price(tc.sku, addons)
		var re *RefusedError
		if !errors.As(err, &re) || !strings.Contains(err.Error(), tc.says) || !strings.Contains(err.Error(), "finer than thousandths") {
			t.Errorf("%s %v: err %v; want refused, finer than thousandths, naming %s", tc.sku, addons, err, tc.says)
		}
	}
}

func TestPrice(t *testing.T) {
	type line = Line
	cases := []struct {
		name    string
		edit    func(m obj)
		pkg     string
		addons  []string
		lines   []line
		total   int64
		wantErr string
		refused [2]string // package, add-on
	}{
		{name: "no add-on", pkg: "plan.m", lines: []line{}, total: 4490},
		{name: "an optional add-on", pkg: "plan.m", addons: []string{"addon.backup"},
			lines: []line{{SKU: "addon.backup", Name: "Backup", PriceMinor: 5500}}, total: 9990},
		{name: "an add-on the package includes", pkg: "plan.xl", addons: []string{"addon.backup"},
			lines: []line{{SKU: "addon.backup", Name: "Backup", Redundant: true}}, total: 13990},
		{name: "the next level of an included level", pkg: "plan.m", addons: []string{"addon.dr-active-passive"},
			lines: []line{{SKU: "addon.dr-active-passive", Name: "Resilience · active-passive", PriceMinor: 5000}}, total: 9490},
		{name: "two add-ons", pkg: "plan.m", addons: []string{"addon.backup", "addon.dr-active-passive"},
			lines: []line{{SKU: "addon.backup", Name: "Backup", PriceMinor: 5500},
				{SKU: "addon.dr-active-passive", Name: "Resilience · active-passive", PriceMinor: 5000}}, total: 14990},
		{name: "the next level from the last level", edit: func(m obj) { cellOf(m, 0, "plan.xl")["level"] = json.Number("1") },
			pkg: "plan.xl", addons: []string{"addon.dr-active-passive"},
			lines: []line{{SKU: "addon.dr-active-passive", Name: "Resilience", PriceMinor: 5000}}, total: 18990},
		{name: "not offered on the package", pkg: "plan.s", addons: []string{"addon.backup"},
			wantErr: `add-on "addon.backup" (Backup) is not offered on package "plan.s" (S)`, refused: [2]string{"plan.s", "addon.backup"}},
		{name: "no cell on the package", edit: func(m obj) { delete(featureAt(m, 1)["cells"].(obj), "plan.m") },
			pkg: "plan.m", addons: []string{"addon.backup"},
			wantErr: `add-on "addon.backup" (Backup) is not offered on package "plan.m" (M)`, refused: [2]string{"plan.m", "addon.backup"}},
		{name: "an optional cell with no price", pkg: "plan.l", addons: []string{"addon.backup"},
			wantErr: `add-on "addon.backup" (Backup) states no price on package "plan.l" (L)`, refused: [2]string{"plan.l", "addon.backup"}},
		{name: "a next level with no price", edit: func(m obj) { delete(cellOf(m, 0, "plan.s")["next_level_addon"].(obj), "price_month") },
			pkg: "plan.s", addons: []string{"addon.dr-active-passive"},
			wantErr: `add-on "addon.dr-active-passive" (Resilience) states no price on package "plan.s" (S)`, refused: [2]string{"plan.s", "addon.dr-active-passive"}},
		{name: "an add-on no feature sells", pkg: "plan.m", addons: []string{"addon.backup", "addon.teleport"},
			wantErr: `add-on "addon.teleport" is not in the offer (package "plan.m")`, refused: [2]string{"plan.m", "addon.teleport"}},
		{name: "a package not in the offer", pkg: "plan.zz",
			wantErr: `package "plan.zz" is not in the offer`, refused: [2]string{"plan.zz", ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := shop(t)
			if tc.edit != nil {
				tc.edit(m)
			}
			d := mustParse(t, seal(t, m))
			q, err := d.Price(tc.pkg, tc.addons)
			if tc.wantErr != "" {
				var re *RefusedError
				if !errors.As(err, &re) || q != nil {
					t.Fatalf("Price = %v, %v; want a RefusedError", q, err)
				}
				if re.Error() != tc.wantErr || re.PackageSKU != tc.refused[0] || re.AddonSKU != tc.refused[1] {
					t.Fatalf("refused %q (%s, %s); want %q (%s, %s)", re, re.PackageSKU, re.AddonSKU, tc.wantErr, tc.refused[0], tc.refused[1])
				}
				return
			}
			if err != nil {
				t.Fatalf("Price: %v", err)
			}
			p, _ := d.Package(tc.pkg)
			if q.Currency != "OMR" || q.PriceSource != "offer:0" || q.PackageSKU != tc.pkg || q.PackageName != p.Name || q.PlanMinor != p.PriceMinor {
				t.Fatalf("quote header = %+v", q)
			}
			if q.Lines == nil || !reflect.DeepEqual(q.Lines, tc.lines) {
				t.Fatalf("lines = %#v, want %#v", q.Lines, tc.lines)
			}
			if q.Total() != tc.total {
				t.Fatalf("total = %d, want %d", q.Total(), tc.total)
			}
		})
	}
}

func TestDRTopology(t *testing.T) {
	next := &NextLevelAddon{AddonSKU: "addon.dr-active-passive", PriceMinor: 5000, HasPrice: true}
	cases := []struct {
		name string
		edit func(m obj)
		sku  string
		want DRCell
		ok   bool
	}{
		{name: "single region with a next level", sku: "plan.m",
			want: DRCell{Label: "single region", Next: next, NextLabel: DRActivePassive}, ok: true},
		{name: "active-passive", edit: func(m obj) { cellOf(m, 0, "plan.l")["level"] = json.Number("1") }, sku: "plan.l",
			want: DRCell{Label: "active-passive", Next: next}, ok: true},
		{name: "a level between", edit: func(m obj) {
			featureAt(m, 0)["levels"] = []any{"single region", "warm standby", "active-passive"}
		}, sku: "plan.m", want: DRCell{Label: "single region", Next: next, NextLabel: "warm standby"}, ok: true},
		{name: "grow only", edit: func(m obj) {
			cellOf(m, 0, "plan.s")["grow_only"] = true
			delete(cellOf(m, 0, "plan.s"), "next_level_addon")
		},
			sku: "plan.s", want: DRCell{Label: "single region", GrowOnly: true, NextLabel: DRActivePassive}, ok: true},
		{name: "no level on the cell", edit: func(m obj) { delete(cellOf(m, 0, "plan.s"), "level") }, sku: "plan.s"},
		{name: "no cell", edit: func(m obj) { delete(featureAt(m, 0)["cells"].(obj), "plan.xl") }, sku: "plan.xl"},
		{name: "a package not in the offer", sku: "plan.zz"},
		{name: "no dr feature", edit: func(m obj) { m["features"] = []any{} }, sku: "plan.m"},
		{name: "a dr feature that is not a level", edit: func(m obj) {
			f := featureAt(m, 0)
			f["kind"] = "boolean"
			for _, c := range f["cells"].(obj) {
				delete(c.(obj), "level")
			}
		}, sku: "plan.m"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := readOffer(t)
			if tc.edit != nil {
				tc.edit(m)
			}
			got, ok := mustParse(t, seal(t, m)).DRTopology(tc.sku)
			if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("DRTopology(%s) = %+v, %v; want %+v, %v", tc.sku, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestMinorUnits(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr string
	}{
		{in: "2.490", want: 2490}, {in: "5", want: 5000}, {in: "0.5", want: 500}, {in: "0", want: 0},
		{in: " 1.25 ", want: 1250}, {in: "000.001", want: 1},
		{in: "999999999999999.999", want: 999999999999999999},
		{in: "9999999999999999.999", wantErr: "is out of range"},
		{in: "", wantErr: "money: empty amount"},
		{in: "1.2.3", wantErr: "has more than one decimal point"},
		{in: "1.", wantErr: "ends in a decimal point"},
		{in: ".5", wantErr: "has no whole part"},
		{in: "-1", wantErr: "is not an unsigned decimal"},
		{in: "1e3", wantErr: "is not an unsigned decimal"},
		{in: "2.4901", wantErr: `"2.4901" has more than 3 decimals`},
	}
	for _, tc := range cases {
		got, err := MinorUnits(tc.in, 3)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("MinorUnits(%q) = %d, %v; want %q", tc.in, got, err, tc.wantErr)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("MinorUnits(%q) = %d, %v; want %d", tc.in, got, err, tc.want)
		}
	}
	for n, want := range map[int64]string{2490: "2.490", 5: "0.005", 0: "0.000", -1500: "-1.500", 13990: "13.990"} {
		if got := FormatMinor(n, 3); got != want {
			t.Errorf("FormatMinor(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestIsAddonSKU(t *testing.T) {
	for id, want := range map[string]bool{"addon.backup": true, "plan.m": false, "backup": false, "": false, "addon": false} {
		if IsAddonSKU(id) != want {
			t.Errorf("IsAddonSKU(%q) != %v", id, want)
		}
	}
}

// offerServer serves an offer with its ETag and answers 304 on a match, or
// answers status when it is set; it records every If-None-Match it got.
type offerServer struct {
	mu     sync.Mutex
	body   []byte
	etag   string
	status int
	inm    []string
	// version, when set, is sent as X-Offer-Version, as catalyst-api does.
	version string
}

func (s *offerServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inm = append(s.inm, r.Header.Get("If-None-Match"))
	if r.Header.Get("Accept") != "application/json" {
		http.Error(w, "accept", http.StatusNotAcceptable)
		return
	}
	if s.version != "" {
		w.Header().Set(OfferVersionHeader, s.version)
	}
	if s.status != 0 {
		w.WriteHeader(s.status)
		return
	}
	if v := r.Header.Get("If-None-Match"); v != "" && v == s.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", s.etag)
	_, _ = w.Write(s.body)
}

func (s *offerServer) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.inm...)
}

func (s *offerServer) set(body []byte, etag string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.body, s.etag, s.status = body, etag, status
}

// served serves the offer at version 0 and returns the server, its ETag and
// a Get at a time after t0 (the URL is padded: NewClient trims it).
func served(t *testing.T) (*offerServer, string, func(time.Duration) (*Document, error)) {
	srv, etag := &offerServer{version: "0"}, `"`+defaultOfferHash+`"`
	srv.set(defaultOfferBytes(t), etag, 0)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	c := NewClient(" "+ts.URL+" ", nil)
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := t0
	c.now = func() time.Time { return now }
	return srv, etag, func(d time.Duration) (*Document, error) { now = t0.Add(d); return c.Get(context.Background()) }
}

func TestClientKeepsRevalidatesAndNeverServesAnExpiredCopy(t *testing.T) {
	srv, etag0, at := served(t)
	doc0, err := at(0)
	if err != nil || doc0.Version != 0 || doc0.ContentHash != defaultOfferHash {
		t.Fatalf("first Get = %v, %v", doc0, err)
	}
	if got := srv.requests(); !reflect.DeepEqual(got, []string{""}) {
		t.Fatalf("first read sent If-None-Match %q", got)
	}
	if d, _ := at(59 * time.Second); d != doc0 || len(srv.requests()) != 1 {
		t.Fatalf("a copy 59 s old was not used (%d reads)", len(srv.requests()))
	}
	if d, err := at(60 * time.Second); err != nil || d != doc0 {
		t.Fatalf("a 304 did not renew the copy: %v, %v", d, err)
	}
	if got := srv.requests(); !reflect.DeepEqual(got, []string{"", etag0}) {
		t.Fatalf("a copy exactly the TTL old sent %q, want a revalidation with the ETag", got)
	}
	if d, _ := at(119 * time.Second); d != doc0 || len(srv.requests()) != 2 {
		t.Fatalf("the renewed copy was not used (%d reads)", len(srv.requests()))
	}

	m := readOffer(t)
	m["version"] = json.Number("1")
	pkgAt(m, 1)["price_month"] = "4.990"
	body1 := seal(t, m)
	srv.set(body1, `"`+m["content_hash"].(string)+`"`, 0)
	doc1, err := at(181 * time.Second)
	if err != nil || doc1.Version != 1 || doc1 == doc0 {
		t.Fatalf("a new offer was not read: %v, %v", doc1, err)
	}
	if p, _ := doc1.Package("plan.m"); p.PriceMinor != 4990 {
		t.Fatalf("plan.m = %d, want 4990", p.PriceMinor)
	}

	// An expired copy is never served, even when the offer cannot be read.
	srv.set(body1, "", http.StatusServiceUnavailable)
	if got, err := at(242 * time.Second); got != nil || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("an expired copy was served or the cause lost: %v, %v", got, err)
	}
}

// TestClientRereadsA304WhoseVersionMoved: the ETag leaves the version out,
// so an offer re-published at version 5 with the same content answers 304 to
// the old ETag. The copy is renewed only when X-Offer-Version names its own
// version; otherwise it is read again without If-None-Match.
func TestClientRereadsA304WhoseVersionMoved(t *testing.T) {
	srv, etag0, at := served(t)
	if _, err := at(0); err != nil {
		t.Fatalf("first Get: %v", err)
	}
	m := readOffer(t)
	m["version"], m["seller"] = json.Number("5"), "Acme Cloud"
	body5 := seal(t, m)
	publish := func(v string) { srv.mu.Lock(); defer srv.mu.Unlock(); srv.body, srv.version = body5, v }
	publish("5")
	d5, err := at(61 * time.Second)
	if err != nil || d5.Version != 5 {
		t.Fatalf("a 304 naming version 5 kept the version-0 copy: %+v, %v", d5, err)
	}
	if got := srv.requests(); !reflect.DeepEqual(got, []string{"", etag0, ""}) {
		t.Fatalf("reads %q; want the revalidation then one read without If-None-Match", got)
	}

	publish("")
	if d, err := at(122 * time.Second); err != nil || d == d5 || d.Version != 5 {
		t.Fatalf("a 304 without X-Offer-Version renewed the copy: %v, %v", d, err)
	}
	if got := srv.requests(); !reflect.DeepEqual(got, []string{"", etag0, "", etag0, ""}) {
		t.Fatalf("reads %q; a 304 without a version is read again", got)
	}
}

// TestClientAgesASlowReadFromTheRightEnd: a read takes 4 s by the clock. A failure
// is remembered from the read's end, for FailureHoldOff with no read; a copy is aged
// from the read's start: it is no longer served DefaultTTL after the read began.
func TestClientAgesASlowReadFromTheRightEnd(t *testing.T) {
	body, took := defaultOfferBytes(t), 4*time.Second
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for status, edge := range map[int]time.Time{http.StatusServiceUnavailable: t0.Add(took + FailureHoldOff), http.StatusOK: t0.Add(DefaultTTL)} {
		var mu sync.Mutex
		now := t0
		clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
		set := func(at time.Time) { mu.Lock(); defer mu.Unlock(); now = at }
		var reads atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reads.Add(1)
			set(clock().Add(took)) // the read takes 4 s
			w.WriteHeader(status)
			_, _ = w.Write(body)
		}))
		defer ts.Close()
		c := NewClient(ts.URL, nil)
		c.now = clock
		for i, at := range []time.Time{t0, t0.Add(took), edge.Add(-time.Nanosecond), edge} {
			set(at)
			d, err := c.Get(context.Background())
			if status == http.StatusOK && (err != nil || d.ContentHash != defaultOfferHash) || status != http.StatusOK && (d != nil || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "HTTP 503")) {
				t.Fatalf("HTTP %d, request %d at %s: %v, %v", status, i+1, at.Sub(t0), d, err)
			}
			if n, want := int(reads.Load()), 1+i/3; n != want { // one read, then a second at the edge
				t.Fatalf("HTTP %d, request %d at %s: %d reads, want %d", status, i+1, at.Sub(t0), n, want)
			}
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error) // a client's requests answered without a network

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestClientEndsEveryRead: a read ends at the client's timeout, or at 5 s for a client
// without one: a stalled offer holds no read, nor any request waiting on it, longer.
func TestClientEndsEveryRead(t *testing.T) {
	for timeout, want := range map[time.Duration]time.Duration{3 * time.Second: 3 * time.Second, 0: 5 * time.Second} {
		left := time.Duration(-1) // the read has no end
		stalled := roundTripper(func(r *http.Request) (*http.Response, error) {
			if end, ok := r.Context().Deadline(); ok {
				left = time.Until(end)
			}
			return nil, errors.New("stalled")
		})
		_, _ = NewClient("http://offer.test", &http.Client{Timeout: timeout, Transport: stalled}).Get(context.Background())
		if left <= want-time.Second || left > want {
			t.Errorf("a client with timeout %s: the read ends in %s, want %s", timeout, left, want)
		}
	}
}

// TestClientReadOutlivesTheRequestThatStartedIt: requests that need a read
// while one runs share it. The request that started it hangs up and leaves
// with its own cancellation; the requests waiting, before and after the
// hang-up, still get the offer, all from that one read.
func TestClientReadOutlivesTheRequestThatStartedIt(t *testing.T) {
	body := defaultOfferBytes(t)
	started, release := make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if reads.Add(1) == 1 {
			close(started)
		}
		<-release
		_, _ = w.Write(body)
	}))
	defer ts.Close()
	free := sync.OnceFunc(func() { close(release) })
	defer free()
	c := NewClient(ts.URL, nil)
	ctx1, hangUp := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := c.Get(ctx1); first <- err }()
	<-started
	const n = 8
	waiters := make(chan *Document, n)
	wait := func(k int) {
		for i := 0; i < k; i++ {
			go func() { d, _ := c.Get(context.Background()); waiters <- d }()
		}
		time.Sleep(50 * time.Millisecond)
	}
	wait(n / 2)
	hangUp()
	if err := <-first; !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("the request that hung up got %v; want its own cancellation", err)
	}
	wait(n / 2)
	if n := len(waiters); n != 0 {
		t.Fatalf("%d waiters left with the request that hung up", n)
	}
	free()
	shared := <-waiters
	for i := 1; i < n; i++ {
		if d := <-waiters; d != shared || d == nil || d.ContentHash != defaultOfferHash {
			t.Fatalf("waiter %d got %v; want the offer every waiter shares, %v", i+1, d, shared)
		}
	}
	if r := reads.Load(); r != 1 {
		t.Fatalf("%d reads of the offer, want 1", r)
	}
}

func TestClientFailures(t *testing.T) {
	big := append(bytes.Repeat([]byte(" "), MaxBytes+10), '{', '}')
	cases := []struct {
		name   string
		body   []byte
		status int
		want   string
	}{
		{name: "a 304 with no copy", status: http.StatusNotModified, want: "HTTP 304 with no copy to renew"},
		{name: "a 404", status: http.StatusNotFound, want: "HTTP 404"},
		{name: "an invalid offer", body: []byte(`{"schema":"x"}`), want: `schema: "x", want "openova.io/commerce-offer/v1"`},
		{name: "an empty body", body: []byte{}, want: "offer: EOF"},
		{name: "a body over the limit", body: big, want: "offer: 524289 bytes, more than 524288 (rule 6)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &offerServer{}
			srv.set(tc.body, `"x"`, tc.status)
			ts := httptest.NewServer(srv)
			defer ts.Close()
			d, err := NewClient(ts.URL, nil).Get(context.Background())
			if d != nil || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Get = %v, %v; want ErrUnavailable saying %q", d, err, tc.want)
			}
		})
	}
	ts := httptest.NewServer(http.NotFoundHandler())
	url := ts.URL
	ts.Close()
	if d, err := NewClient(url, nil).Get(context.Background()); d != nil || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "GET "+url) {
		t.Fatalf("a closed server: %v, %v", d, err)
	}
}

func TestClientConfiguration(t *testing.T) {
	var none *Client
	if none.Configured() {
		t.Fatal("a nil client is configured")
	}
	c := NewClient("   ", nil)
	if c.Configured() {
		t.Fatal("a blank URL is configured")
	}
	if d, err := c.Get(context.Background()); d != nil || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "the offer URL is not configured") {
		t.Fatalf("Get unconfigured = %v, %v", d, err)
	}
	if c.HTTP.Timeout != 5*time.Second || c.TTL != 60*time.Second || FailureHoldOff != 2*time.Second {
		t.Fatalf("defaults: timeout %s ttl %s hold-off %s", c.HTTP.Timeout, c.TTL, FailureHoldOff)
	}
	for set, want := range map[time.Duration]time.Duration{0: 60 * time.Second, -time.Second: 60 * time.Second, 10 * time.Minute: 60 * time.Second, 5 * time.Second: 5 * time.Second} {
		if got := (&Client{TTL: set}).ttl(); got != want {
			t.Errorf("ttl(%s) = %s, want %s", set, got, want)
		}
	}
	own := &http.Client{Timeout: time.Second}
	if c := NewClient("http://x", own); c.HTTP != own || c.URL() != "http://x" || !c.Configured() {
		t.Fatalf("NewClient kept %v %q", c.HTTP, c.URL())
	}
}
