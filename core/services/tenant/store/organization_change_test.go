package store

import (
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestNextClaim(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	fresh, old := now.Add(-writeLimit), now.Add(-claimLife)
	for name, c := range map[string]struct {
		claims []claim
		next   int64
		busy   bool
	}{
		"nobody writes":                   {nil, 8, false},
		"somebody writes":                 {[]claim{{N: 8, At: fresh}}, 0, true},
		"its owner ended":                 {[]claim{{N: 8, At: old}}, 9, false},
		"two owners ended":                {[]claim{{N: 9, At: old}, {N: 8, At: old}}, 10, false},
		"the one after an ended one runs": {[]claim{{N: 8, At: old}, {N: 9, At: fresh}}, 0, true},
	} {
		if next, busy := nextClaim(7, c.claims, now); next != c.next || busy != c.busy {
			t.Errorf("%s: next %d, busy %v, want %d, %v", name, next, busy, c.next, c.busy)
		}
	}
	// Nothing may still be written for a claim that is passed over.
	if claimLife <= 2*writeLimit {
		t.Errorf("a claim holds for %s, a write may take %s", claimLife, writeLimit)
	}
}

// The condition names the version that was read, and leaves the caller's as it is.
func TestFence(t *testing.T) {
	mine := make(bson.D, 0, 4)
	mine = append(mine, bson.E{Key: "_id", Value: "t-1"})
	first, third := fence(mine, 0), fence(mine, 3)
	if want := (bson.D{{Key: "_id", Value: "t-1"}, {Key: "version", Value: bson.D{{Key: "$exists", Value: false}}}}); !reflect.DeepEqual(first, want) {
		t.Errorf("never changed: %v, want %v", first, want)
	}
	if want := (bson.D{{Key: "_id", Value: "t-1"}, {Key: "version", Value: int64(3)}}); !reflect.DeepEqual(third, want) {
		t.Errorf("version 3: %v, want %v", third, want)
	}
}

// A change that has to read again raises the version of the same update once
// more, so the update it was given stays as it is.
func TestWithFieldLeavesTheUpdateAsItIs(t *testing.T) {
	update := bson.D{{Key: "$set", Value: bson.D{{Key: "status", Value: "deleted"}}}}
	want := bson.D{{Key: "$set", Value: bson.D{{Key: "status", Value: "deleted"}, {Key: "version", Value: 2}}}}
	withField(update, "$set", "version", 1)
	if got := withField(update, "$set", "version", 2); !reflect.DeepEqual(got, want) {
		t.Errorf("the second time %v, want %v", got, want)
	}
}
