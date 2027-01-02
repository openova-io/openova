package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"time"
)

// A flight whose request names a pause before the release (releaseAfterHours) is judged in two parts
// (docs/RUNBOOKS.md 0.9): part one inside the pause seals a partial record in the flight store, part two
// after it writes the one record. The night dispatches both. Between them it is paused: it holds no login of
// its own, and reads in the store when part two may start.
const (
	nightPaused     = "paused"      // part one is sealed; part two waits for the end of the pause
	nightJudgingTwo = "judging-two" // part two is dispatched

	// partTwoBefore is how long before the end of the pause part two is taken: the job store of
	// release-gate.yaml refuses it earlier.
	partTwoBefore = 240 * time.Minute
	// partTwoTries: a part two that was killed is dispatched once more; it only reads and judges.
	partTwoTries = 2
)

// gateArg is what the flight handed over for an input of the gate.
func (r *nightRecord) gateArg(name string) string {
	for _, a := range r.Gate {
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v
		}
	}
	return ""
}

func (r *nightRecord) inTwoParts() bool { return r.gateArg("part") == "one" }

// partTwo is the line of the gate with part=two: everything else is as the flight handed it over.
func (r *nightRecord) partTwo() []string {
	line := []string{"release-gate.yaml"}
	for _, a := range r.Gate {
		if strings.HasPrefix(a, "part=") {
			a = "part=two"
		}
		line = append(line, a)
	}
	return line
}

// flightFact reads a fact of the store of the night's own flight; ok is false where there is none.
func (n *nights) flightFact(r *nightRecord, name string) (v string, ok bool, err error) {
	store := filepath.Join(n.keys, "flight")
	s, err := openStore(store)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer func() { _ = s.Close() }()
	if err := belongs(s, store, r.gateArg("flight_run")); err != nil {
		return "", false, err
	}
	f, err := s.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxFact))
	return strings.TrimSpace(string(b)), err == nil, err
}

// partTwoFrom is the time from which part two may start, as part one sealed it: near the end of the
// pause, and once the installation has the age a check needs. The reason says why there is none.
func (n *nights) partTwoFrom(r *nightRecord) (from time.Time, reason string) {
	fact := map[string]string{}
	for _, name := range []string{"partial_sha256", "hold_until", "part_two_from"} {
		v, ok, err := n.flightFact(r, name)
		if err != nil {
			return from, fmt.Sprintf("the flight store cannot be read (%v)", err)
		}
		if !ok || v == "" {
			return from, "the flight store holds no sealed part one (" + name + ")"
		}
		fact[name] = v
	}
	end, err := time.Parse(time.RFC3339, fact["hold_until"])
	if err != nil {
		return from, fmt.Sprintf("part one names no time at which the pause ends, but %q", fact["hold_until"])
	}
	from = end.Add(-partTwoBefore).UTC()
	if fact["part_two_from"] != "none" {
		old, err := time.Parse(time.RFC3339, fact["part_two_from"])
		if err != nil {
			return time.Time{}, fmt.Sprintf("part one names no time from which part two may start, but %q", fact["part_two_from"])
		}
		if old.After(from) {
			from = old.UTC()
		}
	}
	return from, ""
}

// partTwoBy is when the logins that part two needs are shredded: loginLife after the flight handed them over.
func (r *nightRecord) partTwoBy() time.Time {
	at := r.ReadyAt
	if at.IsZero() {
		at = r.CreatedAt
	}
	return at.Add(loginLife).UTC()
}

// pause is the state after a part of the gate that left no record on main. It returns why the night has
// failed, or "" when part two is what comes next.
func (n *nights) pause(r *nightRecord) string {
	if r.State == nightJudgingTwo {
		if r.PartTwo++; r.PartTwo >= partTwoTries {
			return fmt.Sprintf("part two of the gate ended %d times without a record on main", r.PartTwo)
		}
	}
	from, reason := n.partTwoFrom(r)
	switch {
	case reason != "" && r.State == nightJudging:
		return "part one of the gate ended and sealed no record: " + reason
	case reason != "" && r.State == nightJudgingTwo:
		return "part two of the gate ended without a record on main and cannot be started again: " + reason
	case reason != "":
		return "part two of the gate cannot be started: " + reason
	case !n.now().Before(r.partTwoBy()):
		return "part two of the gate gave no answer until " + r.partTwoBy().Format(time.DateTime) + " UTC, when its logins end"
	case !from.Before(r.partTwoBy()):
		return fmt.Sprintf("part two of the gate may start from %s UTC, and its logins end at %s UTC", from.Format(time.DateTime), r.partTwoBy().Format(time.DateTime))
	}
	r.State, r.PartTwoFrom = nightPaused, from
	return ""
}

// endFlight removes the store of the night's own flight, which a part of the gate that was killed or
// never came leaves behind: no flight starts beside a store. Another flight's store stays. That it could not
// be removed is said and does not hold the night: the next one waits for the store and says so.
func (n *nights) endFlight(r *nightRecord) {
	store, run := filepath.Join(n.keys, "flight"), r.gateArg("flight_run")
	if run == "" {
		return
	}
	s, err := openStore(store)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err == nil {
		err = belongs(s, store, run)
		_ = s.Close()
	}
	if err == nil {
		flightEnd(store, io.Discard, func(code int, format string, a ...any) int {
			err = fmt.Errorf(format, a...)
			return code
		})
	}
	if err != nil {
		n.say("the flight store of %s is not ended: %v", r.ID, err)
	}
}
