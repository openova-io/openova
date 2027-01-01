package pivot

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bucket"
)

// The two promises of the replacement that outlast any single step: a key that
// is marked as shared is neither switched off nor deleted, and no step takes the
// last key that works away from the store or from a reader.

func (c *ckWorld) knows(creds map[string]string, name, user string) {
	c.cloud.names[creds["access_key"]] = name
	c.cloud.keys[creds["access_key"]] = &ckCloudKey{creds: creds, user: user, made: c.now}
}

// say is what the console's routes do: a fingerprint into one lasting list.
func (c *ckWorld) say(name string, creds map[string]string) {
	path, next := c.ownPath()+"-shared", map[string]interface{}{}
	for k, v := range c.kv[path] {
		next[k] = v
	}
	next[name] = []interface{}{fpOf(creds)}
	c.kv[path] = next
	c.versions[path]++
}

// slots runs n scheduled runs with a gap before each.
func (c *ckWorld) slots(n int, gap time.Duration) {
	for i := 0; i < n; i++ {
		c.now = c.now.Add(gap)
		c.slot()
	}
}

func (c *ckWorld) works(ak string) bool { k := c.cloud.keys[ak]; return k != nil && !k.off }

// TestMarkedWhileSwitchedOff: a mark on a key that is switched off switches it
// on again in the next run, not after the days without a reader that misses it.
func TestMarkedWhileSwitchedOff(t *testing.T) {
	t.Parallel()
	c := ckWorldAt(t, 9)
	c.now = c.now.Add(10 * time.Minute)
	c.say(ckListShared, ownKeyFix)
	if c.check(); !c.works(firstAK) || c.notice() != whyShared || c.status()[ckKeyDisabledAt] != "" {
		t.Errorf("the cloud has %s, notice %s, off since %q", c.cloud.has(), c.notice(), c.status()[ckKeyDisabledAt])
	}
	if c.slots(90, 6*hour); c.cloud.changes() != "make by first, disable first by new, enable first by new" {
		t.Errorf("calls %s", c.cloud.changes())
	}
}

// TestMarkInsideTheSwitchOff: the mark comes after the last reading and before
// the cloud's answer, which may be lost.
func TestMarkInsideTheSwitchOff(t *testing.T) {
	t.Parallel()
	for _, lost := range []bool{false, true} {
		c := newCkWorld(t)
		c.cloud.lost["disable"] = lost
		if !lost {
			delete(c.cloud.lost, "disable")
		}
		c.cloud.before = func(verb string) {
			if verb == "disable" {
				c.say(ckListShared, ownKeyFix)
			}
		}
		c.until(hour, 3*day, "switched off", func() bool { return strings.Contains(c.cloud.changes(), "disable") })
		if lost {
			c.slots(1, 10*time.Minute)
		}
		if !c.works(firstAK) || c.notice() != whyShared {
			t.Errorf("answer lost %v: the cloud has %s, notice %s, %v", lost, c.cloud.has(), c.notice(), c.err)
		}
	}
}

// TestNewKeyMarkedShared: the way back leaves a new key whose owner marked it.
func TestNewKeyMarkedShared(t *testing.T) {
	t.Parallel()
	for _, measured := range []bool{true, false} {
		t.Run(fmt.Sprintf("the owner enters a key, measured %v", measured), func(t *testing.T) {
			c := newCkWorld(t)
			if !measured {
				c.unmeasured()
			}
			c.upTo(7)
			if !measured {
				c.slots(24, day)
			}
			c.say(ckListShared, newKeyFix)
			c.check()
			c.knows(key3Fix, "entered", "someone")
			c.enter(key3Fix, false)
			c.slots(30, hour)
			if !c.works(newAK) || strings.Contains(c.cloud.changes(), "delete new") {
				t.Errorf("a key marked shared was deleted: %s; the cloud has %s", c.cloud.changes(), c.cloud.has())
			}
			if c.inUse() != key3Fix["access_key"] {
				t.Errorf("in use %s, notice %s, %v", c.cloud.name(c.inUse()), c.notice(), c.err)
			}
			named := false
			for _, l := range c.saga().Left {
				named = named || l.Reason == whyShared && l.KeyIDEnd == keyEnd(newAK)
			}
			if !named {
				t.Errorf("the key left valid is named nowhere: %v", c.saga().Left)
			}
		})
	}
	t.Run("a reader is refused", func(t *testing.T) {
		c := newCkWorld(t)
		c.up[peerID].refusedAK = newAK
		c.onPut = func(_ string, data map[string]interface{}) {
			if data["back"] != nil {
				c.onPut = nil
				c.say(ckListShared, newKeyFix)
			}
		}
		c.until(10*time.Minute, day, "marked", func() bool { return c.onPut == nil })
		c.slots(48, hour)
		if !c.works(newAK) || c.inUse() != firstAK {
			t.Errorf("calls %s, in use %s", c.cloud.changes(), c.cloud.name(c.inUse()))
		}
		// The user is at the cloud's limit now; nobody is told to delete the key.
		if c.notice() != whyLimit || !strings.Contains(c.status()[ckKeyNotice], keyEnd(newAK)) {
			t.Errorf("notice %s", c.status()[ckKeyNotice])
		}
	})
	t.Run("an entered key, marked, then another one", func(t *testing.T) {
		c := newCkWorld(t)
		c.knows(newKeyFix, "new", "u")
		c.enter(newKeyFix, false)
		c.upTo(6)
		c.say(ckListShared, newKeyFix)
		c.knows(key3Fix, "entered", "u")
		c.enter(key3Fix, false)
		c.until(hour, 3*day, "on the third key", func() bool { return c.inUse() == key3Fix["access_key"] })
		if l := c.saga().Left; len(l) != 1 || l[0].Reason != whyShared {
			t.Errorf("left %v", l)
		}
	})
}

