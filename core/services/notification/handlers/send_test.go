package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/middleware"
)

type sentMail struct{ to []string }

func (s *sentMail) Send(to, _, _ string) error {
	s.to = append(s.to, to)
	return nil
}

// The recipient and the text of a mail are the caller's, so only the
// superadmin role sends one: the role of the billing service's own calls. A
// customer's token is refused before anything is read or sent.
func TestSendNotification_OnlyTheSuperadminRoleSends(t *testing.T) {
	secret := []byte("send-test-secret")
	const mail = `{"to":"someone@example.com","subject":"s","template":"voucher-issued","data":{}}`
	for _, c := range []struct {
		name, role string
		status     int
		sent       int
	}{
		{"a customer", "", http.StatusForbidden, 0},
		{"an Organization's owner", "owner", http.StatusForbidden, 0},
		{"a sovereign-admin", "sovereign-admin", http.StatusForbidden, 0},
		{"the billing service", "superadmin", http.StatusOK, 1},
	} {
		claims := jwt.MapClaims{"sub": "u-1"}
		if c.role != "" {
			claims["role"] = c.role
		}
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
		if err != nil {
			t.Fatal(err)
		}
		box := &sentMail{}
		h := &Handler{Mailer: box}
		req := httptest.NewRequest(http.MethodPost, "/notification/send", strings.NewReader(mail))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		middleware.JWTAuth(secret, nil)(h.Routes()).ServeHTTP(rec, req)
		if rec.Code != c.status || len(box.to) != c.sent {
			t.Errorf("%s: answered %d %s with %d mails, want %d with %d", c.name, rec.Code, rec.Body.String(), len(box.to), c.status, c.sent)
		}
	}
}
