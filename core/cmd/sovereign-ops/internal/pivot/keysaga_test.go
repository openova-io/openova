package pivot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const (
	hour = time.Hour
	day  = 24 * time.Hour
)

var (
	newAK   = newKeyFix["access_key"]
	firstAK = ownKeyFix["access_key"]
	fullRun = "make by first, disable first by new, delete first by new"
)

// TestReplacesItsOwnKey: the whole replacement. Each reader in both regions runs
// on the new key, the first key is switched off only after the time without
// use, deleted only after the days switched off, and the store keeps nothing of
// it but its fingerprint.
func TestReplacesItsOwnKey(t *testing.T) {
	c := newCkWorld(t)
	c.upTo(7)
	replaced := when(c.status()[ckKeyReplacedAt])
	if replaced.IsZero() || c.cloud.has() != "first new" || c.inUse() != newAK || c.state() != ckReplacing {
		t.Fatalf("after step 7: replacedAt %v, the cloud has %s, in use %s, state %s", replaced, c.cloud.has(), c.inUse(), c.state())
	}
	for id, u := range c.up {
		if u.on() != newAK || u.storageOn() != newAK+" "+newAK+" "+newAK {
			t.Errorf("region %s: drivers on %s, object storage on %s", id, u.on(), u.storageOn())
		}
	}
	if len(c.rolls) == 0 || !strings.HasPrefix(c.rolls[0], "roll-storage-nodes --status-configmap self-sovereign-cutover-status --bootstrap-credentials-secret flux-system/cloud-credentials") {
		t.Errorf("the nodes' disk drivers: %q", c.rolls)
	}
	mark := len(c.cloud.log)
	c.until(hour, 3*day, "switched off", func() bool { return c.state() == ckDisabled })
	off := when(c.status()[ckKeyDisabledAt])
	if d := off.Sub(replaced); d < 28*hour || d > 32*hour {
		t.Errorf("switched off %s after the readers moved; the floor is 24 hours and the cloud's delay of 4 hours", d)
	}
	c.settled()
	if d := when(c.status()[ckKeyEndedAt]).Sub(off); d < 7*day || d > 8*day {
		t.Errorf("deleted %s after it was switched off", d)
	}
	if c.cloud.changes() != fullRun || c.cloud.has() != "new" {
		t.Errorf("calls %s; the cloud has %s", c.cloud.changes(), c.cloud.has())
	}
	// Nothing signs with the first key after step 7, but the proof of its end.
	gone := false
	for _, l := range c.cloud.log[mark:] {
		gone = gone || l == "delete first by new"
		if strings.HasSuffix(l, " by first") && (!gone || l != "probe by first") {
			t.Errorf("after every reader moved: %s", l)
		}
	}
	for _, p := range []string{c.ownPath() + "-previous", c.ownPath() + "-minted", c.ownPath() + "-next", BootRecordPath("huawei")} {
		if c.kv[p] != nil {
			t.Errorf("%s is still there", p)
		}
	}
	if c.listed(ckListReplaced) != fpOf(ownKeyFix) || c.listed(ckListShared) != "" || c.status()[ckKeyNotice] != "" {
		t.Errorf("lists: replaced %s, shared %s; notice %s", c.listed(ckListReplaced), c.listed(ckListShared), c.status()[ckKeyNotice])
	}
	own := c.kv[c.ownPath()]
	if own["origin"] != "replaced" || own["shared"] != false || own["fingerprint"] != fpOf(newKeyFix) {
		t.Errorf("the record of the key in use: origin %v, shared %v", own["origin"], own["shared"])
	}
	n := len(c.cloud.log)
	c.now = c.now.Add(hour)
	c.slot()
	c.check()
	if len(c.cloud.log) != n || c.code != 0 {
		t.Errorf("a settled Sovereign asked the cloud again: %v", c.cloud.log[n:])
	}
}

// TestKeyTheSovereignDidNotMakeIsNeverEnded: the key the Sovereign was created
// with, one the owner entered and one whose record does not say where it comes
// from are left by every reader and are never switched off or deleted, however
// long nothing uses them and although only this Sovereign does.
func TestKeyTheSovereignDidNotMakeIsNeverEnded(t *testing.T) {
	for _, origin := range []interface{}{"creation", "owner", nil} {
		for _, way := range []string{"made", "entered"} {
			c := newCkWorld(t)
			c.kv[c.ownPath()]["origin"] = origin
			want, has := "make by first", "first new"
			if way == "entered" {
				c.cloud.names[key3Fix["access_key"]] = "entered"
				c.cloud.keys[key3Fix["access_key"]] = &ckCloudKey{creds: key3Fix, user: "u", made: ckStart}
				c.enter(key3Fix, false)
				want, has = "", "entered first"
			}
			c.until(hour, 3*day, "moved", func() bool { return c.status()[ckKeyReplacedAt] != "" })
			for range 40 {
				c.now = c.now.Add(day)
				c.slot()
				c.check()
			}
			if c.cloud.changes() != want || c.cloud.has() != has || c.inUse() == firstAK {
				t.Errorf("%v, %s: calls %q, the cloud has %s, in use %s", origin, way, c.cloud.changes(), c.cloud.has(), c.inUse())
			}
			if c.notice() != whyStillValid || c.status()[ckKeyShared] != "false" || c.code != 0 {
				t.Errorf("%v, %s: notice %q, shared %s, exit %d %v", origin, way, c.notice(), c.status()[ckKeyShared], c.code, c.err)
			}
		}
	}
}

// TestStopAfterEveryEffect ends the process after every single thing a run does
// outside it, one after the other, and lets the next runs carry on. Every one of
// them ends with the first key replaced, and at no time is a key in use that
// the cloud does not accept (whole). Only an answer that was lost together with
// the process leaves a key nobody knows: it is named to the owner and left.
func TestStopAfterEveryEffect(t *testing.T) {
	c := newCkWorld(t)
	c.settled()
	total := c.effects
	if total < 40 {
		t.Fatalf("a whole replacement has %d effects", total)
	}
	for n := 1; n <= total; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			c := newCkWorld(t)
			c.die = n
			c.until(5*hour, 25*day, "at an end", func() bool {
				return c.state() == ckSettled || c.diedAfter != "" && c.notice() == whyUnconfirmed
			})
			if c.diedAfter == "" {
				t.Fatalf("the process never ended after effect %d", n)
			}
			if c.diedAfter == "cloud make by first" {
				if c.cloud.has() != "first new" || c.inUse() != firstAK || c.state() != ckNoticed || strings.Contains(c.cloud.changes(), "delete") {
					t.Errorf("a lost answer: the cloud has %s, in use %s, state %s, calls %s", c.cloud.has(), c.inUse(), c.state(), c.cloud.changes())
				}
				return
			}
			if c.state() != ckSettled || c.cloud.has() != "new" || c.inUse() != newAK {
				t.Errorf("after %q: state %s, the cloud has %s", c.diedAfter, c.state(), c.cloud.has())
			}
			if strings.Count(c.cloud.changes(), "make") != 1 {
				t.Errorf("after %q: calls %s", c.diedAfter, c.cloud.changes())
			}
		})
	}
}

