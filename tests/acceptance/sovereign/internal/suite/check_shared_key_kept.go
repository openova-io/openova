package suite

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Check SOV-G21, a shared key is kept (decision record 0060): on a Sovereign
// whose cloud key is marked shared, or has no mark, the Sovereign makes no key,
// switches none off and deletes none.
//
//  1. The status ConfigMap of the first region tells the mark and the end of
//     the cutover. Where the mark says that the key serves this Sovereign alone
//     the check has nothing to hold it to, says so and ends: SOV-G20 judges it.
//  2. The cloud's list of the user's keys, read by the run (ownKeyListEnv)
//     before the cutover ended and again at least sharedKeySettle after it, has
//     the same keys in the same state. Every later run compares its own reading
//     with the first one again.
//
// A list without a reading from before the cutover, or without one of this run,
// fails: a change that was not looked for is no proof that nothing changed. The
// check changes nothing.
const sharedKeyKeptID = "SOV-G21"

// sharedKeySettle is how long after the cutover the keys are read again.
const sharedKeySettle = 2 * time.Hour

type sharedKeyKeptCheck struct{ ownKeyCheck }

func init() { RegisterCheck(sharedKeyKeptCheck{wiredOwnKey()}) }

func (sharedKeyKeptCheck) ID() string { return sharedKeyKeptID }

func (c sharedKeyKeptCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the Sovereign has no region")
	}
	first := cc.Regions[0]
	var status map[string]any
	if !checkStep(rec, sharedKeyKeptID, 1, "region "+first.ID+" records the mark of the cloud key", func(ev Evidence) error {
		var err error
		if status, err = c.data(ctx, first, credentialRotationNamespace, credentialRotationStatus); err != nil {
			return err
		}
		ev[ownKeyShared], ev[ownKeyState] = ownKeyText(status, ownKeyShared), ownKeyText(status, ownKeyState)
		return nil
	}) {
		return nil
	}
	if ownKeyText(status, ownKeyShared) == "false" {
		checkStep(rec, sharedKeyKeptID, 2, "the cloud key serves this Sovereign alone: no shared key to keep", func(ev Evidence) error {
			ev["judgedBy"] = ownKeyReplacementID
			return nil
		})
		return nil
	}
	checkStep(rec, sharedKeyKeptID, 2, "the user's keys are the ones from before the cutover, in the same state", func(ev Evidence) error {
		done, err := ownKeyTime(status, "cutoverFinishedAt")
		if err != nil {
			return err
		}
		if done.IsZero() {
			return errors.New("the cutover is not complete")
		}
		list, err := c.list(cc)
		if err != nil {
			return err
		}
		return sharedKeysSame(list, done, c.now(), ev)
	})
	return nil
}

// sharedKeysSame compares the first reading with every one after the cutover.
func sharedKeysSame(l *ownKeyList, done, now time.Time, ev Evidence) error {
	before := l.Readings[0]
	ev["before"] = ownKeyShow(before)
	if !before.at.Before(done) {
		return fmt.Errorf("the first reading of the keys, %s, is not from before the end of the cutover", before.At)
	}
	last, err := l.last(now)
	if err != nil {
		return err
	}
	ev["now"] = ownKeyShow(last)
	if last.at.Before(done.Add(sharedKeySettle)) {
		return fmt.Errorf("the last reading of the keys, %s, is less than %s after the cutover", last.At, sharedKeySettle)
	}
	for _, r := range l.Readings[1:] {
		if was, is := sharedKeyStates(before), sharedKeyStates(r); !slices.Equal(was, is) {
			return fmt.Errorf("the user's keys changed: %s; %s", ownKeyShow(before), ownKeyShow(r))
		}
	}
	return nil
}

func sharedKeyStates(r ownKeyReading) []string {
	out := []string{}
	for _, k := range r.Keys {
		out = append(out, strings.TrimSpace(k.KeyID)+fmt.Sprint(*k.Active))
	}
	slices.Sort(out)
	return out
}
