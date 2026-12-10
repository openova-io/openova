package offer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The default offer carries the catalog seed's prices and the
// organization-controller's shapes.
func TestDefaultParses(t *testing.T) {
	d := Default()
	if d.Schema != SchemaID || d.Version != 0 || d.Seller != "" || d.Currency != "OMR" || d.CurrencyDecimals != 3 ||
		d.PriceBook != "default" || d.PricesAsOf != "2026-11-12" || d.PublishedAt.Format("2006-01-02T15:04:05Z07:00") != "2026-11-12T00:00:00Z" {
		t.Fatalf("header: %+v", d)
	}
	want := []Package{
		{SKU: "plan.s", Slug: "s", Name: "S", PriceMinor: 2490, VCPU: "1", MemoryGB: "2", DiskGB: "25"},
		{SKU: "plan.m", Slug: "m", Name: "M", PriceMinor: 4490, VCPU: "2", MemoryGB: "4", DiskGB: "50"},
		{SKU: "plan.l", Slug: "l", Name: "L", PriceMinor: 7990, VCPU: "4", MemoryGB: "8", DiskGB: "100"},
		{SKU: "plan.xl", Slug: "xl", Name: "XL", PriceMinor: 13990, VCPU: "8", MemoryGB: "16", DiskGB: "250"},
	}
	if len(d.Packages) != len(want) {
		t.Fatalf("%d packages, want %d", len(d.Packages), len(want))
	}
	for i, w := range want {
		if got := d.Packages[i]; got != w {
			t.Errorf("package %d = %+v, want %+v", i, got, w)
		}
	}
	if len(d.Features) != 1 {
		t.Fatalf("%d features, want 1", len(d.Features))
	}
	f := d.Features[0]
	if f.Key != "dr_topology" || f.Kind != "level" || strings.Join(f.Levels, "|") != "single region|active-passive" || len(f.Cells) != 4 {
		t.Fatalf("feature: %+v", f)
	}
	for _, p := range want {
		c, ok := f.Cells[p.SKU]
		if !ok || c.State != "included" || c.Level == nil || *c.Level != 0 {
			t.Errorf("cell %s: %+v (present %v)", p.SKU, c, ok)
		}
	}
	if !bytes.Equal(d.Raw, defaultBody) {
		t.Error("Raw is not the embedded file")
	}
}

// variant is the default offer as a JSON tree changed by mutate, re-encoded,
// with its content_hash set to the hash of the result, so that only the
// mutation can make Parse refuse it.
func variant(t *testing.T, mutate func(doc map[string]any)) []byte {
	t.Helper()
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(defaultBody))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	mutate(doc)
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	h, err := Hash(b)
	if err != nil {
		t.Fatal(err)
	}
	doc["content_hash"] = h
	if b, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	return b
}

func pkg(doc map[string]any, i int) map[string]any {
	return doc["packages"].([]any)[i].(map[string]any)
}

func cells(doc map[string]any) map[string]any {
	return doc["features"].([]any)[0].(map[string]any)["cells"].(map[string]any)
}