// TestSharedKeyIsNeverTouched: every way a key counts as shared, and every way
// into the rotation. No call to the cloud is made; a key that counts as shared
// is listed for good and beats a later "no"; a mark that cannot be read lists
// nothing.
func TestSharedKeyIsNeverTouched(t *testing.T) {
	const list, vars = true, false
	for name, k := range map[string]struct {
		set  func(c *ckWorld)
		list bool
	}{
		"the variables say so": {func(c *ckWorld) { c.mark(ownKeyFix, "true") }, list},
		"the record says so":   {func(c *ckWorld) { c.kv[c.ownPath()]["shared"] = true }, list},
		"the list holds it": {func(c *ckWorld) {
			c.kv[c.ownPath()+"-shared"] = map[string]interface{}{"fingerprints": []interface{}{fpOf(ownKeyFix)}}
		}, list},
		"nothing says anything": {func(c *ckWorld) {
			c.mark(bootKey, "false")
			delete(c.kv[c.ownPath()], "shared")
		}, list},
		"the mark is of another key": {func(c *ckWorld) {
			c.mark(bootKey, "false")
			c.kv[c.ownPath()]["fingerprint"] = fpOf(bootKey)
		}, list},
		"the mark is no word": {func(c *ckWorld) { c.mark(ownKeyFix, "maybe") }, vars},
		"the variables are gone": {func(c *ckWorld) {
			v := c.cms["flux-system/sovereign-variables"]
			delete(v, "CLOUD_CREDENTIAL_SHARED")
			c.kv[c.ownPath()]["shared"] = "?"
		}, vars},
		"the list cannot be read": {func(c *ckWorld) {
			c.kv[c.ownPath()+"-shared"] = map[string]interface{}{"fingerprints": "x"}
		}, vars},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCkWorld(t)
			k.set(c)
			c.monthly()
			if c.code != 0 || c.saga().Step != 0 || c.status()[keyRotationError] != "" {
				t.Errorf("the monthly run: exit %d, step %d, %v", c.code, c.saga().Step, c.err)
			}
			for i := 0; i < 3; i++ {
				c.slot()
				c.check()
				c.now = c.now.Add(8 * day)
			}
			if len(c.cloud.log) != 0 {
				t.Fatalf("calls %v", c.cloud.log)
			}
			if c.state() != ckNoticed || c.notice() != whyShared || c.status()[ckKeyShared] != "true" || c.code != 0 {
				t.Errorf("state %s, notice %s, shared %s, exit %d: %v", c.state(), c.notice(), c.status()[ckKeyShared], c.code, c.err)
			}
			if got := c.listed(ckListShared) == fpOf(ownKeyFix); got != k.list {
				t.Errorf("listed as shared: %v", got)
			}
			if !k.list {
				return
			}
			c.mark(ownKeyFix, "false")
			c.kv[c.ownPath()]["shared"], c.kv[c.ownPath()]["fingerprint"] = false, fpOf(ownKeyFix)
			if c.check(); len(c.cloud.log) != 0 || c.notice() != whyShared {
				t.Errorf("a later no beats the list: %v", c.cloud.log)
			}
		})
	}
}

// TestTurnedShared: the mark is read anew before the key is switched off and
// before it is deleted. From the moment it says shared the first key is left,
// switched on, for good, and the Sovereign stays on the new one.
func TestTurnedShared(t *testing.T) {
	for _, step := range []int{7, 8, 9} {
		for _, how := range []string{"list", "variables", "unreadable"} {
			t.Run(fmt.Sprintf("before step %d by the %s", step+1, how), func(t *testing.T) {
				c := newCkWorld(t)
				turn := func() {
					c.onPut = nil
					switch how {
					case "list":
						c.kv[c.ownPath()+"-shared"] = map[string]interface{}{"fingerprints": []interface{}{fpOf(ownKeyFix)}}
					case "variables":
						c.mark(ownKeyFix, "true")
					default:
						c.failGet = func(p string) bool { return strings.HasSuffix(p, "-shared") }
					}
				}
				if step == 8 {
					// In the run that would switch it off, once step 8 is recorded.
					c.onPut = func(path string, data map[string]interface{}) {
						if s, ok := data["step"].(float64); ok && int(s) == 8 {
							turn()
						}
					}
				} else {
					c.upTo(step)
					if step == 9 {
						c.now = c.now.Add(3 * day)
					}
					turn()
				}
				c.until(5*hour, 12*day, "left alone", func() bool { return c.notice() == whyShared })
				if c.cloud.has() != "first new" || c.inUse() != newAK || c.state() != ckNoticed || strings.Contains(c.cloud.changes(), "delete") {
					t.Fatalf("the cloud has %s, in use %s, state %s, calls %s", c.cloud.has(), c.inUse(), c.state(), c.cloud.changes())
				}
				if step < 9 && c.cloud.changes() != "make by first" {
					t.Errorf("a key that was never switched off: %s", c.cloud.changes())
				}
				if step == 9 && c.cloud.changes() != "make by first, disable first by new, enable first by new" {
					t.Errorf("calls %s", c.cloud.changes())
				}
				if c.status()[ckKeyDisabledAt] != "" {
					t.Error("the status says that the key is switched off")
				}
				n := len(c.cloud.log)
				for i := 0; i < 40; i++ {
					c.now = c.now.Add(6 * hour)
					c.slot()
				}
				if len(c.cloud.log) != n {
					t.Errorf("it was not left alone: %v", c.cloud.log[n:])
				}
				if how != "unreadable" {
					return
				}
				// The owner asks for a check once the mark can be read: it goes on.
				c.failGet = nil
				c.check()
				c.settled()
			})
		}
	}
}

// TestMarkOfTheLastMoment: the mark turns between the record before the call
// and the call itself. The call is not made.
func TestMarkOfTheLastMoment(t *testing.T) {
	for _, k := range []struct {
		field string
		calls string
	}{
		{"disableIntentAt", "make by first"},
		{"deleteIntentAt", "make by first, disable first by new, enable first by new"},
	} {
		t.Run(k.field, func(t *testing.T) {
			c := newCkWorld(t)
			c.onPut = func(path string, data map[string]interface{}) {
				if data[k.field] != nil && data["state"] == ckReplacing {
					c.mark(ownKeyFix, "true")
				}
			}
			c.until(5*hour, 20*day, "left alone", func() bool { return c.notice() == whyShared })
			if c.cloud.changes() != k.calls || c.cloud.has() != "first new" || c.listed(ckListShared) != fpOf(ownKeyFix) {
				t.Errorf("calls %s; the cloud has %s; listed %s", c.cloud.changes(), c.cloud.has(), c.listed(ckListShared))
			}
		})
	}
}

