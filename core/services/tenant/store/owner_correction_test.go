package store

import (
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestCorrectOwnerUpdate(t *testing.T) {
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	const address = "owner@acme.example"

	unpaid := bson.D{{Key: "$set", Value: bson.D{{Key: "owner_email", Value: address}, {Key: "updated_at", Value: now}}}}
	if got := correctOwnerUpdate(&Tenant{AnnounceClaim: 4}, address, "provisioning", "", Commerce{}, now); !reflect.DeepEqual(got, unpaid) {
		t.Errorf("an order before its payment: %v, want only the address: %v", got, unpaid)
	}

	set := map[string]any{}
	for _, op := range correctOwnerUpdate(&Tenant{AnnounceClaim: 4}, address, "provisioning", "1760000000001", Commerce{OrderID: "o-1"}, now) {
		if op.Key != "$set" {
			continue
		}
		for _, field := range op.Value.(bson.D) {
			set[field.Key] = field.Value
		}
	}
	want := map[string]any{
		"owner_email": address, "status": "provisioning", "launch_run": "1760000000001", "order_id": "o-1",
		"announce_by": now.Add(AnnounceLimit), "announce_claim": int64(5), "updated_at": now,
		"launch_request": int64(2), // what the launch before still reports is older
	}
	if !reflect.DeepEqual(set, want) {
		t.Errorf("a launched order: %v, want a launch again with the address: %v", set, want)
	}
}
