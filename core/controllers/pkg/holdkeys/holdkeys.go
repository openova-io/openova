// Package holdkeys names the keys of the cutover's status ConfigMap that record
// the hold before the parent lets go (ADR-0061). The cutover engine writes them,
// and the step parent-release judges them on its own before it releases: two
// programs of two Go modules that must read one record.
package holdkeys

const (
	// Started is the end of the step Pivot, from which the hold counts.
	Started = "releaseHold.startedAt"
	// Until is the end of the hold.
	Until = "releaseHold.until"
	// Hours is the number of hours the create asked for.
	Hours = "releaseHold.requestedHours"

	// Pivot is the last step that keeps the parent's access.
	Pivot = "ownership-pivot"
	// PivotEnded is where the engine records the end of the step Pivot.
	PivotEnded = "step." + Pivot + ".finishedAt"
)
