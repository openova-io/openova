package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/cortex/internal/store"
)

// StartSync opens one run per source: a second call while it runs meets ErrSyncRunning.
func (m *memStore) StartSync(_ context.Context, sourceID string) (string, error) {
	if m.syncing == nil {
		m.syncing = map[string]bool{}
	}
	if m.syncing[sourceID] {
		return "", store.ErrSyncRunning
	}
	m.syncing[sourceID] = true
	return "job-sync-" + sourceID, nil
}

// TestSyncRoute: only a manager of a git source starts its sync, once at a time; the call is
// the start of a sync, so a source that takes uploads has none.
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
		{"an upload source, its manager", "hr", admin, http.StatusConflict, `"not-a-fetched-source"`},
		{"an upload source, not its manager", "hr", staff, http.StatusForbidden, `"not-manager"`},
		{"no such source", "nothing", admin, http.StatusForbidden, `"not-manager"`},
	} {
		w := f.call(t, f.srv.Handler(), http.MethodPost, "/v1/sources/"+c.source+"/sync", c.token, "")
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.body) {
			t.Errorf("%s: %d %s, want %d %s", c.what, w.Code, w.Body, c.code, c.body)
		}
	}
	if len(f.store.syncing) != 1 {
		t.Errorf("runs opened: %v, want only the git source's", f.store.syncing)
	}
}
