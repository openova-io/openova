package store

import (
	"reflect"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Only the owner's record that is still unpaid is replaced: a settlement that
// came first or another owner matches nothing. A workflow that gave up waiting
// proves no payment and does not stand in the way.
func TestUnpaidFilter(t *testing.T) {
	got := unpaidFilter(&Tenant{ID: "t-1", OwnerID: "u-1", Status: "ignored"}, "pending_payment")
	want := bson.D{{Key: "_id", Value: "t-1"}, {Key: "owner_id", Value: "u-1"}, {Key: "status", Value: "pending_payment"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("filter = %v, want %v", got, want)
	}
}
