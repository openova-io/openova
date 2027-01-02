package suite

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// okNow is the clock of the key checks in the tests.
var okNow = time.Date(2027, 2, 20, 12, 0, 0, 0, time.UTC)

const okPrint = "aaaaaaaaaaaaaaaabbbb"

// okDeployment is the installation that the runs of the tests judge.
const okDeployment = "0123456789abcdef"

func okAgo(d time.Duration) string { return okNow.Add(-d).Format(time.RFC3339) }

func okMap(ns, name string, data obj) obj { return obj{"metadata": kubeMeta(ns, name), "data": data} }

func okNode(name, print string) obj {
	return obj{"metadata": obj{"name": name, "annotations": obj{ownKeySnapshotSet: print}}}
}

// okLists is a Sovereign whose readers left the first key replaced ago; edit
// changes the status.
func okLists(replaced time.Duration, edit obj) map[string]any {
	status := obj{"cloudKey.state": "replacing", "cloudKey.shared": "false", "cloudKey.notice": "", "cloudKey.replacedAt": okAgo(replaced),
		"cloudKey.fingerprints": `{"current":"new","old":"first"}`, "cutoverFinishedAt": okAgo(30 * 24 * time.Hour)}
	for k, v := range edit {
		status[k] = v
	}
	return map[string]any{
		"region-a configmaps catalyst":       []obj{rotStatus(status)},
		"region-a configmaps flux-system":    []obj{okMap("flux-system", "sovereign-variables", obj{"CLOUD_KEY_QUIET_HOURS": "1", "CLOUD_KEY_DISABLED_DAYS": "1"})},
		"region-a configmaps catalyst-infra": []obj{okMap("catalyst-infra", "etcd-snapshot-key", obj{"version": "aaaaaaaaaaaaaaaa-01234567-to"})},
		"region-a nodes ":                    []obj{okNode("n1", okPrint)},
	}
}

// okFile is the file of the readings: "at|signer|id on,id off".
func okFile(first string, readings ...string) string {
	var out []string
	for _, r := range readings {
		p := strings.Split(r, "|")
		var keys []string
		for _, k := range strings.Split(p[2], ",") {
			id, state, _ := strings.Cut(k, " ")
			keys = append(keys, fmt.Sprintf(`{"keyId":%q,"active":%t}`, id, state == "on"))
		}
		out = append(out, fmt.Sprintf(`{"at":%q,"signedWith":%q,"keys":[%s]}`, p[0], p[1], strings.Join(keys, ",")))
	}
	return fmt.Sprintf(`{"deploymentId":%q,"firstKeyId":%q,"readings":[%s]}`, okDeployment, first, strings.Join(out, ","))
}

func okCheck(lists map[string]any, file string) ownKeyCheck {
	f := &rotFake{lists: lists}
	return ownKeyCheck{get: f.get, now: func() time.Time { return okNow },
		env: func(k string) string {
			if k == ownKeyListEnv && file != "" {
				return "keys.json"
			}
			return ""
		},
		read: func(string) ([]byte, error) {
			if file == "gone" {
				return nil, errors.New("no such file")
			}
			return []byte(file), nil
		}}
}

func okWant(t *testing.T, name string, c Check, want string) {
	t.Helper()
	r := runCheck(t, "own-key", c, &CheckContext{Deploy: &DeploymentInfo{ID: okDeployment}})
	got := failedSteps(r)
	if want == "" {
		if len(got) != 0 || r.run.Checks[0].Status != Pass {
			t.Errorf("%s: want PASS, got %q", name, got)
		}
		return
	}
	if len(got) != 1 || !strings.Contains(got[0], want) {
		t.Errorf("%s: want one failed step with %q, got %q", name, want, got)
	}
	for _, s := range r.run.Steps {
		if text := fmt.Sprint(s.Evidence); strings.Contains(text, "KEY-FIRST") {
			t.Errorf("%s: the evidence names a whole key id: %s", name, text)
		}
	}
}

// okSkip asserts that a check ends in SKIP, neither passed nor failed, and that
// the reason of its result holds every one of the words.
func okSkip(t *testing.T, name string, c Check, words ...string) {
	t.Helper()
	r := runCheck(t, "own-key", c, &CheckContext{Deploy: &DeploymentInfo{ID: okDeployment}})
	got := r.run.Checks[0]
	if failed := failedSteps(r); len(failed) != 0 || got.Status != Skip {
		t.Errorf("%s: want SKIP, got %s %q", name, got.Status, failed)
		return
	}
	for _, w := range words {
		if !strings.Contains(got.Reason, w) {
			t.Errorf("%s: the reason lacks %q: %s", name, w, got.Reason)
		}
	}
}

