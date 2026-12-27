package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/endedsessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
)

// signOutChange is a state-changing route behind the session check. Its handler
// here knows no deployment and answers so: signOutReached proves that the
// request came through the check to the handler.
const (
	signOutChange  = "/api/v1/deployments/d1/refresh-watch"
	signOutReached = "deployment-not-found"
)

// signOutTest is one installation: replicas of the API (each its own handler,
// configuration and record) over one store and one signing key.
type signOutTest struct {
	t        *testing.T
	key      *rsa.PrivateKey
	store    *endedsessionstest.Memory
	replicas []http.Handler
	// atSignInServer lists the persons whose sessions there were ended.
	atSignInServer []string
}

func newSignOutTest(t *testing.T) *signOutTest {
	t.Helper()
	t.Setenv("SOVEREIGN_FQDN", "sovereign.example")
	t.Setenv("CATALYST_KC_ADDR", "http://keycloak.keycloak.svc.cluster.local")
	t.Setenv("CATALYST_KC_REALM", "sovereign")
	t.Setenv("CATALYST_KC_PUBLIC_ADDR", "")
	// The handler's folders are the test's own. Their defaults lie under /var/lib,
	// where root may write and nobody else: the answer of the handler would
	// depend on who runs the test.
	for _, dir := range []string{"CATALYST_DEPLOYMENTS_DIR", "CATALYST_KUBECONFIGS_DIR", jobs.EnvDir} {
		t.Setenv(dir, t.TempDir())
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := &signOutTest{t: t, key: key, store: endedsessionstest.NewMemory()}
	for range 2 {
		d := goldenDeps()
		d.h = handler.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.h.SetAuthConfig(&auth.Config{
			LocalPublicKey: &key.PublicKey, LocalKeyID: "own", LocalIssuer: "https://console.sovereign.example",
			Ended: endedsessions.New(s.store),
			EndRealmSessions: func(_ context.Context, email string) error {
				s.atSignInServer = append(s.atSignInServer, email)
				return errors.New("best effort: a failure does not stop the sign-out")
			},
		})
		s.replicas = append(s.replicas, buildRouter(d))
	}
	return s
}

// signIn returns the cookie of a new session of a sovereign-admin, in the form
// /auth/pin/verify gives.
func (s *signOutTest) signIn(id string, at time.Time) *http.Cookie {
	s.t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": "https://console.sovereign.example", "sub": "ada@example.com", "email": "ada@example.com",
		"jti": id, "iat": at.Unix(), "exp": at.Add(8 * time.Hour).Unix(), "typ": "session", "role": "openova-user",
		"tier": "owner", "realm_access": map[string]any{"roles": []string{"catalyst-admin"}},
	})
	token.Header["kid"] = "own"
	raw, err := token.SignedString(s.key)
	if err != nil {
		s.t.Fatal(err)
	}
	return &http.Cookie{Name: auth.SessionCookieName, Value: raw}
}

func (s *signOutTest) call(replica int, method, path string, cookie *http.Cookie, header ...string) *httptest.ResponseRecorder {
	s.t.Helper()
	r := httptest.NewRequest(method, path, nil)
	r.Host = "console.sovereign.example"
	r.Header.Set("X-Forwarded-Proto", "https") // as the gateway in front of the API sends it
	if cookie != nil {
		r.AddCookie(cookie)
	}
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	s.replicas[replica].ServeHTTP(rec, r)
	return rec
}

// expect asks the reading and the changing route on every replica. wanted 0
// means: the session was accepted, whatever the route then says of its input.
func (s *signOutTest) expect(what string, cookie *http.Cookie, wanted int) {
	s.t.Helper()
	for i := range s.replicas {
		read, change := s.call(i, http.MethodGet, "/api/v1/whoami", cookie), s.call(i, http.MethodPost, signOutChange, cookie)
		reached := strings.Contains(change.Body.String(), signOutReached)
		if wanted == 0 {
			if read.Code != http.StatusOK || !reached {
				s.t.Errorf("%s, replica %d: whoami %d, change %d %s; want 200 and the handler's own answer", what, i, read.Code, change.Code, change.Body)
			}
			continue
		}
		if read.Code != wanted || change.Code != wanted || reached {
			s.t.Errorf("%s, replica %d: whoami %d, change %d %s; want %d from the session check", what, i, read.Code, change.Code, change.Body, wanted)
		}
	}
}

type signOutBody struct {
	OK           bool   `json:"ok"`
	Error        string `json:"error"`
	SessionEnded *bool  `json:"sessionEnded"`
	LogoutURL    string `json:"keycloakLogoutURL"`
}

func signOutAnswer(t *testing.T, rec *httptest.ResponseRecorder) signOutBody {
	t.Helper()
	var body signOutBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("answer %q: %v", rec.Body, err)
	}
	return body
}

