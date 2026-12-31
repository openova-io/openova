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
		"a caller may not":     cut("caller: true", "caller: false"),
		"the older form":       `, measured: {day: "2026-12-01", caller: true, offAnswer: "403 Off", deletedAnswer: "401 Gone", lastUseDelaySeconds: 14400, lastUseRoundingSeconds: 60}`,
		"an unknown form":      cut("version: 2", "version: 3"),
		"no pack":              cut(`pack: "huawei", `, ""),
		"another pack":         cut(`pack: "huawei"`, `pack: "aws"`),
		"no address":           cut(`address: "`+ckAddress+`", `, ""),
		"another address":      cut(ckAddress, "https://identity.other.test"),
		"one kind of call":     cut("[identity, machines, storage]", "[identity]"),
		"no kind of call":      cut("calls: [identity, machines, storage], ", ""),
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

// TestLastGateOfTheChange: directly before the call that switches the first key
// off or deletes it, the measurement is held to the cloud's address again. A cloud
// that is another one by then gets no call.
func TestLastGateOfTheChange(t *testing.T) {
	t.Parallel()
	for verb, step := range map[string]int{"disable": 7, "delete": 9} {
		c := newCkWorld(t)
		c.upTo(step)
		intent := func() string {
			if verb == "delete" {
				return c.saga().DeleteIntentAt
			}
			return c.saga().DisableIntentAt
		}
		// Every check before the last one still sees the measured address.
		c.onPut = func(path string, data map[string]interface{}) {
			key := map[string]string{"disable": "disableIntentAt", "delete": "deleteIntentAt"}[verb]
			if strings.HasSuffix(path, "-minted") && data[key] != nil {
				c.cloud.address = "https://identity.other.test"
			}
		}
		said := false
		for end := c.now.Add(20 * day); !said && c.now.Before(end); c.now = c.now.Add(5 * hour) {
			c.slot()
			said = strings.Contains(fmt.Sprint(c.err, c.ev, c.status()[keyRotationError]), "own-key-"+verb+": the old key is not ended")
		}
		if !said || strings.Contains(c.cloud.changes(), verb+" first") || intent() != "" {
			t.Errorf("%s: said %v, calls %s, intent %q, %v %v", verb, said, c.cloud.changes(), intent(), c.err, c.ev)
		}
		c.onPut = nil
		if c.slots(3, 6*hour); !c.works(firstAK) || c.notice() != whyUnmeasured {
			t.Errorf("%s, afterwards: the cloud has %s, notice %s", verb, c.cloud.has(), c.notice())
		}
	}
}

// TestAddressCannotBeRead: a cloud whose address is not known is not a measured
// one, and a key that is switched off there works again.
func TestAddressCannotBeRead(t *testing.T) {
	t.Parallel()
	c := newCkWorld(t)
	c.upTo(7)
	c.cloud.address = ""
	if c.slots(30, day); c.cloud.changes() != onlyMade || c.notice() != whyUnmeasured {
		t.Errorf("calls %s, notice %s", c.cloud.changes(), c.notice())
	}
	c.cloud.address = ckAddress
	c.upTo(9)
	c.cloud.address = ""
	if c.slots(1, hour); !c.works(firstAK) || c.notice() != whyUnmeasured {
		t.Errorf("switched off: the cloud has %s, notice %s", c.cloud.has(), c.notice())
	}
}