// TestOwnKeyEndIsJudgedWhenItIsDue: decision record 0060 gives the two waits 24
// hours and 7 days, so the end of the first key is judged from the eighth day.
func TestOwnKeyEndIsJudgedWhenItIsDue(t *testing.T) {
	const day = 24 * time.Hour
	fresh := okAgo(5 * time.Minute)
	on, off, gone := okFile("KEY-FIRST", fresh+"|KEY-NEW|KEY-FIRST on,KEY-NEW on"), okFile("KEY-FIRST", fresh+"|KEY-NEW|KEY-FIRST off,KEY-NEW on"),
		okFile("KEY-FIRST", okAgo(40*day)+"|KEY-FIRST|KEY-FIRST on", fresh+"|KEY-NEW|KEY-NEW on")
	run := func(replaced time.Duration, edit obj, file string) Check {
		return ownKeyReplacementCheck{okCheck(okLists(replaced, edit), file)}
	}
	from := func(replaced time.Duration) string { return "not due: judged from " + okAgo(replaced-8*day) + " on" }
	switched := obj{ownKeyDisabledAt: okAgo(6 * day)}
	held := obj{ownKeyNoticeKey: `{"reason":"reader-held"}`}

	okSkip(t, "an hour", run(time.Hour, nil, on), from(time.Hour), "neither passed nor failed")
	okSkip(t, "an hour, without a list", run(time.Hour, nil, ""), from(time.Hour))
	okSkip(t, "the seventh day, the first key works", run(7*day, nil, on), from(7*day))
	okSkip(t, "the seventh day, it is switched off", run(7*day, obj{ownKeyDisabledAt: okAgo(5 * day)}, off), from(7*day))
	okSkip(t, "a minute before", run(8*day-time.Minute, nil, on), from(8*day-time.Minute))
	okSkip(t, "a notice of a wait", run(2*day, held, on), from(2*day), "reader-held")

	okWant(t, "the eighth day, the first key works", run(8*day, nil, on), "the first key still works")
	okWant(t, "the eighth day, without a list, never switched off", run(8*day, nil, ""), "records no switch-off")
	okSkip(t, "the eighth day, without a list, switched off", run(8*day, switched, ""), "not proven", ownKeyListEnv)
	okSkip(t, "no replacement and no list", run(0, obj{ownKeyReplacedAt: "", ownKeyNoticeKey: `{"reason":"no-api"}`}, ""), "not judged", ownKeyListEnv, "SOV-G13")
	okWant(t, "ended without a replacement, no list", run(0, obj{ownKeyReplacedAt: "", ownKeyEndedAt: okAgo(day)}, ""), "cloudKey.replacedAt is missing")
	okWant(t, "ended too early, no list", run(3*day, obj{ownKeyDisabledAt: okAgo(3*day - time.Hour)}, ""), "less than 24h0m0s after")
	okWant(t, "the eighth day, it is switched off", run(8*day, switched, off), "")
	okWant(t, "the eighth day, a notice stands", run(8*day, obj{ownKeyDisabledAt: okAgo(6 * day), ownKeyNoticeKey: `{"reason":"end-refused"}`}, off), "end-refused")
	okWant(t, "the ninth day, it is deleted", run(9*day, obj{ownKeyDisabledAt: okAgo(8 * day), ownKeyEndedAt: okAgo(day)}, gone), "")
	okWant(t, "the ninth day, the new key does not work", run(9*day, switched, okFile("KEY-FIRST", fresh+"|OTHER|KEY-FIRST off,KEY-NEW off")), "no new key")
}

