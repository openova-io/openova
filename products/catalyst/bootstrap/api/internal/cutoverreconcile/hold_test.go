package cutoverreconcile

import (
	"testing"
	"time"
)

var pivotEnd = time.Date(2031, 3, 4, 5, 0, 0, 0, time.UTC)

func pivoted(extra map[string]string) map[string]string {
	s := map[string]string{
		"step." + PivotStep + ".result":     "success",
		"step." + PivotStep + ".finishedAt": pivotEnd.Format(time.RFC3339),
	}
	for k, v := range extra {
		s[k] = v
	}
	return s
}

func at(h int) string { return pivotEnd.Add(time.Duration(h) * time.Hour).Format(time.RFC3339) }

func TestHoldOf(t *testing.T) {
	recorded := map[string]string{HoldStartedKey: at(0), HoldUntilKey: at(6), HoldHoursKey: "6"}
	with := func(k, v string) map[string]string {
		s := pivoted(recorded)
		s[k] = v
		return s
	}
	for _, c := range []struct {
		name   string
		status map[string]string
		hours  int
		now    time.Duration
		state  HoldState
		until  string // "" = not checked
		record bool
		err    bool
	}{
		{name: "0 hours is no hold", status: pivoted(nil), state: NoHold},
		{name: "before the pivot there is no hold yet", status: map[string]string{}, hours: 6, state: NoHold},
		{name: "a due hold is recorded from the end of the pivot", status: pivoted(nil), hours: 6, now: time.Minute, state: HoldStanding, until: at(6), record: true},
		{name: "a record written late keeps the same end", status: pivoted(nil), hours: 6, now: 7 * time.Hour, state: HoldOver, until: at(6), record: true},
		{name: "a second before the end it stands", status: pivoted(recorded), now: 6*time.Hour - time.Second, state: HoldStanding, until: at(6)},
		{name: "at the end it is over", status: pivoted(recorded), now: 6 * time.Hour, state: HoldOver, until: at(6)},
		{name: "a changed setting does not move the end", status: pivoted(recorded), hours: 24, now: 6 * time.Hour, state: HoldOver, until: at(6)},
		{name: "the parent has let go", status: with("step."+ReleaseStep+".result", "success"), now: time.Hour, state: NoHold},
		{name: "the cutover is complete", status: with("cutoverComplete", "true"), now: time.Hour, state: NoHold},
		{name: "an end beyond the longest hold is cut", status: with(HoldUntilKey, at(400)), now: 24 * time.Hour, state: HoldOver, until: at(24)},
		{name: "a start damaged into the far past does not end the hold", status: with(HoldStartedKey, "2020-01-01T00:00:00Z"), now: time.Hour, state: HoldStanding, until: at(6)},
		{name: "a start damaged into the far past with an end beyond the longest hold", status: pivoted(map[string]string{HoldStartedKey: at(-400), HoldUntilKey: at(400), HoldHoursKey: "6"}), now: time.Hour, state: HoldStanding, until: at(24)},
		{name: "an end beyond the longest hold is cut from the start where the pivot's end is ahead", status: pivoted(map[string]string{HoldStartedKey: at(0), HoldUntilKey: at(400), "step." + PivotStep + ".finishedAt": at(300)}), now: time.Hour, state: HoldStanding, until: at(24)},
		{name: "a lost end comes from start and hours", status: with(HoldUntilKey, ""), now: time.Hour, state: HoldStanding, until: at(6)},
		{name: "a lost start still has its end", status: with(HoldStartedKey, "x"), now: time.Hour, state: HoldStanding, until: at(6)},
		{name: "a start a year ahead counts from the pivot", status: pivoted(map[string]string{HoldStartedKey: at(8760), HoldUntilKey: at(8784), HoldHoursKey: "24"}), now: 48 * time.Hour, state: HoldOver, until: at(24)},
		{name: "a pivot that ran again does not move the start", status: with("step."+PivotStep+".finishedAt", at(5)), now: 24 * time.Hour, state: HoldOver, until: at(6)},
		{name: "a pivot's end damaged into the past does not end a healthy hold", status: with("step."+PivotStep+".finishedAt", "2020-01-01T00:00:00Z"), now: time.Hour, state: HoldStanding, until: at(6)},
		{name: "a start written anew as the present time keeps a readable end", status: pivoted(map[string]string{HoldStartedKey: at(2), HoldUntilKey: at(6), HoldHoursKey: "6", "step." + PivotStep + ".finishedAt": "x"}), now: 2 * time.Hour, state: HoldStanding, until: at(6)},
		{name: "a start written anew as the present time never shortens a lost end", status: pivoted(map[string]string{HoldStartedKey: at(2), HoldUntilKey: "x", HoldHoursKey: "6", "step." + PivotStep + ".finishedAt": "x"}), now: 2 * time.Hour, state: HoldStanding, until: at(8)},
		{name: "without any start a far end is an error", status: map[string]string{HoldStartedKey: "x", HoldUntilKey: at(43800), HoldHoursKey: "1"}, now: 48 * time.Hour, err: true},
		{name: "a start a year ahead without the pivot's end is an error", status: map[string]string{HoldStartedKey: at(8760), HoldUntilKey: at(8784), HoldHoursKey: "24"}, err: true},
		{name: "a start two minutes ahead is another clock", status: pivoted(recorded), now: -2 * time.Minute, state: HoldStanding, until: at(6)},
		{name: "a start ten minutes ahead is an error", status: pivoted(recorded), now: -10 * time.Minute, err: true},
		{name: "a record nobody can read is an error", status: map[string]string{HoldStartedKey: "x", HoldUntilKey: "y"}, err: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, err := HoldOf(c.status, c.hours, pivotEnd.Add(c.now))
			if (err != nil) != c.err {
				t.Fatalf("err = %v, want an error: %v", err, c.err)
			}
			if h.State != c.state || (h.Record != nil) != c.record {
				t.Errorf("state %v record %v, want %v and a record: %v", h.State, h.Record, c.state, c.record)
			}
			if c.until != "" && h.Until.Format(time.RFC3339) != c.until {
				t.Errorf("until = %s, want %s", h.Until.Format(time.RFC3339), c.until)
			}
		})
	}
}

func TestParseHoldHours(t *testing.T) {
	for raw, want := range map[string]int{"": 0, "0": 0, "24": 24, " 6 ": 6} {
		if n, err := ParseHoldHours(raw); err != nil || n != want {
			t.Errorf("%q = %d, %v; want %d", raw, n, err, want)
		}
	}
	for _, raw := range []string{"-1", "25", "1.5", "x"} {
		if _, err := ParseHoldHours(raw); err == nil {
			t.Errorf("%q was taken", raw)
		}
	}
}
