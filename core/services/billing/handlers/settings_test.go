package handlers

// Tests for GET and PUT /billing/admin/settings (BSS-142): the
// payment-provider credentials left the database, so the read answers only
// the publishable key and the time of the last change, and a write that
// carries either credential field is refused whole with 422 before the
// database is reached. The migration that drops the two columns is proven
// against Postgres in store/settings_integration_test.go.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

const (
	settingsSelect = "SELECT stripe_public_key, updated_at FROM settings WHERE id = 1"
	settingsUpdate = "UPDATE settings SET stripe_public_key = $1, updated_at = now() WHERE id = 1"
)

// sqlSpaces folds the runs of white space of a statement into one space so
// the expectation can be written on one line.
var sqlSpaces = regexp.MustCompile(`\s+`)

// settingsMock answers the handler with a store over sqlmock whose
// statements are compared after folding white space.
func settingsMock(t *testing.T) (*Handler, sqlmock.Sqlmock, func()) {
	t.Helper()
	matcher := sqlmock.QueryMatcherFunc(func(expected, actual string) error {
		if sqlSpaces.ReplaceAllString(strings.TrimSpace(actual), " ") != expected {
			return errors.New("statement differs: " + actual)
		}
		return nil
	})
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(matcher))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	return &Handler{Store: store.New(db)}, mock, func() { _ = db.Close() }
}