// TestNoticeAfterTheMark: whoever marks the old key is not told any more that it
// may be deleted, whoever was to end it.
func TestNoticeAfterTheMark(t *testing.T) {
	t.Parallel()
	for _, api := range []string{"caller", "none"} {
		c := newCkWorld(t)
		c.unmeasured()
		before := whyUnmeasured
		if api == "none" {
			c.api(api)
			before = whyStillValid
			c.knows(newKeyFix, "new", "u")
			c.enter(newKeyFix, false)
		}
		c.upTo(7)
		if c.slots(36, 6*hour); c.notice() != before {
			t.Fatalf("api %s: notice %s", api, c.notice())
		}
		c.say(ckListShared, ownKeyFix)
		if c.check(); c.notice() != whyShared {
			t.Errorf("api %s: notice %s after the mark", api, c.notice())
		}
		if c.slots(120, 6*hour); c.notice() != whyShared || !c.works(firstAK) {
			t.Errorf("api %s: 30 days after the mark: notice %s, calls %s", api, c.notice(), c.cloud.changes())
		}
	}
}

// TestUnreadableUse: a cloud whose report of a last use counts as no answer never
// loses a key to a guess; the owner's word ends it, and only without a use.
func TestUnreadableUse(t *testing.T) {
	t.Parallel()
	t.Run("nobody says anything", func(t *testing.T) {
		c := newCkWorld(t)
		c.cloud.keys[firstAK].unread = "AccessDenied"
		for i := 0; i < 90*4; i++ {
			c.slot()
			switch i % 7 {
			case 2:
				c.check()
			case 4:
				c.monthly()
			}
			c.now = c.now.Add(6 * hour)
		}
		if c.cloud.changes() != "make by first" || c.notice() != whyUnread {
			t.Errorf("calls %s, notice %s", c.cloud.changes(), c.notice())
		}
	})
	told := func(t *testing.T) *ckWorld {
		c := ckPrepared(t, "the owner is told that the use is not read", func(c *ckWorld) {
			c.cloud.keys[firstAK].unread = "AccessDenied"
			c.upTo(7)
			c.until(6*hour, 9*day, "told", func() bool { return c.notice() == whyUnread })
		})
		return c
	}
	t.Run("the owner says that nothing else uses it", func(t *testing.T) {
		c := told(t)
		c.say(ckListUnused, ownKeyFix)
		if c.check(); c.works(firstAK) {
			t.Fatalf("not switched off: notice %s, %v", c.notice(), c.ev)
		}
		if c.slots(6*4, 6*hour); !strings.HasSuffix(c.cloud.changes(), "disable first by new") {
			t.Fatalf("deleted before seven days: %s", c.cloud.changes())
		}
		c.settled()
		if c.cloud.changes() != fullRun || c.cloud.has() != "new" {
			t.Errorf("calls %s", c.cloud.changes())
		}
	})
	t.Run("the cloud reports a use", func(t *testing.T) {
		c := told(t)
		c.say(ckListUnused, ownKeyFix)
		for i := 0; i < 40; i++ {
			c.cloud.keys[firstAK].used = c.now
			c.slots(1, 6*hour)
		}
		if !c.works(firstAK) || c.notice() != whyUsed {
			t.Errorf("calls %s, notice %s", c.cloud.changes(), c.notice())
		}
	})
	t.Run("the mark wins", func(t *testing.T) {
		c := told(t)
		c.say(ckListUnused, ownKeyFix)
		c.say(ckListShared, ownKeyFix)
		c.check()
		if c.slots(60, 6*hour); c.cloud.changes() != "make by first" || c.notice() != whyShared {
			t.Errorf("calls %s, notice %s", c.cloud.changes(), c.notice())
		}
	})
}

// TestMistypedKeyInAReplacement: an entered key the cloud refuses is taken out
// before any key in use is touched, its owner is told, and the replacement goes
// on to its end.
func TestMistypedKeyInAReplacement(t *testing.T) {
	t.Parallel()
	for step := 3; step <= 7; step++ {
		var c *ckWorld
		if step == 3 {
			c = newCkWorld(t)
			c.monthly() // records the replacement and makes nothing
		} else {
			c = ckWorldAt(t, step)
		}
		c.enter(key3Fix, false)
		c.slots(1, 10*time.Minute)
		if c.kv[c.ownPath()+"-next"] != nil || c.notice() != whyRefused || !strings.Contains(c.status()[ckKeyNotice], keyEnd(key3Fix["access_key"])) || c.saga().Back != "" {
			t.Errorf("step %d: notice %s, back %q", step, c.status()[ckKeyNotice], c.saga().Back)
		}
		c.settled()
		if c.cloud.changes() != fullRun || c.inUse() != newAK {
			t.Errorf("step %d: calls %s", step, c.cloud.changes())
		}
	}
	// Beside an old key that is its owner's to end, the key in use stays too.
	c := newCkWorld(t)
	c.mark(ownKeyFix, "true")
	c.knows(newKeyFix, "new", "u")
	c.enter(newKeyFix, false)
	c.upTo(7)
	c.enter(key3Fix, false)
	if c.slots(1, hour); c.inUse() != newAK || c.saga().Step < 7 || c.kv[c.ownPath()+"-next"] != nil {
		t.Errorf("in use %s, step %d", c.cloud.name(c.inUse()), c.saga().Step)
	}
}

