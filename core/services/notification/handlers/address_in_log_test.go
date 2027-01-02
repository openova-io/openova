package handlers

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/middleware"
)

// The address of an invited person stands in no log line and in no error,
// whatever the mail server answers, by the event and by the call.
func TestTheRecipientStandsInNoLogLine(t *testing.T) {
	const address = "Invited.Person@example.com"
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	defer slog.SetDefault(before)

	for name, answer := range map[string]error{
		"sent":         nil,
		"refused":      &textproto.Error{Code: 550, Msg: "5.1.1 <" + address + "> no such person"},
		"rate-limited": &textproto.Error{Code: 452, Msg: "4.4.5 too many mails to " + address},
		"many refused": &textproto.Error{Code: 503, Msg: "5.5.1 " + address},
	} {
		t.Run(name, func(t *testing.T) {
			log.Reset()
			m := &Mailer{Host: "mail.example.com", Port: "587", From: "noreply@example.com", MaxRetries: 8, BreakerTrip: 3,
				BreakerWindow: time.Hour, BreakerCooldown: time.Hour, sleep: func(time.Duration) {}}
			m.sendMail = func(string, smtp.Auth, string, []string, []byte) error { return answer }
			h := &Handler{Mailer: m, Ledger: newMemoryLedger()}
			invited := mkEventTenant(t, "member.invited", "tenant-abc", map[string]any{"email": address, "org_name": "One", "role": "viewer"})
			if err := deliver(t, h, invited); err != nil {
				if !errors.Is(err, answer) && !errors.Is(err, ErrCircuitOpen) {
					t.Errorf("the error lost its cause: %v", err)
				}
				log.WriteString(err.Error())
			} else if answer != nil {
				t.Error("a mail that did not go out is no error")
			}
			req := httptest.NewRequest(http.MethodPost, "/notification/send",
				strings.NewReader(`{"to":"`+address+`","subject":"s","template":"voucher-issued","data":{}}`))
			req = req.WithContext(middleware.WithClaims(req.Context(), jwt.MapClaims{"role": "superadmin"}))
			rec := httptest.NewRecorder()
			h.SendNotification(rec, req)
			log.WriteString(rec.Body.String())
			if text := strings.ToLower(log.String()); text == "" || strings.Contains(text, "invited.person") {
				t.Errorf("the address is in the log, or nothing is:\n%s", log.String())
			}
		})
	}
}