// TestOwnKeyKeptIsNoProofOfAnEnd: a first key that something else uses is never
// ended, so no age of the installation makes its end due.
func TestOwnKeyKeptIsNoProofOfAnEnd(t *testing.T) {
	const day = 24 * time.Hour
	fresh := okAgo(5 * time.Minute)
	on, off := okFile("KEY-FIRST", fresh+"|KEY-NEW|KEY-FIRST on,KEY-NEW on"), okFile("KEY-FIRST", fresh+"|KEY-NEW|KEY-FIRST off,KEY-NEW on")
	run := func(edit obj, file string) Check { return ownKeyReplacementCheck{okCheck(okLists(20*day, edit), file)} }
	with := func(m obj, key, v string) obj {
		out := obj{key: v}
		for k, x := range m {
			out[k] = x
		}
		return out
	}
	given := obj{ownKeyShared: "true", ownKeyReplacedAt: "", ownKeyNoticeKey: `{"reason":"shared-key"}`, ownKeyPrints: `{"current":"first","old":""}`}
	left := obj{ownKeyNoticeKey: `{"reason":"shared-key","fingerprint":"first"}`}

	okSkip(t, "a shared key given at the start", run(given, ""), "the first key is kept", "SOV-G21")
	okSkip(t, "replaced by the owner, the first one left", run(left, on), "the first key is kept", "lists it as switched on")
	okSkip(t, "the same without a list", run(left, ""), "the first key is kept", "gave no list")

	okWant(t, "kept and switched off", run(with(given, ownKeyDisabledAt, okAgo(day)), ""), "must be kept")
	okWant(t, "kept and deleted", run(with(given, ownKeyEndedAt, okAgo(day)), ""), "must be kept")
	okWant(t, "left and switched off", run(with(left, ownKeyDisabledAt, okAgo(day)), off), "must be kept")
	okWant(t, "left, and off in the cloud", run(left, off), "does not list it as switched on")
	okWant(t, "a notice of a key left earlier", run(obj{ownKeyNoticeKey: `{"reason":"shared-key","fingerprint":"older"}`}, on), "the first key still works")
	okWant(t, "the new key is shared", run(obj{ownKeyShared: "true"}, on), "serves this Sovereign alone")
}

