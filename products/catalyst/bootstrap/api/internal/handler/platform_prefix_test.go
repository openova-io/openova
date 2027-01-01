package handler

import "testing"

// The name must no longer carry the Spine portfolio prefix (#6849).
func TestPlatformApplicationNameDropsTheSpinePrefix(t *testing.T) {
	got := platformApplicationName("gitea")
	if got != "platform-gitea" {
		t.Fatalf("name = %q, want platform-gitea", got)
	}
	if len(got) >= 6 && got[:6] == "spine-" {
		t.Fatal("still using the Spine portfolio name for a platform component")
	}
}
