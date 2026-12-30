package ownerkey

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

var (
	currentPrint = strings.Repeat("c", 64)
	oldPrint     = strings.Repeat("0", 64)
)

func (r *rig) mark(claims *auth.Claims, body string) *httptest.ResponseRecorder {
	return r.call(r.route.MarkShared, http.MethodPost, claims, "application/json", body)
}

// TestTheOldKeyIsSwitchedOff: the notice shows the state and its date, and the
// owner can say that something still uses the old key.
func TestTheOldKeyIsSwitchedOff(t *testing.T) {
	r := noticeRig(t, "no-api", "false")
	r.status[stateKey], r.status[noticeKey] = stateDisabled, ""
	r.status[disabledAtKey], r.status[replacedAtKey] = "2026-12-28T11:00:00Z", "2026-12-28T10:00:00Z"
	_, v := r.read(t, owner)
	if v.State != stateDisabled || v.FirstKeyDisabledAt != "2026-12-28T11:00:00Z" || v.Notice != nil || !reflect.DeepEqual(v.CanMarkShared, []string{"current", "old"}) {
		t.Errorf("%+v", v)
	}
	r.status[stateKey] = stateSettled
	r.status[firstKeyEndedAtKey] = "2027-01-04T11:00:00Z"
	if _, v := r.read(t, owner); v.FirstKeyDisabledAt != "" || !reflect.DeepEqual(v.CanMarkShared, []string{"current"}) {
		t.Errorf("after its end: %+v", v)
	}
}

// TestANoticeBesideAnyState: a run that works, or a key that is switched off,
// does not hide what the owner has to know.
func TestANoticeBesideAnyState(t *testing.T) {
	for _, state := range []string{"first", stateReplacing, stateDisabled, stateSettled, "notice"} {
		r := noticeRig(t, "still-used", "false")
		r.status[stateKey] = state
		if _, v := r.read(t, owner); v.State != state || v.Notice == nil {
			t.Errorf("%s: %+v", state, v)
		}
		if w := r.check(owner); w.Code != http.StatusOK || r.job.starts != 1 {
			t.Errorf("%s: check %d, starts %d", state, w.Code, r.job.starts)
		}
	}
}

func TestTheKeysThatCanBeMarked(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(map[string]string)
		want   []string
	}{
		"both":                       {func(map[string]string) {}, []string{"current", "old"}},
		"the current one is shared":  {func(m map[string]string) { m[sharedKey] = "" }, []string{"old"}},
		"the old one was left alone": {func(m map[string]string) { m[noticeKey] = strings.ReplaceAll(m[noticeKey], "no-api", "shared-key") }, []string{"current"}},
		"the old one has ended":      {func(m map[string]string) { m[firstKeyEndedAtKey] = "x" }, []string{"current"}},
		"no fingerprints":            {func(m map[string]string) { m[fingerprintsKey] = "" }, []string{}},
		"fingerprints of a new form": {func(m map[string]string) { m[fingerprintsKey] = `{"current":"x","old":"y"}` }, []string{}},
	} {
		r := noticeRig(t, "no-api", "false")
		tc.change(r.status)
		w, v := r.read(t, owner)
		if !reflect.DeepEqual(v.CanMarkShared, tc.want) {
			t.Errorf("%s: %v, want %v", name, v.CanMarkShared, tc.want)
		}
		if strings.Contains(w.Body.String(), currentPrint) || strings.Contains(w.Body.String(), oldPrint) {
			t.Errorf("%s: the answer holds a fingerprint", name)
		}
	}
}

