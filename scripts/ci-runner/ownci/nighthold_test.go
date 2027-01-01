package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A red installation stands for a time, so that a person can read it, and is then removed. That the
// nights were stopped (their file is gone) neither keeps it for ever nor takes the time away.
func TestARedInstallationIsRemovedAtTheEndOfItsHold(t *testing.T) {
	for _, verdict := range []string{"FAIL", ""} {
		for _, c := range []struct {
			name  string
			gone  bool          // /etc/ownci/night was taken away
			waits time.Duration // from the beginning of the night, 19:31, to the hour of the next or for 24 hours
		}{
			{"the nights go on", false, 22*time.Hour + 29*time.Minute},
			{"the nights were stopped", true, 24 * time.Hour},
		} {
			t.Run(c.name+", verdict "+verdict, func(t *testing.T) {
				l := newNightLab(t).seeded()
				r := l.at(nightJudged)
				l.clock = l.clock.Add(31 * time.Minute) // the night of 18:00 waited for its keys until 19:31
				r.Verdict, r.CreatedAt = verdict, l.clock
				l.ok(l.save(r))
				if c.gone {
					l.ok(os.Remove(l.conf))
				}
				begin := l.clock
				for _, at := range []time.Duration{0, time.Hour, c.waits - time.Minute} {
					l.clock = begin.Add(at)
					l.log.Reset()
					l.ok(l.poll())
					if len(l.started) != 0 {
						t.Fatalf("after %s of its hold %v started", at, l.started)
					}
					if end := begin.Add(c.waits).Format(time.DateTime); !strings.Contains(l.log.String(), r.ID) || !strings.Contains(l.log.String(), end) {
						t.Fatalf("nothing says that %s stands until %s: %q", r.ID, end, l.log)
					}
				}
				// At its end the removal needs its key: without it the poll says so, each time.
				l.clock = begin.Add(c.waits)
				key := filepath.Join(l.keys, "mothership-key")
				l.ok(os.Rename(key, key+".away"))
				l.log.Reset()
				l.ok(l.poll())
				if len(l.started) != 0 || !strings.Contains(l.log.String(), "mothership-key is not laid") {
					t.Fatalf("without the key: started %v, said %q", l.started, l.log)
				}
				l.ok(os.Rename(key+".away", key))
				// The machine was off at the end, and is back in the early hours of a later day.
				l.clock = time.Date(2027, 1, 5, 3, 0, 0, 0, time.UTC)
				l.ok(l.poll())
				if l.lastStart() != "release-night-end.yaml night="+r.ID {
					t.Fatalf("at the end of the hold %q started", l.lastStart())
				}
				l.ok(l.mayRemove(r.ID, l.api))
			})
		}
	}
}

// The record of a night, not the file, holds the duty to remove: whatever its state, each poll takes
// the next step or says what stands.
func TestAStoppedNightIsNeverLeftWithoutAWord(t *testing.T) {
	for _, state := range []string{nightInstalled, nightJudged, nightFailed, nightReleased, nightFiring, nightInstalling, nightRemoving} {
		t.Run(state, func(t *testing.T) {
			l := newNightLab(t).seeded()
			r := l.at(state)
			r.Verdict = "FAIL"
			l.ok(l.save(r))
			l.ok(os.Remove(l.conf))
			l.git["refs/heads/main docs/ledger/acceptance/"] = ""
			for range 5 * 24 {
				l.log.Reset()
				n := len(l.started)
				l.ok(l.poll())
				if len(l.started) == n && !strings.Contains(l.log.String(), r.ID) {
					t.Fatalf("%s: %s stands, nothing started and nothing was said", l.clock.Format(time.DateTime), r.ID)
				}
				l.clock = l.clock.Add(time.Hour)
			}
		})
	}
	// A file nobody can read stops the removal too, as it names what must stay: the fault names the night.
	l := newNightLab(t).seeded()
	r := l.at(nightJudged)
	writeFile(t, l.conf, "hour 24\ndomain a.b")
	if err := l.poll(); err == nil || !strings.Contains(err.Error(), r.ID) || len(l.started) != 0 {
		t.Errorf("with a file that cannot be read: error %v, started %v", err, l.started)
	}
}
