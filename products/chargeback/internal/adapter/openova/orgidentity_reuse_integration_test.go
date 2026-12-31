package openova

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// orgObject is an Organization as a cluster holds it: with a uid, a creation
// time and, unless it is an older object, its tenant id.
func orgObject(slug, uid, tenantID string, created time.Time) *unstructured.Unstructured {
	o := orgUnstructured(slug, func(spec map[string]any) { spec["billingMode"] = "chargeback" })
	o.SetUID(types.UID(uid))
	o.SetCreationTimestamp(metav1.Time{Time: created})
	if tenantID != "" {
		o.SetLabels(map[string]string{"openova.io/tenant-id": tenantID})
	}
	return o
}

// TestIntegrationANameTakenAgainStartsWithAnEmptyAccount deletes an
// Organization, creates another with the same name and expects two records:
// the first with its usage, price and invoice, the second without any.
func TestIntegrationANameTakenAgainStartsWithAnEmptyAccount(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	s := &OrgSync{Repo: st, Metrics: metrics.New()}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	platformSource := func(customer string) store.CostSource {
		t.Helper()
		srcs, err := st.ListSources(ctx, store.OperatorScope, customer)
		must(err)
		for _, src := range srcs {
			if src.Kind == SourceKindOrg {
				return src
			}
		}
		t.Fatalf("customer %s has no platform source: %+v", customer, srcs)
		return store.CostSource{}
	}

	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	pc := &PlatformCollector{Repo: st, Metrics: metrics.New(), Now: func() time.Time { return now }}
	pc.ObserveNamespace(orgNamespace("acme"))

	// The first owner of the name: usage, an own price and an invoice.
	first := orgObject("acme", "uid-1", "tenant-1", now.Add(-time.Hour))
	must(s.SyncOrganization(ctx, first))
	old, err := st.GetCustomerBySlug(ctx, "acme")
	must(err)
	oldSrc := platformSource(old.ID)
	pc.ObservePod(testPod("acme", "web-0", "pod-1", now.Add(-30*time.Minute), "500m", "1Gi"))
	_, err = pc.EmitOrg(ctx, "acme")
	must(err)
	usage, err := st.UsageCount(ctx, oldSrc.ID)
	must(err)
	if usage == 0 {
		t.Fatal("the first Organization has no usage; the test proves nothing")
	}
	book, err := st.CreatePriceBook(ctx, store.PriceBookInput{Name: "agreed with the first owner", Scope: "platform", Currency: "USD"})
	must(err)
	must(st.SetSourcePriceBook(ctx, oldSrc.ID, book.ID))
	_, err = st.DB().ExecContext(ctx, `INSERT INTO statements (customer_id, period_start, period_end, status, issued_at) VALUES ($1, '2026-08-01', '2026-08-31', 'issued', now())`, old.ID)
	must(err)

	// It is deleted, and somebody else takes the name an hour later.
	must(s.SuspendOrganization(ctx, first))
	now = now.Add(2 * time.Hour)
	must(s.SyncOrganization(ctx, orgObject("acme", "uid-2", "tenant-2", now.Add(-time.Hour))))
	pc.ObservePod(testPod("acme", "web-0", "pod-2", now.Add(-30*time.Minute), "500m", "1Gi"))

	fresh, err := st.GetCustomerBySlug(ctx, "acme")
	must(err)
	if fresh.ID == old.ID {
		t.Fatalf("the new Organization continues the billing record of the earlier one (%s)", old.ID)
	}
	all, err := st.ListCustomers(ctx, store.OperatorScope)
	must(err)
	records := 0
	for _, c := range all {
		if c.Slug == "acme" || strings.HasPrefix(c.Slug, "acme-") {
			records++
		}
	}
	if records != 2 {
		t.Fatalf("%d records for the two Organizations, want 2: %+v", records, all)
	}
	if fresh.Status != "active" {
		t.Fatalf("the new Organization's record is %s", fresh.Status)
	}
	freshSrc := platformSource(fresh.ID)
	if n, err := st.UsageCount(ctx, freshSrc.ID); err != nil || n != 0 {
		t.Fatalf("the new record starts with %d usage rows (%v), want none", n, err)
	}
	if freshSrc.PriceBookID != nil && *freshSrc.PriceBookID == book.ID {
		t.Fatal("the new record carries the price agreed with the first owner")
	}
	if inv, err := st.ListStatements(ctx, store.OperatorScope, fresh.ID); err != nil || len(inv) != 0 {
		t.Fatalf("the new record starts with %d invoices (%v), want none", len(inv), err)
	}

	// Metering goes on: what the first Organization still ran is not billed
	// to the second, and nothing more lands on the first one's record.
	_, err = pc.EmitOrg(ctx, "acme")
	must(err)
	var early int
	must(st.DB().QueryRowContext(ctx, `SELECT count(*) FROM usage_records WHERE source_id = $1 AND (window_start < $2 OR resource_id LIKE '%pod-1%')`, freshSrc.ID, now.Add(-time.Hour)).Scan(&early))
	if early != 0 {
		t.Fatalf("%d usage rows from before the new Organization on its record", early)
	}
	if n, err := st.UsageCount(ctx, freshSrc.ID); err != nil || n == 0 {
		t.Fatalf("the new Organization's own usage is not metered (%d rows, %v)", n, err)
	}
	if n, err := st.UsageCount(ctx, oldSrc.ID); err != nil || n != usage {
		t.Fatalf("the closed record has %d usage rows (%v), want its own %d", n, err, usage)
	}
	if inv, err := st.ListStatements(ctx, store.OperatorScope, old.ID); err != nil || len(inv) != 1 {
		t.Fatalf("the closed record has %d invoices (%v), want its own one", len(inv), err)
	}
}
