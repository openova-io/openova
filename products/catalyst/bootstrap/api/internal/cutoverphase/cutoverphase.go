// Package cutoverphase decides the Sovereign's phase that the cutover status
// ConfigMap records: Independent once the cutover is complete
// (Bootstrapping → HandedOver → Independent). The phase is written in the
// same update that records cutoverComplete "true", so no reader sees one
// without the other, and a status written before the engine wrote the phase
// is given it once.
package cutoverphase

// Independent is the status ConfigMap's phase once the cutover is complete.
const Independent = "Independent"

// Complete returns a copy of fields with the two fields that record a
// finished cutover added: cutoverComplete "true" and the phase Independent.
func Complete(fields map[string]string) map[string]string {
	out := make(map[string]string, len(fields)+2)
	for k, v := range fields {
		out[k] = v
	}
	out["cutoverComplete"] = "true"
	out["phase"] = Independent
	return out
}

// Backfill gives the status of a cutover known to be complete the fields it
// lacks: a status without cutoverComplete "true" gets that and the phase
// Independent; a status that records the cutover complete but no phase gets
// the phase Independent; a status that has a phase is left as it is. The
// missing fields go out through patch, best effort as every status write of
// the engine (its error is not returned), and into status itself, so the
// caller's copy reads as the ConfigMap will. It reports whether a write was
// due.
func Backfill(status map[string]string, patch func(map[string]string) error) bool {
	var fields map[string]string
	switch {
	case status["cutoverComplete"] != "true":
		fields = Complete(nil)
	case status["phase"] == "":
		fields = map[string]string{"phase": Independent}
	default:
		return false
	}
	_ = patch(fields)
	if status != nil {
		for k, v := range fields {
			status[k] = v
		}
	}
	return true
}
