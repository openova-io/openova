package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// Events arrive at least once and in no guaranteed order. The tests here send
// them late, repeated and at the same moment through the subscription the
// service itself uses, over the real store and its real filters. Which event
// ends a launch is decided by the launch it names: launch_again_test.go.

const (
	lateOrg = "org-1"
	lateApp = "app-1"
)

var (
	olderTime  = time.Date(2026, 3, 1, 10, 0, 0, 123456789, time.UTC)
	newerTime  = olderTime.Add(time.Minute)
	afterwards = newerTime.Add(time.Minute)
)

// feed hands a fixed list of events to the subscribed handler.
type feed []*events.Event

func (f feed) Subscribe(_ context.Context, handler func(*events.Event) error) error {
	for _, e := range f {
		if err := handler(e); err != nil {
			return err
		}
	}
	return nil
}

func (feed) Close() {}

// orgEvent is an event about the Organization. A tenant.deleted is the report of
// the Organization controller, the only one the members cleanup acts on.
func orgEvent(typ string, at time.Time) *events.Event {
	data, _ := json.Marshal(map[string]string{"id": lateOrg, "tenant_id": lateOrg, "error": "quota"})
	e := &events.Event{ID: typ + at.String(), Type: typ, TenantID: lateOrg, Timestamp: at, Data: data}
	if typ == "tenant.deleted" {
		e.Source = organizationController
	}
	return e
}

func appEvent(typ string, at time.Time, ids ...string) *events.Event {
	data, _ := json.Marshal(map[string]any{"deploy_ids": ids})
	return &events.Event{ID: typ + at.String(), Type: typ, TenantID: lateOrg, Timestamp: at, Data: data}
}

func seedOrg(f *fakeDocStore, status string) {
	f.insert("tenants", map[string]any{"_id": lateOrg, "status": status})
	f.insert("members", map[string]any{"_id": "m-1", "tenant_id": lateOrg})
}

func consume(t *testing.T, s *store.Store, list ...*events.Event) {
	t.Helper()
	if err := (&ConsumerHandler{Store: s, Producer: &recordingProducer{}}).Start(t.Context(), feed(list)); err != nil {
		t.Fatalf("consume: %v", err)
	}
}

func getOrg(t *testing.T, s *store.Store) *store.Tenant {
	t.Helper()
	org, err := s.GetTenant(t.Context(), lateOrg)
	if err != nil || org == nil {
		t.Fatalf("read the Organization: %v, %v", org, err)
	}
	return org
}

func TestALateFailureOfALaunchThatSucceededKeepsItActive(t *testing.T) {
	f, s := newFakeDocStore(t)
	seedOrg(f, "provisioning")
	newer, older := orgEvent("provision.completed", newerTime), orgEvent("provision.failed", olderTime)
	for _, e := range []*events.Event{newer, older, older, newer} {
		consume(t, s, e)
		if got := getOrg(t, s).Status; got != "active" {
			t.Fatalf("status after %s = %q, want active", e.Type, got)
		}
	}
}

func TestProvisionOutcomeLeavesADeletedOrganizationDeleted(t *testing.T) {
	for _, typ := range []string{"provision.completed", "provision.failed"} {
		t.Run(typ, func(t *testing.T) {
			f, s := newFakeDocStore(t)
			seedOrg(f, "deleted")
			e := orgEvent(typ, newerTime)
			consume(t, s, e, e)
			if got := getOrg(t, s).Status; got != "deleted" {
				t.Fatalf("status = %q, want deleted", got)
			}
			// The record is gone: the event is taken in, not redelivered for ever.
			consume(t, s, orgEvent("provision.tenant_removed", afterwards), e, e)
			if n := f.count("tenants"); n != 0 {
				t.Fatalf("%d records after the removal, want none", n)
			}
		})
	}
}

