package releasehold

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
)

var (
	pivotEnd = time.Date(2031, 3, 4, 5, 0, 0, 0, time.UTC)
	silent   = slog.New(slog.NewTextHandler(io.Discard, nil))
)

// fake is a status ConfigMap and an engine whose every run fails the step fail.
type fake struct {
	status map[string]string
	fail   string
	fired  int
}

func (f *fake) ops() cutoverreconcile.Ops {
	sealed := func(context.Context) (bool, error) { panic("the seals are the reconciler's") }
	return cutoverreconcile.Ops{
		HandoverSealed: sealed,
		CutoverSealed:  sealed,
		Read:           func(context.Context) (map[string]string, error) { return maps.Clone(f.status), nil },
		Record:         func(_ context.Context, m map[string]string) error { maps.Copy(f.status, m); return nil },
		Fire: func(context.Context) (bool, error) {
			f.fired++
			f.status["failedStep"] = f.fail
			f.status["step."+f.fail+".finishedAt"] = Now().Format(time.RFC3339)
			return true, nil
		},
		Publish: func(string) {},
	}
}

func clock(t *testing.T, at time.Time) *time.Time {
	t.Helper()
	now, old := at, Now
	Now = func() time.Time { return now }
	t.Cleanup(func() { Now = old })
	return &now
}

func recorded(extra map[string]string) map[string]string {
	s := map[string]string{
		"cutoverStartedAt": pivotEnd.Add(-time.Hour).Format(time.RFC3339),
		"step." + cutoverreconcile.PivotStep + ".result":     "success",
		"step." + cutoverreconcile.PivotStep + ".finishedAt": pivotEnd.Format(time.RFC3339),
		cutoverreconcile.HoldStartedKey:                      pivotEnd.Format(time.RFC3339),
		cutoverreconcile.HoldUntilKey:                        pivotEnd.Add(6 * time.Hour).Format(time.RFC3339),
		cutoverreconcile.HoldHoursKey:                        "6",
	}
	maps.Copy(s, extra)
	return s
}

// A status that vanished during the run is not the answer "no hold".
func TestBefore_StatusGoneDuringTheRunIsAnError(t *testing.T) {
	clock(t, pivotEnd.Add(time.Minute))
	pivoted := recorded(nil)
	for _, k := range []string{cutoverreconcile.HoldStartedKey, cutoverreconcile.HoldUntilKey, cutoverreconcile.HoldHoursKey} {
		delete(pivoted, k)
	}
	for _, c := range []struct {
		name        string
		hours       string
		prior, live map[string]string
		ends, err   bool
	}{
		{name: "hours asked for, the status is gone", hours: "6", live: map[string]string{}, err: true},
		{name: "a hold was recorded, the status is gone", hours: "0", prior: recorded(nil), live: map[string]string{}, err: true},
		{name: "a hold was recorded, its record alone is gone", hours: "0", prior: recorded(nil), live: pivoted, err: true},
		{name: "hours asked for, the pivot has ended", hours: "6", live: pivoted, ends: true},
		{name: "no hours, no status", hours: "0", live: map[string]string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(EnvHours, c.hours)
			f := &fake{status: maps.Clone(c.live)}
			ends, err := Before(context.Background(), f.ops(), silent, cutoverreconcile.ReleaseStep, 4, 6, c.prior)
			if ends != c.ends || (err != nil) != c.err {
				t.Errorf("the run ends: %v, error %v; want %v and an error: %v", ends, err, c.ends, c.err)
			}
		})
	}
}

// Without a reconciler a step that fails after the hold is repeated as often as
// the reconciler would repeat it, and then stays failed for a person.
func TestPass_RepeatsAFailureAfterTheHoldAndThenStops(t *testing.T) {
	limit := cutoverreconcile.DefaultPolicy.Limit
	for name, c := range map[string]struct {
		status map[string]string
		fail   string
	}{
		"the release fails":             {recorded(nil), cutoverreconcile.ReleaseStep},
		"the step after the release":    {recorded(map[string]string{"step." + cutoverreconcile.ReleaseStep + ".result": "success"}), "egress-block-test"},
		"a record that nobody can read": {recorded(map[string]string{cutoverreconcile.HoldStartedKey: "x", "step." + cutoverreconcile.PivotStep + ".finishedAt": "y"}), cutoverreconcile.ReleaseStep},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(EnvHours, "6")
			now := clock(t, pivotEnd.Add(6*time.Hour))
			f := &fake{status: c.status, fail: c.fail}
			for range 120 { // four hours of passes
				Pass(context.Background(), f.ops(), silent)
				*now = now.Add(2 * time.Minute)
			}
			if f.fired != 1+limit || f.status[cutoverreconcile.HaltedKey] != "true" {
				t.Errorf("the engine ran %d times, want 1 and %d repetitions; status %v", f.fired, limit, f.status)
			}
		})
	}
}

// A failure before the hold, a standing hold and a complete cutover are not this pass's.
func TestPass_ActsOnlyAfterAHold(t *testing.T) {
	clock(t, pivotEnd.Add(time.Hour))
	noHold := map[string]string{"cutoverStartedAt": "2031-03-04T04:00:00Z", "failedStep": "harbor-prewarm"}
	for name, status := range map[string]map[string]string{
		"a failure before the hold": noHold,
		"the hold stands":           recorded(nil),
		"the cutover is complete":   recorded(map[string]string{"cutoverComplete": "true"}),
		"nobody started it":         {"failedStep": "harbor-prewarm"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(EnvHours, "6")
			f, before := &fake{status: maps.Clone(status), fail: "x"}, maps.Clone(status)
			Pass(context.Background(), f.ops(), silent)
			if f.fired != 0 || !maps.Equal(f.status, before) {
				t.Errorf("fired %d, status %v, want unchanged %v", f.fired, f.status, before)
			}
		})
	}
}
