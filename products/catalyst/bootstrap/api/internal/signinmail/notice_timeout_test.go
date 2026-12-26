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

// TestSendPinNotice_Timeout: a request without an answer in time is repeated
// with the same key and body. What stays open is ErrUnconfirmed, never a failure;
// what the service says about the notice counts.
func TestSendPinNotice_Timeout(t *testing.T) {
	const (
		hang     = 0
		hangBody = 1 // 202, and the body never comes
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
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var keys, bodies []string
			done := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

			err := sendPinNotice("owner@example.org", "481516")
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
