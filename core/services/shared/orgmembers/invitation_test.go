package orgmembers

import (
	"testing"
	"time"
)

func TestAnInvitationEndsAfterItsLastDay(t *testing.T) {
	// The evening in the west is the next day in UTC.
	made := time.Date(2027, 1, 2, 23, 30, 0, 0, time.FixedZone("west", -5*3600))
	last := LastDay(made)
	if last != "2027-01-17" {
		t.Fatalf("the last day is %q, want 2027-01-17", last)
	}
	for _, c := range []struct {
		name, last string
		now        time.Time
		want       bool
	}{
		{"on the day it was made", last, made, false},
		{"in the last second of the last day", last, time.Date(2027, 1, 17, 23, 59, 59, 0, time.UTC), false},
		{"one second later", last, time.Date(2027, 1, 18, 0, 0, 0, 0, time.UTC), true},
		{"one day after", last, time.Date(2027, 1, 18, 12, 0, 0, 0, time.UTC), true},
		{"a person who is in", "", time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC), false},
		{"a last day nobody can read", "soon", made, true},
		{"a blank", " ", made, true},
	} {
		if got := Ended(c.last, c.now); got != c.want {
			t.Errorf("%s: ended = %v, want %v", c.name, got, c.want)
		}
	}
}
