package lifecycle

import (
	"strings"
	"time"
)

// WipeMinLifeEnv — issue #914. Env var override for the
// minimum-age threshold below which an externally-triggered wipe is
// REFUSED when the deployment is still in `phase1-watching`. Operator
// override is the `?force=true` query param on the wipe URL.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #4, every threshold is a runtime
// knob. The default (DefaultWipeMinLife, 30m) is sized
// against the Phase-1 watcher's DefaultWatchTimeout (60m) so a
// converging Sovereign gets at least half the watch budget before any
// external wipe can destroy it.
const WipeMinLifeEnv = "CATALYST_WIPE_MIN_LIFE_PROTECTION"

// DefaultWipeMinLife — production default for the
// minimum-life guard. Issue #914.
//
// 30 minutes covers the worst-observed bp-catalyst-platform install
// window (15m install timer × multiple retries) plus headroom for the
// 4-component install cascade (keycloak/openbao/powerdns/crossplane all
// in their 15m windows simultaneously, which is what one run
// showed). Below this age a still-converging deployment must be
// protected from accidental external wipes — operator can override via
// `?force=true` when they really mean it.
const DefaultWipeMinLife = 30 * time.Minute

// WipeMinLife — small parse helper. Returns
// DefaultWipeMinLife for empty / unparseable / non-positive
// input.
func WipeMinLife(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultWipeMinLife
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return DefaultWipeMinLife
	}
	return d
}

// WipeTooEarly — pure decision function for issue #914's
// minimum-life guard. Returns true when the wipe MUST be refused with
// 409 because the deployment is still mid-converge.
//
// The four-input contract is intentional so tests can exercise each
// branch deterministically without standing up a Handler:
//
//   - status            — current dep.Status snapshot
//   - startedAt         — dep.StartedAt snapshot (zero = unknown)
//   - now               — wall-clock at decision time
//   - threshold         — minimum-life protection threshold
//   - force             — operator override flag (?force=true)
//
// Refuse iff status is `phase1-watching` AND startedAt is non-zero AND
// (now - startedAt) < threshold AND force is false. Every other shape
// falls through to allow the wipe — including a finished deployment, a
// failed deployment, a missing startedAt (legacy record from before the
// field was stamped — can't enforce a threshold we have no anchor for),
// or an explicit force override.
func WipeTooEarly(status string, startedAt, now time.Time, threshold time.Duration, force bool) bool {
	if force {
		return false
	}
	if status != "phase1-watching" {
		return false
	}
	if startedAt.IsZero() {
		// Legacy record — without an anchor we can't compute age.
		// Allow the wipe; the operator's intent is clearer than the
		// guard's heuristic.
		return false
	}
	age := now.Sub(startedAt)
	return age < threshold
}
