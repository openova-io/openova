// caller_test.go — CTL-207: the caller of a day-2 change owns the
// Organization it changes. The Organization comes from the verified identity
// (the JWT, then the caller's role in the tenant service), never from the
// body: no identity answers 401, another Organization's slug or a caller who
// is not its owner or admin answers 403, and nothing runs.

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/core/services/shared/orgroutes"
)

const callerTestSecret = "caller-test-secret"

// tenantFake is the tenant service: org-a (slug acme) has u-owner as owner,
// u-admin as admin and u-viewer as viewer; org-b, of another customer, refuses
// everyone here, as the tenant service's requireMembership does. It answers ONLY on the two patterns
// of shared/orgroutes, which the tenant service's orgroutes_test.go
// (TestOrgRoutes_AreMountedByTheTenantService) holds against its real routes():
// any other path is the mux's 404, so a caller asking a path the tenant service
// does not serve fails here as it would live.
func tenantFake(t *testing.T) *httptest.Server {
	t.Helper()
	signedIn := func(next func(w http.ResponseWriter, id string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			if r.PathValue("id") != "org-a" {
				http.Error(w, `{"error":"not a member of this organization"}`, http.StatusForbidden)
				return
			}
			next(w, r.PathValue("id"))
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+orgroutes.Members, signedIn(func(w http.ResponseWriter, _ string) {
		_, _ = w.Write([]byte(`[{"user_id":"u-owner","role":"owner"},{"user_id":"u-admin","role":"admin"},{"user_id":"u-viewer","role":"viewer"}]`))
	}))
	mux.HandleFunc("GET "+orgroutes.Organization, signedIn(func(w http.ResponseWriter, id string) {
		_, _ = w.Write([]byte(`{"id":"` + id + `","slug":"acme"}`))
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func bearerOf(t *testing.T, user string) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": user, "exp": time.Now().Add(time.Hour).Unix()}).
		SignedString([]byte(callerTestSecret))
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + s
}

// TestDay2Change_CallerOwnsTheOrganization — through the handler main.go
// mounts (Serve): each refusal answers before any call to catalyst-api; the
// owner's change runs on the slug the tenant service gives.
func TestDay2Change_CallerOwnsTheOrganization(t *testing.T) {
	tenant := tenantFake(t)
	for _, c := range []struct {
		name, path, bearer string
		body               map[string]any
		status             int
		calls              int
	}{
		{"no identity", "/provisioning/apps/install", "", map[string]any{"tenant_id": "org-a", "tenant_slug": "acme", "app_slug": "wordpress", "idempotency_key": "k"}, http.StatusUnauthorized, 0},
		{"a forged token", "/provisioning/apps/install", "Bearer x.y.z", map[string]any{"tenant_id": "org-a", "app_slug": "wordpress", "idempotency_key": "k"}, http.StatusUnauthorized, 0},
		{"the body names another Organization's slug", "/provisioning/apps/install", "u-owner", map[string]any{"tenant_id": "org-a", "tenant_slug": "victim", "app_slug": "wordpress", "idempotency_key": "k"}, http.StatusForbidden, 0},
		{"another customer's Organization", "/provisioning/apps/uninstall", "u-owner", map[string]any{"tenant_id": "org-b", "tenant_slug": "victim", "app_slug": "wordpress", "idempotency_key": "k"}, http.StatusForbidden, 0},
		{"a viewer", "/provisioning/apps/install", "u-viewer", map[string]any{"tenant_id": "org-a", "app_slug": "wordpress", "idempotency_key": "k"}, http.StatusForbidden, 0},
		{"no Organization", "/provisioning/apps/install", "u-owner", map[string]any{"app_slug": "wordpress", "idempotency_key": "k"}, http.StatusBadRequest, 0},
		{"no idempotency key", "/provisioning/apps/install", "u-owner", map[string]any{"tenant_id": "org-a", "app_slug": "wordpress"}, http.StatusBadRequest, 0},
		{"the owner, slug from the tenant service", "/provisioning/apps/install", "u-owner", map[string]any{"tenant_id": "org-a", "app_slug": "wordpress", "idempotency_key": "k"}, http.StatusAccepted, 1},
		{"the owner, honest slug", "/provisioning/apps/uninstall", "u-owner", map[string]any{"tenant_id": "org-a", "tenant_slug": "acme", "app_slug": "wordpress", "idempotency_key": "k"}, http.StatusAccepted, 1},
	} {
		a, api := sequenceClient(t, answer{http.StatusCreated, `{}`})
		h := &Handler{OrganizationAPI: a, Jobs: newMemJobs(), Outbox: &memOutbox{}, Producer: &recordingPublisher{}, TenantURL: tenant.URL}
		body, _ := json.Marshal(c.body)
		req := httptest.NewRequest(http.MethodPost, c.path, bytes.NewReader(body))
		switch {
		case strings.HasPrefix(c.bearer, "Bearer "):
			req.Header.Set("Authorization", c.bearer)
		case c.bearer != "":
			req.Header.Set("Authorization", bearerOf(t, c.bearer))
		}
		rec := httptest.NewRecorder()
		Serve(h.Routes(), []byte(callerTestSecret), nil).ServeHTTP(rec, req)
		if rec.Code != c.status {
			t.Errorf("%s: answered %d %s, want %d", c.name, rec.Code, rec.Body.String(), c.status)
			continue
		}
		if c.name == "a viewer" && !strings.Contains(rec.Body.String(), "owner or admin role required") {
			t.Errorf("%s: answered %s, want the route's rule: owner or admin role required", c.name, rec.Body.String())
		}
		deadline := time.Now().Add(5 * time.Second)
		for len(api.calls()) < c.calls && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		calls := api.calls()
		if len(calls) != c.calls {
			t.Errorf("%s: %d calls to catalyst-api, want %d", c.name, len(calls), c.calls)
			continue
		}
		for _, call := range calls {
			if !strings.Contains(call.path, "/organizations/acme/applications") {
				t.Errorf("%s: catalyst-api asked at %s, want the caller's Organization acme", c.name, call.path)
			}
		}
	}
}

// TestServe_RefusesAnEndedSignIn — through the handler main.go mounts (Serve):
// the owner's token changes the Organization until its sign-in has ended; then
// the same token, still in its lifetime, answers 401 and runs nothing.
func TestServe_RefusesAnEndedSignIn(t *testing.T) {
	const signIn = "sign-in-1"
	expires := time.Now().Add(time.Hour)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "u-owner", "sid": signIn, "iat": time.Now().Unix(), "exp": expires.Unix(),
	}).SignedString([]byte(callerTestSecret))
	if err != nil {
		t.Fatal(err)
	}
	a, api := sequenceClient(t, answer{http.StatusCreated, `{}`})
	h := &Handler{OrganizationAPI: a, Jobs: newMemJobs(), Outbox: &memOutbox{}, Producer: &recordingPublisher{}, TenantURL: tenantFake(t).URL}
	record := endedsessions.New(endedsessionstest.NewMemory())
	served := Serve(h.Routes(), []byte(callerTestSecret), record)
	install := func(key string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"tenant_id": "org-a", "app_slug": "wordpress", "idempotency_key": key})
		req := httptest.NewRequest(http.MethodPost, "/provisioning/apps/install", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		served.ServeHTTP(rec, req)
		return rec
	}

	if rec := install("before"); rec.Code != http.StatusAccepted {
		t.Fatalf("before the sign-out: answered %d %s, want 202", rec.Code, rec.Body.String())
	}
	for deadline := time.Now().Add(5 * time.Second); len(api.calls()) < 1 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if err := record.End(context.Background(), endedsessions.Session{ID: endedsessions.SignIn(signIn), Expires: expires}); err != nil {
		t.Fatal(err)
	}
	if rec := install("after"); rec.Code != http.StatusUnauthorized {
		t.Errorf("after the sign-out: answered %d %s, want 401", rec.Code, rec.Body.String())
	}
	time.Sleep(50 * time.Millisecond)
	if calls := api.calls(); len(calls) != 1 {
		t.Errorf("%d calls to catalyst-api, want only the one before the sign-out", len(calls))
	}
}

// TestDay2Change_HandlerRefusesWithoutIdentity — the handler itself, with no
// middleware in front (a mount that left out Serve): a request carrying a
// bearer but no verified identity answers 401 and runs nothing.
func TestDay2Change_HandlerRefusesWithoutIdentity(t *testing.T) {
	tenant := tenantFake(t)
	a, api := sequenceClient(t, answer{http.StatusCreated, `{}`})
	h := &Handler{OrganizationAPI: a, Jobs: newMemJobs(), Outbox: &memOutbox{}, Producer: &recordingPublisher{}, TenantURL: tenant.URL}
	body, _ := json.Marshal(map[string]any{"tenant_id": "org-a", "tenant_slug": "acme", "app_slug": "wordpress", "idempotency_key": "k"})
	req := httptest.NewRequest(http.MethodPost, "/provisioning/apps/install", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer x.y.z")
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, req)
	time.Sleep(50 * time.Millisecond)
	if rec.Code != http.StatusUnauthorized || len(api.calls()) != 0 {
		t.Fatalf("answered %d %s with %d calls to catalyst-api, want 401 and none", rec.Code, rec.Body.String(), len(api.calls()))
	}
}

// TestDay2Change_TenantServiceCannotAnswer — whatever goes wrong in the call to
// the tenant service, the customer reads one plain sentence with a 502: no
// address inside the cluster, no raw error or answer, and nothing runs.
func TestDay2Change_TenantServiceCannotAnswer(t *testing.T) {
	const raw = "dial tcp 192.0.2.7:5432: secret-detail"
	fake := func(status int, body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	noSlug := http.NewServeMux()
	noSlug.HandleFunc("GET "+orgroutes.Members, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"user_id":"u-owner","role":"owner"}]`))
	})
	noSlug.HandleFunc("GET "+orgroutes.Organization, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"org-a"}`))
	})
	bare := httptest.NewServer(noSlug)
	t.Cleanup(bare.Close)

	for name, address := range map[string]string{
		"not reached":      closed.URL,
		"no valid address": "http://bad host:8083",
		"answers 500":      fake(http.StatusInternalServerError, raw),
		"answers no JSON":  fake(http.StatusOK, raw),
		"gives no slug":    bare.URL,
	} {
		a, api := sequenceClient(t, answer{http.StatusCreated, `{}`})
		h := &Handler{OrganizationAPI: a, Jobs: newMemJobs(), Producer: &recordingPublisher{}, TenantURL: address}
		body, _ := json.Marshal(map[string]any{"tenant_id": "org-a", "app_slug": "wordpress", "idempotency_key": "k"})
		req := httptest.NewRequest(http.MethodPost, "/provisioning/apps/install", bytes.NewReader(body))
		req.Header.Set("Authorization", bearerOf(t, "u-owner"))
		rec := httptest.NewRecorder()
		Serve(h.Routes(), []byte(callerTestSecret), nil).ServeHTTP(rec, req)
		time.Sleep(50 * time.Millisecond)
		var got map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Errorf("%s: the answer is not JSON: %s", name, rec.Body.String())
			continue
		}
		if rec.Code != http.StatusBadGateway || len(got) != 1 || got["error"] != msgUnavailable {
			t.Errorf("%s: answered %d %s, want 502 and only the plain sentence", name, rec.Code, rec.Body.String())
		}
		if n := len(api.calls()); n != 0 {
			t.Errorf("%s: %d calls to catalyst-api, want none", name, n)
		}
	}
}

// TestNeedsIdentity — the day-2 changes, admin, start and the reads of one
// Organization are gated; whether a console host answers is public.
func TestNeedsIdentity(t *testing.T) {
	for path, want := range map[string]bool{
		"/provisioning/apps/install":     true,
		"/provisioning/apps/uninstall":   true,
		"/provisioning/admin/list":       true,
		"/provisioning/start":            true,
		"/provisioning/jobs":             true,
		"/provisioning/status/x":         true,
		"/provisioning/tenant/x":         true,
		"/provisioning/backing-services": true,
		"/provisioning/console-ready":    false,
		organizationNamePath + "acme":    false,
	} {
		if got := NeedsIdentity(path); got != want {
			t.Errorf("NeedsIdentity(%s) = %v, want %v", path, got, want)
		}
	}
}