// TestAMarkIsOnlyAdded: a key that is marked stays marked, beside every other.
func TestAMarkIsOnlyAdded(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		change func(*rig)
		result string
		want   []string // nil: nothing is written
		starts int
	}{
		"the key in use":           {`{"key":"current"}`, func(*rig) {}, "marked", []string{currentPrint}, 1},
		"the key before it":        {`{"key":"old"}`, func(*rig) {}, "marked", []string{oldPrint}, 1},
		"beside another":           {`{"key":"old"}`, func(r *rig) { r.store.held = map[string]any{"fingerprints": []any{"a"}} }, "marked", []string{"a", oldPrint}, 1},
		"beside the replaced ones": {`{"key":"old"}`, func(r *rig) { r.store.held = map[string]any{"replaced": []any{"b"}} }, "marked", []string{oldPrint}, 1},
		"marked already":           {`{"key":"old"}`, func(r *rig) { r.store.held = map[string]any{"fingerprints": []any{oldPrint}} }, "marked", nil, 1},
		"a run works":              {`{"key":"old"}`, func(r *rig) { r.job.running = true }, "marked", []string{oldPrint}, 0},
		"no job yet":               {`{"key":"old"}`, func(r *rig) { r.job.runErr = ErrNoReplacement }, "marked-not-started", []string{oldPrint}, 0},
		"a start that fails":       {`{"key":"old"}`, func(r *rig) { r.job.startErr = errors.New("x") }, "marked-not-started", []string{oldPrint}, 1},
		"while the pivot fails":    {`{"key":"old"}`, func(r *rig) { r.status["cutoverComplete"], r.status["failedStep"] = "", pivotStep }, "marked", []string{oldPrint}, 1},
	} {
		r := noticeRig(t, "still-used", "false")
		tc.change(r)
		w := r.mark(owner, tc.body)
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"result":"`+tc.result+`"}` || r.job.starts != tc.starts {
			t.Errorf("%s: %d %s, starts %d", name, w.Code, w.Body, r.job.starts)
		}
		var want []stored
		if tc.want != nil {
			want = []stored{{"secret", "catalyst/cloud/aws/sovereign-shared", map[string]any{"fingerprints": tc.want}}}
			if gone, ok := r.store.held["replaced"]; ok {
				want[0].data["replaced"] = gone // the entry holds it as well: no mark removes it
			}
		}
		if !reflect.DeepEqual(r.store.writes, want) {
			t.Errorf("%s: stored %+v, want %+v", name, r.store.writes, want)
		}
		if len(r.events) != 1 || r.events[0].AuditType != "cloud-key-marked-shared" || r.events[0].Result != "ok" ||
			strings.Contains(r.events[0].Detail+r.log.String()+w.Body.String(), oldPrint) {
			t.Errorf("%s: events %+v", name, r.events)
		}
	}
}

func TestAMarkIsRefused(t *testing.T) {
	admin := &auth.Claims{Email: "a@example.test", Tier: "admin"}
	for name, tc := range map[string]struct {
		claims *auth.Claims
		body   string
		change func(*rig)
		status int
		code   string
	}{
		"no session":              {nil, `{"key":"old"}`, func(*rig) {}, 401, "unauthenticated"},
		"an administrator":        {admin, `{"key":"old"}`, func(*rig) {}, 403, "owner-only"},
		"a way back":              {owner, `{"key":"old","shared":false}`, func(*rig) {}, 400, "invalid-body"},
		"another key":             {owner, `{"key":"next"}`, func(*rig) {}, 400, "invalid-body"},
		"a fingerprint":           {owner, `{"key":"old","fingerprint":"` + oldPrint + `"}`, func(*rig) {}, 400, "invalid-body"},
		"no key":                  {owner, `{}`, func(*rig) {}, 400, "invalid-body"},
		"no store":                {owner, `{"key":"old"}`, func(r *rig) { r.noStore = true }, 503, "store-unavailable"},
		"no status":               {owner, `{"key":"old"}`, func(r *rig) { r.statErr = errors.New("x") }, 503, "status-unavailable"},
		"no fingerprint":          {owner, `{"key":"old"}`, func(r *rig) { r.status[fingerprintsKey] = `{"current":"x"}` }, 409, "no-such-key"},
		"no cloud":                {owner, `{"key":"old"}`, func(r *rig) { r.cloudNo = errors.New("x") }, 503, "cloud-unavailable"},
		"a cloud that is a path":  {owner, `{"key":"old"}`, func(r *rig) { r.cloud.Provider = "../x" }, 503, "cloud-unavailable"},
		"the store refuses":       {owner, `{"key":"old"}`, func(r *rig) { r.store.err = errors.New(oldPrint) }, 502, "store-failed"},
		"a replaced key":          {owner, `{"key":"old"}`, func(r *rig) { r.store.held = map[string]any{"replaced": []any{oldPrint}} }, 422, "is-replaced-key"},
		"a list of another form":  {owner, `{"key":"old"}`, func(r *rig) { r.store.held = map[string]any{"fingerprints": "a"} }, 502, "store-failed"},
		"an entry of another one": {owner, `{"key":"old"}`, func(r *rig) { r.store.held = map[string]any{"fingerprints": []any{1}} }, 502, "store-failed"},
	} {
		r := noticeRig(t, "still-used", "false")
		tc.change(r)
		w := r.mark(tc.claims, tc.body)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), `"`+tc.code+`"`) || len(r.store.writes) != 0 || r.job.starts != 0 || len(r.events) != 1 {
			t.Errorf("%s: %d %s, writes %d, starts %d, events %d", name, w.Code, w.Body, len(r.store.writes), r.job.starts, len(r.events))
		}
		if strings.Contains(r.log.String(), oldPrint) {
			t.Errorf("%s: the log holds a fingerprint", name)
		}
	}
}

// TestAKeyAfterAFailedPivot: the step is over and nothing was asked for; the
// owner's key is laid where the step looks first, and the chain starts again.
func TestAKeyAfterAFailedPivot(t *testing.T) {
	r := newRig()
	delete(r.status, RequestKey)
	_, v := r.read(t, owner)
	if n := v.Notice; n == nil || n.Reason != ReasonPivotFailed || !n.TakesKey || n.MayDeleteOldKey || n.Provider != "aws" || !reflect.DeepEqual(n.Fields, []string{"access_key", "secret_key"}) {
		t.Fatalf("%+v", v.Notice)
	}
	w := r.put(owner, "application/json", goodBody)
	if w.Code != http.StatusOK || len(r.store.writes) != 2 || r.store.writes[1].path != nextKey || r.fires != 1 || r.job.starts != 0 {
		t.Errorf("%d %s, %+v, engine %d, job %d", w.Code, w.Body, r.store.writes, r.fires, r.job.starts)
	}
	r = newRig()
	delete(r.status, RequestKey)
	r.cloud.Minted = true
	if _, v := r.read(t, owner); v.Notice != nil {
		t.Errorf("a cloud whose key the platform mints asks for one: %+v", v.Notice)
	}
}

// TestAKeyAfterTheCutoverWithoutANotice: the owner may change the key any day,
// also under the first address of the route, which cannot say whether the key
// is shared.
func TestAKeyAfterTheCutoverWithoutANotice(t *testing.T) {
	for _, reason := range []string{"", "still-used"} {
		r := noticeRig(t, reason, "false")
		if reason == "" {
			r.status[noticeKey], r.status[stateKey] = "", stateSettled
		}
		w := r.put(owner, "application/json", goodBody)
		if w.Code != http.StatusOK || len(r.store.writes) != 2 || r.store.writes[1].data["shared"] != true || r.job.starts != 1 || r.fires != 0 {
			t.Errorf("%q: %d %s, %+v, job %d", reason, w.Code, w.Body, r.store.writes, r.job.starts)
		}
	}
}

func TestDepsWithoutACloudAreNoKey(t *testing.T) {
	d := DepsOf(nil, nil, nil, nil, nil)
	if _, err := d.Cloud(context.Background()); err == nil {
		t.Error("a cloud that is not wired is no error")
	}
}

// TestAKeyEnteredDuringAReplacement: it is stored and not lost. While the old
// key is switched off it waits, and the answer says until when; else the
// replacement takes it at its next look. A run that works is not doubled.
func TestAKeyEnteredDuringAReplacement(t *testing.T) {
	for name, tc := range map[string]struct {
		state   string
		running bool
		result  string
		starts  int
		until   string
	}{
		"the key is being replaced":   {stateReplacing, false, "stored", 1, ""},
		"a run works":                 {stateReplacing, true, "stored", 0, ""},
		"the old key is switched off": {stateDisabled, false, "waiting", 0, "2027-01-04T11:00:00Z"},
	} {
		r := noticeRig(t, "", "false")
		r.status[noticeKey], r.status[stateKey], r.status[disabledAtKey] = "", tc.state, "2026-12-28T11:00:00Z"
		r.job.running = tc.running
		_, v := r.read(t, owner)
		if v.Waiting != nil || v.Enter == nil || v.Enter.Provider != "aws" || !reflect.DeepEqual(v.Enter.Fields, []string{"access_key", "secret_key"}) {
			t.Errorf("%s: before the key %+v", name, v)
		}
		w := r.put(owner, "application/json", goodBody)
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"result":"`+tc.result+`"}` || r.job.starts != tc.starts ||
			len(r.store.writes) != 2 || r.store.writes[1].path != nextKey {
			t.Fatalf("%s: %d %s, starts %d, %+v", name, w.Code, w.Body, r.job.starts, r.store.writes)
		}
		r.store.held = r.store.writes[1].data
		w, v = r.read(t, owner)
		if v.Waiting == nil || v.Waiting.Since != "2026-12-25T08:00:00Z" || v.Waiting.Until != tc.until {
			t.Errorf("%s: %+v", name, v.Waiting)
		}
		r.noKey(t, w)
		if strings.Contains(w.Body.String(), ownPrint()) {
			t.Errorf("%s: the answer holds a fingerprint", name)
		}
		r.status[fingerprintsKey] = `{"current":"` + ownPrint() + `"}`
		if _, v := r.read(t, owner); v.Waiting != nil {
			t.Errorf("%s: the key in use waits: %+v", name, v.Waiting)
		}
	}
}

