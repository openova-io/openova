package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/signinmail"
)

// noticeRequest is one request the stand-in service received.
type noticeRequest struct {
	method, path string
	header       http.Header
	body         []byte
}

type noticeStub struct {
	mu   sync.Mutex
	seen []noticeRequest
}

func (s *noticeStub) requests() []noticeRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]noticeRequest(nil), s.seen...)
}

// startNoticeStub starts a stand-in for the notification service and points
// this API at it. answer gets the number of the request, from 1.
func startNoticeStub(t *testing.T, answer func(n int, w http.ResponseWriter, r *http.Request)) *noticeStub {
	t.Helper()
	stub := &noticeStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		stub.mu.Lock()
		stub.seen = append(stub.seen, noticeRequest{r.Method, r.URL.Path, r.Header.Clone(), body})
		n := len(stub.seen)
		stub.mu.Unlock()
		answer(n, w, r)
	}))
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("projected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(notifycallers.EnvURL, srv.URL)
	t.Setenv(notifycallers.EnvTokenFile, token)
	return stub
}

func noticeAnswer(status int, body string) func(int, http.ResponseWriter, *http.Request) {
	return func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func breakConnection(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func mailModeDocument(mode string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: upstream.Namespace, Name: upstream.Name},
		Data:       map[string]string{"MAIL_MODE": mode},
	}
}

func withMailMode(t *testing.T, mode string) {
	t.Helper()
	prev := signinmail.ClientFor
	signinmail.ClientFor = func() (kubernetes.Interface, error) {
		return fake.NewSimpleClientset(mailModeDocument(mode)), nil
	}
	t.Cleanup(func() { signinmail.ClientFor = prev })
}

// TestPinIssueThroughTheService goes line by line through the table of ADR-0044
// that maps the answer of the service to the answer of pin/issue.
func TestPinIssueThroughTheService(t *testing.T) {
	const ok, rejected, failed = "", "email-rejected", "email-send-failed"
	broken := func(n int, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			breakConnection(w)
			return
		}
		noticeAnswer(http.StatusAccepted, `{"state":"sent"}`)(n, w, nil)
	}
	for name, c := range map[string]struct {
		answer func(int, http.ResponseWriter, *http.Request)
		status int
		word   string
		calls  int
	}{
		"sent":               {noticeAnswer(202, `{"state":"sent"}`), 200, ok, 1},
		"delivered":          {noticeAnswer(202, `{"state":"delivered"}`), 200, ok, 1},
		"still queued":       {noticeAnswer(202, `{"state":"queued"}`), 200, ok, 1},
		"recipient refused":  {noticeAnswer(202, `{"state":"failed","reason":"recipient-refused"}`), 422, rejected, 1},
		"invalid recipient":  {noticeAnswer(422, `{"error":"invalid-recipient"}`), 422, rejected, 1},
		"suppressed":         {noticeAnswer(202, `{"state":"failed","reason":"recipient-suppressed"}`), 502, failed, 1},
		"expired":            {noticeAnswer(202, `{"state":"failed","reason":"expired"}`), 502, failed, 1},
		"channel gone":       {noticeAnswer(202, `{"state":"failed","reason":"channel-unavailable"}`), 502, failed, 1},
		"invalid values":     {noticeAnswer(422, `{"error":"invalid-values"}`), 502, failed, 1},
		"unauthenticated":    {noticeAnswer(401, `{"error":"unauthenticated"}`), 502, failed, 1},
		"quota":              {noticeAnswer(429, `{"error":"quota-exceeded"}`), 502, failed, 1},
		"unavailable":        {noticeAnswer(503, `{"error":"unavailable"}`), 502, failed, 1},
		"unknown state":      {noticeAnswer(202, `{"state":"later"}`), 502, failed, 1},
		"not readable":       {noticeAnswer(202, `<html>`), 502, failed, 1},
		"broken once":        {broken, 200, ok, 2},
		"connection refused": {func(_ int, w http.ResponseWriter, _ *http.Request) { breakConnection(w) }, 502, failed, 2},
	} {
		t.Run(name, func(t *testing.T) {
			withMailMode(t, "parent")
			stub := startNoticeStub(t, c.answer)
			h := testPinSetup(t)
			var logs bytes.Buffer
			h.log = slog.New(slog.NewTextHandler(&logs, nil))
			w := httptest.NewRecorder()
			h.HandlePinIssue(w, httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/issue", strings.NewReader(`{"email":"owner@example.org"}`)))

			var answer struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &answer)
			if w.Code != c.status || answer.Error != c.word {
				t.Errorf("answer %d %q, want %d %q", w.Code, answer.Error, c.status, c.word)
			}
			wantKept := 0
			if c.status == http.StatusOK {
				wantKept = 1
			}
			if got := h.pinStore.size(); got != wantKept {
				t.Errorf("%d codes kept, want %d", got, wantKept)
			}
			seen := stub.requests()
			if len(seen) != c.calls {
				t.Fatalf("%d requests, want %d", len(seen), c.calls)
			}
			var sent signinNotice
			if err := json.Unmarshal(seen[0].body, &sent); err != nil {
				t.Fatal("the body is not a notice")
			}
			if strings.Contains(logs.String(), sent.Values.Code) || strings.Contains(w.Body.String(), sent.Values.Code) {
				t.Error("the code is in a log line or in the answer")
			}
			for _, r := range seen {
				if r.header.Get("Idempotency-Key") != seen[0].header.Get("Idempotency-Key") || !bytes.Equal(r.body, seen[0].body) {
					t.Error("the repeat has another key or body")
				}
			}
		})
	}
}

