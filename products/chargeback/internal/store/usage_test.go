package store

import (
	"strconv"
	"testing"
	"time"
)

// A batch is ONE statement, and ON CONFLICT DO UPDATE refuses to touch a row
// twice in one command — so a call naming the same (source, resource, sku,
// window_start) twice has to collapse to one record before it is sent. The
// rule is LAST wins, because that is what the loop of single-row upserts it
// replaced did: each exec overwrote the one before.
func TestDedupeUsageKeepsTheLastRecordPerKey(t *testing.T) {
	at := time.Date(2026, 9, 1, 3, 0, 0, 0, time.UTC)
	recs := []UsageRecord{
		{SourceID: "s1", ResourceID: "r1", SKU: "ecs.x", WindowStart: at, Quantity: "1.000000"},
		// A class of charge named is the key of a class left empty.
		{SourceID: "s1", ResourceID: "r1", SKU: "ecs.x", WindowStart: at, Quantity: "7.000000", ChargeClass: ChargeClassCharge},
		{SourceID: "s1", ResourceID: "r2", SKU: "ecs.x", WindowStart: at, Quantity: "2.000000"},
		// The same key as the first, corrected: this is the one that counts.
		{SourceID: "s1", ResourceID: "r1", SKU: "ecs.x", WindowStart: at, Quantity: "9.000000"},
		// A different hour of the same resource is a different record.
		{SourceID: "s1", ResourceID: "r1", SKU: "ecs.x", WindowStart: at.Add(time.Hour), Quantity: "3.000000"},
		// A different source with an identical resource id is not a collision.
		{SourceID: "s2", ResourceID: "r1", SKU: "ecs.x", WindowStart: at, Quantity: "4.000000"},
		// A correction, and a charge of a later bill, of the first key are
		// records of their own beside it.
		{SourceID: "s1", ResourceID: "r1", SKU: "ecs.x", WindowStart: at, Quantity: "-1.000000", ChargeClass: ChargeClassCorrection, BillingPeriod: "2026-10-01T00:00:00Z"},
		{SourceID: "s1", ResourceID: "r1", SKU: "ecs.x", WindowStart: at, Quantity: "5.000000", BillingPeriod: "2026-10-01T00:00:00Z"},
	}
	got := dedupeUsage(recs)
	if len(got) != 6 {
		t.Fatalf("dedupe gave %d records: %+v", len(got), got)
	}
	// The records come back sorted by key (source, resource, SKU, window
	// start, billing period, class), each key's winner in its place, and a
	// class left empty is written as a charge.
	want := []Decimal{"9.000000", "5.000000", "-1.000000", "3.000000", "2.000000", "4.000000"}
	for i, q := range want {
		if got[i].Quantity != q {
			t.Fatalf("record %d = %s, want %s (%+v)", i, got[i].Quantity, q, got)
		}
	}
	if got[0].ChargeClass != ChargeClassCharge || got[1].ChargeClass != ChargeClassCharge || got[2].ChargeClass != ChargeClassCorrection {
		t.Fatalf("the classes are %q, %q, %q; want charge, charge, correction", got[0].ChargeClass, got[1].ChargeClass, got[2].ChargeClass)
	}
	// The same instant in a different location is the same window.
	east := time.FixedZone("EAST", 4*3600)
	same := dedupeUsage([]UsageRecord{
		{SourceID: "s1", ResourceID: "r1", SKU: "ecs.x", WindowStart: at, Quantity: "1.000000"},
		{SourceID: "s1", ResourceID: "r1", SKU: "ecs.x", WindowStart: at.In(east), Quantity: "5.000000"},
	})
	if len(same) != 1 || same[0].Quantity != "5.000000" {
		t.Fatalf("the same instant in two zones is one record: %+v", same)
	}
	if len(dedupeUsage(nil)) != 0 {
		t.Fatal("dedupe of nothing is nothing")
	}
}

// Two writers that hold the same keys in opposite orders must lock the rows
// in ONE order, or each waits for a row the other holds: dedupeUsage sorts
// by key, so the order the caller gave never reaches the database. The
// values written do not depend on it: the last record of a key still wins.
func TestDedupeUsageSortsByKey(t *testing.T) {
	at := time.Date(2026, 9, 1, 3, 0, 0, 0, time.UTC)
	east := time.FixedZone("EAST", 4*3600)
	var keys []UsageRecord
	for _, src := range []string{"s1", "s2"} {
		for _, res := range []string{"r1", "r10", "r2"} { // byte order
			for _, sku := range []string{"a", "b"} {
				for h := range 2 {
					keys = append(keys, UsageRecord{SourceID: src, ResourceID: res, SKU: sku, WindowStart: at.Add(time.Duration(h) * time.Hour)})
				}
			}
		}
	}
	// keys is in key order; the reversed copy, with each record's window
	// start written in another zone, must come back in the same order.
	reversed := make([]UsageRecord, len(keys))
	for i, r := range keys {
		r.WindowStart = r.WindowStart.In(east)
		r.Quantity = Decimal(strconv.Itoa(i))
		reversed[len(keys)-1-i] = r
	}
	got := dedupeUsage(reversed)
	if len(got) != len(keys) {
		t.Fatalf("dedupe of %d distinct keys gave %d records", len(keys), len(got))
	}
	for i, r := range got {
		k := keys[i]
		if r.SourceID != k.SourceID || r.ResourceID != k.ResourceID || r.SKU != k.SKU || !r.WindowStart.Equal(k.WindowStart) || r.Quantity != Decimal(strconv.Itoa(i)) {
			t.Fatalf("record %d is %+v; want the key %s/%s/%s/%s with the quantity %d", i, r, k.SourceID, k.ResourceID, k.SKU, k.WindowStart, i)
		}
	}
}
