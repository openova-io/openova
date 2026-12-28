package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// Events arrive at least once and in no guaranteed order. Each test here sends
// the newer event first, then the older one, then both a second time, through
// the subscription the service itself uses, and expects the state of the newer.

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

func orgEvent(typ string, at time.Time) *events.Event {
	data, _ := json.Marshal(map[string]string{"id": lateOrg, "error": "quota"})
	return &events.Event{ID: typ + at.String(), Type: typ, TenantID: lateOrg, Timestamp: at, Data: data}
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
	if err := (&ConsumerHandler{Store: s}).Start(t.Context(), feed(list)); err != nil {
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

func TestLateProvisionOutcomeKeepsTheNewerStatus(t *testing.T) {
	for _, tc := range []struct{ name, newer, older, want string }{
		{"completed", "provision.failed", "provision.completed", "failed"},
		{"failed", "provision.completed", "provision.failed", "active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := newFakeDocStore(t)
			seedOrg(f, "provisioning")
			newer, older := orgEvent(tc.newer, newerTime), orgEvent(tc.older, olderTime)
			for _, e := range []*events.Event{newer, older, older, newer} {
				consume(t, s, e)
				if got := getOrg(t, s).Status; got != tc.want {
					t.Fatalf("status after %s = %q, want %q", e.Type, got, tc.want)
				}
			}
		})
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
	f.failUpdate = func(update map[string]any) bool {
		_, second := update["$set"].(map[string]any)["app_event_times.db-1"]
		return second && refuse
	}
	e := appEvent("provision.app_ready", newerTime, lateApp, "db-1")
	if err := (&ConsumerHandler{Store: s}).Start(t.Context(), feed{e}); err == nil {
		t.Fatal("a store error must be returned, so that the event is redelivered")
	}
	refuse = false
	consume(t, s, e)
	if got := getOrg(t, s).Apps; !reflect.DeepEqual(got, []string{lateApp, "db-1"}) {
		t.Fatalf("apps = %v, want both", got)
	}
}

// An administrator restores a deleted Organization; the removal of before the
// restore, and the deletion notice the members cleanup listens to, arrive late.
func TestLateRemovalKeepsARestoredOrganizationAndItsMembers(t *testing.T) {
	f, s := newFakeDocStore(t)
	seedOrg(f, "deleted")

	req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"status":"active"}`))
	req.SetPathValue("id", lateOrg)
	req = req.WithContext(middleware.WithClaims(t.Context(), map[string]any{"sub": "u-1", "role": "superadmin"}))
	rec := httptest.NewRecorder()
	(&Handler{Store: s}).AdminUpdateStatus(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"active"`) {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}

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
