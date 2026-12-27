package store

import (
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Only the owner's record that is still unpaid is replaced: a settlement that
// came first, or another owner, matches nothing.
func TestUnpaidFilter(t *testing.T) {
	got := unpaidFilter(&Tenant{ID: "t-1", OwnerID: "u-1", Status: "ignored"}, "pending_payment")
	want := bson.D{{Key: "_id", Value: "t-1"}, {Key: "owner_id", Value: "u-1"}, {Key: "status", Value: "pending_payment"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("filter = %v, want %v", got, want)
	}
}

func TestCommerceUpdate_PlanOfThePaidOrder(t *testing.T) {
	now := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	got := commerceUpdate(Commerce{PlanID: "s"}, now)
	want := bson.D{{Key: "$set", Value: bson.D{{Key: "updated_at", Value: now}, {Key: "plan_id", Value: "s"}}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("update = %v, want %v", got, want)
	}
	if (Commerce{PlanID: "s"}).IsZero() {
		t.Fatal("a changed plan alone must be written")
	}
}
