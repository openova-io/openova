package orderstatus

import (
	"encoding/json"
	"testing"
)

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

// Each mark of billing reaches the page under its own name.
func TestMarks(t *testing.T) {
	for billed, want := range map[string]string{
		`{"launch_waits":true}`:         `{"launchWaits":true,"deletedAfterLaunch":false,"payingBack":false}`,
		`{"deleted_after_launch":true}`: `{"launchWaits":false,"deletedAfterLaunch":true,"payingBack":false}`,
		`{"paying_back":true}`:          `{"launchWaits":false,"deletedAfterLaunch":false,"payingBack":true}`,
		`{"change_failure":"why"}`:      `{"launchWaits":false,"deletedAfterLaunch":false,"payingBack":false,"changeFailure":"why"}`,
	} {
		var b BilledMarks
		if err := json.Unmarshal([]byte(billed), &b); err != nil {
			t.Fatal(err)
		}
		if got, err := json.Marshal(Marks(b)); err != nil || string(got) != want {
			t.Errorf("%s: %s, %v; want %s", billed, got, err, want)
		}
	}
}
