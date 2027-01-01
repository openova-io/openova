package store

import (
	"slices"
	"testing"
	"time"
)

// step is something that happens to the record of the app "a".
type step func(*Tenant)

// ask begins a request the way a change does: it raises the version.
func ask(state string) step {
	return func(t *Tenant) {
		t.BeginAppRequest(state, "a")
		t.Version++
	}
}

// about runs do with the number of the nth request on a record of version 3.
func about(nth int64, do func(t *Tenant, n int64)) step {
	return func(t *Tenant) { do(t, nth+4) }
}

func ended(became AppOutcome) func(*Tenant, int64) {
	return func(t *Tenant, n int64) { t.AppRequestEnded(n, became, "a") }
}

// Two processes, or one that ended and the next one, can have a request for
// the same app on the way at once. Whatever becomes of each, no mark stays
// that nobody ends.
func TestTwoRequestsOnTheWay(t *testing.T) {
	install, remove := ask("installing"), ask("uninstalling")
	taken, back := (*Tenant).AppRequestTaken, (*Tenant).TakeBackAppRequest
	lost := func(t *Tenant) { t.endLostAppRequests(time.Now().Add(2 * appRequestLife)) }
	for name, c := range map[string]struct {
		steps  []step
		listed bool
		state  string
	}{
		"both taken back, the first one first": {[]step{install, remove, about(1, back), about(2, back)}, false, ""},
		"both taken back, the last one first":  {[]step{install, remove, about(2, back), about(1, back)}, false, ""},
		"the workers of both are gone":         {[]step{install, remove, lost}, false, ""},
		"only the first is taken":              {[]step{install, remove, about(1, taken), about(2, back)}, true, "installing"},
		"only the last is taken":               {[]step{install, remove, about(2, taken), about(1, back)}, true, "uninstalling"},
		"the first ends, the last is taken back": {
			[]step{install, about(1, taken), remove, about(1, ended(AppReady)), about(2, back)}, true, ""},
		"the first fails, the last is taken back": {
			[]step{install, about(1, taken), remove, about(1, ended(AppFailed)), about(2, back)}, true, "failed"},
		"the first ends untaken, both workers are gone": {
			[]step{install, remove, about(1, ended(AppReady)), lost}, true, ""},
		"the last ends, the first is taken back": {
			[]step{install, remove, about(2, ended(AppRemoved)), about(1, back)}, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			o := &Tenant{Version: 3}
			for _, s := range c.steps {
				s(o)
			}
			if listed := slices.Contains(o.Apps, "a"); listed != c.listed || o.AppStates["a"] != c.state || len(o.AppUndos) != 0 {
				t.Fatalf("listed %v with the mark %q and %d to undo, want %v with %q and none",
					listed, o.AppStates["a"], len(o.AppUndos), c.listed, c.state)
			}
		})
	}
}

// The installs of a launch are later than every request before the launch and
// earlier than every one after it, also on a record without a version.
func TestTheNumberOfALaunch(t *testing.T) {
	o := &Tenant{}
	first := o.LaunchAppRequest()
	before := o.BeginAppRequest("uninstalling", "a")
	o.Version += 2 // the request and what became of it
	launch := o.LaunchAppRequest()
	after := o.BeginAppRequest("uninstalling", "a")
	if first <= 0 || before <= first || launch <= before || after <= launch {
		t.Fatalf("numbers %d, %d, %d, %d, want them to rise from above 0", first, before, launch, after)
	}
}