// TestUnreadableDescriptionWhileSwitchedOff: without the pack's description
// nothing looks after the readers, so a first key that is off works again: at
// once where the description is there and cannot be read, and after six hours
// where Git does not answer. With the description the replacement ends.
func TestUnreadableDescriptionWhileSwitchedOff(t *testing.T) {
	t.Parallel()
	c := newCkWorld(t)
	c.upTo(9)
	good := c.packs
	c.packs = map[string]map[string]string{"huawei": {"profile.yaml": "spec: {identity: {ownKey: [}\n"}}
	if c.slot(); c.code == 0 || !c.works(firstAK) || c.status()[ckKeyDisabledAt] != "" || !strings.Contains(c.status()[keyRotationError], "is switched on again") {
		t.Fatalf("exit %d, the cloud has %s, error %q", c.code, c.cloud.has(), c.status()[keyRotationError])
	}
	if c.slots(5, day); c.cloud.changes() != "make by first, disable first by new, enable first by new" {
		t.Errorf("calls %s", c.cloud.changes())
	}
	c.packs = good
	c.settled()

	c = newCkWorld(t)
	c.upTo(9)
	c.failAt = "init-module"
	if c.slot(); c.code == 0 || c.works(firstAK) {
		t.Errorf("Git did not answer once: exit %d, the cloud has %s", c.code, c.cloud.has())
	}
	c.now, c.failAt = c.now.Add(7*hour), "init-module"
	if c.slot(); c.code == 0 || !c.works(firstAK) {
		t.Errorf("Git did not answer for seven hours: exit %d, the cloud has %s, %v", c.code, c.cloud.has(), c.err)
	}

	// The cloud refuses the way back: the error says so, and the next run tries again.
	c = newCkWorld(t)
	c.upTo(9)
	c.packs = map[string]map[string]string{"huawei": {"profile.yaml": "spec: ["}}
	c.cloud.exit["enable"] = 1
	if c.slot(); c.works(firstAK) || !strings.Contains(c.status()[keyRotationError], "switching the old key on again failed") {
		t.Errorf("the way back failed: error %q", c.status()[keyRotationError])
	}
	delete(c.cloud.exit, "enable")
	if c.slots(1, 8*hour); !c.works(firstAK) {
		t.Errorf("the next run: the cloud has %s, %v", c.cloud.has(), c.err)
	}
}