func TestSignOutEndsTheSessionOnEveryReplica(t *testing.T) {
	for _, method := range []string{http.MethodDelete, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			s := newSignOutTest(t)
			old, other := s.signIn("one", time.Now()), s.signIn("two", time.Now())
			s.expect("before the sign-out", old, 0)
			if rec := s.call(0, method, "/api/v1/auth/session", old); rec.Code != http.StatusOK || !signOutAnswer(t, rec).OK {
				t.Fatalf("sign-out = %d %s", rec.Code, rec.Body)
			}
			if want := []string{"ada@example.com"}; !slices.Equal(s.atSignInServer, want) {
				t.Errorf("sessions ended at the sign-in server: %q; want %q", s.atSignInServer, want)
			}
			s.expect("the old cookie", old, http.StatusUnauthorized)
			if s.call(1, method, "/api/v1/auth/session", old); len(s.atSignInServer) != 1 {
				t.Errorf("an ended cookie still ends the person's sessions at the sign-in server")
			}
			s.expect("the person's session in another browser", other, 0)
			s.expect("a new sign-in", s.signIn("three", time.Now()), 0)

			s.store.Advance(9 * time.Hour)
			if n := s.store.Len(); n != 0 {
				t.Errorf("%d entries are left after the token's expiry; want none", n)
			}
		})
	}
}

func TestSignOutEndsTheSessionOfTheHeaderAndOfTheCookie(t *testing.T) {
	s := newSignOutTest(t)
	inHeader, inCookie := s.signIn("header", time.Now()), s.signIn("cookie", time.Now())
	if rec := s.call(1, http.MethodDelete, "/api/v1/auth/session", inCookie, "Authorization", "Bearer "+inHeader.Value); rec.Code != http.StatusOK {
		t.Fatalf("sign-out = %d %s", rec.Code, rec.Body)
	}
	s.expect("the header's session", inHeader, http.StatusUnauthorized)
	s.expect("the cookie's session", inCookie, http.StatusUnauthorized)
}

func TestStoreDownRefusesEverySessionAndNothingElse(t *testing.T) {
	s := newSignOutTest(t)
	cookie := s.signIn("one", time.Now())
	s.store.SetDown(true)
	s.expect("store down", cookie, http.StatusServiceUnavailable)
	rec := s.call(0, http.MethodGet, "/api/v1/whoami", cookie)
	if rec.Header().Get("Retry-After") == "" || len(rec.Result().Cookies()) != 0 {
		t.Errorf("store down: headers %v; want Retry-After and the cookie kept", rec.Header())
	}
	if rec := s.call(0, http.MethodGet, "/healthz", nil); rec.Code != http.StatusOK {
		t.Errorf("health = %d with the store down", rec.Code)
	}
	if rec := s.call(0, http.MethodPost, "/api/v1/auth/pin/issue", nil); rec.Code == http.StatusServiceUnavailable && strings.Contains(rec.Body.String(), "session-check") {
		t.Errorf("the sign-in route depends on the store: %s", rec.Body)
	}

	// The sign-out tells the truth, signs the browser out and still names the
	// sign-in server's address.
	rec = s.call(0, http.MethodDelete, "/api/v1/auth/session", cookie)
	body := signOutAnswer(t, rec)
	if rec.Code != http.StatusServiceUnavailable || body.OK || body.SessionEnded == nil || *body.SessionEnded || body.LogoutURL == "" {
		t.Errorf("sign-out, store down = %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(strings.Join(rec.Header().Values("Set-Cookie"), "\n"), auth.SessionCookieName+"=;") {
		t.Errorf("sign-out, store down: the browser keeps its cookie: %q", rec.Header().Values("Set-Cookie"))
	}
	s.store.SetDown(false)
	s.expect("the store is back", s.signIn("two", time.Now()), 0)
}

func TestSignOutNeverReturnsToAForeignAddress(t *testing.T) {
	s := newSignOutTest(t)
	for _, foreign := range []string{"evil.example", "console.sovereign.example.evil.example", "evil.example/console.sovereign.example", "console.sovereign.example@evil.example"} {
		rec := s.call(0, http.MethodDelete, "/api/v1/auth/session", nil, "X-Forwarded-Host", foreign, "X-Tenant-Host", foreign, "Origin", "https://"+foreign)
		logout, err := url.Parse(signOutAnswer(t, rec).LogoutURL)
		if err != nil {
			t.Fatal(err)
		}
		back, err := url.Parse(logout.Query().Get("post_logout_redirect_uri"))
		if err != nil || back.Scheme != "https" || back.Host != "console.sovereign.example" || strings.Contains(logout.String(), "evil") {
			t.Errorf("%s: end-session address %s returns to %v, %v", foreign, logout, back, err)
		}
	}
}

// A person whose rights were taken away: every session given before is
// refused, a later sign-in is good.
func TestEndPersonEndsEverySession(t *testing.T) {
	s := newSignOutTest(t)
	one, two := s.signIn("one", time.Now().Add(-time.Hour)), s.signIn("two", time.Now().Add(-time.Minute))
	s.expect("before", one, 0)
	if err := endedsessions.New(s.store).EndPerson(t.Context(), "Ada@Example.com"); err != nil {
		t.Fatal(err)
	}
	s.expect("first browser", one, http.StatusUnauthorized)
	s.expect("second browser", two, http.StatusUnauthorized)
	s.expect("a later sign-in", s.signIn("three", time.Now().Add(2*time.Second)), 0)
}
