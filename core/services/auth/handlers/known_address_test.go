package handlers

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"

	"github.com/openova-io/openova/core/services/auth/store"
	"github.com/openova-io/openova/core/services/shared/orgname"
)

const personOfAddress = "SELECT id, email, name, avatar_url, role, created_at, updated_at"

// olderDomains are mail domains in the plain form that the identity server's
// rule refuses: an address under one of them could be given before that rule.
var olderDomains = []string{"under_score.example", "-dash.example"}

// A person who signed in before with an address the identity server no longer
// takes still gets a code and may enter it: that is how the person reaches the
// order and corrects the address. A new person with such an address reads the
// refusal and gets no code. The check of the form once asked the identity
// server's whole rule in front of this question, so the store was never asked
// and the person was refused at both steps.
func TestAPersonWhoSignedInBeforeStillGetsACode(t *testing.T) {
	onEachStore(t, func(t *testing.T, c valkey.Client) {
		conn, db, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		db.ExpectExec("CREATE").WillReturnResult(sqlmock.NewResult(0, 0))
		db.ExpectExec("ALTER TABLE users").WillReturnResult(sqlmock.NewResult(0, 0))
		carrier, codes := mailbox(t)
		h := &Handler{Valkey: c, CodeCarrier: carrier, Store: store.New(conn)}
		for _, domain := range olderDomains {
			known, fresh := uuid.NewString()+"@"+domain, uuid.NewString()+"@"+domain
			if !orgname.PlainAddress(known) || orgname.CheckAddress(known) == "" {
				t.Fatalf("%q must be one bare address that the identity server's rule refuses", known)
			}

			now := time.Now()
			db.ExpectQuery(personOfAddress).WithArgs(known).WillReturnRows(sqlmock.NewRows(
				[]string{"id", "email", "name", "avatar_url", "role", "created_at", "updated_at"}).AddRow("u-1", known, "Ada", "", "member", now, now))
			if rec := ask(h, known, uuid.NewString()); rec.Code != http.StatusOK {
				t.Fatalf("a person who signed in before with %q: %d %s, want a code", known, rec.Code, rec.Body)
			}
			var code string
			select {
			case code = <-codes:
			default:
				t.Fatalf("no code left for %q", known)
			}
			// The step that takes the code judges the form alone too: a wrong code is
			// answered as a wrong code, not as an address that cannot be used.
			body, _ := json.Marshal(map[string]string{"email": known, "code": otherThan(code)})
			req := httptest.NewRequest(http.MethodPost, "/auth/magic-link/verify", strings.NewReader(string(body)))
			req.Header.Set("X-Forwarded-For", uuid.NewString())
			entered := httptest.NewRecorder()
			h.VerifyMagicLink(entered, req)
			if strings.Contains(entered.Body.String(), "invalid-email") {
				t.Errorf("the code step of %q: %d %s, want the answer to a wrong code", known, entered.Code, entered.Body)
			}

			db.ExpectQuery(personOfAddress).WithArgs(fresh).WillReturnError(sql.ErrNoRows)
			rec := ask(h, fresh, uuid.NewString())
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"email-invalid"`) {
				t.Errorf("a new person with %q: %d %s, want 400 email-invalid", fresh, rec.Code, rec.Body)
			}
			select {
			case <-codes:
				t.Errorf("a code left for the new person %q", fresh)
			default:
			}
		}
		if err := db.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	})
}