// TestMonthlyRestsWithoutAMeasurement: the monthly change makes no key on a cloud
// where the old one could not be ended, and says why, also while a replacement
// waits for the measurement.
func TestMonthlyRestsWithoutAMeasurement(t *testing.T) {
	t.Parallel()
	for name, record := range map[string]string{"none": "", "another address": strings.Replace(ckRecord, ckAddress, "https://identity.other.test", 1)} {
		c := newCkWorld(t)
		c.pack("caller", record)
		for n := 0; n < 3; n++ {
			c.monthly()
			if c.code != 0 || c.cloud.changes() != "" || c.kv[c.ownPath()+"-minted"] != nil || !strings.Contains(fmt.Sprint(c.ev), "the cloud key is not replaced") {
				t.Fatalf("%s: exit %d %v, calls %s, %v", name, c.code, c.err, c.cloud.changes(), c.ev)
			}
			c.now = c.now.Add(30 * day)
		}
		c.api("caller")
		if c.monthly(); c.saga().Step != 3 {
			t.Errorf("%s, with the measurement: step %d, %v", name, c.saga().Step, c.err)
		}
	}
	c := newCkWorld(t)
	c.unmeasured()
	c.upTo(7)
	if c.monthly(); c.code != 0 || c.cloud.changes() != onlyMade || !strings.Contains(fmt.Sprint(c.ev), "the old one stays valid") {
		t.Errorf("under way: exit %d, calls %s, %v", c.code, c.cloud.changes(), c.ev)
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

// labCloud answers the verbs of provider-identity for a user with two keys, GATE1
// that signs and GATE2 that is measured. It reports a use two hours late.
type labCloud struct {
	t        *testing.T
	clock    *labClock
	single   bool // the user holds the key GATE1 alone
	made     bool
	gone     map[string]bool
	off      map[string]bool
	uses     []time.Time
	calls    map[string]int // the kinds of call that own-key-answer was asked for
	verbs    map[string]int
	unread   int           // how many readings of the last use of GATE2 fail first
	elses    time.Duration // how long before the run something else used GATE2; 0: never
	began    time.Time
	route    string // the answer of own-key-route
	answered int    // its exit code
}

func newLab(t *testing.T, at time.Time) *labCloud {
	return &labCloud{t: t, began: at, clock: &labClock{now: at}, gone: map[string]bool{}, off: map[string]bool{}, calls: map[string]int{}, verbs: map[string]int{}}
}

// changed counts the verbs that change something in the cloud.
func (f *labCloud) changed() int {
	return f.verbs["own-key-make"] + f.verbs["own-key-disable"] + f.verbs["own-key-enable"] + f.verbs["own-key-delete"]
}

func (f *labCloud) run(_ context.Context, _ string, env []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	verb, rest := args[0], args[1:]
	want := []string{"--provider", "huawei"}
	if verb == "own-key-answer" && len(rest) > 3 && rest[2] == "--call" {
		f.calls[rest[3]]++
		want = append(want, "--call", rest[3])
	}
	if f.route != "" && verb != "own-key-route" {
		want = append(want, "--candidate")
	}
	if fmt.Sprint(rest) != fmt.Sprint(want) || strings.Contains(fmt.Sprint(args, env), "secret") {
		f.t.Errorf("provider-identity %v %v", args, env)
	}
	var in struct {
		Credentials map[string]string
		KeyID       string
	}
	must(f.t, json.Unmarshal(stdin, &in))
	signer := in.Credentials["id"]
	f.verbs[verb]++
	if verb != "own-key-answer" && signer != "GATE1" || in.KeyID == "GATE1" {
		f.t.Errorf("%s of %q signed by %s", verb, in.KeyID, signer)
	}
	switch verb {
	case "own-key-address":
		return []byte(`{"address":"` + ckAddress + `"}`), nil, 0, nil
	case "own-key-route":
		return []byte(f.route), []byte("no such verb"), f.answered, nil
	case "own-key-inspect":
		keys := []ckKey{{KeyID: "GATE1", Active: true}}
		if !f.single && !f.gone["GATE2"] {
			k := ckKey{KeyID: "GATE2", Active: !f.off["GATE2"], LastUsedUnread: "none", NoUse: true}
			if f.elses != 0 {
				k.LastUsedAt, k.LastUsedUnread, k.NoUse = f.began.Add(-f.elses).Format(time.RFC3339), "", false
			}
			for _, u := range f.uses {
				if f.clock.now.Sub(u) >= 2*hour {
					k.LastUsedAt, k.LastUsedUnread, k.NoUse = u.Format(time.RFC3339), "", false
				}
			}
			if f.verbs[verb] <= f.unread {
				k.LastUsedAt, k.LastUsedUnread, k.NoUse = "", "the call for the last use was answered: Throttling", false
			}
			keys = append(keys, k)
		}
		if f.made && !f.gone["MADE1"] {
			keys = append(keys, ckKey{KeyID: "MADE1", Active: !f.off["MADE1"], LastUsedUnread: "none"})
		}
		return []byte(jsonOf(ckIdentity{User: "u", Keys: keys})), nil, 0, nil
	case "own-key-make":
		f.made = true
		return []byte(`{"identity":"u","keyId":"MADE1","credentials":{"id":"MADE1","sk":"made-secret"}}`), nil, 0, nil
	case "own-key-disable", "own-key-enable":
		f.off[in.KeyID] = verb == "own-key-disable"
	case "own-key-delete":
		f.gone[in.KeyID] = true
	case "own-key-answer":
		switch {
		case signer == "GATE1":
		case f.gone[signer]:
			return []byte(`{"accepted":false,"answer":"403 Gone"}`), nil, 0, nil
		case f.off[signer]:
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
	args := append([]string{"--provider", "huawei", "--pack", dir}, more...)
	var stderr bytes.Buffer
	ev, err := measureCloudKey(context.Background(), args, strings.NewReader(stdin), &stderr, f.clock, func(string) runner { return f })
	if text := fmt.Sprint(ev, err) + stderr.String(); strings.Contains(text, "secret") || strings.Contains(text, "GATE") {
		f.t.Errorf("the output holds a part of a key: %s", text)
	}
	return ev, err
}

const (
	labSigner   = `{"credentials":{"id":"GATE1","sk":"gate-secret"},"mark":{"usedBy":"measurement","keyId":"GATE1"}}`
	labMeasured = `{"credentials":{"id":"GATE2","sk":"gate-secret-2"},"mark":{"usedBy":"measurement","keyId":"GATE2"}}`
	labKeys     = `{"signer":` + labSigner + `,"measured":` + labMeasured + `}`
	labOwn      = "{api: caller, keysPerIdentity: 2, keyIdField: id, keySecretField: sk}"
	labNone     = "{api: none, keysPerIdentity: 2, keyIdField: id, keySecretField: sk}"
)

// TestMeasureCloudKey: the subcommand prints the line for the profile, and the
// replacement on a cloud of that pack and address takes that very line.
func TestMeasureCloudKey(t *testing.T) {
	t.Parallel()
	f := newLab(t, ckStart.Add(-5*day))
	ev, err := f.lab(labOwn, labKeys)
	if err != nil || !f.gone["GATE2"] || !f.gone["MADE1"] || f.verbs["own-key-make"] != 1 {
		t.Fatalf("%v, %v, %v", ev, err, f.verbs)
	}
	for _, kind := range []string{"identity", "machines", "storage"} {
		if f.calls[kind] < 80 {
			t.Errorf("the key was used %d times with the calls %s", f.calls[kind], kind)
		}
	}
	line := ev[len(ev)-1]
	if !strings.HasPrefix(line, `measured: {version: 2, pack: "huawei", address: "`+ckAddress+`", day: `) ||
		!strings.Contains(line, `caller: true, calls: [identity, machines, storage], offAnswer: "403 Off", deletedAnswer: "403 Gone", lastUseDelaySeconds: 7`) {
		t.Fatalf("the line for the profile: %s", line)
	}
	c := newCkWorld(t)
	c.pack("caller", ", "+line)
	c.cloud.answer = "403 Gone"
	c.settled()
	if c.cloud.changes() != fullRun {
		t.Errorf("with the printed line: calls %s", c.cloud.changes())
	}
}

// TestMeasureRefusesAKeyInUse: a key that is shared, a person's, without a mark or
// with the mark of another key is refused before the first call, and a key that
// is the only one of its user before the first change.
func TestMeasureRefusesAKeyInUse(t *testing.T) {
	t.Parallel()
	const mark = `"usedBy":"measurement","keyId":"GATE2"`
	for name, tc := range map[string]struct{ old, new, says string }{
		"shared":                    {mark, `"usedBy":"shared","keyId":"GATE2"`, `used by "shared"`},
		"of the sovereign-admin":    {mark, `"usedBy":"sovereign-admin","keyId":"GATE2"`, `used by "sovereign-admin"`},
		"another word":              {mark, `"usedBy":"Measurement ","keyId":"GATE2"`, "used by"},
		"an empty mark":             {mark, ``, "no mark"},
		"no mark":                   {`,"mark":{` + mark + `}`, ``, "no mark"},
		"a mark without its key":    {mark, `"usedBy":"measurement"`, "another key"},
		"the mark of another key":   {mark, `"usedBy":"measurement","keyId":"GATE1"`, "another key"},
		"no key id":                 {`"id":"GATE2",`, ``, "no key id"},
		"the signing key is shared": {`"usedBy":"measurement","keyId":"GATE1"`, `"usedBy":"shared","keyId":"GATE1"`, "the key signer is refused"},
		"a field of no meaning":     {mark, mark + `,"shared":true`, "no JSON object"},
		"one key alone":             {`,"measured":` + labMeasured, ``, "signer and measured"},
		"a bare key":                {labKeys, `{"id":"GATE1","sk":"gate-secret"}`, "signer and measured"},
		"nothing":                   {labKeys, ``, "signer and measured"},
	} {
		stdin := strings.Replace(labKeys, tc.old, tc.new, 1)
		if stdin == labKeys {
			t.Fatalf("%s changes nothing in the input", name)
		}
		for _, more := range [][]string{nil, {"--dry-run"}} {
			f := newLab(t, ckStart)
			ev, err := f.lab(labOwn, stdin, more...)
			if err == nil || len(f.verbs) != 0 || !strings.Contains(err.Error(), tc.says) || !strings.Contains(err.Error(), "the cloud was not called") {
				t.Errorf("%s %v: %v, %v, called %v", name, more, ev, err, f.verbs)
			}
		}
	}
	f := newLab(t, ckStart)
	if _, err := f.lab(labOwn, labKeys, "x"); err == nil || len(f.verbs) != 0 {
		t.Errorf("an argument of no meaning: %v, called %v", err, f.verbs)
	}
	f = newLab(t, ckStart)
	f.single = true
	if _, err := f.lab(labOwn, labKeys); err == nil || !strings.Contains(err.Error(), "only one of its user") || f.changed() != 0 || f.verbs["own-key-answer"] != 0 {
		t.Errorf("the only key of its user: %v, called %v", err, f.verbs)
	}
}

// TestMeasureUnreadUse: a key that something used three days ago stays when only
// the first reading of its last use fails, and the mode without a change does
// not say that it has no use.
func TestMeasureUnreadUse(t *testing.T) {
	t.Parallel()
	for _, elses := range []time.Duration{0, 3 * day} {
		for _, more := range [][]string{nil, {"--dry-run"}} {
			f := newLab(t, ckStart)
			f.unread, f.elses = 1, elses
			ev, err := f.lab(labOwn, labKeys, more...)
			if err == nil || !strings.Contains(err.Error(), "could not be read") || f.changed() != 0 || f.gone["GATE2"] || len(f.uses) != 0 || strings.Contains(fmt.Sprint(ev), "no use") {
				t.Errorf("used %s before, %v: %v, %v, called %v", elses, more, ev, err, f.verbs)
			}
		}
	}
}

// TestMeasureDryRun: the mode that changes nothing makes each kind of call once
// with the signing key, does not use the key to measure and prints no record.
func TestMeasureDryRun(t *testing.T) {
	t.Parallel()
	f := newLab(t, ckStart)
	ev, err := f.lab(labOwn, labKeys, "--dry-run")
	text := strings.Join(ev, "\n")
	if err != nil || f.changed() != 0 || len(f.uses) != 0 || f.calls["identity"] != 1 || f.calls["machines"] != 1 || f.calls["storage"] != 1 {
		t.Fatalf("%v, %v, called %v %v", ev, err, f.verbs, f.calls)
	}
	if strings.Contains(text, "measured: {") || !strings.Contains(text, ckAddress) || !strings.Contains(text, "nothing was changed") {
		t.Errorf("the evidence: %s", text)
	}
	f = newLab(t, ckStart)
	f.route = `{"published":false,"answer":"404 APIGW.0101"}`
	if ev, err := f.lab(labNone, labKeys, "--dry-run"); err != nil || strings.Contains(fmt.Sprint(ev), "measured: {") || f.changed() != 0 {
		t.Errorf("a cloud that does not publish the calls: %v, %v", ev, err)
	}
}

// TestMeasureRoute: on a pack without own-key verbs one read-only call tells
// whether the identity address publishes them; without a yes no verb runs that
// reads or changes a key.
func TestMeasureRoute(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		route  string
		code   int
		line   string
		failed bool
	}{
		"not published": {route: `{"published":false,"answer":"404 APIGW.0101"}`,
			line: `measured: {version: 2, pack: "huawei", address: "` + ckAddress + `", day: "2026-12-06", caller: false}`},
		"no verdict":     {route: `{}`, failed: true},
		"not known":      {route: "?", code: 1, failed: true},
		"the pack lacks": {route: "?", code: codeUnsupported, failed: true},
	} {
		f := newLab(t, ckStart)
		f.route, f.answered = tc.route, tc.code
		ev, err := f.lab(labNone, labKeys)
		if (err != nil) != tc.failed || len(f.verbs) != 2 || f.verbs["own-key-route"] != 1 || f.verbs["own-key-address"] != 1 {
			t.Errorf("%s: %v, %v, called %v", name, ev, err, f.verbs)
		}
		if got := strings.Contains(strings.Join(ev, "\n"), "measured: {"); got != (tc.line != "") || tc.line != "" && ev[len(ev)-1] != tc.line {
			t.Errorf("%s: %v", name, ev)
		}
	}
	// Where it does, the calls that the pack does not claim are measured.
	f := newLab(t, ckStart)
	f.route = `{"published":true,"answer":"200"}`
	ev, err := f.lab(labNone, labKeys)
	if err != nil || !f.gone["GATE2"] || !strings.Contains(ev[1], "publishes the keys of a caller") || !strings.Contains(ev[len(ev)-1], "caller: true, ") {
		t.Errorf("%v, %v", ev, err)
	}
}
