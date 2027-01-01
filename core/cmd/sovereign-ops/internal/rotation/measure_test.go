package rotation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// use is one accepted call with the measured key.
type use struct {
	at   time.Time
	kind string
}

// standIn is a cloud with one user. Its answers are those the vendors document;
// how late and how coarsely it reports a use is set by each case.
type standIn struct {
	now      time.Time
	keys     map[string]bool // id: switched on
	gone     map[string]bool
	uses     []use // of the measured key
	delay    time.Duration
	late     map[string]time.Duration // the delay of one kind of call, where it is another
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
	answered map[string]int // calls by key and kind
	lists    int
	onList   func(n int, k *ListedKey) // changes what the n-th list says of the measured key
}

const gateID, ownID, madeID, testPack, testAddress = "KEY-GATE", "KEY-MINE", "KEY-MADE", "lab", "https://identity.example.test"

func newStandIn() *standIn {
	return &standIn{now: time.Date(2026, 12, 1, 8, 0, 30, 0, time.UTC), keys: map[string]bool{gateID: true, ownID: true}, gone: map[string]bool{},
		answered: map[string]int{}, delay: 4 * time.Hour, round: 15 * time.Minute, offSay: "403 InvalidClientTokenId", goneSay: "403 InvalidClientTokenId"}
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

// report is the last use the cloud shows at now: rounded down, and after the
// delay of its kind of call.
func (s *standIn) report(now time.Time) (last time.Time) {
	for _, u := range s.uses {
		delay, own := s.late[u.kind]
		if !own {
			delay = s.delay
		}
		if !s.mute && now.Sub(u.at) >= delay {
			last = u.at.Truncate(s.round).Add(s.extra)
		}
	}
	return last
}

func (s *standIn) List(_ context.Context, signer string) ([]ListedKey, error) {
	if err := s.call("list"); err != nil {
		return nil, err
	}
	s.lists++
	var out []ListedKey
	for id, on := range s.keys {
		k := ListedKey{ID: id, Active: on}
		if id == ownID {
			k.LastUsed = s.report(s.now)
			k.NoUse = k.LastUsed.IsZero()
			if s.onList != nil {
				s.onList(s.lists, &k)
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
	if signer != gateID || id != ownID && id != madeID {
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

func (s *standIn) Answer(_ context.Context, key, kind string) (bool, string, error) {
	what := strings.TrimSpace("answer " + key + " " + kind)
	s.answered[what]++
	if err := s.call(what); err != nil {
		return false, "", err
	}
	if s.keys[key] || s.now.Sub(s.ended) < s.lateGone {
		if key == ownID {
			s.uses = append(s.uses, use{s.now, kind})
		}
		return true, "200", nil
	}
	if s.gone[key] {
		return false, s.goneSay, nil
	}
	return false, s.offSay, nil
}

func subject() Subject[string] {
	return Subject[string]{Pack: testPack, Address: testAddress, Signer: gateID, Key: ownID, SignerID: gateID, KeyID: ownID}
}

func (s *standIn) measure(ctx context.Context) (*Measured, []string, error) {
	return MeasureCloud[string](ctx, s, s, subject())
}

// TestMeasureCloud: the values hold for every use with every kind of call, on
// clouds that report a use at once or late, exactly or rounded, and the signing
// key is the only one left.
func TestMeasureCloud(t *testing.T) {
	for _, tc := range []struct {
		delay, round time.Duration
		late         map[string]time.Duration
	}{
		{delay: 0, round: time.Second},
		{delay: 0, round: time.Minute},
		{delay: 4 * time.Hour, round: 15 * time.Minute},
		{delay: 90 * time.Minute, round: time.Minute},
		{delay: 20 * time.Minute, round: 30 * time.Minute},
		{delay: 10 * time.Minute, round: time.Minute, late: map[string]time.Duration{"storage": 5 * time.Hour}},
		{delay: 10 * time.Minute, round: time.Minute, late: map[string]time.Duration{"machines": 5 * time.Hour}},
		{delay: 10 * time.Minute, round: time.Minute, late: map[string]time.Duration{"identity": 5 * time.Hour}},
	} {
		s := newStandIn()
		s.delay, s.round, s.late, s.lateGone = tc.delay, tc.round, tc.late, 3*time.Minute
		s.goneSay = "401 Unknown"
		start, longest := s.now, tc.delay
		for _, d := range tc.late {
			longest = max(longest, d)
		}
		got, evidence, err := s.measure(context.Background())
		if err != nil {
			t.Fatalf("%v: %v", tc, err)
		}
		if got.OffAnswer != s.offSay || got.DeletedAnswer != s.goneSay || !got.Caller || got.Day != s.now.Format(time.DateOnly) ||
			got.Pack != testPack || got.Address != testAddress || !slices.Equal(got.Calls, Calls) || got.Why(s.now, testPack, testAddress) != "" {
			t.Errorf("%v: %+v", tc, got)
		}
		if got.Delay() < longest || got.Delay() > longest+5*time.Minute || got.Rounding() > tc.round+3*time.Minute {
			t.Errorf("%v: delay %s, rounding %s", tc, got.Delay(), got.Rounding())
		}
		// What the replacement concludes from the record: at any time, no use
		// older than the delay is later than the report with its rounding.
		for now := start.Add(10 * time.Minute); now.Before(s.now); now = now.Add(7 * time.Minute) {
			report := s.report(now)
			for _, u := range s.uses {
				if now.Sub(u.at) > got.Delay() && report.Add(got.Rounding()).Before(u.at) {
					t.Fatalf("%v: at %s the use of %v is not covered", tc, now, u)
				}
			}
		}
		if len(s.keys) != 1 || !s.keys[gateID] || s.made != 1 {
			t.Errorf("%v: left %v", tc, s.keys)
		}
		if want := "off KEY-MINE, on KEY-MINE, off KEY-MINE, delete KEY-MINE, make by KEY-GATE, off KEY-MADE, delete KEY-MADE"; strings.Join(s.changes, ", ") != want {
			t.Errorf("%v: %v", tc, s.changes)
		}
		if evidence[len(evidence)-1] != got.Line() || strings.Contains(strings.Join(evidence, " "), gateID) {
			t.Errorf("%v: %v", tc, evidence)
		}
	}
}

// TestMeasureUnsure: whatever goes wrong, no value comes out, the signing key is
// on and never named in a change, and the measured key works or, once it is
// deleted, is gone.
func TestMeasureUnsure(t *testing.T) {
	lost := errors.New("no answer")
	for name, set := range map[string]func(s *standIn, stop func()){
		"no use is reported":            func(s *standIn, _ func()) { s.mute = true },
		"a report of the future":        func(s *standIn, _ func()) { s.extra = 5 * time.Hour },
		"the cloud reports a day late":  func(s *standIn, _ func()) { s.delay = 30 * time.Hour },
		"storage is a day late":         func(s *standIn, _ func()) { s.late = map[string]time.Duration{"storage": 30 * time.Hour} },
		"a refusal without a code":      func(s *standIn, _ func()) { s.offSay = "403" },
		"a fault instead of a refusal":  func(s *standIn, _ func()) { s.goneSay = "500 ServiceFailure" },
		"an ended key goes on working":  func(s *standIn, _ func()) { s.lateGone = time.Hour },
		"stopped while the key is used": func(s *standIn, stop func()) { s.onSleep = func(n int) { stopAt(n, 20, stop) } },
		"stopped while it rests":        func(s *standIn, stop func()) { s.onSleep = func(n int) { stopAt(n, 200, stop) } },
		"stopped while it is off": func(s *standIn, stop func()) {
			s.hook = func(what string) error {
				if what == "off" {
					stop()
				}
				return nil
			}
		},
		"one kind of call is refused": func(s *standIn, _ func()) {
			s.hook = func(what string) error {
				if what == "answer "+ownID+" machines" {
					return lost
				}
				return nil
			}
		},
		"the list fails for long": func(s *standIn, _ func()) {
			n := 0
			s.hook = func(what string) error {
				if what == "list" {
					if n++; n > 30 && n < 43 {
						return lost
					}
				}
				return nil
			}
		},
		"the answers change": func(s *standIn, _ func()) {
			n := 0
			s.hook = func(string) error {
				n++
				s.offSay = fmt.Sprintf("403 Code%d", n)
				return nil
			}
		},
		"the signing key is refused beside it": func(s *standIn, _ func()) {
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
		if !s.keys[gateID] || !s.keys[ownID] && !s.gone[ownID] || s.gone[ownID] != (name == "a fault instead of a refusal") {
			t.Errorf("%s: left %v, %v", name, s.keys, err)
		}
		if s.keys["KEY-ELSE"] != (name == "someone makes another key") {
			t.Errorf("%s: a key of somebody else: %v", name, s.keys)
		}
		if !strings.Contains(strings.Join(evidence, " "), "the signing key is unchanged") {
			t.Errorf("%s: what is left is not said: %v, %v", name, evidence, err)
		}
		for _, c := range s.changes {
			if strings.HasSuffix(c, " "+gateID) && !strings.HasPrefix(c, "make") || strings.HasSuffix(c, "KEY-ELSE") {
				t.Errorf("%s: %s", name, c)
			}
		}
	}
}

// TestMeasureOldUse: a use from before the run that the cloud reports only while
// the key is measured ends the run before the switch-off: something else uses the
// key. One that a cloud rounds to a little before the run does not.
func TestMeasureOldUse(t *testing.T) {
	for before, stays := range map[time.Duration]bool{72 * time.Hour: true, 2 * time.Hour: true, stepBack + time.Minute: true, 10 * time.Minute: false} {
		s := newStandIn()
		s.delay = 10 * time.Minute
		old := s.now.Add(-before)
		s.onList = func(n int, k *ListedKey) {
			if n > 1 && n < 5 && k.LastUsed.IsZero() {
				k.LastUsed, k.NoUse = old, false
			}
		}
		got, _, err := s.measure(context.Background())
		if s.keys[ownID] != stays || (got == nil) != stays || errors.Is(err, ErrUnsure) != stays || stays && (len(s.changes) != 0 || !strings.Contains(err.Error(), "from before this run")) {
			t.Errorf("a use %s before the run: %+v, %v, changes %v", before, got, err, s.changes)
		}
	}
}

func stopAt(n, at int, stop func()) {
	if n == at {
		stop()
	}
}

// notTheTwo are users that a measurement does not take, with a word of its reason.
var notTheTwo = map[string]struct {
	set func(s *standIn, on *Subject[string])
	say string
}{
	"the only key of its user": {func(s *standIn, _ *Subject[string]) { delete(s.keys, ownID) }, "only one of its user"},
	"the only key, not listed": {func(s *standIn, _ *Subject[string]) { delete(s.keys, gateID) }, "only one of its user"},
	"one key given twice":      {func(_ *standIn, on *Subject[string]) { on.SignerID, on.Signer = ownID, ownID }, "two different keys"},
	"a key without an id":      {func(_ *standIn, on *Subject[string]) { on.KeyID = "" }, "two different keys"},
	"a third key":              {func(s *standIn, _ *Subject[string]) { s.keys["KEY-ELSE"] = true }, "exactly the two"},
	"a third key, off":         {func(s *standIn, _ *Subject[string]) { s.keys["KEY-ELSE"] = false }, "exactly the two"},
	"the signing key is off":   {func(s *standIn, _ *Subject[string]) { s.keys[gateID] = false }, "exactly the two"},
	"the measured key is off":  {func(s *standIn, _ *Subject[string]) { s.keys[ownID] = false }, "exactly the two"},
	"another key beside it":    {func(s *standIn, _ *Subject[string]) { s.keys = map[string]bool{gateID: true, "KEY-ELSE": true} }, "exactly the two"},
	"a last use that is not read": {func(s *standIn, _ *Subject[string]) {
		s.onList = func(n int, k *ListedKey) { k.LastUsed, k.NoUse = time.Time{}, false }
	}, "could not be read"},
	"a key that something used": {func(s *standIn, _ *Subject[string]) {
		s.uses = []use{{s.now.Add(-48 * time.Hour), "storage"}}
	}, "a use of the key"},
}

// TestMeasureRefusesTheKey: a user that does not hold exactly the two given keys,
// or a key that something used, is left as it is: nothing is changed and no call
// is made with either key but the reading of the list.
func TestMeasureRefusesTheKey(t *testing.T) {
	for name, tc := range notTheTwo {
		s, on := newStandIn(), subject()
		tc.set(s, &on)
		got, _, err := MeasureCloud[string](context.Background(), s, s, on)
		if err == nil || got != nil || !strings.Contains(err.Error(), tc.say) || !strings.Contains(err.Error(), "nothing was changed") {
			t.Errorf("%s: %v, %v", name, got, err)
		}
		_, rerr := RehearseCloud[string](context.Background(), s, s, on)
		if rerr == nil || !strings.Contains(rerr.Error(), tc.say) {
			t.Errorf("%s, without a change: %v", name, rerr)
		}
		if len(s.changes) != 0 || len(s.answered) != 0 {
			t.Errorf("%s: changes %v, calls %v", name, s.changes, s.answered)
		}
	}
}

// TestMeasureTouchesNothingElse: a key that the cloud may have made while its
// answer was lost is named and left, and a key that cannot be deleted is named
// for a person.
func TestMeasureTouchesNothingElse(t *testing.T) {
	for _, at := range []string{"before make", "make"} {
		s := newStandIn()
		s.hook = func(what string) error {
			if what == at {
				return errors.New("no answer")
			}
			return nil
		}
		got, _, err := s.measure(context.Background())
		if err == nil || got != nil || len(s.changes) != 5 || s.keys[madeID] != (at == "make") || strings.Contains(err.Error(), "second key") != (at == "make") {
			t.Errorf("%s: %v, %v", at, s.changes, err)
		}
	}
	for from, say := range map[int]string{1: "its id ends in MINE, is switched on", 2: "ends in MADE"} {
		s, n := newStandIn(), 0
		s.hook = func(what string) error {
			if what == "delete" {
				if n++; n >= from {
					return errors.New("refused")
				}
			}
			return nil
		}
		_, evidence, err := s.measure(context.Background())
		if err == nil || !strings.Contains(fmt.Sprint(err, evidence), say) || !s.keys[gateID] || strings.Contains(err.Error(), "by hand") != (from == 2) || s.keys[ownID] != (from == 1) {
			t.Errorf("from delete %d on: %v, %v, left %v", from, err, evidence, s.keys)
		}
	}
}

// TestRehearseCloud: the mode without a change makes each kind of call once,
// signed with the signing key, and leaves the other key without a use; the same
// two keys serve a measurement afterwards.
func TestRehearseCloud(t *testing.T) {
	s := newStandIn()
	evidence, err := RehearseCloud[string](context.Background(), s, s, subject())
	if err != nil || len(s.changes) != 0 || len(s.uses) != 0 || s.sleeps != 0 || strings.Contains(strings.Join(evidence, " "), "measured: {") {
		t.Fatalf("%v, %v, changes %v, uses %v", evidence, err, s.changes, s.uses)
	}
	for _, kind := range append([]string{""}, Calls...) {
		if s.answered[strings.TrimSpace("answer "+gateID+" "+kind)] != 1 {
			t.Errorf("kind %q: %v", kind, s.answered)
		}
	}
	if _, _, err := s.measure(context.Background()); err != nil {
		t.Errorf("the measurement after it: %v", err)
	}
	for _, kind := range Calls {
		s := newStandIn()
		s.hook = func(what string) error {
			if strings.HasSuffix(what, " "+kind) {
				return errors.New("no right")
			}
			return nil
		}
		if _, err := RehearseCloud[string](context.Background(), s, s, subject()); err == nil || !strings.Contains(err.Error(), kind) || len(s.changes) != 0 {
			t.Errorf("%s is refused: %v", kind, err)
		}
	}
}

// TestWhy: a record is believed only whole, in the form this release knows, and
// on the cloud it names.
func TestWhy(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	whole := func() *Measured {
		return &Measured{Version: RecordVersion, Pack: testPack, Address: testAddress, Day: "2026-12-01", Caller: true, Calls: Calls,
			OffAnswer: "403 Off", DeletedAnswer: "401 Gone", LastUseDelaySeconds: 60, LastUseRoundingSeconds: 1}
	}
	if why := whole().Why(now, testPack, testAddress); why != "" {
		t.Fatal(why)
	}
	var none *Measured
	if none.Why(now, testPack, testAddress) == "" {
		t.Error("no record is believed")
	}
	for say, change := range map[string]func(m *Measured){
		"older form":                func(m *Measured) { m.Version = 0 },
		"does not know":             func(m *Measured) { m.Version = RecordVersion + 1 },
		`with the pack "other"`:     func(m *Measured) { m.Pack = "other" },
		`with the pack ""`:          func(m *Measured) { m.Pack = "" },
		`address "https://other"`:   func(m *Measured) { m.Address = "https://other" },
		`address ""`:                func(m *Measured) { m.Address = "" },
		"names no day":              func(m *Measured) { m.Day = "" },
		"has not come":              func(m *Measured) { m.Day = "2026-12-11" },
		"a caller cannot":           func(m *Measured) { m.Caller = false },
		"answers to an ended key":   func(m *Measured) { m.OffAnswer = "403" },
		"reports the last use":      func(m *Measured) { m.LastUseDelaySeconds = 0 },
		"a call of the kind identi": func(m *Measured) { m.Calls = []string{"machines", "storage"} },
		"a call of the kind machin": func(m *Measured) { m.Calls = []string{"identity", "storage"} },
		"a call of the kind storag": func(m *Measured) { m.Calls = []string{"identity", "machines"} },
	} {
		m := whole()
		change(m)
		if why := m.Why(now, testPack, testAddress); !strings.Contains(why, say) {
			t.Errorf("%s: %q", say, why)
		}
	}
	// An installation whose own address is not known fits no record.
	if m := whole(); m.Why(now, testPack, "") == "" {
		t.Error("a record is believed at an address that is not known")
	}
}

// TestMeasureCloud_AnUnreadLastUseKeepsTheKey: the cloud answers every list and
// leaves the last use of the key out of it. That is no proof that nothing else
// uses the key, so the run ends unsure and the key stays as it is.
func TestMeasureCloud_AnUnreadLastUseKeepsTheKey(t *testing.T) {
	for name, unread := range map[string]func(s *standIn, last time.Time) bool{
		"from an hour after the last use on": func(s *standIn, last time.Time) bool { return s.now.Sub(last) > time.Hour },
		"only at the end of the rest":        func(s *standIn, last time.Time) bool { return s.now.Sub(last) > restFor+5*tick },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn()
			s.delay, s.round = 10*time.Minute, time.Minute
			lists := 0
			s.onList = func(_ int, k *ListedKey) {
				if n := len(s.uses); n > 0 && !k.LastUsed.IsZero() && unread(s, s.uses[n-1].at) {
					k.LastUsed, k.NoUse = time.Time{}, false
					lists++
				}
			}
			got, _, err := s.measure(context.Background())
			if lists == 0 {
				t.Fatal("no list left the last use out")
			}
			if s.gone[ownID] || !s.keys[ownID] {
				t.Errorf("the key was ended although its last use was unread in %d lists: %v", lists, s.changes)
			}
			if got != nil || !errors.Is(err, ErrUnsure) {
				t.Errorf("record %v, %v; want no record and %v", got, err, ErrUnsure)
			}
		})
	}
}
