package handler

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/preflight"
)

// checkResourcePreflight is the Handler-level entry point called from
// CreateDeployment. It resolves the in-cluster core client via the same
// sovereignDeps seam the other local-cluster endpoints use (production:
// rest.InClusterConfig; tests: injected fake), evaluates the gate, and
// returns a non-nil error carrying the operator-facing reason when the
// create must be REFUSED. A nil error means "proceed".
//
// Fail-open contract: if the deps client cannot be built (CI / local dev
// outside a cluster) the gate allows the create — exactly the existing
// behaviour for every other path that builds sovereignDeps.
func (h *Handler) checkResourcePreflight(ctx context.Context) error {
	// Allow an operator to disable the gate entirely
	// (CATALYST_PREFLIGHT_DISABLE=1) as a break-glass — e.g. when the
	// node-stats read itself is the thing wedged.
	if strings.TrimSpace(os.Getenv("CATALYST_PREFLIGHT_DISABLE")) == "1" {
		return nil
	}
	deps, err := h.sovereignDepsFor()
	if err != nil || deps == nil || deps.core == nil {
		// In-cluster client unavailable — fail open (CI / dev / tests
		// that don't wire sovereignDepsFactory).
		return nil
	}
	res := preflight.Evaluate(ctx, deps.core, preflight.HighWaterPct())
	if !res.OK {
		return fmt.Errorf("%s", res.Reason)
	}
	return nil
}
