package offerpub

import (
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

func TestSellerOf(t *testing.T) {
	for in, want := range map[string]string{"chargeback/t01.omani.works": "t01.omani.works", "chargeback": "", "chargeback/": "", "other/t01.omani.works": "", "chargeback/a/b": ""} {
		if got := SellerOf(in); got != want {
			t.Errorf("SellerOf(%q) = %q, want %q", in, got, want)
		}
	}
}
