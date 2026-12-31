package cutoverready

import (
	"context"
	"testing"
)

// A flip that was started may be in Git although its step has no result: the
// engine came back (empty row, the mark stays) or a wait ran out (failed row).
// Such a run is not held on a second region that still rolls.
func TestABegunFlipIsNotHeld(t *testing.T) {
	for name, tc := range map[string]struct {
		status map[string]string
		held   bool
	}{
		"the engine came back":   {status: map[string]string{"step.upstream-flip.result": "", "step.upstream-flip.beganAt": "2026-12-28T05:00:00Z"}},
		"the wait ran out":       {status: map[string]string{"step.upstream-flip.result": "failed"}},
		"the flip never started": {status: map[string]string{"step.upstream-flip.result": ""}, held: true},
	} {
		tc.status["registriesYamlActive"], tc.status["step.registry-pivot.result"] = "v2", "success"
		p := pair{follower: same(helmRelease("flux-system", "bp-a", "False")), status: tc.status}
		if n, err := p.check(t, context.Background()); (err != nil) != tc.held {
			t.Errorf("%s: after %d waits: %v, want held=%v", name, n, err, tc.held)
		}
	}
}
