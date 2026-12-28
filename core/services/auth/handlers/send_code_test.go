package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/auth/internal/codecarrier"
	"github.com/openova-io/openova/core/services/shared/db"
)

// mailServer counts the connections it gets and closes each at once.
func mailServer(t *testing.T) (host, port string, dials *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	dials = &atomic.Int32{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			_ = conn.Close()
		}
	}()
	host, port, _ = net.SplitHostPort(ln.Addr().String())
	return host, port, dials
}

// The code leaves by the notification service where one carries it, and by the
// own mail server only where none does. The mail server of this test takes no
// mail, so an error that names the mail's way is the proof that it was asked.
func TestTheCodeLeavesByTheNotificationService(t *testing.T) {
	const address, code = "customer@example.org", "481516"
	for name, c := range map[string]struct {
		status int
		answer string
		dials  int32
		err    string
	}{
		"carried":                {200, `{"carrier":"notification","outcome":"sent"}`, 0, ""},
		"carried, not confirmed": {200, `{"carrier":"notification","outcome":"unconfirmed"}`, 0, "does not say that the code left"},
		"the outcome is unknown": {504, `{"error":"notice-unconfirmed"}`, 0, `504 "notice-unconfirmed"`},
		"nobody carries it":      {200, `{"carrier":"own"}`, 1, "EOF"},
		"an older catalyst-api":  {404, `404 page not found`, 1, "EOF"},
		"address refused":        {422, `{"error":"invalid-recipient"}`, 0, codecarrier.ErrAddress.Error()},
		"the service refuses":    {502, `{"error":"notice-failed"}`, 0, `502 "notice-failed"`},
		"not the sign-in pod":    {403, `{"error":"unauthorized-sa"}`, 0, `403 "unauthorized-sa"`},
		"not an answer":          {200, `<html>`, 0, "the answer of catalyst-api"},
		"an unknown carrier":     {200, `{"carrier":"pigeon"}`, 0, "pigeon"},
		"a redirect":             {307, `{}`, 0, "307"},
	} {
		t.Run(name, func(t *testing.T) {
			var asked atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/internal/sign-in-codes" {
					t.Errorf("request %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer projected" {
					t.Error("the request holds no bearer of the token file")
				}
				var got map[string]string
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got["email"] != address || got["code"] != code {
					t.Error("the request holds another address or code")
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.answer))
			}))
			t.Cleanup(api.Close)
			host, port, dials := mailServer(t)
			h := &Handler{
				SMTPHost: host, SMTPPort: port, FromEmail: "noreply@example.test",
				CodeCarrier: codecarrier.New(api.URL+"/", tokenFile(t)),
			}

			err := h.sendCode(context.Background(), address, code)
			if (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Errorf("sendCode = %v, want %q", err, c.err)
			}
			if err != nil && (strings.Contains(err.Error(), address) || strings.Contains(err.Error(), code)) {
				t.Error("the error names the address or the code")
			}
			if asked.Load() != 1 {
				t.Errorf("catalyst-api was asked %d times, want once", asked.Load())
			}
			if dials.Load() != c.dials {
				t.Errorf("%d connections at the mail server, want %d", dials.Load(), c.dials)
			}
		})
	}
}

// catalyst-api that does not answer, and a token that is not there, are
// failures: neither sends the code by the mail server.
func TestNoAnswerIsAFailureAndNoMail(t *testing.T) {
	gone := httptest.NewServer(nil)
	gone.Close()
	host, port, dials := mailServer(t)
	for name, carrier := range map[string]*codecarrier.Carrier{
		"no catalyst-api": codecarrier.New(gone.URL, tokenFile(t)),
		"no token":        codecarrier.New(gone.URL, filepath.Join(t.TempDir(), "none")),
	} {
		h := &Handler{SMTPHost: host, SMTPPort: port, FromEmail: "noreply@example.test", CodeCarrier: carrier}
		if err := h.sendCode(context.Background(), "a@example.org", "481516"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if dials.Load() != 0 {
		t.Error("the code went to the mail server")
	}
}

// Without the address in the environment everything stays as it was.
func TestWithoutACarrierTheMailServerSends(t *testing.T) {
	t.Setenv(codecarrier.URLEnv, "")
	host, port, dials := mailServer(t)
	h := &Handler{SMTPHost: host, SMTPPort: port, FromEmail: "noreply@example.test", CodeCarrier: codecarrier.FromEnv()}
	if err := h.sendCode(context.Background(), "a@example.org", "481516"); err == nil || dials.Load() != 1 {
		t.Errorf("sendCode = %v with %d connections, want the mail server's failure after one", err, dials.Load())
	}
}

// The whole request of the checkout page, with the environment the chart sets.
func TestSendMagicLinkThroughTheNotificationService(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR names no Valkey")
	}
	client, err := db.ConnectValkey(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for name, c := range map[string]struct {
		status int
		answer string
		want   int
		text   string
	}{
		"carried":         {200, `{"carrier":"notification","outcome":"sent"}`, 200, "expires_in_sec"},
		"outcome unknown": {504, `{"error":"notice-unconfirmed"}`, 500, "failed to send email"},
		"address refused": {422, `{"error":"invalid-recipient"}`, 422, "check it"},
		"refused":         {502, `{"error":"notice-failed"}`, 500, "failed to send email"},
	} {
		t.Run(name, func(t *testing.T) {
			var code string
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var got map[string]string
				_ = json.NewDecoder(r.Body).Decode(&got)
				code = got["code"]
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.answer))
			}))
			t.Cleanup(api.Close)
			t.Setenv(codecarrier.URLEnv, api.URL)
			t.Setenv(codecarrier.TokenFileEnv, tokenFile(t))
			h := &Handler{Valkey: client, CodeCarrier: codecarrier.FromEnv()}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/auth/magic-link",
				strings.NewReader(`{"email":"Customer@example.org"}`))
			// A sender of its own: the page counts the requests of each one.
			req.Header.Set("X-Forwarded-For", "test-"+time.Now().Format(time.RFC3339Nano))
			h.SendMagicLink(rec, req)
			if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.text) {
				t.Errorf("answer %d %s, want %d with %q", rec.Code, rec.Body, c.want, c.text)
			}
			stored, err := client.Do(context.Background(), client.B().Get().Key("magic:customer@example.org").Build()).ToString()
			if err != nil || code == "" || stored != code {
				t.Error("the code that was handed over is not the code the page accepts")
			}
			if out := rec.Body.String() + logged.String(); strings.Contains(out, code) || strings.Contains(out, "customer@") {
				t.Error("the answer or the log holds the code or the address")
			}
		})
	}
}

func tokenFile(t *testing.T) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(name, []byte("projected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}