// TestStopOnTheWayBack ends the process after every effect of a way back.
func TestStopOnTheWayBack(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T) *ckWorld {
		c := ckWorldAt(t, 7)
		c.knows(key3Fix, "entered", "u")
		c.enter(key3Fix, false)
		c.effects = 0
		return c
	}
	c := start(t)
	c.settled()
	for n := 1; n <= c.effects; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			c := start(t)
			c.die = n
			c.settled()
			if c.cloud.has() != "entered" || c.inUse() != key3Fix["access_key"] {
				t.Errorf("after %q: the cloud has %s, in use %s", c.diedAfter, c.cloud.has(), c.cloud.name(c.inUse()))
			}
		})
	}
}

// TestStoreLosesAnAnswer: every write the store takes and whose answer is lost.
func TestStoreLosesAnAnswer(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, n int) (*ckWorld, int) {
		c, i := newCkWorld(t), 0
		c.failPut = func(path string, data map[string]interface{}) bool {
			if data == nil {
				return false
			}
			if i++; i != n {
				return false
			}
			must(c.t, c.world.put(context.Background(), path, data))
			return true
		}
		c.settled()
		return c, i
	}
	_, total := run(t, 0)
	for n := 1; n <= total; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			if c, _ := run(t, n); len(c.cloud.keys) != 1 || !c.works(c.inUse()) {
				t.Errorf("the cloud has %s, calls %s", c.cloud.has(), c.cloud.changes())
			}
		})
	}
}

// ownStorage gives the object storage a key of its own, as another pack does.
func (c *ckWorld) ownStorage() {
	c.opts.bucket = func(_, _, name, _, _ string) bucket.Reader { return ckBucket{c, strings.TrimPrefix(name, "bucket-")} }
	c.packs["huawei"]["main.tf"] = storageLine.ReplaceAllStringFunc(huaweiPack(c.t).storage, func(l string) string {
		return strings.ReplaceAll(strings.ReplaceAll(l, "var.huawei_access_key", "x_key.obj.id"), "var.huawei_secret_key", "x_key.obj.secret")
	})
}

// readerKeys are the keys the readers take from the cluster's Secrets.
func (c *ckWorld) readerKeys() []string {
	out := []string{c.inUse()}
	for _, id := range []string{selfFix, peerID} {
		out = append(out, c.up[id].data[bringUpSecret]["huawei-ak"], c.up[id].data["kube-system/vpc-podcidr-route-reconciler-credentials"]["HW_AK"])
	}
	return out
}

// holds tells whether any entry of the store holds the text.
func (c *ckWorld) holds(text string) bool {
	var in func(v interface{}) bool
	in = func(v interface{}) bool {
		switch v := v.(type) {
		case string:
			return strings.Contains(v, text)
		case map[string]interface{}:
			for _, e := range v {
				if in(e) {
					return true
				}
			}
			return false
		case map[string]string:
			for _, e := range v {
				if strings.Contains(e, text) {
					return true
				}
			}
			return false
		}
		return strings.Contains(jsonOf(v), text)
	}
	for _, rec := range c.kv {
		if in(rec) {
			return true
		}
	}
	return false
}

// lasting is the promise at one moment: where the cloud still accepts a key that
// the store held once, which had collects, the store holds such a key, and a
// reader on a key that does not work is being moved to one that does.
func (c *ckWorld) lasting(what string, had map[string]bool) {
	held, lost := 0, ""
	for ak, k := range c.cloud.keys {
		switch {
		case !c.works(ak):
		case c.holds(k.creds["secret_key"]):
			had[ak] = true
			held++
		case had[ak]:
			lost += " " + c.cloud.name(ak)
		}
	}
	if held == 0 {
		if lost != "" {
			c.t.Errorf("after %q: the store holds no key that works and lost%s", what, lost)
		}
		return
	}
	for _, ak := range c.readerKeys() {
		moving := c.saga().State == ckReplacing && !c.saga().Rest || c.kv[c.ownPath()+"-next"] != nil
		if !c.works(ak) && !moving {
			c.t.Errorf("after %q: a reader holds %s, which does not work, and nothing moves it; the cloud has %s", what, c.cloud.name(ak), c.cloud.has())
		}
	}
}

