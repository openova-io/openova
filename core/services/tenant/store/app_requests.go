package store

import (
	"slices"
	"time"
)

// What an Organization runs is told by messages that are delivered at least
// once and in any order, while a person may already have asked for something
// else. So every install and uninstall has a number, provisioning sends it back
// with the outcome, and the record keeps the number of the last request per
// app: an outcome with a lower number is about a request that somebody has
// replaced since, and changes nothing. The number comes from the version of the
// record, which every change raises; no clock takes part.
//
// A request is on the record before anybody carries it. Until its events are
// taken, the record also holds what it was before (AppUndo). When the worker
// that sends them ends in the middle, that request ends by itself: after
// appRequestLife every reader and every change sees the record without it.

// HandOverLimit is how long the events of a change may take, and again how
// long the write of what became of them may take.
const HandOverLimit = 15 * time.Second

// appRequestLife is how long a request without its events counts. Its worker
// has HandOverLimit to send them and HandOverLimit to write what became of
// them; the rest covers the write and the clocks of two machines (claimLife).
const appRequestLife = 2*HandOverLimit + claimLife

// AppEntry is what the record says about one app.
type AppEntry struct {
	Listed  bool   `bson:"listed"`  // it is in Apps
	State   string `bson:"state"`   // its AppStates entry
	Request int64  `bson:"request"` // its AppRequests entry
}

// AppUndo is what an app was before a request whose events are not taken yet.
type AppUndo struct {
	Request int64     `bson:"request"` // the request this undoes
	Until   time.Time `bson:"until"`   // the request ends by itself then
	Before  AppEntry  `bson:"before"`
}

// AppOutcome is what provisioning says became of an app.
type AppOutcome func(*AppEntry)

// The outcomes of an install or uninstall.
var (
	AppReady   AppOutcome = func(e *AppEntry) { e.Listed, e.State = true, "" }
	AppRemoved AppOutcome = func(e *AppEntry) { e.Listed, e.State = false, "" }
	AppFailed  AppOutcome = func(e *AppEntry) { e.State = "failed" }
)

func (t *Tenant) app(id string) AppEntry {
	return AppEntry{Listed: slices.Contains(t.Apps, id), State: t.AppStates[id], Request: t.AppRequests[id]}
}

func (t *Tenant) setApp(id string, e AppEntry) {
	switch listed := slices.Contains(t.Apps, id); {
	case e.Listed && !listed:
		t.Apps = append(t.Apps, id)
	case !e.Listed && listed:
		t.Apps = slices.DeleteFunc(slices.Clone(t.Apps), func(a string) bool { return a == id })
	}
	setOrDelete(&t.AppStates, id, e.State, e.State == "")
	setOrDelete(&t.AppRequests, id, e.Request, e.Request == 0)
}

func (t *Tenant) setUndos(id string, undos []AppUndo) {
	setOrDelete(&t.AppUndos, id, undos, len(undos) == 0)
}

// setOrDelete also takes a nil map: a record without entries is read so.
func setOrDelete[V any](m *map[string]V, id string, v V, empty bool) {
	if empty {
		delete(*m, id)
		return
	}
	if *m == nil {
		*m = map[string]V{}
	}
	(*m)[id] = v
}

// LaunchAppRequest is the number of the installs that a launch of the record
// asks for: higher than every request before it and lower than every one after.
func (t *Tenant) LaunchAppRequest() int64 { return t.Version + 1 }

// BeginAppRequest marks the apps with state, puts them into Apps and returns
// the number of the request.
func (t *Tenant) BeginAppRequest(state string, ids ...string) int64 {
	n := t.LaunchAppRequest() + 1
	until := time.Now().UTC().Add(appRequestLife)
	for _, id := range ids {
		if t.AppRequests[id] == n {
			continue // named twice
		}
		t.setUndos(id, append(slices.Clone(t.AppUndos[id]), AppUndo{Request: n, Until: until, Before: t.app(id)}))
		t.setApp(id, AppEntry{Listed: true, State: state, Request: n})
	}
	return n
}

// AppRequestTaken says that the events of request n were taken: from now on
// only its outcome ends it. It has replaced the requests before it.
func (t *Tenant) AppRequestTaken(n int64) {
	for id, undos := range t.AppUndos {
		if i := slices.IndexFunc(undos, func(u AppUndo) bool { return u.Request == n }); i >= 0 {
			t.setUndos(id, slices.Clone(undos[i+1:]))
		}
	}
}

// TakeBackAppRequest makes the apps what they were before request n.
func (t *Tenant) TakeBackAppRequest(n int64) {
	t.undoAppRequests(func(u AppUndo) bool { return u.Request == n })
}

// endLostAppRequests takes the requests back whose worker is gone and says
// whether there was one.
func (t *Tenant) endLostAppRequests(now time.Time) (lost bool) {
	t.undoAppRequests(func(u AppUndo) bool {
		over := now.After(u.Until)
		lost = lost || over
		return over
	})
	return lost
}

// undoAppRequests takes requests back. When a later request stands on one of
// them, the record stays, and the later one goes back to what was before both.
func (t *Tenant) undoAppRequests(which func(AppUndo) bool) {
	for id, undos := range t.AppUndos {
		var keep []AppUndo
		var before *AppEntry // of the requests taken back since the last kept one
		for _, u := range undos {
			if which(u) {
				if before == nil {
					before = &u.Before
				}
				continue
			}
			if before != nil {
				u.Before, before = *before, nil
			}
			keep = append(keep, u)
		}
		if before != nil {
			t.setApp(id, *before)
		}
		t.setUndos(id, keep)
	}
}

// AppRequestEnded writes the outcome of request n for the apps ids and returns
// those it changed nothing for: somebody has asked something newer for them.
// While the events of the newer request are not taken, the outcome is kept as
// what the app goes back to without them. An outcome without a number (0) comes
// from a provisioning service that does not send it yet, and counts for all.
func (t *Tenant) AppRequestEnded(n int64, became AppOutcome, ids ...string) (replaced []string) {
	for _, id := range ids {
		if id == "" {
			continue
		}
		if e := t.app(id); n == 0 || n >= e.Request {
			became(&e)
			e.Request = max(e.Request, n)
			t.setApp(id, e)
			t.setUndos(id, nil)
			continue
		}
		replaced = append(replaced, id)
		undos := slices.Clone(t.AppUndos[id])
		for i := len(undos) - 1; i >= 0; i-- {
			if before := &undos[i].Before; n >= before.Request {
				became(before)
				before.Request = n
				t.setUndos(id, undos[i:])
				break
			}
		}
	}
	return replaced
}
