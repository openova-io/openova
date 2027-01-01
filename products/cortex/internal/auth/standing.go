package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// StandingPath is the route at which catalyst-api says whether an agent token still stands:
// whether the person the agent acts for holds now, in the Organization's record, a role such
// a token is issued for (agenttoken.StandingPath there). cortex keeps no copy of that rule
// and none of an answer.
const StandingPath = "/api/v1/org/self/agent-standing"

// standingLimit is how long one question may take.
const standingLimit = 5 * time.Second

// Standing says whether an agent token still stands; any error refuses the call.
type Standing func(ctx context.Context, compact string) error

// URLStanding asks the catalyst-api that publishes the key set at keysAddress, with the
// agent's own token as the bearer: cortex needs no credential for the question. Only the
// answer 200 {"stands":true} passes. Another status, a redirect, another body or no answer
// within five seconds is an error.
func URLStanding(client *http.Client, keysAddress string) (Standing, error) {
	u, err := url.Parse(keysAddress)
	if err != nil {
		return nil, fmt.Errorf("auth: the key set address: %w", err)
	}
	address := (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: StandingPath}).String()
	asking := *client
	asking.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return func(ctx context.Context, compact string) error {
		ctx, cancel := context.WithTimeout(ctx, standingLimit)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+compact)
		resp, err := asking.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		var out struct {
			Stands bool   `json:"stands"`
			Error  string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out)
		if resp.StatusCode != http.StatusOK || !out.Stands {
			return fmt.Errorf("catalyst-api answered %d %q", resp.StatusCode, out.Error)
		}
		return nil
	}, nil
}