func TestLateAppEventKeepsTheNewerState(t *testing.T) {
	type state struct {
		apps  []string
		state string
	}
	installed, removed, failed := state{[]string{lateApp}, ""}, state{[]string{}, ""}, state{[]string{lateApp}, "failed"}
	for _, tc := range []struct {
		name, newer, older string
		want               state
	}{
		{"ready after removed", "provision.app_removed", "provision.app_ready", removed},
		{"failed after removed", "provision.app_removed", "provision.app_failed", removed},
		{"removed after ready", "provision.app_ready", "provision.app_removed", installed},
		{"failed after ready", "provision.app_ready", "provision.app_failed", installed},
		{"ready after failed", "provision.app_failed", "provision.app_ready", failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := newFakeDocStore(t)
			f.insert("tenants", map[string]any{"_id": lateOrg, "status": "active",
				"apps": []any{lateApp}, "app_states": map[string]any{lateApp: "installing"}})
			newer, older := appEvent(tc.newer, newerTime, lateApp), appEvent(tc.older, olderTime, lateApp)
			for _, e := range []*events.Event{newer, older, older, newer} {
				consume(t, s, e)
				org := getOrg(t, s)
				if got := (state{org.Apps, org.AppStates[lateApp]}); !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("after %s: %+v, want %+v", e.Type, got, tc.want)
				}
			}
		})
	}
}

// An outcome that names no request is told once too. While the broker is away
// the result waits on the record, and the next delivery sends it.
func TestAnOutcomeWithoutANumberIsToldOnce(t *testing.T) {
	f, s := newFakeDocStore(t)
	f.insert("tenants", map[string]any{"_id": lateOrg, "status": "active",
		"apps": []any{lateApp}, "app_states": map[string]any{lateApp: "installing"}})
	ready := appEvent("provision.app_ready", newerTime, lateApp)
	if err := (&ConsumerHandler{Store: s, Producer: deadProducer{}}).Start(t.Context(), feed{ready}); err == nil {
		t.Fatal("the result was not taken and the event is not delivered again")
	}
	if n := len(getOrg(t, s).AppResults); n != 1 {
		t.Fatalf("%d results wait on the record, want 1", n)
	}
	broker := &recordingProducer{}
	late := appEvent("provision.app_failed", olderTime, lateApp)
	for _, e := range []*events.Event{ready, ready, late} {
		if err := (&ConsumerHandler{Store: s, Producer: broker}).Start(t.Context(), feed{e}); err != nil {
			t.Fatal(err)
		}
	}
	if len(broker.published) != 1 || broker.published[0].Type != "tenant.app_result.v1" {
		t.Fatalf("told %d events, want the one result", len(broker.published))
	}
	if n := len(getOrg(t, s).AppResults); n != 0 {
		t.Fatalf("%d results still wait on the record", n)
	}
}

func TestAnApplicationInstalledAgainAfterItsRemovalIsListed(t *testing.T) {
	f, s := newFakeDocStore(t)
	seedOrg(f, "active")
	consume(t, s,
		appEvent("provision.app_ready", olderTime, lateApp, "db-1"),
		appEvent("provision.app_removed", newerTime, lateApp),
		appEvent("provision.app_ready", afterwards, lateApp),
	)
	if got := getOrg(t, s).Apps; !reflect.DeepEqual(got, []string{"db-1", lateApp}) {
		t.Fatalf("apps = %v, want the backing service and the application", got)
	}
}

