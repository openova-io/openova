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

// alwaysOvertaken are Organizations whose record is another one at every write
// than at the read before it.
type alwaysOvertaken struct{ allOrganizations }

func (o alwaysOvertaken) Organizations(store.Events) store.Organizations { return o }

func (alwaysOvertaken) GetTenant(ctx context.Context, _ string) (*store.Tenant, error) {
	return &store.Tenant{ID: "t-1", Status: statusActive}, ctx.Err()
}

func (alwaysOvertaken) Change(_ context.Context, _ string, c store.Change) (*store.Tenant, error) {
	time.Sleep(10 * time.Millisecond)
	return nil, c.Edit(&store.Tenant{ID: "t-1", Status: statusActive, Apps: []string{"app-other"}})
}

// Whoever is overtaken again and again is told so when the time of his request
// is over, and that is no database that does not answer.
func TestChangeApps_OvertakenUntilTheTimeIsOver(t *testing.T) {
	t.Parallel()
	r, done := oneWait(httptest.NewRequest(http.MethodPost, "/", nil))
	defer done()
	answer := httptest.NewRecorder()
	begun := time.Now()
	(&Handler{Store: alwaysOvertaken{}}).changeApps(answer, r, "t-1", "install",
		func(*store.Tenant) *appsChange { return &appsChange{} })
	toldInTime(t, answer.Code, answer.Body.String(), time.Since(begun))
}
