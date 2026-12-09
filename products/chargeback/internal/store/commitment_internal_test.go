package store

import (
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/offer"
)

// The explorer prices a package's plan-hours at the flat monthly price over
// the hours of the month (DESIGN.md §22.11) for the packages of the default
// offer; the SQL list is a constant, so it is held to the offer's plan items
// here.
func TestPackagePlanSKUListMatchesTheCatalog(t *testing.T) {
	var want []string
	for _, it := range offer.MustDefault().PlanItems() {
		if PlanBillable(strings.TrimPrefix(it.SKU, PlanSKUPrefix)) {
			want = append(want, "'"+it.SKU+"'")
		}
	}
	if got := strings.Join(want, ", "); got != packagePlanSKUListSQL {
		t.Fatalf("packagePlanSKUListSQL = %s, the default offer says %s", packagePlanSKUListSQL, got)
	}
}
