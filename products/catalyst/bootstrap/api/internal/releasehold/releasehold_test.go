package releasehold

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"strings"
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
	ended  string // the steps whose Job is there and ended well
	sealed bool   // the durable cutover-complete seal exists
}

func (f *fake) ops() cutoverreconcile.Ops {
	return cutoverreconcile.Ops{
		HandoverSealed: func(context.Context) (bool, error) { panic("the hand-over seal is the reconciler's") },
		CutoverSealed:  func(context.Context) (bool, error) { return f.sealed, nil },
		Ended:          func(_ context.Context, step string) bool { return strings.Contains(f.ended, step) },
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

// An emptied status is told from a cutover that never began by the ended Job of
// the pivot, and only where hours were asked for and the cutover is not sealed.
//
// What is written is what the ended Jobs prove: the pivot is owed, because its
// facts are gone and the release needs them; after the release it is not, and the
// Sovereign holds its own custody.
func TestPass_AnEmptiedStatusGoesOnAndIsNamed(t *testing.T) {
	clock(t, pivotEnd.Add(time.Hour))
	const pivot, both = cutoverreconcile.PivotStep, cutoverreconcile.PivotStep + " " + cutoverreconcile.ReleaseStep
	for _, c := range []struct {
		name, hours, ended string
		status             map[string]string
		sealed             bool
		want               int
		owed, holder       string
	}{
		{name: "the pivot has ended", hours: "6", ended: pivot, want: 1, owed: "true"},
		{name: "the pivot has ended and the phase is still there", hours: "6", ended: pivot, status: map[string]string{"phase": "HandedOver"}, want: 1, owed: "true"},
		{name: "hours that nobody can read", hours: "soon", ended: pivot, want: 1, owed: "true"},
		{name: "the release has ended too", hours: "6", ended: both, status: map[string]string{"pivotOwed": "true"}, want: 1, holder: "self"},
		{name: "the pivot has not ended: the cutover never began", hours: "6"},
		{name: "no hold was asked for", hours: "0", ended: both},
		{name: "the cutover is sealed as complete", hours: "6", ended: both, sealed: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(EnvHours, c.hours)
			var out bytes.Buffer
			f := &fake{status: map[string]string{}, fail: "x", ended: c.ended, sealed: c.sealed}
			maps.Copy(f.status, c.status)
			Pass(context.Background(), f.ops(), slog.New(slog.NewTextHandler(&out, nil)))
			if f.fired != c.want || (f.status["phase"] == "HandedOver") != (c.want == 1) || strings.Contains(out.String(), "the record of the hold before the parent lets go is gone") != (c.want == 1) {
				t.Errorf("fired %d, want %d; status %v; log %s", f.fired, c.want, f.status, out.String())
			}
			if f.status["pivotOwed"] != c.owed || f.status["custodyHolder"] != c.holder {
				t.Errorf("status %v, want pivotOwed %q and custodyHolder %q", f.status, c.owed, c.holder)
			}
		})
	}
}

// A pivot that is owed runs during the hold, not only after it: its failure is
// then repeated while the parent can still help.
func TestPass_RunsAnOwedPivotDuringTheHold(t *testing.T) {
	clock(t, pivotEnd.Add(time.Hour))
	t.Setenv(EnvHours, "6")
	f := &fake{status: recorded(map[string]string{"pivotOwed": "true"}), fail: "x"}
	if Pass(context.Background(), f.ops(), silent); f.fired != 1 {
		t.Errorf("the engine ran %d times, want once", f.fired)
	}
}

// The hold is the time in which the owner can still take the cutover back: a
// request for it is work for the engine, and a cutover taken back is not lost.
func TestRests_AWayBackIsWork(t *testing.T) {
	clock(t, pivotEnd.Add(time.Hour))
	t.Setenv(EnvHours, "6")
	if _, rests := Rests(recorded(nil)); !rests {
		t.Error("the engine must rest during the hold")
	}
	if _, rests := Rests(recorded(map[string]string{"wayBack": "requested"})); rests {
		t.Error("the engine rests although the owner asked for the way back")
	}
	f := &fake{status: map[string]string{"wayBack": "done"}, ended: cutoverreconcile.PivotStep}
	if Restore(context.Background(), f.ops(), silent) || len(f.status) != 1 {
		t.Errorf("a cutover taken back is restored: %v", f.status)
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
