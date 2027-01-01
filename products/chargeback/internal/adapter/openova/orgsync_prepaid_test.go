package openova

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The checkout's prepaid amount (DESIGN.md §22.11): spec.commerce.
// prepaidAmount is what the checkout collected for the package and its
// add-ons; the adapter records it on the platform Source so the first
// statement credits it. Read tolerantly, written only when it differs.

func TestReadOrgCommercePrepaidAmount(t *testing.T) {
	f, err := readOrg(orgUnstructured("acme", withCommerce("plan.m", nil, map[string]any{"prepaidAmount": " 5.990 "})))
	if err != nil || f.Commerce.PrepaidAmount == nil || string(*f.Commerce.PrepaidAmount) != "5.990" {
		t.Fatalf("prepaid = %v err %v", f.Commerce.PrepaidAmount, err)
	}
	for _, bad := range []any{"0", "-1", "abc", 4.49, ""} {
		f, _ = readOrg(orgUnstructured("acme", withCommerce("plan.m", nil, map[string]any{"prepaidAmount": bad})))
		if f.Commerce.PrepaidAmount != nil {
			t.Fatalf("%v read as %v, want absent", bad, *f.Commerce.PrepaidAmount)
		}
	}
}

func TestSyncOrganizationRecordsThePrepaidAmountOnce(t *testing.T) {
	repo := growRepo(t)
	s := &OrgSync{Repo: repo, Metrics: metrics.New()}
	ctx := context.Background()
	org := func(amount string) func(map[string]any) {
		return func(spec map[string]any) {
			spec["planSlug"] = "m"
			withCommerce("plan.m", nil, map[string]any{"prepaidAmount": amount})(spec)
		}
	}
	if err := s.SyncOrganization(ctx, orgUnstructured("acme", org("4.490"))); err != nil {
		t.Fatal(err)
	}
	if src := orgSourceOf(t, repo, "acme"); src.PrepaidAmount == nil || string(*src.PrepaidAmount) != "4.490" || repo.prepaidWrites != 1 {
		t.Fatalf("source prepaid %v writes %d", src.PrepaidAmount, repo.prepaidWrites)
	}
	// The same figure written differently is the same figure: no write.
	if err := s.SyncOrganization(ctx, orgUnstructured("acme", org("4.49"))); err != nil || repo.prepaidWrites != 1 {
		t.Fatalf("resync wrote again: %d %v", repo.prepaidWrites, err)
	}
	// A block without the field drives nothing.
	if err := s.SyncOrganization(ctx, orgUnstructured("acme", func(spec map[string]any) { spec["planSlug"] = "m" })); err != nil || repo.prepaidWrites != 1 {
		t.Fatalf("absent block wrote: %d %v", repo.prepaidWrites, err)
	}
}

// The payment of an order that changed the package of an Organization that
// exists is its own row, once; the first order's amount stays on the Source.
func TestSyncOrganizationRecordsThePaymentOfALaterOrder(t *testing.T) {
	repo := growRepo(t)
	s := &OrgSync{Repo: repo, Metrics: metrics.New()}
	ctx := context.Background()
	if err := s.SyncOrganization(ctx, orgUnstructured("acme", func(spec map[string]any) {
		spec["planSlug"] = "m"
		withCommerce("plan.m", nil, map[string]any{"prepaidAmount": "4.490"})(spec)
	})); err != nil {
		t.Fatal(err)
	}
	later := orgUnstructured("acme", func(spec map[string]any) {
		spec["planSlug"] = "l"
		withCommerce("plan.l", nil, map[string]any{"prepaidAmount": "7.990", "orderID": "ord-2"})(spec)
	})
	later.SetAnnotations(map[string]string{orderedAtAnnotation: "2026-12-16T00:00:00Z"})
	for i := 0; i < 2; i++ {
		if err := s.SyncOrganization(ctx, later); err != nil {
			t.Fatal(err)
		}
	}
	src := orgSourceOf(t, repo, "acme")
	if src.PrepaidAmount == nil || string(*src.PrepaidAmount) != "4.490" || repo.prepaidWrites != 1 {
		t.Fatalf("the first order's amount = %v after %d writes, want 4.490 once", src.PrepaidAmount, repo.prepaidWrites)
	}
	if len(repo.payments) != 1 || string(repo.payments[src.ID+"/ord-2"]) != "7.990" {
		t.Fatalf("payments = %v, want 7.990 for ord-2", repo.payments)
	}
}

