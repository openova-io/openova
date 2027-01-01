package store

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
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
		"the first ends twice, the last is taken back": {
			[]step{install, about(1, taken), remove, about(1, ended(AppReady)), about(1, ended(AppFailed)), about(2, back)}, true, ""},
		"the last ends twice": {
			[]step{install, remove, about(2, ended(AppFailed)), about(2, ended(AppRemoved)), about(1, ended(AppReady))}, true, "failed"},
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

// A result is told for what was written, once per request, and the last trace of
// each map and list leaves the record with its last entry.
func TestWhatAnOutcomeWrites(t *testing.T) {
	o := &Tenant{Version: 3}
	n := o.BeginAppRequest("installing", "a", "b")
	for i, want := range [][]string{{"a", "b"}, nil} {
		if got := o.AppRequestEnded(n, AppReady, "a", "", "b", "a"); !slices.Equal(got, want) {
			t.Fatalf("outcome %d was written for %v, want %v", i+1, got, want)
		}
	}
	o.TellAppResult(AppResult{ID: "1", Outcome: "ready"})
	o.TellAppResult(AppResult{ID: "1", Outcome: "failed"})
	if len(o.AppResults) != 1 || o.AppResults[0].Outcome != "ready" {
		t.Fatalf("to tell: %v, want the first one", o.AppResults)
	}
	before, err := copyOf(o)
	if err != nil {
		t.Fatal(err)
	}
	o.AppResultsTold("1")
	var gone []string
	for _, op := range changedFields(before, o) {
		if op.Key == "$unset" {
			for _, f := range op.Value.(bson.D) {
				gone = append(gone, f.Key)
			}
		}
	}
	if !slices.Contains(gone, "app_results") || slices.Contains(gone, "app_ended") {
		t.Fatalf("emptied %v, want app_results and not app_ended", gone)
	}
}

// A launch writes its number for each app it installs, and for no name that
// the database would read as a path.
func TestALaunchWritesItsNumber(t *testing.T) {
	cur := &Tenant{Version: 6, Apps: []string{"old"}}
	update := withLaunchRequest(bson.D{{Key: "$set", Value: bson.D{{Key: "status", Value: "x"}}}},
		Commerce{Cart: &Cart{Apps: []string{"a", "a", "", "b.c", "$d"}}}, cur)
	want := bson.D{
		{Key: "$set", Value: bson.D{{Key: "status", Value: "x"}, {Key: "launch_request", Value: int64(8)}, {Key: "app_requests.a", Value: int64(8)}}},
		{Key: "$unset", Value: bson.D{{Key: "app_undos.a", Value: ""}}},
	}
	if !reflect.DeepEqual(update, want) {
		t.Fatalf("update %v, want %v", update, want)
	}
}