// TestLastUse: only a report the cloud can stand behind counts as no use.
func TestLastUse(t *testing.T) {
	first := func(c *ckWorld) *ckCloudKey { return c.cloud.keys[firstAK] }
	for name, k := range map[string]struct {
		set    func(c *ckWorld)
		again  func(c *ckWorld) // before every slot
		notice string
	}{
		"not measured": {set: func(c *ckWorld) { c.cloud.measured = false }, notice: whyUnread},
		"empty":        {set: func(c *ckWorld) { first(c).used, first(c).noTrack = time.Time{}, true }, notice: whyUnread},
		"failed":       {set: func(c *ckWorld) { first(c).unread = "AccessDenied" }, notice: whyUnread},
		"earlier than a call the Sovereign made": {set: func(c *ckWorld) {
			first(c).used, first(c).noTrack = first(c).used.Add(-2*time.Minute), true
		}, notice: whyUnread},
		"used all the time": {again: func(c *ckWorld) { first(c).used = c.now.Add(-hour) }, notice: whyUsed},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCkWorld(t)
			c.upTo(7)
			if k.set != nil {
				k.set(c)
			}
			for end := c.now.Add(9 * day); c.now.Before(end); c.now = c.now.Add(6 * hour) {
				if k.again != nil {
					k.again(c)
				}
				if c.slot(); c.now.Before(end.Add(-3*day)) && c.notice() != "" {
					t.Fatalf("a notice before seven days: %s", c.status()[ckKeyNotice])
				}
			}
			if c.cloud.changes() != "make by first" || c.notice() != k.notice || c.state() != ckReplacing {
				t.Errorf("calls %s, notice %s, state %s", c.cloud.changes(), c.notice(), c.state())
			}
		})
	}

	// The cloud rounds the time down to its minute: a report inside that is one.
	c := newCkWorld(t)
	c.now = c.now.Add(45 * time.Second)
	c.settled()

	// A use inside the time moves the end of the time.
	c = newCkWorld(t)
	c.upTo(7)
	at := when(c.status()[ckKeyReplacedAt]).Add(20 * hour)
	first(c).used = at
	c.upTo(9)
	if d := when(c.status()[ckKeyDisabledAt]).Sub(at); d < 28*hour {
		t.Errorf("switched off %s after a use", d)
	}
}

// TestFloors: neither time can be set below its floor; both can be set longer.
func TestFloors(t *testing.T) {
	c := newCkWorld(t)
	v := c.cms["flux-system/sovereign-variables"]
	v[keyQuietHours], v[keyDisabled] = "1", "0"
	c.settled()
	replaced, off, end := when(c.status()[ckKeyReplacedAt]), when(c.status()[ckKeyDisabledAt]), when(c.status()[ckKeyEndedAt])
	if off.Sub(replaced) < 28*hour || end.Sub(off) < 7*day {
		t.Errorf("switched off after %s, deleted after %s", off.Sub(replaced), end.Sub(off))
	}

	c = newCkWorld(t)
	v = c.cms["flux-system/sovereign-variables"]
	v[keyQuietHours], v[keyDisabled] = "72", "9"
	c.settled()
	replaced, off, end = when(c.status()[ckKeyReplacedAt]), when(c.status()[ckKeyDisabledAt]), when(c.status()[ckKeyEndedAt])
	if off.Sub(replaced) < 76*hour || end.Sub(off) < 9*day {
		t.Errorf("switched off after %s, deleted after %s", off.Sub(replaced), end.Sub(off))
	}

	// A value above the highest is the highest, never the lowest.
	for value, want := range map[string]int{"99999": 999, "99999999999999999999": 999, "-99999999999999999999": 24, "-1": 24, "soon": 24, "": 24, "25": 25} {
		v[keyQuietHours] = value
		if got := (&ckRun{rotationRun: &rotationRun{pivot: &pivot{d: deps{cluster: c.world}}}}).setting(context.Background(), keyQuietHours, quietFloor); got != want {
			t.Errorf("%q is read as %d hours, want %d", value, got, want)
		}
	}
}

// TestGateIsTheSameForEveryRun: without a finished cutover and the Sovereign's
// own custody no run touches anything, and each ends well. The one exception
// switches a key on again.
func TestGateIsTheSameForEveryRun(t *testing.T) {
	for _, gate := range []string{"cutoverComplete", "custodyHolder"} {
		c := newCkWorld(t)
		was := c.status()[gate]
		c.status()[gate] = "false"
		kv := jsonOf(c.kv)
		for _, run := range []func(){c.slot, c.check, c.monthly} {
			if run(); c.code != 0 || c.err != nil {
				t.Errorf("%s: exit %d, %v", gate, c.code, c.err)
			}
		}
		if len(c.cloud.log) != 0 || jsonOf(c.kv) != kv || c.state() != "" {
			t.Errorf("%s: calls %v, state %s", gate, c.cloud.log, c.state())
		}

		c.status()[gate] = was
		c.upTo(9)
		c.status()[gate] = "false"
		c.now = c.now.Add(8 * day)
		if c.slot(); c.code != 0 || c.cloud.has() != "first new" || c.cloud.changes() != "make by first, disable first by new, enable first by new" {
			t.Errorf("%s: exit %d %v, the cloud has %s, calls %s", gate, c.code, c.err, c.cloud.has(), c.cloud.changes())
		}
	}

	// A lost status ConfigMap closes the gate too.
	c := newCkWorld(t)
	c.upTo(9)
	c.now = c.now.Add(8 * day)
	lost := c.cms["catalyst/self-sovereign-cutover-status"]
	delete(c.cms, "catalyst/self-sovereign-cutover-status")
	for i := 0; i < 3; i++ {
		c.slot()
		c.now = c.now.Add(8 * day)
	}
	if c.cloud.has() != "first new" || strings.Contains(c.cloud.changes(), "delete") {
		t.Errorf("a lost status: the cloud has %s, calls %s", c.cloud.has(), c.cloud.changes())
	}
	c.cms["catalyst/self-sovereign-cutover-status"] = lost
	c.settled()
}

// TestReaderFailsWhileSwitchedOff: a reader that lags or that the cloud refuses
// brings the first key back at once, and the time without use starts again; a
// look that fails in another way does so the third time in a row.
func TestReaderFailsWhileSwitchedOff(t *testing.T) {
	enabled := "make by first, disable first by new, enable first by new"
	for name, k := range map[string]struct {
		set, undo func(c *ckWorld)
		runs      int
	}{
		"a driver reports a refusal": {
			func(c *ckWorld) { c.up[peerID].refusedAK = newAK; c.up[peerID].render() },
			func(c *ckWorld) { c.up[peerID].refusedAK = ""; c.up[peerID].render() }, 1},
		"a node signs with the first key": {
			func(c *ckWorld) { c.stuck[peerID] = true; c.up[peerID].cpNodes[peerID+"-cp1"] = pairMark(ownKeyFix) },
			func(c *ckWorld) { c.stuck[peerID] = false }, 1},
		"the secret inputs hold the first key": {
			func(c *ckWorld) {
				c.kv[baseSecretPath] = map[string]interface{}{"value": c.kv[baseSecretPath]["value"]}
				for f, v := range c.kv[baseSecretPath] {
					if s, ok := v.(string); ok {
						c.kv[baseSecretPath][f] = strings.ReplaceAll(s, newKeyFix["secret_key"], ownKeyFix["secret_key"])
					}
				}
			}, nil, 1},
		"the plan fails": {func(c *ckWorld) { c.planExit = 1 }, func(c *ckWorld) { c.planExit = 0 }, 3},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCkWorld(t)
			c.upTo(9)
			c.now = c.now.Add(hour)
			c.sync()
			// The invariant of a run is broken on purpose here: the reader.
			on := c.cloud.keys[firstAK]
			k.set(c)
			for i := 1; i <= k.runs; i++ {
				if on.off = true; i == k.runs {
					break
				}
				c.slotUnchecked()
				if strings.Contains(c.cloud.changes(), "enable") {
					t.Fatalf("switched on after %d looks", i)
				}
				if c.status()[ckKeyNext] != "" {
					t.Error("a pause while the key is switched off")
				}
				c.now = c.now.Add(10 * time.Minute)
			}
			c.slotUnchecked()
			if c.cloud.changes() != enabled || on.off || c.code != ops.ExitTransient || c.status()[keyRotationError] == "" {
				t.Fatalf("calls %s, exit %d: %v", c.cloud.changes(), c.code, c.err)
			}
			at := c.now
			if s := c.saga(); s.Step != 7 || c.state() != ckReplacing || c.status()[ckKeyDisabledAt] != "" || c.inUse() != newAK {
				t.Errorf("step %d, state %s, switched off at %q, in use %s", s.Step, c.state(), c.status()[ckKeyDisabledAt], c.inUse())
			}
			if k.undo == nil {
				return
			}
			k.undo(c)
			c.upTo(9)
			if d := when(c.status()[ckKeyDisabledAt]).Sub(at); d < 28*hour {
				t.Errorf("switched off again %s after it was switched on", d)
			}
		})
	}
}

