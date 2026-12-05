package offerpub

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

var update = flag.Bool("update", false, "write testdata/published-offer.json")

// samplePath is the document a publication of sampleOffer carries. The test
// of catalyst-api's consumer (products/catalyst/bootstrap/api/internal/intent)
// parses it with offer.Parse of the platform and commits it.
const samplePath = "testdata/published-offer.json"

// sampleOffer is a plans book of two packages, an add-on and a level, as the
// engine publishes it as version 1.
func sampleOffer(t *testing.T) []byte {
	t.Helper()
	d := func(s string) *store.Decimal { v := store.Decimal(s); return &v }
	lv := func(n int) *int { return &n }
	book := store.PriceBook{Name: store.PlanBookName, Currency: "OMR", AnnualDivisor: 8760, UpdatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Items: []store.PriceItem{
		{SKU: "plan.s", Unit: store.PlanUnit, UnitPrice: "0.00341096"}, {SKU: "plan.m", Unit: store.PlanUnit, UnitPrice: "0.00615068"},
		{SKU: "addon.backup", Unit: store.PlanUnit, UnitPrice: "0.00205479"}, {SKU: "addon.dr-active-passive", Unit: store.PlanUnit, UnitPrice: "0.00684932"},
		{SKU: "k8s.pvc_gb", Unit: "gb-hour", UnitPrice: "0.00004829"},
	}}
	backup := store.Feature{ID: "f1", Key: "backup", Name: "Backup", Kind: store.FeatureKindBoolean, Group: store.FeatureGroupResilience, AddonSKU: "addon.backup"}
	dr := store.Feature{ID: "f2", Key: "dr_topology", Name: "DR topology", Kind: store.FeatureKindLevel, Group: store.FeatureGroupResilience, Levels: []string{"single region", "active-passive"}, AddonSKU: "addon.dr-active-passive"}
	cells := []store.Entitlement{
		{PlanSKU: "plan.s", FeatureID: "f1", State: store.EntitlementOptional, Feature: backup},
		{PlanSKU: "plan.m", FeatureID: "f1", State: store.EntitlementIncluded, Feature: backup},
		{PlanSKU: "plan.s", FeatureID: "f2", State: store.EntitlementOptional, Level: lv(0), Feature: dr},
		{PlanSKU: "plan.m", FeatureID: "f2", State: store.EntitlementOptional, Level: lv(0), Feature: dr},
	}
	settings := map[string]store.PackageSettings{
		"plan.s": {PlanSKU: "plan.s", VCPU: d("1"), MemoryGB: d("2"), DiskGB: d("25")},
		"plan.m": {PlanSKU: "plan.m", Recommended: true, VCPU: d("2"), MemoryGB: d("4"), DiskGB: d("50"), GrowAllowed: true, GrowCeilingVCPU: d("8"), GrowCeilingDiskGB: d("250"), OverageVCPUMonth: d("1.796")},
	}
	doc, err := Build(book, []store.Feature{backup, dr}, cells, settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	doc.Seller = "t01.omani.works"
	if doc.ContentHash, err = contentHash(doc); err != nil {
		t.Fatal(err)
	}
	if got := Complete(doc); got != "" {
		t.Fatalf("the sample is refused: %s", got)
	}
	v := int64(1)
	doc.Version, doc.PublishedAt = &v, "2026-12-05T00:05:00Z"
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

// TestPublishedDocument_Sample holds the bytes of a publication: the fields of
// the offer contract on top of the document of the public route, and a
// content hash that the version and the time of the publication do not move.
func TestPublishedDocument_Sample(t *testing.T) {
	got := sampleOffer(t)
	if *update {
		if err := os.WriteFile(samplePath, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(samplePath)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s differs (%v); run go test -run TestPublishedDocument_Sample -update ./internal/offerpub/ and read the diff:\n%s", samplePath, err, got)
	}
	var doc Document
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	h, err := contentHash(doc)
	if err != nil || h != doc.ContentHash || doc.Schema != Schema || doc.CurrencyDecimals != 3 {
		t.Fatalf("hash %s (%v), schema %s, decimals %d; want the document's %s, %s, 3", h, err, doc.Schema, doc.CurrencyDecimals, doc.ContentHash, Schema)
	}
	v := int64(9)
	doc.Version, doc.PublishedAt = &v, "2027-01-01T00:00:00Z"
	if h2, _ := contentHash(doc); h2 != h {
		t.Fatalf("the hash moved with version and published_at: %s, then %s", h, h2)
	}
	doc.Packages[0].PriceMonth = "2.491"
	if h3, _ := contentHash(doc); h3 == h {
		t.Fatal("a changed price left the hash as it was")
	}
}