// TestAWorkingKeyStays lets the first key end at the cloud after every single
// effect of a way back, alone or together with the end of the process at that
// effect or at the next one, for every kind of key the owner may have entered.
func TestAWorkingKeyStays(t *testing.T) {
	t.Parallel()
	entered := []string{"another key", "a mistyped one after it", "none"}
	start := func(t *testing.T, kind string, own bool) *ckWorld {
		step := 7
		if kind == "none" {
			step = 0
		}
		c := ckPrepared(t, fmt.Sprintf("step %d, own storage key %v", step, own), func(c *ckWorld) {
			if own {
				c.ownStorage()
			}
			if step > 0 {
				c.upTo(step)
			}
		})
		if own {
			c.ownStorage() // the calls are of this world
		}
		// whole asks for more than can be true once the first key has ended.
		c.unchecked = true
		if kind == "none" {
			c.up[peerID].refusedAK = newAK // the way back begins by itself
			return c
		}
		c.knows(key3Fix, "entered", "u")
		c.enter(key3Fix, false)
		if kind != entered[0] {
			c.onPut = func(_ string, data map[string]interface{}) {
				if data["back"] != nil {
					c.onPut = nil
					delete(c.cloud.keys, key3Fix["access_key"])
				}
			}
		}
		return c
	}
	for _, kind := range entered {
		for _, own := range []bool{false, true} {
			c := start(t, kind, own)
			c.effects = 0
			c.slots(6, hour)
			for n := 1; n <= c.effects; n++ {
				for stop := 0; stop <= 2; stop++ {
					t.Run(fmt.Sprintf("%s, own storage key %v, effect %d, stop %d", kind, own, n, stop), func(t *testing.T) {
						t.Parallel()
						c := start(t, kind, own)
						if c.effects = 0; stop > 0 {
							c.die = n + stop - 1
						}
						at, had := "", map[string]bool{}
						c.each = func(what string) {
							if c.effects == n {
								delete(c.cloud.keys, firstAK)
								c.cloud.gone[firstAK], at = true, what
								c.up[peerID].refusedAK = ""
							}
							c.lasting(what, had)
						}
						// unnamed is a working key of this Sovereign that nothing uses or names.
						unnamed := func() bool {
							return c.works(newAK) && c.inUse() != newAK && !strings.Contains(c.status()[ckKeyNotice], keyEnd(newAK))
						}
						// Three runs in a row with nothing left to move or to say are the end.
						for run, calm := 0, 0; run < 48 && calm < 3; run++ {
							c.slots(1, hour)
							calm++
							if s := c.saga(); at == "" || s.Back != "" || s.Step > 0 && s.Step < 7 || !c.works(c.inUse()) || unnamed() {
								calm = 0
							}
							for _, ak := range c.readerKeys() {
								if !c.works(ak) {
									calm = 0
								}
							}
						}
						c.effects = -1 << 30
						c.lasting("the end", had)
						left := false
						for ak := range had {
							left = left || c.works(ak)
						}
						if !left {
							return // The new key was deleted or not yet made, and none was entered.
						}
						for _, ak := range c.readerKeys() {
							if !c.works(ak) {
								t.Fatalf("the first key ended after %q, the process after %q: a reader holds %s, the cloud has %s, notice %s, %v",
									at, c.diedAfter, c.cloud.name(ak), c.cloud.has(), c.notice(), c.err)
							}
						}
						c.paired()
						if unnamed() {
							t.Errorf("the key this Sovereign made works, is not in use and is named nowhere: %s", c.status()[ckKeyNotice])
						}
					})
				}
			}
		}
	}
}

// TestTheFirstKeyEndsWhileAnEnteredOneGoesBack: the record's copy of the owner's
// key is the only one, and the owner's key is not deleted, so nothing but the
// probe before the end of the way back keeps it.
func TestTheFirstKeyEndsWhileAnEnteredOneGoesBack(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T) *ckWorld {
		c := newCkWorld(t)
		c.unchecked = true
		c.knows(newKeyFix, "new", "u")
		c.enter(newKeyFix, false)
		c.up[peerID].refusedAK = newAK
		return c
	}
	c, ended := start(t), 0
	c.effects = 0
	c.slots(6, hour)
	for n := 1; n <= c.effects; n++ {
		c := start(t)
		c.effects = 0
		judged, late, at := false, false, ""
		c.each = func(what string) {
			// After the probe two writes follow before the copy goes: the first key
			// in "-previous" is removed and the record notes what is left.
			late = late || c.saga().Back != "" && what == "remove "+c.ownPath()+"-previous"
			if c.effects != n {
				return
			}
			at, judged = what, !late && c.saga().Back != "" && len(c.saga().Credentials) > 0
			delete(c.cloud.keys, firstAK)
			c.cloud.gone[firstAK], c.up[peerID].refusedAK = true, ""
		}
		c.slots(48, hour)
		if !judged {
			continue
		}
		ended++
		for _, ak := range c.readerKeys() {
			if ak != newAK {
				t.Errorf("effect %d, %q: a reader holds %s, notice %s, %v", n, at, c.cloud.name(ak), c.notice(), c.err)
			}
		}
	}
	if ended == 0 {
		t.Error("the way back was never met")
	}
}

// TestNoKeyWorks: with both keys refused the owner is asked for one, and the one
// entered then is taken although the first key can never go back.
func TestNoKeyWorks(t *testing.T) {
	t.Parallel()
	c := newCkWorld(t)
	c.up[peerID].refusedAK = newAK
	c.unchecked = true
	c.onPut = func(_ string, data map[string]interface{}) {
		if data["back"] != nil {
			delete(c.cloud.keys, firstAK)
			delete(c.cloud.keys, newAK)
		}
	}
	c.until(10*time.Minute, day, "told", func() bool { return c.notice() == whyNoKey })
	c.onPut, c.up[peerID].refusedAK = nil, ""
	c.enter(key3Fix, false) // mistyped
	if c.slots(1, hour); c.notice() != whyNoKey || c.kv[c.ownPath()+"-next"] != nil {
		t.Errorf("notice %s", c.notice())
	}
	c.knows(key3Fix, "entered", "u")
	c.enter(key3Fix, false)
	c.slots(6, hour)
	for _, ak := range c.readerKeys() {
		if ak != key3Fix["access_key"] {
			t.Errorf("a reader holds %s, %v", c.cloud.name(ak), c.err)
		}
	}
}