// slotUnchecked is a slot of a world whose reader is already broken.
func (c *ckWorld) slotUnchecked() {
	c.unchecked = true
	c.slot()
	c.unchecked = false
}

// TestSwitchedOnBySomethingElse: a first key someone switched on again is not
// deleted; its time without use counts again.
func TestSwitchedOnBySomethingElse(t *testing.T) {
	c := newCkWorld(t)
	c.upTo(9)
	c.now = c.now.Add(8 * day)
	c.cloud.keys[firstAK].off = false
	at := c.now
	c.slot()
	if c.cloud.has() != "first new" || c.saga().Step != 7 {
		t.Fatalf("the cloud has %s, step %d", c.cloud.has(), c.saga().Step)
	}
	c.settled()
	if d := when(c.status()[ckKeyEndedAt]).Sub(at); d < 7*day+28*hour {
		t.Errorf("deleted %s after it was switched on", d)
	}
}

// TestDaysCountOnlyWithHealthyReaders: a time without a look, and a record that
// lost the time of the switch-off, start the seven days again.
func TestDaysCountOnlyWithHealthyReaders(t *testing.T) {
	for name, set := range map[string]func(c *ckWorld){
		"no run for days": func(c *ckWorld) { c.now = c.now.Add(6 * day) },
		"the time is lost": func(c *ckWorld) {
			delete(c.kv[c.ownPath()+"-minted"], "disableIntentAt")
		},
	} {
		c := newCkWorld(t)
		c.upTo(9)
		for i := 0; i < 5*4; i++ {
			c.now = c.now.Add(6 * hour)
			c.slot()
		}
		set(c)
		at := c.now
		c.settled()
		if d := when(c.status()[ckKeyEndedAt]).Sub(at); d < 7*day {
			t.Errorf("%s: deleted %s later", name, d)
		}
	}
}

// TestForeignKeys: a key this Sovereign did not record is never touched, and a
// first key of another user is left to its owner.
func TestForeignKeys(t *testing.T) {
	foreign := map[string]string{"access_key": "FOREIGNAK00000009999", "secret_key": "foreign-sk/Fixture+Value=0099"}
	add := func(c *ckWorld) {
		c.cloud.names[foreign["access_key"]] = "foreign"
		c.cloud.keys[foreign["access_key"]] = &ckCloudKey{creds: foreign, user: "u", made: ckStart.Add(-day)}
	}
	t.Run("a second key from the start", func(t *testing.T) {
		c := newCkWorld(t)
		add(c)
		c.slot()
		if c.cloud.changes() != "" || c.notice() != whyLimit || c.state() != ckNoticed {
			t.Errorf("calls %s, notice %s", c.cloud.changes(), c.notice())
		}
		delete(c.cloud.keys, foreign["access_key"])
		c.check()
		c.settled()
	})
	t.Run("a lost answer", func(t *testing.T) {
		c := newCkWorld(t)
		c.cloud.lost["make"] = true
		c.slot()
		if c.code != ops.ExitTransient {
			t.Errorf("exit %d: %v", c.code, c.err)
		}
		c.until(10*time.Minute, day, "told", func() bool { return c.notice() == whyUnconfirmed })
		for i := 0; i < 5; i++ {
			c.now = c.now.Add(day)
			c.slot()
			c.check()
		}
		if c.cloud.changes() != "make by first" || c.cloud.has() != "first new" || c.inUse() != firstAK {
			t.Errorf("calls %s; the cloud has %s", c.cloud.changes(), c.cloud.has())
		}
		var n ckNotice
		must(t, json.Unmarshal([]byte(c.status()[ckKeyNotice]), &n))
		if n.KeyIDEnd != newAK[len(newAK)-4:] || !strings.Contains(n.Detail, "made at 2026-12-06T09:00:00Z") {
			t.Errorf("the notice names %q: %s", n.KeyIDEnd, n.Detail)
		}
		// The owner deletes it in the cloud and asks for a check.
		delete(c.cloud.keys, newAK)
		c.check()
		c.settled()
		if c.cloud.has() != "third" {
			t.Errorf("the cloud has %s", c.cloud.has())
		}
	})
	t.Run("the first key is another user's", func(t *testing.T) {
		for _, step := range []int{7, 8, 9} {
			c := newCkWorld(t)
			c.upTo(max(step, 7))
			if step == 8 {
				c.now = c.now.Add(40 * hour)
			}
			c.cloud.keys[firstAK].user = "other"
			for i := 0; i < 50; i++ {
				c.now = c.now.Add(5 * hour)
				c.slot()
			}
			if strings.Contains(c.cloud.changes(), "delete") || c.notice() != whyStillValid || c.state() != ckNoticed {
				t.Errorf("from step %d: calls %s, notice %s, state %s", step, c.cloud.changes(), c.notice(), c.state())
			}
		}
	})
	t.Run("the first key is gone without a call of this step", func(t *testing.T) {
		c := newCkWorld(t)
		c.upTo(9)
		delete(c.cloud.keys, firstAK)
		c.now = c.now.Add(hour)
		c.slot()
		if c.status()[ckKeyEndedAt] != "" || c.state() == ckSettled || c.notice() != whyStillValid {
			t.Errorf("ended %q, state %s, notice %s", c.status()[ckKeyEndedAt], c.state(), c.notice())
		}
	})
	t.Run("the key in use is not the record's", func(t *testing.T) {
		// Someone wrote the first key back as the key in use, or a third one.
		for _, k := range []struct {
			step int
			is   map[string]string
		}{{7, ownKeyFix}, {9, ownKeyFix}, {7, key3Fix}, {9, key3Fix}} {
			step := k.step
			c := newCkWorld(t)
			c.upTo(step)
			before := c.cloud.changes()
			c.kv[c.ownPath()] = map[string]interface{}{"credentials": ckJSON(k.is), "origin": "creation", "shared": false, "fingerprint": fpOf(k.is)}
			for i := 0; i < 50; i++ {
				c.now = c.now.Add(5 * hour)
				c.slotUnchecked()
			}
			if after := strings.TrimPrefix(c.cloud.changes(), before); strings.Contains(after, "disable") || strings.Contains(after, "delete") {
				t.Errorf("from step %d: %s", step, after)
			}
		}
	})
}