func TestParseRefuses(t *testing.T) {
	cases := []struct {
		name, want string
		mutate     func(doc map[string]any)
	}{
		{"rule 1: a sku twice", "is not unique (rule 1)", func(d map[string]any) { pkg(d, 1)["sku"] = "plan.s" }},
		{"rule 2: a cell of no package", `"plan.xxl" is not the sku of a package of this document (rule 2)`, func(d map[string]any) {
			cells(d)["plan.xxl"] = map[string]any{"state": "included"}
		}},
		{"rule 3: more digits than the currency has", `"2.4900" has more than currency_decimals (3) digits after the point (rule 3)`, func(d map[string]any) {
			pkg(d, 0)["price_month"] = "2.4900"
		}},
		{"rule 3: in a cell's add-on", `"5.0001" has more than currency_decimals (3) digits after the point (rule 3)`, func(d map[string]any) {
			cells(d)["plan.m"].(map[string]any)["next_level_addon"].(map[string]any)["price_month"] = "5.0001"
		}},
		{"rule 4: a level beyond the levels", "level: 2 is not an index into the 2 levels (rule 4)", func(d map[string]any) {
			cells(d)["plan.l"].(map[string]any)["level"] = 2
		}},
		{"rule 5: a seller with version 0", `seller: "x.example" with version 0; the default offer has no seller (rule 5)`, func(d map[string]any) { d["seller"] = "x.example" }},
		{"rule 6: larger than 512 KiB", "more than 524288 (rule 6)", func(d map[string]any) { pkg(d, 0)["tagline"] = strings.Repeat("x", MaxBytes) }},
		{"rule 7: no cores", `packages[0].shape.vcpu: "0" is not greater than zero (rule 7)`, func(d map[string]any) {
			pkg(d, 0)["shape"].(map[string]any)["vcpu"] = "0"
		}},
		{"rule 7: no memory", `packages[1].shape.memory_gb: "0.000" is not greater than zero (rule 7)`, func(d map[string]any) {
			pkg(d, 1)["shape"].(map[string]any)["memory_gb"] = "0.000"
		}},
		{"rule 7: no disk", `packages[3].shape.disk_gb: "0" is not greater than zero (rule 7)`, func(d map[string]any) {
			pkg(d, 3)["shape"].(map[string]any)["disk_gb"] = json.Number("0")
		}},
		{"an unknown field", `unknown field "discount"`, func(d map[string]any) { pkg(d, 2)["discount"] = "1" }},
		{"a null", "a null value", func(d map[string]any) { pkg(d, 2)["badge"] = nil }},
		{"a required field missing", "packages[2].shape: required", func(d map[string]any) { delete(pkg(d, 2), "shape") }},
		{"no package", "packages: empty", func(d map[string]any) { d["packages"] = []any{}; d["features"] = []any{} }},
		{"a state the contract does not list", `"gifted" is not one of included, optional, not_offered, teaser`, func(d map[string]any) {
			cells(d)["plan.s"].(map[string]any)["state"] = "gifted"
		}},
		{"a kind the contract does not list", `"list" is not one of boolean, quantity, level, access`, func(d map[string]any) {
			d["features"].([]any)[0].(map[string]any)["kind"] = "list"
		}},
		{"an overage the contract does not list", `"capped" is not one of metered, hard_cap, unlimited`, func(d map[string]any) {
			cells(d)["plan.s"].(map[string]any)["overage"] = "capped"
		}},
		{"a plan sku without its prefix", `packages[0].sku: "s" does not match`, func(d map[string]any) { pkg(d, 0)["sku"] = "s" }},
		{"another schema", `schema: "openova.io/commerce-offer/v2"`, func(d map[string]any) { d["schema"] = "openova.io/commerce-offer/v2" }},
		{"a quantity with an exponent", `"1e3" does not match`, func(d map[string]any) { pkg(d, 0)["shape"].(map[string]any)["vcpu"] = json.Number("1e3") }},
	}
	for _, c := range cases {
		_, err := Parse(variant(t, c.mutate))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Parse error %v, want one containing %q", c.name, err, c.want)
		}
	}
	// The control: the same re-encoding with no change parses, so each refusal
	// above is the mutation's.
	if _, err := Parse(variant(t, func(map[string]any) {})); err != nil {
		t.Fatalf("the unchanged default, re-encoded: %v", err)
	}
	// A JSON number is accepted for a quantity on read.
	if d, err := Parse(variant(t, func(d map[string]any) { pkg(d, 0)["shape"].(map[string]any)["vcpu"] = json.Number("1.5") })); err != nil || d.Packages[0].VCPU != "1.5" {
		t.Errorf("a number quantity: %v", err)
	}
	// Fewer digits than the currency has are minor units all the same.
	if d, err := Parse(variant(t, func(d map[string]any) { pkg(d, 0)["price_month"] = "2.49"; pkg(d, 1)["price_month"] = "13" })); err != nil ||
		d.Packages[0].PriceMinor != 2490 || d.Packages[1].PriceMinor != 13000 {
		t.Errorf("prices 2.49 and 13: %v", err)
	}
	// The hash binds the content: a changed price with the old hash is refused.
	b := bytes.Replace(defaultBody, []byte(`"price_month": "2.490"`), []byte(`"price_month": "2.000"`), 1)
	if _, err := Parse(b); err == nil || !strings.Contains(err.Error(), "is not the hash of the document") {
		t.Errorf("a changed price under the old hash: %v", err)
	}
	if _, err := Parse(append(append([]byte(nil), defaultBody...), []byte("{}")...)); err == nil || !strings.Contains(err.Error(), "data after the document") {
		t.Errorf("data after the document: %v", err)
	}
}