// TestOvertakenRun: a run whose Lease ended while it rolled the nodes, or in the
// moment before a write of the record, comes back to a record that another run
// wrote, and stops.
func TestOvertakenRun(t *testing.T) {
	t.Parallel()
	for _, where := range []string{"in the roll", "before a write"} {
		t.Run(where, func(t *testing.T) {
			c, nested, rec := newCkWorld(t), false, ""
			c.unchecked = true
			overtake := func() {
				if nested || c.saga().Step != 6 || c.saga().MovedAt == "" {
					return
				}
				nested = true
				c.now = c.now.Add(50 * time.Minute) // longer than the Lease of 38 minutes
				c.knows(key3Fix, "entered", "u")
				c.enter(key3Fix, false)
				for i := 0; i < 3; i++ {
					c.check()
					c.now = c.now.Add(11 * time.Minute)
				}
				rec = jsonOf(c.kv[c.ownPath()+"-minted"])
			}
			if where == "in the roll" {
				roll := c.opts.roll
				c.opts.roll = func(ctx context.Context, args []string) (int, string, error) {
					overtake()
					return roll(ctx, args)
				}
			} else {
				c.paused = func(path string) {
					if path == c.ownPath()+"-minted" {
						overtake()
					}
				}
			}
			c.slot()
			if !nested || c.saga().KeyID == "" || jsonOf(c.kv[c.ownPath()+"-minted"]) != rec {
				t.Fatalf("the overtaken run wrote the record (overtaken %v): %v", nested, c.err)
			}
			c.unchecked = false
			c.until(hour, 30*day, "settled", func() bool { return c.state() == ckSettled })
			if c.inUse() != key3Fix["access_key"] || c.cloud.has() != "entered" {
				t.Errorf("in use %s, the cloud has %s", c.cloud.name(c.inUse()), c.cloud.has())
			}
		})
	}
}

// noticed is the notice as the console reads it.
func (c *ckWorld) noticed() ckNotice {
	var n ckNotice
	_ = json.Unmarshal([]byte(c.status()[ckKeyNotice]), &n)
	return n
}

// TestFirstKeyMarkedAnywhere: the owner marks the first key at every single
// effect of a whole replacement, alone or with the end of the process there or
// at the next effect. As long as the key exists it goes on working.
func TestFirstKeyMarkedAnywhere(t *testing.T) {
	t.Parallel()
	c := newCkWorld(t)
	c.unchecked, c.effects = true, 0
	c.until(5*hour, 20*day, "settled", func() bool { return c.state() == ckSettled })
	total := c.effects
	if total < 50 {
		t.Fatalf("a whole replacement has %d effects", total)
	}
	for n := 1; n <= total; n++ {
		for stop := 0; stop <= 2; stop++ {
			t.Run(fmt.Sprintf("effect %d, stop %d", n, stop), func(t *testing.T) {
				t.Parallel()
				c := newCkWorld(t)
				c.unchecked, c.effects = true, 0
				if stop > 0 {
					c.die = n + stop - 1
				}
				at, gone, offFor := "", false, time.Duration(0)
				c.each = func(what string) {
					if c.effects == n && at == "" {
						at, gone = what, c.cloud.keys[firstAK] == nil
						c.say(ckListShared, ownKeyFix)
					}
				}
				for i := 0; i < 100 && at == ""; i++ {
					c.slot()
					if at == "" {
						c.now = c.now.Add(5 * hour)
					}
				}
				if at == "" {
					t.Fatal("the effect did not come")
				}
				if gone {
					return
				}
				// Ten slots of the CronJob, then longer than the quiet time and the
				// seven days together. A record that leaves the key to nobody is the
				// end of it: a few slots show that it stays so.
				for i, rest := 0, 55; i < rest; i++ {
					gap := 10 * time.Minute
					if s := c.saga(); c.notice() == whyShared && (s.KeyID == "" || s.EndBy == ckByNobody && s.Rest) {
						rest = min(rest, i+4)
						gap = 5 * hour
					} else if i >= 10 {
						gap = 5 * hour
					}
					if k := c.cloud.keys[firstAK]; k != nil && k.off {
						offFor += gap
					}
					c.slots(1, gap)
				}
				if !c.works(firstAK) || offFor > 50*time.Minute {
					t.Errorf("marked after %q: works %v, off for %s, calls %s, notice %s, %v", at, c.works(firstAK), offFor, c.cloud.changes(), c.notice(), c.err)
				}
			})
		}
	}
}

