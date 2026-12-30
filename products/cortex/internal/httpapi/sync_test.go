package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/cortex/internal/store"
)

// StartSync opens one run per fetched source, as the store does: a second call while it runs
// meets ErrSyncRunning, a source that takes uploads ErrNotFetched and an unknown one ErrNotFound.
// The git sources moved, locked, broken and deleted fail here after the route read them: moved
// now takes uploads, the credential of locked names no secret of its namespace, the database of
// broken fails and deleted is gone.
func (m *memStore) StartSync(_ context.Context, sourceID string) (string, error) {
	switch sourceID {
	case "hr", "moved":
		return "", store.ErrNotFetched
	case "locked":
		return "", store.ErrBadCredential
	case "broken":
		return "", errors.New("the database is gone")
	case "repo", "site":
	default:
		return "", store.ErrNotFound
	}
	if m.syncing == nil {
		m.syncing = map[string]bool{}
	}
	if m.syncing[sourceID] {
		return "", store.ErrSyncRunning
	}
	m.syncing[sourceID] = true
	return "job-sync-" + sourceID, nil
}

// TestSyncRoute: only a manager of a git or web source starts its sync, once at a time; the
// call is the start of a sync, so a source that takes uploads has none.
func TestSyncRoute(t *testing.T) {
	f := newFixture(t)
	admin := f.token(t, map[string]any{"groups": []string{"hr-admins"}})
	staff := f.token(t, nil)
	for _, c := range []struct {
		what, source, token string
		code                int
		body                string
	}{
		{"a git source", "repo", staff, http.StatusAccepted, `"jobId":"job-sync-repo"`},
		{"the same source again", "repo", staff, http.StatusConflict, `"sync-running"`},
		{"a web source", "site", staff, http.StatusAccepted, `"jobId":"job-sync-site"`},
		{"an upload source, its manager", "hr", admin, http.StatusConflict, `"not-a-fetched-source"`},
		{"an upload source, not its manager", "hr", staff, http.StatusForbidden, `"not-manager"`},
		{"no such source", "nothing", admin, http.StatusForbidden, `"not-manager"`},
		{"a git source that takes uploads by the time its run opens", "moved", staff, http.StatusConflict, `"not-a-fetched-source"`},
		{"a git source whose credential is no secret of its namespace", "locked", staff, http.StatusConflict, `"bad-credential"`},
		{"a git source whose run the database does not open", "broken", staff, http.StatusInternalServerError, `"internal"`},
		{"a git source that is gone by the time its run opens", "deleted", staff, http.StatusForbidden, `"not-manager"`},
	} {
		w := f.call(t, f.srv.Handler(), http.MethodPost, "/v1/sources/"+c.source+"/sync", c.token, "")
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.body) {
			t.Errorf("%s: %d %s, want %d %s", c.what, w.Code, w.Body, c.code, c.body)
		}
	}
	if len(f.store.syncing) != 2 {
		t.Errorf("runs opened: %v, want the git and the web source's", f.store.syncing)
	}
}
