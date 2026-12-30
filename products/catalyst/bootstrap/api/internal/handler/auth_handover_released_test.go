package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/released"
)

// TestAuthHandover_EndsWithTheRelease: the parent signs the owner in until the
// release and never after it. What the Sovereign signs itself goes on.
func TestAuthHandover_EndsWithTheRelease(t *testing.T) {
	for name, c := range map[string]struct {
		gate error
		want int
		body string
		page string
	}{
		"before the release":     {nil, http.StatusFound, "", ""},
		"after the release":      {released.ErrReleased, http.StatusUnauthorized, released.ErrReleased.Error(), "released"},
		"the state is not known": {errors.New("no answer"), http.StatusServiceUnavailable, released.ErrUnknown.Error(), "release-state-unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			h, own := supportSessionSetup(t)
			priv, jwk, err := handoverjwt.GenerateKeypair()
			if err != nil {
				t.Fatal(err)
			}
			h.handoverJWTPublicKeyPath = filepath.Join(t.TempDir(), "public.jwk")
			if err := os.WriteFile(h.handoverJWTPublicKeyPath, jwk, 0o600); err != nil {
				t.Fatal(err)
			}
			parent, err := jwt.ParseRSAPrivateKeyFromPEM(priv)
			if err != nil {
				t.Fatal(err)
			}
			h.parentGate = func(context.Context) error { return c.gate }

			token := mintTokenForSov(t, parent, h.authHandoverSovereignFQDN)
			ask := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				h.AuthHandover(w, httptest.NewRequest(http.MethodGet, "/auth/handover?token="+token, nil))
				return w
			}
			w := ask()
			// A browser gets the page that says why, and no session.
			browser := httptest.NewRequest(http.MethodGet, "/auth/handover?token="+token, nil)
			browser.Header.Set("Accept", "text/html,*/*;q=0.8")
			if c.page != "" {
				seen := httptest.NewRecorder()
				h.AuthHandover(seen, browser)
				if at := seen.Header().Get("Location"); seen.Code != http.StatusFound || at != "/auth/handover-error?reason="+c.page || findLiveCookie(seen.Result().Cookies(), "catalyst_session") != nil {
					t.Fatalf("a browser gets %d to %q", seen.Code, at)
				}
			}
			if c.body == "" {
				if w.Code != c.want {
					t.Fatalf("status = %d, want %d: %s", w.Code, c.want, w.Body.String())
				}
			} else {
				assertAuthError(t, w, c.want, c.body)
				if findLiveCookie(w.Result().Cookies(), "catalyst_session") != nil {
					t.Fatal("a refused token got a session")
				}
				// The refusal did not use the token up: only the gate refused it.
				h.parentGate = func(context.Context) error { return nil }
				if w := ask(); w.Code != http.StatusFound {
					t.Fatalf("the same token with an open gate = %d: %s", w.Code, w.Body.String())
				}
				h.parentGate = func(context.Context) error { return c.gate }
			}

			req := httptest.NewRequest(http.MethodGet, "/auth/handover?token="+mintSupportToken(t, own, "org.example.test"), nil)
			req.Header.Set("X-Forwarded-Host", "console.org.example.test")
			req.Header.Set("X-Forwarded-Proto", "https")
			w = httptest.NewRecorder()
			h.AuthHandover(w, req)
			if w.Code != http.StatusFound {
				t.Fatalf("the Sovereign's own support session = %d: %s", w.Code, w.Body.String())
			}
		})
	}
}
