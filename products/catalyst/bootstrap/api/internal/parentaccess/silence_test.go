package parentaccess

import (
	"context"
	"encoding/json"
	"maps"
	"testing"
	"time"
)

func ago(minutes int) time.Time { return testNow.Add(-time.Duration(minutes) * time.Minute) }

func entry(since, until string, count int) string {
	raw, _ := json.Marshal(Silence{Since: since, Until: until, Count: count})
	return string(raw)
}

func calls(since, last time.Time, count, accepted int) string {
	raw, _ := json.Marshal(Called{Since: stamp(since), Last: stamp(last), Count: count, Accepted: accepted})
	return string(raw)
}

// The silence is put on record in the reading that shows it, for each region,
// and holds after the log is gone.
func TestTheSilenceIsWrittenOnceAndHolds(t *testing.T) {
	w := newWorld(t)
	w.b.log += call(ago(1), Routes[2], 401)
	rep := w.report(t)
	want := entry(stamp(ago(30)), stamp(ago(1)), 1)
	if w.writes != 3 || w.status[silenceKey+"rb"] != want || w.status[silenceKey+"ra"] == "" {
		t.Fatalf("%d writes, on record %q, want %q", w.writes, w.status[silenceKey+"rb"], want)
	}
	if q := rep.Regions[1].Requests; q.Proof == nil || q.SinceThen == nil || q.SinceThen.State != Out {
		t.Errorf("the reading that wrote the proof does not show it: %+v", q)
	}
	kept := maps.Clone(w.status)

	// The API was replaced: its log begins after the proof.
	w.b.log = quietLog(ago(0).Add(30*time.Second), 0)
	rep = w.report(t)
	q := rep.Regions[1].Requests
	if rep.State != Out || q.State != Out || q.Proof == nil || q.Proof.Until != stamp(ago(1)) {
		t.Errorf("the proof does not hold after a restart: %s %+v", rep.State, q)
	}
	if q.SinceThen == nil || q.SinceThen.State != NotRead || q.SinceThen.Why == "" {
		t.Errorf("what came after the proof is not known, and the report says %+v", q.SinceThen)
	}
	// The proof does not outweigh a call that was let in.
	w.b.log += call(ago(0).Add(40*time.Second), Routes[0], 201)
	if q := w.report(t).Regions[1].Requests; q.State != In || q.SinceThen.State != In {
		t.Errorf("a call after the proof: %+v", q)
	}
	kept[calledKey+"rb"] = calls(ago(30), ago(0).Add(40*time.Second), 1, 1)
	// Nothing after the first writing changes the record.
	w.b.log = quietLog(ago(31), 31)
	w.report(t)
	if !maps.Equal(kept, w.status) {
		t.Errorf("the record was written again: %v, before %v", w.status, kept)
	}
}

// What is on record makes Out only when it is a whole proof for this release,
// and a reading that does not show the silence puts nothing on record.
func TestNothingElseTurnsNotReadIntoOut(t *testing.T) {
	since, until := stamp(ago(30)), stamp(ago(5))
	for name, on := range map[string]string{
		"nothing on record":            "",
		"no JSON":                      "out",
		"an empty entry":               "{}",
		"no count":                     `{"since":"` + since + `","until":"` + until + `"}`,
		"a proof of another release":   entry(stamp(ago(300)), until, 0),
		"less than the time asked for": entry(since, stamp(ago(21)), 0),
		"an end in the future":         entry(since, stamp(testNow.Add(time.Hour)), 0),
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.b.log = quietLog(ago(12), 11)
			if on != "" {
				w.status[silenceKey+"rb"] = on
			}
			w.status[silenceKey+"ra"] = entry(since, until, 0)
			before := maps.Clone(w.status)
			if q := w.report(t).Regions[1].Requests; q.State != NotRead || q.Proof != nil || q.SinceThen != nil {
				t.Errorf("%+v", q)
			}
			if w.writes != 0 || !maps.Equal(before, w.status) {
				t.Errorf("a reading that shows no silence wrote %v", w.status)
			}
		})
	}
	t.Run("before the release", func(t *testing.T) {
		w := newWorld(t)
		delete(w.status, releaseStep+"result")
		w.status[silenceKey+"rb"] = entry(since, until, 0)
		if q := w.report(t).Regions[1].Requests; q.State != In || q.Proof != nil || w.writes != 0 {
			t.Errorf("%+v, %d writes", q, w.writes)
		}
	})
	t.Run("a region without its name", func(t *testing.T) {
		w := newWorld(t)
		delete(w.b.vars, "SOVEREIGN_REGION_KEY")
		if q := w.report(t).Regions[1].Requests; q.Proof != nil || w.writes != 1 {
			t.Errorf("%+v, %d writes", q, w.writes)
		}
	})
	t.Run("the record takes no write", func(t *testing.T) {
		w := newWorld(t)
		w.refuse = true
		if q := w.report(t).Regions[1].Requests; q.State != Out || q.Proof != nil {
			t.Errorf("%+v", q)
		}
	})
}

// Between the reading and its writing the record may have changed: an entry
// that counts stays, and a new release takes no proof of the old one.
func TestWriteReadsTheRecordFirst(t *testing.T) {
	w := newWorld(t)
	of := recordOf(maps.Clone(w.status))
	first := Silence{Since: stamp(ago(30)), Until: stamp(ago(15))}
	w.status[silenceKey+"rb"] = entry(first.Since, first.Until, 0)
	put := func(region string, s Silence) *Silence {
		return write(context.Background(), w.cutover(), of, silenceKey+region, s, func(on record) *Silence { return on.silence(region, testNow) })
	}
	got := put("rb", Silence{Since: first.Since, Until: stamp(ago(1)), Count: 7})
	if got == nil || *got != first || w.writes != 0 {
		t.Errorf("%+v, %d writes", got, w.writes)
	}
	w.status[releaseStep+"finishedAt"] = stamp(ago(12))
	if got := put("ra", first); got != nil || w.writes != 0 {
		t.Errorf("a proof of an earlier release was written: %+v", got)
	}
}

// Settle writes the proof without anybody looking, and then leaves the regions
// alone; before Window has passed and long after the release it does not read.
func TestSettle(t *testing.T) {
	for name, c := range map[string]struct {
		released time.Time
		writes   int
	}{
		"the time asked for has passed": {ago(30), 2},
		"too early":                     {ago(7), 0},
		"long after":                    {ago(6*60 + 1), 0},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.status[releaseStep+"finishedAt"] = stamp(c.released)
			in := w.installation()
			now := testNow
			cache := &Cache{now: func() time.Time { return now }}
			cache.Settle(context.Background(), in)
			calls := w.a.calls
			now = now.Add(2 * Refresh)
			cache.Settle(context.Background(), in)
			if w.writes != c.writes || (calls > 0) != (c.writes > 0) || w.a.calls != calls {
				t.Errorf("%d writes, %d reads, then %d", w.writes, calls, w.a.calls)
			}
		})
	}
	w := newWorld(t)
	delete(w.status, releaseStep+"result")
	new(Cache).Settle(context.Background(), w.installation())
	if w.a.calls != 0 {
		t.Errorf("%d reads before the release", w.a.calls)
	}
}
