package store

// commerce_update_test.go — the update LaunchTenant sends, pinned without a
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

func TestLaunchUpdate(t *testing.T) {
	now := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	ceil := &events.GrowCeiling{VCPU: 8, MemoryGB: 16, DiskGB: 250, BandwidthMbps: 1000}
	for _, tc := range []struct {
		name string
		in   Commerce
		want bson.D
	}{
		{
			name: "nothing of an order: only the launch",
			want: bson.D{
				{Key: "$set", Value: bson.D{{Key: "status", Value: "provisioning"}, {Key: "updated_at", Value: now}}},
				{Key: "$unset", Value: bson.D{{Key: "failure_reason", Value: ""}}},
			},
		},
		{
			name: "package and add-ons of an order without a cart",
			in:   Commerce{PlanID: "m", PackageSKU: "plan.m", OrderID: "o1", PrepaidAmount: "5.990", Addons: []string{"addon.backup"}},
			want: bson.D{
				{Key: "$set", Value: bson.D{{Key: "status", Value: "provisioning"}, {Key: "updated_at", Value: now},
					{Key: "plan_id", Value: "m"}, {Key: "package_sku", Value: "plan.m"}, {Key: "order_id", Value: "o1"},
					{Key: "prepaid_amount", Value: "5.990"}}},
				{Key: "$unset", Value: bson.D{{Key: "failure_reason", Value: ""}}},
				{Key: "$addToSet", Value: bson.D{{Key: "addons", Value: bson.D{{Key: "$each", Value: []string{"addon.backup"}}}}}},
			},
		},
		{
			name: "grow without a limit clears the limit of an earlier cart",
			in:   Commerce{OverageMode: "grow", GrowCeiling: ceil, ClearGrow: true},
			want: bson.D{
				{Key: "$set", Value: bson.D{{Key: "status", Value: "provisioning"}, {Key: "updated_at", Value: now},
					{Key: "overage_mode", Value: "grow"}, {Key: "grow_ceiling", Value: ceil}}},
				{Key: "$unset", Value: bson.D{{Key: "failure_reason", Value: ""}, {Key: "spend_limit_month", Value: ""}}},
			},
		},
		{
			// The paid order replaces the whole cart: nothing of a dearer cart
			// that was never paid stays on the record.
			name: "the cart of the paid order replaces the one of the record",
			in: Commerce{PlanID: "s", PackageSKU: "plan.s", OrderID: "o1", OverageMode: "capped", ClearGrow: true,
				Cart: &Cart{Apps: []string{"wordpress"}}},
			want: bson.D{
				{Key: "$set", Value: bson.D{{Key: "status", Value: "provisioning"}, {Key: "updated_at", Value: now},
					{Key: "plan_id", Value: "s"}, {Key: "package_sku", Value: "plan.s"}, {Key: "order_id", Value: "o1"},
					{Key: "overage_mode", Value: "capped"},
					{Key: "apps", Value: []string{"wordpress"}}, {Key: "addons", Value: []string{}}}},
				{Key: "$unset", Value: bson.D{{Key: "failure_reason", Value: ""}, {Key: "price_source", Value: ""},
					{Key: "grow_ceiling", Value: ""}, {Key: "spend_limit_month", Value: ""}, {Key: "prepaid_amount", Value: ""},
					{Key: "ordered_at", Value: ""}, {Key: "topology", Value: ""}, {Key: "app_configs.postgres.active_hot_standby", Value: ""}}},
			},
		},
		{
			// A launch again: the record keeps its applications, also one that
			// was added since, and takes everything that is paid for.
			name: "the cart of an order that is launched again",
			in:   Commerce{PlanID: "s", OrderID: "o1", Cart: &Cart{AddOns: []string{"addon.backup"}, Topology: "active-hot-standby"}},
			want: bson.D{
				{Key: "$set", Value: bson.D{{Key: "status", Value: "provisioning"}, {Key: "updated_at", Value: now},
					{Key: "plan_id", Value: "s"}, {Key: "order_id", Value: "o1"}, {Key: "addons", Value: []string{"addon.backup"}},
					{Key: "topology", Value: "active-hot-standby"}}},
				{Key: "$unset", Value: bson.D{{Key: "failure_reason", Value: ""}, {Key: "package_sku", Value: ""},
					{Key: "price_source", Value: ""}, {Key: "overage_mode", Value: ""}, {Key: "grow_ceiling", Value: ""},
					{Key: "spend_limit_month", Value: ""}, {Key: "prepaid_amount", Value: ""}, {Key: "ordered_at", Value: ""}}},
			},
		},
		{
			name: "a paid standby stays",
			in: Commerce{PlanID: "m", PackageSKU: "plan.m", PriceSource: "catalog", OrderID: "o1", OverageMode: "grow",
				GrowCeiling: ceil, SpendLimitMonth: "25.000", ClearGrow: true, PrepaidAmount: "5.990",
				Cart: &Cart{Apps: []string{"a"}, AddOns: []string{"addon.backup"}, Topology: "active-hot-standby"}},
			want: bson.D{
				{Key: "$set", Value: bson.D{{Key: "status", Value: "provisioning"}, {Key: "updated_at", Value: now},
					{Key: "plan_id", Value: "m"}, {Key: "package_sku", Value: "plan.m"}, {Key: "price_source", Value: "catalog"},
					{Key: "order_id", Value: "o1"}, {Key: "overage_mode", Value: "grow"}, {Key: "grow_ceiling", Value: ceil},
					{Key: "spend_limit_month", Value: "25.000"}, {Key: "prepaid_amount", Value: "5.990"},
					{Key: "apps", Value: []string{"a"}}, {Key: "addons", Value: []string{"addon.backup"}},
					{Key: "topology", Value: "active-hot-standby"}}},
				{Key: "$unset", Value: bson.D{{Key: "failure_reason", Value: ""}, {Key: "ordered_at", Value: ""}}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := launchUpdate(tc.in, "provisioning", now); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("update =\n %v\nwant\n %v", got, tc.want)
			}
		})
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

// A launch ends for the tenant that still waits for it, never for one that
// runs or was deleted meanwhile, and it keeps its reason.
func TestEndLaunchUpdate(t *testing.T) {
	now := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	if got, want := statusFilter("t-1", "provisioning"), (bson.D{{Key: "_id", Value: "t-1"}, {Key: "status", Value: "provisioning"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("filter = %v, want %v", got, want)
	}
	want := bson.D{{Key: "$set", Value: bson.D{{Key: "status", Value: "failed"}, {Key: "failure_reason", Value: "no room"}, {Key: "updated_at", Value: now}}}}
	if got := endLaunchUpdate("failed", "no room", now); !reflect.DeepEqual(got, want) {
		t.Errorf("update = %v, want %v", got, want)
	}
}

// The mark of a launch: a launch again writes it, only over an older one, and
// only the events of that launch end it.
func TestLaunchRun_FiltersAndUpdate(t *testing.T) {
	now := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	absent := bson.D{{Key: "$exists", Value: false}}
	id, failed := bson.E{Key: "_id", Value: "t-1"}, bson.E{Key: "status", Value: "failed"}
	is := LaunchStatuses{Unpaid: "pending_payment", Launched: "provisioning", Failed: "failed"}
	waits := bson.E{Key: "status", Value: bson.D{{Key: "$in", Value: bson.A{"provisioning", "pending_payment"}}}}
	for name, tc := range map[string]struct{ got, want bson.D }{
		"first launch": {launchFilter("t-1", "failed", ""), bson.D{id, failed}},
		"launch again": {launchFilter("t-1", "failed", "1760000000001"), bson.D{id, failed,
			{Key: "$or", Value: bson.A{
				bson.D{{Key: "launch_run", Value: absent}},
				bson.D{{Key: "launch_run", Value: bson.D{{Key: "$lt", Value: "1760000000001"}}}},
			}}}},
		"end of the first":      {endLaunchFilter("t-1", "failed", ""), bson.D{id, failed, {Key: "launch_run", Value: absent}}},
		"end of a later":        {endLaunchFilter("t-1", "failed", "17"), bson.D{id, failed, {Key: "launch_run", Value: "17"}}},
		"the first is given up": {giveUpFilter("t-1", "", is), bson.D{id, waits, {Key: "launch_run", Value: absent}}},
		"a later is given up":   {giveUpFilter("t-1", "17", is), bson.D{id, waits, {Key: "launch_run", Value: "17"}}},
		"update, first": {withLaunchRun(launchUpdate(Commerce{}, "provisioning", now), ""), bson.D{
			{Key: "$set", Value: bson.D{{Key: "status", Value: "provisioning"}, {Key: "updated_at", Value: now}}},
			{Key: "$unset", Value: bson.D{{Key: "failure_reason", Value: ""}, {Key: "launch_run", Value: ""}}}}},
		"update, again": {withLaunchRun(launchUpdate(Commerce{}, "provisioning", now), "17"), bson.D{
			{Key: "$set", Value: bson.D{{Key: "status", Value: "provisioning"}, {Key: "updated_at", Value: now}, {Key: "launch_run", Value: "17"}}},
			{Key: "$unset", Value: bson.D{{Key: "failure_reason", Value: ""}}}}},
		"it runs": {endLaunchUpdate("active", "", now), bson.D{
			{Key: "$set", Value: bson.D{{Key: "status", Value: "active"}, {Key: "updated_at", Value: now}}},
			{Key: "$unset", Value: bson.D{{Key: "failure_reason", Value: ""}}}}},
	} {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("%s:\n got %v\nwant %v", name, tc.got, tc.want)
		}
	}
}
