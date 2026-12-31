package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
)

// A token that is still valid by its signature is refused once its session
// ended, and nobody is let in while the record cannot be read.
func TestJWTAuthAsksTheRecordOfEndedSessions(t *testing.T) {
	secret := []byte("test-secret")
	claims := jwt.MapClaims{"sub": "u-1", "email": "ada@example.com", "typ": "session", "sid": "s-1",
		"iat": time.Now().Unix(), "exp": time.Now().Add(15 * time.Minute).Unix()}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
	if err != nil {
		t.Fatal(err)
	}
	memory := endedsessionstest.NewMemory()
	ended := endedsessions.New(memory)
	h := JWTAuth(secret, ended)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	call := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	if got := call().Code; got != http.StatusNoContent {
		t.Fatalf("signed in: got %d, want 204", got)
	}
	memory.SetDown(true)
	if w := call(); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Errorf("record unreachable: got %d, Retry-After %q, want 503 with a time to come back", w.Code, w.Header().Get("Retry-After"))
	}
	memory.SetDown(false)
	if err := ended.End(context.Background(), endedsessions.Session{ID: endedsessions.SignIn("s-1"), Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := call().Code; got != http.StatusUnauthorized {
		t.Errorf("signed out: got %d, want 401", got)
	}
}