// engineDefault is the document the billing engine publishes from its default
// plans book, written by the engine's own builder
// (products/chargeback/internal/offerpub, TestDefaultBook_PublishesWhatTheContractAccepts).
const engineDefault = "../../../../products/chargeback/internal/offerpub/testdata/published-default-offer.json"

// TestParse_TheEngineDefaultOffer: what the engine publishes from its default
// plans book parses, so catalyst-api commits it. Its quantity features name no
// add-on: the units above a package are metered usage. The document as the
// engine built it before, with the meter item as the add-on of bandwidth and
// disk, is refused on exactly those two.
func TestParse_TheEngineDefaultOffer(t *testing.T) {
	body, err := os.ReadFile(engineDefault)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse refuses the engine's default offer: %v", err)
	}
	if d.Version != 1 || d.Seller != "t01.omani.works" || len(d.Packages) != 4 || d.Smallest().SKU != "plan.s" {
		t.Fatalf("header: version %d, seller %q, %d packages", d.Version, d.Seller, len(d.Packages))
	}
	quantity := map[string]string{}
	for _, f := range d.Features {
		if f.Kind != "quantity" {
			continue
		}
		quantity[f.Key] = f.AddonSKU
		for sku, c := range f.Cells {
			if c.State == "included" && c.Overage != "metered" {
				t.Errorf("%s on %s: overage %q, want metered", f.Key, sku, c.Overage)
			}
		}
	}
	if len(quantity) != 2 || quantity["bandwidth"] != "" || quantity["disk"] != "" {
		t.Fatalf("the quantity features and their add-on: %v, want bandwidth and disk with none", quantity)
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	for i, sku := range []string{"eip.bandwidth_mbps", "k8s.pvc_gb"} {
		doc["features"].([]any)[i].(map[string]any)["addon_sku"] = sku
	}
	b, _ := json.Marshal(doc)
	if doc["content_hash"], err = Hash(b); err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(doc)
	_, err = Parse(b)
	if err == nil || !strings.Contains(err.Error(), `features[0].addon_sku: "eip.bandwidth_mbps" does not match`) || !strings.Contains(err.Error(), `features[1].addon_sku: "k8s.pvc_gb" does not match`) {
		t.Errorf("a meter item as the add-on of bandwidth and disk: Parse error %v", err)
	}
}

func TestHash(t *testing.T) {
	// Known answer: the canonical text is written out here, not taken from Hash.
	sum := sha256.Sum256([]byte(`{"a":"x<y","b":[1,{"c":true,"d":2.50}]}`))
	want := "sha256:" + hex.EncodeToString(sum[:])
	for _, body := range []string{
		`{"b": [1, {"d": 2.50, "c": true}], "a": "x<y", "version": 3, "content_hash": "z", "published_at": "t"}`,
		"{\n  \"a\" : \"x<y\",\n\t\"b\":[ 1 ,{\"c\":true,\"d\":2.50} ]\n}\n",
	} {
		if got, err := Hash([]byte(body)); err != nil || got != want {
			t.Errorf("Hash(%s) = %s, %v; want %s", body, got, err, want)
		}
	}
	a, _ := Hash(defaultBody)
	if b, _ := Hash(bytes.Replace(defaultBody, []byte(`"4.490"`), []byte(`"4.491"`), 1)); a == b {
		t.Error("a changed price does not change the hash")
	}
	if a != Default().ContentHash {
		t.Errorf("the default offer's content_hash %s is not its hash %s", Default().ContentHash, a)
	}
}

func TestPackageBySlugAndSmallest(t *testing.T) {
	d := Default()
	if p, ok := d.PackageBySlug(" M "); !ok || p.SKU != "plan.m" {
		t.Errorf("PackageBySlug(\" M \") = %+v, %v", p, ok)
	}
	if _, ok := d.PackageBySlug("flexi"); ok {
		t.Error("PackageBySlug(\"flexi\") found a package")
	}
	if p := d.Smallest(); p.SKU != "plan.s" {
		t.Errorf("Smallest() = %s, want plan.s", p.SKU)
	}
	tie := &Document{Packages: []Package{{SKU: "plan.b", PriceMinor: 5}, {SKU: "plan.c", PriceMinor: 4}, {SKU: "plan.a", PriceMinor: 4}}}
	if p := tie.Smallest(); p.SKU != "plan.a" {
		t.Errorf("Smallest() of a tie = %s, want plan.a", p.SKU)
	}
}