// TestCloudRefusesACall: a missing right, the limit, root and a role session
// change nothing and rest with the reason; "check now" runs again. A cloud that
// does not answer is asked again after a growing pause.
func TestCloudRefusesACall(t *testing.T) {
	for _, k := range []struct {
		verb   string
		code   int
		reason string
	}{
		{"inspect", codeRight, whyRight}, {"inspect", codeIdentity, whyIdentity},
		{"make", codeRight, whyRight}, {"make", codeLimit, whyLimit}, {"disable", codeRight, whyRight},
	} {
		c := newCkWorld(t)
		c.cloud.exit[k.verb] = k.code
		c.until(5*hour, 5*day, "told", func() bool { return c.notice() == k.reason })
		n := len(c.cloud.log)
		c.now = c.now.Add(day)
		if c.slot(); len(c.cloud.log) != n || c.state() != ckNoticed || c.code != 0 {
			t.Errorf("%s %d: asked again: %v, state %s, exit %d", k.verb, k.code, c.cloud.log[n:], c.state(), c.code)
		}
		delete(c.cloud.exit, k.verb)
		c.check()
		c.settled()
	}

	// The delete refused: tried again, with a notice, the key stays off.
	c := newCkWorld(t)
	c.cloud.exit["delete"] = codeRight
	c.until(5*hour, 12*day, "told", func() bool { return c.notice() == whyRight })
	if c.cloud.has() != "first(off) new" || c.saga().DeleteIntentAt != "" {
		t.Errorf("the cloud has %s", c.cloud.has())
	}
	delete(c.cloud.exit, "delete")
	c.settled()

	c = newCkWorld(t)
	c.cloud.exit["inspect"] = 1
	var pauses []string
	for i := 0; i < 8; i++ {
		if c.slot(); c.code != ops.ExitTransient {
			t.Fatalf("exit %d", c.code)
		}
		next := when(c.status()[ckKeyNext])
		pauses = append(pauses, next.Sub(c.now).String())
		n := len(c.cloud.log)
		c.now = next.Add(-time.Minute)
		if c.slot(); len(c.cloud.log) != n {
			t.Error("a run before its time")
		}
		c.now = next
	}
	if got := strings.Join(pauses, " "); got != "10m0s 20m0s 40m0s 1h20m0s 2h40m0s 5h20m0s 6h0m0s 6h0m0s" {
		t.Errorf("the pauses: %s", got)
	}
}

// TestDeleteWithoutAnAnswer: the answer of the delete is lost. The next run
// finds the key gone and its own call recorded, and proves the end. An error
// before the call takes the record of the call back.
func TestDeleteWithoutAnAnswer(t *testing.T) {
	c := newCkWorld(t)
	c.cloud.lost["delete"] = true
	c.settled()
	if c.cloud.changes() != fullRun {
		t.Errorf("calls %s", c.cloud.changes())
	}

	c = newCkWorld(t)
	c.upTo(9)
	c.cloud.before = func(verb string) {
		// The list right before the delete does not come.
		if s := c.saga(); s.DeleteIntentAt != "" && verb == "inspect" {
			c.cloud.exit["inspect"] = 1
		}
	}
	c.until(5*hour, 9*day, "failed", func() bool { return c.cloud.exit["inspect"] != 0 })
	if s := c.saga(); s.DeleteIntentAt != "" {
		t.Fatal("the record says that the delete was called")
	}
	c.cloud.before = nil
	delete(c.cloud.exit, "inspect")
	delete(c.cloud.keys, firstAK) // by someone else
	c.now = c.now.Add(hour)
	if c.slot(); c.status()[ckKeyEndedAt] != "" || c.notice() != whyStillValid {
		t.Errorf("a key someone else deleted counts as ended: notice %s", c.notice())
	}
}

// TestEndIsProvenByTheCloud: a deleted key that the cloud still accepts has not
// ended, and nothing says that it has until the cloud refuses it.
func TestEndIsProvenByTheCloud(t *testing.T) {
	c := newCkWorld(t)
	c.cloud.slowEnd = true
	c.until(5*hour, 60*day, "deleted", func() bool { return c.cloud.gone[firstAK] })
	for i := 0; i < 10; i++ {
		c.slot()
		if c.status()[ckKeyEndedAt] != "" || c.saga().Step >= 10 {
			t.Fatal("the end is recorded though the cloud accepts the key")
		}
		c.now = c.now.Add(hour)
	}
	c.cloud.slowEnd = false
	c.settled()
	if c.cloud.changes() != fullRun {
		t.Errorf("calls %s", c.cloud.changes())
	}
}

// TestNoDeleteWithoutTheSwitchedOffState: a key the list does not show as
// switched off right before the delete is not deleted.
func TestNoDeleteWithoutTheSwitchedOffState(t *testing.T) {
	c := newCkWorld(t)
	c.upTo(9)
	seen := false
	c.cloud.before = func(verb string) {
		if s := c.saga(); s.DeleteIntentAt != "" && verb == "inspect" && !seen {
			seen = true
			c.cloud.keys[firstAK].off = false
		}
	}
	c.until(5*hour, 9*day, "seen", func() bool { return seen })
	if c.cloud.has() != "first new" {
		t.Errorf("the cloud has %s", c.cloud.has())
	}

	// The switch-off itself counts only once the list shows it.
	c = newCkWorld(t)
	c.cloud.idle["disable"] = true
	c.cloud.before = func(string) {
		if at := c.status()[ckKeyDisabledAt]; at != "" {
			t.Errorf("the status says that the key is switched off since %s", at)
		}
	}
	for i := 0; i < 60; i++ {
		c.slot()
		if c.saga().Step >= 9 || c.status()[ckKeyDisabledAt] != "" {
			t.Fatal("step 9 is done though the key is switched on")
		}
		c.now = c.now.Add(hour)
	}
	if !strings.Contains(strings.Join(c.cloud.log, ","), "disable first") {
		t.Error("the switch-off was never asked for")
	}
}

// TestKeyThatCannotBeRecordedIsDeleted: the answer of the make call is in hand
// and the store refuses it: the same process deletes the key it made. So does an
// answer without usable credentials.
func TestKeyThatCannotBeRecordedIsDeleted(t *testing.T) {
	c := newCkWorld(t)
	c.failPut = func(path string, data map[string]interface{}) bool { return data["keyId"] == newAK }
	c.slot()
	if c.cloud.changes() != "make by first, delete new by first" || c.cloud.has() != "first" || c.code != ops.ExitTransient {
		t.Fatalf("calls %s, exit %d", c.cloud.changes(), c.code)
	}
	c.failPut = nil
	c.settled()

	c = newCkWorld(t)
	c.cloud.badMake = true
	if c.slot(); c.cloud.has() != "first" || c.code != ops.ExitTransient {
		t.Errorf("the cloud has %s, exit %d", c.cloud.has(), c.code)
	}
}

