package pivot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const onlyMade = "make by first"

// TestStoppedWithoutAMeasurement: on a pack without a recorded measurement the
// replacement stops before the switch-off and says so at once. The first key
// works for as long as that lasts, also when its owner said that nothing else
// uses it, and a record that lacks something is none.
func TestStoppedWithoutAMeasurement(t *testing.T) {
	t.Parallel()
	cut := func(old, new string) string { return strings.Replace(ckRecord, old, new, 1) }
	for name, record := range map[string]string{
		"none":                 "",
		"no day":               cut(`day: "2026-12-01", `, ""),
		"a day to come":        cut("2026-12-01", "2027-12-01"),
		"a caller may not":     `, measured: {day: "2026-12-01", caller: false}`,
		"no answer when off":   cut(`offAnswer: "403 Off", `, ""),
		"a status alone":       cut("403 Off", "403"),
		"an accepting answer":  cut("401 Gone", "200 OK"),
		"no delay":             cut("lastUseDelaySeconds: 14400, ", ""),
		"no rounding":          cut(", lastUseRoundingSeconds: 60", ""),
		"a delay of less than": cut("14400", "-14400"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCkWorld(t)
			c.pack("caller", record)
			c.upTo(7)
			c.slots(1, hour)
			n := c.noticed()
			if n.Reason != whyUnmeasured || n.KeyIDEnd != keyEnd(firstAK) || !strings.Contains(n.Detail, "stays valid") || !strings.Contains(n.Detail, "measure") {
				t.Fatalf("one hour after every reader moved: notice %s, %v", c.status()[ckKeyNotice], c.err)
			}
			c.say(ckListUnused, ownKeyFix)
			c.check()
			c.slots(40, day)
			if c.cloud.changes() != onlyMade || !c.works(firstAK) || c.inUse() != newAK || c.notice() != whyUnmeasured || c.state() != ckReplacing {
				t.Errorf("40 days later: calls %s, notice %s, state %s", c.cloud.changes(), c.notice(), c.state())
			}
			// The measurement comes with an upgrade: the replacement ends by itself.
			c.api("caller")
			c.settled()
			if c.cloud.changes() != fullRun || c.notice() != "" {
				t.Errorf("with the measurement: calls %s, notice %s", c.cloud.changes(), c.notice())
			}
		})
	}
}

// TestGoesOnWithAMeasurement: on a pack with a recorded one the replacement
// passes the switch-off, after the times that the record gives.
func TestGoesOnWithAMeasurement(t *testing.T) {
	t.Parallel()
	for delay, atLeast := range map[string]time.Duration{"14400": 28 * hour, "72000": 44 * hour} {
		c := newCkWorld(t)
		c.pack("caller", strings.Replace(ckRecord, "14400", delay, 1))
		c.settled()
		off := when(c.status()[ckKeyDisabledAt]).Sub(when(c.status()[ckKeyReplacedAt]))
		if c.cloud.changes() != fullRun || off < atLeast || off > atLeast+3*hour+5*hour {
			t.Errorf("delay %s: calls %s, switched off after %s", delay, c.cloud.changes(), off)
		}
	}
}

// TestRecordGoneWhileSwitchedOff: a first key that is switched off on a pack
// whose record is gone works again at once.
func TestRecordGoneWhileSwitchedOff(t *testing.T) {
	t.Parallel()
	c := newCkWorld(t)
	c.upTo(9)
	c.unmeasured()
	c.slots(1, 8*day)
	if !c.works(firstAK) || c.notice() != whyUnmeasured || c.status()[ckKeyDisabledAt] != "" {
		t.Fatalf("the cloud has %s, notice %s, %v", c.cloud.has(), c.notice(), c.err)
	}
	if c.slots(30, day); c.cloud.changes() != "make by first, disable first by new, enable first by new" {
		t.Errorf("calls %s", c.cloud.changes())
	}
}

