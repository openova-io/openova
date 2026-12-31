package store

import (
	"reflect"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// An Organization in any state but deleted still has an owner, so a suspended
// or a failed one also holds back the erasure of that person (BSS-623).
func TestOwnedOrganizationsFilter_CountsEveryStateButDeleted(t *testing.T) {
	want := bson.D{{Key: "owner_id", Value: "u1"}, {Key: "status", Value: bson.D{{Key: "$ne", Value: "deleted"}}}}
	if got := ownedOrganizationsFilter("u1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("filter = %v, want %v", got, want)
	}
}