// TestNewKeyRefusedByAReader is the compensation: the first key back at every
// reader and every control-plane node, read back there, and only then the new
// key deleted.
func TestNewKeyRefusedByAReader(t *testing.T) {
	taken := func(c *ckWorld) {
		t.Helper()
		c.up[peerID].refusedAK = newAK
		c.until(10*time.Minute, day, "going back", func() bool { return c.saga().Back != "" })
	}
	back := func(c *ckWorld) {
		t.Helper()
		c.until(hour, 2*day, "back", func() bool { return strings.Contains(c.cloud.changes(), "delete new by first") })
		if c.inUse() != firstAK || c.cloud.has() != "first" || c.state() != ckFirst || c.status()[ckKeyReplacedAt] != "" {
			t.Errorf("in use %s, the cloud has %s, state %s", c.inUse(), c.cloud.has(), c.state())
		}
		for id, u := range c.up {
			if u.on() != firstAK || u.cpNodes[id+"-cp1"] != pairMark(ownKeyFix) {
				t.Errorf("region %s is on %s", id, u.on())
			}
		}
	}

	c := newCkWorld(t)
	c.held[peerID] = true // one node that takes the file, and K3s that never takes it
	c.up[peerID].refusedAK = newAK
	c.until(hour, 2*day, "back", func() bool { return strings.Contains(c.cloud.changes(), "delete new by first") })
	back(c)
	// It tries again after its pause, with a new key.
	c.up[peerID].refusedAK, c.held[peerID] = "", false
	c.settled()
	if c.cloud.has() != "third" {
		t.Errorf("the cloud has %s", c.cloud.has())
	}

	// A node whose file is not back on the first pair keeps the new key.
	c = newCkWorld(t)
	c.stuck[selfFix] = true
	c.up[selfFix].cpNodes[selfFix+"-cp1"] = pairMark(newKeyFix)
	taken(c)
	for i := 0; i < 12; i++ {
		c.now = c.now.Add(hour)
		c.slot()
	}
	if c.cloud.has() != "first new" || c.notice() != whyReader {
		t.Fatalf("one node still signs with the new key: the cloud has %s, notice %s", c.cloud.has(), c.notice())
	}
	c.stuck[selfFix] = false
	back(c)

	// So does a node whose K3s was started with the new pair.
	c = newCkWorld(t)
	c.held[peerID] = true
	c.up[peerID].loaded[peerID+"-cp1"] = pairMark(newKeyFix)
	taken(c)
	for i := 0; i < 12; i++ {
		c.now = c.now.Add(hour)
		c.slot()
	}
	if c.up[peerID].cpNodes[peerID+"-cp1"] != pairMark(ownKeyFix) || c.cloud.has() != "first new" || c.notice() != whyReader {
		t.Fatalf("K3s still holds the new key: the cloud has %s, notice %s", c.cloud.has(), c.notice())
	}
	c.held[peerID] = false
	back(c)
}

// TestSnapshotUnitIsAskedAgain: the unit that changes the etcd snapshots' pair
// ends after six hours. Nodes that still lack the pair then are asked under a
// new version, and not before.
func TestSnapshotUnitIsAskedAgain(t *testing.T) {
	c := newCkWorld(t)
	c.failTries = 2
	c.until(hour, day, "given to the nodes", func() bool { return c.saga().CarriedAt != "" })
	if len(c.versionsHad) != 3 {
		t.Errorf("asked %d times: %v", len(c.versionsHad), c.versionsHad)
	}
	if d := when(c.saga().CarriedAt).Sub(ckStart); d < 12*hour {
		t.Errorf("three units in %s", d)
	}
}

// TestNodeStillHoldsTheFirstKey: K3s of a node that was not started since the
// change signs with the first key from memory: the time without use does not
// begin.
func TestNodeStillHoldsTheFirstKey(t *testing.T) {
	c := newCkWorld(t)
	c.held[peerID] = true
	c.upTo(7)
	for i := 0; i < 20; i++ {
		c.now = c.now.Add(6 * hour)
		c.slot()
	}
	if c.cloud.changes() != "make by first" || c.notice() != whyReader || !strings.Contains(c.status()[ckKeyNotice], peerID+"-cp1") {
		t.Fatalf("calls %s, notice %s", c.cloud.changes(), c.status()[ckKeyNotice])
	}
	c.held[peerID] = false
	at := c.now
	c.upTo(9)
	if d := when(c.status()[ckKeyDisabledAt]).Sub(at); d < 28*hour {
		t.Errorf("switched off %s after the node's K3s took the new key", d)
	}
}

// TestBackupsBeforeTheEnd: a region without a whole backup of either kind made
// after the readers moved keeps the first key in use.
func TestBackupsBeforeTheEnd(t *testing.T) {
	for _, place := range []string{selfFix + "/etcd", peerID + "/etcd", selfFix + "/openbao", peerID + "/openbao"} {
		for _, broken := range []bool{false, true} {
			c := newCkWorld(t)
			if c.noBackup = place; broken {
				c.noBackup, c.broken = "", place
			}
			c.upTo(7)
			for i := 0; i < 20; i++ {
				c.now = c.now.Add(6 * hour)
				c.slot()
			}
			if c.cloud.changes() != "make by first" || !strings.Contains(strings.Join(c.ev, " "), "no whole backup") {
				t.Errorf("%s broken=%v: calls %s, evidence %q", place, broken, c.cloud.changes(), c.ev)
			}
			c.noBackup, c.broken = "", ""
			c.settled()
		}
	}
}

// TestNodeDrivers: roll-storage-nodes decides whether the readers are done: 75
// ends the run for a new Pod at once, 1 holds step 7 back.
func TestNodeDrivers(t *testing.T) {
	c := newCkWorld(t)
	c.rollCode = ops.ExitTransient
	c.slot()
	if c.code != ops.ExitTransient || c.status()[ckKeyAttempts] != "" || c.status()[ckKeyNext] != "" || c.status()[keyRotationError] != "" {
		t.Errorf("exit %d, attempts %q, next %q", c.code, c.status()[ckKeyAttempts], c.status()[ckKeyNext])
	}
	c.rollCode = 1
	for i := 0; i < 6; i++ {
		c.now = c.now.Add(hour)
		c.slot()
	}
	if c.status()[ckKeyReplacedAt] != "" || c.notice() != whyReader || c.code != 0 {
		t.Errorf("replacedAt %q, notice %s, exit %d", c.status()[ckKeyReplacedAt], c.notice(), c.code)
	}
	c.rollCode = 0
	c.settled()
}