func TestOwnKeyReplacementCheck(t *testing.T) {
	const day = 24 * time.Hour
	fresh := okAgo(5 * time.Minute)
	both, off, gone := okFile("KEY-FIRST", fresh+"|KEY-NEW|KEY-FIRST on,KEY-NEW on"), okFile("KEY-FIRST", fresh+"|KEY-NEW|KEY-FIRST off,KEY-NEW on"),
		okFile("KEY-FIRST", okAgo(40*day)+"|KEY-FIRST|KEY-FIRST on", fresh+"|KEY-NEW|KEY-NEW on")
	with := func(m map[string]any, key string, v any) map[string]any { m[key] = v; return m }
	longer := func(m map[string]any) map[string]any {
		return with(m, "region-a configmaps flux-system", []obj{okMap("flux-system", "sovereign-variables", obj{"CLOUD_KEY_QUIET_HOURS": "240"})})
	}
	ended := obj{ownKeyDisabledAt: okAgo(9 * day), ownKeyEndedAt: okAgo(day), "cloudKey.state": "settled", ownKeyPrints: `{"current":"new","old":""}`}
	for name, c := range map[string]struct {
		lists map[string]any
		file  string
		want  string
	}{
		"it is deleted":                    {okLists(12*day, ended), gone, ""},
		"no snapshot unit":                 {with(okLists(12*day, ended), "region-a configmaps catalyst-infra", []obj{}), gone, ""},
		"no status":                        {with(okLists(time.Hour, nil), "region-a configmaps catalyst", []obj{}), both, "does not exist"},
		"the status is not read":           {with(okLists(time.Hour, nil), "region-a configmaps catalyst", errors.New("timeout")), both, "timeout"},
		"no mark":                          {okLists(time.Hour, obj{ownKeyShared: ""}), both, "serves this Sovereign alone"},
		"a notice":                         {okLists(time.Hour, obj{ownKeyReplacedAt: "", ownKeyNoticeKey: `{"reason":"right-missing"}`}), both, "right-missing"},
		"a reader is on the old":           {okLists(time.Hour, obj{ownKeyReplacedAt: ""}), both, "cloudKey.replacedAt is missing"},
		"no key in use":                    {okLists(time.Hour, obj{ownKeyPrints: ""}), both, "names no key in use"},
		"the old key in use":               {okLists(time.Hour, obj{ownKeyPrints: `{"current":"a","old":"a"}`}), both, "the old key as the one in use"},
		"a node on the old key":            {with(okLists(time.Hour, nil), "region-a nodes ", []obj{okNode("n1", okPrint), okNode("n2", "cccc")}), both, "the node n2 is not on the new key"},
		"no control-plane node":            {with(okLists(time.Hour, nil), "region-a nodes ", []obj{}), both, "no control-plane node"},
		"the way back":                     {with(okLists(time.Hour, nil), "region-a configmaps catalyst-infra", []obj{okMap("catalyst-infra", "etcd-snapshot-key", obj{"version": "aaaaaaaaaaaaaaaa-01234567-back"})}), both, "which is no new key"},
		"off too early":                    {okLists(day, obj{ownKeyDisabledAt: okAgo(2 * time.Hour)}), off, "less than 24h0m0s after"},
		"a longer wait broken":             {longer(okLists(3*day, obj{ownKeyDisabledAt: okAgo(day)})), off, "less than 240h0m0s after"},
		"deleted too early":                {okLists(12*day, obj{ownKeyDisabledAt: okAgo(6 * day), ownKeyEndedAt: okAgo(day)}), gone, "less than 168h0m0s after"},
		"deleted, never off":               {okLists(12*day, obj{ownKeyEndedAt: okAgo(day)}), gone, "no time records"},
		"still there after both":           {okLists(11*day, nil), both, "the first key still works"},
		"still off after both":             {okLists(11*day, obj{ownKeyDisabledAt: okAgo(9 * day)}), off, "still in the list"},
		"deleted and still listed":         {okLists(12*day, ended), off, "the cloud still lists it"},
		"gone, not recorded":               {okLists(3*day, nil), gone, "does not say that the Sovereign deleted it"},
		"off, not recorded":                {okLists(3*day, nil), off, "does not say so"},
		"recorded off, and on":             {okLists(3*day, obj{ownKeyDisabledAt: okAgo(day)}), both, "lists it as switched on"},
		"no new key":                       {okLists(time.Hour, nil), okFile("KEY-FIRST", fresh+"|OTHER|KEY-FIRST on"), "no new key"},
		"the list is not read":             {okLists(time.Hour, nil), "gone", "no such file"},
		"the list has no readings":         {okLists(time.Hour, nil), okFile("KEY-FIRST"), "holds no reading"},
		"never seen, deleted":              {okLists(12*day, ended), okFile("KEY-FIRST", fresh+"|KEY-NEW|KEY-NEW on"), "ever listed the first key"},
		"a wrong first key, waiting":       {okLists(3*day, nil), okFile("KEY-WRONG", fresh+"|KEY-NEW|KEY-FIRST on,KEY-NEW on"), "ever listed the first key"},
		"the list of another installation": {okLists(12*day, ended), strings.Replace(gone, okDeployment, "fedcba9876543210", 1), "is the list of the installation \"fedcba9876543210\", and this run judges"},
		"the list names no installation":   {okLists(12*day, ended), strings.Replace(gone, okDeployment, "", 1), "does not name its installation"},
		"the first key is unnamed":         {okLists(time.Hour, nil), okFile("", fresh+"|KEY-NEW|KEY-NEW on"), "does not name the first key"},
		"an old reading":                   {okLists(3*day, nil), okFile("KEY-FIRST", okAgo(2*time.Hour)+"|KEY-NEW|KEY-FIRST on,KEY-NEW on"), "not of this run"},
		"signed with the first key":        {okLists(time.Hour, nil), okFile("KEY-FIRST", fresh+"|KEY-FIRST|KEY-FIRST on,KEY-NEW on"), "starts its quiet time again"},
		"the signer is not told":           {okLists(time.Hour, nil), okFile("KEY-FIRST", fresh+"||KEY-FIRST on,KEY-NEW on"), "which key signed it"},
		"a key without its state":          {okLists(time.Hour, nil), `{"deploymentId":"` + okDeployment + `","firstKeyId":"KEY-FIRST","readings":[{"at":"` + fresh + `","signedWith":"KEY-NEW","keys":[{"keyId":"KEY-NEW"}]}]}`, "without its id or its state"},
	} {
		okWant(t, name, ownKeyReplacementCheck{okCheck(c.lists, c.file)}, c.want)
	}
	okSkip(t, "a longer wait holds", ownKeyReplacementCheck{okCheck(longer(okLists(11*day, nil)), both)}, "not due: judged from "+okAgo(-6*day)+" on")
}

