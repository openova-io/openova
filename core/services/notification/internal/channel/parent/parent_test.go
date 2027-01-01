package parent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

const (
	noticeID  = "01J00000000000000000000001"
	recipient = "owner@example.org"
	secret    = "placeholder-value-of-the-request"
)

type fixedClock struct{}

func (fixedClock) Now() time.Time { return time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC) }

func message() channel.Message {
	return channel.Message{NoticeID: noticeID, Request: notice.Request{
		Notice: "sign-in-code", To: notice.Recipient{Mail: recipient}, Language: "en",
		Values: map[string]json.RawMessage{"code": json.RawMessage(`"` + secret + `"`)},
	}}
}

// hop starts a parent with the given handler and returns the adapter to it and
// the path of its token file.
func hop(t *testing.T, handler http.HandlerFunc) (*Channel, string) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "token")
	writeToken(t, token, "first")
	return New(Config{BaseURL: server.URL + "/", TokenFile: token}, server.Client(), fixedClock{}), token
}

func writeToken(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestParentHop(t *testing.T) {
	const temporary = "temporary"
	for _, tc := range []struct {
		name   string
		status int
		header string // Retry-After
		body   string
		want   string // a state, a reason of a refusal, "temporary" or a duration
	}{
		{"sent", 200, "", `{"id":"P1","state":"sent"}`, "sent"},
		{"delivered", 200, "", `{"id":"P1","state":"delivered"}`, "delivered"},
		{"queued", 202, "", `{"id":"P1","state":"queued"}`, "queued"},
		{"failed recipient", 200, "", `{"id":"P1","state":"failed","reason":"recipient-refused"}`, "recipient-refused"},
		{"failed suppressed", 200, "", `{"id":"P1","state":"failed","reason":"recipient-suppressed"}`, "recipient-suppressed"},
		{"failed expired", 200, "", `{"id":"P1","state":"failed","reason":"expired"}`, "expired"},
		{"failed channel", 200, "", `{"id":"P1","state":"failed","reason":"channel-unavailable"}`, "channel-unavailable"},
		{"failed unknown", 200, "", `{"id":"P1","state":"failed","reason":"other"}`, "channel-unavailable"},
		{"unknown state", 200, "", `{"id":"P1","state":"lost"}`, temporary},
		{"no notice", 200, "", `<html>`, temporary},
		{"bad request", 400, "", `{"error":"bad-request"}`, "channel-unavailable"},
		{"unauthenticated", 401, "", `{"error":"unauthenticated"}`, "channel-unavailable"},
		{"forbidden", 403, "", `{"error":"forbidden"}`, "channel-unavailable"},
		{"not found", 404, "", `{"error":"not-found"}`, "channel-unavailable"},
		{"conflict", 409, "", `{"error":"idempotency-conflict"}`, "channel-unavailable"},
		{"unknown notice", 422, "", `{"error":"unknown-notice"}`, "channel-unavailable"},
		{"invalid recipient", 422, "", `{"error":"invalid-recipient"}`, "recipient-refused"},
		{"redirect", 307, "", ``, "channel-unavailable"},
		{"too many, seconds", 429, "7", `{"error":"quota"}`, "7s"},
		{"too many, date", 429, "Tue, 01 Dec 2026 08:00:30 GMT", `{}`, "30s"},
		{"too many, no time", 429, "", `{}`, temporary},
		{"unavailable, seconds", 503, "3", `{}`, "3s"},
		{"unavailable", 503, "", `{}`, temporary},
		{"server error", 500, "", secret + recipient, temporary},
		{"bad gateway", 502, "", `<html>`, temporary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := hop(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				if tc.status == http.StatusTemporaryRedirect {
					w.Header().Set("Location", "/elsewhere")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			result, err := c.Send(context.Background(), message(), channel.Rendered{})
			got := string(result.State)
			var refusal *channel.Refusal
			var later *channel.Later
			switch {
			case errors.As(err, &refusal):
				got = string(refusal.Reason)
			case errors.As(err, &later):
				got = later.After.String()
			case err != nil:
				got = temporary
			}
			if got != tc.want {
				t.Fatalf("got %q (%v), want %q", got, err, tc.want)
			}
			if err != nil && (strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), recipient)) {
				t.Error("the error repeats a value or the recipient")
			}
			if err == nil && result.ProviderRef != "P1" {
				t.Errorf("the parent's notice id is lost: %q", result.ProviderRef)
			}
		})
	}

	t.Run("the request, its repeat and the token", func(t *testing.T) {
		type call struct{ method, path, key, prefer, token, body string }
		var calls []call
		c, token := hop(t, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			calls = append(calls, call{r.Method, r.URL.Path, r.Header.Get("Idempotency-Key"),
				r.Header.Get("Prefer"), r.Header.Get("Authorization"), string(body)})
			_, _ = io.WriteString(w, `{"id":"P1","state":"queued"}`)
		})
		for _, value := range []string{"first", "second"} {
			writeToken(t, token, value)
			if _, err := c.Send(context.Background(), message(), channel.Rendered{}); err != nil {
				t.Fatal(err)
			}
		}
		if len(calls) != 2 {
			t.Fatalf("%d calls", len(calls))
		}
		first, second := calls[0], calls[1]
		if first.method != "POST" || first.path != "/v1/notices" || first.key != noticeID || first.prefer != "wait=8" {
			t.Errorf("wrong request: %s %s, key %q, prefer %q", first.method, first.path, first.key, first.prefer)
		}
		if first.token != "Bearer first" || second.token != "Bearer second" {
			t.Error("the token is not read at each call")
		}
		if first.key != second.key || first.body != second.body {
			t.Error("the repeat is not the same request with the same key")
		}
		var sent notice.Request
		if err := json.Unmarshal([]byte(first.body), &sent); err != nil || sent.Notice != "sign-in-code" ||
			sent.To.Mail != recipient || sent.Language != "en" || string(sent.Values["code"]) != `"`+secret+`"` {
			t.Errorf("the parent does not get the same request (%v)", err)
		}
	})

	t.Run("no answer is temporary", func(t *testing.T) {
		c, _ := hop(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
		_, err := c.Send(context.Background(), message(), channel.Rendered{})
		if err == nil || errors.As(err, new(*channel.Refusal)) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("https and a token are needed", func(t *testing.T) {
		called := false
		c, token := hop(t, func(http.ResponseWriter, *http.Request) { called = true })
		plain := *c
		plain.cfg.BaseURL = strings.Replace(c.cfg.BaseURL, "https:", "http:", 1)
		if _, err := plain.Send(context.Background(), message(), channel.Rendered{}); err == nil {
			t.Error("a plain address is accepted")
		}
		writeToken(t, token, "")
		if _, err := c.Send(context.Background(), message(), channel.Rendered{}); err == nil {
			t.Error("an empty token is accepted")
		}
		if called {
			t.Error("a request went out")
		}
	})
}

func TestStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   notice.Status
		err    bool
	}{
		"accepted":        {200, `{"id":"P1","state":"sent","delivery":"accepted"}`, notice.Status{ID: "P1", State: notice.Sent, Delivery: notice.Accepted}, false},
		"waiting":         {200, `{"id":"P1","state":"sent","delivery":"waiting"}`, notice.Status{ID: "P1", State: notice.Sent, Delivery: notice.Waiting}, false},
		"delivered":       {200, `{"id":"P1","state":"delivered"}`, notice.Status{ID: "P1", State: notice.Delivered}, false},
		"bounced":         {200, `{"id":"P1","state":"failed","reason":"recipient-refused"}`, notice.Status{ID: "P1", State: notice.Failed, Reason: notice.RecipientRefused}, false},
		"an older parent": {200, `{"id":"P1","state":"sent"}`, notice.Status{ID: "P1", State: notice.Sent}, false},
		"forgotten":       {404, `{"error":"not-found"}`, notice.Status{}, true},
		"away":            {503, ``, notice.Status{}, true},
		"no notice":       {200, `hello`, notice.Status{}, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := hop(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/notices/P1" || r.Header.Get("Authorization") != "Bearer first" {
					t.Errorf("asked %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			if got, err := c.Status(context.Background(), "P1"); got != tc.want || (err != nil) != tc.err {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
}

func TestProbe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		open   bool
	}{
		{"known caller", 404, `{"error":"not-found"}`, true},
		{"no such path", 404, `404 page not found`, false},
		{"unknown caller", 401, `{"error":"unauthenticated"}`, false},
		{"forbidden", 403, `{"error":"forbidden"}`, false},
		{"another service", 200, `ok`, false},
		{"down", 503, `{"error":"unavailable"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked string
			c, _ := hop(t, func(w http.ResponseWriter, r *http.Request) {
				asked = r.Method + " " + r.URL.Path
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			if err := c.Probe(context.Background()); (err == nil) != tc.open {
				t.Errorf("open = %v (%v)", err == nil, err)
			}
			if asked != "GET /v1/notices/00000000000000000000000000" {
				t.Errorf("the probe asked %q", asked)
			}
		})
	}
}

func TestCarriesWhatTheParentCarries(t *testing.T) {
	c := New(Config{}, nil, fixedClock{})
	if !c.Carries(notice.Recipient{Mail: recipient}) || !c.Carries(notice.Recipient{Phone: "1"}) || c.Carries(notice.Recipient{}) {
		t.Error("the parent chooses the channel for every address")
	}
	if r, err := c.Render(context.Background(), message()); err != nil || r != (channel.Rendered{}) || c.Name() != "parent" {
		t.Errorf("got %+v, %v", r, err)
	}
}
