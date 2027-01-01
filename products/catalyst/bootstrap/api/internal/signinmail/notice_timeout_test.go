package signinmail

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
)

// TestSendPinNotice_Timeout: a request that ends without an answer is repeated
// with the same key and body. What stays open is ErrUnconfirmed, never a failure;
// what the service says about the notice counts, and a refusal of the repeat only
// when it would have met the first request too.
func TestSendPinNotice_Timeout(t *testing.T) {
	const (
		hang     = 0
		hangBody = 1 // 202, and the body never comes
		broken   = 2 // the request was read, then the connection breaks
		gone     = 3 // as broken, and the service listens no more
	)
	for name, c := range map[string]struct {
		answers     []int
		body        string
		ok          bool
		unconfirmed bool
	}{
		"the repeat is answered":     {answers: []int{hang, 202}, body: `{"state":"sent"}`, ok: true},
		"no answer at all":           {answers: []int{hang, hang}, unconfirmed: true},
		"no body at all":             {answers: []int{hangBody, hangBody}, unconfirmed: true},
		"the repeat is turned away":  {answers: []int{hang, 503}, body: `{"error":"unavailable"}`, unconfirmed: true},
		"the repeat says it failed":  {answers: []int{hang, 202}, body: `{"state":"failed","reason":"expired"}`},
		"turned away without a hang": {answers: []int{503}, body: `{"error":"unavailable"}`},
		"hang, then 401":             {answers: []int{hang, 401}, body: `{"error":"unauthenticated"}`, unconfirmed: true},
		"hang, then 429":             {answers: []int{hang, 429}, body: `{"error":"quota-exceeded"}`, unconfirmed: true},
		"hang, then 409":             {answers: []int{hang, 409}, body: `{"error":"idempotency-conflict"}`, unconfirmed: true},
		"hang, then 400":             {answers: []int{hang, 400}, body: `{"error":"invalid-values"}`},
		"hang, then 422":             {answers: []int{hang, 422}, body: `{"error":"invalid-values"}`},
		"hang, then a 422 unnamed":   {answers: []int{hang, 422}, body: `<html>`, unconfirmed: true},
		"refused without a hang":     {answers: []int{401}, body: `{"error":"unauthenticated"}`},
		"broken, then 403":           {answers: []int{broken, 403}, body: `{"error":"forbidden"}`, unconfirmed: true},
		"broken, then sent":          {answers: []int{broken, 202}, body: `{"state":"sent"}`, ok: true},
		"broken, then 503":           {answers: []int{broken, 503}, body: `{"error":"unavailable"}`, unconfirmed: true},
		"broken, then 429":           {answers: []int{broken, 429}, body: `{"error":"quota-exceeded"}`, unconfirmed: true},
		"broken twice":               {answers: []int{broken, broken}, unconfirmed: true},
		"broken, then no connection": {answers: []int{gone}, unconfirmed: true},
		"the key is in use":          {answers: []int{409}, body: `{"error":"idempotency-conflict"}`, unconfirmed: true},
		"an unreadable answer":       {answers: []int{202}, body: `<html>`, unconfirmed: true},
		"an answer without a state":  {answers: []int{202}, body: `{}`, unconfirmed: true},
		"hang, then unreadable":      {answers: []int{hang, 202}, body: `<html>`, unconfirmed: true},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var keys, bodies []string
			done := make(chan struct{})
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				keys, bodies = append(keys, r.Header.Get("Idempotency-Key")), append(bodies, string(body))
				n := len(keys)
				mu.Unlock()
				if n > len(c.answers) || c.answers[n-1] <= hangBody {
					if n <= len(c.answers) && c.answers[n-1] == hangBody {
						w.WriteHeader(http.StatusAccepted)
						_ = http.NewResponseController(w).Flush()
					}
					<-done
					return
				}
				if a := c.answers[n-1]; a == broken || a == gone {
					if a == gone {
						_ = srv.Listener.Close()
					}
					if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
						_ = conn.Close()
					}
					return
				}
				w.WriteHeader(c.answers[n-1])
				_, _ = io.WriteString(w, c.body)
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(func() { close(done) })
			token := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(token, []byte("projected\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(notifycallers.EnvURL, srv.URL)
			t.Setenv(notifycallers.EnvTokenFile, token)
			limit := signinNoticeTimeout
			signinNoticeTimeout = 300 * time.Millisecond
			t.Cleanup(func() { signinNoticeTimeout = limit })

			err := sendPinNotice("owner@example.org", "481516", "")
			if (err == nil) != c.ok || errors.Is(err, ErrUnconfirmed) != c.unconfirmed {
				t.Errorf("error %v, want none: %v, unconfirmed: %v", err, c.ok, c.unconfirmed)
			}
			if err != nil && (strings.Contains(err.Error(), "481516") || strings.Contains(err.Error(), "owner@")) {
				t.Error("the error names the code or the address")
			}
			mu.Lock()
			defer mu.Unlock()
			if len(keys) != len(c.answers) {
				t.Fatalf("%d requests, want %d", len(keys), len(c.answers))
			}
			for i := range keys {
				if keys[i] != keys[0] || bodies[i] != bodies[0] {
					t.Error("the repeat has another key or body")
				}
			}
		})
	}
}

// TestSendPinNotice_NothingSent: without a connection the service has nothing,
// so the failure is definite, also when the dial ends by the time limit.
func TestSendPinNotice_NothingSent(t *testing.T) {
	refused := httptest.NewServer(http.NotFoundHandler())
	refused.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("projected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(notifycallers.EnvURL, refused.URL)
	t.Setenv(notifycallers.EnvTokenFile, token)
	limit := signinNoticeTimeout
	t.Cleanup(func() { signinNoticeTimeout = limit })
	for name, wait := range map[string]time.Duration{"refused": limit, "no time to dial": time.Nanosecond} {
		t.Run(name, func(t *testing.T) {
			signinNoticeTimeout = wait
			if err := sendPinNotice("owner@example.org", "481516", ""); err == nil || errors.Is(err, ErrUnconfirmed) {
				t.Errorf("error %v, want a definite failure", err)
			}
		})
	}
}
