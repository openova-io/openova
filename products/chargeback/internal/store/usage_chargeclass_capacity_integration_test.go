package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/capacity"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// The capacity readers (the overview's sums per class and the list of what
// runs on a pool) sum the metered lines of a cloud source by resource and join
// the class override on the resource id. A correction and a late charge of an
// overridden resource carry the resource's own id, so they count at the
// override's class together with the charge: vm-1 is overridden to spot and
// carries, in its last metered hour, a charge of 10, a correction of -2 and a
// charge of 4 that October's bill brought late: spot 12, guaranteed 0, and one
// running resource of 12 units.
func TestIntegrationCorrectionsAndLateChargesReachTheCapacityReaders(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 9, 10, 30, 0, 0, time.UTC)
	at := time.Date(2026, 9, 9, 9, 0, 0, 0, time.UTC)
	cust, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: "a@acme.example", StartDate: "2026-08-01"})
	if err != nil {
		t.Fatal(err)
	}
	src, _, err := st.UpsertSource(ctx, cust.ID, store.SourceKindHuaweiProject, "me-east-215", "proj-acme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertInventory(ctx, src.ID, []store.InventoryUpsert{{ResourceID: "vm-1", Kind: "ecs", Name: "host-vm-1", SeenAt: now.Add(-72 * time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	const bill = "2026-10-01T00:00:00Z"
	line := func(qty, class, period string) store.UsageRecord {
		return store.UsageRecord{CustomerID: cust.ID, SourceID: src.ID, ResourceID: "vm-1", ResourceKind: "ecs", SKU: "vm.one",
			Quantity: store.Decimal(qty), Unit: "instance-hour", WindowStart: at, WindowEnd: at.Add(time.Hour), Region: src.Region,
			Labels: json.RawMessage(`{"name":"vm-1"}`), ChargeClass: class, BillingPeriod: period}
	}
	if n, err := st.UpsertUsage(ctx, []store.UsageRecord{
		line("10.000000", store.ChargeClassCharge, ""),
		line("-2.000000", store.ChargeClassCorrection, bill),
		line("4.000000", store.ChargeClassCharge, bill),
	}); err != nil || n != 3 {
		t.Fatalf("writing the charge, its correction and its late charge: %d lines, %v", n, err)
	}
	if _, err := st.PutCapacityShape(ctx, "vm.one", map[string]store.Decimal{capacity.ResourceVCPU: "1"}); err != nil {
		t.Fatal(err)
	}
	region, err := st.CreateCapacityRegion(ctx, "me-east-215", "Muscat", "")
	if err != nil {
		t.Fatal(err)
	}
	zone, err := st.CreateCapacityZone(ctx, region.ID, "me-east-215a", "AZ 1", true)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := st.CreateCapacityPool(ctx, zone.ID, store.CapacityPoolInput{
		Name: "k8s-a", Machines: "1", Classes: allClasses,
		Resources: []store.CapacityPoolResource{{Resource: capacity.ResourceVCPU, PerMachine: "100", OvercommitRatio: "2.5", GuaranteedFloor: "60"}},
	}, "ops@nc.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, class := range []string{capacity.ClassGuaranteed, capacity.ClassSpot} {
		if _, err := st.PutCapacityPlacement(ctx, pool.ID, "vm.one", class, "ops@nc.example"); err != nil {
			t.Fatalf("place vm.one as %s: %v", class, err)
		}
	}
	if _, err := st.SetCapacityResourceClass(ctx, src.ID, "vm-1", capacity.ClassSpot, "ops@nc.example"); err != nil {
		t.Fatal(err)
	}

	t.Run("capacity overview", func(t *testing.T) {
		ov, err := st.CapacityOverview(ctx, now, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		cpu := resOf(t, poolOf(t, zoneOf(t, ov, "me-east-215", "me-east-215a"), "k8s-a"), capacity.ResourceVCPU)
		if !ccIs12(cpu.Spot) || !ccIsZero(cpu.Guaranteed) || !ccIsZero(cpu.Burstable) {
			t.Fatalf("vCPU by class: spot %s, guaranteed %s, burstable %s; all 12 of vm-1 are spot", cpu.Spot, cpu.Guaranteed, cpu.Burstable)
		}
	})
	t.Run("running resources of a pool", func(t *testing.T) {
		run, err := st.CapacityPoolResources(ctx, pool.ID, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(run.Resources) != 1 {
			t.Fatalf("running = %+v; one resource, vm-1", run.Resources)
		}
		r := run.Resources[0]
		if r.ResourceID != "vm-1" || r.Class != capacity.ClassSpot || r.ClassSource != capacity.ClassFromOverride || !ccIs12(r.Units) {
			t.Fatalf("running = %+v; vm-1 at spot by its override, 12 units", r)
		}
	})
}