func TestRedeliveryAfterAStoreErrorFinishesTheRest(t *testing.T) {
	f, s := newFakeDocStore(t)
	seedOrg(f, "active")
	refuse := true
	f.set(func() {
		f.refuse = func(command string, cmd map[string]any) bool {
			if command != "insert" || !refuse { // the claim of the second change
				return false
			}
			return cmd["documents"].([]any)[0].(map[string]any)["_id"] == lateOrg+"|2"
		}
	})
	e := appEvent("provision.app_ready", newerTime, lateApp, "db-1")
	if err := (&ConsumerHandler{Store: s, Producer: &recordingProducer{}}).Start(t.Context(), feed{e}); err == nil {
		t.Fatal("a store error must be returned, so that the event is redelivered")
	}
	if got := getOrg(t, s).Apps; !reflect.DeepEqual(got, []string{lateApp}) {
		t.Fatalf("apps = %v before the redelivery, want the first alone", got)
	}
	f.set(func() { refuse = false })
	consume(t, s, e)
	if got := getOrg(t, s).Apps; !reflect.DeepEqual(got, []string{lateApp, "db-1"}) {
		t.Fatalf("apps = %v, want both", got)
	}
}

// adminSetsStatus sends the administrator's request through its real handler.
func adminSetsStatus(t *testing.T, s *store.Store, status string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"status":"`+status+`"}`))
	req.SetPathValue("id", lateOrg)
	req = req.WithContext(middleware.WithClaims(t.Context(), map[string]any{"sub": "u-1", "role": "superadmin"}))
	rec := httptest.NewRecorder()
	(&Handler{Store: s, Producer: &recordingProducer{}}).AdminUpdateStatus(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"`+status+`"`) {
		t.Fatalf("set status %s: %d %s", status, rec.Code, rec.Body)
	}
}

// The administrator's route also accepts "deleted". Written while a removal is
// on its way it is no restore: each of the two events of that removal still
// removes what it removes.
func TestStatusSetToDeletedDoesNotStopTheRemoval(t *testing.T) {
	t.Run("members", func(t *testing.T) {
		f, s := newFakeDocStore(t)
		seedOrg(f, "deleted")
		adminSetsStatus(t, s, "deleted")
		if err := (&MembersCleanupConsumer{Store: s}).Start(t.Context(), feed{orgEvent("tenant.deleted", olderTime)}); err != nil {
			t.Fatalf("members cleanup: %v", err)
		}
		if n := f.count("members"); n != 0 {
			t.Fatalf("a deleted Organization keeps %d members", n)
		}
	})
	t.Run("record", func(t *testing.T) {
		f, s := newFakeDocStore(t)
		seedOrg(f, "deleted")
		adminSetsStatus(t, s, "deleted")
		consume(t, s, orgEvent("provision.tenant_removed", olderTime))
		if n, m := f.count("tenants"), f.count("members"); n != 0 || m != 0 {
			t.Fatalf("a deleted Organization keeps %d records and %d members", n, m)
		}
	})
}

// overlap runs first, and starts second when first has evaluated its filter in
// the given command and has not yet acted on it. It returns both errors.
func overlap(f *fakeDocStore, command string, first, second func() error) (firstErr, secondErr error) {
	matched, done := make(chan struct{}), make(chan struct{})
	var held atomic.Bool // not a sync.Once: that would hold second as well
	f.mu.Lock()
	f.afterMatch = func(name string) {
		if name != command || !held.CompareAndSwap(false, true) {
			return
		}
		close(matched)
		select {
		case <-done:
		case <-time.After(300 * time.Millisecond): // second waits for first
		}
	}
	f.mu.Unlock()
	go func() {
		defer close(done)
		<-matched
		secondErr = second()
	}()
	firstErr = first()
	<-done
	return firstErr, secondErr
}