// TestNoFormWithoutAJob: a form whose key nothing would take is not offered.
func TestNoFormWithoutAJob(t *testing.T) {
	r := noticeRig(t, "still-used", "false")
	r.job.runErr = ErrNoReplacement
	if _, v := r.read(t, owner); v.Enter != nil {
		t.Errorf("%+v", v.Enter)
	}
}

func (r *rig) unused(claims *auth.Claims, body string) *httptest.ResponseRecorder {
	return r.call(r.route.MarkUnused, http.MethodPost, claims, "application/json", body)
}

// theOld is the owner's word on the key that the page showed.
var theOld = `{"key":"old","fingerprint":"` + oldPrint + `"}`

// askedRig is a Sovereign on its new key whose notice speaks of the old one.
func askedRig(t *testing.T, reason string) *rig {
	r := noticeRig(t, reason, "false")
	r.status[replacedAtKey] = "2026-12-28T10:00:00Z"
	return r
}

// TestNobodyIsToldToEndASharedKey: the notice was written before the owner
// marked the old key; what it offers is judged by the mark of now.
func TestNobodyIsToldToEndASharedKey(t *testing.T) {
	for _, reason := range []string{"use-unreadable", "end-refused", "first-key-still-valid"} {
		for name, tc := range map[string]struct {
			change func(*rig)
			keep   bool
			can    []string
		}{
			"no mark":                {func(*rig) {}, false, []string{"current", "old"}},
			"another key's mark":     {func(r *rig) { r.store.held = map[string]any{"fingerprints": []any{currentPrint}} }, false, []string{"current", "old"}},
			"its mark":               {func(r *rig) { r.store.held = map[string]any{"fingerprints": []any{"a", oldPrint}} }, true, []string{"current"}},
			"a list of another form": {func(r *rig) { r.store.held = map[string]any{"fingerprints": oldPrint} }, true, []string{"current", "old"}},
			"no store":               {func(r *rig) { r.noStore = true }, true, []string{"current", "old"}},
		} {
			r := askedRig(t, reason)
			tc.change(r)
			_, v := r.read(t, owner)
			n := v.Notice
			if n.KeepOldKey != tc.keep || (n.MayDeleteOldKey || n.CanConfirmUnused) == tc.keep || (n.Fingerprint == oldPrint) != n.CanConfirmUnused || !n.CanConfirmUnused && n.Fingerprint != "" || !reflect.DeepEqual(v.CanMarkShared, tc.can) {
				t.Errorf("%s, %s: %+v, can mark %v", reason, name, n, v.CanMarkShared)
			}
		}
	}
	r := askedRig(t, "first-key-still-valid")
	r.status[fingerprintsKey] = ""
	r.status[noticeKey] = strings.ReplaceAll(r.status[noticeKey], oldPrint, "")
	if _, v := r.read(t, owner); v.Notice.MayDeleteOldKey || !v.Notice.KeepOldKey {
		t.Errorf("a key without a fingerprint: %+v", v.Notice)
	}
}