// TestEnteredSharedKeyIsLeft: the owner enters a key and says that something
// else uses it, the run ends after any of its effects, and the owner enters
// another key. What he said of the first one stays: no notice says that the
// cloud's user may end it.
func TestEnteredSharedKeyIsLeft(t *testing.T) {
	t.Parallel()
	for _, api := range []string{"caller", "none"} {
		left := 0
		for n := 1; n <= 12; n++ {
			c := newCkWorld(t)
			c.unchecked = true
			c.api(api)
			c.knows(newKeyFix, "new", "u")
			c.enter(newKeyFix, true)
			c.effects, c.die = 0, n
			c.slots(1, 10*time.Minute)
			after := c.diedAfter
			c.knows(key3Fix, "entered", "u")
			c.enter(key3Fix, false)
			for i := 0; i < 60; i++ {
				gap := hour
				if i >= 12 {
					gap = 8 * hour
				}
				c.slots(1, gap)
				if o := c.noticed(); o.KeyIDEnd == keyEnd(newAK) && o.Reason != whyShared {
					t.Errorf("api %s, ended after %q: the notice of the key that something else uses says %s", api, after, o.Reason)
					break
				}
			}
			for _, l := range c.saga().Left {
				if l.KeyIDEnd == keyEnd(newAK) && l.Reason == whyShared && l.Fingerprint == fpOf(newKeyFix) {
					left++
				}
			}
			if !c.works(newAK) || c.inUse() != key3Fix["access_key"] {
				t.Errorf("api %s, ended after %q: calls %s, in use %s", api, after, c.cloud.changes(), c.cloud.name(c.inUse()))
			}
		}
		if left == 0 {
			t.Errorf("api %s: no case left the key by a record", api)
		}
	}
}

// TestMarkBeforeAKeyIsForeign: the mark of the first key is read once more where
// the Sovereign finds that it cannot end that key.
func TestMarkBeforeAKeyIsForeign(t *testing.T) {
	t.Parallel()
	c, marked := newCkWorld(t), false
	c.knows(key3Fix, "entered", "someone")
	c.enter(key3Fix, false)
	c.cloud.before = func(verb string) {
		if verb == "inspect" && c.saga().Step >= 7 && !marked {
			marked = true
			c.say(ckListShared, ownKeyFix)
		}
	}
	c.until(5*hour, 12*day, "marked", func() bool { return marked })
	c.until(5*hour, 12*day, "told", func() bool {
		if c.notice() == whyStillValid {
			t.Fatal("the owner of a marked key is told that he may end it")
		}
		return c.notice() == whyShared
	})
	if c.cloud.changes() != "" {
		t.Errorf("calls %s", c.cloud.changes())
	}
}

// TestSharedOfTheKeyInUse: what the status says of the key in use holds a mark
// that came during the move, on the way there and on the way back.
func TestSharedOfTheKeyInUse(t *testing.T) {
	t.Parallel()
	for _, back := range []bool{false, true} {
		c, marked, now := newCkWorld(t), false, key3Fix
		c.knows(key3Fix, "entered", "u")
		if back {
			c.up[peerID].refusedAK, now = key3Fix["access_key"], ownKeyFix
		}
		c.enter(key3Fix, false)
		c.onPut = func(_ string, data map[string]interface{}) {
			if data["moving"] == true && !marked {
				marked = true
				c.say(ckListShared, now)
			}
		}
		c.until(hour, day, "in use", func() bool {
			return marked && c.inUse() == now["access_key"] && (!back || c.notice() == whyRefused)
		})
		if c.status()[ckKeyShared] != "true" {
			t.Errorf("back %v: the status says shared %q", back, c.status()[ckKeyShared])
		}
	}
}

// TestNoticeNamesItsKey: a notice carries the fingerprint of the key it speaks
// of. A key the owner enters again keeps the note that it was left, no notice
// names it while it is in use, and the note goes when the key has ended.
func TestNoticeNamesItsKey(t *testing.T) {
	t.Parallel()
	c := newCkWorld(t)
	c.api("none")
	c.knows(newKeyFix, "new", "u")
	c.enter(newKeyFix, false)
	c.until(hour, day, "asked", func() bool { return c.notice() == whyStillValid })
	var p struct{ Old string }
	_ = json.Unmarshal([]byte(c.status()[ckKeyFingerprints]), &p)
	if n := c.noticed(); n.Fingerprint != fpOf(ownKeyFix) || n.Fingerprint != p.Old || n.KeyIDEnd != keyEnd(firstAK) {
		t.Errorf("the notice names %s ending in %s, the status %s", n.Fingerprint, n.KeyIDEnd, p.Old)
	}
	// The first key is left for good; a third one comes, and then the first again.
	c.knows(key3Fix, "entered", "u")
	c.enter(key3Fix, false)
	c.until(hour, day, "on the third key", func() bool { return c.inUse() == key3Fix["access_key"] && c.saga().Step >= 7 })
	if l := c.saga().Left; len(l) != 1 || l[0].Fingerprint != fpOf(ownKeyFix) {
		t.Fatalf("left %v", l)
	}
	c.enter(ownKeyFix, false)
	c.until(hour, day, "on the first key again", func() bool {
		if n := c.noticed(); c.inUse() == firstAK && n.KeyIDEnd == keyEnd(firstAK) {
			t.Fatalf("the key in use is named as %s", n.Reason)
		}
		return c.inUse() == firstAK && c.saga().Step >= 7
	})
	noted := func() bool {
		for _, l := range c.saga().Left {
			if l.Fingerprint == fpOf(ownKeyFix) {
				return true
			}
		}
		return false
	}
	if !noted() {
		t.Errorf("the note of the first key is gone: %v", c.saga().Left)
	}
	c.api("caller")
	delete(c.cloud.keys, newAK)
	delete(c.cloud.keys, key3Fix["access_key"])
	c.monthly()
	c.until(5*hour, 30*day, "the first key ended", func() bool { return c.cloud.keys[firstAK] == nil && c.saga().KeyID == "" })
	// The cloud stand-in made the third key again, so that one is in use now.
	if n := c.noticed(); noted() || n.KeyIDEnd != keyEnd(newAK) {
		t.Errorf("a key that has ended counts as left: %v, notice %+v", c.saga().Left, n)
	}
}

