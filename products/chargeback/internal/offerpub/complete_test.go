package offerpub

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// TestComplete_EveryCombination is the completeness rule as one table: every
// combination of what an offer may lack. The document has no package, or two
// packages of which the first or the second has each of vcpu, memory_gb and
// disk_gb absent, zero or above zero; the seller is empty or named. The
// sentence of a refusal is that of the first rule broken: no package, then
// the incomplete package naming every dimension it lacks, then the seller.
func TestComplete_EveryCombination(t *testing.T) {
	const noSeller = "the offer names no seller: EVENT_SOURCE is not chargeback/<sovereign-fqdn>"
	states := []string{"absent", "0.000", "0.5"}
	dec := func(s string) *store.Decimal {
		if s == "absent" {
			return nil
		}
		d := store.Decimal(s)
		return &d
	}
	full := func(sku string) packageDoc {
		return packageDoc{SKU: sku, Shape: packageShape{VCPU: dec("1"), MemoryGB: dec("2"), DiskGB: dec("25")}}
	}
	cells, published := 0, 0
	check := func(doc Document, want string) {
		t.Helper()
		cells++
		if want == "" {
			published++
		}
		if got := Complete(doc); got != want {
			t.Errorf("seller %q, packages %+v: Complete = %q, want %q", doc.Seller, doc.Packages, got, want)
		}
	}
	for _, seller := range []string{"", "t01.omani.works"} {
		check(Document{Seller: seller}, "the offer has no package")
		for pos := 0; pos < 2; pos++ {
			for _, v := range states {
				for _, m := range states {
					for _, d := range states {
						pks := []packageDoc{full("plan.s"), full("plan.m")}
						pks[pos].Shape = packageShape{VCPU: dec(v), MemoryGB: dec(m), DiskGB: dec(d)}
						var lacks []string
						for i, s := range []string{v, m, d} {
							if s != "0.5" {
								lacks = append(lacks, []string{"vcpu", "memory_gb", "disk_gb"}[i])
							}
						}
						want := ""
						if len(lacks) > 0 {
							want = "package " + pks[pos].SKU + " has no " + strings.Join(lacks, ", ") + " greater than zero"
						} else if seller == "" {
							want = noSeller
						}
						check(Document{Seller: seller, Packages: pks}, want)
					}
				}
			}
		}
	}
	if cells != 110 || published != 2 {
		t.Fatalf("%d cells, %d published; want 110 and 2", cells, published)
	}
}

// TestComplete_AddonSKU: a document whose feature names an add-on sku that the
// offer contract refuses is not published, and the sentence names the feature
// and the sku; no add-on, or one the contract accepts, publishes. The rule
// comes after the packages and before the seller.
func TestComplete_AddonSKU(t *testing.T) {
	one := func(s string) *store.Decimal { d := store.Decimal(s); return &d }
	pk := []packageDoc{{SKU: "plan.s", Shape: packageShape{VCPU: one("1"), MemoryGB: one("2"), DiskGB: one("25")}}}
	refused := func(key, sku string) string {
		return "feature " + key + " names the add-on sku \"" + sku + "\", which the offer contract refuses: an add-on sku matches ^addon\\.[a-z0-9][a-z0-9_.-]*$"
	}
	for _, tc := range []struct{ sku, want string }{
		{"", ""},
		{"addon.backup", ""},
		{"addon.dr-active-passive", ""},
		{"addon.backup_daily", ""},
		{"eip.bandwidth_mbps", refused("extra", "eip.bandwidth_mbps")},
		{"k8s.pvc_gb", refused("extra", "k8s.pvc_gb")},
		{"backup", refused("extra", "backup")},
		{"addon.", refused("extra", "addon.")},
		{"addon.Backup", refused("extra", "addon.Backup")},
		{"addon.-x", refused("extra", "addon.-x")},
	} {
		doc := Document{Seller: "t01.omani.works", Packages: pk, Features: []packageFeature{
			{Key: "backup", Kind: store.FeatureKindBoolean, AddonSKU: "addon.backup"},
			{Key: "extra", Kind: store.FeatureKindBoolean, AddonSKU: tc.sku},
		}}
		if got := Complete(doc); got != tc.want {
			t.Errorf("addon_sku %q: Complete = %q, want %q", tc.sku, got, tc.want)
		}
	}
	// The order: an incomplete package is named first, the seller last.
	bad := Document{Packages: []packageDoc{{SKU: "plan.s"}}, Features: []packageFeature{{Key: "disk", AddonSKU: "k8s.pvc_gb"}}}
	if got := Complete(bad); got != "package plan.s has no vcpu, memory_gb, disk_gb greater than zero" {
		t.Errorf("an incomplete package and a refused add-on: Complete = %q", got)
	}
	bad.Packages = pk
	if got := Complete(bad); got != refused("disk", "k8s.pvc_gb") {
		t.Errorf("a refused add-on and no seller: Complete = %q", got)
	}
}

// TestAddonSKUPattern_IsTheContracts: the engine refuses exactly what the
// contract refuses: its pattern is the schema's pattern of a feature's
// addon_sku, read from docs/contracts/commerce-offer.schema.json.
func TestAddonSKUPattern_IsTheContracts(t *testing.T) {
	var schema struct {
		Properties struct {
			Features struct {
				Items struct {
					Properties struct {
						AddonSKU struct {
							Pattern string `json:"pattern"`
						} `json:"addon_sku"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"features"`
		} `json:"properties"`
	}
	b, err := os.ReadFile(contractSchema)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &schema); err != nil {
		t.Fatal(err)
	}
	if got := schema.Properties.Features.Items.Properties.AddonSKU.Pattern; got != AddonSKUPattern {
		t.Fatalf("the contract's pattern of a feature's addon_sku is %q, the engine's %q", got, AddonSKUPattern)
	}
}

func TestSellerOf(t *testing.T) {
	for in, want := range map[string]string{"chargeback/t01.omani.works": "t01.omani.works", "chargeback": "", "chargeback/": "", "other/t01.omani.works": "", "chargeback/a/b": ""} {
		if got := SellerOf(in); got != want {
			t.Errorf("SellerOf(%q) = %q, want %q", in, got, want)
		}
	}
}