// The Organization lists what every order paid. Two orders that came while this
// sync was away are both credited, and the first order's amount too when the
// first sync comes after the change.
func TestSyncOrganizationRecordsThePaymentsOfOvertakenOrders(t *testing.T) {
	repo := growRepo(t)
	s := &OrgSync{Repo: repo, Metrics: metrics.New()}
	org := orgUnstructured("acme", func(spec map[string]any) {
		spec["planSlug"] = "xl"
		withCommerce("plan.xl", nil, map[string]any{"prepaidAmount": "13.990", "orderID": "ord-3"})(spec)
	})
	org.SetAnnotations(map[string]string{orderedAtAnnotation: "2026-12-16T00:00:00Z",
		orderPaymentsAnnotation: `[{"order":"ord-1","amount":"4.490","first":true},{"order":"ord-2","amount":"7.990"},{"order":"ord-3","amount":"13.990"}]`})
	for range 2 {
		if err := s.SyncOrganization(context.Background(), org); err != nil {
			t.Fatal(err)
		}
	}
	src := orgSourceOf(t, repo, "acme")
	if src.PrepaidAmount == nil || *src.PrepaidAmount != "4.490" || repo.prepaidWrites != 1 {
		t.Errorf("the first order's amount = %v after %d writes, want 4.490 once", src.PrepaidAmount, repo.prepaidWrites)
	}
	if len(repo.payments) != 2 || repo.payments[src.ID+"/ord-2"] != "7.990" || repo.payments[src.ID+"/ord-3"] != "13.990" {
		t.Errorf("payments = %v, want 7.990 for ord-2 and 13.990 for ord-3", repo.payments)
	}

	// A list that cannot be read does not hide the payment of the block.
	org.SetAnnotations(map[string]string{orderedAtAnnotation: "2026-12-16T00:00:00Z", orderPaymentsAnnotation: "{"})
	if err := unstructured.SetNestedField(org.Object, "ord-4", "spec", "commerce", "orderID"); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncOrganization(context.Background(), org); err != nil || repo.payments[src.ID+"/ord-4"] != "13.990" {
		t.Errorf("payments = %v, %v", repo.payments, err)
	}
}

// The retired flexi plan reads as S in grow mode; a mode the order states
// wins over the mapping.
func TestReadOrgMapsTheRetiredFlexiPlanToSGrow(t *testing.T) {
	f, _ := readOrg(orgUnstructured("acme", func(spec map[string]any) { spec["planSlug"] = "Flexi" }))
	if f.PlanSlug != "s" || !f.FlexiRetired || f.Commerce.OverageMode != store.OverageModeGrow {
		t.Fatalf("flexi = plan %q retired %v mode %q, want s / true / grow", f.PlanSlug, f.FlexiRetired, f.Commerce.OverageMode)
	}
	f, _ = readOrg(orgUnstructured("acme", func(spec map[string]any) {
		spec["planSlug"] = "flexi"
		withCommerce("", nil, map[string]any{"overageMode": "capped"})(spec)
	}))
	if f.PlanSlug != "s" || f.Commerce.OverageMode != store.OverageModeCapped {
		t.Fatalf("flexi with a stated mode = %q / %q", f.PlanSlug, f.Commerce.OverageMode)
	}
	f, _ = readOrg(orgUnstructured("acme", func(spec map[string]any) { spec["planSlug"] = "m" }))
	if f.FlexiRetired || f.Commerce.OverageMode != "" {
		t.Fatalf("m = %+v", f)
	}
}