func TestSharedKeyKeptCheck(t *testing.T) {
	const day = 24 * time.Hour
	before, fresh := okAgo(40*day)+"|T|KEY-FIRST on,B off", okAgo(5*time.Minute)+"|T|"
	shared := func(edit obj) map[string]any {
		m := obj{ownKeyShared: "true", ownKeyReplacedAt: ""}
		for k, v := range edit {
			m[k] = v
		}
		return okLists(0, m)
	}
	for name, c := range map[string]struct {
		lists map[string]any
		file  string
		want  string
	}{
		"nothing changed":             {shared(nil), okFile("KEY-FIRST", before, fresh+"B off,KEY-FIRST on"), ""},
		"no mark, nothing changed":    {shared(obj{ownKeyShared: ""}), okFile("KEY-FIRST", before, fresh+"B off,KEY-FIRST on"), ""},
		"alone: nothing to hold":      {shared(obj{ownKeyShared: "false"}), "", ""},
		"a key more":                  {shared(nil), okFile("KEY-FIRST", before, fresh+"KEY-FIRST on,B off,C on"), "the user's keys changed"},
		"no mark, a key more":         {shared(obj{ownKeyShared: ""}), okFile("KEY-FIRST", before, fresh+"KEY-FIRST on,B off,C on"), "the user's keys changed"},
		"a key less":                  {shared(nil), okFile("KEY-FIRST", before, fresh+"KEY-FIRST on"), "the user's keys changed"},
		"a key switched off":          {shared(nil), okFile("KEY-FIRST", before, fresh+"KEY-FIRST off,B off"), "the user's keys changed"},
		"another key":                 {shared(nil), okFile("KEY-FIRST", before, fresh+"C on,B off"), "the user's keys changed"},
		"changed and changed back":    {shared(nil), okFile("KEY-FIRST", before, okAgo(day)+"|T|KEY-FIRST off,B off", fresh+"KEY-FIRST on,B off"), "the user's keys changed"},
		"no reading before":           {shared(nil), okFile("KEY-FIRST", fresh+"KEY-FIRST on"), "not from before the end of the cutover"},
		"no reading of this run":      {shared(nil), okFile("KEY-FIRST", before, okAgo(3*time.Hour)+"|T|KEY-FIRST on,B off"), "not of this run"},
		"too soon after the cutover":  {shared(obj{"cutoverFinishedAt": okAgo(time.Hour)}), okFile("KEY-FIRST", before, fresh+"KEY-FIRST on,B off"), "less than 2h0m0s after the cutover"},
		"the cutover is not complete": {shared(obj{"cutoverFinishedAt": ""}), okFile("KEY-FIRST", before, fresh+"KEY-FIRST on,B off"), "not complete"},
		"no list":                     {shared(nil), "", "names no file"},
		"the first key is unnamed":    {shared(nil), okFile("", before, fresh+"B off,KEY-FIRST on"), "does not name the first key"},
		"the first key never seen":    {shared(nil), okFile("KEY-WRONG", before, fresh+"B off,KEY-FIRST on"), "ever listed the first key"},
		"another installation's list": {shared(nil), strings.Replace(okFile("KEY-FIRST", before, fresh+"B off,KEY-FIRST on"), okDeployment, "fedcba9876543210", 1), "is the list of the installation"},
	} {
		okWant(t, name, sharedKeyKeptCheck{okCheck(c.lists, c.file)}, c.want)
	}
}

// TestOwnKeyListNeedsAnInstallation: a run that cannot say what it judges takes
// no list, not even one that names nothing either.
func TestOwnKeyListNeedsAnInstallation(t *testing.T) {
	c := okCheck(nil, strings.Replace(okFile("KEY-FIRST", okAgo(time.Minute)+"|KEY-NEW|KEY-NEW on"), okDeployment, "", 1))
	for name, cc := range map[string]*CheckContext{"no deployment": {}, "a deployment without its id": {Deploy: &DeploymentInfo{}}} {
		if _, err := c.list(cc); err == nil || !strings.Contains(err.Error(), "does not know which installation") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOwnKeyChecksAreRegistered(t *testing.T) {
	a, okA := registry["SOV-G20"].(ownKeyReplacementCheck)
	b, okB := registry["SOV-G21"].(sharedKeyKeptCheck)
	if !okA || !okB || a.get == nil || a.now == nil || a.env == nil || a.read == nil || b.get == nil || b.now == nil || b.env == nil || b.read == nil {
		t.Fatal("the checks SOV-G20 and SOV-G21 are not registered with their reads and clock")
	}
}
