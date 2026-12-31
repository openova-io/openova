package rotation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// standIn is a cloud with one user. Its answers are those the vendors document;
// how late and how coarsely it reports a use is set by each case.
type standIn struct {
	now      time.Time
	keys     map[string]bool // id: switched on
	gone     map[string]bool
	uses     []time.Time // of the made key
	delay    time.Duration
	round    time.Duration
	mute     bool // no use is ever reported
	changes  []string
	hook     func(what string) error // before each call; an error is its answer
	made     int
	offSay   string
	goneSay  string
	extra    time.Duration // added to every reported time
	sleeps   int
	onSleep  func(n int)
	lateGone time.Duration // how long an ended key still works
	ended    time.Time
}

const gateID, madeID = "KEY-GATE", "KEY-MADE"

func newStandIn() *standIn {
	return &standIn{now: time.Date(2026, 12, 1, 8, 0, 30, 0, time.UTC), keys: map[string]bool{gateID: true}, gone: map[string]bool{},
		delay: 4 * time.Hour, round: 15 * time.Minute, offSay: "403 InvalidClientTokenId", goneSay: "403 InvalidClientTokenId"}
}

func (s *standIn) Now() time.Time { return s.now }

func (s *standIn) Sleep(ctx context.Context, d time.Duration) error {
	s.now = s.now.Add(d)
	if s.sleeps++; s.onSleep != nil {
		s.onSleep(s.sleeps)
	}
	return ctx.Err()
}

func (s *standIn) call(what string) error {
	if s.hook != nil {
		return s.hook(what)
	}
	return nil
}

func (s *standIn) List(_ context.Context, signer string) ([]ListedKey, error) {
	if err := s.call("list"); err != nil {
		return nil, err
	}
	var out []ListedKey
	for id, on := range s.keys {
		k := ListedKey{ID: id, Active: on}
		for _, u := range s.uses {
			// The time is rounded down, and reported after the delay.
			if id == madeID && !s.mute && s.now.Sub(u) >= s.delay {
				k.LastUsed = u.Truncate(s.round).Add(s.extra)
			}
		}
		out = append(out, k)
	}
	return out, nil
}

func (s *standIn) Make(_ context.Context, signer string) (string, string, error) {
	s.changes = append(s.changes, "make by "+signer)
	if err := s.call("before make"); err != nil {
		return "", "", err
	}
	s.keys[madeID] = true
	s.made++
	return madeID, madeID, s.call("make")
}

func (s *standIn) set(what, signer, id string) error {
	s.changes = append(s.changes, what+" "+id)
	if signer != gateID || id != madeID {
		return fmt.Errorf("%s of %s by %s", what, id, signer)
	}
	if err := s.call(what); err != nil {
		return err
	}
	if _, ok := s.keys[id]; !ok {
		return errors.New("no such key")
	}
	s.ended = s.now
	if what == "delete" {
		delete(s.keys, id)
		s.gone[id] = true
	} else {
		s.keys[id] = what == "on"
	}
	return nil
}

func (s *standIn) SwitchOff(_ context.Context, signer, id string) error {
	return s.set("off", signer, id)
}
func (s *standIn) SwitchOn(_ context.Context, signer, id string) error {
	return s.set("on", signer, id)
}
func (s *standIn) Delete(_ context.Context, signer, id string) error {
	return s.set("delete", signer, id)
}

func (s *standIn) Answer(_ context.Context, key string) (bool, string, error) {
	if err := s.call("answer " + key); err != nil {
		return false, "", err
	}
	if s.keys[key] || s.now.Sub(s.ended) < s.lateGone {
		if key == madeID {
			s.uses = append(s.uses, s.now)
		}
		return true, "200", nil
	}
	if s.gone[key] {
		return false, s.goneSay, nil
	}
	return false, s.offSay, nil
}

func (s *standIn) measure(ctx context.Context) (*Measured, []string, error) {
	return MeasureCloud[string](ctx, s, s, gateID, gateID)
}

// TestMeasureCloud: the values hold for every use, on clouds that report a use at
// once or late, exactly or rounded, and the given key is the only one left.
func TestMeasureCloud(t *testing.T) {
	for _, tc := range []struct{ delay, round time.Duration }{
		{0, time.Second}, {0, time.Minute}, {4 * time.Hour, 15 * time.Minute}, {90 * time.Minute, time.Minute}, {20 * time.Minute, 30 * time.Minute},
	} {
		s := newStandIn()
		s.delay, s.round, s.lateGone = tc.delay, tc.round, 3*time.Minute
		s.goneSay = "401 Unknown"
		start := s.now
		got, evidence, err := s.measure(context.Background())
		if err != nil {
			t.Fatalf("%v: %v", tc, err)
		}
		if got.OffAnswer != s.offSay || got.DeletedAnswer != s.goneSay || !got.Caller || got.Day != s.now.Format(time.DateOnly) || got.Why(s.now) != "" {
			t.Errorf("%v: %+v", tc, got)
		}
		if got.Delay() < tc.delay || got.Delay() > tc.delay+5*time.Minute || got.Rounding() > tc.round+3*time.Minute {
			t.Errorf("%v: delay %s, rounding %s", tc, got.Delay(), got.Rounding())
		}
		// What the replacement concludes from the record: at any time, no use
		// older than the delay is later than the report with its rounding.
		for now := start.Add(10 * time.Minute); now.Before(s.now); now = now.Add(7 * time.Minute) {
			var report time.Time
			for _, u := range s.uses {
				if now.Sub(u) >= tc.delay {
					report = u.Truncate(tc.round)
				}
			}
			for _, u := range s.uses {
				if now.Sub(u) > got.Delay() && report.Add(got.Rounding()).Before(u) {
					t.Fatalf("%v: at %s the use of %s is not covered", tc, now, u)
				}
			}
		}
		if len(s.keys) != 1 || !s.keys[gateID] || s.made != 1 {
			t.Errorf("%v: left %v", tc, s.keys)
		}
		if want := "make by KEY-GATE, off KEY-MADE, on KEY-MADE, off KEY-MADE, delete KEY-MADE"; strings.Join(s.changes, ", ") != want {
			t.Errorf("%v: %v", tc, s.changes)
		}
		if evidence[len(evidence)-1] != got.Line() || strings.Contains(strings.Join(evidence, " "), gateID) {
			t.Errorf("%v: %v", tc, evidence)
		}
	}
}

