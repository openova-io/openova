package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/auth/store"
)

type googleAnswers map[string]string

func (g googleAnswers) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r,
		Body: io.NopCloser(strings.NewReader(g[r.URL.Host]))}, nil
}

// The address of a sign-in decides which account it is and which invitations
// are its own, so one that Google did not confirm signs nobody in: the answer
// comes before the first question to the database, which this test has none of.
func TestGoogleCallback_AnAddressGoogleDidNotConfirmSignsNobodyIn(t *testing.T) {
	kept := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = kept })

	for name, tc := range map[string]struct {
		profile string
		refused bool
	}{
		"not confirmed": {`{"id":"g-1","email":"new@example.test","verified_email":false}`, true},
		"not said":      {`{"id":"g-1","email":"new@example.test"}`, true},
		"no address":    {`{"id":"g-1","verified_email":true}`, true},
		"confirmed":     {`{"id":"g-1","email":"new@example.test","verified_email":true}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			http.DefaultClient.Transport = googleAnswers{
				"oauth2.googleapis.com": `{"access_token":"t"}`,
				"www.googleapis.com":    tc.profile,
			}
			rec := httptest.NewRecorder()
			asked := false
			func() {
				defer func() { asked = recover() != nil }()
				(&Handler{Store: &store.Store{}}).GoogleCallback(rec, httptest.NewRequest(http.MethodPost, "/auth/google/callback",
					strings.NewReader(`{"code":"c","redirect_uri":"https://console.example.test/cb"}`)))
			}()
			if tc.refused && (asked || rec.Code != http.StatusForbidden) {
				t.Errorf("answered %d, database asked: %v; want 403 before the database", rec.Code, asked)
			}
			if !tc.refused && !asked {
				t.Errorf("answered %d and never asked for the account", rec.Code)
			}
		})
	}
}
