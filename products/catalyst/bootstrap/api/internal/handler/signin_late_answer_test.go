package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/signinmail"
)

const lateReader = "owner@example.org"

// startSend replaces the send by one that runs send and reports its end, and
// shortens the patience of the page. The returned func waits for the end.
func startSend(t *testing.T, send func(to, pin string) error) (wait func()) {
	t.Helper()
	ended := make(chan struct{}, 8)
	restore := withSendPinEmail(func(to, pin string) error {
		defer func() { ended <- struct{}{} }()
		return send(to, pin)
	})
	patience := signinmail.Patience
	signinmail.Patience = 50 * time.Millisecond
	t.Cleanup(func() {
		restore()
		signinmail.Patience = patience
	})
	return func() {
		t.Helper()
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			t.Fatal("the send did not end")
		}
	}
}

func issuePin(t *testing.T, h *Handler) (int, pinIssueResponse) {
	t.Helper()
	w := httptest.NewRecorder()
	h.HandlePinIssue(w, httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/issue", strings.NewReader(`{"email":"`+lateReader+`"}`)))
	var answer pinIssueResponse
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	return w.Code, answer
}

// mailFailed asks what the waiting page asks: did the mail of this request fail.
func mailFailed(t *testing.T, requestID string) bool {
	t.Helper()
	r := chi.NewRouter()
	r.Get("/api/v1/auth/pin/issue/{requestId}", signinmail.HandleLateFailure)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/auth/pin/issue/"+requestID, nil))
	var answer map[string]bool
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	failed, ok := answer["failed"]
	if w.Code != http.StatusOK || !ok || len(answer) != 1 {
		t.Errorf("answer %d %v, want 200 with failed and nothing else", w.Code, answer)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control %q, want no-store", got)
	}
	return failed
}

// wantCodePage: the page goes on to the code, and does not claim a sent mail.
func wantCodePage(t *testing.T, status int, answer pinIssueResponse) {
	t.Helper()
	if status != http.StatusOK || !answer.OK || answer.RequestID == "" || answer.ExpiresInSec == 0 {
		t.Errorf("answer %d %+v, want 200 with a request id", status, answer)
	}
	if answer.Sent {
		t.Error("the answer says sent before the mail's outcome is known")
	}
}

// TestPinIssueServiceAnswersLate: the service takes the notice after the page's
// patience. The page is answered before that, and the mailed code signs in.
func TestPinIssueServiceAnswersLate(t *testing.T) {
	withMailMode(t, "parent")
	release := make(chan struct{})
	stub := startNoticeStub(t, func(n int, w http.ResponseWriter, r *http.Request) {
		<-release
		noticeAnswer(http.StatusAccepted, `{"state":"sent"}`)(n, w, r)
	})
	wait := startSend(t, signinmail.Send)
	h := testPinSetup(t)
	time.AfterFunc(time.Second, func() { close(release) })

	status, answer := issuePin(t, h)
	select {
	case <-release:
		t.Error("the page waited for the service")
	default:
	}
	wantCodePage(t, status, answer)
	wait()

	seen := stub.requests()
	if len(seen) != 1 {
		t.Fatalf("%d requests, want 1", len(seen))
	}
	var mailed struct{ Values struct{ Code string } }
	if err := json.Unmarshal(seen[0].body, &mailed); err != nil {
		t.Fatal("the body is not a notice")
	}
	if got, _ := h.pinStore.verify(lateReader, mailed.Values.Code, answer.RequestID); got != verifyOK {
		t.Errorf("the mailed code is refused: %v", got)
	}
}

// TestPinIssueSlowStepBeforeTheSend: a slow step before the mail leaves does not
// hold the page either, and a failure that follows takes the code back. The page
// that waits can read the failure, for its own request only.
func TestPinIssueSlowStepBeforeTheSend(t *testing.T) {
	release := make(chan struct{})
	wait := startSend(t, func(_, _ string) error {
		<-release
		return errSMTPDown
	})
	h := testPinSetup(t)
	time.AfterFunc(time.Second, func() { close(release) })

	status, answer := issuePin(t, h)
	wantCodePage(t, status, answer)
	if got := h.pinStore.size(); got != 1 {
		t.Errorf("%d codes kept while the send runs, want 1", got)
	}
	if mailFailed(t, answer.RequestID) {
		t.Error("the mail is said to have failed while it is being sent")
	}
	wait()
	eventually(t, "the page can read that the mail failed", func() bool { return mailFailed(t, answer.RequestID) })
	if got := h.pinStore.size(); got != 0 {
		t.Errorf("%d codes kept after the mail failed, want 0", got)
	}
	if mailFailed(t, "another-request") {
		t.Error("another request is said to have failed")
	}
}

// TestPinIssueUnconfirmedKeepsTheCode: no answer from the service is no failure,
// whether it is known within the page's patience or after it.
func TestPinIssueUnconfirmedKeepsTheCode(t *testing.T) {
	wait := startSend(t, func(_, _ string) error {
		return errors.Join(errors.New("sign-in notice"), signinmail.ErrUnconfirmed)
	})
	h := testPinSetup(t)
	status, answer := issuePin(t, h)
	wantCodePage(t, status, answer)
	wait()
	if got := h.pinStore.size(); got != 1 {
		t.Errorf("%d codes kept, want 1", got)
	}
	if mailFailed(t, answer.RequestID) {
		t.Error("an unconfirmed mail is said to have failed")
	}
}

// TestPinIssueLateFailureSparesTheNewerCode: the late failure of an older mail
// takes back its own code only.
func TestPinIssueLateFailureSparesTheNewerCode(t *testing.T) {
	release := make(chan struct{})
	wait := startSend(t, func(_, _ string) error {
		<-release
		return errSMTPDown
	})
	h := testPinSetup(t)
	time.AfterFunc(time.Second, func() { close(release) })
	status, answer := issuePin(t, h)
	wantCodePage(t, status, answer)
	h.pinStore.put(lateReader, "135790", "newer")
	wait()
	time.Sleep(100 * time.Millisecond)
	if got, _ := h.pinStore.verify(lateReader, "135790", "newer"); got != verifyOK {
		t.Errorf("the newer code is refused: %v", got)
	}
	if mailFailed(t, "newer") {
		t.Error("the newer mail is said to have failed")
	}
}
