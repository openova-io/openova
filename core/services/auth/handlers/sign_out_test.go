package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/auth/store"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

const (
	lookup    = "SELECT user_id, expires_at FROM refresh_tokens"
	removeOne = "DELETE FROM refresh_tokens WHERE token_hash"
	removeAll = "DELETE FROM refresh_tokens WHERE user_id"
)

var ada = &store.User{ID: "u-1", Email: "ada@example.com", Name: "Ada", Role: "member"}

type signOutRig struct {
	*testing.T
	h      *Handler
	db     sqlmock.Sqlmock
	memory *endedsessionstest.Memory
}

func newSignOutRig(t *testing.T) *signOutRig {
	t.Helper()
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	mock.ExpectExec("CREATE").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("ALTER TABLE users").WillReturnResult(sqlmock.NewResult(0, 0))
	memory := endedsessionstest.NewMemory()
	return &signOutRig{T: t, db: mock, memory: memory, h: &Handler{
		Store: store.New(conn), JWTSecret: []byte("test-secret"), Ended: endedsessions.New(memory),
	}}
}

// signIn is a sign-in of ada under sid.
func (r *signOutRig) signIn(sid string) *tokenResponse {
	r.Helper()
	r.db.ExpectExec("INSERT INTO refresh_tokens").WillReturnResult(sqlmock.NewResult(1, 1))
	pair, err := r.h.issueTokens(context.Background(), ada, sid)
	if err != nil {
		r.Fatal(err)
	}
	return pair
}

func (r *signOutRig) known() {
	r.db.ExpectQuery(lookup).WillReturnRows(sqlmock.NewRows([]string{"user_id", "expires_at"}).AddRow(ada.ID, time.Now().Add(time.Hour)))
}

func (r *signOutRig) unknown() { r.db.ExpectQuery(lookup).WillReturnError(sql.ErrNoRows) }

func (r *signOutRig) removed(query string) {
	r.db.ExpectExec(query).WillReturnResult(sqlmock.NewResult(0, 1))
}

func (r *signOutRig) post(path, refresh, access string) *httptest.ResponseRecorder {
	r.Helper()
	body, _ := json.Marshal(map[string]string{"refresh_token": refresh})
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
	if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
	}
	w := httptest.NewRecorder()
	routes := r.h.Routes()
	if path == "/auth/logout-all" {
		routes = middleware.JWTAuth(r.h.JWTSecret, r.h.Ended)(routes)
	}
	routes.ServeHTTP(w, req)
	if err := r.db.ExpectationsWereMet(); err != nil {
		r.Error(err)
	}
	return w
}

// use presents the access token to a service.
func (r *signOutRig) use(access string) int {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	w := httptest.NewRecorder()
	middleware.JWTAuth(r.h.JWTSecret, r.h.Ended)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(w, req)
	return w.Code
}

func (r *signOutRig) want(what string, got, want int) {
	r.Helper()
	if got != want {
		r.Errorf("%s: got %d, want %d", what, got, want)
	}
}

func (r *signOutRig) token(claims jwt.MapClaims) string {
	r.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(r.h.JWTSecret)
	if err != nil {
		r.Fatal(err)
	}
	return tok
}

// The refresh token alone ends the sign-in: every access token given under it,
// also before a refresh, is refused, and another sign-in goes on.
func TestSignOutEndsEveryTokenOfTheSignIn(t *testing.T) {
	r := newSignOutRig(t)
	first, second, other := r.signIn("s-1"), r.signIn("s-1"), r.signIn("s-2")
	r.want("signed in", r.use(first.AccessToken), http.StatusOK)

	r.known()
	r.removed(removeOne)
	r.want("sign-out", r.post("/auth/logout", second.RefreshToken, "").Code, http.StatusOK)
	r.want("the token before the refresh", r.use(first.AccessToken), http.StatusUnauthorized)
	r.want("the last token", r.use(second.AccessToken), http.StatusUnauthorized)
	r.want("another sign-in", r.use(other.AccessToken), http.StatusOK)

	r.known()
	r.want("a refresh with a copy", r.post("/auth/refresh", second.RefreshToken, "").Code, http.StatusUnauthorized)
}

// A refresh hands the sign-in on.
func TestRefreshKeepsTheSignIn(t *testing.T) {
	r := newSignOutRig(t)
	first := r.signIn("s-1")
	r.known()
	r.removed(removeOne)
	r.db.ExpectQuery("SELECT id, email").WillReturnRows(
		sqlmock.NewRows([]string{"id", "email", "name", "avatar_url", "role", "created_at", "updated_at"}).
			AddRow(ada.ID, ada.Email, ada.Name, "", ada.Role, time.Now(), time.Now()))
	r.db.ExpectExec("INSERT INTO refresh_tokens").WillReturnResult(sqlmock.NewResult(1, 1))
	w := r.post("/auth/refresh", first.RefreshToken, "")
	r.want("refresh", w.Code, http.StatusOK)
	var next tokenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &next); err != nil {
		t.Fatal(err)
	}
	if signInOf(next.RefreshToken) != "s-1" || next.RefreshToken == first.RefreshToken {
		t.Errorf("the refreshed token does not carry the sign-in on")
	}
}

