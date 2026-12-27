package store

// commerce_update_test.go — the update SetCommerce sends, pinned without a
// database: the #6971 scalars and add-ons as before, plus the overage fields
// (founder model 2026-10-10) and the $unset of the grow fields when the
// settled order is capped.

import (
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/events"
)

func TestCommerceUpdate(t *testing.T) {
	now := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	ceil := &events.GrowCeiling{VCPU: 8, MemoryGB: 16, DiskGB: 250, BandwidthMbps: 1000}
	for _, tc := range []struct {
		name string
		in   Commerce
		want bson.D
	}{
		{
			name: "package and add-ons, unchanged shape",
			in:   Commerce{PackageSKU: "plan.m", OrderID: "o1", Addons: []string{"addon.backup"}},
			want: bson.D{
				{Key: "$set", Value: bson.D{{Key: "updated_at", Value: now}, {Key: "package_sku", Value: "plan.m"}, {Key: "order_id", Value: "o1"}}},
				{Key: "$addToSet", Value: bson.D{{Key: "addons", Value: bson.D{{Key: "$each", Value: []string{"addon.backup"}}}}}},
			},
		},
		{
			name: "grow sets the three overage fields",
			in:   Commerce{OverageMode: "grow", GrowCeiling: ceil, SpendLimitMonth: "25.000"},
			want: bson.D{
				{Key: "$set", Value: bson.D{{Key: "updated_at", Value: now}, {Key: "overage_mode", Value: "grow"},
					{Key: "grow_ceiling", Value: *ceil}, {Key: "spend_limit_month", Value: "25.000"}}},
			},
		},
		{
			// M 4.490 + backup 1.500 = 5.990 collected at checkout.
			name: "the prepaid amount the checkout collected",
			in:   Commerce{PrepaidAmount: "5.990"},
			want: bson.D{
				{Key: "$set", Value: bson.D{{Key: "updated_at", Value: now}, {Key: "prepaid_amount", Value: "5.990"}}},
			},
		},
		{
			name: "capped clears the grow fields",
			in:   Commerce{OverageMode: "capped", ClearGrow: true},
			want: bson.D{
				{Key: "$set", Value: bson.D{{Key: "updated_at", Value: now}, {Key: "overage_mode", Value: "capped"}}},
				{Key: "$unset", Value: bson.D{{Key: "grow_ceiling", Value: ""}, {Key: "spend_limit_month", Value: ""}}},
			},
		},
		{
			name: "what was ordered replaces the wish of the create request",
			in: Commerce{PackageSKU: "plan.m", OrderID: "o1", PlanID: "m", OrderedAt: &now,
				Addons: []string{"addon.ignored"}, ReplaceApps: []string{"wordpress"}, ReplaceAddons: []string{}},
			want: bson.D{
				{Key: "$set", Value: bson.D{{Key: "updated_at", Value: now}, {Key: "package_sku", Value: "plan.m"}, {Key: "order_id", Value: "o1"},
					{Key: "plan_id", Value: "m"}, {Key: "ordered_at", Value: now},
					{Key: "apps", Value: []string{"wordpress"}}, {Key: "addons", Value: []string{}}}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := commerceUpdate(tc.in, now); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("update =\n %v\nwant\n %v", got, tc.want)
			}
			if tc.in.IsZero() {
				t.Errorf("IsZero = true for %+v", tc.in)
			}
		})
	}
	if !(Commerce{GrowCeiling: &events.GrowCeiling{}}).IsZero() {
		t.Error("a zero ceiling alone must be IsZero")
	}

	// The ceiling marshals with its bson keys.
	raw, err := bson.Marshal(bson.D{{Key: "grow_ceiling", Value: *ceil}})
	if err != nil {
		t.Fatal(err)
	}
	var back struct {
		GrowCeiling map[string]float64 `bson:"grow_ceiling"`
	}
	if err := bson.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if want := map[string]float64{"vcpu": 8, "memory_gb": 16, "disk_gb": 250, "bandwidth_mbps": 1000}; !reflect.DeepEqual(back.GrowCeiling, want) {
		t.Errorf("bson grow_ceiling = %v, want %v", back.GrowCeiling, want)
	}
}

// An order is applied once and never over a later one: the write asks for a
// record of a launched Organization with no order time or an earlier one.
func TestApplyOrderFilter_AnEarlierOrTheSameOrderDoesNotMatch(t *testing.T) {
	at := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	want := bson.D{
		{Key: "_id", Value: "org-1"},
		{Key: "status", Value: bson.D{{Key: "$nin", Value: bson.A{"pending_payment", "deleted"}}}},
		{Key: "$or", Value: bson.A{
			bson.D{{Key: "ordered_at", Value: bson.D{{Key: "$exists", Value: false}}}},
			bson.D{{Key: "ordered_at", Value: bson.D{{Key: "$lt", Value: at}}}},
		}},
	}
	if got := applyOrderFilter("org-1", at); !reflect.DeepEqual(got, want) {
		t.Errorf("filter =\n %v\nwant\n %v", got, want)
	}
	// A record that was never ordered has no such field, as the filter asks.
	raw, err := bson.Marshal(Tenant{ID: "org-1"})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := bson.Raw(raw).LookupErr("ordered_at"); err == nil {
		t.Errorf("a record without an order carries ordered_at = %v", v)
	}
}

// The plan is part of a profile update only when a sovereign-admin set it.
func TestProfileUpdate_ThePlanIsWrittenOnlyWhenItWasSet(t *testing.T) {
	now := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	base := bson.D{
		{Key: "updated_at", Value: now}, {Key: "name", Value: "Acme"}, {Key: "org_type", Value: "company"},
		{Key: "industry", Value: "retail"}, {Key: "custom_domains", Value: []string{}},
	}
	p := Profile{Name: "Acme", OrgType: "company", Industry: "retail"}
	if got, want := profileUpdate(p, now), (bson.D{{Key: "$set", Value: base}}); !reflect.DeepEqual(got, want) {
		t.Errorf("update =\n %v\nwant\n %v", got, want)
	}
	p.PlanID, p.PackageSKU = "m", "plan.m"
	withPlan := append(append(bson.D{}, base...), bson.E{Key: "plan_id", Value: "m"}, bson.E{Key: "package_sku", Value: "plan.m"})
	if got, want := profileUpdate(p, now), (bson.D{{Key: "$set", Value: withPlan}}); !reflect.DeepEqual(got, want) {
		t.Errorf("update with a plan =\n %v\nwant\n %v", got, want)
	}
}
