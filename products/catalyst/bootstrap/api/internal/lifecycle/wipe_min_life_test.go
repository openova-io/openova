package lifecycle

import (
	"testing"
	"time"
)

// ── WipeTooEarly pure-function tests ────────────────────────────

// TestWipeTooEarly_StillConvergingTooYoung — the headline case.
// status=phase1-watching, age below threshold, no force → REFUSE.
func TestWipeTooEarly_StillConvergingTooYoung(t *testing.T) {
	now := time.Now()
	startedAt := now.Add(-25 * time.Minute) // age = 25m
	threshold := 30 * time.Minute

	if !WipeTooEarly("phase1-watching", startedAt, now, threshold, false) {
		t.Errorf("status=phase1-watching age=25m threshold=30m force=false → expected REFUSE, got allow")
	}
}

// TestWipeTooEarly_StillConvergingOldEnoughAccept — the watcher
// has had time to converge or fail; refusing further wipes is no
// longer the right behaviour. Age ≥ threshold → ALLOW.
func TestWipeTooEarly_StillConvergingOldEnoughAccept(t *testing.T) {
	now := time.Now()
	startedAt := now.Add(-31 * time.Minute) // age = 31m
	threshold := 30 * time.Minute

	if WipeTooEarly("phase1-watching", startedAt, now, threshold, false) {
		t.Errorf("status=phase1-watching age=31m threshold=30m → expected ALLOW (past min-life), got refuse")
	}
}

// TestWipeTooEarly_FinishedAccept — status=ready (terminal). The
// guard MUST allow wipe of a finished deployment regardless of age.
func TestWipeTooEarly_FinishedAccept(t *testing.T) {
	now := time.Now()
	startedAt := now.Add(-1 * time.Minute) // very young
	threshold := 30 * time.Minute

	if WipeTooEarly("ready", startedAt, now, threshold, false) {
		t.Errorf("status=ready → expected ALLOW (terminal), got refuse")
	}
}

// TestWipeTooEarly_FailedAccept — status=failed. Wipe is the
// canonical recovery path for a failed deployment; refusing it would
// strand the operator.
func TestWipeTooEarly_FailedAccept(t *testing.T) {
	now := time.Now()
	startedAt := now.Add(-2 * time.Minute) // very young
	threshold := 30 * time.Minute

	if WipeTooEarly("failed", startedAt, now, threshold, false) {
		t.Errorf("status=failed → expected ALLOW (terminal), got refuse")
	}
}

// TestWipeTooEarly_ForceFlagAlwaysAccepts — the explicit operator
// override. Even when the deployment is still converging and young,
// ?force=true must let the wipe proceed.
func TestWipeTooEarly_ForceFlagAlwaysAccepts(t *testing.T) {
	now := time.Now()
	startedAt := now.Add(-5 * time.Minute) // young
	threshold := 30 * time.Minute

	if WipeTooEarly("phase1-watching", startedAt, now, threshold, true) {
		t.Errorf("status=phase1-watching age=5m force=true → expected ALLOW (force override), got refuse")
	}
}

// TestWipeTooEarly_NonConvergingStatusAccept — table-driven check
// that every non-`phase1-watching` status falls through to allow,
// even while age < threshold. The guard ONLY protects mid-converge
// deployments; everything else (pending, provisioning, tofu-applying,
// flux-bootstrapping, wiping, wiped) is a state where the operator's
// wipe intent is not in question.
func TestWipeTooEarly_NonConvergingStatusAccept(t *testing.T) {
	now := time.Now()
	startedAt := now.Add(-5 * time.Minute) // young
	threshold := 30 * time.Minute

	statuses := []string{
		"pending",
		"provisioning",
		"tofu-applying",
		"flux-bootstrapping",
		"ready",
		"failed",
		"wiping",
		"wiped",
		"adopted",
	}
	for _, s := range statuses {
		if WipeTooEarly(s, startedAt, now, threshold, false) {
			t.Errorf("status=%q young → expected ALLOW (only phase1-watching is protected), got refuse", s)
		}
	}
}

// TestWipeTooEarly_ZeroStartedAtAccept — legacy records persisted
// before StartedAt was stamped lack the anchor needed to compute age.
// In that shape the guard CANNOT enforce a threshold and falls
// through to allow — the operator's intent is clearer than the
// guard's heuristic.
func TestWipeTooEarly_ZeroStartedAtAccept(t *testing.T) {
	now := time.Now()
	threshold := 30 * time.Minute

	if WipeTooEarly("phase1-watching", time.Time{}, now, threshold, false) {
		t.Errorf("status=phase1-watching startedAt=zero → expected ALLOW (no anchor), got refuse")
	}
}

// TestWipeTooEarly_ExactlyAtThresholdAccept — boundary. Age ==
// threshold means "the protected window has just ended"; the wipe
// must proceed.
func TestWipeTooEarly_ExactlyAtThresholdAccept(t *testing.T) {
	now := time.Now()
	threshold := 30 * time.Minute
	startedAt := now.Add(-threshold) // age = threshold exactly

	if WipeTooEarly("phase1-watching", startedAt, now, threshold, false) {
		t.Errorf("status=phase1-watching age==threshold → expected ALLOW (boundary), got refuse")
	}
}

// ── WipeMinLife helper tests ───────────────────────

func TestWipeMinLife_DefaultOnEmpty(t *testing.T) {
	if got := WipeMinLife(""); got != DefaultWipeMinLife {
		t.Errorf("empty input → expected %v, got %v", DefaultWipeMinLife, got)
	}
}

func TestWipeMinLife_DefaultOnGarbage(t *testing.T) {
	if got := WipeMinLife("not-a-duration"); got != DefaultWipeMinLife {
		t.Errorf("garbage input → expected default %v, got %v", DefaultWipeMinLife, got)
	}
}

func TestWipeMinLife_DefaultOnNonPositive(t *testing.T) {
	for _, raw := range []string{"0s", "-5m", "0"} {
		if got := WipeMinLife(raw); got != DefaultWipeMinLife {
			t.Errorf("input %q → expected default %v, got %v", raw, DefaultWipeMinLife, got)
		}
	}
}

func TestWipeMinLife_ParsesValidDuration(t *testing.T) {
	if got := WipeMinLife("45m"); got != 45*time.Minute {
		t.Errorf("45m → expected %v, got %v", 45*time.Minute, got)
	}
	if got := WipeMinLife("1h"); got != 1*time.Hour {
		t.Errorf("1h → expected %v, got %v", 1*time.Hour, got)
	}
}