// TestAnswerIsReadFromTheMeasurement: a deleted key counts as refused only by an
// answer the cloud gave to an ended key when it was measured.
func TestAnswerIsReadFromTheMeasurement(t *testing.T) {
	t.Parallel()
	c := newCkWorld(t)
	c.upTo(9)
	c.cloud.answer = "403 SignatureDoesNotMatch"
	c.slots(60, 5*hour)
	if c.saga().EndedAt != "" || c.state() == ckSettled || !strings.Contains(fmt.Sprint(c.err, c.status()[keyRotationError], c.ev), "SignatureDoesNotMatch") {
		t.Fatalf("proven by another answer: state %s, %v, %v", c.state(), c.err, c.ev)
	}
	c.cloud.answer = ""
	c.settled()
}

// labClock is the clock of a measurement.
type labClock struct{ now time.Time }

func (c *labClock) Now() time.Time { return c.now }
func (c *labClock) Sleep(ctx context.Context, d time.Duration) error {
	c.now = c.now.Add(d)
	return ctx.Err()
}

// labCloud answers the verbs of provider-identity for a user with one key. It
// reports a use two hours late.
type labCloud struct {
	t        *testing.T
	clock    *labClock
	made     bool
	gone     bool
	off      bool
	uses     []time.Time
	verbs    map[string]int
	route    string // the answer of own-key-route
	answered int    // its exit code
}

func (f *labCloud) run(_ context.Context, _ string, env []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	candidate := len(args) == 4 && args[3] == "--candidate"
	if candidate != (f.route != "" && args[0] != "own-key-route") || len(args) < 3 || args[1] != "--provider" || args[2] != "lab" || strings.Contains(fmt.Sprint(args, env), "secret") {
		f.t.Errorf("provider-identity %v %v", args, env)
	}
	var in struct {
		Credentials map[string]string
		KeyID       string
	}
	must(f.t, json.Unmarshal(stdin, &in))
	signer := in.Credentials["id"]
	f.verbs[args[0]]++
	if args[0] != "own-key-answer" && signer != "GATE1" || in.KeyID == "GATE1" {
		f.t.Errorf("%s of %q signed by %s", args[0], in.KeyID, signer)
	}
	switch args[0] {
	case "own-key-route":
		return []byte(f.route), []byte("no such verb"), f.answered, nil
	case "own-key-inspect":
		keys := []ckKey{{KeyID: "GATE1", Active: true}}
		if f.made && !f.gone {
			k := ckKey{KeyID: "MADE1", Active: !f.off, LastUsedUnread: "none"}
			for _, u := range f.uses {
				if f.clock.now.Sub(u) >= 2*hour {
					k.LastUsedAt, k.LastUsedUnread = u.Format(time.RFC3339), ""
				}
			}
			keys = append(keys, k)
		}
		return []byte(jsonOf(ckIdentity{User: "u", Keys: keys})), nil, 0, nil
	case "own-key-make":
		f.made = true
		return []byte(`{"identity":"u","keyId":"MADE1","credentials":{"id":"MADE1","sk":"made-secret"}}`), nil, 0, nil
	case "own-key-disable", "own-key-enable":
		f.off = args[0] == "own-key-disable"
	case "own-key-delete":
		f.gone = true
	case "own-key-answer":
		switch {
		case signer == "GATE1":
		case f.gone:
			return []byte(`{"accepted":false,"answer":"403 Gone"}`), nil, 0, nil
		case f.off:
			return []byte(`{"accepted":false,"answer":"403 Off"}`), nil, 0, nil
		default:
			f.uses = append(f.uses, f.clock.now)
		}
		return []byte(`{"accepted":true,"answer":"200"}`), nil, 0, nil
	default:
		f.t.Errorf("provider-identity %v must never run", args)
	}
	return []byte("{}"), nil, 0, nil
}

// lab runs the subcommand on a pack with this ownKey line.
func (f *labCloud) lab(ownKey, stdin string, more ...string) ([]string, error) {
	dir := f.t.TempDir()
	must(f.t, os.WriteFile(filepath.Join(dir, "profile.yaml"), []byte("spec: {identity: {ownKey: "+ownKey+"}}\n"), 0o600))
	args := append([]string{"--provider", "lab", "--pack", dir}, more...)
	var stderr bytes.Buffer
	ev, err := measureCloudKey(context.Background(), args, strings.NewReader(stdin), &stderr, f.clock, func(string) runner { return f })
	if text := fmt.Sprint(ev, err) + stderr.String(); strings.Contains(text, "secret") || strings.Contains(text, "GATE1") {
		f.t.Errorf("the output holds a part of a key: %s", text)
	}
	return ev, err
}

