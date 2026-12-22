package offerpub

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/offer"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// committedFixture is the committed offer of the default plans book: the
// document a previous engine published as version 1 (defaultPath), as the
// commerce-offer ConfigMap holds it.
func committedFixture(t *testing.T) Committed {
	t.Helper()
	return committedWith(t, nil)
}

// committedWith is the default plans book's published document changed by
// edit, under the content hash of what it then says.
func committedWith(t *testing.T, edit func(doc map[string]any)) Committed {
	t.Helper()
	raw, err := os.ReadFile(defaultPath)
	if err != nil {
		t.Fatal(err)
	}
	if edit == nil {
		var head struct {
			ContentHash string `json:"content_hash"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			t.Fatal(err)
		}
		return Committed{Version: 1, Hash: head.ContentHash, Body: raw}
	}
	h, err := hashOf(bodyWith(t, edit))
	if err != nil {
		t.Fatal(err)
	}
	return Committed{Version: 1, Hash: h, Body: bodyWith(t, func(doc map[string]any) {
		edit(doc)
		doc["content_hash"] = h
	})}
}

// bodyWith is the default plans book's published document changed by edit,
// its content_hash as edit leaves it.
func bodyWith(t *testing.T, edit func(doc map[string]any)) []byte {
	t.Helper()
	raw, err := os.ReadFile(defaultPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	edit(doc)
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// docFeature and docPackage are a feature and a package of a decoded
// document, by key and SKU.
func docFeature(t *testing.T, doc map[string]any, key string) map[string]any {
	t.Helper()
	for _, f := range doc["features"].([]any) {
		if m := f.(map[string]any); m["key"] == key {
			return m
		}
	}
	t.Fatalf("no feature %s", key)
	return nil
}

func docPackage(t *testing.T, doc map[string]any, sku string) map[string]any {
	t.Helper()
	for _, p := range doc["packages"].([]any) {
		if m := p.(map[string]any); m["sku"] == sku {
			return m
		}
	}
	t.Fatalf("no package %s", sku)
	return nil
}

func priceItemOf(o offer.Offer, sku string) (offer.PriceItem, bool) {
	for _, it := range o.PriceItems {
		if it.SKU == sku {
			return it, true
		}
	}
	return offer.PriceItem{}, false
}

func TestCommittedFrom(t *testing.T) {
	ann := func(v, h string) map[string]string {
		return map[string]string{VersionAnnotation: v, HashAnnotation: h}
	}
	data := map[string]string{DataKey: `{"schema":"x"}`}
	if c, ok := CommittedFrom(ann(" 7 ", "sha256:ab"), data); !ok || c.Version != 7 || c.Hash != "sha256:ab" || string(c.Body) != data[DataKey] {
		t.Fatalf("CommittedFrom = %+v, %v; want version 7", c, ok)
	}
	for name, tc := range map[string]struct {
		ann, data map[string]string
	}{
		"no annotations":                {nil, data},
		"version 0 of another document": {ann("0", "sha256:ab"), data},
		"negative":                      {ann("-1", "sha256:ab"), data},
		"not a number":                  {ann("v1", "sha256:ab"), data},
		"no hash":                       {ann("1", " "), data},
		"no document":                   {ann("1", "sha256:ab"), nil},
		"a blank one":                   {ann("1", "sha256:ab"), map[string]string{DataKey: "  \n"}},
		"under other key":               {ann("1", "sha256:ab"), map[string]string{"offer.yaml": "{}"}},
	} {
		if c, ok := CommittedFrom(tc.ann, tc.data); ok {
			t.Errorf("%s: CommittedFrom = %+v, true; want none", name, c)
		}
	}
}

// TestCommittedFrom_VersionZeroIsTheDefaultOffer: a ConfigMap that holds
// version 0 holds the platform's default offer, never published, and is told
// from one that holds none; annotations that say version 0 over a document
// that is not version 0, or is not the one they hash, hold none.
func TestCommittedFrom_VersionZeroIsTheDefaultOffer(t *testing.T) {
	good := committedFixture(t)
	zero := string(bodyWith(t, func(doc map[string]any) { doc["version"] = json.Number("0") }))
	ann := func(v, h string) map[string]string {
		return map[string]string{VersionAnnotation: v, HashAnnotation: h}
	}
	c, ok := CommittedFrom(ann("0", good.Hash), map[string]string{DataKey: zero})
	if !ok || !c.IsDefault() || c.Hash != good.Hash || string(c.Body) != zero {
		t.Fatalf("version 0: CommittedFrom = version %d, hash %q, %v; want the default offer", c.Version, c.Hash, ok)
	}
	if c, ok := CommittedFrom(ann("1", good.Hash), map[string]string{DataKey: string(good.Body)}); !ok || c.IsDefault() {
		t.Errorf("version 1: CommittedFrom = version %d, %v; want a published offer", c.Version, ok)
	}
	for name, tc := range map[string]struct{ hash, body string }{
		"a published document": {good.Hash, string(good.Body)},
		"another hash":         {"sha256:" + strings.Repeat("0", 64), zero},
		"not JSON":             {good.Hash, "offer"},
		"no document":          {good.Hash, ""},
	} {
		if c, ok := CommittedFrom(ann("0", tc.hash), map[string]string{DataKey: tc.body}); ok {
			t.Errorf("version 0 over %s: CommittedFrom = version %d, true; want none", name, c.Version)
		}
	}
}

// TestOfferOf_TheDefaultBookReadsBackAsTheDefaultOffer: the document of the
// default plans book prices every item at the default offer's price, so the
// import keeps the default offer's items, units and descriptions, and every
// price the document states is one it publishes.
func TestOfferOf_TheDefaultBookReadsBackAsTheDefaultOffer(t *testing.T) {
	o, stated, err := OfferOf(committedFixture(t), store.PlanBookDivisor, "OMR")
	if err != nil {
		t.Fatal(err)
	}
	def := offer.MustDefault()
	if !reflect.DeepEqual(o.PriceItems, def.PriceItems) {
		t.Fatalf("price items\n got %+v\nwant %+v", o.PriceItems, def.PriceItems)
	}
	for _, sku := range []string{"plan.s", "plan.xl", "addon.backup", "addon.dedicated_ip", store.SKUPVC, store.SKUBandwidth} {
		if !stated[sku] {
			t.Errorf("%s is not among the stated prices %v", sku, stated)
		}
	}
	for _, sku := range []string{store.SKUVCPU, store.SKUMem} {
		if stated[sku] {
			t.Errorf("%s is a package's own rate, not a price of the book: stated %v", sku, stated)
		}
	}
	if len(o.Document.Packages) != 4 || len(o.Document.Features) != len(def.Document.Features) {
		t.Fatalf("%d packages, %d features; want 4, %d", len(o.Document.Packages), len(o.Document.Features), len(def.Document.Features))
	}
	defFeature := map[string]offer.Feature{}
	for _, f := range def.Document.Features {
		defFeature[f.Key] = f
	}
	for _, f := range o.Document.Features {
		if d := defFeature[f.Key]; f.AddonSKU != d.AddonSKU {
			t.Errorf("feature %s: add-on %q, the default offer's %q", f.Key, f.AddonSKU, d.AddonSKU)
		}
	}
	if g := o.Document.Groups[0]; g.Icon == nil || g.Icon.File == "" {
		t.Errorf("group %s lost its icon: %+v", g.Key, g.Icon)
	}
}

func TestOfferOf_APriceTheDocumentChangedWins(t *testing.T) {
	c := committedWith(t, func(doc map[string]any) {
		docPackage(t, doc, "plan.s")["price_month"] = "2.990"
		for _, sku := range []string{"plan.s", "plan.m", "plan.l"} {
			cell := docFeature(t, doc, "backup")["cells"].(map[string]any)[sku].(map[string]any)
			cell["price_month"] = "1.750"
		}
	})
	o, stated, err := OfferOf(c, store.PlanBookDivisor, "OMR")
	if err != nil {
		t.Fatal(err)
	}
	for sku, annual := range map[string]string{"plan.s": "35.88", "addon.backup": "21"} {
		it, ok := priceItemOf(o, sku)
		if !ok || it.AnnualPrice != annual || !stated[sku] {
			t.Errorf("%s = %+v (stated %v); want annual %s", sku, it, stated[sku], annual)
		}
		if strings.Contains(it.Description, "1.750") || strings.Contains(it.Description, "2.990") || !strings.Contains(it.Description, "committed offer version 1") {
			t.Errorf("%s description %q: what it is, never its price", sku, it.Description)
		}
	}
	if it, _ := priceItemOf(o, "plan.m"); it != mustDefaultItem(t, "plan.m") {
		t.Errorf("plan.m = %+v; an unchanged price keeps the default offer's item", it)
	}
}

func mustDefaultItem(t *testing.T, sku string) offer.PriceItem {
	t.Helper()
	it, ok := priceItemOf(offer.MustDefault(), sku)
	if !ok {
		t.Fatalf("the default offer has no %s", sku)
	}
	return it
}

func TestOfferOf_AnAddonTheDefaultOfferDoesNotKnow(t *testing.T) {
	c := committedWith(t, func(doc map[string]any) {
		f := docFeature(t, doc, "audit_log")
		f["addon_sku"] = "addon.audit"
		f["cells"].(map[string]any)["plan.s"] = map[string]any{"state": "optional", "addon_sku": "addon.audit", "price_month": "5.000", "included_from": "plan.m"}
	})
	o, _, err := OfferOf(c, store.PlanBookDivisor, "OMR")
	if err != nil {
		t.Fatal(err)
	}
	it, ok := priceItemOf(o, "addon.audit")
	if !ok || it.AnnualPrice != "60" || it.Unit != "plan-hour" || it.Description != "Audit log · uptime reports add-on, as the committed offer version 1 prices it" {
		t.Fatalf("addon.audit = %+v, %v", it, ok)
	}
	if last := o.PriceItems[len(o.PriceItems)-1]; last.SKU != "addon.audit" {
		t.Errorf("the item the default offer does not know comes after its items; last is %s", last.SKU)
	}
}

func TestOfferOf_DropsWhatTheEngineCannotHold(t *testing.T) {
	c := committedWith(t, func(doc map[string]any) {
		doc["groups"].([]any)[0].(map[string]any)["icon"].(map[string]any)["src"] = store.IconSrc(strings.Repeat("0", 64))
		docFeature(t, doc, "compliance")["addon_sku"] = "addon.compliance"
	})
	o, _, err := OfferOf(c, store.PlanBookDivisor, "OMR")
	if err != nil {
		t.Fatal(err)
	}
	if g := o.Document.Groups[0]; g.Icon != nil {
		t.Errorf("group %s keeps an icon not of the engine's set: %+v", g.Key, g.Icon)
	}
	for _, f := range o.Document.Features {
		if f.Key == "compliance" && f.AddonSKU != "" {
			t.Errorf("compliance names the add-on %s that no cell sells and nothing prices", f.AddonSKU)
		}
	}
	if _, ok := priceItemOf(o, "addon.compliance"); ok {
		t.Error("an item for an add-on priced nowhere")
	}
}

func TestOfferOf_Refuses(t *testing.T) {
	good := committedFixture(t)
	cell := func(doc map[string]any, feature, sku string) map[string]any {
		return docFeature(t, doc, feature)["cells"].(map[string]any)[sku].(map[string]any)
	}
	for name, tc := range map[string]struct {
		c        Committed
		currency string
		want     string
	}{
		"another version":  {Committed{Version: 2, Hash: good.Hash, Body: good.Body}, "OMR", "not version 2"},
		"another hash":     {Committed{Version: 1, Hash: "sha256:" + strings.Repeat("0", 64), Body: good.Body}, "OMR", "hashes to"},
		"data after it":    {Committed{Version: 1, Hash: good.Hash, Body: append(append([]byte{}, good.Body...), "{}"...)}, "OMR", "data after the document"},
		"too big":          {Committed{Version: 1, Hash: good.Hash, Body: append(append([]byte{}, good.Body...), bytes.Repeat([]byte(" "), MaxBytes)...)}, "OMR", "above"},
		"another currency": {good, "USD", `priced in "OMR"`},
		"an unknown field": {committedWith(t, func(d map[string]any) { d["discount"] = "10%" }), "OMR", "unknown field"},
		"another schema":   {committedWith(t, func(d map[string]any) { d["schema"] = "openova.io/commerce-offer/v2" }), "OMR", "schema"},
		"its own hash": {Committed{Version: 1, Hash: good.Hash, Body: bodyWith(t, func(d map[string]any) { d["content_hash"] = "sha256:00" })}, "OMR",
			"content_hash"},
		"other decimals":   {committedWith(t, func(d map[string]any) { d["currency_decimals"] = json.Number("2") }), "OMR", "decimals"},
		"a package twice":  {committedWith(t, func(d map[string]any) { d["packages"] = append(d["packages"].([]any), docPackage(t, d, "plan.s")) }), "OMR", "plan.s appears twice"},
		"a feature twice":  {committedWith(t, func(d map[string]any) { d["features"] = append(d["features"].([]any), docFeature(t, d, "waf")) }), "OMR", "waf appears twice"},
		"not a plan":       {committedWith(t, func(d map[string]any) { docPackage(t, d, "plan.s")["sku"] = "addon.s" }), "OMR", "not a plan"},
		"an unpriced plan": {committedWith(t, func(d map[string]any) { docPackage(t, d, "plan.m")["price_month"] = "" }), "OMR", "states no price"},
		"a ratio price":    {committedWith(t, func(d map[string]any) { docPackage(t, d, "plan.m")["price_month"] = "9/2" }), "OMR", "not a price"},
		"a price that rounds": {committedWith(t, func(d map[string]any) { docPackage(t, d, "plan.m")["price_month"] = "4.4901" }), "OMR",
			"no annual price publishes as 4.4901"},
		"a cell of no package": {committedWith(t, func(d map[string]any) {
			docFeature(t, d, "waf")["cells"].(map[string]any)["plan.zz"] = map[string]any{"state": "included"}
		}), "OMR", "plan.zz × waf is of no package"},
		"a cell's other add-on": {committedWith(t, func(d map[string]any) { cell(d, "waf", "plan.s")["addon_sku"] = "addon.backup" }), "OMR",
			`plan.s × waf names add-on addon.backup, its feature "addon.waf"`},
		"one add-on, two prices": {committedWith(t, func(d map[string]any) { cell(d, "waf", "plan.m")["price_month"] = "3.600" }), "OMR",
			"addon.waf is priced at 3.500 and at 3.600"},
		"one meter, two prices": {committedWith(t, func(d map[string]any) {
			rates := docPackage(t, d, "plan.m")["grow"].(map[string]any)["overage_rates"].([]any)
			for _, r := range rates {
				if r.(map[string]any)["key"] == "disk" {
					r.(map[string]any)["price_month"] = "0.040"
				}
			}
		}), "OMR", "k8s.pvc_gb is priced at"},
		"a rate at another sku": {committedWith(t, func(d map[string]any) {
			docPackage(t, d, "plan.s")["grow"].(map[string]any)["overage_rates"].([]any)[2].(map[string]any)["sku"] = "k8s.vcpu"
		}), "OMR", `overage rate "disk" at "k8s.vcpu"`},
		"a sold add-on priced nowhere": {committedWith(t, func(d map[string]any) {
			docFeature(t, d, "audit_log")["addon_sku"] = "addon.audit"
			cell(d, "audit_log", "plan.s")["state"] = "optional"
			cell(d, "audit_log", "plan.s")["addon_sku"] = "addon.audit"
		}), "OMR", "addon.audit is sold and priced nowhere"},
		"a metered feature without a meter": {committedWith(t, func(d map[string]any) { docFeature(t, d, "disk")["key"] = "scratch" }), "OMR",
			"feature scratch is metered above its included quantity, and no meter is known for it"},
		"a meter the engine does not know": {committedWith(t, func(d map[string]any) {
			docFeature(t, d, "audit_log")["addon_sku"] = "k8s.foo"
			docFeature(t, d, "audit_log")["cells"].(map[string]any)["plan.s"] = map[string]any{"state": "optional", "addon_sku": "k8s.foo", "price_month": "5.000",
				"included_from": "plan.m"}
		}), "OMR", "meter k8s.foo is not one this engine knows"},
	} {
		_, _, err := OfferOf(tc.c, store.PlanBookDivisor, tc.currency)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "committed offer version ") {
			t.Errorf("%s: OfferOf error %v; want one saying %q", name, err, tc.want)
		}
	}
}

// TestHashOf: the content hash of the offer contract covers the document
// alone: white space after it hashes as the document, anything else after it
// is refused, and the version, content_hash and published_at keys are not
// hashed.
func TestHashOf(t *testing.T) {
	good := committedFixture(t)
	h, err := hashOf(good.Body)
	if err != nil || h != good.Hash {
		t.Fatalf("hashOf(the published document) = %q, %v; want %q", h, err, good.Hash)
	}
	if h, err := hashOf(append(append([]byte{}, good.Body...), " \n\t"...)); err != nil || h != good.Hash {
		t.Errorf("hashOf(the document and white space) = %q, %v; want %q", h, err, good.Hash)
	}
	if _, err := hashOf(append(append([]byte{}, good.Body...), "{}"...)); err == nil || err.Error() != "data after the document" {
		t.Errorf("hashOf(the document and {}) error %v; want data after the document", err)
	}
	other := bodyWith(t, func(d map[string]any) {
		d["version"] = json.Number("7")
		d["content_hash"] = "sha256:00"
		d["published_at"] = "2030-01-01T00:00:00Z"
	})
	if h, err := hashOf(other); err != nil || h != good.Hash {
		t.Errorf("hashOf(another version, hash and time) = %q, %v; want %q", h, err, good.Hash)
	}
	if h, err := hashOf(bodyWith(t, func(d map[string]any) { d["currency"] = "USD" })); err != nil || h == good.Hash {
		t.Errorf("hashOf(another currency) = %q, %v; want a hash other than %q", h, err, good.Hash)
	}
}

// TestImport_TheCommittedOfferPublishesAsItself: an engine with an empty
// database adopts the committed version 1 of the default plans book, and its
// plans book publishes that document again, byte for byte; version 1 is
// recorded as committed, a second import writes nothing, and the engine's
// next publication is version 2.
func TestImport_TheCommittedOfferPublishesAsItself(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	want, err := os.ReadFile(defaultPath)
	if err != nil {
		t.Fatal(err)
	}
	c := committedFixture(t)
	if wanted, err := st.OfferImportWanted(ctx); err != nil || !wanted {
		t.Fatalf("OfferImportWanted on an empty database = %v, %v; want true", wanted, err)
	}
	res, err := Import(ctx, st, c, "test")
	if err != nil {
		t.Fatal(err)
	}
	if res.State != store.DefaultOfferApplied || !res.Wrote || !strings.Contains(res.Detail, "committed offer version 1") {
		t.Fatalf("Import = %+v", res)
	}
	if wanted, err := st.OfferImportWanted(ctx); err != nil || wanted {
		t.Fatalf("OfferImportWanted after the import = %v, %v; want false", wanted, err)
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
	doc.PricesAsOf = "2026-10-20"
	if doc.ContentHash, err = contentHash(doc); err != nil {
		t.Fatal(err)
	}
	v := int64(1)
	doc.Version, doc.PublishedAt = &v, "2026-12-05T00:05:00Z"
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if got = append(got, '\n'); !bytes.Equal(got, want) {
		t.Fatalf("the imported plans book publishes another document than the committed one:\n%s", got)
	}

	if version, _, open, err := st.OfferNotCommitted(ctx, 0); err != nil || version != 1 || open {
		t.Fatalf("OfferNotCommitted = %d, %v, %v; want version 1, committed", version, open, err)
	}
	if res, err := Import(ctx, st, c, "test"); err != nil || res.Wrote {
		t.Fatalf("a second Import = %+v, %v; want nothing written", res, err)
	}
	if res, err := st.EnsureDefaultOffer(ctx, offer.MustDefault(), "test"); err != nil || res.Wrote {
		t.Fatalf("EnsureDefaultOffer after the import = %+v, %v; want nothing written", res, err)
	}
	p := &Publisher{Store: st, Seller: "t01.omani.works", Metrics: metrics.New(), Now: func() time.Time { return time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC) }}
	r, err := p.PublishIfChanged(ctx)
	if err != nil || r.Refused != "" || (r.Version != 0 && r.Version != 2) {
		t.Fatalf("the first publication after the import = %+v, %v; want none or version 2", r, err)
	}
}

// TestImport_ADatabaseWithPackagesImportsNothing: an engine whose plans book
// has packages already keeps them; the committed offer is not adopted.
func TestImport_ADatabaseWithPackagesImportsNothing(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	if _, err := st.EnsureDefaultOffer(ctx, offer.MustDefault(), "test"); err != nil {
		t.Fatal(err)
	}
	if wanted, err := st.OfferImportWanted(ctx); err != nil || wanted {
		t.Fatalf("OfferImportWanted with the default offer written = %v, %v; want false", wanted, err)
	}
	c := committedWith(t, func(doc map[string]any) { docPackage(t, doc, "plan.s")["price_month"] = "2.990" })
	res, err := Import(ctx, st, c, "test")
	if err != nil || res.Wrote {
		t.Fatalf("Import = %+v, %v; want nothing written", res, err)
	}
	pb, err := st.GetPriceBookByName(ctx, store.PlanBookName)
	if err != nil {
		t.Fatal(err)
	}
	items, err := st.ListPriceItems(ctx, pb.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.SKU == "plan.s" && (it.AnnualPrice == nil || TrimDec(*it.AnnualPrice) != "29.88") {
			t.Fatalf("plan.s = %s after a refused import; want the default 29.88", *it.AnnualPrice)
		}
	}
}
