package openbao_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/access/internal/openbao"
)

// roles answers login, and a write or a delete of ssh/roles/acc.acme.shell
// with the status it is told; it keeps the last request.
type roles struct {
	status                    int
	method, path, token, body string
	// next are the statuses of the coming requests, before status; logins and
	// calls count the logins and the other requests.
	next          []int
	logins, calls int
}

func (o *roles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/auth/kubernetes/login" {
		o.logins++
		_, _ = w.Write([]byte(`{"auth":{"client_token":"s.binder","lease_duration":900}}`))
		return
	}
	o.calls++
	if len(o.next) > 0 {
		o.status, o.next = o.next[0], o.next[1:]
	}
	raw, _ := io.ReadAll(r.Body)
	o.method, o.path, o.token, o.body = r.Method, r.URL.Path, r.Header.Get("X-Vault-Token"), string(raw)
	w.WriteHeader(o.status)
	if o.status != http.StatusNoContent {
		_, _ = w.Write([]byte(`{"errors":["the answer"]}`))
	}
}

// TestDeleteForbidden: a delete answered 403 is sent once more after a new
// login; a second 403 is "already gone" (a region whose OpenBao has no SSH
// engine), a success is a success, any other answer an error.
func TestDeleteForbidden(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("eyJhbGciOi.sa.token"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		next []int
		ok   bool
	}{
		{[]int{http.StatusForbidden, http.StatusForbidden}, true},
		{[]int{http.StatusForbidden, http.StatusNotFound}, true},
		{[]int{http.StatusForbidden, http.StatusNoContent}, true},
		{[]int{http.StatusForbidden, http.StatusInternalServerError}, false},
	} {
		o := &roles{next: x.next}
		srv := httptest.NewServer(o)
		c := &openbao.Client{Addr: srv.URL, Role: "access-binder", TokenFile: file}
		err := c.Delete(ctx, "ssh/roles/acc.acme.shell")
		srv.Close()
		if x.ok != (err == nil) || o.logins != 2 || o.calls != 2 || o.method != http.MethodDelete {
			t.Errorf("a delete answered %v: %v after %d logins and %d requests, want success %v after 2 and 2", x.next, err, o.logins, o.calls, x.ok)
		}
	}
	// A write answered 403 is an error, and is not sent again.
	o := &roles{status: http.StatusForbidden}
	srv := httptest.NewServer(o)
	t.Cleanup(srv.Close)
	c := &openbao.Client{Addr: srv.URL, Role: "access-binder", TokenFile: file}
	if err := c.Write(ctx, "ssh/roles/acc.acme.shell", map[string]string{"allowed_users": "ops"}); err == nil || o.calls != 1 {
		t.Errorf("a write answered 403: %v after %d requests, want an error after 1", err, o.calls)
	}
}

// TestWriteAndDelete: a write posts its JSON body, logged in; a delete sends
// none. 204 and 200 are success for both, 404 and 403 only for a delete (the
// role is gone already, or this region's OpenBao serves no SSH engine);
// every other answer is an error naming the method, the path and the status.
func TestWriteAndDelete(t *testing.T) {
	o := &roles{}
	srv := httptest.NewServer(o)
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("eyJhbGciOi.sa.token"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &openbao.Client{Addr: srv.URL, Role: "access-binder", TokenFile: file}
	const path = "ssh/roles/acc.acme.shell"
	for _, x := range []struct {
		del    bool
		status int
		ok     bool
	}{
		{false, http.StatusNoContent, true}, {false, http.StatusOK, true}, {false, http.StatusNotFound, false},
		{false, http.StatusBadRequest, false}, {false, http.StatusForbidden, false},
		{true, http.StatusNoContent, true}, {true, http.StatusOK, true}, {true, http.StatusNotFound, true},
		{true, http.StatusBadRequest, false}, {true, http.StatusInternalServerError, false}, {true, http.StatusForbidden, true},
	} {
		o.status = x.status
		method, body, err := http.MethodPost, `{"allowed_users":"ops"}`, error(nil)
		if x.del {
			method, body, err = http.MethodDelete, "", c.Delete(ctx, path)
		} else {
			err = c.Write(ctx, path, map[string]string{"allowed_users": "ops"})
		}
		if o.method != method || o.path != "/v1/"+path || o.token != "s.binder" || o.body != body {
			t.Errorf("%s answered %d: sent %s %s with token %q and body %q", method, x.status, o.method, o.path, o.token, o.body)
		}
		want := fmt.Sprintf("%s %s answered %d", method, path, x.status)
		if x.ok != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s answered %d: %v, want success %v", method, x.status, err, x.ok)
		}
	}
}