func settingsRequest(method, body string) *http.Request {
	r := httptest.NewRequest(method, "/billing/admin/settings", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestGetAdminSettingsAnswersOnlyThePublishableKey(t *testing.T) {
	t.Run("row read", func(t *testing.T) {
		h, mock, done := settingsMock(t)
		defer done()
		changed := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		mock.ExpectQuery(settingsSelect).WillReturnRows(
			sqlmock.NewRows([]string{"stripe_public_key", "updated_at"}).AddRow("pk_live_51Abc", changed))
		w := httptest.NewRecorder()
		h.GetAdminSettings(w, withSuperadmin(settingsRequest(http.MethodGet, "")))
		wantStatusBody(t, w, http.StatusOK, `{"stripe_public_key":"pk_live_51Abc","updated_at":"2026-12-01T10:00:00Z"}`)
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("read fails", func(t *testing.T) {
		h, mock, done := settingsMock(t)
		defer done()
		mock.ExpectQuery(settingsSelect).WillReturnError(errors.New("connection reset"))
		w := httptest.NewRecorder()
		h.GetAdminSettings(w, withSuperadmin(settingsRequest(http.MethodGet, "")))
		wantStatusBody(t, w, http.StatusInternalServerError, `{"error":"failed to load settings"}`)
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

// Every body that names a credential field, or any field other than the
// publishable key, is refused whole, whatever the value, and no statement
// reaches the database (sqlmock fails an unexpected statement, and none is
// expected).
func TestUpdateAdminSettingsRefusesTheProviderKeyFields(t *testing.T) {
	bodies := map[string]string{
		"secret key":                      `{"stripe_secret_key":"sk_live_4f9a"}`,
		"secret key empty":                `{"stripe_secret_key":""}`,
		"secret key null":                 `{"stripe_secret_key":null}`,
		"webhook secret":                  `{"stripe_webhook_secret":"whsec_7c21"}`,
		"webhook secret empty":            `{"stripe_webhook_secret":""}`,
		"webhook secret null":             `{"stripe_webhook_secret":null}`,
		"publishable key then secret key": `{"stripe_public_key":"pk_live_51Abc","stripe_secret_key":"sk_live_4f9a"}`,
		"webhook secret then publishable": `{"stripe_webhook_secret":"whsec_7c21","stripe_public_key":"pk_live_51Abc"}`,
		"both credential fields":          `{"stripe_secret_key":"sk_live_4f9a","stripe_webhook_secret":"whsec_7c21"}`,
		"secret key in capitals":          `{"STRIPE_SECRET_KEY":"sk_live_4f9a"}`,
		"secret key in a second object":   `{"stripe_public_key":"pk_live_new"}{"stripe_secret_key":"sk_live_x"}`,
		"secret key beside a wrong type":  `{"stripe_public_key":5,"stripe_secret_key":"sk_live_4f9a"}`,
		"unrelated field":                 `{"currency":"OMR"}`,
		"publishable key then unrelated":  `{"stripe_public_key":"pk_live_51Abc","currency":"OMR"}`,
		"updated_at as a time":            `{"stripe_public_key":"pk_live_51Abc","updated_at":"2020-01-01T00:00:00Z"}`,
		"updated_at as text":              `{"stripe_public_key":"pk_live_51Abc","updated_at":"yesterday"}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			h, mock, done := settingsMock(t)
			defer done()
			w := httptest.NewRecorder()
			h.UpdateAdminSettings(w, withSuperadmin(settingsRequest(http.MethodPut, body)))
			wantStatusBody(t, w, http.StatusUnprocessableEntity, `{"error":"unknown-field"}`)
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUpdateAdminSettingsWritesThePublishableKey(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		want   string
		fail   bool
		status int
		answer string
	}{
		{"key set", `{"stripe_public_key":"pk_live_51Abc"}`, "pk_live_51Abc", false, http.StatusOK, `{"ok":true}`},
		{"key cleared", `{"stripe_public_key":""}`, "", false, http.StatusOK, `{"ok":true}`},
		{"key set, body ends in white space", "{\"stripe_public_key\":\"pk_live_51Abc\"}\n ", "pk_live_51Abc", false, http.StatusOK, `{"ok":true}`},
		{"write fails", `{"stripe_public_key":"pk_live_51Abc"}`, "pk_live_51Abc", true, http.StatusInternalServerError, `{"error":"failed to save settings"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, mock, done := settingsMock(t)
			defer done()
			exec := mock.ExpectExec(settingsUpdate).WithArgs(c.want)
			if c.fail {
				exec.WillReturnError(errors.New("connection reset"))
			} else {
				exec.WillReturnResult(sqlmock.NewResult(0, 1))
			}
			w := httptest.NewRecorder()
			h.UpdateAdminSettings(w, withSuperadmin(settingsRequest(http.MethodPut, c.body)))
			wantStatusBody(t, w, c.status, c.answer)
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A body that is not one JSON object holding a string key is answered 400
// and no statement reaches the database.
func TestUpdateAdminSettingsRefusesABodyThatIsNotJSON(t *testing.T) {
	bodies := map[string]string{
		"cut short":                     `{"stripe_public_key":`,
		"not json":                      `not json`,
		"cut short after a secret key":  `{"stripe_secret_key":"sk_live_4f9a",`,
		"empty":                         ``,
		"white space only":              " \n",
		"key a number":                  `{"stripe_public_key":5}`,
		"key a list":                    `{"stripe_public_key":["pk_live_51Abc"]}`,
		"text after the object":         `{"stripe_public_key":""} garbage`,
		"a second object":               `{"stripe_public_key":"pk_live_new"}{"stripe_public_key":"pk_live_x"}`,
		"a brace after the object":      `{"stripe_public_key":"pk_live_new"}}`,
		"a second object cut short":     `{"stripe_public_key":"pk_live_new"}{`,
		"a list instead of the object":  `["pk_live_51Abc"]`,
		"a string instead of an object": `"pk_live_51Abc"`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			h, mock, done := settingsMock(t)
			defer done()
			w := httptest.NewRecorder()
			h.UpdateAdminSettings(w, withSuperadmin(settingsRequest(http.MethodPut, body)))
			wantStatusBody(t, w, http.StatusBadRequest, `{"error":"invalid JSON body"}`)
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAdminSettingsNeedSuperadmin(t *testing.T) {
	asRole := func(r *http.Request, role string) *http.Request {
		return r.WithContext(middleware.WithClaims(r.Context(), jwt.MapClaims{"sub": "user-1", "role": role}))
	}
	for _, role := range []string{"sovereign-admin", "customer", ""} {
		h, mock, done := settingsMock(t)
		w := httptest.NewRecorder()
		h.GetAdminSettings(w, asRole(settingsRequest(http.MethodGet, ""), role))
		wantStatusBody(t, w, http.StatusForbidden, `{"error":"superadmin role required"}`)
		w = httptest.NewRecorder()
		h.UpdateAdminSettings(w, asRole(settingsRequest(http.MethodPut, `{"stripe_public_key":"pk_live_51Abc"}`), role))
		wantStatusBody(t, w, http.StatusForbidden, `{"error":"superadmin role required"}`)
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		done()
	}
}
