package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/endedsessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// Removing a person from an Organization is a matter of that Organization: the
// sessions the person holds elsewhere stay, also when the removal is repeated.
func TestOrgUsers_RemovalEndsNothingOutsideTheOrganization(t *testing.T) {
	h := usersHandler(t)
	memory := endedsessionstest.NewMemory()
	record := endedsessions.New(memory)
	h.SetAuthConfig(&auth.Config{Ended: record})
	const person = "root@otech.example"
	owner := acmeSession("owner@acme.example")

	added := askUsers(h, http.MethodPost, "/api/v1/org/users", `{"email":"`+person+`"}`, owner)
	var made orgUserResponse
	if err := json.Unmarshal(added.Body.Bytes(), &made); err != nil || made.UUID == "" {
		t.Fatalf("add = %d %s", added.Code, added.Body)
	}
	for _, turn := range []string{"removed", "removed again"} {
		wantAnswer(t, askUsers(h, http.MethodDelete, "/api/v1/org/users/"+made.UUID, "", owner), http.StatusNoContent, "")
		given := endedsessions.Session{ID: "jti:1", Persons: []string{person}, IssuedAt: time.Now().Add(-time.Minute), Expires: time.Now().Add(time.Hour)}
		if err := record.Check(context.Background(), given); err != nil || memory.Len() != 0 {
			t.Errorf("%s: the person's session = %v, %d entries in the record; want accepted and none", turn, err, memory.Len())
		}
	}
}

// sharedUsers is the users' store of one more replica over the directory dir,
// with the two users of usersHandler in it.
func sharedUsers(t *testing.T, dir string) *store.UserProvisionStore {
	t.Helper()
	users, err := store.NewUserProvisionStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	for uuid, email := range map[string]string{"u-1": "added@acme.example", "u-2": "second@acme.example"} {
		if err := users.Put(store.UserProvisionRecord{OrgUserUUID: uuid, OrganizationID: "tenant-acme", Email: email, State: store.UPSDone}); err != nil {
			t.Fatal(err)
		}
	}
	return users
}

// The removed person is refused in the Organization with the next request, on
// every replica (two handlers, each with its own store over one directory),
// with the session that was given before and while the record of ended sessions
// is away.
func TestOrgUsers_RemovedPersonIsRefusedAtOnceOnEveryReplica(t *testing.T) {
	dir := t.TempDir()
	one, two := usersHandler(t), usersHandler(t)
	one.orgDeps.UserProvisionStore, two.orgDeps.UserProvisionStore = sharedUsers(t, dir), sharedUsers(t, dir)
	memory := endedsessionstest.NewMemory()
	memory.SetDown(true)
	one.SetAuthConfig(&auth.Config{Ended: endedsessions.New(memory)})
	list := func(h *Handler, email string) *httptest.ResponseRecorder {
		return askUsers(h, http.MethodGet, "/api/v1/org/users", "", acmeSession(email))
	}
	for _, h := range []*Handler{one, two} {
		wantAnswer(t, list(h, "added@acme.example"), http.StatusOK, "added@acme.example")
	}
	wantAnswer(t, askUsers(one, http.MethodDelete, "/api/v1/org/users/u-1", "", acmeSession("owner@acme.example")), http.StatusNoContent, "")
	for _, h := range []*Handler{one, two} {
		wantAnswer(t, list(h, "added@acme.example"), http.StatusForbidden, "org-membership-required")
		wantAnswer(t, list(h, "second@acme.example"), http.StatusOK, "second@acme.example")
	}
}

// A repeated removal writes and announces nothing, and a removal that could
// not be written is an error the caller hears, not an announced removal.
func TestOrgUsers_RemovalIsWrittenAndAnnouncedOnce(t *testing.T) {
	dir := t.TempDir()
	h, events := usersHandler(t), &fakeEmitter{}
	h.orgDeps.UserProvisionStore, h.orgDeps.Events = sharedUsers(t, dir), events
	remove := func(uuid string) *httptest.ResponseRecorder {
		return askUsers(h, http.MethodDelete, "/api/v1/org/users/"+uuid, "", acmeSession("owner@acme.example"))
	}
	wantAnswer(t, remove("u-1"), http.StatusNoContent, "")
	first, _ := h.orgDeps.UserProvisionStore.Get("tenant-acme", "u-1")
	wantAnswer(t, remove("u-1"), http.StatusNoContent, "")
	again, _ := h.orgDeps.UserProvisionStore.Get("tenant-acme", "u-1")
	if first.State != store.UPSDeleted || again != first || len(events.deleted) != 1 {
		t.Errorf("first %+v, again %+v, %d events; want one unchanged deleted record and one event", first, again, len(events.deleted))
	}

	// A folder in the place of the store's temporary file makes the write fail.
	if err := os.Mkdir(filepath.Join(dir, "user-provision", "tenant-acme", "u-2.json.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	wantAnswer(t, remove("u-2"), http.StatusInternalServerError, "persist-failed")
	kept, _ := h.orgDeps.UserProvisionStore.Get("tenant-acme", "u-2")
	if kept.State != store.UPSDone || len(events.deleted) != 1 {
		t.Errorf("a removal that was not written: record %+v, %d events; want the user kept and no event", kept, len(events.deleted))
	}
}
