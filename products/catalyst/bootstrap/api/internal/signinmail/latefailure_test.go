package signinmail

import (
	"testing"
	"time"
)

// TestFailuresEndWithTheCode: a failure is told until its code would have
// expired, for its own request only, and is then forgotten.
func TestFailuresEndWithTheCode(t *testing.T) {
	now := time.Now()
	f := failures{until: map[string]time.Time{}, now: func() time.Time { return now }}
	f.add("one")
	if !f.has("one") {
		t.Error("the failure is not told")
	}
	if f.has("another") {
		t.Error("another request is said to have failed")
	}

	now = now.Add(CodeTTL)
	if f.has("one") {
		t.Error("the failure is still told after its code would have expired")
	}
	f.add("two")
	if _, kept := f.until["one"]; kept || len(f.until) != 1 {
		t.Errorf("%d failures remembered, want the new one only", len(f.until))
	}
}