// TestSharedOnceStaysProtected: the owner enters a key as one that something
// else uses, it never becomes the key in use or is overtaken, and he enters it
// again as one that nothing else uses. The first answer protects it for good.
func TestSharedOnceStaysProtected(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*ckWorld){
		"refused by the cloud": func(c *ckWorld) {
			c.cloud.keys[newAK].off = true
			c.slots(1, hour)
			if c.inUse() != firstAK || c.kv[c.ownPath()+"-next"] != nil {
				t.Errorf("the refused key was taken: in use %s, notice %s", c.inUse(), c.notice())
			}
			c.cloud.keys[newAK].off = false
		},
		"only the note of the left key": func(c *ckWorld) {
			c.upTo(7)
			c.overtake()
			c.kv[c.ownPath()+"-shared"] = map[string]interface{}{}
		},
	}
	for n := 1; n <= 3; n++ {
		cases[fmt.Sprintf("overtaken after effect %d", n)] = func(c *ckWorld) {
			c.effects, c.die = 0, n
			c.slots(1, hour)
			c.overtake()
		}
	}
	for name, before := range cases {
		t.Run(name, func(t *testing.T) {
			c := newCkWorld(t)
			c.unchecked = true
			c.knows(newKeyFix, "new", "u")
			c.enter(newKeyFix, true)
			before(c)
			c.enter(newKeyFix, false)
			c.until(5*hour, 40*day, "in use again", func() bool {
				s := c.saga()
				return c.inUse() == newAK && (s.State != ckReplacing || s.over())
			})
			if c.status()[ckKeyShared] != "true" || c.kv[c.ownPath()]["shared"] != true {
				t.Errorf("the status says shared %q, the record %v", c.status()[ckKeyShared], c.kv[c.ownPath()]["shared"])
			}
			c.monthly()
			for i := 0; i < 60 && c.works(newAK); i++ {
				c.slots(1, 5*hour)
			}
			if !c.works(newAK) {
				t.Errorf("a key once named as shared was ended: %s", c.cloud.changes())
			}
		})
	}
}

// TestSharedKeyRefusedInAReplacement: a key that something else uses waits while
// a replacement runs, no route listed it, and the cloud refuses it. It is listed.
func TestSharedKeyRefusedInAReplacement(t *testing.T) {
	t.Parallel()
	c := ckWorldAt(t, 7)
	c.enter(key3Fix, true) // The cloud does not know it.
	c.slots(1, 10*time.Minute)
	if c.kv[c.ownPath()+"-next"] != nil || !strings.Contains(c.listed(ckListShared), fpOf(key3Fix)) {
		t.Errorf("next %v, listed %q", c.kv[c.ownPath()+"-next"] != nil, c.listed(ckListShared))
	}
}

// TestCopyOfAKeyMarkedLate: the copy of the first key that the move keeps holds
// a mark that came after the record of that key was written.
func TestCopyOfAKeyMarkedLate(t *testing.T) {
	t.Parallel()
	c, copies := newCkWorld(t), 0
	c.knows(key3Fix, "entered", "u")
	c.enter(key3Fix, false)
	c.onPut = func(path string, data map[string]interface{}) {
		if data["moving"] == true && c.listed(ckListShared) == "" {
			c.say(ckListShared, ownKeyFix)
		}
		if path == c.ownPath()+"-previous" && data["fingerprint"] == fpOf(ownKeyFix) {
			if copies++; data["shared"] != true {
				t.Errorf("the copy says shared %v", data["shared"])
			}
		}
	}
	c.until(hour, day, "in use", func() bool { return c.inUse() == key3Fix["access_key"] })
	if copies == 0 {
		t.Error("no copy was written")
	}
}

// TestAdoptedKeyMarkedShared: the key that the cutover was handed is on the
// lasting list, its own record says otherwise. The replacement that goes on with
// it holds the mark.
func TestAdoptedKeyMarkedShared(t *testing.T) {
	t.Parallel()
	c, begun := newCkWorld(t), false
	c.knows(bootKey, "boot", "u")
	c.kv[BootRecordPath("huawei")] = map[string]interface{}{"credentials": ckJSON(bootKey)}
	c.mark(bootKey, "false")
	c.status()[ckKeyState] = ckReplacing
	c.say(ckListShared, ownKeyFix)
	c.onPut = func(path string, data map[string]interface{}) {
		if path == c.ownPath()+"-minted" && !begun {
			if begun = true; data["shared"] != true || data["keyId"] != firstAK {
				t.Errorf("the record begins with shared %v", data["shared"])
			}
		}
	}
	c.until(hour, day, "begun", func() bool { return begun })
}

