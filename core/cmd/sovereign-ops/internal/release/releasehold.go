package release

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/holdkeys"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// The hold before the parent lets go (ADR-0061). The cutover engine records it
// in the status ConfigMap before it starts this step; the hours asked for at the
// create stand in the Sovereign's variables.
const (
	longestHold = 24 * time.Hour
	clockSlack  = 5 * time.Minute // how far ahead of this clock another machine's may have written a start
)

// holdIsOver refuses the step while the hold stands, whoever started its Job:
// what the step ends does not come back. It writes nothing. Where hours were
// asked for, or a hold was recorded, a record that is absent or cannot be read
// is a refusal too. The times are read as the engine reads them
// (cutoverreconcile.HoldOf in catalyst-api), so that a release the engine starts
// is never refused here for longer than two clocks differ.
func holdIsOver(ctx context.Context, c cluster, status map[string]string, now time.Time) error {
	vals, err := c.configMap(ctx, "flux-system", "sovereign-variables")
	if err != nil {
		return fmt.Errorf("the hours before the parent lets go cannot be read, so nothing is released: %w", err)
	}
	if vals == nil {
		return errors.New("the ConfigMap flux-system/sovereign-variables does not exist, so the hours before the parent lets go cannot be read and nothing is released")
	}
	asked := strings.TrimSpace(vals[upstream.ParentReleaseAfterHoursKey])
	recorded := status[holdkeys.Started] != "" || status[holdkeys.Until] != ""
	if n, err := strconv.Atoi(asked); !recorded && (asked == "" || (err == nil && n == 0)) {
		return nil
	}
	if !recorded {
		return fmt.Errorf("%s is %q and the status of the cutover records no hold: the engine records one before it starts this step, so nothing is released", upstream.ParentReleaseAfterHoursKey, asked)
	}
	until, err := holdEnd(status, now)
	if err != nil {
		return err
	}
	if now.Before(until) {
		return ops.Transient(fmt.Errorf("the hold before the parent lets go stands until %s: nothing is released before", until.UTC().Format(time.RFC3339)))
	}
	return nil
}

// holdEnd is the end of the recorded hold, at most longestHold after its start.
// No record has its end further from its start than that: where one does, the
// later of the start and the pivot's end counts.
func holdEnd(status map[string]string, now time.Time) (time.Time, error) {
	pivoted, pivotErr := time.Parse(time.RFC3339, status[holdkeys.PivotEnded])
	start, err := time.Parse(time.RFC3339, status[holdkeys.Started])
	if err != nil || start.After(now.Add(clockSlack)) {
		start, err = pivoted, pivotErr
	}
	if err != nil || start.After(now.Add(clockSlack)) {
		return time.Time{}, fmt.Errorf("the record of the hold before the parent lets go cannot be read (%s is %q, %s is %q), so nothing is released", holdkeys.Started, status[holdkeys.Started], holdkeys.PivotEnded, status[holdkeys.PivotEnded])
	}
	until, err := time.Parse(time.RFC3339, status[holdkeys.Until])
	if err == nil && until.Sub(start) > longestHold && pivotErr == nil && pivoted.After(start) && !pivoted.After(now.Add(clockSlack)) {
		start = pivoted
	}
	longest := start.Add(longestHold)
	if err != nil {
		until = longest
		if n, err := strconv.Atoi(strings.TrimSpace(status[holdkeys.Hours])); err == nil && n > 0 {
			until = start.Add(time.Duration(n) * time.Hour)
		}
	}
	if until.After(longest) {
		until = longest
	}
	return until, nil
}
