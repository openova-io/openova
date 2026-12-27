// notice.go sends the sign-in code through a notification service (ADR-0044):
// when MAIL_MODE is "parent", or in every mode when this API is a registered
// caller of one (notifycallers.IsCaller) and the receiver's mailbox is not on
// its own mail server. Otherwise the modes "local" and "relay" send the mail
// themselves (Send).
package signinmail

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"sync/atomic"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
)

const signinNoticeWait = 10 * time.Second

// signinNoticeTimeout limits one request; a var, so that a test shortens it.
var signinNoticeTimeout = 12 * time.Second

// ErrRecipient says that the address itself was refused: a repeat does
// not help, the user corrects the address.
var ErrRecipient = errors.New("the notification service refused this recipient")

// ErrUnconfirmed says that a request may have reached the service and that no
// answer settles what became of it: the service may mail the code.
var ErrUnconfirmed = errors.New("the outcome at the notification service is unknown, the mail may still go out")

// signinNotice is the body of POST /v1/notices for a sign-in code.
type signinNotice struct {
	Notice    string             `json:"notice"`
	To        signinNoticeTo     `json:"to"`
	Language  string             `json:"language"`
	Values    signinNoticeValues `json:"values"`
	ExpiresAt string             `json:"expiresAt"`
}

type signinNoticeTo struct {
	Mail string `json:"mail"`
}

type signinNoticeValues struct {
	Code         string `json:"code"`
	ValidMinutes int    `json:"validMinutes"`
}

// sendPinNotice hands the sign-in code to the notification service and returns
// nil when the service took it: sent, delivered, or still queued after the
// wait. ErrUnconfirmed is an unknown outcome. Any other error is definite: the
// service refused the request or says that the notice failed, or nothing was
// sent. No error text holds the code or the address.
//
// allowance names the share of this Sovereign's limit at the service that the
// code counts against, "" = the common one.
func sendPinNotice(to, pin, allowance string) error {
	client := notifycallers.FromEnv(os.Getenv)
	if client == nil {
		return fmt.Errorf("sign-in notice: MAIL_MODE is parent and %s is not set", notifycallers.EnvURL)
	}
	now := time.Now().UTC()
	body, err := json.Marshal(signinNotice{
		Notice:    "sign-in-code",
		To:        signinNoticeTo{Mail: to},
		Language:  "en",
		Values:    signinNoticeValues{Code: pin, ValidMinutes: int(CodeTTL.Minutes())},
		ExpiresAt: now.Add(CodeTTL).Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	key, err := newULID(now)
	if err != nil {
		return err
	}
	// conns counts the connections the requests were given. Without one nothing
	// was sent; with one the service may have taken the notice, whatever error
	// followed. net/http may repeat a request by itself, which counts too.
	var conns atomic.Int32
	status, answer, err := postSigninNotice(client, key, allowance, body, &conns)
	if err != nil {
		// The same key makes the repeat safe: the service sends one mail. It must
		// not wait on the connection that did not answer.
		client.HTTP.CloseIdleConnections()
		status, answer, err = postSigninNotice(client, key, allowance, body, &conns)
		if err != nil {
			err = fmt.Errorf("sign-in notice: %w", err)
			if conns.Load() > 0 {
				return fmt.Errorf("%w: %w", ErrUnconfirmed, err)
			}
			return err
		}
	}
	return signinNoticeOutcome(status, answer, conns.Load() > 1)
}

// postSigninNotice does one POST and reads the whole answer.
func postSigninNotice(client *notifycallers.Client, key, allowance string, body []byte, conns *atomic.Int32) (int, []byte, error) {
	token, err := client.Token()
	if err != nil {
		return 0, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), signinNoticeTimeout)
	defer cancel()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { conns.Add(1) },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, client.BaseURL+"/v1/notices", bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	// net/http repeats a request with this header by itself on a reused
	// connection that was closed; the key keeps that safe too.
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", fmt.Sprintf("wait=%d", int(signinNoticeWait.Seconds())))
	if allowance != "" {
		req.Header.Set("Notice-Allowance", allowance)
	}
	resp, err := client.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, answer, err
}

// signinNoticeOutcome reads the answer of the service by the table of ADR-0044.
// repeated says that an earlier request may have reached the service. Then a
// refusal of the repeat settles the notice only when the same key and body would
// have been refused before too: a 400, or a 422 that names its validation error.
// A 401, 403, 429 or 5xx says nothing about the earlier request. A conflict (409)
// says that the service knows the key, so it never settles anything.
func signinNoticeOutcome(status int, answer []byte, repeated bool) error {
	if status != http.StatusAccepted && status != http.StatusOK {
		code := notifycallers.ErrorCode(bytes.NewReader(answer))
		if status == http.StatusUnprocessableEntity && code == "invalid-recipient" {
			return ErrRecipient
		}
		err := fmt.Errorf("sign-in notice: the notification service answered %d %s", status, code)
		sameBefore := status == http.StatusBadRequest || (status == http.StatusUnprocessableEntity && code != "")
		if status == http.StatusConflict || (repeated && !sameBefore) {
			return fmt.Errorf("%w: %w", ErrUnconfirmed, err)
		}
		return err
	}
	var notice struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(answer, &notice); err != nil || notice.State == "" {
		// The service took the request, and nobody can read what became of it.
		return fmt.Errorf("%w: sign-in notice: the answer of the notification service is not readable", ErrUnconfirmed)
	}
	switch notice.State {
	case "sent", "delivered", "queued":
		return nil
	case "failed":
		if notice.Reason == "recipient-refused" {
			return ErrRecipient
		}
		return fmt.Errorf("sign-in notice: failed: %s", notifycallers.Word(notice.Reason))
	}
	return fmt.Errorf("sign-in notice: unknown state %q", notifycallers.Word(notice.State))
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newULID makes the 26 characters of a ULID: 48 bits of time in milliseconds,
// then 80 random bits.
func newULID(at time.Time) (string, error) {
	var id [16]byte
	binary.BigEndian.PutUint64(id[:8], uint64(at.UnixMilli())<<16) //nolint:gosec // a present time is never negative
	if _, err := rand.Read(id[6:]); err != nil {
		return "", err
	}
	hi, lo := binary.BigEndian.Uint64(id[:8]), binary.BigEndian.Uint64(id[8:])
	var out [26]byte
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = crockford[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out[:]), nil
}
