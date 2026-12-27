// Package codecarrier hands the storefront's sign-in code to this Sovereign's
// catalyst-api, the one sender of sign-in codes: it sends through the
// notification service where one carries the codes, and through the
// Sovereign's own mail server elsewhere (ADR-0044, ADR-0045, ADR-0049).
//
// There is no second attempt and no second way: a code that may be on its way
// is not sent again.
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
	// URLEnv holds the address of catalyst-api. Without it no code is sent.
	URLEnv = "CATALYST_API_URL"
	// TokenFileEnv holds the path of the projected ServiceAccount token.
	TokenFileEnv = "CATALYST_API_TOKEN_FILE"

	defaultTokenFile = "/var/run/secrets/catalyst-api/token" //nolint:gosec // G101: a file path, not a credential
	path             = "/api/v1/internal/sign-in-codes"
	// timeout is longer than the 30 seconds catalyst-api waits for the real
	// outcome (its internal/signinrelay).
	timeout = 35 * time.Second
)

// ErrAddress reports that no mail can be sent to this address.
var ErrAddress = errors.New("catalyst-api refused this address")

// Carrier hands codes to catalyst-api. A nil Carrier refuses every code.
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

// Carry returns nil only when catalyst-api says that the code left. An outcome
// that nobody knows is an error: the customer is never told of a mail that may
// not have left, and the code stays valid if it arrives after all. No error
// text holds the code or the address.
func (c *Carrier) Carry(ctx context.Context, email, code string) error {
	if c == nil {
		return fmt.Errorf("%s names no catalyst-api", URLEnv)
	}
	// The kubelet replaces the token during the life of the pod.
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return fmt.Errorf("read the token for catalyst-api: %w", err)
	}
	body, err := json.Marshal(map[string]string{"email": email, "code": code})
	if err != nil {
		return fmt.Errorf("write the request for catalyst-api: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("address of catalyst-api: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("ask catalyst-api to carry the code: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var answer struct {
		Outcome string `json:"outcome"`
		Error   string `json:"error"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&answer)
	switch {
	case resp.StatusCode == http.StatusUnprocessableEntity:
		return ErrAddress
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("catalyst-api answered %d %q", resp.StatusCode, answer.Error)
	case decodeErr != nil:
		return fmt.Errorf("the answer of catalyst-api: %w", decodeErr)
	case answer.Outcome != "sent":
		return fmt.Errorf("catalyst-api does not say that the code left: outcome %q", answer.Outcome)
	}
	return nil
}
