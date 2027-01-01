package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// allOrganizations is store.Organizations under a name that leaves the name of
// the method free.
type allOrganizations = store.Organizations

// failsToChange are Organizations that are read and whose change fails with err.
type failsToChange struct {
	allOrganizations
	err error
}

func (f failsToChange) Organizations(store.Events) store.Organizations { return f }

func (f failsToChange) GetTenant(context.Context, string) (*store.Tenant, error) {
	return &store.Tenant{ID: "t-1", Status: statusActive}, nil
}

func (f failsToChange) Change(context.Context, string, store.Change) (*store.Tenant, error) {
	return nil, f.err
}

// A person hears that another change is still running only when he waited for
// one. A store that failed for another reason is told as a failure.
func TestChangeApps_OnlyAWaitInVainIsToldAsStillChanging(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		status int
		says   string
	}{
		"another change did not end": {store.ErrAnotherChange, http.StatusServiceUnavailable, "still running"},
		"the write was refused":      {errors.New("no room on the disk"), http.StatusInternalServerError, "failed to update organization"},
		"the Organization is gone":   {store.ErrTenantNotFound, http.StatusNotFound, "organization not found"},
		"the event was not taken":    {store.ErrNotAnnounced, http.StatusServiceUnavailable, "queue"},
	} {
		t.Run(name, func(t *testing.T) {
			h := &Handler{Store: failsToChange{err: c.err}}
			answer := httptest.NewRecorder()
			_, written := h.changeApps(answer, httptest.NewRequest(http.MethodPost, "/", nil), "t-1", "install",
				func(*store.Tenant) *appsChange { return &appsChange{} })
			if written != nil || answer.Code != c.status || !strings.Contains(answer.Body.String(), c.says) {
				t.Errorf("written %v, answered %d %s, want nothing written and %d with %q",
					written, answer.Code, strings.TrimSpace(answer.Body.String()), c.status, c.says)
			}
		})
	}
}

// overtaken are Organizations whose record is another one at the write than at
// the read before it. The first `reads` reads are answered, the next one only
// ends with its caller's time.
type overtaken struct {
	allOrganizations
	reads *int
}

func (o overtaken) Organizations(store.Events) store.Organizations { return o }

func (o overtaken) GetTenant(ctx context.Context, _ string) (*store.Tenant, error) {
	if *o.reads--; *o.reads < 0 {
		<-ctx.Done()
	}
	return &store.Tenant{ID: "t-1", Status: statusActive}, ctx.Err()
}

func (overtaken) Change(_ context.Context, _ string, c store.Change) (*store.Tenant, error) {
	time.Sleep(10 * time.Millisecond)
	return nil, c.Edit(&store.Tenant{ID: "t-1", Status: statusActive, Apps: []string{"app-other"}})
}

// Whoever is overtaken again and again is told so when the time of his request
// is over, also when it ends while the record is read once more: that is no
// database that does not answer.
func TestChangeApps_OvertakenUntilTheTimeIsOver(t *testing.T) {
	t.Parallel()
	for name, reads := range map[string]int{"at a write": 1 << 30, "at a read": 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, done := oneWait(httptest.NewRequest(http.MethodPost, "/", nil))
			defer done()
			answer := httptest.NewRecorder()
			begun := time.Now()
			(&Handler{Store: overtaken{reads: &reads}}).changeApps(answer, r, "t-1", "install",
				func(*store.Tenant) *appsChange { return &appsChange{} })
			toldInTime(t, answer.Code, answer.Body.String(), time.Since(begun))
		})
	}
}

// slowly answers two seconds late.
type slowly struct{}

func (slowly) RoundTrip(r *http.Request) (*http.Response, error) {
	time.Sleep(2 * time.Second)
	return http.DefaultTransport.RoundTrip(r)
}

// The time the catalog takes is part of the one limit of an install and of an
// uninstall.
func TestInstallAndUninstall_TheCatalogsTimeIsPartOfTheLimit(t *testing.T) {
	t.Parallel()
	for _, change := range changesOfAnOrganization {
		if !strings.HasSuffix(change.name, "install") {
			continue
		}
		t.Run(change.name, func(t *testing.T) {
			t.Parallel()
			db := &fakeDatabase{}
			putWithMembers(t, db, acme(change.status))
			h, _ := handlerOver(t, db, true)
			h.Catalog.HTTP.Transport = slowly{}
			other, err := h.Store.(*store.Store).LockOrganization(context.Background(), "t-1")
			if err != nil {
				t.Fatal(err)
			}
			defer other.Release()
			begun := time.Now()
			code, answer := send(h.Routes(), change.method, change.path, change.body)
			toldInTime(t, code, answer, time.Since(begun))
		})
	}
}
