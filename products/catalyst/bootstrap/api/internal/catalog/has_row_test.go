package catalog

import "testing"

// TestHasRow holds the rule of the Sovereign's application list: only a
// listed Blueprint is offered, an unlisted one is shown while it runs on its
// own, a private or unknown one never.
func TestHasRow(t *testing.T) {
	for _, c := range []struct {
		visibility    Visibility
		runs, adopted bool
		want          bool
	}{
		{VisibilityListed, false, false, true},
		{VisibilityListed, true, true, true},
		{VisibilityUnlisted, true, false, true},
		{VisibilityUnlisted, false, false, false},
		{VisibilityUnlisted, true, true, false},
		{VisibilityPrivate, true, false, false},
		{Visibility(""), true, false, false},
	} {
		if got := (Blueprint{Visibility: c.visibility}).HasRow(c.runs, c.adopted); got != c.want {
			t.Errorf("%q runs=%v adopted=%v: HasRow = %v, want %v", c.visibility, c.runs, c.adopted, got, c.want)
		}
	}
}
