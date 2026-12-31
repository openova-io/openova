package orderstatus

import "testing"

func TestShown(t *testing.T) {
	for status, want := range map[string]string{
		"paid":      "completed",
		"completed": "completed",
		"error":     "failed",
		PaidBack:    "cancelled",
		"open":      "pending",
		"":          "pending",
		"new-word":  "pending",
	} {
		if got := Shown(status); got != want {
			t.Errorf("Shown(%q) = %q, want %q", status, got, want)
		}
	}
}
