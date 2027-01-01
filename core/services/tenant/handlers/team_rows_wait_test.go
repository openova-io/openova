package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// changesAfterTheRecord are the changes that write the record first and the
// rows after it.
var changesAfterTheRecord = []struct {
	name, method, path, body string
	code                     int
	steps                    []string
}{
	{"role", "POST", "/organizations/org-a/members", `{"email":"viewer@example.test","role":"admin"}`, http.StatusCreated,
		[]string{"record viewer@example.test", "role r-viewer admin"}},
	{"removal", "DELETE", "/organizations/org-a/members/u-viewer", "", http.StatusOK,
		[]string{"record viewer@example.test", "delete r-viewer"}},
}

// The record has the change, so the row takes it too: the end of the request
// does not leave the two apart.
func TestTeam_TheRowFollowsTheRecordWhenTheBrowserIsClosed(t *testing.T) {
	t.Parallel()
	for _, change := range changesAfterTheRecord {
		t.Run(change.name, func(t *testing.T) {
			t.Parallel()
			f := newTeamFixture(t)
			ctx, closeBrowser := context.WithCancel(context.Background())
			defer closeBrowser()
			f.recorded = closeBrowser
			req := httptest.NewRequest(change.method, change.path, strings.NewReader(change.body)).WithContext(ctx)
			req.Header.Set("Authorization", f.bearer("u-admin", "admin@example.test"))
			rec := httptest.NewRecorder()
			f.handler.ServeHTTP(rec, req)
			if rec.Code != change.code {
				t.Errorf("answered %d %s, want %d", rec.Code, rec.Body, change.code)
			}
			f.wantSteps(change.steps...)
		})
	}
}

// A row that another change holds up is told like every other wait, and the
// same change sent again finishes it.
func TestTeam_ARowThatWaitsInVainIsToldAndFinishedByTheNextTry(t *testing.T) {
	t.Parallel()
	for _, change := range changesAfterTheRecord {
		t.Run(change.name, func(t *testing.T) {
			t.Parallel()
			f := newTeamFixture(t)
			admin := f.bearer("u-admin", "admin@example.test")
			f.team.rowsWait = true
			begun := time.Now()
			code, answer := f.call(admin, change.method, change.path, change.body)
			toldInTime(t, code, answer, time.Since(begun))
			f.team.rowsWait = false
			if code, answer := f.call(admin, change.method, change.path, change.body); code != change.code {
				t.Errorf("again: %d %s, want %d", code, answer, change.code)
			}
			f.wantSteps(append(change.steps[:1:1], change.steps...)...)
		})
	}
}