// TestNoticeOfAnotherKeyThanTheOldOne: the marks and the acts speak of the old
// key of the status, so a notice that names another key offers none of them.
func TestNoticeOfAnotherKeyThanTheOldOne(t *testing.T) {
	left := strings.Repeat("e", 64)
	for _, reason := range []string{"use-unreadable", "end-refused", "first-key-still-valid"} {
		for name, tc := range map[string]struct {
			print, old, replacedAt string
			earlier, keep          bool
		}{
			"a key left earlier":                    {left, oldPrint, "2026-12-28T10:00:00Z", true, false},
			"a key left earlier, no old key now":    {left, "", "2026-12-28T10:00:00Z", true, false},
			"a key left earlier, readers on an old": {left, oldPrint, "", true, false},
			"the key in use":                        {currentPrint, oldPrint, "2026-12-28T10:00:00Z", true, false},
			"it does not say which":                 {"", oldPrint, "2026-12-28T10:00:00Z", false, true},
			"nobody knows which":                    {"", "", "2026-12-28T10:00:00Z", false, true},
		} {
			r := askedRig(t, reason)
			r.status[noticeKey] = `{"reason":"` + reason + `","provider":"aws","fields":["access_key"],"keyIdEnd":"ED01","fingerprint":"` + tc.print + `"}`
			r.status[fingerprintsKey] = `{"current":"` + currentPrint + `","old":"` + tc.old + `"}`
			r.status[replacedAtKey] = tc.replacedAt
			w, v := r.read(t, owner)
			n := v.Notice
			if n.MayDeleteOldKey || n.CanConfirmUnused || n.EarlierKey != tc.earlier || n.KeepOldKey != tc.keep || n.KeyIDEnd != "ED01" {
				t.Errorf("%s, %s: %+v", reason, name, n)
			}
			if strings.Contains(w.Body.String(), left) || strings.Contains(w.Body.String(), currentPrint) || strings.Contains(w.Body.String(), oldPrint) {
				t.Errorf("%s, %s: the answer holds a fingerprint", reason, name)
			}
			if w := r.unused(owner, theOld); w.Code != http.StatusConflict || len(r.store.writes) != 0 {
				t.Errorf("%s, %s: the old key was confirmed under a notice of another one: %d", reason, name, w.Code)
			}
		}
	}
}

