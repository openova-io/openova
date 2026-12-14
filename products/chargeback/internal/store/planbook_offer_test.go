package store

import (
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"
)

// TestPlanBookItemsAreTheDefaultOffer: the plans book the engine creates is
// priced by the default offer — S 2.490 · M 4.490 · L 7.990 · XL 13.990 OMR a
// month, the published ladder — and not by a second list. Before this the
// engine created it at S 5 · M 9 · L 16 · XL 30, so the first customer
// Organization of a fresh Sovereign published a ladder at those prices and
// billing priced orders from it. The four figures are also the packages of
// the default commerce offer (core/controllers/pkg/offer/default-offer.json,
// the offer a Sovereign has before one is published, which catalyst-api
// serves to the storefront and billing), read from that file here so the two
// cannot drift.
func TestPlanBookItemsAreTheDefaultOffer(t *testing.T) {
	want := map[string]struct{ annual, unit, monthly string }{
		"plan.s":  {"29.88", "0.00341096", "2.490"},
		"plan.m":  {"53.88", "0.00615068", "4.490"},
		"plan.l":  {"95.88", "0.01094521", "7.990"},
		"plan.xl": {"167.88", "0.01916438", "13.990"},
	}
	items := PlanBookItems()
	if len(items) != len(want) {
		t.Fatalf("%d plan items, want %d", len(items), len(want))
	}
	for _, it := range items {
		w, ok := want[it.SKU]
		if !ok {
			t.Errorf("%s is not a catalog package", it.SKU)
			continue
		}
		if it.Unit != PlanUnit || it.AnnualPrice == nil || string(*it.AnnualPrice) != w.annual || string(it.UnitPrice) != w.unit {
			t.Errorf("%s = %s per %s, annual %v; want %s, annual %s", it.SKU, it.UnitPrice, it.Unit, it.AnnualPrice, w.unit, w.annual)
		}
		// The published monthly price: unit price × 730, at the minor unit.
		m := new(big.Rat).Mul(ratOf(it.UnitPrice), big.NewRat(730, 1)).FloatString(3)
		if m != w.monthly {
			t.Errorf("%s publishes %s a month, want %s", it.SKU, m, w.monthly)
		}
		if PlanMonthly(it.SKU[len(PlanSKUPrefix):]).FloatString(3) != w.monthly {
			t.Errorf("PlanMonthly(%s) = %s, want %s", it.SKU, PlanMonthly(it.SKU[len(PlanSKUPrefix):]).FloatString(3), w.monthly)
		}
	}
	if PlanMonthly(PlanFlexi) != nil {
		t.Error("flexi has a monthly plan price; it is pay per use")
	}

	// The default commerce offer prices the same four packages, in OMR.
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "core", "controllers", "pkg", "offer", "default-offer.json"))
	if err != nil {
		t.Fatalf("read the default offer: %v", err)
	}
	var doc struct {
		Currency string `json:"currency"`
		Packages []struct {
			SKU        string `json:"sku"`
			PriceMonth string `json:"price_month"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(src, &doc); err != nil {
		t.Fatalf("parse the default offer: %v", err)
	}
	if doc.Currency != "OMR" {
		t.Errorf("the default offer is priced in %q, the plans book in OMR", doc.Currency)
	}
	seen := map[string]bool{}
	for _, p := range doc.Packages {
		w, ok := want[p.SKU]
		if !ok {
			t.Errorf("the default offer sells %s, which the plans book does not carry", p.SKU)
			continue
		}
		if seen[p.SKU] {
			t.Errorf("the default offer lists %s twice", p.SKU)
		}
		seen[p.SKU] = true
		price, ok := new(big.Rat).SetString(p.PriceMonth)
		if !ok {
			t.Errorf("the default offer prices %s at %q, not a number", p.SKU, p.PriceMonth)
			continue
		}
		if got := price.FloatString(3); got != w.monthly {
			t.Errorf("the default offer prices %s at %s OMR, the plans book at %s", p.SKU, got, w.monthly)
		}
	}
	if len(seen) != len(want) {
		t.Fatalf("read %d of the default offer's 4 packages from its packages list; the document shape changed", len(seen))
	}
}
