package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/core/services/shared/sessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// TestOrgHandoverIsOneSignInWithItsToken: the sign-out at the Organization
// services ends the console session that their token opened, the sign-out at
// that console ends the sign-in, and a copy of the token opens no new session.
func TestOrgHandoverIsOneSignInWithItsToken(t *testing.T) {
	h, secret := orgHandoverTestSetup(t)
	store := endedsessionstest.NewMemory()
	key, err := h.handoverSigner.PublicRSAKey()
	if err != nil {
		t.Fatal(err)
	}
	h.authConfig = &auth.Config{Ended: endedsessions.New(store), LocalPublicKey: key, LocalIssuer: SessionIssuer()}
	ctx, ended := context.Background(), h.authConfig.Ended

	open := func(sid string) (string, *httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		claims := jwt.MapClaims{
			"sub": "u-1", "email": "demo@openova.io", "role": "member", "typ": "session", "sid": sid,
			"iat": float64(time.Now().Unix()), "exp": float64(time.Now().Add(15 * time.Minute).Unix()),
		}
		raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		h.AuthOrgHandover(rec, orgHandoverRequest(raw))
		return raw, rec, claims
	}
	session := func(rec *httptest.ResponseRecorder) *http.Cookie {
		t.Helper()
		for _, c := range rec.Result().Cookies() {
			if c.Name == auth.SessionCookieName && c.Value != "" {
				return c
			}
		}
		t.Fatalf("no session: %d %s", rec.Code, rec.Body)
		return nil
	}

	raw, rec, claims := open("in-1")
	first := session(rec)
	if err := sessions.CheckNotEnded(ctx, ended, first.Value); err != nil {
		t.Fatalf("the new console session: %v", err)
	}
	if err := ended.End(ctx, endedsessions.OfToken(raw, claims)); err != nil {
		t.Fatal(err)
	}
	if sessions.CheckNotEnded(ctx, ended, first.Value) == nil {
		t.Error("the console session outlived the sign-out at the Organization services")
	}
	if _, rec, _ = open("in-1"); rec.Code != http.StatusUnauthorized {
		t.Errorf("a token of the ended sign-in opened a console session: %d", rec.Code)
	}

	raw, rec, claims = open("in-2")
	out := httptest.NewRequest(http.MethodDelete, "/api/v1/auth/session", nil)
	out.AddCookie(session(rec))
	if err := h.authConfig.EndSessions(out); err != nil {
		t.Fatal(err)
	}
	if ended.Check(ctx, endedsessions.OfToken(raw, claims)) == nil {
		t.Error("the sign-in outlived the sign-out at its console")
	}

	store.SetDown(true)
	if _, rec, _ = open("in-3"); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("a record nobody can read: %d %s; want 503 and when to try again", rec.Code, rec.Body)
	}
}
