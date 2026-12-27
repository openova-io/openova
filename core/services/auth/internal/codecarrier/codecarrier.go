// Package codecarrier offers the storefront's sign-in code to this Sovereign's
// catalyst-api, which sends it through the parent's notification service where
// one carries the codes (ADR-0044, ADR-0045, ADR-0049).
//
// The answer says who carries the code. There is no second attempt and no fall
// back to the own mail server after a refusal: a code that may be on its way
// is not sent again, and a mail server the receivers do not trust yet would
// lose it without a word.
package codecarrier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	// URLEnv holds the address of catalyst-api. The chart sets it only where a
	// notification service carries the codes; empty means the own mail server.
	URLEnv = "CATALYST_API_URL"
	// TokenFileEnv holds the path of the projected ServiceAccount token.
	TokenFileEnv = "CATALYST_API_TOKEN_FILE"

	defaultTokenFile = "/var/run/secrets/catalyst-api/token" //nolint:gosec // G101: a file path, not a credential
	path             = "/api/v1/internal/sign-in-codes"
	// timeout is longer than the longest send of catalyst-api, which waits for
	// the real outcome: two requests of 12 seconds to the notification service
	// and 5 seconds of cluster reads (internal/signinmail/notice.go).
	timeout = 35 * time.Second
)

// ErrAddress reports that the notification service refuses this address.
var ErrAddress = errors.New("the notification service refused this address")

// Carrier asks catalyst-api to carry a code. A nil Carrier carries nothing.
type Carrier struct {
	url       string
	tokenFile string
	client    *http.Client
}

// FromEnv builds the carrier the environment names, nil when it names none.
func FromEnv() *Carrier {
	url := strings.TrimSpace(os.Getenv(URLEnv))
	if url == "" {
		return nil
	}
	tokenFile := strings.TrimSpace(os.Getenv(TokenFileEnv))
	if tokenFile == "" {
		tokenFile = defaultTokenFile
	}
	return New(url, tokenFile)
}

// New builds a carrier for the catalyst-api at url.
func New(url, tokenFile string) *Carrier {
	return &Carrier{
		url:       strings.TrimRight(url, "/") + path,
		tokenFile: tokenFile,
		client: &http.Client{
			Timeout: timeout,
			// The body holds a sign-in code: it goes to the address of the
			// chart and nowhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Carry reports whether a notification service took the code. An outcome that
// nobody knows is an error: the customer is never told of a mail that may not
// have left, and the code stays valid if it arrives after all. False without an
// error means that nobody carries it, so the caller sends it with the own mail
// server. No error text holds the code or the address.
func (c *Carrier) Carry(ctx context.Context, email, code string) (bool, error) {
	if c == nil {
		return false, nil
	}
	// The kubelet replaces the token during the life of the pod.
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return false, fmt.Errorf("read the token for catalyst-api: %w", err)
	}
	body, err := json.Marshal(map[string]string{"email": email, "code": code})
	if err != nil {
		return false, fmt.Errorf("write the request for catalyst-api: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("address of catalyst-api: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := c.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("ask catalyst-api to carry the code: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var answer struct {
		Carrier string `json:"carrier"`
		Outcome string `json:"outcome"`
		Error   string `json:"error"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&answer)
	switch {
	case resp.StatusCode == http.StatusNotFound:
		// A catalyst-api older than the route, during a rolling upgrade: it
		// took nothing, so the own mail server sends as it did before.
		return false, nil
	case resp.StatusCode == http.StatusUnprocessableEntity:
		return false, ErrAddress
	case resp.StatusCode != http.StatusOK:
		return false, fmt.Errorf("catalyst-api answered %d %q", resp.StatusCode, answer.Error)
	case decodeErr != nil:
		return false, fmt.Errorf("the answer of catalyst-api: %w", decodeErr)
	case answer.Carrier == "own":
		return false, nil
	case answer.Carrier == "notification" && answer.Outcome == "sent":
		return true, nil
	case answer.Carrier == "notification":
		return false, fmt.Errorf("catalyst-api does not say that the code left: outcome %q", answer.Outcome)
	}
	return false, fmt.Errorf("catalyst-api named the unknown carrier %q", answer.Carrier)
}