// The refresh token was already used up by somebody else: the access token of
// the request still names the sign-in. One from before sign-ins had a name is
// ended by itself, and a personal access token never is.
func TestSignOutByTheAccessToken(t *testing.T) {
	r := newSignOutRig(t)
	pair := r.signIn("s-1")
	r.unknown()
	r.want("sign-out", r.post("/auth/logout", pair.RefreshToken, pair.AccessToken).Code, http.StatusOK)
	r.want("the token after it", r.use(pair.AccessToken), http.StatusUnauthorized)

	claims := jwt.MapClaims{"sub": "u-1", "email": ada.Email, "typ": "session", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
	old := r.token(claims)
	r.known()
	r.removed(removeOne)
	r.want("sign-out, earlier format", r.post("/auth/logout", "no-sign-in", old).Code, http.StatusOK)
	r.want("the earlier token after it", r.use(old), http.StatusUnauthorized)

	claims["typ"], claims["jti"] = "pat", "j-1"
	pat := r.token(claims)
	r.unknown()
	r.want("sign-out with a personal access token", r.post("/auth/logout", "unknown", pat).Code, http.StatusOK)
	r.want("the personal access token after it", r.use(pat), http.StatusOK)
}

// A page that holds only the access token can sign out with it.
func TestSignOutWithoutARefreshToken(t *testing.T) {
	r := newSignOutRig(t)
	pair := r.signIn("s-1")
	r.unknown()
	r.want("sign-out", r.post("/auth/logout", "", pair.AccessToken).Code, http.StatusOK)
	r.want("the token after it", r.use(pair.AccessToken), http.StatusUnauthorized)
	r.want("neither token", r.post("/auth/logout", "", "").Code, http.StatusBadRequest)
}

// Whoever knows neither token writes nothing.
func TestSignOutOfNobodyWritesNothing(t *testing.T) {
	r := newSignOutRig(t)
	r.unknown()
	r.want("sign-out", r.post("/auth/logout", "s-1.guessed", "not-a-token").Code, http.StatusOK)
	if n := r.memory.Len(); n != 0 {
		t.Errorf("%d entries in the record, want none", n)
	}
}

// A failure is an error, and the same request can be made again.
func TestSignOutThatFailsSaysSo(t *testing.T) {
	r := newSignOutRig(t)
	pair := r.signIn("s-1")

	r.db.ExpectQuery(lookup).WillReturnError(errors.New("connection lost"))
	r.want("database unreachable", r.post("/auth/logout", pair.RefreshToken, pair.AccessToken).Code, http.StatusInternalServerError)

	// The refresh token is not touched: the session would live on by itself.
	r.memory.SetDown(true)
	r.known()
	r.want("record unreachable", r.post("/auth/logout", pair.RefreshToken, pair.AccessToken).Code, http.StatusServiceUnavailable)
	r.memory.SetDown(false)

	r.known()
	r.db.ExpectExec(removeOne).WillReturnError(errors.New("connection lost"))
	r.want("refresh token not removed", r.post("/auth/logout", pair.RefreshToken, pair.AccessToken).Code, http.StatusInternalServerError)

	r.known()
	r.removed(removeOne)
	r.want("again", r.post("/auth/logout", pair.RefreshToken, pair.AccessToken).Code, http.StatusOK)
}

func TestRefreshThatFailsIsNoSignOut(t *testing.T) {
	r := newSignOutRig(t)
	pair := r.signIn("s-1")
	r.unknown()
	r.want("unknown token", r.post("/auth/refresh", pair.RefreshToken, "").Code, http.StatusUnauthorized)
	r.db.ExpectQuery(lookup).WillReturnError(errors.New("connection lost"))
	r.want("database unreachable", r.post("/auth/refresh", pair.RefreshToken, "").Code, http.StatusInternalServerError)
	r.memory.SetDown(true)
	r.known()
	r.want("record unreachable", r.post("/auth/refresh", pair.RefreshToken, "").Code, http.StatusServiceUnavailable)
	r.memory.SetDown(false)
	r.known()
	r.db.ExpectExec(removeOne).WillReturnError(errors.New("connection lost"))
	r.want("used token not removed", r.post("/auth/refresh", pair.RefreshToken, "").Code, http.StatusInternalServerError)
}

func TestSignOutEverywhere(t *testing.T) {
	r := newSignOutRig(t)
	here, there := r.signIn("s-1"), r.signIn("s-2")

	r.db.ExpectExec(removeAll).WillReturnError(errors.New("connection lost"))
	r.want("refresh tokens not removed", r.post("/auth/logout-all", "", here.AccessToken).Code, http.StatusInternalServerError)
	r.want("the caller can try again", r.use(here.AccessToken), http.StatusOK)

	r.removed(removeAll)
	r.want("everywhere", r.post("/auth/logout-all", "", here.AccessToken).Code, http.StatusOK)
	r.want("this device", r.use(here.AccessToken), http.StatusUnauthorized)
	r.want("the other device", r.use(there.AccessToken), http.StatusUnauthorized)
}