const labKey, labOwn = `{"id":"GATE1","sk":"gate-secret"}`, "{api: caller, keysPerIdentity: 2, keyIdField: id, keySecretField: sk}"

// TestMeasureCloudKey: the subcommand prints the line for the profile, and the
// replacement takes that very line as a measurement.
func TestMeasureCloudKey(t *testing.T) {
	t.Parallel()
	f := &labCloud{t: t, clock: &labClock{now: ckStart.Add(-5 * day)}, verbs: map[string]int{}}
	ev, err := f.lab(labOwn, labKey, "--key-is-the-gates-own")
	if err != nil || !f.gone || f.verbs["own-key-make"] != 1 {
		t.Fatalf("%v, %v, %v", ev, err, f.verbs)
	}
	line := ev[len(ev)-1]
	if !strings.Contains(line, `caller: true, offAnswer: "403 Off", deletedAnswer: "403 Gone", lastUseDelaySeconds: 7`) {
		t.Fatalf("the line for the profile: %s", line)
	}
	c := newCkWorld(t)
	c.pack("caller", ", "+line)
	c.cloud.answer = "403 Gone"
	c.settled()

	for name, tc := range map[string]struct {
		stdin string
		more  []string
	}{
		"the key is not stated to be the gate's": {stdin: labKey},
		"no key":                                 {stdin: "", more: []string{"--key-is-the-gates-own"}},
		"no key id":                              {stdin: `{"sk":"gate-secret"}`, more: []string{"--key-is-the-gates-own"}},
		"an argument of no meaning":              {stdin: labKey, more: []string{"--key-is-the-gates-own", "x"}},
	} {
		f := &labCloud{t: t, clock: &labClock{now: ckStart}, verbs: map[string]int{}}
		if ev, err := f.lab(labOwn, tc.stdin, tc.more...); err == nil || len(f.verbs) != 0 {
			t.Errorf("%s: %v, called %v", name, ev, f.verbs)
		}
	}
}

// TestMeasureRoute: on a pack without own-key verbs one read-only call tells
// whether the identity address publishes them; without a yes no other verb runs.
func TestMeasureRoute(t *testing.T) {
	t.Parallel()
	const none = "{api: none, keysPerIdentity: 2, keyIdField: id, keySecretField: sk}"
	for name, tc := range map[string]struct {
		route  string
		code   int
		line   string
		failed bool
	}{
		"not published":  {route: `{"published":false,"answer":"404 APIGW.0101"}`, line: `measured: {day: "2026-12-06", caller: false}`},
		"no verdict":     {route: `{}`, failed: true},
		"not known":      {code: 1, failed: true},
		"the pack lacks": {code: codeUnsupported, failed: true},
	} {
		f := &labCloud{t: t, clock: &labClock{now: ckStart}, verbs: map[string]int{}, route: tc.route, answered: tc.code}
		ev, err := f.lab(none, labKey, "--key-is-the-gates-own")
		if (err != nil) != tc.failed || len(f.verbs) != 1 || f.verbs["own-key-route"] != 1 {
			t.Errorf("%s: %v, %v, called %v", name, ev, err, f.verbs)
		}
		if got := strings.Contains(strings.Join(ev, "\n"), "measured: {"); got != (tc.line != "") || tc.line != "" && ev[len(ev)-1] != tc.line {
			t.Errorf("%s: %v", name, ev)
		}
	}
	// Where it does, the calls that the pack does not claim are measured.
	f := &labCloud{t: t, clock: &labClock{now: ckStart}, verbs: map[string]int{}, route: `{"published":true,"answer":"200"}`}
	ev, err := f.lab(none, labKey, "--key-is-the-gates-own")
	if err != nil || !f.gone || !strings.Contains(ev[0], "publishes the keys of a caller") || !strings.Contains(ev[len(ev)-1], "caller: true, ") {
		t.Errorf("%v, %v", ev, err)
	}
}