func TestConfigMap(t *testing.T) {
	type carrier struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name        string            `json:"name"`
			Namespace   string            `json:"namespace"`
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	d := Default()
	out, err := ConfigMap(d, "01JCDZ7K9M3Q4T5V6W7X8Y9Z0A")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(out, []byte("apiVersion: v1\ndata:\n  offer.json: |\n    {\n      \"schema\": ")) {
		t.Errorf("the default offer is not a literal block:\n%s", out)
	}
	var c carrier
	if err := yaml.UnmarshalStrict(out, &c); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if c.APIVersion != "v1" || c.Kind != "ConfigMap" || c.Metadata.Name != "commerce-offer" || c.Metadata.Namespace != "catalyst-system" ||
		len(c.Metadata.Labels) != 1 || c.Metadata.Labels["app.kubernetes.io/managed-by"] != "flux" || len(c.Data) != 1 {
		t.Errorf("carrier: %+v", c)
	}
	a := c.Metadata.Annotations
	if len(a) != 3 || a["catalyst.openova.io/change-id"] != "01JCDZ7K9M3Q4T5V6W7X8Y9Z0A" || a["commerce.openova.io/offer-version"] != "0" ||
		a["commerce.openova.io/offer-hash"] != "sha256:3fc0a4505fe5c4f28ef455aeb04658f70af55036b34f73cd2aa810541597846a" {
		t.Errorf("annotations: %v", a)
	}
	if c.Data["offer.json"] != string(d.Raw) {
		t.Errorf("offer.json is not the document byte for byte:\n%q", c.Data["offer.json"])
	}
	// Texts a literal block cannot hold, and one it holds without a final line break.
	for _, raw := range []string{"{\r\n\"a\": 1}\r\n", "{\"a\": \"\u00e9\u2028\"}", "{\"a\":\n\t1}", "{\"a\": 1} \n", "{\"a\": 1}\n\n", " {\"a\": 1}\n", "{\n   \n\"a\": 1}\n"} {
		out, err := ConfigMap(&Document{Raw: []byte(raw), ContentHash: "h"}, "id")
		if err != nil {
			t.Fatal(err)
		}
		var c carrier
		if err := yaml.UnmarshalStrict(out, &c); err != nil || c.Data["offer.json"] != raw {
			t.Errorf("raw %q: %v, read back %q\n%s", raw, err, c.Data["offer.json"], out)
		}
	}
	if _, err := ConfigMap(d, ""); err == nil {
		t.Error("a ConfigMap without a change id")
	}
}

// verdictCase is one case of testdata/verdicts.json: the verdicts every
// parser of the contract reaches. Billing's parser reads the same file, so a
// rule changed in one parser alone fails the other's test.
type verdictCase struct {
	Name   string                     `json:"name"`
	Set    map[string]json.RawMessage `json:"set"`
	Delete []string                   `json:"delete"`
	Accept bool                       `json:"accept"`
}

func readVerdicts(t *testing.T, path string) []verdictCase {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // the test's own testdata file, path fixed by the test
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Cases []verdictCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Cases) < 20 {
		t.Fatalf("%s: %d cases, %v", path, len(f.Cases), err)
	}
	return f.Cases
}

// parentOf walks a '/'-separated path to the node holding its last part.
func parentOf(t *testing.T, root any, path string) (any, string) {
	t.Helper()
	parts := strings.Split(path, "/")
	cur := root
	for _, p := range parts[:len(parts)-1] {
		switch n := cur.(type) {
		case map[string]any:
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

func applyVerdict(t *testing.T, doc map[string]any, c verdictCase) {
	t.Helper()
	for path, raw := range c.Set {
		var v any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("%s: %s: %v", c.Name, path, err)
		}
		switch n, key := parentOf(t, doc, path); p := n.(type) {
		case map[string]any:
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
		p, ok := n.(map[string]any)
		if _, has := p[key]; !ok || !has {
			t.Fatalf("%s: %s: nothing to delete", c.Name, path)
		}
		delete(p, key)
	}
}

func TestParseVerdicts(t *testing.T) {
	for _, c := range readVerdicts(t, "testdata/verdicts.json") {
		_, err := Parse(variant(t, func(doc map[string]any) { applyVerdict(t, doc, c) }))
		if (err == nil) != c.Accept {
			t.Errorf("%s: the verdict is accept=%v; Parse said %v", c.Name, c.Accept, err)
		}
	}
}
