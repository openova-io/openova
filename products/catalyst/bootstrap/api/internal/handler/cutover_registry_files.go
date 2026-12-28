package handler

import (
	"context"
	"time"
)

// askForLocalRegistryFiles asks the nodes of the first region for the registry
// files of the local Harbor (#3671) once harbor-prewarm filled it; the step
// itself asks the other regions. The registry-pivot DaemonSet writes the file
// that registriesYamlActive names, and step registry-pivot proves it.
//
// skipped: the step was done in an earlier run. An engine that ended between
// the result of the step and this request left the first value, and nothing else
// would ask again. Any other value stays: "rollback" is the operator's own.
func (h *Handler) askForLocalRegistryFiles(ctx context.Context, deps *cutoverDeps, bus *cutoverBroadcaster, step string, skipped bool) {
	if step != cutoverStepHarborPrewarm {
		return
	}
	if skipped {
		status, err := readCutoverStatus(ctx, deps)
		if err != nil {
			h.log.Warn("cutover: cannot read registriesYamlActive after a skipped harbor-prewarm", "err", err)
			return
		}
		if active := status["registriesYamlActive"]; active != "" && active != "v1" {
			return
		}
	}
	if err := patchCutoverStatus(ctx, deps, map[string]string{"registriesYamlActive": "v2"}); err != nil {
		h.log.Warn("cutover: failed to flip registriesYamlActive=v2 after harbor-prewarm", "err", err)
		return
	}
	h.publishCutoverEvent(bus, cutoverEvent{
		Time:    time.Now().UTC().Format(time.RFC3339),
		Phase:   cutoverPhaseStepFinished,
		Level:   "info",
		Step:    step,
		Message: "registriesYamlActive flipped to v2 — registry-pivot DaemonSet will write node containerd to local Harbor",
	})
}