// TestSigninNoticeRequest holds the call to the contract of ADR-0044.
func TestSigninNoticeRequest(t *testing.T) {
	withMailMode(t, "parent")
	stub := startNoticeStub(t, noticeAnswer(202, `{"state":"sent"}`))
	before := time.Now()
	if err := sendPinEmailDefault("owner@example.org", "482913"); err != nil {
		t.Fatal(err)
	}
	r := stub.requests()[0]
	if r.method != http.MethodPost || r.path != "/v1/notices" {
		t.Errorf("called %s %s", r.method, r.path)
	}
	for name, want := range map[string]string{"Authorization": "Bearer projected", "Prefer": "wait=10", "Content-Type": "application/json"} {
		if got := r.header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if key := r.header.Get("Idempotency-Key"); !regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`).MatchString(key) {
		t.Errorf("the key %q is no ULID", key)
	}
	var got signinNotice
	if err := json.Unmarshal(r.body, &got); err != nil {
		t.Fatal("the body is not a notice")
	}
	expires, err := time.Parse(time.RFC3339, got.ExpiresAt)
	if err != nil || expires.Before(before.Add(pinTTL-2*time.Second)) || expires.After(time.Now().Add(pinTTL)) {
		t.Errorf("expiresAt = %q", got.ExpiresAt)
	}
	got.ExpiresAt = ""
	want := signinNotice{Notice: "sign-in-code", To: signinNoticeTo{Mail: "owner@example.org"}, Language: "en",
		Values: signinNoticeValues{Code: "482913", ValidMinutes: 10}}
	if got != want {
		t.Error("the notice differs from the contract")
	}
}

func TestSigninNoticeWithoutAService(t *testing.T) {
	withMailMode(t, "parent")
	t.Setenv(notifycallers.EnvURL, "")
	err := sendPinEmailDefault("owner@example.org", "482913")
	if err == nil || !strings.Contains(err.Error(), notifycallers.EnvURL) || strings.Contains(err.Error(), "482913") {
		t.Error("want a refusal that names the missing address of the service and not the code")
	}
}

func TestNewULID(t *testing.T) {
	first, err := newULID(time.UnixMilli(1469918176385))
	if err != nil {
		t.Fatal(err)
	}
	// The time part of the example in the ULID specification.
	if len(first) != 26 || first[:10] != "01ARYZ6S41" {
		t.Errorf("ulid = %q", first)
	}
	second, _ := newULID(time.UnixMilli(1469918176386))
	if second <= first {
		t.Errorf("%q does not sort after %q", second, first)
	}
}
