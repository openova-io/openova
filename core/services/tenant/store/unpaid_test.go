package store

import (
	"reflect"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Only the owner's record that is still unpaid is replaced: a settlement that
// came first, another owner, or a paid order whose launch was given up matches
// nothing.
func TestUnpaidFilter(t *testing.T) {
	got := unpaidFilter(&Tenant{ID: "t-1", OwnerID: "u-1", Status: "ignored"}, "pending_payment")
	want := bson.D{{Key: "_id", Value: "t-1"}, {Key: "owner_id", Value: "u-1"}, {Key: "status", Value: "pending_payment"},
		{Key: "launch_given_up", Value: bson.D{{Key: "$ne", Value: true}}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("filter = %v, want %v", got, want)
	}
}