// TestTheOwnerSaysThatNothingElseUsesTheOldKey: the word goes beside the marks
// and one run is started; the Sovereign ends the key, no person does.
func TestTheOwnerSaysThatNothingElseUsesTheOldKey(t *testing.T) {
	r := askedRig(t, "use-unreadable")
	r.store.held = map[string]any{"fingerprints": []any{"a"}, "replaced": []any{"b"}}
	w := r.unused(owner, theOld)
	want := []stored{{"secret", "catalyst/cloud/aws/sovereign-shared", map[string]any{"fingerprints": []any{"a"}, "replaced": []any{"b"}, "unused": []string{oldPrint}}}}
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"result":"marked"}` || r.job.starts != 1 || !reflect.DeepEqual(r.store.writes, want) {
		t.Errorf("%d %s, starts %d, %+v", w.Code, w.Body, r.job.starts, r.store.writes)
	}
	if len(r.events) != 1 || r.events[0].AuditType != "cloud-key-marked-unused" || r.events[0].Result != "ok" || strings.Contains(r.events[0].Detail+r.log.String(), oldPrint) {
		t.Errorf("events %+v", r.events)
	}
	// The other mark still goes in afterwards, and it wins at every reader.
	r.store.held = map[string]any{"unused": []any{oldPrint}}
	if w := r.mark(owner, `{"key":"old"}`); w.Code != http.StatusOK || len(r.store.writes) != 2 {
		t.Errorf("a mark after it: %d %s", w.Code, w.Body)
	}
}

func TestTheOwnersWordIsRefused(t *testing.T) {
	admin := &auth.Claims{Email: "a@example.test", Tier: "admin"}
	for name, tc := range map[string]struct {
		claims *auth.Claims
		body   string
		change func(*rig)
		status int
		code   string
	}{
		"an administrator": {admin, theOld, func(*rig) {}, 403, "owner-only"},
		"the key in use":   {owner, `{"key":"current"}`, func(*rig) {}, 400, "invalid-body"},
		"no fingerprint":   {owner, `{"key":"old"}`, func(*rig) {}, 409, "not-the-old-key"},
		"a page left open": {owner, theOld, func(r *rig) {

			for _, k := range []string{fingerprintsKey, noticeKey} { // the next replacement asks about the next old key
				r.status[k] = strings.ReplaceAll(r.status[k], oldPrint, strings.Repeat("d", 64))
			}

		}, 409, "not-the-old-key"},
		"a shared key":       {owner, theOld, func(r *rig) { r.store.held = map[string]any{"fingerprints": []any{oldPrint}} }, 409, "is-shared-key"},
		"an unreadable mark": {owner, theOld, func(r *rig) { r.store.held = map[string]any{"fingerprints": "a"} }, 502, "store-failed"},
		"a replaced key":     {owner, theOld, func(r *rig) { r.store.held = map[string]any{"replaced": []any{oldPrint}} }, 422, "is-replaced-key"},
		"another notice": {owner, theOld, func(r *rig) {
			r.status[noticeKey] = strings.ReplaceAll(r.status[noticeKey], "use-unreadable", "still-used")
		}, 409, "not-asked"},
		"no notice":                   {owner, theOld, func(r *rig) { r.status[noticeKey] = "" }, 409, "not-asked"},
		"readers on the old key":      {owner, theOld, func(r *rig) { r.status[replacedAtKey] = "" }, 409, "not-asked"},
		"a Sovereign on a shared key": {owner, theOld, func(r *rig) { r.status[sharedKey] = "" }, 409, "not-asked"},
	} {
		r := askedRig(t, "use-unreadable")
		tc.change(r)
		w := r.unused(tc.claims, tc.body)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), `"`+tc.code+`"`) || len(r.store.writes) != 0 || r.job.starts != 0 || len(r.events) != 1 {
			t.Errorf("%s: %d %s, writes %d, starts %d, events %d", name, w.Code, w.Body, len(r.store.writes), r.job.starts, len(r.events))
		}
	}
}

// TestASharedKeyBesideTheOneInUse: the notice speaks of another key than the
// one in use, so it asks for no new one.
func TestASharedKeyBesideTheOneInUse(t *testing.T) {
	if _, v := noticeRig(t, "shared-key", "false").read(t, owner); v.Notice == nil || v.Notice.TakesKey {
		t.Errorf("%+v", v.Notice)
	}
}
