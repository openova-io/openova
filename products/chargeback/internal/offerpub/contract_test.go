package offerpub

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"github.com/openova-io/openova/products/chargeback/internal/offer"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// contractSchema is the JSON Schema of the offer contract.
const contractSchema = "../../../../docs/contracts/commerce-offer.schema.json"

// defaultPath is the document a publication of the engine's DEFAULT plans book
// carries: internal/offer's default-offer.json as store.EnsureDefaultOffer
// writes it on a fresh Sovereign. The test of the platform's offer package
// (core/controllers/pkg/offer) parses it with offer.Parse, and the tests of the
// storefront (core/marketplace) and of the engine's console (ui) read the
// price of a unit above a package from it.
const defaultPath = "testdata/published-default-offer.json"

// validateContract validates a published document against the contract's
// schema. A quantity is read as the schema's description of it says: "a JSON
// number is also accepted on read" (the engine's Decimal marshals as a JSON
// number, and offer.Parse reads one); every other keyword is the schema's.
func validateContract(t *testing.T, body []byte) error {
	t.Helper()
	raw, err := os.ReadFile(contractSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	defs, _ := schema["$defs"].(map[string]any)
	q, _ := defs["quantity"].(map[string]any)
	if desc, _ := q["description"].(string); !strings.Contains(desc, "a JSON number is also accepted on read") {
		t.Fatalf("%s no longer says that a quantity may be a JSON number: %v", contractSchema, q)
	}
	defs["quantity"] = map[string]any{"anyOf": []any{q, map[string]any{"type": "number", "minimum": 0}}}
	adapted, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	c.AssertFormat = true
	if err := c.AddResource("commerce-offer.schema.json", bytes.NewReader(adapted)); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("commerce-offer.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	return s.Validate(doc)
}

// TestPublishedDocument_SampleKeepsTheContract: the sample publication
// validates against the contract's schema.
func TestPublishedDocument_SampleKeepsTheContract(t *testing.T) {
	if err := validateContract(t, sampleOffer(t)); err != nil {
		t.Fatalf("%s refuses the sample publication:\n%v", contractSchema, err)
	}
}

// TestDefaultBook_PublishesWhatTheContractAccepts builds, against the
// database, the document the engine publishes from its default plans book.
// Complete publishes it, it validates against the contract's schema, its
// quantity features name no add-on, and the price of a unit above every
// package is the meter's: 0.035 a GB of disk, 1.253 an Mbps, each a month.
// Its bytes are those of defaultPath (-update writes them).
func TestDefaultBook_PublishesWhatTheContractAccepts(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	if _, err := st.EnsureDefaultOffer(ctx, offer.MustDefault(), "test"); err != nil {
		t.Fatal(err)
	}
	pb, err := st.GetPriceBookByName(ctx, store.PlanBookName)
	if err != nil {
		t.Fatal(err)
	}
	if pb.Items, err = st.ListPriceItems(ctx, pb.ID); err != nil {
		t.Fatal(err)
	}
	doc, err := Load(ctx, st, pb, "t01.omani.works")
	if err != nil {
		t.Fatal(err)
	}
	// The day the default offer's prices are of, not the day of the run.
	doc.PricesAsOf = "2026-10-20"
	if doc.ContentHash, err = contentHash(doc); err != nil {
		t.Fatal(err)
	}
	if got := Complete(doc); got != "" {
		t.Fatalf("the default plans book is not published: %s", got)
	}
	v := int64(1)
	doc.Version, doc.PublishedAt = &v, "2026-12-05T00:05:00Z"
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if err := validateContract(t, got); err != nil {
		t.Fatalf("%s refuses the document of the default plans book:\n%v", contractSchema, err)
	}
	quantity := 0
	for _, f := range doc.Features {
		if f.Kind != store.FeatureKindQuantity {
			continue
		}
		quantity++
		if f.AddonSKU != "" {
			t.Errorf("quantity feature %s names the add-on %s", f.Key, f.AddonSKU)
		}
		for sku, c := range f.Cells {
			if c.State == store.EntitlementIncluded && c.Overage != store.OverageMetered {
				t.Errorf("%s on %s: overage %q, want metered", f.Key, sku, c.Overage)
			}
		}
	}
	if quantity != 2 {
		t.Errorf("%d quantity features, want bandwidth and disk", quantity)
	}
	for _, p := range doc.Packages {
		rates := map[string]string{}
		if p.Grow != nil {
			for _, r := range p.Grow.OverageRates {
				rates[r.Key] = r.SKU + " " + r.PriceMonth + " per " + r.Unit
			}
		}
		if rates["disk"] != "k8s.pvc_gb 0.035 per GB" || rates["bandwidth"] != "eip.bandwidth_mbps 1.253 per Mbps" {
			t.Errorf("%s: a unit above the package costs %v, want disk k8s.pvc_gb 0.035 per GB and bandwidth eip.bandwidth_mbps 1.253 per Mbps", p.SKU, rates)
		}
	}
	if *update {
		if err := os.WriteFile(defaultPath, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(defaultPath)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s differs (%v); run CHARGEBACK_TEST_DATABASE_URL=... go test -run TestDefaultBook_PublishesWhatTheContractAccepts -update ./internal/offerpub/ and read the diff", defaultPath, err)
	}
}
