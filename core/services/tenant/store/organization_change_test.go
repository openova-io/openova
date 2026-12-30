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
	// What a claim says about its own time comes from another machine's clock.
	ahead := now.Add(10 * time.Minute)
	for name, c := range map[string]struct {
		claims []claim
		seen   []time.Time
		next   int64
		busy   bool
	}{
		"nobody writes":                   {nil, nil, 8, false},
		"somebody writes":                 {[]claim{{N: 8, At: old}}, []time.Time{fresh}, 0, true},
		"its owner ended":                 {[]claim{{N: 8, At: ahead}}, []time.Time{old}, 9, false},
		"two owners ended":                {[]claim{{N: 9}, {N: 8}}, []time.Time{old, old}, 10, false},
		"the one after an ended one runs": {[]claim{{N: 8}, {N: 9}}, []time.Time{old, fresh}, 0, true},
	} {
		if next, busy := nextClaim(7, c.claims, c.seen, now); next != c.next || busy != c.busy {
			t.Errorf("%s: next %d, busy %v, want %d, %v", name, next, busy, c.next, c.busy)
		}
	}
	// Nothing may still be written for a claim that is passed over.
	if claimLife <= 2*writeLimit {
		t.Errorf("a claim holds for %s, a write may take %s", claimLife, writeLimit)
	}
}

// A claim is timed from the moment this process saw it first, for as long as it
// is listed.
func TestSeenClaims(t *testing.T) {
	var s seenClaims
	first := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	c := claim{ID: "t-1|8", N: 8, At: first.Add(-time.Hour)}
	again := claim{ID: c.ID, N: 8, At: c.At.Add(time.Second)}
	for _, step := range []struct {
		name   string
		claims []claim
		after  time.Duration
		want   []time.Duration
	}{
		{"seen first", []claim{c}, 0, []time.Duration{0}},
		{"still listed", []claim{c}, time.Second, []time.Duration{0}},
		{"its number was claimed again", []claim{again}, 2 * time.Second, []time.Duration{2 * time.Second}},
		{"none is listed", nil, 3 * time.Second, nil},
		{"and it is a new one", []claim{again}, 4 * time.Second, []time.Duration{4 * time.Second}},
	} {
		got := s.note("t-1", step.claims, first.Add(step.after))
		if len(got) != len(step.want) {
			t.Fatalf("%s: %v, want %v", step.name, got, step.want)
		}
		for i := range got {
			if got[i].Sub(first) != step.want[i] {
				t.Errorf("%s: seen after %s, want %s", step.name, got[i].Sub(first), step.want[i])
			}
		}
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