// TestMeasureUnsure: whatever goes wrong, no value comes out, the given key is on
// and never named in a change, and the made key is gone.
func TestMeasureUnsure(t *testing.T) {
	lost := errors.New("no answer")
	for name, set := range map[string]func(s *standIn, stop func()){
		"no use is reported":            func(s *standIn, _ func()) { s.mute = true },
		"a report of the future":        func(s *standIn, _ func()) { s.extra = 5 * time.Hour },
		"the cloud reports a day late":  func(s *standIn, _ func()) { s.delay = 30 * time.Hour },
		"a refusal without a code":      func(s *standIn, _ func()) { s.offSay = "403" },
		"a fault instead of a refusal":  func(s *standIn, _ func()) { s.goneSay = "500 ServiceFailure" },
		"an ended key goes on working":  func(s *standIn, _ func()) { s.lateGone = time.Hour },
		"stopped while the key is used": func(s *standIn, stop func()) { s.onSleep = func(n int) { stopAt(n, 20, stop) } },
		"stopped while it rests":        func(s *standIn, stop func()) { s.onSleep = func(n int) { stopAt(n, 200, stop) } },
		"the list fails for long": func(s *standIn, _ func()) {
			n := 0
			s.hook = func(what string) error {
				if what == "list" {
					if n++; n > 30 && n < 60 {
						return lost
					}
				}
				return nil
			}
		},
		"the answers change": func(s *standIn, _ func()) {
			n := 0
			s.hook = func(what string) error {
				n++
				s.offSay = fmt.Sprintf("403 Code%d", n)
				return nil
			}
		},
		"the given key is refused beside it": func(s *standIn, _ func()) {
			s.hook = func(what string) error {
				if what == "answer "+gateID {
					return lost
				}
				return nil
			}
		},
		"the switch-off fails once": func(s *standIn, _ func()) {
			n := 0
			s.hook = func(what string) error {
				if what == "off" {
					if n++; n == 1 {
						return lost
					}
				}
				return nil
			}
		},
		"someone makes another key": func(s *standIn, _ func()) {
			s.onSleep = func(n int) {
				if n == 50 {
					s.keys["KEY-ELSE"] = true
				}
				if n == 51 {
					delete(s.keys, "KEY-ELSE")
				}
			}
		},
	} {
		s := newStandIn()
		ctx, stop := context.WithCancel(context.Background())
		set(s, stop)
		got, evidence, err := s.measure(ctx)
		stop()
		if err == nil || got != nil || strings.Contains(strings.Join(evidence, " "), "measured: {") {
			t.Errorf("%s: %+v, %v", name, got, evidence)
		}
		if len(s.keys) != 1 || !s.keys[gateID] {
			t.Errorf("%s: left %v, %v", name, s.keys, err)
		}
		for _, c := range s.changes {
			if strings.HasSuffix(c, " "+gateID) && !strings.HasPrefix(c, "make") {
				t.Errorf("%s: %s", name, c)
			}
		}
	}
}

func stopAt(n, at int, stop func()) {
	if n == at {
		stop()
	}
}

// TestMeasureTouchesNothingElse: a user with another key is left as it is, and so
// is a key that the cloud may have made while its answer was lost.
func TestMeasureTouchesNothingElse(t *testing.T) {
	for name, set := range map[string]func(s *standIn){
		"a second key":          func(s *standIn) { s.keys["KEY-ELSE"] = true },
		"a second key, off":     func(s *standIn) { s.keys["KEY-ELSE"] = false },
		"the given key is off":  func(s *standIn) { s.keys[gateID] = false },
		"another key is listed": func(s *standIn) { s.keys = map[string]bool{"KEY-ELSE": true} },
	} {
		s := newStandIn()
		set(s)
		if got, _, err := s.measure(context.Background()); err == nil || got != nil || len(s.changes) != 0 {
			t.Errorf("%s: %v, %v", name, s.changes, err)
		}
	}
	for _, at := range []string{"before make", "make"} {
		s := newStandIn()
		s.hook = func(what string) error {
			if what == at {
				return errors.New("no answer")
			}
			return nil
		}
		_, _, err := s.measure(context.Background())
		if err == nil || len(s.changes) != 1 || strings.Contains(err.Error(), "ends in MADE") || strings.Contains(err.Error(), "second key") != (at == "make") {
			t.Errorf("%s: %v, %v", at, s.changes, err)
		}
	}
	// A key that cannot be deleted is named for a person.
	s := newStandIn()
	s.mute = true
	s.hook = func(what string) error {
		if what == "delete" {
			return errors.New("refused")
		}
		return nil
	}
	if _, _, err := s.measure(context.Background()); err == nil || !strings.Contains(err.Error(), "its id ends in MADE") || !s.keys[gateID] {
		t.Errorf("%v", err)
	}
}