// Every subject has a consumer of its own, so an older and a newer event can be
// at work at the same moment. The newer one still wins.
func TestOlderEventAtTheSameMomentAsTheNewer(t *testing.T) {
	for _, tc := range []struct {
		name         string
		older, newer *events.Event
		apps         []string
	}{
		{"applications", appEvent("provision.app_ready", olderTime, lateApp),
			appEvent("provision.app_removed", newerTime, lateApp), []string{}},
		{"a removal and the installation after it", appEvent("provision.app_removed", olderTime, lateApp),
			appEvent("provision.app_ready", newerTime, lateApp), []string{lateApp}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := newFakeDocStore(t)
			f.insert("tenants", map[string]any{"_id": lateOrg, "status": "provisioning", "apps": []any{lateApp}})
			take := func(e *events.Event) func() error {
				return func() error {
					return (&ConsumerHandler{Store: s, Producer: &recordingProducer{}}).Start(t.Context(), feed{e})
				}
			}
			if a, b := overlap(f, "update", take(tc.older), take(tc.newer)); a != nil || b != nil {
				t.Fatalf("consume: %v, %v", a, b)
			}
			if org := getOrg(t, s); !reflect.DeepEqual(org.Apps, tc.apps) {
				t.Fatalf("apps %v, want %v", org.Apps, tc.apps)
			}
		})
	}
}

// A restore while a late removal is at work either keeps everything or is told
// that the record is gone. It never succeeds on a record that then disappears.
func TestRestoreAtTheSameMomentAsALateRemoval(t *testing.T) {
	for _, typ := range []string{"tenant.deleted", "provision.tenant_removed"} {
		t.Run(typ, func(t *testing.T) {
			f, s := newFakeDocStore(t)
			seedOrg(f, "deleted")
			gone := feed{orgEvent(typ, olderTime)}
			var membersAtRestore int
			remove := func() error {
				if typ == "tenant.deleted" {
					return (&MembersCleanupConsumer{Store: s}).Start(t.Context(), gone)
				}
				return (&ConsumerHandler{Store: s, Producer: &recordingProducer{}}).Start(t.Context(), gone)
			}
			restore := func() error {
				_, err := s.UpdateTenant(t.Context(), lateOrg, func(org *store.Tenant) error {
					org.Status = "active"
					return nil
				})
				membersAtRestore = f.count("members")
				return err
			}
			removeErr, restoreErr := overlap(f, "find", remove, restore)
			if removeErr != nil {
				t.Fatalf("remove: %v", removeErr)
			}
			if n := f.count("members"); n != membersAtRestore {
				t.Fatalf("%d members after the restore, %d when it answered", n, membersAtRestore)
			}
			if n := f.count("tenants"); restoreErr == nil && n != 1 {
				t.Fatal("the restore succeeded and the record is gone")
			}
		})
	}
}

// An administrator restores a deleted Organization; the removal of before the
// restore, and the deletion notice the members cleanup listens to, arrive late.
func TestLateRemovalKeepsARestoredOrganizationAndItsMembers(t *testing.T) {
	f, s := newFakeDocStore(t)
	seedOrg(f, "deleted")

	adminSetsStatus(t, s, "active")

	removed, deleted := orgEvent("provision.tenant_removed", olderTime), orgEvent("tenant.deleted", olderTime)
	cleanup := &MembersCleanupConsumer{Store: s}
	consume(t, s, removed, removed)
	if err := cleanup.Start(t.Context(), feed{deleted, deleted}); err != nil {
		t.Fatalf("members cleanup: %v", err)
	}
	consume(t, s, orgEvent("provision.failed", olderTime))
	if got := getOrg(t, s).Status; got != "active" {
		t.Fatalf("status = %q, want active", got)
	}
	if n := f.count("members"); n != 1 {
		t.Fatalf("%d members left, want 1", n)
	}

	// A deletion after the restore still removes both, also when repeated.
	adminSetsStatus(t, s, "deleted")
	later := time.Now().Add(time.Hour)
	if err := cleanup.Start(t.Context(), feed{orgEvent("tenant.deleted", later)}); err != nil {
		t.Fatalf("members cleanup: %v", err)
	}
	if n := f.count("members"); n != 0 {
		t.Fatalf("%d members left after a new deletion, want none", n)
	}
	gone := orgEvent("provision.tenant_removed", later)
	consume(t, s, gone, gone)
	if n := f.count("tenants"); n != 0 {
		t.Fatalf("%d records left after a new removal, want none", n)
	}
}
