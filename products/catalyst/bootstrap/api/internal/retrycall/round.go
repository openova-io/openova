package retrycall

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Round is one round of Deliver: the HTTP client of its attempts, their log
// lines, and the last answer of the Sovereign, which decides whether a further
// round can help.
type Round struct {
	log    *slog.Logger
	id     string
	status int   // of the last attempt, 0 without an answer
	reason error // what the last answer of 400 or more says (reasonOf)
}

// Client is the HTTP client of a forward, the client of the hand-over
// exports: the Sovereign's certificate may still be the one of its first
// minutes.
func (r *Round) Client() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &answers{round: r, next: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // same reason as the hand-over exports: the child's certificate may lag the hand-over
		}},
	}
}

// answers keeps the reason of an error answer for its round; the hand-over
// export retry closes the answer unread.
type answers struct {
	round *Round
	next  http.RoundTripper
}

func (a *answers) RoundTrip(req *http.Request) (*http.Response, error) {
	a.round.reason = nil
	resp, err := a.next.RoundTrip(req)
	if err != nil || resp.StatusCode < http.StatusBadRequest {
		return resp, err
	}
	start, _ := io.ReadAll(io.LimitReader(resp.Body, maxReason)) // a cut answer still names its start
	a.round.reason = reasonOf(start)
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(start), resp.Body), resp.Body}
	return resp, nil
}

// Attempt logs one attempt, in the shape the hand-over export retry calls back
// with.
func (r *Round) Attempt(attempt int, kind string, status int, err error) {
	r.status = status
	if err == nil {
		err = r.reason
	}
	if r.log == nil {
		return
	}
	if kind == "ok" {
		r.log.Info("retry calls: sent to the Sovereign", "id", r.id, "attempt", attempt)
		return
	}
	r.log.Warn("retry calls: send to the Sovereign", "id", r.id, "attempt", attempt, "outcome", kind, "status", status, "err", err)
}

// refused reports whether the last answer of the round was an error of the
// Sovereign itself, which a further round would only get again, and logs its
// reason. No answer, 502, 503 and 504 mean a Sovereign that is not up yet.
func (r *Round) refused() bool {
	switch {
	case r.status < http.StatusBadRequest, r.status == http.StatusBadGateway,
		r.status == http.StatusServiceUnavailable, r.status == http.StatusGatewayTimeout:
		return false
	}
	if r.log != nil {
		r.log.Error("retry calls: the Sovereign does not take them; sent again only at the next retry call or the next start of this engine",
			"id", r.id, "status", r.status, "reason", r.reason)
	}
	return true
}

// maxReason bounds what a round reads of an error answer.
const maxReason = 512

// reasonOf is why the Sovereign refused a call: the error and the detail of its
// JSON answer, else the start of the text a gateway in front of it answered;
// nil when the answer is empty.
func reasonOf(start []byte) error {
	var said struct{ Error, Detail string }
	if json.Unmarshal(start, &said) == nil && said.Error != "" {
		return errors.New(strings.TrimSuffix(said.Error+": "+said.Detail, ": "))
	}
	if text := strings.TrimSpace(string(start)); text != "" {
		return errors.New(text)
	}
	return nil
}
