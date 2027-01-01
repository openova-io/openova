package store

import (
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// What an Organization runs is told by messages that are delivered at least
// once and in any order, while a person may already have asked for something
// else. So every install and uninstall has a number, provisioning sends it back
// with the outcome, and the record keeps the number of the last request per
// app: an outcome with a lower number is about a request that somebody has
// replaced since, and changes nothing. The number comes from the version of the
// record, which every change raises; no clock takes part.
//
// The first outcome of a request is its last: the record keeps the number that
// has ended (AppEnded), and a second outcome of it, the same one again or
// another one, changes nothing. All of this is decided on the record at the
// moment of the write (UpdateTenant), so of two outcomes at once one counts.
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
	Ended   int64  `bson:"ended"`   // its AppEnded entry
}

// end writes the outcome of request n, unless something newer was asked or the
// request has ended before. false: e is what it was.
func (e *AppEntry) end(n int64, became AppOutcome) bool {
	if n != 0 && (n < e.Request || n <= e.Ended) {
		return false
	}
	became(e)
	e.Request, e.Ended = max(e.Request, n), max(e.Ended, n)
	return true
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
	return AppEntry{Listed: slices.Contains(t.Apps, id), State: t.AppStates[id], Request: t.AppRequests[id], Ended: t.AppEnded[id]}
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
	setOrDelete(&t.AppEnded, id, e.Ended, e.Ended == 0)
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
// The launch itself wrote it (LaunchTenant); a record that was launched before
// that field gets it from its version.
func (t *Tenant) LaunchAppRequest() int64 {
	if t.LaunchRequest != 0 {
		return t.LaunchRequest
	}
	return t.nextAppRequest()
}

func (t *Tenant) nextAppRequest() int64 { return t.Version + 1 }

// BeginAppRequest marks the apps with state, puts them into Apps and returns
// the number of the request.
func (t *Tenant) BeginAppRequest(state string, ids ...string) int64 {
	n := t.nextAppRequest() + 1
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
// those it was written for. The others keep what they are: somebody has asked
// something newer for them, or this request has ended before.
// While the events of the newer request are not taken, the outcome is kept as
// what the app goes back to without them. An outcome without a number (0) comes
// from a provisioning service that does not send it yet, and counts for all.
func (t *Tenant) AppRequestEnded(n int64, became AppOutcome, ids ...string) (written []string) {
	for _, id := range ids {
		if id == "" || slices.Contains(written, id) {
			continue
		}
		e := t.app(id)
		if e.end(n, became) {
			t.setApp(id, e)
			t.setUndos(id, nil)
			written = append(written, id)
			continue
		}
		undos := slices.Clone(t.AppUndos[id])
		for i := len(undos) - 1; i >= 0; i-- {
			if n < undos[i].Before.Request {
				continue
			}
			if undos[i].Before.end(n, became) {
				t.setUndos(id, undos[i:])
				written = append(written, id)
			}
			break
		}
	}
	return written
}

// AppResult is a result that the record holds and nobody was told yet. It is
// written together with the state it tells about, so neither is there without
// the other, and it stays until its event is taken (AppResultsTold).
type AppResult struct {
	// ID is the ID of its event: one per app and request, whatever the outcome.
	// Sent again, it is the same event, and its reader acts on it once.
	ID      string `bson:"id"`
	Outcome string `bson:"outcome"` // ready, removed, failed
	AppSlug string `bson:"app_slug,omitempty"`
	AppID   string `bson:"app_id,omitempty"`
	Action  string `bson:"action,omitempty"` // of a failed one: install, uninstall
	Error   string `bson:"error,omitempty"`
}

// TellAppResult notes a result that is to be told.
func (t *Tenant) TellAppResult(r AppResult) {
	if !slices.ContainsFunc(t.AppResults, func(have AppResult) bool { return have.ID == r.ID }) {
		t.AppResults = append(slices.Clone(t.AppResults), r)
	}
}

// AppResultsTold removes the results whose events were taken.
func (t *Tenant) AppResultsTold(ids ...string) {
	t.AppResults = slices.DeleteFunc(slices.Clone(t.AppResults), func(r AppResult) bool { return slices.Contains(ids, r.ID) })
}

// withLaunchRequest makes a launch update write the number of the installs it
// asks for, on the record and for each app the launch starts: an outcome from
// before this launch is about an earlier try from now on. A name the database
// would read as a path is left out.
func withLaunchRequest(update bson.D, c Commerce, cur *Tenant) bson.D {
	n, apps := cur.nextAppRequest()+1, cur.Apps
	if c.Cart != nil && c.Cart.Apps != nil {
		apps = c.Cart.Apps
	}
	update = withField(update, "$set", "launch_request", n)
	var seen []string
	for _, id := range apps {
		if id == "" || strings.ContainsAny(id, ".$") || slices.Contains(seen, id) {
			continue
		}
		seen = append(seen, id)
		update = withField(update, "$set", "app_requests."+id, n)
		update = withField(update, "$unset", "app_undos."+id, "")
	}
	return update
}