// TestUnitsAndPlanHoldStepSeven: a unit that is not ready holds the end of the
// move back; a plan that fails three times takes the replacement back.
func TestUnitsAndPlanHoldStepSeven(t *testing.T) {
	c := newCkWorld(t)
	c.up[selfFix].units["unit-a"] = false
	for i := 0; i < 6; i++ {
		c.slot()
		c.now = c.now.Add(hour)
	}
	if c.status()[ckKeyReplacedAt] != "" || c.notice() != whyReader {
		t.Errorf("replacedAt %q, notice %s", c.status()[ckKeyReplacedAt], c.notice())
	}
	c.up[selfFix].units = nil // The API knows no such kind.
	c.upTo(7)

	c = newCkWorld(t)
	c.planExit = 1
	c.until(hour, day, "taken back", func() bool { return strings.Contains(c.cloud.changes(), "delete new by first") })
	if c.inUse() != firstAK || c.cloud.has() != "first" || strings.Contains(c.cloud.changes(), "disable") {
		t.Errorf("in use %s, the cloud has %s", c.inUse(), c.cloud.has())
	}
}

// TestStoreRefusesTheLastRemoval: step 11 stays open until the store has let go
// of the first key.
func TestStoreRefusesTheLastRemoval(t *testing.T) {
	c := newCkWorld(t)
	c.failPut = func(path string, data map[string]interface{}) bool {
		return data == nil && strings.HasSuffix(path, "-previous")
	}
	c.until(5*hour, 12*day, "deleted in the cloud", func() bool { return c.cloud.has() == "new" })
	for i := 0; i < 3; i++ {
		c.now = c.now.Add(7 * hour)
		if c.slot(); c.code != ops.ExitTransient || c.state() == ckSettled {
			t.Fatalf("exit %d, state %s", c.code, c.state())
		}
	}
	c.failPut = nil
	c.settled()
	if c.kv[c.ownPath()+"-previous"] != nil || c.cloud.changes() != fullRun {
		t.Errorf("calls %s", c.cloud.changes())
	}
}

// TestEnteredKey: the key the owner entered takes the same way from step 5 on.
func TestEnteredKey(t *testing.T) {
	cloudKnows := func(c *ckWorld, creds map[string]string, name, user string) {
		c.cloud.names[creds["access_key"]] = name
		c.cloud.keys[creds["access_key"]] = &ckCloudKey{creds: creds, user: user, made: c.now}
	}
	next := func(c *ckWorld) bool { return c.kv[c.ownPath()+"-next"] != nil }

	t.Run("for a key that is shared", func(t *testing.T) {
		c := newCkWorld(t)
		c.mark(ownKeyFix, "true")
		c.slot()
		cloudKnows(c, key3Fix, "entered", "u")
		c.enter(key3Fix, false)
		c.until(hour, day, "moved", func() bool { return c.status()[ckKeyReplacedAt] != "" })
		for i := 0; i < 50; i++ {
			c.now = c.now.Add(6 * hour)
			c.slot()
			c.check()
		}
		if c.cloud.changes() != "" || c.cloud.has() != "entered first" || c.inUse() != key3Fix["access_key"] {
			t.Errorf("calls %s, the cloud has %s", c.cloud.changes(), c.cloud.has())
		}
		if c.state() != ckNoticed || c.notice() != whyShared || c.status()[ckKeyShared] != "false" || next(c) || c.kv[c.ownPath()]["origin"] != "owner" {
			t.Errorf("state %s, notice %s, shared %s, next left %v", c.state(), c.notice(), c.status()[ckKeyShared], next(c))
		}
	})
	t.Run("on a pack without the calls", func(t *testing.T) {
		c := newCkWorld(t)
		c.api("none")
		c.slot()
		if len(c.cloud.log) != 0 || c.notice() != whyNoAPI {
			t.Fatalf("calls %v, notice %s", c.cloud.log, c.notice())
		}
		cloudKnows(c, key3Fix, "entered", "u")
		c.enter(key3Fix, false)
		c.until(hour, day, "moved", func() bool { return c.notice() == whyStillValid })
		c.now = c.now.Add(9 * day)
		if c.check(); c.cloud.changes() != "" || c.status()[ckKeyEndedAt] != "" || c.state() != ckNoticed {
			t.Errorf("calls %s, ended %q", c.cloud.changes(), c.status()[ckKeyEndedAt])
		}
		// The owner deletes it in the cloud's console and asks for a check.
		delete(c.cloud.keys, firstAK)
		if c.check(); c.state() != ckSettled || c.status()[ckKeyEndedAt] == "" || c.listed(ckListReplaced) != fpOf(ownKeyFix) {
			t.Errorf("state %s, ended %q, %v", c.state(), c.status()[ckKeyEndedAt], c.err)
		}
	})
	t.Run("for a key the Sovereign may end", func(t *testing.T) {
		c := newCkWorld(t)
		cloudKnows(c, key3Fix, "entered", "u")
		c.enter(key3Fix, false)
		c.settled()
		if c.cloud.changes() != "disable first by entered, delete first by entered" || c.cloud.has() != "entered" {
			t.Errorf("calls %s, the cloud has %s", c.cloud.changes(), c.cloud.has())
		}
	})
	t.Run("of another user", func(t *testing.T) {
		c := newCkWorld(t)
		cloudKnows(c, key3Fix, "entered", "someone")
		c.enter(key3Fix, false)
		c.until(5*hour, 12*day, "told", func() bool { return c.notice() == whyStillValid })
		if c.cloud.changes() != "" {
			t.Errorf("calls %s", c.cloud.changes())
		}
	})
	t.Run("that the cloud refuses", func(t *testing.T) {
		c := newCkWorld(t)
		c.enter(key3Fix, false)
		c.slot()
		if c.notice() != whyRefused || next(c) || c.inUse() != firstAK || c.kv[c.ownPath()+"-minted"] != nil || c.status()[ckKeyReplacedAt] != "" {
			t.Errorf("notice %s, in use %s, next left %v", c.notice(), c.inUse(), next(c))
		}
	})
	t.Run("that a reader is refused with", func(t *testing.T) {
		c := newCkWorld(t)
		cloudKnows(c, key3Fix, "entered", "u")
		c.up[peerID].refusedAK = key3Fix["access_key"]
		c.enter(key3Fix, false)
		c.until(hour, day, "back", func() bool { return c.notice() == whyRefused })
		if c.cloud.changes() != "" || c.inUse() != firstAK {
			t.Errorf("a key the owner made was ended: %s; in use %s", c.cloud.changes(), c.inUse())
		}
	})
	t.Run("that is the key in use, or was ended before", func(t *testing.T) {
		c := newCkWorld(t)
		c.enter(ownKeyFix, false)
		if c.slot(); c.notice() != whyRefused || next(c) || c.cloud.changes() != "" {
			t.Errorf("notice %s, calls %s", c.notice(), c.cloud.changes())
		}
		c = newCkWorld(t)
		c.settled()
		c.enter(ownKeyFix, false)
		n := len(c.cloud.log)
		if c.slot(); c.notice() != whyRefused || next(c) || len(c.cloud.log) != n {
			t.Errorf("notice %s, calls %v", c.notice(), c.cloud.log[n:])
		}
	})
	t.Run("while a replacement runs", func(t *testing.T) {
		for step := 4; step <= 8; step++ { // 8: inside the time without use
			c := newCkWorld(t)
			if step == 4 {
				// The new key is made and not yet probed.
				c.cloud.exit["probe"] = 1
				c.slot()
				delete(c.cloud.exit, "probe")
			} else {
				c.upTo(min(step, 7))
			}
			if step == 8 {
				c.now = c.now.Add(26 * hour)
			}
			cloudKnows(c, key3Fix, "entered", "u")
			c.enter(key3Fix, false)
			c.settled()
			if got := c.cloud.changes(); got != "make by first, delete new by first, disable first by entered, delete first by entered" || c.inUse() != key3Fix["access_key"] || c.cloud.has() != "entered" {
				t.Errorf("at step %d: calls %s, the cloud has %s", step, got, c.cloud.has())
			}
		}
	})
	t.Run("while the first key is switched off", func(t *testing.T) {
		c := newCkWorld(t)
		c.upTo(9)
		cloudKnows(c, key3Fix, "entered", "u")
		c.enter(key3Fix, false)
		c.now = c.now.Add(hour)
		if c.slot(); c.inUse() != newAK || !next(c) {
			t.Fatalf("in use %s", c.inUse())
		}
		c.until(5*hour, 25*day, "settled", func() bool { return c.state() == ckSettled && c.inUse() == key3Fix["access_key"] })
		if got := c.cloud.changes(); got != fullRun+", disable new by entered, delete new by entered" || c.cloud.has() != "entered" {
			t.Errorf("calls %s, the cloud has %s", got, c.cloud.has())
		}
	})
	t.Run("after one whose old key was left", func(t *testing.T) {
		c := newCkWorld(t)
		c.mark(ownKeyFix, "true")
		cloudKnows(c, newKeyFix, "new", "u")
		c.enter(newKeyFix, false)
		c.until(hour, day, "moved", func() bool { return c.status()[ckKeyReplacedAt] != "" })
		cloudKnows(c, key3Fix, "entered", "u")
		c.enter(key3Fix, false)
		c.until(5*hour, 20*day, "moved", func() bool { return c.inUse() == key3Fix["access_key"] && c.status()[ckKeyReplacedAt] != "" })
		c.now = c.now.Add(12 * day)
		c.slot()
		// The owner entered the second key too: neither old key is ended.
		if c.cloud.changes() != "" || c.cloud.has() != "entered first new" {
			t.Errorf("calls %s, the cloud has %s", c.cloud.changes(), c.cloud.has())
		}
		var n ckNotice
		must(t, json.Unmarshal([]byte(c.status()[ckKeyNotice]), &n))
		if n.Reason != whyStillValid || n.KeyIDEnd != newAK[len(newAK)-4:] || c.state() != ckNoticed {
			t.Errorf("the notice: %s %s, state %s", n.Reason, n.KeyIDEnd, c.state())
		}
	})
	t.Run("in the last step", func(t *testing.T) {
		c := newCkWorld(t)
		cloudKnows(c, key3Fix, "entered", "u")
		c.onPut = func(_ string, data map[string]interface{}) {
			if data["endedAt"] != nil && !next(c) && c.inUse() == newAK {
				c.enter(key3Fix, false)
			}
		}
		c.cloud.keys[key3Fix["access_key"]].user = "v"
		c.until(5*hour, 12*day, "deleted", func() bool { return !strings.Contains(c.cloud.has(), "first") })
		c.until(hour, day, "moved", func() bool { return c.inUse() == key3Fix["access_key"] })
	})
}

