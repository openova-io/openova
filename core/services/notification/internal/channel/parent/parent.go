// Package parent is the channel adapter that passes the same request on to the
// notification service of the parent Sovereign (ADR-0044 N2, N5, N7).
package parent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

const (
	// waitSeconds is how long the parent may hold the answer; attemptLimit
	// adds the way there and back and stays below the lease of a delivery row.
	waitSeconds  = 8
	attemptLimit = 9 * time.Second
	answerLimit  = 64 << 10

	// probeID is a well-formed notice id that no service ever gives out.
	probeID = "00000000000000000000000000"

	errInvalidRecipient = "invalid-recipient"
	errNotFound         = "not-found"
)

// Config names the parent and the projected token shown to it.
type Config struct {
	BaseURL   string // https only
	TokenFile string // projected service-account token, read at each call
}

// Channel is the adapter.
type Channel struct {
	cfg    Config
	client *http.Client
	clock  clock.Clock
}

var _ channel.Channel = (*Channel)(nil)

// New returns the adapter. It uses a copy of client that follows no redirect:
// the token and the values go to the configured parent only.
func New(cfg Config, client *http.Client, c clock.Clock) *Channel {
	own := http.Client{}
	if client != nil {
		own = *client
	}
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Channel{cfg: cfg, client: &own, clock: c}
}

// Name is "parent".
func (*Channel) Name() string { return "parent" }

// Carries says whether there is any address: the parent chooses the channel.
func (*Channel) Carries(to notice.Recipient) bool {
	return strings.TrimSpace(to.Mail) != "" || strings.TrimSpace(to.Phone) != ""
}

// Render returns nothing: the parent renders.
func (*Channel) Render(context.Context, channel.Message) (channel.Rendered, error) {
	return channel.Rendered{}, nil
}

// Send posts the request once, with this service's notice id as the key. The
// same call later, with the same key, asks for the state of the same notice.
func (c *Channel) Send(ctx context.Context, m channel.Message, _ channel.Rendered) (channel.Result, error) {
	body, err := json.Marshal(m.Request)
	if err != nil {
		return channel.Result{}, errors.New("parent: the request cannot be written as JSON")
	}
	status, header, answer, err := c.call(ctx, http.MethodPost, "/v1/notices", body, map[string]string{
		"Content-Type":    "application/json",
		"Idempotency-Key": m.NoticeID,
		"Prefer":          "wait=" + strconv.Itoa(waitSeconds),
	})
	if err != nil {
		return channel.Result{}, err
	}
	if status >= 200 && status <= 299 {
		return accepted(answer)
	}
	return channel.Result{}, c.refused(status, header, errorName(answer))
}

// Probe proves name, certificate, path and registration without a notice: the
// parent answers "not-found" only to a caller it knows. It returns nil when
// the path is open.
func (c *Channel) Probe(ctx context.Context) error {
	status, _, answer, err := c.call(ctx, http.MethodGet, "/v1/notices/"+probeID, nil, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound && errorName(answer) == errNotFound {
		return nil
	}
	return fmt.Errorf("parent: the path is closed: the parent answered with status %d", status)
}

func (c *Channel) call(ctx context.Context, method, path string, body []byte, headers map[string]string) (int, http.Header, []byte, error) {
	base, err := url.Parse(c.cfg.BaseURL)
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return 0, nil, nil, errors.New("parent: the address of the parent is not an https address")
	}
	raw, err := os.ReadFile(c.cfg.TokenFile)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("parent: the token cannot be read: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return 0, nil, nil, errors.New("parent: the token file is empty")
	}

	ctx, cancel := context.WithTimeout(ctx, attemptLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.cfg.BaseURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, errors.New("parent: the request cannot be made")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("parent: the parent is not reached: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, answerLimit))
	if err != nil {
		return 0, nil, nil, errors.New("parent: the answer of the parent broke off")
	}
	return resp.StatusCode, resp.Header, answer, nil
}

// Status asks what became of a notice that the parent took. It follows the
// notice beyond the attempt, so a failure is an answer here and no error.
func (c *Channel) Status(ctx context.Context, parentNoticeID string) (notice.Status, error) {
	status, header, answer, err := c.call(ctx, http.MethodGet, "/v1/notices/"+url.PathEscape(parentNoticeID), nil, nil)
	if err != nil {
		return notice.Status{}, err
	}
	if status != http.StatusOK {
		return notice.Status{}, c.refused(status, header, errorName(answer))
	}
	result, err := accepted(answer)
	var refusal *channel.Refusal
	if errors.As(err, &refusal) {
		return notice.Status{ID: parentNoticeID, State: notice.Failed, Reason: refusal.Reason}, nil
	}
	if err != nil {
		return notice.Status{}, err
	}
	var got notice.Status
	if err := json.Unmarshal(answer, &got); err != nil {
		return notice.Status{}, errors.New("parent: the answer of the parent is not a notice")
	}
	return notice.Status{ID: parentNoticeID, State: result.State, Delivery: got.Delivery}, nil
}

// accepted reads the state of a notice that the parent has.
func accepted(answer []byte) (channel.Result, error) {
	var got notice.Status
	if err := json.Unmarshal(answer, &got); err != nil {
		return channel.Result{}, errors.New("parent: the answer of the parent is not a notice")
	}
	switch got.State {
	case notice.Queued, notice.Sent, notice.Delivered:
		return channel.Result{State: got.State, ProviderRef: got.ID}, nil
	case notice.Failed:
		switch got.Reason {
		case notice.RecipientRefused, notice.RecipientSuppressed, notice.Expired:
			return channel.Result{}, &channel.Refusal{Reason: got.Reason}
		}
		return channel.Result{}, &channel.Refusal{Reason: notice.ChannelUnavailable}
	}
	return channel.Result{}, errors.New("parent: the answer of the parent names no known state")
}

// refused maps a status that is not a success. A 4xx ends the notice, because
// the same request would get the same answer; the three that speak of the
// moment do not.
func (c *Channel) refused(status int, header http.Header, name string) error {
	switch {
	case status == http.StatusUnprocessableEntity && name == errInvalidRecipient:
		return &channel.Refusal{Reason: notice.RecipientRefused}
	case status == http.StatusTooManyRequests, status == http.StatusServiceUnavailable:
		if wait := retryAfter(header.Get("Retry-After"), c.clock.Now()); wait > 0 {
			return &channel.Later{After: wait}
		}
	case status == http.StatusRequestTimeout, status == http.StatusTooEarly, status >= 500:
	default:
		return &channel.Refusal{Reason: notice.ChannelUnavailable}
	}
	return fmt.Errorf("parent: the parent answered with status %d", status)
}

func errorName(answer []byte) string {
	var got struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(answer, &got)
	return got.Error
}

// retryAfter reads both forms of the header: seconds and a date.
func retryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(value, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return at.Sub(now)
	}
	return 0
}