// TestNotesOutliveTheirRecord: a run ends after any effect between the last write
// of a record and the first one of the next. The key that was left before is
// still noted, and the record of the replacement is gone with all its versions.
func TestNotesOutliveTheirRecord(t *testing.T) {
	t.Parallel()
	minted := ""
	noted := func(c *ckWorld) bool {
		for _, l := range c.saga().Left {
			if l.Fingerprint == fpOf(ownKeyFix) && l.Reason == whyStillValid {
				return true
			}
		}
		return false
	}
	for _, stop := range []string{"the notes are kept", "the record is removed", "the notes are written anew"} {
		t.Run(stop, func(t *testing.T) {
			c := newCkWorld(t)
			minted = c.ownPath() + "-minted"
			c.api("none")
			c.knows(newKeyFix, "new", "u")
			c.enter(newKeyFix, false)
			c.until(hour, day, "asked", func() bool { return c.notice() == whyStillValid })
			// The next key is refused later on, so its replacement leaves nothing.
			c.knows(key3Fix, "entered", "u")
			c.enter(key3Fix, false)
			died := false
			c.each = func(what string) {
				if died {
					return
				}
				switch stop {
				case "the notes are kept":
					died = what == "store "+c.ownPath()+"-shared" && c.kv[c.ownPath()+"-shared"][ckNotesLeft] != nil
				case "the record is removed":
					died = what == "remove "+minted
				default:
					died = what == "store "+minted && c.kv[minted]["state"] == ckUndone
				}
				if died {
					c.die = c.effects
				}
			}
			c.slots(1, hour)
			if !died {
				t.Fatalf("the run did not end there: %v", tail(c.cloud.log, 5))
			}
			if stop == "the record is removed" && c.kv[minted] != nil {
				t.Fatalf("the record is there: %v", c.kv[minted]["state"])
			}
			c.until(hour, day, "on the third key", func() bool { return c.inUse() == key3Fix["access_key"] && c.saga().Step >= 7 })
			if !noted(c) {
				t.Errorf("the note of the first key is gone: %v", c.saga().Left)
			}
		})
	}
}

// overtake enters a third key and waits until it is the one in use.
func (c *ckWorld) overtake() {
	c.t.Helper()
	c.knows(key3Fix, "entered", "u")
	c.enter(key3Fix, false)
	c.until(5*hour, 30*day, "on the third key", func() bool {
		s := c.saga()
		return c.inUse() == key3Fix["access_key"] && (s.State != ckReplacing || s.over())
	})
}

// TestAMarkOfAnotherKeySaysNothing: a "not shared" beside another key's
// fingerprint is not carried over to the fingerprint of this one, and it ends
// no key.
func TestAMarkOfAnotherKeySaysNothing(t *testing.T) {
	t.Parallel()
	c, kept := newCkWorld(t), false
	c.kv[c.ownPath()]["fingerprint"] = fpOf(key3Fix)
	c.cms["flux-system/sovereign-variables"]["CLOUD_CREDENTIAL_SHARED"] = ""
	// A mark nobody can read is no finding, so nothing goes on the lasting list.
	c.kv[c.ownPath()+"-previous"] = map[string]interface{}{"shared": "maybe", "fingerprint": fpOf(ownKeyFix)}
	c.onPut = func(path string, data map[string]interface{}) {
		if data["fingerprint"] != fpOf(ownKeyFix) || data["credentials"] == nil {
			return
		}
		kept = true
		if data["shared"] == false {
			t.Errorf("%s says of the first key that nothing else uses it", path)
		}
	}
	c.knows(newKeyFix, "new", "u")
	c.enter(newKeyFix, false)
	c.until(5*hour, 20*day, "in use", func() bool { s := c.saga(); return c.inUse() == newAK && s.over() })
	c.slots(20, 5*hour)
	if !kept || !c.works(firstAK) {
		t.Errorf("the first key was kept: %v, calls %s, notice %s", kept, c.cloud.changes(), c.notice())
	}
}

// TestPackFields: the names of the object storage's key pair come out of every
// pack's main.tf the same, whatever stands around their lines.
func TestPackFields(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..", "infra", "providers")
	files := os.DirFS(root)
	mains, _ := fs.Glob(files, "*/main.tf")
	if len(mains) < 4 {
		t.Fatalf("packs %v", mains)
	}
	for _, m := range mains {
		provider := path.Dir(m)
		want, err := packObjectStorageFields(filepath.Join(root, provider), provider)
		must(t, err)
		raw, err := fs.ReadFile(files, m)
		must(t, err)
		profile, err := fs.ReadFile(files, provider+"/profile.yaml")
		must(t, err)
		all, named := string(raw), len(storageLine.FindAllString(string(raw), -1)) > 0
		for name, tc := range map[string]struct {
			text string
			want map[string]string
			fail bool
		}{
			"CRLF":           {strings.ReplaceAll(all, "\n", "\r\n"), want, false},
			"blank before":   {strings.ReplaceAll(all, "    object_storage_", "\n\n    object_storage_"), want, false},
			"commented":      {strings.ReplaceAll(all, "    object_storage_", "    # object_storage_"), map[string]string{}, false},
			"one other half": {all + "\n  object_storage_secret_key = var.other\n", want, named},
			"no last break":  {strings.TrimRight(all, "\n") + "\n  object_storage_access_key = var.other", want, named},
		} {
			dir := t.TempDir()
			must(t, os.WriteFile(filepath.Join(dir, "main.tf"), []byte(tc.text), 0o600))
			must(t, os.WriteFile(filepath.Join(dir, "profile.yaml"), profile, 0o600))
			got, err := packObjectStorageFields(dir, provider)
			if (err != nil) != tc.fail || err == nil && fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("%s, %s: %v %v, want %v (an error: %v)", provider, name, got, err, tc.want, tc.fail)
			}
		}
	}
}