// TestMonthlyRun is the table of the existing monthly rotation: it starts a
// replacement or takes an entered key, and carries nothing on.
func TestMonthlyRun(t *testing.T) {
	c := newCkWorld(t)
	c.monthly()
	if c.code != 0 || c.saga().Step != 3 || c.cloud.changes() != "" || c.state() != ckReplacing {
		t.Errorf("not shared: exit %d %v, step %d, calls %s", c.code, c.err, c.saga().Step, c.cloud.changes())
	}
	rec := jsonOf(c.kv[c.ownPath()+"-minted"])
	if c.monthly(); c.code != 0 || jsonOf(c.kv[c.ownPath()+"-minted"]) != rec {
		t.Errorf("an unfinished replacement: exit %d %v", c.code, c.err)
	}
	c.settled()
	// The same Job again asks for nothing; the next month's does.
	c.runAs("credential-rotation-1", false)
	if c.saga().Step != 0 || c.state() != ckSettled {
		t.Errorf("a finished request started again: step %d", c.saga().Step)
	}
	c.monthly()
	if c.saga().Step != 3 || c.saga().FirstKeyID != newAK {
		t.Errorf("the next month: step %d, %v", c.saga().Step, c.err)
	}

	c = newCkWorld(t)
	c.api("none")
	if c.monthly(); c.code != 0 || len(c.cloud.log) != 0 || c.kv[c.ownPath()+"-minted"] != nil || c.status()[keyRotationError] != "" {
		t.Errorf("no call: exit %d, calls %v, error %q", c.code, c.cloud.log, c.status()[keyRotationError])
	}

	c = newCkWorld(t)
	c.mark(ownKeyFix, "true")
	c.enter(key3Fix, false)
	if c.monthly(); c.code != 0 || c.saga().Step != 4 || c.saga().EndBy != ckByNobody {
		t.Errorf("an entered key: exit %d %v, step %d, ended by %s", c.code, c.err, c.saga().Step, c.saga().EndBy)
	}
}

// TestCutoverLeftTwoKeys: a cutover that was handed another key than the one the
// Sovereign was created with goes on from step 6.
func TestCutoverLeftTwoKeys(t *testing.T) {
	for shared, reason := range map[string]string{"false": whyStillValid, "true": whyShared} {
		c := newCkWorld(t)
		c.cloud.keys[bootKey["access_key"]] = &ckCloudKey{creds: bootKey, user: "u", made: ckStart.Add(-day), used: ckStart.Add(-hour)}
		c.kv[BootRecordPath("huawei")] = map[string]interface{}{"credentials": ckJSON(bootKey)}
		c.mark(bootKey, shared)
		c.status()[ckKeyState] = ckReplacing
		c.until(hour, day, "moved", func() bool { return c.status()[ckKeyReplacedAt] != "" })
		if p := c.kv[c.ownPath()+"-previous"]; p != nil && p["shared"] != nil {
			t.Errorf("the record of a key without a mark says shared %v", p["shared"])
		}
		c.now = c.now.Add(12 * day)
		if c.slot(); c.cloud.changes() != "" || c.notice() != reason {
			t.Errorf("shared %s: calls %s, notice %s", shared, c.cloud.changes(), c.notice())
		}
	}
}

// TestOffWaitsForSnapshotFile: after step 7 the file of a control-plane node is
// no longer known to hold the new pair. The first key is not switched off.
func TestOffWaitsForSnapshotFile(t *testing.T) {
	for _, mark := range []string{"changing", "", pairMark(ownKeyFix)} {
		c := newCkWorld(t)
		c.upTo(7)
		c.stuck[peerID], c.unchecked = true, true
		c.up[peerID].cpNodes[peerID+"-cp1"] = mark
		for i := 0; i < 20; i++ {
			c.now = c.now.Add(6 * hour)
			c.slot()
		}
		if c.cloud.changes() != "make by first" {
			t.Errorf("a node says %q: calls %s", mark, c.cloud.changes())
		}
		c.stuck[peerID], c.unchecked = false, false
		c.settled()
	}
}
